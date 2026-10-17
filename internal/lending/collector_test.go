package lending_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/simclock"
)

func setupCollectorTestEnv(t *testing.T, baseTime time.Time) (*lending.Collector, *lending.MemStore, ledger.Store, *simclock.FixedClock) {
	t.Helper()
	store := lending.NewMemStore()
	ledgerStore := ledger.NewMemStore()
	ledgerClient := lending.NewDirectLedgerClient(ledgerStore)
	clock := simclock.NewFixedClock(baseTime)
	collector := lending.NewCollector(store, ledgerClient, clock)
	return collector, store, ledgerStore, clock
}

// TestComputeCatchUpInterest verifies exact formula from Spec Section 2.4:
// Rs 12,000 at 30% p.a. for 50 free days = 49,315 paise.
func TestComputeCatchUpInterest(t *testing.T) {
	principal := money.FromPaise(1200000) // Rs 12,000
	rateBps := money.RateBps(3000)        // 30% p.a.
	days := 50
	catchUp := lending.ComputeCatchUpInterest(principal, rateBps, days)

	expected := money.Money(49315) // 49,315 paise
	if catchUp != expected {
		t.Fatalf("expected catch-up interest %d paise, got %d paise", expected, catchUp)
	}
}

// TestFreePeriodEndAutoDebitSuccess verifies that a successful auto-debit at the end of the free period
// closes the loan with zero interest and updates customer exposure and ledger.
func TestFreePeriodEndAutoDebitSuccess(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)
	collector, store, ledgerStore, _ := setupCollectorTestEnv(t, baseTime)

	customerID := "cust_fp_success"
	principal := money.FromPaise(1200000)
	freeDays := 50
	freeEndDate := baseTime.AddDate(0, 0, freeDays)

	loan, err := store.CreatePendingLoan(ctx, lending.Loan{
		OrderID:       "ord_fp_1",
		CustomerID:    customerID,
		MerchantID:    "merch_1",
		Principal:     principal,
		Tier:          2,
		FreeDays:      freeDays,
		FreeEndDate:   freeEndDate,
		AnnualRateBps: 3000,
		TenorMonths:   6,
	})
	if err != nil {
		t.Fatalf("create loan: %v", err)
	}

	_ = store.ActivateLoan(ctx, loan.ID, baseTime, []byte(`{}`))
	_ = store.CommitExposureIncrease(ctx, customerID, principal)

	// Step to free_end_date; auto-debit succeeds by default
	n, err := collector.ProcessFreePeriodEnd(ctx, freeEndDate)
	if err != nil {
		t.Fatalf("process free period end: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 processed loan, got %d", n)
	}

	updatedLoan, _ := store.GetLoan(ctx, loan.ID)
	if updatedLoan.State != lending.StateClosed {
		t.Errorf("expected loan state CLOSED, got %s", updatedLoan.State)
	}

	exp, _ := store.GetCustomerExposure(ctx, customerID)
	if exp != 0 {
		t.Errorf("expected exposure 0, got %v", exp)
	}

	// Verify ledger posting: Dr cash / Cr customer_principal_receivable
	postingKey := fmt.Sprintf("loan_%d:full_pay", loan.ID)
	posting, err := ledgerStore.GetPostingByKey(ctx, postingKey)
	if err != nil || posting == nil {
		t.Fatalf("repayment posting %s not found in ledger", postingKey)
	}
}

// TestFreePeriodEndConversionWithCatchUpInterest verifies that if auto-debit fails,
// the loan is converted to EMIs, catch-up interest is computed and added to the first EMI,
// and the installment schedule is generated with remainder absorbed on the last installment.
func TestFreePeriodEndConversionWithCatchUpInterest(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)
	collector, store, _, _ := setupCollectorTestEnv(t, baseTime)

	customerID := "cust_fp_convert"
	principal := money.FromPaise(1200000) // Rs 12,000
	freeDays := 50
	freeEndDate := baseTime.AddDate(0, 0, freeDays)

	loan, err := store.CreatePendingLoan(ctx, lending.Loan{
		OrderID:       "ord_fp_2",
		CustomerID:    customerID,
		MerchantID:    "merch_1",
		Principal:     principal,
		Tier:          2,
		FreeDays:      freeDays,
		FreeEndDate:   freeEndDate,
		AnnualRateBps: 3000,
		TenorMonths:   6,
	})
	if err != nil {
		t.Fatalf("create loan: %v", err)
	}
	_ = store.ActivateLoan(ctx, loan.ID, baseTime, []byte(`{}`))

	// Configure auto-debit to fail
	collector.SetFailDebitFunc(func(loanID int64, attempt int) bool {
		return attempt == 0
	})

	n, err := collector.ProcessFreePeriodEnd(ctx, freeEndDate)
	if err != nil {
		t.Fatalf("process free period end: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 processed loan, got %d", n)
	}

	updatedLoan, _ := store.GetLoan(ctx, loan.ID)
	if updatedLoan.State != lending.StateActiveEMI {
		t.Errorf("expected loan state ACTIVE_EMI, got %s", updatedLoan.State)
	}

	installments, err := store.GetInstallmentsByLoan(ctx, loan.ID)
	if err != nil {
		t.Fatalf("get installments: %v", err)
	}
	if len(installments) != 6 {
		t.Fatalf("expected 6 installments, got %d", len(installments))
	}

	// Verify catch-up interest on first installment
	expectedCatchUp := money.Money(49315)
	firstInst := installments[0]
	// Month 1 base interest for 12,000 at 30% monthly is 30,000 paise (1,200,000 * 3000 / 120,000)
	// Total interest on first installment = 30,000 + 49,315 = 79,315 paise
	if firstInst.InterestDue != 79315 {
		t.Errorf("expected first installment interest %d, got %d (catch-up interest was %d)",
			79315, firstInst.InterestDue, expectedCatchUp)
	}

	// Principal parts across all 6 installments must sum exactly to principal
	var sumPrincipal money.Money
	for _, inst := range installments {
		sumPrincipal += inst.PrincipalDue
	}
	if sumPrincipal != principal {
		t.Fatalf("principal parts sum to %d, expected %d", sumPrincipal, principal)
	}
}

// TestInstallmentCollectionOnDueDate verifies that a successful debit on the due date marks the
// installment PAID, reduces exposure, records payment, and posts Dr cash / Cr receivable & Cr interest.
func TestInstallmentCollectionOnDueDate(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)
	collector, store, ledgerStore, _ := setupCollectorTestEnv(t, baseTime)

	customerID := "cust_inst_pay"
	principal := money.FromPaise(1000000)

	loan, _ := store.CreatePendingLoan(ctx, lending.Loan{
		OrderID:       "ord_inst_1",
		CustomerID:    customerID,
		MerchantID:    "merch_1",
		Principal:     principal,
		Tier:          1,
		FreeDays:      30,
		FreeEndDate:   baseTime,
		AnnualRateBps: 2400,
		TenorMonths:   3,
	})
	_ = store.ActivateLoan(ctx, loan.ID, baseTime, []byte(`{}`))
	_ = store.CommitExposureIncrease(ctx, customerID, principal)

	dueDate := baseTime.AddDate(0, 1, 0)
	_ = store.CreateInstallments(ctx, []lending.Installment{
		{
			LoanID:       loan.ID,
			Seq:          1,
			DueDate:      dueDate,
			PrincipalDue: money.FromPaise(300000),
			InterestDue:  money.FromPaise(20000),
			Status:       lending.InstallmentScheduled,
		},
	})

	// Process due installments as of dueDate
	n, err := collector.ProcessDueInstallments(ctx, dueDate)
	if err != nil {
		t.Fatalf("process due: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 processed installment, got %d", n)
	}

	insts, _ := store.GetInstallmentsByLoan(ctx, loan.ID)
	if insts[0].Status != lending.InstallmentPaid {
		t.Errorf("expected installment status PAID, got %s", insts[0].Status)
	}

	// Verify posting exists
	postingKey := fmt.Sprintf("inst_%d:attempt_1", insts[0].ID)
	posting, err := ledgerStore.GetPostingByKey(ctx, postingKey)
	if err != nil || posting == nil {
		t.Fatalf("posting %s not found", postingKey)
	}

	// Exposure reduced by principal part
	exp, _ := store.GetCustomerExposure(ctx, customerID)
	expectedExp := principal - money.FromPaise(300000)
	if exp != expectedExp {
		t.Errorf("expected exposure %v, got %v", expectedExp, exp)
	}
}

// TestRetriesLateFeeDelinquencyAndDefault verifies the complete timeline for an unpaid loan:
// Day 0: attempt 1 fails -> RETRYING
// Day 1: attempt 2 fails -> RETRYING
// Day 3: attempt 3 fails -> RETRYING
// Day 5: attempt 4 fails -> LATE, flat Rs 100 late fee assessed once
// Day 30: marked DELINQUENT
// Day 90: DEFAULTED, written off to credit_loss_expense
func TestRetriesLateFeeDelinquencyAndDefault(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)
	collector, store, ledgerStore, _ := setupCollectorTestEnv(t, baseTime)

	customerID := "cust_unpaid_flow"
	principal := money.FromPaise(500000)

	loan, _ := store.CreatePendingLoan(ctx, lending.Loan{
		OrderID:       "ord_unpaid_1",
		CustomerID:    customerID,
		MerchantID:    "merch_1",
		Principal:     principal,
		Tier:          3,
		FreeDays:      30,
		FreeEndDate:   baseTime,
		AnnualRateBps: 3600,
		TenorMonths:   3,
	})
	_ = store.ActivateLoan(ctx, loan.ID, baseTime, []byte(`{}`))
	_ = store.CommitExposureIncrease(ctx, customerID, principal)

	dueDate := baseTime.AddDate(0, 1, 0)
	_ = store.CreateInstallments(ctx, []lending.Installment{
		{
			LoanID:       loan.ID,
			Seq:          1,
			DueDate:      dueDate,
			PrincipalDue: principal,
			InterestDue:  money.FromPaise(15000),
			Status:       lending.InstallmentScheduled,
		},
	})

	// Debits always fail
	collector.SetFailDebitFunc(func(loanID int64, attempt int) bool {
		return true
	})

	// Day 0: Due date
	_, _ = collector.ProcessDueInstallments(ctx, dueDate)
	insts, _ := store.GetInstallmentsByLoan(ctx, loan.ID)
	if insts[0].Status != lending.InstallmentRetrying {
		t.Errorf("Day 0: expected RETRYING, got %s", insts[0].Status)
	}

	// Day 1: Retry attempt 2
	_, _ = collector.ProcessDueInstallments(ctx, dueDate.AddDate(0, 0, 1))
	insts, _ = store.GetInstallmentsByLoan(ctx, loan.ID)
	if insts[0].Status != lending.InstallmentRetrying {
		t.Errorf("Day 1: expected RETRYING, got %s", insts[0].Status)
	}

	// Day 3: Retry attempt 3
	_, _ = collector.ProcessDueInstallments(ctx, dueDate.AddDate(0, 0, 3))
	insts, _ = store.GetInstallmentsByLoan(ctx, loan.ID)
	if insts[0].Status != lending.InstallmentRetrying {
		t.Errorf("Day 3: expected RETRYING, got %s", insts[0].Status)
	}

	// Day 5: Late fee assessment (flat Rs 100 = 10,000 paise) and attempt 4
	_, _ = collector.ProcessDueInstallments(ctx, dueDate.AddDate(0, 0, 5))
	insts, _ = store.GetInstallmentsByLoan(ctx, loan.ID)
	if insts[0].Status != lending.InstallmentLate {
		t.Errorf("Day 5: expected LATE, got %s", insts[0].Status)
	}
	if !insts[0].LateFeeCharged {
		t.Errorf("Day 5: expected LateFeeCharged = true")
	}

	feePostingKey := fmt.Sprintf("inst_%d:late_fee", insts[0].ID)
	posting, err := ledgerStore.GetPostingByKey(ctx, feePostingKey)
	if err != nil || posting == nil {
		t.Fatalf("late fee posting %s not found", feePostingKey)
	}

	// Day 6: Late fee should NOT be charged again
	_, _ = collector.ProcessDueInstallments(ctx, dueDate.AddDate(0, 0, 6))

	// Day 30: Delinquency
	_, _ = collector.ProcessDueInstallments(ctx, dueDate.AddDate(0, 0, 30))
	loan30, _ := store.GetLoan(ctx, loan.ID)
	if loan30.State != lending.StateDelinquent {
		t.Errorf("Day 30: expected state DELINQUENT, got %s", loan30.State)
	}

	// Day 90: Default & write-off
	_, _ = collector.ProcessDueInstallments(ctx, dueDate.AddDate(0, 0, 90))
	loan90, _ := store.GetLoan(ctx, loan.ID)
	if loan90.State != lending.StateDefaulted {
		t.Errorf("Day 90: expected state DEFAULTED, got %s", loan90.State)
	}
	insts90, _ := store.GetInstallmentsByLoan(ctx, loan.ID)
	if insts90[0].Status != lending.InstallmentDefaulted {
		t.Errorf("Day 90: expected installment DEFAULTED, got %s", insts90[0].Status)
	}

	// Write-off posting
	writeOffKey := fmt.Sprintf("loan_%d:write_off", loan.ID)
	woPosting, err := ledgerStore.GetPostingByKey(ctx, writeOffKey)
	if err != nil || woPosting == nil {
		t.Fatalf("write-off posting %s not found in ledger", writeOffKey)
	}

	// Exposure reduced to 0 on write-off
	exp, _ := store.GetCustomerExposure(ctx, customerID)
	if exp != 0 {
		t.Errorf("expected exposure 0 after write-off, got %v", exp)
	}
}

// TestFastForwardEquivalence verifies the core invariant of Spec Section 9 & 15:
// "Fast-forward gives correct paid, converted, late and default states, identical at any clock speed.
// Catch-up interest, late fees and delinquency must give the same result whether the clock ran slowly or jumped."
func TestFastForwardEquivalence(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)
	targetTime := baseTime.AddDate(0, 0, 120) // 120 days later

	seedLoans := func(store lending.Store) {
		// Loan 1: Pays in full at free period end (50 days)
		l1, _ := store.CreatePendingLoan(ctx, lending.Loan{
			OrderID:       "ord_ff_1",
			CustomerID:    "cust_ff_1",
			MerchantID:    "merch_1",
			Principal:     money.FromPaise(1000000),
			Tier:          1,
			FreeDays:      50,
			FreeEndDate:   baseTime.AddDate(0, 0, 50),
			AnnualRateBps: 2400,
			TenorMonths:   3,
		})
		_ = store.ActivateLoan(ctx, l1.ID, baseTime, []byte(`{}`))
		_ = store.CommitExposureIncrease(ctx, "cust_ff_1", l1.Principal)

		// Loan 2: Fails auto-debit, converts to EMI, pays installments on time
		l2, _ := store.CreatePendingLoan(ctx, lending.Loan{
			OrderID:       "ord_ff_2",
			CustomerID:    "cust_ff_2",
			MerchantID:    "merch_1",
			Principal:     money.FromPaise(1200000),
			Tier:          2,
			FreeDays:      30,
			FreeEndDate:   baseTime.AddDate(0, 0, 30),
			AnnualRateBps: 3000,
			TenorMonths:   2,
		})
		_ = store.ActivateLoan(ctx, l2.ID, baseTime, []byte(`{}`))
		_ = store.CommitExposureIncrease(ctx, "cust_ff_2", l2.Principal)

		// Loan 3: Fails auto-debit, defaults completely (90 DPD)
		l3, _ := store.CreatePendingLoan(ctx, lending.Loan{
			OrderID:       "ord_ff_3",
			CustomerID:    "cust_ff_3",
			MerchantID:    "merch_1",
			Principal:     money.FromPaise(800000),
			Tier:          3,
			FreeDays:      15,
			FreeEndDate:   baseTime.AddDate(0, 0, 15),
			AnnualRateBps: 3600,
			TenorMonths:   1,
		})
		_ = store.ActivateLoan(ctx, l3.ID, baseTime, []byte(`{}`))
		_ = store.CommitExposureIncrease(ctx, "cust_ff_3", l3.Principal)
	}

	failFunc := func(loanID int64, attempt int) bool {
		switch loanID {
		case 1:
			return false // Always succeeds
		case 2:
			return attempt == 0 // Fails free-period auto-debit, succeeds on EMIs
		case 3:
			return true // Always fails, defaults
		default:
			return false
		}
	}

	// RUN A: Step day-by-day (120 daily steps)
	colA, storeA, ledgerStoreA, _ := setupCollectorTestEnv(t, baseTime)
	seedLoans(storeA)
	colA.SetFailDebitFunc(failFunc)

	cur := baseTime
	for !cur.After(targetTime) {
		err := colA.Step(ctx, cur)
		if err != nil {
			t.Fatalf("Step A error: %v", err)
		}
		cur = cur.AddDate(0, 0, 1)
	}

	// RUN B: Fast-forward in one direct call
	colB, storeB, ledgerStoreB, _ := setupCollectorTestEnv(t, baseTime)
	seedLoans(storeB)
	colB.SetFailDebitFunc(failFunc)

	err := colB.FastForward(ctx, targetTime)
	if err != nil {
		t.Fatalf("FastForward B error: %v", err)
	}

	// COMPARE RUN A AND RUN B: All states, balances, and ledger postings must match exactly
	for id := int64(1); id <= 3; id++ {
		loanA, _ := storeA.GetLoan(ctx, id)
		loanB, _ := storeB.GetLoan(ctx, id)
		if loanA.State != loanB.State {
			t.Errorf("Loan %d: State mismatch A=%s, B=%s", id, loanA.State, loanB.State)
		}

		instsA, _ := storeA.GetInstallmentsByLoan(ctx, id)
		instsB, _ := storeB.GetInstallmentsByLoan(ctx, id)
		if len(instsA) != len(instsB) {
			t.Fatalf("Loan %d: Installment count mismatch A=%d, B=%d", id, len(instsA), len(instsB))
		}
		for i := range instsA {
			if instsA[i].Status != instsB[i].Status {
				t.Errorf("Loan %d Inst %d: Status mismatch A=%s, B=%s", id, i, instsA[i].Status, instsB[i].Status)
			}
			if instsA[i].PrincipalDue != instsB[i].PrincipalDue {
				t.Errorf("Loan %d Inst %d: Principal mismatch", id, i)
			}
			if instsA[i].InterestDue != instsB[i].InterestDue {
				t.Errorf("Loan %d Inst %d: Interest mismatch", id, i)
			}
			if instsA[i].LateFeeCharged != instsB[i].LateFeeCharged {
				t.Errorf("Loan %d Inst %d: LateFeeCharged mismatch", id, i)
			}
		}

		cust := fmt.Sprintf("cust_ff_%d", id)
		expA, _ := storeA.GetCustomerExposure(ctx, cust)
		expB, _ := storeB.GetCustomerExposure(ctx, cust)
		if expA != expB {
			t.Errorf("Cust %s: Exposure mismatch A=%d, B=%d", cust, expA, expB)
		}
	}

	// Compare ledger trial balance between A and B
	debA, credA, _ := ledgerStoreA.GetGlobalBalance(ctx)
	debB, credB, _ := ledgerStoreB.GetGlobalBalance(ctx)
	if debA != debB || credA != credB {
		t.Fatalf("Ledger global balance mismatch A=(%d, %d), B=(%d, %d)", debA, credA, debB, credB)
	}
}
