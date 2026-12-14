package lending

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"time"

	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/simclock"
)

// Installment statuses per Spec Section 2.5
const (
	InstallmentScheduled = "SCHEDULED"
	InstallmentDue       = "DUE"
	InstallmentPaid      = "PAID"
	InstallmentRetrying  = "RETRYING"
	InstallmentLate      = "LATE"
	InstallmentDefaulted = "DEFAULTED"
)

// ComputeCatchUpInterest computes daily simple interest on outstanding balance
// from purchase date to conversion date per Spec Section 2.4:
// catch_up_interest = round( balance * annual_bps * free_days / (10000 * 365) )
func ComputeCatchUpInterest(principal money.Money, annualRateBps money.RateBps, freeDays int) money.Money {
	if principal <= 0 || annualRateBps <= 0 || freeDays <= 0 {
		return 0
	}
	product := int64(principal) * int64(annualRateBps) * int64(freeDays)
	divisor := int64(10000 * 365) // 3,650,000
	val, _ := money.RoundDiv(product, divisor)
	return money.Money(val)
}

// Collector manages simulated loan clock events:
// 1. Free-period end and retroactive interest conversion
// 2. Installment collections, retries (+1, +3, +5 days), and late fees (Rs 100)
// 3. Delinquency (30 DPD) and default write-offs (90 DPD)
// 4. Chronological fast-forward evaluation per Spec Section 9.
//
// Sweeps are serialized: the background ticker, manual runs and fast-forwards all share one Collector.
type Collector struct {
	mu            sync.Mutex
	lastSweep     time.Time     // simulated time of the last completed sweep
	lastAttempt   map[int64]int // installment ID -> last failed debit attempt
	store         Store
	ledgerClient  LedgerClient
	clock         simclock.Clock
	failDebitFunc DebitFailureFunc
}

// DebitFailureFunc decides whether a simulated bank debit fails. seq is the installment's number,
// or 0 (with attempt 0) for the full auto-debit at the end of the free period. It must always give
// the same answer for the same arguments, because a debit may be evaluated again after a crash.
type DebitFailureFunc func(loanID int64, seq, attempt int) bool

// SimulateDebitFailures gives every loan one of the payer behaviours that cmd/seed uses:
//   - 35% pay in full when the free period ends
//   - 45% convert to EMIs and pay each on its due date
//   - 15% convert and pay EMIs up to three attempts late
//   - 5% convert and stop paying at the first or second EMI
func SimulateDebitFailures(loanID int64, seq, attempt int) bool {
	roll := func(parts ...int64) uint32 {
		h := fnv.New64a()
		_, _ = fmt.Fprint(h, parts)
		return uint32(h.Sum64() >> 32)
	}
	behavior := roll(loanID) % 100
	if attempt == 0 {
		return behavior >= 35
	}
	switch {
	case behavior < 80:
		return false
	case behavior < 95:
		return attempt <= int(roll(loanID, int64(seq))%4) // 0 to 3 failed attempts
	default:
		return seq >= 1+int(roll(loanID, 0)%2)
	}
}

func NewCollector(store Store, ledgerClient LedgerClient, clock simclock.Clock) *Collector {
	if clock == nil {
		clock = simclock.NewFixedClock(time.Now().UTC())
	}
	return &Collector{
		lastAttempt:  make(map[int64]int),
		store:        store,
		ledgerClient: ledgerClient,
		clock:        clock,
	}
}

// SetFailDebitFunc configures a failure generator for bank debits (simulated debit failure rate).
func (c *Collector) SetFailDebitFunc(f DebitFailureFunc) {
	c.failDebitFunc = f
}

func (c *Collector) shouldDebitFail(loanID int64, seq, attempt int) bool {
	if c.failDebitFunc != nil {
		return c.failDebitFunc(loanID, seq, attempt)
	}
	return false // Default: debit succeeds
}

// ProcessFreePeriodEnd checks all ACTIVE_INTEREST_FREE loans whose free_end_date <= asOf.
// Attempts full auto-debit:
// - If succeeds: closes loan with zero interest, updates exposure, emits loan.closed.
// - If fails: converts to EMIs, computes retroactive catch-up interest, generates schedule.
func (c *Collector) ProcessFreePeriodEnd(ctx context.Context, asOf time.Time) (int, error) {
	loans, err := c.store.GetActiveInterestFreeLoansDue(ctx, asOf)
	if err != nil {
		return 0, err
	}

	processed := 0
	var errs []error
	for _, l := range loans {
		var update LoanUpdate

		if !c.shouldDebitFail(l.ID, 0, 0) {
			// Full auto-debit succeeds!
			update = payInFullUpdate(c.ledgerClient, l, asOf, "paid_in_full_interest_free")
		} else {
			// Auto-debit fails -> Convert to EMIs
			catchUp := ComputeCatchUpInterest(l.Principal, l.AnnualRateBps, l.FreeDays)

			// Generate reducing-balance schedule with catch-up interest on 1st EMI
			schedule, err := money.GenerateSchedule(l.Principal, l.AnnualRateBps, l.TenorMonths, l.FreeEndDate, catchUp)
			if err != nil {
				slog.Error("generate schedule failed", "loan_id", l.ID, "error", err)
				errs = append(errs, fmt.Errorf("loan %d generate schedule: %w", l.ID, err))
				continue
			}

			installments := make([]Installment, len(schedule.Installments))
			for i, s := range schedule.Installments {
				installments[i] = Installment{
					LoanID:       l.ID,
					Seq:          s.Seq,
					DueDate:      s.DueDate,
					PrincipalDue: s.PrincipalDue,
					InterestDue:  s.InterestDue + s.CatchUpInterest,
					Status:       InstallmentScheduled,
					Source:       "run",
				}
			}

			payload, _ := json.Marshal(map[string]any{
				"event":             "loan.converted_to_emi",
				"loan_id":           l.ID,
				"catch_up_interest": catchUp,
				"tenor_months":      l.TenorMonths,
				"converted_at":      asOf,
			})
			update = LoanUpdate{
				LoanID:          l.ID,
				ExpectState:     StateActiveInterestFree,
				ExpectPrincipal: l.Principal,
				NewState:        StateActiveEMI,
				NewInstallments: installments,
				Events:          []OutboxEvent{{Topic: "loan.events", EventKey: fmt.Sprintf("%d", l.ID), Payload: payload}},
			}
		}

		if err := c.store.ApplyLoanUpdate(ctx, update); err != nil {
			slog.Error("update loan failed", "loan_id", l.ID, "error", err)
			errs = append(errs, fmt.Errorf("loan %d update: %w", l.ID, err))
			continue
		}
		processed++
	}
	return processed, errors.Join(errs...)
}

// ProcessDueInstallments sweeps installments due up to asOf:
// 1. DPD >= 90: marks DEFAULTED, posts write-off to ledger, furnishes to bureau.
// 2. DPD >= 30: marks loan DELINQUENT, furnishes to bureau.
// 3. DPD >= 5: marks LATE, assesses flat Rs 100 late fee once.
// 4. Due date / retries (+1, +3, +5 days): attempts collection debit and posts to ledger.
func (c *Collector) ProcessDueInstallments(ctx context.Context, asOf time.Time) (int, error) {
	dueList, err := c.store.GetDueInstallments(ctx, asOf)
	if err != nil {
		return 0, err
	}

	processed := 0
	var errs []error
	for _, inst := range dueList {
		done, err := c.processDueInstallment(ctx, inst, asOf)
		if err != nil {
			slog.Error("process due installment failed", "installment_id", inst.ID, "loan_id", inst.LoanID, "error", err)
			errs = append(errs, fmt.Errorf("inst %d: %w", inst.ID, err))
			continue
		}
		if done {
			processed++
		}
	}
	return processed, errors.Join(errs...)
}

// processDueInstallment evaluates one due installment as of asOf. It reports whether the
// installment was defaulted or a debit was attempted. Ledger postings are idempotent and happen before
// the matching lending_db update commits, so a failure at any point is repaired by the next sweep.
func (c *Collector) processDueInstallment(ctx context.Context, inst Installment, asOf time.Time) (bool, error) {
	loan, err := c.store.GetLoan(ctx, inst.LoanID)
	if err != nil {
		return false, fmt.Errorf("get loan: %w", err)
	}
	if loan.State == StateDefaulted || loan.State == StateClosed || loan.State == StateCancelled {
		return false, nil
	}
	loanKey := fmt.Sprintf("%d", loan.ID)

	dpd := int(asOf.Sub(inst.DueDate).Hours() / 24)
	if dpd < 0 {
		dpd = 0
	}

	// 1. Default at 90 DPD: write off all remaining unpaid principal on the loan
	if dpd >= 90 {
		return true, c.defaultLoan(ctx, loan, dpd, asOf)
	}

	// 2. Delinquency at 30 DPD
	if dpd >= 30 && loan.State != StateDelinquent {
		payload, _ := json.Marshal(map[string]any{
			"event":       "customer.delinquent",
			"loan_id":     loan.ID,
			"customer_id": loan.CustomerID,
			"dpd":         dpd,
			"as_of":       asOf,
		})
		if err := c.store.ApplyLoanUpdate(ctx, LoanUpdate{
			LoanID:          loan.ID,
			ExpectState:     loan.State,
			ExpectPrincipal: loan.Principal,
			NewState:        StateDelinquent,
			Events:          []OutboxEvent{{Topic: "bureau.furnish", EventKey: loan.CustomerID, Payload: payload}},
		}); err != nil {
			return false, fmt.Errorf("mark delinquent: %w", err)
		}
		loan.State = StateDelinquent
	}

	// 3. Late fee at 5 DPD (flat Rs 100 once per installment per Spec Section 2.6)
	if dpd >= 5 && !inst.LateFeeCharged {
		lateFee := money.DefaultLateFee
		payload, _ := json.Marshal(map[string]any{
			"event":          "installment.late",
			"installment_id": inst.ID,
			"loan_id":        loan.ID,
			"late_fee":       lateFee,
			"dpd":            dpd,
		})
		if err := c.store.ApplyLoanUpdate(ctx, LoanUpdate{
			LoanID:          loan.ID,
			ExpectState:     loan.State,
			ExpectPrincipal: loan.Principal,
			Installments:    []InstallmentStatusUpdate{{ID: inst.ID, Status: inst.Status, LateFeeCharged: true}},
			Events:          []OutboxEvent{{Topic: "installment.events", EventKey: loanKey, Payload: payload}},
			PostLedger: func(ctx context.Context) error {
				return c.ledgerClient.PostLateFee(ctx, fmt.Sprintf("inst_%d:late_fee", inst.ID), lateFee)
			},
		}); err != nil {
			return false, fmt.Errorf("record late fee: %w", err)
		}
		inst.LateFeeCharged = true
	}

	// 4. Collection Attempts: Day 0, +1, +3, +5
	attempt := 1
	switch {
	case dpd >= 5:
		attempt = 4
	case dpd >= 3:
		attempt = 3
	case dpd >= 1:
		attempt = 2
	}
	if !c.attemptDue(inst, dpd, attempt) {
		return false, nil
	}

	if c.shouldDebitFail(loan.ID, inst.Seq, attempt) {
		newStatus := InstallmentRetrying
		if dpd >= 5 {
			newStatus = InstallmentLate
		}
		payload, _ := json.Marshal(map[string]any{
			"event":          "installment.failed",
			"installment_id": inst.ID,
			"loan_id":        loan.ID,
			"attempt":        attempt,
			"dpd":            dpd,
			"as_of":          asOf,
		})
		if err := c.store.ApplyLoanUpdate(ctx, LoanUpdate{
			LoanID:          loan.ID,
			ExpectState:     loan.State,
			ExpectPrincipal: loan.Principal,
			Installments:    []InstallmentStatusUpdate{{ID: inst.ID, Status: newStatus, LateFeeCharged: inst.LateFeeCharged}},
			Events:          []OutboxEvent{{Topic: "installment.events", EventKey: loanKey, Payload: payload}},
		}); err != nil {
			return false, fmt.Errorf("record failed debit: %w", err)
		}
		c.lastAttempt[inst.ID] = attempt
		return true, nil
	}

	// Debit succeeds! Re-read the installments after the loan: a return may have changed the amounts
	// since the sweep started. Any later change is caught by the principal check in ApplyLoanUpdate.
	allInst, err := c.store.GetInstallmentsByLoan(ctx, loan.ID)
	if err != nil {
		return false, fmt.Errorf("get installments: %w", err)
	}
	allPaid := true
	for _, in := range allInst {
		if in.ID == inst.ID {
			inst.PrincipalDue, inst.InterestDue = in.PrincipalDue, in.InterestDue
		} else if in.Status != InstallmentPaid {
			allPaid = false
		}
	}
	amount := inst.PrincipalDue + inst.InterestDue

	payload, _ := json.Marshal(map[string]any{
		"event":          "installment.collected",
		"installment_id": inst.ID,
		"loan_id":        loan.ID,
		"attempt":        attempt,
		"amount":         amount,
		"principal":      inst.PrincipalDue,
		"interest":       inst.InterestDue,
		"as_of":          asOf,
	})
	update := LoanUpdate{
		LoanID:            loan.ID,
		ExpectState:       loan.State,
		ExpectPrincipal:   loan.Principal,
		CustomerID:        loan.CustomerID,
		ExposureReduction: inst.PrincipalDue,
		Installments:      []InstallmentStatusUpdate{{ID: inst.ID, Status: InstallmentPaid, LateFeeCharged: inst.LateFeeCharged}},
		Payment: &Payment{
			InstallmentID: inst.ID,
			Attempt:       attempt,
			Amount:        amount,
			CreatedAt:     asOf,
			Source:        "run",
		},
		Events: []OutboxEvent{{Topic: "installment.events", EventKey: loanKey, Payload: payload}},
		PostLedger: func(ctx context.Context) error {
			if amount == 0 {
				return nil
			}
			// An installment is collected at most once, so the key must not depend on the attempt: a
			// crash after this posting followed by a restart on a later retry day would otherwise
			// charge the customer a second time.
			return c.ledgerClient.PostCollection(ctx, fmt.Sprintf("inst_%d:collection", inst.ID), loan.CustomerID, inst.PrincipalDue, inst.InterestDue)
		},
	}
	if allPaid {
		closePayload, _ := json.Marshal(map[string]any{
			"event":     "loan.closed",
			"loan_id":   loan.ID,
			"closed_at": asOf,
			"reason":    "all_installments_paid",
		})
		update.NewState = StateClosed
		update.Events = append(update.Events, OutboxEvent{Topic: "loan.events", EventKey: loanKey, Payload: closePayload})
	}
	if err := c.store.ApplyLoanUpdate(ctx, update); err != nil {
		return false, fmt.Errorf("record collection: %w", err)
	}
	delete(c.lastAttempt, inst.ID)
	return true, nil
}

// attemptDue decides whether the given debit attempt should run now. Each attempt runs once, on
// its own day (0, +1, +3, +5), however often the installment is swept on that day.
func (c *Collector) attemptDue(inst Installment, dpd, attempt int) bool {
	if c.lastAttempt[inst.ID] >= attempt {
		return false
	}
	switch inst.Status {
	case InstallmentRetrying:
		if dpd == 0 {
			return false // the day-0 attempt already failed
		}
		// The final attempt is made up for if day +5 was missed, so the installment ends up LATE.
		return dpd == 1 || dpd == 3 || dpd >= 5
	case InstallmentLate:
		return dpd == 0 || dpd == 1 || dpd == 3 || dpd == 5
	default:
		return true // never attempted yet
	}
}

// defaultLoan writes off all unpaid principal of a loan and furnishes the default to the bureau.
func (c *Collector) defaultLoan(ctx context.Context, loan *Loan, dpd int, asOf time.Time) error {
	allInst, err := c.store.GetInstallmentsByLoan(ctx, loan.ID)
	if err != nil {
		return fmt.Errorf("get installments: %w", err)
	}
	var writeOff money.Money
	var updates []InstallmentStatusUpdate
	for _, in := range allInst {
		if in.Status != InstallmentPaid && in.Status != InstallmentDefaulted {
			writeOff += in.PrincipalDue
			updates = append(updates, InstallmentStatusUpdate{ID: in.ID, Status: InstallmentDefaulted, LateFeeCharged: in.LateFeeCharged})
		}
	}

	payload, _ := json.Marshal(map[string]any{
		"event":       "customer.defaulted",
		"loan_id":     loan.ID,
		"customer_id": loan.CustomerID,
		"dpd":         dpd,
		"as_of":       asOf,
	})
	if err := c.store.ApplyLoanUpdate(ctx, LoanUpdate{
		LoanID:            loan.ID,
		ExpectState:       loan.State,
		ExpectPrincipal:   loan.Principal,
		NewState:          StateDefaulted,
		CustomerID:        loan.CustomerID,
		ExposureReduction: writeOff,
		Installments:      updates,
		Events:            []OutboxEvent{{Topic: "bureau.furnish", EventKey: loan.CustomerID, Payload: payload}},
		PostLedger: func(ctx context.Context) error {
			if writeOff == 0 {
				return nil
			}
			return c.ledgerClient.PostWriteOff(ctx, fmt.Sprintf("loan_%d:write_off", loan.ID), loan.CustomerID, writeOff)
		},
	}); err != nil {
		return fmt.Errorf("mark defaulted: %w", err)
	}
	for _, in := range allInst {
		delete(c.lastAttempt, in.ID)
	}
	return nil
}

// Step performs a single collection and conversion sweep as of timestamp asOf.
func (c *Collector) Step(ctx context.Context, asOf time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.step(ctx, asOf)
}

// step runs both sweeps even if the first reports errors, so that one broken loan
// cannot stop collections for everybody else.
func (c *Collector) step(ctx context.Context, asOf time.Time) error {
	_, freeErr := c.ProcessFreePeriodEnd(ctx, asOf)
	_, dueErr := c.ProcessDueInstallments(ctx, asOf)
	if asOf.After(c.lastSweep) {
		c.lastSweep = asOf
	}
	return errors.Join(freeErr, dueErr)
}

// CatchUp sweeps up to asOf. If more than a simulated day has passed since the last sweep (high
// clock speeds, slow sweeps), the days in between are processed in order so no retry day is skipped.
func (c *Collector) CatchUp(ctx context.Context, asOf time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	var errs []error
	if !c.lastSweep.IsZero() {
		for cur := c.lastSweep.AddDate(0, 0, 1); cur.Before(asOf); cur = cur.AddDate(0, 0, 1) {
			if err := ctx.Err(); err != nil {
				return err
			}
			errs = append(errs, c.step(ctx, cur))
		}
	}
	return errors.Join(append(errs, c.step(ctx, asOf))...)
}

// FastForward advances simulated time from currentSim to targetTime,
// processing all due items in strict chronological order per Spec Section 9:
// "When time moves in a large step... process due items in chronological order
// and evaluate each as of its own due timestamp, not the current clock.
// Catch-up interest, late fees and delinquency must give the same result whether the clock ran slowly or jumped."
func (c *Collector) FastForward(ctx context.Context, targetTime time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	currentSim := c.clock.Now(ctx)
	if !targetTime.After(currentSim) {
		return nil
	}

	// Advance step-by-step in 1-day increments
	cur := currentSim
	for cur.Before(targetTime) {
		cur = cur.AddDate(0, 0, 1)
		if cur.After(targetTime) {
			cur = targetTime
		}
		if err := c.step(ctx, cur); err != nil {
			return err
		}
	}

	// Advance clock by remaining delta to targetTime so running clocks don't overshoot
	nowSim := c.clock.Now(ctx)
	if targetTime.After(nowSim) {
		return c.clock.Advance(ctx, targetTime.Sub(nowSim))
	}
	return nil
}

// CalculateLag returns simulated time between oldest unprocessed due item and now per Spec Section 9.1.
func (c *Collector) CalculateLag(ctx context.Context, now time.Time) (time.Duration, error) {
	loans, err := c.store.GetActiveInterestFreeLoansDue(ctx, now)
	if err != nil {
		return 0, err
	}

	var oldest time.Time
	for _, l := range loans {
		if oldest.IsZero() || l.FreeEndDate.Before(oldest) {
			oldest = l.FreeEndDate
		}
	}

	dueInst, err := c.store.GetDueInstallments(ctx, now)
	if err != nil {
		return 0, err
	}
	for _, in := range dueInst {
		if oldest.IsZero() || in.DueDate.Before(oldest) {
			oldest = in.DueDate
		}
	}

	if oldest.IsZero() || now.Before(oldest) {
		return 0, nil
	}
	return now.Sub(oldest), nil
}
