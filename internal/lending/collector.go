package lending

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
type Collector struct {
	store         Store
	ledgerClient  LedgerClient
	clock         simclock.Clock
	failDebitFunc func(loanID int64, attempt int) bool
}

func NewCollector(store Store, ledgerClient LedgerClient, clock simclock.Clock) *Collector {
	if clock == nil {
		clock = simclock.NewFixedClock(time.Now().UTC())
	}
	return &Collector{
		store:        store,
		ledgerClient: ledgerClient,
		clock:        clock,
	}
}

// SetFailDebitFunc configures a failure generator for bank debits (simulated debit failure rate).
func (c *Collector) SetFailDebitFunc(f func(loanID int64, attempt int) bool) {
	c.failDebitFunc = f
}

func (c *Collector) shouldDebitFail(loanID int64, attempt int) bool {
	if c.failDebitFunc != nil {
		return c.failDebitFunc(loanID, attempt)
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
		if !c.shouldDebitFail(l.ID, 0) {
			// Full auto-debit succeeds!
			disburseKey := fmt.Sprintf("loan_%d:full_pay", l.ID)
			err := c.ledgerClient.PostPrincipalRepayment(ctx, disburseKey, l.CustomerID, l.Principal)
			if err != nil {
				slog.Error("ledger principal repayment failed", "loan_id", l.ID, "error", err)
				errs = append(errs, fmt.Errorf("loan %d ledger principal repayment: %w", l.ID, err))
				continue
			}

			if err := c.store.UpdateLoanState(ctx, l.ID, StateClosed); err != nil {
				slog.Error("update loan state failed", "loan_id", l.ID, "error", err)
				errs = append(errs, fmt.Errorf("loan %d update state: %w", l.ID, err))
				continue
			}
			_ = c.store.ReduceExposure(ctx, l.CustomerID, l.Principal)

			payload, _ := json.Marshal(map[string]any{
				"event":     "loan.closed",
				"loan_id":   l.ID,
				"closed_at": asOf,
				"reason":    "paid_in_full_interest_free",
			})
			_ = c.store.AddOutboxEvent(ctx, "loan.events", fmt.Sprintf("%d", l.ID), payload)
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
				interest := s.InterestDue + s.CatchUpInterest
				installments[i] = Installment{
					LoanID:       l.ID,
					Seq:          s.Seq,
					DueDate:      s.DueDate,
					PrincipalDue: s.PrincipalDue,
					InterestDue:  interest,
					Status:       InstallmentScheduled,
					Source:       "run",
				}
			}

			if err := c.store.CreateInstallments(ctx, installments); err != nil {
				slog.Error("create installments failed", "loan_id", l.ID, "error", err)
				errs = append(errs, fmt.Errorf("loan %d create installments: %w", l.ID, err))
				continue
			}

			if err := c.store.UpdateLoanState(ctx, l.ID, StateActiveEMI); err != nil {
				slog.Error("update loan state failed", "loan_id", l.ID, "error", err)
				errs = append(errs, fmt.Errorf("loan %d update state: %w", l.ID, err))
				continue
			}

			payload, _ := json.Marshal(map[string]any{
				"event":             "loan.converted_to_emi",
				"loan_id":           l.ID,
				"catch_up_interest": catchUp,
				"tenor_months":      l.TenorMonths,
				"converted_at":      asOf,
			})
			_ = c.store.AddOutboxEvent(ctx, "loan.events", fmt.Sprintf("%d", l.ID), payload)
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
		loan, err := c.store.GetLoan(ctx, inst.LoanID)
		if err != nil {
			continue
		}
		if loan.State == StateDefaulted || loan.State == StateClosed || loan.State == StateCancelled {
			continue
		}

		dpd := int(asOf.Sub(inst.DueDate).Hours() / 24)
		if dpd < 0 {
			dpd = 0
		}

		// 1. Default at 90 DPD: write off all remaining unpaid principal on the loan
		if dpd >= 90 && inst.Status != InstallmentDefaulted {
			allInst, err := c.store.GetInstallmentsByLoan(ctx, loan.ID)
			var totalWriteOff money.Money
			if err == nil && len(allInst) > 0 {
				for _, in := range allInst {
					if in.Status != InstallmentPaid && in.Status != InstallmentDefaulted {
						totalWriteOff += in.PrincipalDue
						_ = c.store.UpdateInstallmentStatus(ctx, in.ID, InstallmentDefaulted, in.LateFeeCharged)
					}
				}
			} else {
				totalWriteOff = inst.PrincipalDue
				_ = c.store.UpdateInstallmentStatus(ctx, inst.ID, InstallmentDefaulted, inst.LateFeeCharged)
			}
			_ = c.store.UpdateLoanState(ctx, loan.ID, StateDefaulted)

			if totalWriteOff > 0 {
				writeOffKey := fmt.Sprintf("loan_%d:write_off", loan.ID)
				if err := c.ledgerClient.PostWriteOff(ctx, writeOffKey, loan.CustomerID, totalWriteOff); err != nil {
					errs = append(errs, fmt.Errorf("loan %d write off: %w", loan.ID, err))
				}
				_ = c.store.ReduceExposure(ctx, loan.CustomerID, totalWriteOff)
			}

			payload, _ := json.Marshal(map[string]any{
				"event":       "customer.defaulted",
				"loan_id":     loan.ID,
				"customer_id": loan.CustomerID,
				"dpd":         dpd,
				"as_of":       asOf,
			})
			_ = c.store.AddOutboxEvent(ctx, "bureau.furnish", loan.CustomerID, payload)
			processed++
			continue
		}

		// 2. Delinquency at 30 DPD
		if dpd >= 30 && loan.State != StateDelinquent && loan.State != StateDefaulted {
			_ = c.store.UpdateLoanState(ctx, loan.ID, StateDelinquent)
			payload, _ := json.Marshal(map[string]any{
				"event":       "customer.delinquent",
				"loan_id":     loan.ID,
				"customer_id": loan.CustomerID,
				"dpd":         dpd,
				"as_of":       asOf,
			})
			_ = c.store.AddOutboxEvent(ctx, "bureau.furnish", loan.CustomerID, payload)
		}

		// 3. Late fee at 5 DPD (flat Rs 100 once per installment per Spec Section 2.6)
		lateFeeCharged := inst.LateFeeCharged
		if dpd >= 5 && !inst.LateFeeCharged {
			feeKey := fmt.Sprintf("inst_%d:late_fee", inst.ID)
			lateFee := money.FromPaise(10000) // Rs 100 = 10000 paise
			_ = c.ledgerClient.PostLateFee(ctx, feeKey, lateFee)
			lateFeeCharged = true

			payload, _ := json.Marshal(map[string]any{
				"event":          "installment.late",
				"installment_id": inst.ID,
				"loan_id":        loan.ID,
				"late_fee":       lateFee,
				"dpd":            dpd,
			})
			_ = c.store.AddOutboxEvent(ctx, "installment.events", fmt.Sprintf("%d", loan.ID), payload)
		}

		// 4. Collection Attempts: Day 0, +1, +3, +5
		isAttemptDay := (dpd == 0 || dpd == 1 || dpd == 3 || dpd == 5)
		if !isAttemptDay && (inst.Status == InstallmentRetrying || inst.Status == InstallmentLate) {
			// On intermediate days (or after day +5), maintain status without spamming retries
			continue
		}
		if dpd == 0 && inst.Status == InstallmentRetrying {
			continue
		}

		attempt := 1
		switch {
		case dpd >= 5:
			attempt = 4
		case dpd >= 3:
			attempt = 3
		case dpd >= 1:
			attempt = 2
		default:
			attempt = 1
		}

		if !c.shouldDebitFail(loan.ID, attempt) {
			// Debit succeeds!
			collectionKey := fmt.Sprintf("inst_%d:attempt_%d", inst.ID, attempt)
			err := c.ledgerClient.PostCollection(ctx, collectionKey, loan.CustomerID, inst.PrincipalDue, inst.InterestDue)
			if err != nil {
				slog.Error("ledger collection posting failed", "installment_id", inst.ID, "error", err)
				errs = append(errs, fmt.Errorf("inst %d ledger collection: %w", inst.ID, err))
				continue
			}

			_ = c.store.RecordPayment(ctx, Payment{
				InstallmentID: inst.ID,
				Attempt:       attempt,
				Amount:        inst.PrincipalDue + inst.InterestDue,
				CreatedAt:     asOf,
				Source:        "run",
			})

			_ = c.store.ReduceExposure(ctx, loan.CustomerID, inst.PrincipalDue)
			_ = c.store.UpdateInstallmentStatus(ctx, inst.ID, InstallmentPaid, lateFeeCharged)

			payload, _ := json.Marshal(map[string]any{
				"event":          "installment.collected",
				"installment_id": inst.ID,
				"loan_id":        loan.ID,
				"attempt":        attempt,
				"amount":         inst.PrincipalDue + inst.InterestDue,
				"as_of":          asOf,
			})
			_ = c.store.AddOutboxEvent(ctx, "installment.events", fmt.Sprintf("%d", loan.ID), payload)

			// Check if all installments for loan are now paid
			allInst, err := c.store.GetInstallmentsByLoan(ctx, loan.ID)
			if err == nil {
				allPaid := true
				for _, in := range allInst {
					if in.ID == inst.ID {
						continue
					}
					if in.Status != InstallmentPaid {
						allPaid = false
						break
					}
				}
				if allPaid {
					_ = c.store.UpdateLoanState(ctx, loan.ID, StateClosed)
					closePayload, _ := json.Marshal(map[string]any{
						"event":     "loan.closed",
						"loan_id":   loan.ID,
						"closed_at": asOf,
						"reason":    "all_installments_paid",
					})
					_ = c.store.AddOutboxEvent(ctx, "loan.events", fmt.Sprintf("%d", loan.ID), closePayload)
				}
			}
		} else {
			// Debit fails
			newStatus := InstallmentRetrying
			if dpd >= 5 {
				newStatus = InstallmentLate
			}
			_ = c.store.UpdateInstallmentStatus(ctx, inst.ID, newStatus, lateFeeCharged)

			failPayload, _ := json.Marshal(map[string]any{
				"event":          "installment.failed",
				"installment_id": inst.ID,
				"loan_id":        loan.ID,
				"attempt":        attempt,
				"dpd":            dpd,
				"as_of":          asOf,
			})
			_ = c.store.AddOutboxEvent(ctx, "installment.events", fmt.Sprintf("%d", loan.ID), failPayload)
		}
		processed++
	}
	return processed, errors.Join(errs...)
}

// Step performs a single collection and conversion sweep as of timestamp asOf.
func (c *Collector) Step(ctx context.Context, asOf time.Time) error {
	if _, err := c.ProcessFreePeriodEnd(ctx, asOf); err != nil {
		return err
	}
	if _, err := c.ProcessDueInstallments(ctx, asOf); err != nil {
		return err
	}
	return nil
}

// FastForward advances simulated time from currentSim to targetTime,
// processing all due items in strict chronological order per Spec Section 9:
// "When time moves in a large step... process due items in chronological order
// and evaluate each as of its own due timestamp, not the current clock.
// Catch-up interest, late fees and delinquency must give the same result whether the clock ran slowly or jumped."
func (c *Collector) FastForward(ctx context.Context, targetTime time.Time) error {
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
		if err := c.Step(ctx, cur); err != nil {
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
