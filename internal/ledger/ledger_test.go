package ledger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/money"
)

// TestBalancedPostingSucceeds verifies that balanced double-entry postings are recorded successfully.
func TestBalancedPostingSucceeds(t *testing.T) {
	ctx := context.Background()
	store := ledger.NewMemStore()

	req := ledger.PostingRequest{
		IdempotencyKey: "test:loan:1:disburse",
		Description:    "loan disbursement",
		Entries: []ledger.EntryRequest{
			{
				AccountType: ledger.AccountTypeCustomerPrincipalReceivable,
				OwnerID:     "cust_1",
				Debit:       money.FromPaise(1200000),
				Credit:      0,
			},
			{
				AccountType: ledger.AccountTypeMerchantPayable,
				OwnerID:     "merch_1",
				Debit:       0,
				Credit:      money.FromPaise(1152000),
			},
			{
				AccountType: ledger.AccountTypeMDRIncome,
				OwnerID:     "platform",
				Debit:       0,
				Credit:      money.FromPaise(48000),
			},
		},
	}

	posting, isNew, err := store.RecordPosting(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !isNew {
		t.Errorf("expected isNew=true for first posting, got false")
	}
	if posting.IdempotencyKey != req.IdempotencyKey {
		t.Errorf("got key %s, want %s", posting.IdempotencyKey, req.IdempotencyKey)
	}
	if len(posting.Entries) != 3 {
		t.Errorf("expected 3 entries, got %d", len(posting.Entries))
	}

	// Verify global ledger balance is maintained
	totalDebit, totalCredit, err := store.GetGlobalBalance(ctx)
	if err != nil {
		t.Fatalf("failed to get global balance: %v", err)
	}
	if totalDebit != totalCredit {
		t.Errorf("global ledger unbalanced: debits=%v, credits=%v", totalDebit, totalCredit)
	}
	if totalDebit != money.FromPaise(1200000) {
		t.Errorf("expected total debit 1200000, got %v", totalDebit)
	}
}

// TestUnbalancedPostingRejected verifies that postings where debits != credits are rejected.
func TestUnbalancedPostingRejected(t *testing.T) {
	ctx := context.Background()
	store := ledger.NewMemStore()

	testCases := []struct {
		name    string
		debit1  money.Money
		credit1 money.Money
		debit2  money.Money
		credit2 money.Money
	}{
		{"debit greater than credit by 1 paisa", 10001, 0, 0, 10000},
		{"credit greater than debit by 1 paisa", 10000, 0, 0, 10001},
		{"both zeroes", 0, 0, 0, 0},
		{"large imbalance", 5000000, 0, 0, 1000000},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := ledger.PostingRequest{
				IdempotencyKey: "test:unbalanced:" + tc.name,
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: tc.debit1, Credit: tc.credit1},
					{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: "cust_1", Debit: tc.debit2, Credit: tc.credit2},
				},
			}

			_, _, err := store.RecordPosting(ctx, req)
			if err == nil {
				t.Fatalf("expected error for unbalanced posting, got nil")
			}
		})
	}
}

// TestIdempotencyExactReplay verifies that submitting the exact same posting returns the existing one.
func TestIdempotencyExactReplay(t *testing.T) {
	ctx := context.Background()
	store := ledger.NewMemStore()

	req := ledger.PostingRequest{
		IdempotencyKey: "test:repay:inst_1:attempt_1",
		Description:    "installment payment attempt 1",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: money.FromPaise(217860), Credit: 0},
			{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: "cust_1", Debit: 0, Credit: money.FromPaise(187860)},
			{AccountType: ledger.AccountTypeInterestIncome, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(30000)},
		},
	}

	// First submission
	firstPosting, isNew, err := store.RecordPosting(ctx, req)
	if err != nil {
		t.Fatalf("first posting failed: %v", err)
	}
	if !isNew {
		t.Errorf("first posting should be isNew=true")
	}

	// Second submission (idempotent replay)
	secondPosting, isNew2, err := store.RecordPosting(ctx, req)
	if err != nil {
		t.Fatalf("second posting failed: %v", err)
	}
	if isNew2 {
		t.Errorf("second posting should be isNew=false (idempotent replay)")
	}
	if secondPosting.ID != firstPosting.ID {
		t.Errorf("posting IDs do not match: %d vs %d", secondPosting.ID, firstPosting.ID)
	}
	if len(secondPosting.Entries) != len(firstPosting.Entries) {
		t.Errorf("entries count mismatch: %d vs %d", len(secondPosting.Entries), len(firstPosting.Entries))
	}

	// Invariant: Total debits must equal 217860 (not doubled)
	totalDebit, totalCredit, err := store.GetGlobalBalance(ctx)
	if err != nil {
		t.Fatalf("failed to get global balance: %v", err)
	}
	if totalDebit != money.FromPaise(217860) || totalCredit != money.FromPaise(217860) {
		t.Errorf("balance was doubled or corrupted: debit=%v, credit=%v", totalDebit, totalCredit)
	}
}

// TestConcurrentIdempotency verifies that concurrent postings with the same key create exactly one posting.
func TestConcurrentIdempotency(t *testing.T) {
	ctx := context.Background()
	store := ledger.NewMemStore()

	req := ledger.PostingRequest{
		IdempotencyKey: "test:concurrent:disburse:loan_999",
		Description:    "concurrent disbursement race test",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: "cust_999", Debit: money.FromPaise(500000), Credit: 0},
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(500000)},
		},
	}

	const goroutines = 50
	var wg sync.WaitGroup
	var newCount int
	var replayCount int
	var mu sync.Mutex

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, isNew, err := store.RecordPosting(ctx, req)
			if err != nil {
				t.Errorf("unexpected error in goroutine: %v", err)
				return
			}
			if p == nil {
				t.Errorf("got nil posting")
				return
			}

			mu.Lock()
			if isNew {
				newCount++
			} else {
				replayCount++
			}
			mu.Unlock()
		}()
	}

	wg.Wait()

	if newCount != 1 {
		t.Errorf("expected exactly 1 new posting, got %d", newCount)
	}
	if replayCount != goroutines-1 {
		t.Errorf("expected %d replays, got %d", goroutines-1, replayCount)
	}

	// Verify global ledger balance is not multiplied
	totalDebit, totalCredit, err := store.GetGlobalBalance(ctx)
	if err != nil {
		t.Fatalf("failed to get global balance: %v", err)
	}
	if totalDebit != money.FromPaise(500000) || totalCredit != money.FromPaise(500000) {
		t.Errorf("expected exactly 500000 paise in ledger, got debit=%v, credit=%v", totalDebit, totalCredit)
	}
}

// TestSpecEvents verifies all 7 accounting events defined in Spec Section 8.
func TestSpecEvents(t *testing.T) {
	ctx := context.Background()
	store := ledger.NewMemStore()

	events := []struct {
		name string
		req  ledger.PostingRequest
	}{
		{
			name: "Event 1: Loan funded",
			req: ledger.PostingRequest{
				IdempotencyKey: "spec:event:1",
				Description:    "loan funded",
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: "cust_1", Debit: money.FromPaise(1200000), Credit: 0},
					{AccountType: ledger.AccountTypeMerchantPayable, OwnerID: "merch_1", Debit: 0, Credit: money.FromPaise(1152000)},
					{AccountType: ledger.AccountTypeMDRIncome, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(48000)},
				},
			},
		},
		{
			name: "Event 2: Merchant payout",
			req: ledger.PostingRequest{
				IdempotencyKey: "spec:event:2",
				Description:    "merchant payout",
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeMerchantPayable, OwnerID: "merch_1", Debit: money.FromPaise(1152000), Credit: 0},
					{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(1152000)},
				},
			},
		},
		{
			name: "Event 3: Principal collected",
			req: ledger.PostingRequest{
				IdempotencyKey: "spec:event:3",
				Description:    "principal collected",
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: money.FromPaise(200000), Credit: 0},
					{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: "cust_1", Debit: 0, Credit: money.FromPaise(200000)},
				},
			},
		},
		{
			name: "Event 4: EMI interest part collected",
			req: ledger.PostingRequest{
				IdempotencyKey: "spec:event:4",
				Description:    "emi interest collected",
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: money.FromPaise(30000), Credit: 0},
					{AccountType: ledger.AccountTypeInterestIncome, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(30000)},
				},
			},
		},
		{
			name: "Event 5: Late fee collected",
			req: ledger.PostingRequest{
				IdempotencyKey: "spec:event:5",
				Description:    "late fee collected",
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: money.FromPaise(10000), Credit: 0},
					{AccountType: ledger.AccountTypeFeeIncome, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(10000)},
				},
			},
		},
		{
			name: "Event 6: Return of goods",
			req: ledger.PostingRequest{
				IdempotencyKey: "spec:event:6",
				Description:    "goods return: R=500000, P=500000, E=0, MDR=4%",
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeMerchantClawbackReceivable, OwnerID: "merch_1", Debit: money.FromPaise(480000), Credit: 0},
					{AccountType: ledger.AccountTypeMDRIncome, OwnerID: "platform", Debit: money.FromPaise(20000), Credit: 0},
					{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: "cust_1", Debit: 0, Credit: money.FromPaise(500000)},
				},
			},
		},
		{
			name: "Event 7: Default write-off",
			req: ledger.PostingRequest{
				IdempotencyKey: "spec:event:7",
				Description:    "default write-off",
				Entries: []ledger.EntryRequest{
					{AccountType: ledger.AccountTypeCreditLossExpense, OwnerID: "platform", Debit: money.FromPaise(500000), Credit: 0},
					{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: "cust_1", Debit: 0, Credit: money.FromPaise(500000)},
				},
			},
		},
	}

	for _, e := range events {
		t.Run(e.name, func(t *testing.T) {
			p, isNew, err := store.RecordPosting(ctx, e.req)
			if err != nil {
				t.Fatalf("%s failed: %v", e.name, err)
			}
			if !isNew {
				t.Errorf("%s: expected isNew=true", e.name)
			}
			if p.IdempotencyKey != e.req.IdempotencyKey {
				t.Errorf("%s: key mismatch", e.name)
			}
		})
	}

	// Final verification: total debits must equal total credits globally
	totalDebit, totalCredit, err := store.GetGlobalBalance(ctx)
	if err != nil {
		t.Fatalf("failed to get global balance: %v", err)
	}
	if totalDebit != totalCredit {
		t.Errorf("global ledger balance broken across events: debits=%v, credits=%v", totalDebit, totalCredit)
	}
}

// TestHTTPHandler verifies the HTTP REST endpoints.
func TestHTTPHandler(t *testing.T) {
	store := ledger.NewMemStore()
	handler := ledger.NewHandler(store)

	// 1. Successful posting -> 201 Created
	reqBody := ledger.PostingRequest{
		IdempotencyKey: "http:test:1",
		Description:    "test http posting",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: money.FromPaise(100000), Credit: 0},
			{AccountType: ledger.AccountTypeFeeIncome, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(100000)},
		},
	}
	bodyBytes, _ := json.Marshal(reqBody)

	rec := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/postings", bytes.NewReader(bodyBytes))
	handler.ServeHTTP(rec, httpReq)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d (body: %s)", rec.Code, rec.Body.String())
	}

	// 2. Idempotent replay -> 200 OK
	rec2 := httptest.NewRecorder()
	httpReq2 := httptest.NewRequest(http.MethodPost, "/v1/postings", bytes.NewReader(bodyBytes))
	handler.ServeHTTP(rec2, httpReq2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on duplicate, got %d (body: %s)", rec2.Code, rec2.Body.String())
	}

	// 3. Unbalanced posting -> 400 Bad Request
	unbalancedReq := ledger.PostingRequest{
		IdempotencyKey: "http:unbalanced",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: money.FromPaise(100000), Credit: 0},
			{AccountType: ledger.AccountTypeFeeIncome, OwnerID: "platform", Debit: 0, Credit: money.FromPaise(99999)},
		},
	}
	unbalancedBytes, _ := json.Marshal(unbalancedReq)

	rec3 := httptest.NewRecorder()
	httpReq3 := httptest.NewRequest(http.MethodPost, "/v1/postings", bytes.NewReader(unbalancedBytes))
	handler.ServeHTTP(rec3, httpReq3)

	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request, got %d", rec3.Code)
	}

	// 4. Query posting by key
	rec4 := httptest.NewRecorder()
	httpReq4 := httptest.NewRequest(http.MethodGet, "/v1/postings/http:test:1", nil)
	handler.ServeHTTP(rec4, httpReq4)

	if rec4.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for GET posting, got %d", rec4.Code)
	}

	// 5. Query global balance
	rec5 := httptest.NewRecorder()
	httpReq5 := httptest.NewRequest(http.MethodGet, "/v1/ledger/balance", nil)
	handler.ServeHTTP(rec5, httpReq5)

	if rec5.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for global balance, got %d", rec5.Code)
	}

	var balResp struct {
		TotalDebit  int64 `json:"total_debit"`
		TotalCredit int64 `json:"total_credit"`
		Balanced    bool  `json:"balanced"`
	}
	if err := json.NewDecoder(rec5.Body).Decode(&balResp); err != nil {
		t.Fatalf("failed to decode balance response: %v", err)
	}
	if !balResp.Balanced {
		t.Errorf("ledger not balanced in HTTP response: %+v", balResp)
	}
}
