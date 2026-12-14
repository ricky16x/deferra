package lending_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	ledgerpkg "github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/simclock"
)

// recordingLedgerClient is idempotent on the posting key, like the real ledger.
type recordingLedgerClient struct {
	returnCalls    []returnCall
	failNextReturn bool
}

type returnCall struct {
	key              string
	customerID       string
	merchantID       string
	principalReduced money.Money
	excessRefund     money.Money
	clawback         money.Money
	mdrReversal      money.Money
}

func (r *recordingLedgerClient) PostDisbursement(ctx context.Context, key, customerID, merchantID string, financed, payout, mdr money.Money) error {
	return nil
}

func (r *recordingLedgerClient) PostCollection(ctx context.Context, key, customerID string, principal, interest money.Money) error {
	return nil
}

func (r *recordingLedgerClient) PostPrincipalRepayment(ctx context.Context, key, customerID string, amount money.Money) error {
	return nil
}

func (r *recordingLedgerClient) PostInterestCollection(ctx context.Context, key, customerID string, interest money.Money) error {
	return nil
}

func (r *recordingLedgerClient) PostLateFee(ctx context.Context, key string, fee money.Money) error {
	return nil
}

func (r *recordingLedgerClient) PostWriteOff(ctx context.Context, key, customerID string, principal money.Money) error {
	return nil
}

func (r *recordingLedgerClient) PostReturn(ctx context.Context, key, customerID, merchantID string, principalReduced, excessRefund, clawback, mdrReversal money.Money) error {
	if r.failNextReturn {
		r.failNextReturn = false
		return errors.New("ledger unavailable")
	}
	for _, c := range r.returnCalls {
		if c.key == key {
			return nil
		}
	}
	r.returnCalls = append(r.returnCalls, returnCall{
		key:              key,
		customerID:       customerID,
		merchantID:       merchantID,
		principalReduced: principalReduced,
		excessRefund:     excessRefund,
		clawback:         clawback,
		mdrReversal:      mdrReversal,
	})
	return nil
}

func setupReturnService(t *testing.T) (*lending.Service, lending.Store, *recordingLedgerClient, simclock.Clock) {
	t.Helper()
	store := lending.NewMemStore()
	ledger := &recordingLedgerClient{}
	clock := simclock.NewFixedClock(time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC))
	svc := lending.NewService(store, ledger, clock)
	return svc, store, ledger, clock
}

func createTestLoan(t *testing.T, store lending.Store, state string, principal money.Money) *lending.Loan {
	t.Helper()
	ctx := context.Background()

	_ = store.CreateMerchant(ctx, lending.Merchant{
		ID:     "merch_test_1",
		Name:   "Test Electronics",
		Secret: "secret_123",
	})

	_ = store.CreateOrder(ctx, lending.Order{
		OrderID:    "ord_return_1",
		MerchantID: "merch_test_1",
		CustomerID: "cust_return_1",
		Amount:     principal,
		Status:     lending.OrderStatusFunded,
	})

	_ = store.CreateOffer(ctx, lending.Offer{
		ID:         "off_return_1",
		OrderID:    "ord_return_1",
		DecisionID: 101,
		Status:     lending.OfferStatusAccepted,
	})

	disbursed := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	loan := lending.Loan{
		OrderID:       "ord_return_1",
		CustomerID:    "cust_return_1",
		MerchantID:    "merch_test_1",
		Principal:     principal,
		Tier:          2,
		FreeDays:      45,
		FreeEndDate:   time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
		AnnualRateBps: 3600, // 36%
		TenorMonths:   3,
		State:         lending.StatePendingFunding,
		DisbursedAt:   &disbursed,
	}
	created, err := store.CreatePendingLoan(ctx, loan)
	if err != nil {
		t.Fatalf("failed to create pending loan: %v", err)
	}

	_ = store.UpdateLoanPrincipalAndState(ctx, created.ID, principal, state)
	created.State = state

	_ = store.CommitExposureIncrease(ctx, "cust_return_1", principal)

	return created
}

// TestReturnDuringInterestFree_FullReturn verifies:
// Full return cancels the loan with zero interest and reduces exposure to zero.
func TestReturnDuringInterestFree_FullReturn(t *testing.T) {
	svc, store, ledger, _ := setupReturnService(t)
	ctx := context.Background()

	loan := createTestLoan(t, store, lending.StateActiveInterestFree, money.FromPaise(1200000)) // Rs 12,000

	resp, err := svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_full_free_1",
		Amount:   money.FromPaise(1200000),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.LoanState != lending.StateCancelled {
		t.Errorf("expected state CANCELLED, got %s", resp.LoanState)
	}
	if resp.NewPrincipal != 0 {
		t.Errorf("expected new principal 0, got %d", resp.NewPrincipal)
	}
	if resp.PrincipalReduced != money.FromPaise(1200000) {
		t.Errorf("expected principal reduced 1200000, got %d", resp.PrincipalReduced)
	}
	if resp.ExcessRefund != 0 {
		t.Errorf("expected excess refund 0, got %d", resp.ExcessRefund)
	}

	// Verify ledger posting balances:
	// R = 12,000
	// MDR = 4% -> 480
	// Clawback = 11,520
	// P = 12,000, E = 0
	if len(ledger.returnCalls) != 1 {
		t.Fatalf("expected 1 ledger return call, got %d", len(ledger.returnCalls))
	}
	c := ledger.returnCalls[0]
	if c.mdrReversal != money.FromPaise(48000) {
		t.Errorf("expected mdrReversal 48000, got %d", c.mdrReversal)
	}
	if c.clawback != money.FromPaise(1152000) {
		t.Errorf("expected clawback 1152000, got %d", c.clawback)
	}
	if c.clawback+c.mdrReversal != c.principalReduced+c.excessRefund {
		t.Errorf("ledger posting does not balance: debits %d != credits %d", c.clawback+c.mdrReversal, c.principalReduced+c.excessRefund)
	}

	// Verify loan cancelled outbox event
	events, _ := store.GetOutboxEvents(ctx, "loan.events")
	foundCancel := false
	for _, e := range events {
		if fmt.Sprintf("%d", loan.ID) == e.EventKey {
			foundCancel = true
		}
	}
	if !foundCancel {
		t.Errorf("expected loan.events outbox event for cancelled loan")
	}
}

// TestReturnDuringInterestFree_PartialReturn verifies:
// Partial return reduces outstanding principal so interest accrues on lower balance from then on.
func TestReturnDuringInterestFree_PartialReturn(t *testing.T) {
	svc, store, ledger, _ := setupReturnService(t)
	ctx := context.Background()

	loan := createTestLoan(t, store, lending.StateActiveInterestFree, money.FromPaise(1000000)) // Rs 10,000

	resp, err := svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_part_free_1",
		Amount:   money.FromPaise(400000), // Rs 4,000 return
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.LoanState != lending.StateActiveInterestFree {
		t.Errorf("expected state ACTIVE_INTEREST_FREE, got %s", resp.LoanState)
	}
	if resp.NewPrincipal != money.FromPaise(600000) {
		t.Errorf("expected new principal 600000, got %d", resp.NewPrincipal)
	}
	if resp.PrincipalReduced != money.FromPaise(400000) {
		t.Errorf("expected principal reduced 400000, got %d", resp.PrincipalReduced)
	}

	// Verify updated loan in store
	updated, err := store.GetLoan(ctx, loan.ID)
	if err != nil {
		t.Fatalf("failed to get updated loan: %v", err)
	}
	if updated.Principal != money.FromPaise(600000) {
		t.Errorf("stored principal not updated: want 600000, got %d", updated.Principal)
	}

	// Check ledger split: 4000 * 4% = 160, clawback = 3840
	c := ledger.returnCalls[0]
	if c.mdrReversal != money.FromPaise(16000) {
		t.Errorf("expected mdrReversal 16000, got %d", c.mdrReversal)
	}
	if c.clawback != money.FromPaise(384000) {
		t.Errorf("expected clawback 384000, got %d", c.clawback)
	}
	if c.clawback+c.mdrReversal != c.principalReduced+c.excessRefund {
		t.Errorf("ledger posting unbalanced")
	}
}

// TestReturnAfterConversion_PartialWithScheduleRegeneration verifies:
// Schedule is regenerated over remaining tenor at same annual rate, preserving catch-up interest.
func TestReturnAfterConversion_PartialWithScheduleRegeneration(t *testing.T) {
	svc, store, ledger, _ := setupReturnService(t)
	ctx := context.Background()

	loan := createTestLoan(t, store, lending.StateActiveEMI, money.FromPaise(1200000))

	// Create 3 installments: each with 4,000 principal due + interest
	insts := []lending.Installment{
		{
			LoanID:       loan.ID,
			Seq:          1,
			DueDate:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			PrincipalDue: money.FromPaise(400000),
			InterestDue:  money.FromPaise(45000), // includes catch-up
			Status:       lending.InstallmentScheduled,
		},
		{
			LoanID:       loan.ID,
			Seq:          2,
			DueDate:      time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			PrincipalDue: money.FromPaise(400000),
			InterestDue:  money.FromPaise(20000),
			Status:       lending.InstallmentScheduled,
		},
		{
			LoanID:       loan.ID,
			Seq:          3,
			DueDate:      time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
			PrincipalDue: money.FromPaise(400000),
			InterestDue:  money.FromPaise(10000),
			Status:       lending.InstallmentScheduled,
		},
	}
	_ = store.CreateInstallments(ctx, insts)

	// Return Rs 6,000 (reduces outstanding principal from 12,000 to 6,000)
	resp, err := svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_conv_part_1",
		Amount:   money.FromPaise(600000),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.LoanState != lending.StateActiveEMI {
		t.Errorf("expected state ACTIVE_EMI, got %s", resp.LoanState)
	}
	if resp.NewPrincipal != money.FromPaise(600000) {
		t.Errorf("expected new principal 600000, got %d", resp.NewPrincipal)
	}

	// Verify updated installments in store
	updatedInsts, err := store.GetInstallmentsByLoan(ctx, loan.ID)
	if err != nil {
		t.Fatalf("failed to get installments: %v", err)
	}
	var totalPrincipal money.Money
	for _, in := range updatedInsts {
		totalPrincipal += in.PrincipalDue
	}
	if totalPrincipal != money.FromPaise(600000) {
		t.Errorf("expected regenerated principal parts to sum exactly to 600000, got %d", totalPrincipal)
	}

	// Debits and credits balance in ledger
	c := ledger.returnCalls[0]
	if c.clawback+c.mdrReversal != c.principalReduced+c.excessRefund {
		t.Errorf("ledger out of balance")
	}
}

// TestReturnAfterConversion_ExcessRefund verifies:
// Return amount exceeding outstanding principal refunds the excess to the customer.
func TestReturnAfterConversion_ExcessRefund(t *testing.T) {
	svc, store, ledger, _ := setupReturnService(t)
	ctx := context.Background()

	loan := createTestLoan(t, store, lending.StateActiveEMI, money.FromPaise(1000000))

	// Customer already paid 1st and 2nd installments, only 1 unpaid installment of Rs 3,000 remains
	insts := []lending.Installment{
		{
			LoanID:       loan.ID,
			Seq:          1,
			DueDate:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			PrincipalDue: money.FromPaise(350000),
			Status:       lending.InstallmentPaid,
		},
		{
			LoanID:       loan.ID,
			Seq:          2,
			DueDate:      time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			PrincipalDue: money.FromPaise(350000),
			Status:       lending.InstallmentPaid,
		},
		{
			LoanID:       loan.ID,
			Seq:          3,
			DueDate:      time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
			PrincipalDue: money.FromPaise(300000),
			Status:       lending.InstallmentScheduled,
		},
	}
	_ = store.CreateInstallments(ctx, insts)

	// Return is for full original order of Rs 10,000.
	// Current outstanding principal is only 3,000.
	// P = 3,000, E = 7,000 excess refund to customer.
	resp, err := svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_excess_1",
		Amount:   money.FromPaise(1000000),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.LoanState != lending.StateClosed {
		t.Errorf("expected loan state CLOSED, got %s", resp.LoanState)
	}
	if resp.PrincipalReduced != money.FromPaise(300000) {
		t.Errorf("expected principal reduced 300000, got %d", resp.PrincipalReduced)
	}
	if resp.ExcessRefund != money.FromPaise(700000) {
		t.Errorf("expected excess refund 700000, got %d", resp.ExcessRefund)
	}

	// Ledger check:
	// R = 10,000 -> MDR reversal = 400, Clawback = 9,600
	// P = 3,000 (Cr customer_principal_receivable)
	// E = 7,000 (Cr cash)
	// Total Dr = 9,600 + 400 = 10,000. Total Cr = 3,000 + 7,000 = 10,000.
	c := ledger.returnCalls[0]
	if c.clawback != money.FromPaise(960000) {
		t.Errorf("clawback: want 960000, got %d", c.clawback)
	}
	if c.mdrReversal != money.FromPaise(40000) {
		t.Errorf("mdrReversal: want 40000, got %d", c.mdrReversal)
	}
	if c.excessRefund != money.FromPaise(700000) {
		t.Errorf("excessRefund: want 700000, got %d", c.excessRefund)
	}
	if c.clawback+c.mdrReversal != c.principalReduced+c.excessRefund {
		t.Errorf("unbalanced ledger posting")
	}
}

// TestReturnIdempotency verifies:
// Re-submitting the same return_id returns the existing response and does not apply duplicate reductions.
func TestReturnIdempotency(t *testing.T) {
	svc, store, ledger, _ := setupReturnService(t)
	ctx := context.Background()

	loan := createTestLoan(t, store, lending.StateActiveInterestFree, money.FromPaise(1000000))

	req := lending.ProcessReturnRequest{
		ReturnID: "ret_idem_1",
		Amount:   money.FromPaise(300000),
	}

	resp1, err := svc.ProcessReturn(ctx, loan.ID, req)
	if err != nil {
		t.Fatalf("first call failed: %v", err)
	}

	resp2, err := svc.ProcessReturn(ctx, loan.ID, req)
	if err != nil {
		t.Fatalf("second call failed: %v", err)
	}

	if resp1.ReturnID != resp2.ReturnID {
		t.Errorf("return IDs mismatch: %s != %s", resp1.ReturnID, resp2.ReturnID)
	}
	if resp1.NewPrincipal != resp2.NewPrincipal {
		t.Errorf("new principal mismatch: %d != %d", resp1.NewPrincipal, resp2.NewPrincipal)
	}
	if len(ledger.returnCalls) != 1 {
		t.Errorf("expected exactly 1 ledger posting on idempotent retry, got %d", len(ledger.returnCalls))
	}
}

func TestReturnValidationAndCap(t *testing.T) {
	svc, store, ledger, _ := setupReturnService(t)
	ctx := context.Background()

	// 1. Over-cap return on ₹1,000 loan (₹10L return) is rejected
	loan := createTestLoan(t, store, lending.StateActiveInterestFree, money.FromPaise(100000)) // ₹1,000
	_, err := svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_overcap_1",
		Amount:   money.FromPaise(100000000), // ₹10,00,000
	})
	if !errors.Is(err, lending.ErrReturnExceedsCap) {
		t.Errorf("expected ErrReturnExceedsCap, got %v", err)
	}
	if len(ledger.returnCalls) != 0 {
		t.Errorf("expected 0 ledger calls on rejected return, got %d", len(ledger.returnCalls))
	}

	// 2. Cumulative returns cannot exceed original financed amount
	if _, err := svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_cum_1",
		Amount:   money.FromPaise(60000), // ₹600
	}); err != nil {
		t.Fatalf("first partial return failed: %v", err)
	}
	_, err = svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_cum_2",
		Amount:   money.FromPaise(50000), // ₹500 -> total ₹1,100 > ₹1,000
	})
	if !errors.Is(err, lending.ErrReturnExceedsCap) {
		t.Errorf("expected ErrReturnExceedsCap on second partial return, got %v", err)
	}

	// 3. Reusing return_id on a different loan or with different amount fails with ErrReturnConflict
	_ = store.CreateOrder(ctx, lending.Order{
		OrderID:    "ord_return_2",
		MerchantID: "merch_test_1",
		CustomerID: "cust_return_1",
		Amount:     money.FromPaise(200000),
		Status:     lending.OrderStatusFunded,
	})
	loan2, err := store.CreatePendingLoan(ctx, lending.Loan{
		OrderID:       "ord_return_2",
		CustomerID:    "cust_return_1",
		MerchantID:    "merch_test_1",
		Principal:     money.FromPaise(200000),
		Tier:          2,
		FreeDays:      45,
		AnnualRateBps: 3600,
		TenorMonths:   3,
		State:         lending.StateActiveInterestFree,
	})
	if err != nil {
		t.Fatalf("failed to create loan2: %v", err)
	}
	_ = store.UpdateLoanPrincipalAndState(ctx, loan2.ID, money.FromPaise(200000), lending.StateActiveInterestFree)
	_, err = svc.ProcessReturn(ctx, loan2.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_cum_1",
		Amount:   money.FromPaise(60000),
	})
	if !errors.Is(err, lending.ErrReturnConflict) {
		t.Errorf("expected ErrReturnConflict for return_id reused on different loan, got %v", err)
	}
	_, err = svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_cum_1",
		Amount:   money.FromPaise(70000),
	})
	if !errors.Is(err, lending.ErrReturnConflict) {
		t.Errorf("expected ErrReturnConflict for return_id reused with different amount, got %v", err)
	}

	// 4. CLOSED loans CAN accept returns up to order amount (full excess refund), while PENDING_FUNDING cannot
	_ = store.CreateOrder(ctx, lending.Order{
		OrderID:    "ord_closed_ret",
		MerchantID: "merch_test_1",
		CustomerID: "cust_return_1",
		Amount:     money.FromPaise(100000),
		Status:     lending.OrderStatusFunded,
	})
	closedLoan, err := store.CreatePendingLoan(ctx, lending.Loan{
		OrderID:       "ord_closed_ret",
		CustomerID:    "cust_return_1",
		MerchantID:    "merch_test_1",
		Principal:     money.FromPaise(80000),
		DownPayment:   money.FromPaise(20000),
		Tier:          2,
		FreeDays:      45,
		AnnualRateBps: 3600,
		TenorMonths:   3,
		State:         lending.StatePendingFunding,
	})
	if err != nil {
		t.Fatalf("failed to create closedLoan: %v", err)
	}
	_ = store.UpdateLoanPrincipalAndState(ctx, closedLoan.ID, 0, lending.StateClosed)

	closedResp, err := svc.ProcessReturn(ctx, closedLoan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_closed_1",
		Amount:   money.FromPaise(100000), // full order amount including down payment
	})
	if err != nil {
		t.Fatalf("expected CLOSED loan return to succeed, got %v", err)
	}
	if closedResp.PrincipalReduced != 0 || closedResp.ExcessRefund != money.FromPaise(100000) || closedResp.LoanState != lending.StateClosed {
		t.Errorf("unexpected CLOSED loan return response: %+v", closedResp)
	}

	_ = store.CreateOrder(ctx, lending.Order{
		OrderID:    "ord_pending_ret",
		MerchantID: "merch_test_1",
		CustomerID: "cust_return_1",
		Amount:     money.FromPaise(100000),
		Status:     lending.OrderStatusFunding,
	})
	pendingLoan, err := store.CreatePendingLoan(ctx, lending.Loan{
		OrderID:       "ord_pending_ret",
		CustomerID:    "cust_return_1",
		MerchantID:    "merch_test_1",
		Principal:     money.FromPaise(100000),
		Tier:          2,
		FreeDays:      45,
		AnnualRateBps: 3600,
		TenorMonths:   3,
		State:         lending.StatePendingFunding,
	})
	if err != nil {
		t.Fatalf("failed to create pendingLoan: %v", err)
	}
	_, err = svc.ProcessReturn(ctx, pendingLoan.ID, lending.ProcessReturnRequest{
		ReturnID: "ret_pending_1",
		Amount:   money.FromPaise(10000),
	})
	if !errors.Is(err, lending.ErrInvalidReturn) {
		t.Errorf("expected ErrInvalidReturn for PENDING_FUNDING loan, got %v", err)
	}
}

// TestReturnRetryAfterLedgerFailure verifies that retrying a return whose ledger posting failed
// posts it, without reducing principal or exposure a second time.
func TestReturnRetryAfterLedgerFailure(t *testing.T) {
	svc, store, ledger, _ := setupReturnService(t)
	ctx := context.Background()
	loan := createTestLoan(t, store, lending.StateActiveInterestFree, money.FromPaise(1000000))
	req := lending.ProcessReturnRequest{ReturnID: "ret_retry_1", Amount: money.FromPaise(300000)}

	ledger.failNextReturn = true
	if _, err := svc.ProcessReturn(ctx, loan.ID, req); err == nil {
		t.Fatal("expected the ledger failure to be reported")
	}
	if len(ledger.returnCalls) != 0 {
		t.Fatalf("nothing should be posted yet, got %d", len(ledger.returnCalls))
	}

	if _, err := svc.ProcessReturn(ctx, loan.ID, req); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if len(ledger.returnCalls) != 1 || ledger.returnCalls[0].principalReduced != 300000 || ledger.returnCalls[0].mdrReversal != 12000 {
		t.Errorf("unexpected postings after retry: %+v", ledger.returnCalls)
	}
	if exp, _ := store.GetCustomerExposure(ctx, "cust_return_1"); exp != 700000 {
		t.Errorf("exposure reduced more than once: got %d", exp)
	}
}

// TestRepeatedReturnsAfterConversion verifies that catch-up interest survives several returns and
// that the loan principal keeps matching the installments, including after a full return.
func TestRepeatedReturnsAfterConversion(t *testing.T) {
	svc, store, _, _ := setupReturnService(t)
	ctx := context.Background()
	principal := money.FromPaise(1200000)
	loan := createTestLoan(t, store, lending.StateActiveEMI, principal)
	catchUp := lending.ComputeCatchUpInterest(principal, loan.AnnualRateBps, loan.FreeDays)
	sched, err := money.GenerateSchedule(principal, loan.AnnualRateBps, loan.TenorMonths, loan.FreeEndDate, catchUp)
	if err != nil {
		t.Fatal(err)
	}
	var insts []lending.Installment
	for _, s := range sched.Installments {
		insts = append(insts, lending.Installment{
			LoanID: loan.ID, Seq: s.Seq, DueDate: s.DueDate, PrincipalDue: s.PrincipalDue,
			InterestDue: s.InterestDue + s.CatchUpInterest, Status: lending.InstallmentScheduled,
		})
	}
	_ = store.CreateInstallments(ctx, insts)

	outstanding := principal
	for i, amount := range []money.Money{300000, 400000, 500000} {
		resp, err := svc.ProcessReturn(ctx, loan.ID, lending.ProcessReturnRequest{ReturnID: fmt.Sprintf("ret_multi_%d", i), Amount: amount})
		if err != nil {
			t.Fatalf("return %d: %v", i, err)
		}
		outstanding -= amount
		if resp.NewPrincipal != outstanding {
			t.Errorf("return %d: outstanding %d, want %d", i, resp.NewPrincipal, outstanding)
		}
		got, _ := store.GetInstallmentsByLoan(ctx, loan.ID)
		var sum money.Money
		for _, in := range got {
			sum += in.PrincipalDue
		}
		stored, _ := store.GetLoan(ctx, loan.ID)
		if stored.Principal != sum {
			t.Errorf("return %d: loan principal %d != installment principal %d", i, stored.Principal, sum)
		}
		if outstanding > 0 {
			monthly, _ := money.RoundDiv(int64(outstanding)*int64(loan.AnnualRateBps), money.MonthlyBpsDivisor)
			if got[0].InterestDue != catchUp+money.Money(monthly) {
				t.Errorf("return %d: first EMI interest %d, want catch-up %d + monthly %d", i, got[0].InterestDue, catchUp, monthly)
			}
		} else if stored.State != lending.StateClosed {
			t.Errorf("expected CLOSED after full return, got %s", stored.State)
		}
	}
}

// TestTinyReturnPostsToLedger verifies that a return whose MDR share rounds to zero is accepted by the ledger.
func TestTinyReturnPostsToLedger(t *testing.T) {
	ctx := context.Background()
	store := ledgerpkg.NewMemStore()
	client := lending.NewDirectLedgerClient(store)
	if err := client.PostReturn(ctx, "loan_1:return_tiny", "cust_1", "merch_1", 5, 0, 5, 0); err != nil {
		t.Fatalf("tiny return rejected: %v", err)
	}
}
