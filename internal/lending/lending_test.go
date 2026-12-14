package lending_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pricing"
	"github.com/ricky16x/deferra/internal/simclock"
)

// faultyLedgerClient simulates network errors or crashes during disbursement
type faultyLedgerClient struct {
	mu           sync.Mutex
	realClient   *lending.DirectLedgerClient
	failNextCall atomic.Bool
	callCount    atomic.Int32
}

func newFaultyLedgerClient(store ledger.Store) *faultyLedgerClient {
	return &faultyLedgerClient{
		realClient: lending.NewDirectLedgerClient(store),
	}
}

func (f *faultyLedgerClient) PostDisbursement(ctx context.Context, key string, customerID, merchantID string, financed, mdr, payout money.Money) error {
	f.callCount.Add(1)
	if f.failNextCall.CompareAndSwap(true, false) {
		return errors.New("simulated network failure during ledger disbursement")
	}
	return f.realClient.PostDisbursement(ctx, key, customerID, merchantID, financed, mdr, payout)
}

func (f *faultyLedgerClient) PostPrincipalRepayment(ctx context.Context, key string, customerID string, amount money.Money) error {
	return f.realClient.PostPrincipalRepayment(ctx, key, customerID, amount)
}

func (f *faultyLedgerClient) PostCollection(ctx context.Context, key string, customerID string, principal, interest money.Money) error {
	return f.realClient.PostCollection(ctx, key, customerID, principal, interest)
}

func (f *faultyLedgerClient) PostLateFee(ctx context.Context, key string, amount money.Money) error {
	return f.realClient.PostLateFee(ctx, key, amount)
}

func (f *faultyLedgerClient) PostWriteOff(ctx context.Context, key string, customerID string, amount money.Money) error {
	return f.realClient.PostWriteOff(ctx, key, customerID, amount)
}

func (f *faultyLedgerClient) PostReturn(ctx context.Context, key string, customerID, merchantID string, principalReduced, excessRefund, clawback, mdrReversal money.Money) error {
	return f.realClient.PostReturn(ctx, key, customerID, merchantID, principalReduced, excessRefund, clawback, mdrReversal)
}

func setupTestEnvironment(t *testing.T) (*lending.Service, *lending.MemStore, ledger.Store, *simclock.FixedClock) {
	t.Helper()
	store := lending.NewMemStore()
	ledgerStore := ledger.NewMemStore()
	ledgerClient := lending.NewDirectLedgerClient(ledgerStore)
	clock := simclock.NewFixedClock(time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC))
	svc := lending.NewService(store, ledgerClient, clock)

	// Seed merchant
	err := store.CreateMerchant(context.Background(), lending.Merchant{
		ID:         "merch_1",
		Name:       "Test Store",
		Category:   "electronics",
		Rating:     4.5,
		Secret:     "test_secret_12345",
		ReturnRate: 0.02,
	})
	if err != nil {
		t.Fatalf("failed to seed merchant: %v", err)
	}

	return svc, store, ledgerStore, clock
}

func seedOrderAndOffer(t *testing.T, store lending.Store, orderID, offerID, customerID string, amount money.Money, expiresAt time.Time) {
	t.Helper()
	ctx := context.Background()

	err := store.CreateOrder(ctx, lending.Order{
		OrderID:    orderID,
		MerchantID: "merch_1",
		CustomerID: customerID,
		Amount:     amount,
		Status:     lending.OrderStatusCreated,
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}

	err = store.CreateOffer(ctx, lending.Offer{
		ID:         offerID,
		OrderID:    orderID,
		DecisionID: 101,
		Terms: lending.OfferTerms{
			FinancedAmount:   amount,
			DownPayment:      0,
			Tier:             2,
			InterestFreeDays: 50,
			AnnualRateBps:    3000,
			AllowedTenors:    []int{3, 6, 9, 12},
			Offers: []pricing.TenorOffer{
				{TenorMonths: 6, EMI: money.FromPaise(217860), CatchUpInterest: money.FromPaise(49315), TotalPayable: money.FromPaise(1356475)},
			},
		},
		ExpiresAt: expiresAt,
		Status:    lending.OfferStatusPending,
	})
	if err != nil {
		t.Fatalf("create offer: %v", err)
	}
}

// TestFundingSagaSuccess verifies normal end-to-end funding saga
func TestFundingSagaSuccess(t *testing.T) {
	svc, store, ledgerStore, clock := setupTestEnvironment(t)
	ctx := context.Background()

	orderID := "ord_happy_1"
	offerID := "off_happy_1"
	customerID := "cust_100"
	amount := money.FromPaise(1200000) // Rs 12,000

	seedOrderAndOffer(t, store, orderID, offerID, customerID, amount, clock.Now(ctx).Add(15*time.Minute))

	resp, err := svc.AcceptOffer(ctx, offerID, lending.AcceptOfferRequest{
		OrderID:     orderID,
		TenorMonths: 6,
	})
	if err != nil {
		t.Fatalf("AcceptOffer failed: %v", err)
	}

	if resp.State != lending.StateActiveInterestFree {
		t.Errorf("expected state %s, got %s", lending.StateActiveInterestFree, resp.State)
	}
	if resp.Principal != amount {
		t.Errorf("expected principal %v, got %v", amount, resp.Principal)
	}

	// 1. Verify ledger posting exists and balances
	expectedKey := fmt.Sprintf("loan_%d:disburse", resp.LoanID)
	posting, err := ledgerStore.GetPostingByKey(ctx, expectedKey)
	if err != nil {
		t.Fatalf("ledger posting not found for key %s: %v", expectedKey, err)
	}
	if len(posting.Entries) != 3 {
		t.Fatalf("expected 3 entries in disbursement posting, got %d", len(posting.Entries))
	}

	// MDR = 4% of 1200000 = 48000 paise (Rs 480)
	// Payout = 1200000 - 48000 = 1152000 paise (Rs 11,520)
	expectedMDR := money.FromPaise(48000)
	expectedPayout := money.FromPaise(1152000)

	for _, e := range posting.Entries {
		switch e.AccountType {
		case ledger.AccountTypeCustomerPrincipalReceivable:
			if e.Debit != amount || e.Credit != 0 {
				t.Errorf("customer principal receivable debit: got %v, want %v", e.Debit, amount)
			}
		case ledger.AccountTypeMerchantPayable:
			if e.Debit != 0 || e.Credit != expectedPayout {
				t.Errorf("merchant payable credit: got %v, want %v", e.Credit, expectedPayout)
			}
		case ledger.AccountTypeMDRIncome:
			if e.Debit != 0 || e.Credit != expectedMDR {
				t.Errorf("mdr income credit: got %v, want %v", e.Credit, expectedMDR)
			}
		}
	}

	// 2. Verify outbox event created
	events, err := store.GetOutboxEvents(ctx, "loan.events")
	if err != nil {
		t.Fatalf("failed to query outbox: %v", err)
	}
	if len(events) != 1 {
		t.Errorf("expected 1 outbox event in loan.events, got %d", len(events))
	}

	// 3. Verify exposure updated
	exp, err := store.GetCustomerExposure(ctx, customerID)
	if err != nil {
		t.Fatalf("get exposure: %v", err)
	}
	if exp != amount {
		t.Errorf("expected exposure %v, got %v", amount, exp)
	}
}

// TestCrashBetweenFundingStepsRecoversWithoutDuplicates verifies Phase 5 acceptance criteria:
// "Crash between funding steps recovers without duplicates"
func TestCrashBetweenFundingStepsRecoversWithoutDuplicates(t *testing.T) {
	store := lending.NewMemStore()
	ledgerStore := ledger.NewMemStore()
	faultyClient := newFaultyLedgerClient(ledgerStore)
	clock := simclock.NewFixedClock(time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC))
	svc := lending.NewService(store, faultyClient, clock)
	ctx := context.Background()

	_ = store.CreateMerchant(ctx, lending.Merchant{
		ID:     "merch_1",
		Name:   "Store 1",
		Secret: "sec123",
	})

	orderID := "ord_crash_1"
	offerID := "off_crash_1"
	customerID := "cust_crash_test"
	amount := money.FromPaise(1000000) // Rs 10,000

	seedOrderAndOffer(t, store, orderID, offerID, customerID, amount, clock.Now(ctx).Add(15*time.Minute))

	// SCENARIO A: Crash during Step 2 (ledger call fails)
	faultyClient.failNextCall.Store(true)

	_, err := svc.AcceptOffer(ctx, offerID, lending.AcceptOfferRequest{
		OrderID:     orderID,
		TenorMonths: 6,
	})
	if err == nil {
		t.Fatalf("expected error due to simulated ledger failure, got nil")
	}

	// Verify loan is left in PENDING_FUNDING
	loan, err := store.GetLoanByOrderID(ctx, orderID)
	if err != nil {
		t.Fatalf("get loan: %v", err)
	}
	if loan.State != lending.StatePendingFunding {
		t.Fatalf("expected loan in %s state, got %s", lending.StatePendingFunding, loan.State)
	}

	// Verify no outbox event was recorded yet
	outboxEvents, _ := store.GetOutboxEvents(ctx, "loan.events")
	if len(outboxEvents) != 0 {
		t.Errorf("expected 0 outbox events before recovery, got %d", len(outboxEvents))
	}

	// RUN RECOVERY JOB
	recoveredCount, err := svc.RecoverPendingLoans(ctx)
	if err != nil {
		t.Fatalf("RecoverPendingLoans failed: %v", err)
	}
	if recoveredCount != 1 {
		t.Errorf("expected 1 recovered loan, got %d", recoveredCount)
	}

	// Verify loan is now ACTIVE_INTEREST_FREE
	loanAfter, err := store.GetLoanByOrderID(ctx, orderID)
	if err != nil {
		t.Fatalf("get loan after recovery: %v", err)
	}
	if loanAfter.State != lending.StateActiveInterestFree {
		t.Errorf("expected loan state %s after recovery, got %s", lending.StateActiveInterestFree, loanAfter.State)
	}

	// Verify exactly 1 outbox event exists
	outboxAfter, _ := store.GetOutboxEvents(ctx, "loan.events")
	if len(outboxAfter) != 1 {
		t.Errorf("expected exactly 1 outbox event, got %d", len(outboxAfter))
	}

	// Verify ledger posting exists and was NOT duplicated
	expectedKey := fmt.Sprintf("loan_%d:disburse", loan.ID)
	posting, err := ledgerStore.GetPostingByKey(ctx, expectedKey)
	if err != nil {
		t.Fatalf("posting %s not found: %v", expectedKey, err)
	}
	if posting == nil {
		t.Fatalf("posting is nil")
	}

	// Run recovery AGAIN to verify complete idempotency
	recoveredAgain, err := svc.RecoverPendingLoans(ctx)
	if err != nil {
		t.Fatalf("second recovery run failed: %v", err)
	}
	if recoveredAgain != 0 {
		t.Errorf("expected 0 recovered on second run, got %d", recoveredAgain)
	}

	// Verify outbox event still exactly 1
	outboxAgain, _ := store.GetOutboxEvents(ctx, "loan.events")
	if len(outboxAgain) != 1 {
		t.Errorf("outbox count changed after second recovery: %d", len(outboxAgain))
	}
}

// TestExposureLockConcurrency verifies that concurrent applications for the same customer
// re-check exposure under row lock and cannot breach the exposure cap per Spec Section 10 & 15.
func TestExposureLockConcurrency(t *testing.T) {
	svc, store, _, clock := setupTestEnvironment(t)
	ctx := context.Background()

	customerID := "cust_concurrency_race"
	// Default cap is Rs 50,000 (5,000,000 paise)
	// Create two concurrent orders for Rs 30,000 (3,000,000 paise) each.
	// Together they would be Rs 60,000 > Rs 50,000 cap!
	amount := money.FromPaise(3000000)

	seedOrderAndOffer(t, store, "ord_race_1", "off_race_1", customerID, amount, clock.Now(ctx).Add(15*time.Minute))
	seedOrderAndOffer(t, store, "ord_race_2", "off_race_2", customerID, amount, clock.Now(ctx).Add(15*time.Minute))

	var wg sync.WaitGroup
	var successCount atomic.Int32
	var capExceededCount atomic.Int32

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := svc.AcceptOffer(ctx, "off_race_1", lending.AcceptOfferRequest{
			OrderID:     "ord_race_1",
			TenorMonths: 6,
		})
		if err == nil {
			successCount.Add(1)
		} else if errors.Is(err, lending.ErrExposureCapExceeded) {
			capExceededCount.Add(1)
		}
	}()

	go func() {
		defer wg.Done()
		_, err := svc.AcceptOffer(ctx, "off_race_2", lending.AcceptOfferRequest{
			OrderID:     "ord_race_2",
			TenorMonths: 6,
		})
		if err == nil {
			successCount.Add(1)
		} else if errors.Is(err, lending.ErrExposureCapExceeded) {
			capExceededCount.Add(1)
		}
	}()

	wg.Wait()

	if successCount.Load() != 1 {
		t.Errorf("expected exactly 1 offer to be funded, got %d", successCount.Load())
	}
	if capExceededCount.Load() != 1 {
		t.Errorf("expected exactly 1 offer to fail with ErrExposureCapExceeded, got %d", capExceededCount.Load())
	}

	// Final exposure must be exactly Rs 30,000
	finalExp, _ := store.GetCustomerExposure(ctx, customerID)
	if finalExp != amount {
		t.Errorf("final customer exposure %v, expected %v", finalExp, amount)
	}
}

// TestOfferExpiration verifies that expired offers return ErrOfferExpired per Spec Section 6.2
func TestOfferExpiration(t *testing.T) {
	svc, store, _, clock := setupTestEnvironment(t)
	ctx := context.Background()

	orderID := "ord_exp_1"
	offerID := "off_exp_1"
	customerID := "cust_exp_1"
	amount := money.FromPaise(1000000)

	// Expires in 15 minutes
	seedOrderAndOffer(t, store, orderID, offerID, customerID, amount, clock.Now(ctx).Add(15*time.Minute))

	// Fast-forward clock by 16 minutes
	_ = clock.Advance(ctx, 16*time.Minute)

	_, err := svc.AcceptOffer(ctx, offerID, lending.AcceptOfferRequest{
		OrderID:     orderID,
		TenorMonths: 6,
	})
	if !errors.Is(err, lending.ErrOfferExpired) {
		t.Errorf("expected ErrOfferExpired, got %v", err)
	}
}

// TestInvalidTenorRejected verifies requested tenor must be in allowed tenors
func TestInvalidTenorRejected(t *testing.T) {
	svc, store, _, clock := setupTestEnvironment(t)
	ctx := context.Background()

	orderID := "ord_tenor_1"
	offerID := "off_tenor_1"
	customerID := "cust_tenor_1"
	amount := money.FromPaise(1000000)

	seedOrderAndOffer(t, store, orderID, offerID, customerID, amount, clock.Now(ctx).Add(15*time.Minute))

	// Allowed tenors are [3, 6, 9, 12], request 5 months
	_, err := svc.AcceptOffer(ctx, offerID, lending.AcceptOfferRequest{
		OrderID:     orderID,
		TenorMonths: 5,
	})
	if !errors.Is(err, lending.ErrInvalidTenor) {
		t.Errorf("expected ErrInvalidTenor, got %v", err)
	}
}

// TestIdempotentAcceptOffer verifies that repeating AcceptOffer for an already active loan
// is safe and idempotent, returning the existing loan without extra ledger postings.
func TestIdempotentAcceptOffer(t *testing.T) {
	svc, store, ledgerStore, clock := setupTestEnvironment(t)
	ctx := context.Background()

	orderID := "ord_idem_1"
	offerID := "off_idem_1"
	customerID := "cust_idem_1"
	amount := money.FromPaise(1000000)

	seedOrderAndOffer(t, store, orderID, offerID, customerID, amount, clock.Now(ctx).Add(15*time.Minute))

	resp1, err := svc.AcceptOffer(ctx, offerID, lending.AcceptOfferRequest{
		OrderID:     orderID,
		TenorMonths: 6,
	})
	if err != nil {
		t.Fatalf("first accept failed: %v", err)
	}

	// Repeat accept
	resp2, err := svc.AcceptOffer(ctx, offerID, lending.AcceptOfferRequest{
		OrderID:     orderID,
		TenorMonths: 6,
	})
	if err != nil {
		t.Fatalf("second accept failed: %v", err)
	}

	if resp1.LoanID != resp2.LoanID {
		t.Errorf("different loan IDs returned on repeat accept: %d vs %d", resp1.LoanID, resp2.LoanID)
	}

	// Verify only 1 posting exists
	expectedKey := fmt.Sprintf("loan_%d:disburse", resp1.LoanID)
	posting, err := ledgerStore.GetPostingByKey(ctx, expectedKey)
	if err != nil {
		t.Fatalf("get posting: %v", err)
	}
	if posting == nil {
		t.Fatalf("posting is nil")
	}

	// Exposure must be exactly amount, not 2x amount
	exp, _ := store.GetCustomerExposure(ctx, customerID)
	if exp != amount {
		t.Errorf("expected exposure %v, got %v", amount, exp)
	}
}

// TestEarlyRepaymentAndCustomerRecord verifies that a loan can be paid off once during the free
// period, and that a customer stops being new with their first loan.
func TestEarlyRepaymentAndCustomerRecord(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	store := lending.NewMemStore()
	ledgerStore := ledger.NewMemStore()
	svc := lending.NewService(store, lending.NewDirectLedgerClient(ledgerStore), simclock.NewFixedClock(now))

	if rec, _ := store.GetCustomerRecord(ctx, "cust_r", now); !rec.History.IsNewCustomer {
		t.Error("a customer without loans must be new")
	}
	loan, err := store.CreatePendingLoan(ctx, lending.Loan{OrderID: "ord_r", CustomerID: "cust_r", MerchantID: "m", Principal: 500000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RepayEarly(ctx, loan.ID, lending.RepaymentRequest{Amount: 500000}); !errors.Is(err, lending.ErrRepaymentNotAllowed) {
		t.Errorf("unfunded loan: expected ErrRepaymentNotAllowed, got %v", err)
	}
	_ = store.ActivateLoan(ctx, loan.ID, now, []byte(`{}`))
	_ = store.CommitExposureIncrease(ctx, "cust_r", 500000)
	if rec, _ := store.GetCustomerRecord(ctx, "cust_r", now); rec.History.IsNewCustomer || rec.LoansCount != 1 || rec.History.LoansCompleted != 0 {
		t.Errorf("customer with an open first loan: %+v", rec)
	}

	if _, err := svc.RepayEarly(ctx, loan.ID, lending.RepaymentRequest{Amount: 499999}); !errors.Is(err, lending.ErrInvalidRepayment) {
		t.Errorf("partial repayment: expected ErrInvalidRepayment, got %v", err)
	}
	for i, want := range []money.Money{500000, 0} {
		resp, err := svc.RepayEarly(ctx, loan.ID, lending.RepaymentRequest{Amount: 600000})
		if err != nil || resp.AmountCollected != want || resp.LoanState != lending.StateClosed {
			t.Errorf("repayment %d: %+v, %v", i, resp, err)
		}
	}
	if cash, _, _, _ := ledgerStore.GetAccountBalance(ctx, ledger.AccountTypeCash, "platform"); cash != 500000 {
		t.Errorf("collected %d in total, want 500000", cash)
	}
	if exp, _ := store.GetCustomerExposure(ctx, "cust_r"); exp != 0 {
		t.Errorf("exposure %d after repayment", exp)
	}
}

// TestStaleAmountIsNotPosted verifies that a ledger posting based on an outdated principal is refused.
func TestStaleAmountIsNotPosted(t *testing.T) {
	ctx := context.Background()
	store := lending.NewMemStore()
	loan, _ := store.CreatePendingLoan(ctx, lending.Loan{OrderID: "o", CustomerID: "c", Principal: 1000})
	posted := false
	err := store.ApplyLoanUpdate(ctx, lending.LoanUpdate{
		LoanID: loan.ID, ExpectState: lending.StatePendingFunding, ExpectPrincipal: 900,
		PostLedger: func(context.Context) error { posted = true; return nil },
	})
	if !errors.Is(err, lending.ErrLoanStateChanged) || posted {
		t.Errorf("err=%v posted=%v", err, posted)
	}
}
