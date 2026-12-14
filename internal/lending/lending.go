package lending

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pricing"
	"github.com/ricky16x/deferra/internal/scorecard"
	"github.com/ricky16x/deferra/internal/simclock"
)

// Loan states per Spec Section 2.5
const (
	StateCreated            = "CREATED"
	StatePendingFunding     = "PENDING_FUNDING"
	StateActiveInterestFree = "ACTIVE_INTEREST_FREE"
	StateConverted          = "CONVERTED"
	StateActiveEMI          = "ACTIVE_EMI"
	StateClosed             = "CLOSED"
	StateCancelled          = "CANCELLED"
	StateDelinquent         = "DELINQUENT"
	StateDefaulted          = "DEFAULTED"
)

// Order states
const (
	OrderStatusCreated   = "CREATED"
	OrderStatusFunding   = "FUNDING"
	OrderStatusFunded    = "FUNDED"
	OrderStatusCancelled = "CANCELLED"
	OrderStatusRejected  = "REJECTED"
)

// Offer states
const (
	OfferStatusPending  = "PENDING"
	OfferStatusAccepted = "ACCEPTED"
	OfferStatusExpired  = "EXPIRED"
	OfferStatusRejected = "REJECTED"
)

var (
	ErrOrderNotFound       = errors.New("lending: order not found")
	ErrOfferNotFound       = errors.New("lending: offer not found")
	ErrOfferExpired        = errors.New("lending: offer has expired")
	ErrOfferNotPending     = errors.New("lending: offer is not in pending status")
	ErrLoanNotFound        = errors.New("lending: loan not found")
	ErrExposureCapExceeded = errors.New("lending: customer exposure cap exceeded")
	ErrInvalidTenor        = errors.New("lending: requested tenor is not in allowed tenors")
	ErrOrderAlreadyFunded  = errors.New("lending: order is already funded")
	ErrMerchantNotFound    = errors.New("lending: merchant not found")
	ErrReturnConflict      = errors.New("lending: return_id conflict")
	ErrReturnExceedsCap    = errors.New("lending: return amount exceeds returnable balance")
	ErrInvalidReturn       = errors.New("lending: invalid return")
	ErrOfferOrderMismatch  = errors.New("lending: offer does not belong to specified order")
	ErrOrderIDRequired     = errors.New("lending: order_id is required")
	ErrLoanStateChanged    = errors.New("lending: loan changed concurrently")
	ErrInvalidRepayment    = errors.New("lending: invalid repayment")
	ErrRepaymentNotAllowed = errors.New("lending: loan cannot be repaid early")
)

// Merchant model
type Merchant struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Category   string    `json:"category"`
	Rating     float64   `json:"rating"`
	Secret     string    `json:"secret"`
	ReturnRate float64   `json:"return_rate"`
	Source     string    `json:"source"`
	CreatedAt  time.Time `json:"created_at"`
}

// Order model
type Order struct {
	ID         int64       `json:"id"`
	OrderID    string      `json:"order_id"`
	MerchantID string      `json:"merchant_id"`
	CustomerID string      `json:"customer_id"`
	Amount     money.Money `json:"amount"` // in paise
	Status     string      `json:"status"`
	Source     string      `json:"source"`
	CreatedAt  time.Time   `json:"created_at"`
}

// OfferTerms contains the approved terms and choices
type OfferTerms struct {
	FinancedAmount   money.Money          `json:"financed_amount"`
	DownPayment      money.Money          `json:"down_payment"`
	Tier             int                  `json:"tier"`
	InterestFreeDays int                  `json:"interest_free_days"`
	InterestFreeEnd  string               `json:"interest_free_end"`
	AnnualRateBps    money.RateBps        `json:"annual_rate_bps"`
	AllowedTenors    []int                `json:"allowed_tenors"`
	Offers           []pricing.TenorOffer `json:"offers"`
	Reasons          []string             `json:"reasons"`
}

// Offer model
type Offer struct {
	ID         string     `json:"id"`
	OrderID    string     `json:"order_id"`
	DecisionID int64      `json:"decision_id"`
	Terms      OfferTerms `json:"terms"`
	ExpiresAt  time.Time  `json:"expires_at"`
	Status     string     `json:"status"`
	Source     string     `json:"source"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Loan model
type Loan struct {
	ID            int64         `json:"id"`
	OrderID       string        `json:"order_id"`
	CustomerID    string        `json:"customer_id"`
	MerchantID    string        `json:"merchant_id"`
	Principal     money.Money   `json:"principal"` // financed amount in paise
	DownPayment   money.Money   `json:"down_payment"`
	MDR           money.Money   `json:"mdr"`
	Tier          int           `json:"tier"`
	FreeDays      int           `json:"free_days"`
	FreeEndDate   time.Time     `json:"free_end_date"`
	AnnualRateBps money.RateBps `json:"annual_rate_bps"`
	TenorMonths   int           `json:"tenor_months"`
	State         string        `json:"state"`
	DisbursedAt   *time.Time    `json:"disbursed_at,omitempty"`
	Source        string        `json:"source"`
	CreatedAt     time.Time     `json:"created_at"`
}

// OutboxEvent model
type OutboxEvent struct {
	ID          int64           `json:"id"`
	Topic       string          `json:"topic"`
	EventKey    string          `json:"event_key"`
	Payload     json.RawMessage `json:"payload"`
	CreatedAt   time.Time       `json:"created_at"`
	PublishedAt *time.Time      `json:"published_at,omitempty"`
}

// Installment model per Spec Section 2.5
type Installment struct {
	ID             int64       `json:"id"`
	LoanID         int64       `json:"loan_id"`
	Seq            int         `json:"seq"`
	DueDate        time.Time   `json:"due_date"`
	PrincipalDue   money.Money `json:"principal_due"`
	InterestDue    money.Money `json:"interest_due"`
	Status         string      `json:"status"`
	LateFeeCharged bool        `json:"late_fee_charged"`
	Source         string      `json:"source"`
}

// Payment model per Spec Section 2.6
type Payment struct {
	ID            int64       `json:"id"`
	InstallmentID int64       `json:"installment_id"`
	Attempt       int         `json:"attempt"`
	Amount        money.Money `json:"amount"`
	Source        string      `json:"source"`
	CreatedAt     time.Time   `json:"created_at"`
}

// Return model per Spec Section 2.7
type Return struct {
	ID               int64       `json:"id"`
	ReturnID         string      `json:"return_id"`
	LoanID           int64       `json:"loan_id"`
	Amount           money.Money `json:"amount"` // in paise
	PrincipalReduced money.Money `json:"principal_reduced"`
	ExcessRefund     money.Money `json:"excess_refund"`
	Source           string      `json:"source"`
	CreatedAt        time.Time   `json:"created_at"`
}

// ProcessReturnRequest payload from shop per Spec Section 2.7 & 6.2
type ProcessReturnRequest struct {
	ReturnID string      `json:"return_id"`
	Amount   money.Money `json:"amount"`
}

// ProcessReturnResponse returned after return is recorded per Spec Section 2.7
type ProcessReturnResponse struct {
	ReturnID         string      `json:"return_id"`
	LoanID           int64       `json:"loan_id"`
	Amount           money.Money `json:"amount"`
	PrincipalReduced money.Money `json:"principal_reduced"`
	ExcessRefund     money.Money `json:"excess_refund"`
	NewPrincipal     money.Money `json:"new_principal"`
	LoanState        string      `json:"loan_state"`
}

// LedgerClient executes postings against the double-entry ledger service
type LedgerClient interface {
	PostDisbursement(ctx context.Context, key string, customerID, merchantID string, financed, mdr, payout money.Money) error
	PostPrincipalRepayment(ctx context.Context, key string, customerID string, amount money.Money) error
	PostCollection(ctx context.Context, key string, customerID string, principal, interest money.Money) error
	PostLateFee(ctx context.Context, key string, amount money.Money) error
	PostWriteOff(ctx context.Context, key string, customerID string, amount money.Money) error
	PostReturn(ctx context.Context, key string, customerID, merchantID string, principalReduced, excessRefund, clawback, mdrReversal money.Money) error
}

// HTTPLedgerClient calls ledger-service over HTTP
type HTTPLedgerClient struct {
	baseURL    string
	httpClient *http.Client
}

func NewHTTPLedgerClient(baseURL string) *HTTPLedgerClient {
	return &HTTPLedgerClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
}

func (c *HTTPLedgerClient) doPost(ctx context.Context, reqBody ledger.PostingRequest) error {
	data, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/postings", strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("ledger request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("ledger returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	return nil
}

func (c *HTTPLedgerClient) PostDisbursement(ctx context.Context, key string, customerID, merchantID string, financed, mdr, payout money.Money) error {
	entries := []ledger.EntryRequest{
		{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: customerID, Debit: financed, Credit: 0},
		{AccountType: ledger.AccountTypeMerchantPayable, OwnerID: merchantID, Debit: 0, Credit: payout},
	}
	if mdr > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeMDRIncome,
			OwnerID:     "platform",
			Debit:       0,
			Credit:      mdr,
		})
	}
	return c.doPost(ctx, ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "loan funded disbursement",
		Entries:        entries,
	})
}

func (c *HTTPLedgerClient) PostPrincipalRepayment(ctx context.Context, key string, customerID string, amount money.Money) error {
	return c.doPost(ctx, ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "principal repayment",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: amount, Credit: 0},
			{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: customerID, Debit: 0, Credit: amount},
		},
	})
}

func (c *HTTPLedgerClient) PostCollection(ctx context.Context, key string, customerID string, principal, interest money.Money) error {
	total := principal + interest
	entries := []ledger.EntryRequest{
		{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: total, Credit: 0},
	}
	if principal > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeCustomerPrincipalReceivable,
			OwnerID:     customerID,
			Debit:       0,
			Credit:      principal,
		})
	}
	if interest > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeInterestIncome,
			OwnerID:     "platform",
			Debit:       0,
			Credit:      interest,
		})
	}
	return c.doPost(ctx, ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "installment collection",
		Entries:        entries,
	})
}

func (c *HTTPLedgerClient) PostLateFee(ctx context.Context, key string, amount money.Money) error {
	return c.doPost(ctx, ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "late fee collected",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: amount, Credit: 0},
			{AccountType: ledger.AccountTypeFeeIncome, OwnerID: "platform", Debit: 0, Credit: amount},
		},
	})
}

func (c *HTTPLedgerClient) PostWriteOff(ctx context.Context, key string, customerID string, amount money.Money) error {
	return c.doPost(ctx, ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "default write-off",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCreditLossExpense, OwnerID: "platform", Debit: amount, Credit: 0},
			{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: customerID, Debit: 0, Credit: amount},
		},
	})
}

func (c *HTTPLedgerClient) PostReturn(ctx context.Context, key string, customerID, merchantID string, principalReduced, excessRefund, clawback, mdrReversal money.Money) error {
	entries := []ledger.EntryRequest{
		{AccountType: ledger.AccountTypeMerchantClawbackReceivable, OwnerID: merchantID, Debit: clawback, Credit: 0},
	}
	// The MDR share of a very small return rounds to zero, and the ledger rejects zero entries.
	if mdrReversal > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeMDRIncome,
			OwnerID:     "platform",
			Debit:       mdrReversal,
			Credit:      0,
		})
	}
	if principalReduced > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeCustomerPrincipalReceivable,
			OwnerID:     customerID,
			Debit:       0,
			Credit:      principalReduced,
		})
	}
	if excessRefund > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeCash,
			OwnerID:     "platform",
			Debit:       0,
			Credit:      excessRefund,
		})
	}
	return c.doPost(ctx, ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "return of goods",
		Entries:        entries,
	})
}

// DirectLedgerClient directly calls an in-process ledger.Store (useful for testing)
type DirectLedgerClient struct {
	store ledger.Store
}

func NewDirectLedgerClient(store ledger.Store) *DirectLedgerClient {
	return &DirectLedgerClient{store: store}
}

func (c *DirectLedgerClient) PostDisbursement(ctx context.Context, key string, customerID, merchantID string, financed, mdr, payout money.Money) error {
	entries := []ledger.EntryRequest{
		{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: customerID, Debit: financed, Credit: 0},
		{AccountType: ledger.AccountTypeMerchantPayable, OwnerID: merchantID, Debit: 0, Credit: payout},
	}
	if mdr > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeMDRIncome,
			OwnerID:     "platform",
			Debit:       0,
			Credit:      mdr,
		})
	}
	req := ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "loan funded disbursement",
		Entries:        entries,
	}
	_, _, err := c.store.RecordPosting(ctx, req)
	return err
}

func (c *DirectLedgerClient) PostPrincipalRepayment(ctx context.Context, key string, customerID string, amount money.Money) error {
	req := ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "principal repayment",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: amount, Credit: 0},
			{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: customerID, Debit: 0, Credit: amount},
		},
	}
	_, _, err := c.store.RecordPosting(ctx, req)
	return err
}

func (c *DirectLedgerClient) PostCollection(ctx context.Context, key string, customerID string, principal, interest money.Money) error {
	total := principal + interest
	entries := []ledger.EntryRequest{
		{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: total, Credit: 0},
	}
	if principal > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeCustomerPrincipalReceivable,
			OwnerID:     customerID,
			Debit:       0,
			Credit:      principal,
		})
	}
	if interest > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeInterestIncome,
			OwnerID:     "platform",
			Debit:       0,
			Credit:      interest,
		})
	}
	req := ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "installment collection",
		Entries:        entries,
	}
	_, _, err := c.store.RecordPosting(ctx, req)
	return err
}

func (c *DirectLedgerClient) PostLateFee(ctx context.Context, key string, amount money.Money) error {
	req := ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "late fee collected",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCash, OwnerID: "platform", Debit: amount, Credit: 0},
			{AccountType: ledger.AccountTypeFeeIncome, OwnerID: "platform", Debit: 0, Credit: amount},
		},
	}
	_, _, err := c.store.RecordPosting(ctx, req)
	return err
}

func (c *DirectLedgerClient) PostWriteOff(ctx context.Context, key string, customerID string, amount money.Money) error {
	req := ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "default write-off",
		Entries: []ledger.EntryRequest{
			{AccountType: ledger.AccountTypeCreditLossExpense, OwnerID: "platform", Debit: amount, Credit: 0},
			{AccountType: ledger.AccountTypeCustomerPrincipalReceivable, OwnerID: customerID, Debit: 0, Credit: amount},
		},
	}
	_, _, err := c.store.RecordPosting(ctx, req)
	return err
}

func (c *DirectLedgerClient) PostReturn(ctx context.Context, key string, customerID, merchantID string, principalReduced, excessRefund, clawback, mdrReversal money.Money) error {
	entries := []ledger.EntryRequest{
		{AccountType: ledger.AccountTypeMerchantClawbackReceivable, OwnerID: merchantID, Debit: clawback, Credit: 0},
	}
	// The MDR share of a very small return rounds to zero, and the ledger rejects zero entries.
	if mdrReversal > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeMDRIncome,
			OwnerID:     "platform",
			Debit:       mdrReversal,
			Credit:      0,
		})
	}
	if principalReduced > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeCustomerPrincipalReceivable,
			OwnerID:     customerID,
			Debit:       0,
			Credit:      principalReduced,
		})
	}
	if excessRefund > 0 {
		entries = append(entries, ledger.EntryRequest{
			AccountType: ledger.AccountTypeCash,
			OwnerID:     "platform",
			Debit:       0,
			Credit:      excessRefund,
		})
	}
	req := ledger.PostingRequest{
		IdempotencyKey: key,
		Description:    "return of goods",
		Entries:        entries,
	}
	_, _, err := c.store.RecordPosting(ctx, req)
	return err
}

type ReturnLedgerInfo struct {
	CustomerID       string
	MerchantID       string
	PrincipalReduced money.Money
	ExcessRefund     money.Money
	Clawback         money.Money
	MDRReversal      money.Money
}

// InstallmentStatusUpdate changes the status and late-fee flag of one installment.
type InstallmentStatusUpdate struct {
	ID             int64
	Status         string
	LateFeeCharged bool
}

// LoanUpdate is a set of changes to one loan that must be applied atomically,
// together with the outbox events that announce them.
type LoanUpdate struct {
	LoanID            int64
	ExpectState       string // the update fails with ErrLoanStateChanged if state or principal differ
	ExpectPrincipal   money.Money
	NewState          string // empty keeps the current state
	CustomerID        string
	ExposureReduction money.Money
	NewInstallments   []Installment
	Installments      []InstallmentStatusUpdate
	Payment           *Payment
	Events            []OutboxEvent // only Topic, EventKey and Payload are used

	// PostLedger, if set, runs while the loan is locked and after the expectations were checked, so
	// the amounts posted cannot be outdated by a concurrent return. If it fails nothing is changed.
	// It must be idempotent: it runs again if the commit fails.
	PostLedger func(ctx context.Context) error
}

// CustomerRecord is a customer's track record with us, as used by the scorecard.
type CustomerRecord struct {
	LoansCount int                       `json:"loans_count"` // loans ever taken, in any state
	History    scorecard.CustomerHistory `json:"history"`
}

// Store abstracts lending_db persistence
type Store interface {
	CreateMerchant(ctx context.Context, m Merchant) error
	GetMerchant(ctx context.Context, id string) (*Merchant, error)

	CreateOrder(ctx context.Context, o Order) error
	GetOrder(ctx context.Context, orderID string) (*Order, error)
	UpdateOrderStatus(ctx context.Context, orderID, status string) error

	CreateOffer(ctx context.Context, off Offer) error
	GetOffer(ctx context.Context, offerID string) (*Offer, error)
	UpdateOfferStatus(ctx context.Context, offerID, status string) error

	CreatePendingLoan(ctx context.Context, loan Loan) (*Loan, error)
	GetLoan(ctx context.Context, loanID int64) (*Loan, error)
	GetLoanByOrderID(ctx context.Context, orderID string) (*Loan, error)
	ActivateLoan(ctx context.Context, loanID int64, disbursedAt time.Time, outboxPayload []byte) error
	GetPendingFundingLoans(ctx context.Context) ([]*Loan, error)
	GetActiveInterestFreeLoansDue(ctx context.Context, asOf time.Time) ([]*Loan, error)
	UpdateLoanState(ctx context.Context, loanID int64, state string) error
	UpdateLoanPrincipalAndState(ctx context.Context, loanID int64, principal money.Money, state string) error
	ApplyLoanUpdate(ctx context.Context, u LoanUpdate) error

	GetCustomerExposure(ctx context.Context, customerID string) (money.Money, error)
	GetCustomerRecord(ctx context.Context, customerID string, asOf time.Time) (*CustomerRecord, error)
	LockAndCheckExposure(ctx context.Context, customerID string, additionalAmount, exposureCap money.Money) (bool, money.Money, error)
	CommitExposureIncrease(ctx context.Context, customerID string, amount money.Money) error
	ReduceExposure(ctx context.Context, customerID string, amount money.Money) error
	ReserveFunding(ctx context.Context, customerID, orderID, offerID string, pendingLoan Loan, exposureCap money.Money) (*Loan, error)
	ProcessReturnTx(ctx context.Context, loanID int64, req ProcessReturnRequest, now time.Time) (*ProcessReturnResponse, *ReturnLedgerInfo, error)

	CreateInstallments(ctx context.Context, installments []Installment) error
	GetDueInstallments(ctx context.Context, asOf time.Time) ([]Installment, error)
	GetInstallmentsByLoan(ctx context.Context, loanID int64) ([]Installment, error)
	UpdateInstallmentStatus(ctx context.Context, id int64, status string, lateFeeCharged bool) error
	UpdateInstallments(ctx context.Context, installments []Installment) error
	RecordPayment(ctx context.Context, p Payment) error

	CreateReturn(ctx context.Context, r Return) error
	GetReturnByReturnID(ctx context.Context, returnID string) (*Return, error)
	GetReturnsByLoanID(ctx context.Context, loanID int64) ([]Return, error)

	GetOutboxEvents(ctx context.Context, topic string) ([]OutboxEvent, error)
	AddOutboxEvent(ctx context.Context, topic, eventKey string, payload []byte) error
}

// OutstandingPrincipalSQL is the principal still owed on loan l: all of it until the free period
// ends (including while funding is pending), afterwards whatever the unpaid installments carry.
const OutstandingPrincipalSQL = `CASE
	WHEN l.state IN ('PENDING_FUNDING', 'ACTIVE_INTEREST_FREE') THEN l.principal
	WHEN l.state IN ('ACTIVE_EMI', 'DELINQUENT') THEN COALESCE((
		SELECT SUM(oi.principal_due) FROM installments oi
		WHERE oi.loan_id = l.id AND oi.status NOT IN ('PAID', 'DEFAULTED')), 0)
	ELSE 0 END`

// PGStore implements Store backed by PostgreSQL (lending_db)
type PGStore struct {
	pool *pgxpool.Pool
}

func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool}
}

func (s *PGStore) CreateMerchant(ctx context.Context, m Merchant) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO merchants (id, name, category, rating, secret, return_rate, source)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			rating = EXCLUDED.rating,
			secret = EXCLUDED.secret,
			return_rate = EXCLUDED.return_rate
	`, m.ID, m.Name, m.Category, m.Rating, m.Secret, m.ReturnRate, "run")
	return err
}

func (s *PGStore) GetMerchant(ctx context.Context, id string) (*Merchant, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, name, category, rating, secret, return_rate, source, created_at
		FROM merchants WHERE id = $1
	`, id)
	var m Merchant
	err := row.Scan(&m.ID, &m.Name, &m.Category, &m.Rating, &m.Secret, &m.ReturnRate, &m.Source, &m.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrMerchantNotFound
		}
		return nil, err
	}
	return &m, nil
}

func (s *PGStore) CreateOrder(ctx context.Context, o Order) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO orders (order_id, merchant_id, customer_id, amount, status, source)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (order_id) DO NOTHING
	`, o.OrderID, o.MerchantID, o.CustomerID, int64(o.Amount), o.Status, "run")
	return err
}

func (s *PGStore) GetOrder(ctx context.Context, orderID string) (*Order, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, order_id, merchant_id, customer_id, amount, status, source, created_at
		FROM orders WHERE order_id = $1
	`, orderID)
	var o Order
	var amt int64
	err := row.Scan(&o.ID, &o.OrderID, &o.MerchantID, &o.CustomerID, &amt, &o.Status, &o.Source, &o.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrOrderNotFound
		}
		return nil, err
	}
	o.Amount = money.Money(amt)
	return &o, nil
}

func (s *PGStore) UpdateOrderStatus(ctx context.Context, orderID, status string) error {
	_, err := s.pool.Exec(ctx, `UPDATE orders SET status = $1 WHERE order_id = $2`, status, orderID)
	return err
}

func (s *PGStore) CreateOffer(ctx context.Context, off Offer) error {
	termsJSON, err := json.Marshal(off.Terms)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO offers (id, order_id, decision_id, terms_json, expires_at, status, source)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING
	`, off.ID, off.OrderID, off.DecisionID, termsJSON, off.ExpiresAt, off.Status, "run")
	return err
}

func (s *PGStore) GetOffer(ctx context.Context, offerID string) (*Offer, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, order_id, decision_id, terms_json, expires_at, status, source, created_at
		FROM offers WHERE id = $1
	`, offerID)
	var off Offer
	var termsJSON []byte
	err := row.Scan(&off.ID, &off.OrderID, &off.DecisionID, &termsJSON, &off.ExpiresAt, &off.Status, &off.Source, &off.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrOfferNotFound
		}
		return nil, err
	}
	if err := json.Unmarshal(termsJSON, &off.Terms); err != nil {
		return nil, fmt.Errorf("unmarshal offer terms: %w", err)
	}
	return &off, nil
}

func (s *PGStore) UpdateOfferStatus(ctx context.Context, offerID, status string) error {
	_, err := s.pool.Exec(ctx, `UPDATE offers SET status = $1 WHERE id = $2`, status, offerID)
	return err
}

func (s *PGStore) CreatePendingLoan(ctx context.Context, loan Loan) (*Loan, error) {
	row := s.pool.QueryRow(ctx, `
		INSERT INTO loans (
			order_id, customer_id, merchant_id, principal, down_payment,
			mdr, tier, free_days, free_end_date, annual_rate_bps,
			tenor_months, state, source
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13
		)
		ON CONFLICT (order_id) DO UPDATE SET
			state = loans.state
		RETURNING id, order_id, customer_id, merchant_id, principal, down_payment,
		          mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months,
		          state, disbursed_at, source, created_at
	`,
		loan.OrderID, loan.CustomerID, loan.MerchantID, int64(loan.Principal), int64(loan.DownPayment),
		int64(loan.MDR), loan.Tier, loan.FreeDays, loan.FreeEndDate, int(loan.AnnualRateBps),
		loan.TenorMonths, StatePendingFunding, "run",
	)

	var res Loan
	var principal, downPayment, mdr int64
	var rateBps int
	err := row.Scan(
		&res.ID, &res.OrderID, &res.CustomerID, &res.MerchantID, &principal, &downPayment,
		&mdr, &res.Tier, &res.FreeDays, &res.FreeEndDate, &rateBps, &res.TenorMonths,
		&res.State, &res.DisbursedAt, &res.Source, &res.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	res.Principal = money.Money(principal)
	res.DownPayment = money.Money(downPayment)
	res.MDR = money.Money(mdr)
	res.AnnualRateBps = money.RateBps(rateBps)
	return &res, nil
}

func (s *PGStore) GetLoan(ctx context.Context, loanID int64) (*Loan, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, order_id, customer_id, merchant_id, principal, down_payment,
		       mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months,
		       state, disbursed_at, source, created_at
		FROM loans WHERE id = $1
	`, loanID)

	var res Loan
	var principal, downPayment, mdr int64
	var rateBps int
	err := row.Scan(
		&res.ID, &res.OrderID, &res.CustomerID, &res.MerchantID, &principal, &downPayment,
		&mdr, &res.Tier, &res.FreeDays, &res.FreeEndDate, &rateBps, &res.TenorMonths,
		&res.State, &res.DisbursedAt, &res.Source, &res.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrLoanNotFound
		}
		return nil, err
	}
	res.Principal = money.Money(principal)
	res.DownPayment = money.Money(downPayment)
	res.MDR = money.Money(mdr)
	res.AnnualRateBps = money.RateBps(rateBps)
	return &res, nil
}

func (s *PGStore) GetLoanByOrderID(ctx context.Context, orderID string) (*Loan, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, order_id, customer_id, merchant_id, principal, down_payment,
		       mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months,
		       state, disbursed_at, source, created_at
		FROM loans WHERE order_id = $1
	`, orderID)

	var res Loan
	var principal, downPayment, mdr int64
	var rateBps int
	err := row.Scan(
		&res.ID, &res.OrderID, &res.CustomerID, &res.MerchantID, &principal, &downPayment,
		&mdr, &res.Tier, &res.FreeDays, &res.FreeEndDate, &rateBps, &res.TenorMonths,
		&res.State, &res.DisbursedAt, &res.Source, &res.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrLoanNotFound
		}
		return nil, err
	}
	res.Principal = money.Money(principal)
	res.DownPayment = money.Money(downPayment)
	res.MDR = money.Money(mdr)
	res.AnnualRateBps = money.RateBps(rateBps)
	return &res, nil
}

func (s *PGStore) ActivateLoan(ctx context.Context, loanID int64, disbursedAt time.Time, outboxPayload []byte) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var orderID string
	err = tx.QueryRow(ctx, `
		UPDATE loans
		SET state = $1, disbursed_at = $2
		WHERE id = $3 AND state = $4
		RETURNING order_id
	`, StateActiveInterestFree, disbursedAt, loanID, StatePendingFunding).Scan(&orderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}

	_, err = tx.Exec(ctx, `UPDATE orders SET status = $1 WHERE order_id = $2`, OrderStatusFunded, orderID)
	if err != nil {
		return err
	}

	// Insert loan.created outbox event
	_, err = tx.Exec(ctx, `
		INSERT INTO outbox (topic, event_key, payload)
		VALUES ($1, $2, $3)
	`, "loan.events", fmt.Sprintf("%d", loanID), outboxPayload)
	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func (s *PGStore) GetPendingFundingLoans(ctx context.Context) ([]*Loan, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, order_id, customer_id, merchant_id, principal, down_payment,
		       mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months,
		       state, disbursed_at, source, created_at
		FROM loans
		WHERE state = $1
		ORDER BY id ASC
	`, StatePendingFunding)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*Loan
	for rows.Next() {
		var res Loan
		var principal, downPayment, mdr int64
		var rateBps int
		err := rows.Scan(
			&res.ID, &res.OrderID, &res.CustomerID, &res.MerchantID, &principal, &downPayment,
			&mdr, &res.Tier, &res.FreeDays, &res.FreeEndDate, &rateBps, &res.TenorMonths,
			&res.State, &res.DisbursedAt, &res.Source, &res.CreatedAt,
		)
		if err != nil {
			return nil, err
		}
		res.Principal = money.Money(principal)
		res.DownPayment = money.Money(downPayment)
		res.MDR = money.Money(mdr)
		res.AnnualRateBps = money.RateBps(rateBps)
		result = append(result, &res)
	}
	return result, rows.Err()
}

func (s *PGStore) GetCustomerExposure(ctx context.Context, customerID string) (money.Money, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT outstanding_principal
		FROM customer_exposure
		WHERE customer_id = $1
	`, customerID)
	var exp int64
	if err := row.Scan(&exp); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	return money.Money(exp), nil
}

// GetCustomerRecord summarizes a customer's loans as of asOf. An installment counts as due once its
// due date has passed or it was paid, as on time if the first debit succeeded, and as a late payment
// if it incurred a late fee. Installments settled by a return (nothing due) are ignored.
func (s *PGStore) GetCustomerRecord(ctx context.Context, customerID string, asOf time.Time) (*CustomerRecord, error) {
	var rec CustomerRecord
	var largest int64
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE l.state = 'CLOSED'), COALESCE(MAX(o.amount), 0)
		FROM loans l
		JOIN orders o ON o.order_id = l.order_id
		WHERE l.customer_id = $1
	`, customerID).Scan(&rec.LoansCount, &rec.History.LoansCompleted, &largest)
	if err != nil {
		return nil, fmt.Errorf("customer loans: %w", err)
	}
	rec.History.IsNewCustomer = rec.LoansCount == 0
	rec.History.LargestPastOrder = money.Money(largest)

	recent, older := asOf.AddDate(0, -3, 0), asOf.AddDate(0, -12, 0)
	err = s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE i.status = 'PAID' AND EXISTS (
				SELECT 1 FROM payments p WHERE p.installment_id = i.id AND p.attempt = 1)),
			COUNT(*) FILTER (WHERE i.late_fee_charged AND i.due_date > $3),
			COUNT(*) FILTER (WHERE i.late_fee_charged AND i.due_date <= $3 AND i.due_date > $4),
			COUNT(*) FILTER (WHERE i.late_fee_charged AND i.due_date <= $4)
		FROM installments i
		JOIN loans l ON l.id = i.loan_id
		WHERE l.customer_id = $1
		  AND i.principal_due + i.interest_due > 0
		  AND (i.status = 'PAID' OR i.due_date <= $2)
	`, customerID, asOf, recent, older).Scan(
		&rec.History.InstallmentsDue, &rec.History.InstallmentsPaidOnTime,
		&rec.History.LatePaymentsLast3m, &rec.History.LatePayments4To12m, &rec.History.LatePaymentsOlder,
	)
	if err != nil {
		return nil, fmt.Errorf("customer installments: %w", err)
	}

	if rec.History.CurrentExposure, err = s.GetCustomerExposure(ctx, customerID); err != nil {
		return nil, fmt.Errorf("customer exposure: %w", err)
	}
	return &rec, nil
}

func (s *PGStore) LockAndCheckExposure(ctx context.Context, customerID string, additionalAmount, exposureCap money.Money) (bool, money.Money, error) {
	// First ensure row exists
	_, err := s.pool.Exec(ctx, `
		INSERT INTO customer_exposure (customer_id, outstanding_principal, source)
		VALUES ($1, 0, 'run')
		ON CONFLICT (customer_id) DO NOTHING
	`, customerID)
	if err != nil {
		return false, 0, err
	}

	// Lock row for update
	row := s.pool.QueryRow(ctx, `
		SELECT outstanding_principal
		FROM customer_exposure
		WHERE customer_id = $1
		FOR UPDATE
	`, customerID)

	var currentExp int64
	if err := row.Scan(&currentExp); err != nil {
		return false, 0, err
	}

	curr := money.Money(currentExp)
	if curr+additionalAmount > exposureCap {
		return false, curr, nil
	}
	return true, curr, nil
}

func (s *PGStore) CommitExposureIncrease(ctx context.Context, customerID string, amount money.Money) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE customer_exposure
		SET outstanding_principal = outstanding_principal + $1, updated_at = NOW()
		WHERE customer_id = $2
	`, int64(amount), customerID)
	return err
}

func (s *PGStore) ReserveFunding(ctx context.Context, customerID, orderID, offerID string, pendingLoan Loan, exposureCap money.Money) (*Loan, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_exposure (customer_id, outstanding_principal, source)
		VALUES ($1, 0, 'run')
		ON CONFLICT (customer_id) DO NOTHING
	`, customerID); err != nil {
		return nil, err
	}

	var currentExp int64
	if err := tx.QueryRow(ctx, `
		SELECT outstanding_principal
		FROM customer_exposure
		WHERE customer_id = $1
		FOR UPDATE
	`, customerID).Scan(&currentExp); err != nil {
		return nil, err
	}

	// Check if loan already exists for this order (concurrent accept of same offer)
	var existing Loan
	var exPrincipal, exDownPayment, exMDR int64
	var exRateBps int
	err = tx.QueryRow(ctx, `
		SELECT id, order_id, customer_id, merchant_id, principal, down_payment,
		       mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months,
		       state, disbursed_at, source, created_at
		FROM loans
		WHERE order_id = $1
		FOR UPDATE
	`, orderID).Scan(
		&existing.ID, &existing.OrderID, &existing.CustomerID, &existing.MerchantID,
		&exPrincipal, &exDownPayment, &exMDR, &existing.Tier, &existing.FreeDays,
		&existing.FreeEndDate, &exRateBps, &existing.TenorMonths, &existing.State,
		&existing.DisbursedAt, &existing.Source, &existing.CreatedAt,
	)
	if err == nil {
		existing.Principal = money.Money(exPrincipal)
		existing.DownPayment = money.Money(exDownPayment)
		existing.MDR = money.Money(exMDR)
		existing.AnnualRateBps = money.RateBps(exRateBps)
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &existing, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	if money.Money(currentExp)+pendingLoan.Principal > exposureCap {
		return nil, ErrExposureCapExceeded
	}

	var created Loan
	var crPrincipal, crDownPayment, crMDR int64
	var crRateBps int
	err = tx.QueryRow(ctx, `
		INSERT INTO loans (
			order_id, customer_id, merchant_id, principal, down_payment,
			mdr, tier, free_days, free_end_date, annual_rate_bps,
			tenor_months, state, source
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13
		)
		RETURNING id, order_id, customer_id, merchant_id, principal, down_payment,
		          mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months,
		          state, disbursed_at, source, created_at
	`,
		pendingLoan.OrderID, pendingLoan.CustomerID, pendingLoan.MerchantID,
		int64(pendingLoan.Principal), int64(pendingLoan.DownPayment), int64(pendingLoan.MDR),
		pendingLoan.Tier, pendingLoan.FreeDays, pendingLoan.FreeEndDate, int(pendingLoan.AnnualRateBps),
		pendingLoan.TenorMonths, StatePendingFunding, "run",
	).Scan(
		&created.ID, &created.OrderID, &created.CustomerID, &created.MerchantID,
		&crPrincipal, &crDownPayment, &crMDR, &created.Tier, &created.FreeDays,
		&created.FreeEndDate, &crRateBps, &created.TenorMonths, &created.State,
		&created.DisbursedAt, &created.Source, &created.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	created.Principal = money.Money(crPrincipal)
	created.DownPayment = money.Money(crDownPayment)
	created.MDR = money.Money(crMDR)
	created.AnnualRateBps = money.RateBps(crRateBps)

	if _, err := tx.Exec(ctx, `UPDATE orders SET status = $1 WHERE order_id = $2`, OrderStatusFunding, orderID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE offers SET status = $1 WHERE id = $2`, OfferStatusAccepted, offerID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_exposure
		SET outstanding_principal = outstanding_principal + $1, updated_at = NOW()
		WHERE customer_id = $2
	`, int64(pendingLoan.Principal), customerID); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &created, nil
}

func (s *PGStore) ProcessReturnTx(
	ctx context.Context,
	loanID int64,
	req ProcessReturnRequest,
	now time.Time,
) (*ProcessReturnResponse, *ReturnLedgerInfo, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)

	// 1. Lock loan row FIRST so concurrent retries serialize before checking returns
	var loan Loan
	var principal, downPayment, mdr int64
	var rateBps int
	err = tx.QueryRow(ctx, `
		SELECT id, order_id, customer_id, merchant_id, principal, down_payment,
		       mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months,
		       state, disbursed_at, source, created_at
		FROM loans
		WHERE id = $1
		FOR UPDATE
	`, loanID).Scan(
		&loan.ID, &loan.OrderID, &loan.CustomerID, &loan.MerchantID, &principal, &downPayment,
		&mdr, &loan.Tier, &loan.FreeDays, &loan.FreeEndDate, &rateBps, &loan.TenorMonths,
		&loan.State, &loan.DisbursedAt, &loan.Source, &loan.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrLoanNotFound
		}
		return nil, nil, err
	}
	loan.Principal = money.Money(principal)
	loan.DownPayment = money.Money(downPayment)
	loan.MDR = money.Money(mdr)
	loan.AnnualRateBps = money.RateBps(rateBps)

	// 2. Determine current outstanding principal (locking unpaid installments if converted)
	var pCurr money.Money
	var unpaidInsts []Installment
	switch loan.State {
	case StateActiveInterestFree:
		pCurr = loan.Principal
	case StateActiveEMI, StateDelinquent:
		rows, err := tx.Query(ctx, `
			SELECT id, loan_id, seq, due_date, principal_due, interest_due, status, late_fee_charged, source
			FROM installments
			WHERE loan_id = $1
			ORDER BY seq ASC
			FOR UPDATE
		`, loan.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("get installments: %w", err)
		}
		for rows.Next() {
			var inst Installment
			var pDue, iDue int64
			if err := rows.Scan(&inst.ID, &inst.LoanID, &inst.Seq, &inst.DueDate, &pDue, &iDue, &inst.Status, &inst.LateFeeCharged, &inst.Source); err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("scan installment: %w", err)
			}
			inst.PrincipalDue = money.Money(pDue)
			inst.InterestDue = money.Money(iDue)
			if inst.Status != InstallmentPaid && inst.Status != InstallmentDefaulted {
				unpaidInsts = append(unpaidInsts, inst)
				pCurr += inst.PrincipalDue
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, fmt.Errorf("get installments: %w", err)
		}
	}

	// 3. Idempotency check inside the loan lock
	var existing Return
	var exAmt, exPRed, exERef int64
	err = tx.QueryRow(ctx, `
		SELECT id, return_id, loan_id, amount, principal_reduced, excess_refund, source, created_at
		FROM returns
		WHERE return_id = $1
	`, req.ReturnID).Scan(&existing.ID, &existing.ReturnID, &existing.LoanID, &exAmt, &exPRed, &exERef, &existing.Source, &existing.CreatedAt)
	if err == nil {
		existing.Amount = money.Money(exAmt)
		existing.PrincipalReduced = money.Money(exPRed)
		existing.ExcessRefund = money.Money(exERef)
		if existing.LoanID != loanID {
			return nil, nil, fmt.Errorf("%w: return_id %s belongs to a different loan", ErrReturnConflict, req.ReturnID)
		}
		if existing.Amount != req.Amount {
			return nil, nil, fmt.Errorf("%w: return_id %s already processed with a different amount", ErrReturnConflict, req.ReturnID)
		}
		return replayReturn(&existing, &loan, pCurr)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("check return: %w", err)
	}

	if loan.State != StateActiveInterestFree && loan.State != StateActiveEMI && loan.State != StateDelinquent && loan.State != StateClosed {
		return nil, nil, fmt.Errorf("%w: loan is in state %s and cannot accept returns", ErrInvalidReturn, loan.State)
	}

	// 4. Cap return amount at original order amount minus prior returns
	var totalReturned int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0) FROM returns WHERE loan_id = $1`, loan.ID).Scan(&totalReturned); err != nil {
		return nil, nil, fmt.Errorf("sum prior returns: %w", err)
	}
	var orderAmount int64
	var originalOrderAmount money.Money
	if err := tx.QueryRow(ctx, `SELECT amount FROM orders WHERE order_id = $1`, loan.OrderID).Scan(&orderAmount); err == nil && orderAmount > 0 {
		originalOrderAmount = money.Money(orderAmount)
	} else {
		originalOrderAmount = pCurr + loan.DownPayment + money.Money(totalReturned)
	}
	maxReturnable := originalOrderAmount - money.Money(totalReturned)
	if maxReturnable < 0 {
		maxReturnable = 0
	}
	R := req.Amount
	if R > maxReturnable {
		return nil, nil, fmt.Errorf("%w: return amount %d exceeds remaining returnable amount %d", ErrReturnExceedsCap, R, maxReturnable)
	}

	// 5. Compute P, E, MDR reversal, clawback
	var P, E money.Money
	if R <= pCurr {
		P = R
		E = 0
	} else {
		P = pCurr
		E = R - pCurr
	}
	mdrReversal, clawback, err := money.ComputeMDR(R, 400)
	if err != nil {
		return nil, nil, fmt.Errorf("compute mdr reversal: %w", err)
	}

	// 6. Insert return record
	if _, err := tx.Exec(ctx, `
		INSERT INTO returns (return_id, loan_id, amount, principal_reduced, excess_refund, source, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, req.ReturnID, loan.ID, int64(R), int64(P), int64(E), "run", now); err != nil {
		return nil, nil, fmt.Errorf("save return: %w", err)
	}

	// 7. Reduce customer exposure
	if P > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE customer_exposure
			SET outstanding_principal = GREATEST(0, outstanding_principal - $1), updated_at = NOW()
			WHERE customer_id = $2
		`, int64(P), loan.CustomerID); err != nil {
			return nil, nil, fmt.Errorf("reduce exposure: %w", err)
		}
	}

	// 8. Update loan, installments, and outbox atomically
	newPrincipal, newState, outboxPayload, updatedInsts := computeReturnStateAndEvent(&loan, unpaidInsts, R, P, pCurr, req.ReturnID, now)
	if len(updatedInsts) > 0 {
		for _, inst := range updatedInsts {
			if _, err := tx.Exec(ctx, `
				UPDATE installments
				SET principal_due = $1, interest_due = $2, status = $3, late_fee_charged = $4
				WHERE id = $5
			`, int64(inst.PrincipalDue), int64(inst.InterestDue), inst.Status, inst.LateFeeCharged, inst.ID); err != nil {
				return nil, nil, fmt.Errorf("update installment: %w", err)
			}
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE loans SET principal = $1, state = $2 WHERE id = $3`, int64(loan.Principal-P), newState, loan.ID); err != nil {
		return nil, nil, fmt.Errorf("update loan: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO outbox (topic, event_key, payload) VALUES ($1, $2, $3)`, "loan.events", fmt.Sprintf("%d", loan.ID), outboxPayload); err != nil {
		return nil, nil, fmt.Errorf("insert outbox: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}

	resp := &ProcessReturnResponse{
		ReturnID:         req.ReturnID,
		LoanID:           loan.ID,
		Amount:           R,
		PrincipalReduced: P,
		ExcessRefund:     E,
		NewPrincipal:     newPrincipal,
		LoanState:        newState,
	}
	ledgerInfo := &ReturnLedgerInfo{
		CustomerID:       loan.CustomerID,
		MerchantID:       loan.MerchantID,
		PrincipalReduced: P,
		ExcessRefund:     E,
		Clawback:         clawback,
		MDRReversal:      mdrReversal,
	}
	return resp, ledgerInfo, nil
}

func (s *PGStore) GetOutboxEvents(ctx context.Context, topic string) ([]OutboxEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, topic, event_key, payload, created_at, published_at
		FROM outbox
		WHERE topic = $1
		ORDER BY id ASC
	`, topic)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []OutboxEvent
	for rows.Next() {
		var e OutboxEvent
		if err := rows.Scan(&e.ID, &e.Topic, &e.EventKey, &e.Payload, &e.CreatedAt, &e.PublishedAt); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

func (s *PGStore) GetActiveInterestFreeLoansDue(ctx context.Context, asOf time.Time) ([]*Loan, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, order_id, customer_id, merchant_id, principal, down_payment, mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months, state, disbursed_at, source, created_at
		FROM loans
		WHERE state = 'ACTIVE_INTEREST_FREE' AND free_end_date <= $1
		ORDER BY free_end_date ASC, id ASC
	`, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*Loan
	for rows.Next() {
		var res Loan
		var principal, downPayment, mdr int64
		var rateBps int
		err := rows.Scan(
			&res.ID, &res.OrderID, &res.CustomerID, &res.MerchantID, &principal, &downPayment,
			&mdr, &res.Tier, &res.FreeDays, &res.FreeEndDate, &rateBps, &res.TenorMonths,
			&res.State, &res.DisbursedAt, &res.Source, &res.CreatedAt,
		)
		if err != nil {
			return nil, err
		}
		res.Principal = money.Money(principal)
		res.DownPayment = money.Money(downPayment)
		res.MDR = money.Money(mdr)
		res.AnnualRateBps = money.RateBps(rateBps)
		result = append(result, &res)
	}
	return result, rows.Err()
}

func (s *PGStore) UpdateLoanState(ctx context.Context, loanID int64, state string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE loans SET state = $1 WHERE id = $2
	`, state, loanID)
	return err
}

func (s *PGStore) ReduceExposure(ctx context.Context, customerID string, amount money.Money) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE customer_exposure
		SET outstanding_principal = GREATEST(0, outstanding_principal - $1), updated_at = NOW()
		WHERE customer_id = $2
	`, int64(amount), customerID)
	return err
}

func (s *PGStore) AddOutboxEvent(ctx context.Context, topic, eventKey string, payload []byte) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO outbox (topic, event_key, payload, created_at)
		VALUES ($1, $2, $3, NOW())
	`, topic, eventKey, payload)
	return err
}

func (s *PGStore) CreateInstallments(ctx context.Context, installments []Installment) error {
	for _, inst := range installments {
		src := inst.Source
		if src == "" {
			src = "run"
		}
		_, err := s.pool.Exec(ctx, `
			INSERT INTO installments (loan_id, seq, due_date, principal_due, interest_due, status, late_fee_charged, source)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (loan_id, seq) DO NOTHING
		`, inst.LoanID, inst.Seq, inst.DueDate, int64(inst.PrincipalDue), int64(inst.InterestDue), inst.Status, inst.LateFeeCharged, src)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *PGStore) GetDueInstallments(ctx context.Context, asOf time.Time) ([]Installment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, loan_id, seq, due_date, principal_due, interest_due, status, late_fee_charged, source
		FROM installments
		WHERE status NOT IN ('PAID', 'DEFAULTED') AND due_date <= $1
		ORDER BY due_date ASC, id ASC
	`, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []Installment
	for rows.Next() {
		var inst Installment
		var pDue, iDue int64
		err := rows.Scan(
			&inst.ID, &inst.LoanID, &inst.Seq, &inst.DueDate, &pDue, &iDue,
			&inst.Status, &inst.LateFeeCharged, &inst.Source,
		)
		if err != nil {
			return nil, err
		}
		inst.PrincipalDue = money.Money(pDue)
		inst.InterestDue = money.Money(iDue)
		result = append(result, inst)
	}
	return result, rows.Err()
}

func (s *PGStore) GetInstallmentsByLoan(ctx context.Context, loanID int64) ([]Installment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, loan_id, seq, due_date, principal_due, interest_due, status, late_fee_charged, source
		FROM installments
		WHERE loan_id = $1
		ORDER BY seq ASC
	`, loanID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []Installment
	for rows.Next() {
		var inst Installment
		var pDue, iDue int64
		err := rows.Scan(
			&inst.ID, &inst.LoanID, &inst.Seq, &inst.DueDate, &pDue, &iDue,
			&inst.Status, &inst.LateFeeCharged, &inst.Source,
		)
		if err != nil {
			return nil, err
		}
		inst.PrincipalDue = money.Money(pDue)
		inst.InterestDue = money.Money(iDue)
		result = append(result, inst)
	}
	return result, rows.Err()
}

func (s *PGStore) UpdateInstallmentStatus(ctx context.Context, id int64, status string, lateFeeCharged bool) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE installments
		SET status = $1, late_fee_charged = $2
		WHERE id = $3
	`, status, lateFeeCharged, id)
	return err
}

func (s *PGStore) RecordPayment(ctx context.Context, p Payment) error {
	src := p.Source
	if src == "" {
		src = "run"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO payments (installment_id, attempt, amount, source, created_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (installment_id, attempt) DO NOTHING
	`, p.InstallmentID, p.Attempt, int64(p.Amount), src, p.CreatedAt)
	return err
}

func (s *PGStore) CreateReturn(ctx context.Context, r Return) error {
	src := r.Source
	if src == "" {
		src = "run"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO returns (return_id, loan_id, amount, principal_reduced, excess_refund, source, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, r.ReturnID, r.LoanID, int64(r.Amount), int64(r.PrincipalReduced), int64(r.ExcessRefund), src, r.CreatedAt)
	return err
}

func (s *PGStore) GetReturnByReturnID(ctx context.Context, returnID string) (*Return, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, return_id, loan_id, amount, principal_reduced, excess_refund, source, created_at
		FROM returns
		WHERE return_id = $1
	`, returnID)
	var r Return
	var amt, pRed, eRef int64
	if err := row.Scan(&r.ID, &r.ReturnID, &r.LoanID, &amt, &pRed, &eRef, &r.Source, &r.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	r.Amount = money.Money(amt)
	r.PrincipalReduced = money.Money(pRed)
	r.ExcessRefund = money.Money(eRef)
	return &r, nil
}

func (s *PGStore) GetReturnsByLoanID(ctx context.Context, loanID int64) ([]Return, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, return_id, loan_id, amount, principal_reduced, excess_refund, source, created_at
		FROM returns
		WHERE loan_id = $1
		ORDER BY id ASC
	`, loanID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var res []Return
	for rows.Next() {
		var r Return
		var amt, pRed, eRef int64
		if err := rows.Scan(&r.ID, &r.ReturnID, &r.LoanID, &amt, &pRed, &eRef, &r.Source, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Amount = money.Money(amt)
		r.PrincipalReduced = money.Money(pRed)
		r.ExcessRefund = money.Money(eRef)
		res = append(res, r)
	}
	return res, rows.Err()
}

func (s *PGStore) UpdateLoanPrincipalAndState(ctx context.Context, loanID int64, principal money.Money, state string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE loans SET principal = $1, state = $2 WHERE id = $3
	`, int64(principal), state, loanID)
	return err
}

func (s *PGStore) UpdateInstallments(ctx context.Context, installments []Installment) error {
	for _, inst := range installments {
		_, err := s.pool.Exec(ctx, `
			UPDATE installments
			SET principal_due = $1, interest_due = $2, status = $3, late_fee_charged = $4
			WHERE id = $5
		`, int64(inst.PrincipalDue), int64(inst.InterestDue), inst.Status, inst.LateFeeCharged, inst.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

// ApplyLoanUpdate applies all changes of u, including its outbox events, in one transaction.
func (s *PGStore) ApplyLoanUpdate(ctx context.Context, u LoanUpdate) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var state string
	var principal int64
	if err := tx.QueryRow(ctx, `SELECT state, principal FROM loans WHERE id = $1 FOR UPDATE`, u.LoanID).Scan(&state, &principal); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrLoanNotFound
		}
		return err
	}
	if state != u.ExpectState || money.Money(principal) != u.ExpectPrincipal {
		return fmt.Errorf("%w: loan %d is %s with principal %d, expected %s with %d",
			ErrLoanStateChanged, u.LoanID, state, principal, u.ExpectState, u.ExpectPrincipal)
	}
	if u.PostLedger != nil {
		if err := u.PostLedger(ctx); err != nil {
			return err
		}
	}

	for _, inst := range u.NewInstallments {
		src := inst.Source
		if src == "" {
			src = "run"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO installments (loan_id, seq, due_date, principal_due, interest_due, status, late_fee_charged, source)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (loan_id, seq) DO NOTHING
		`, inst.LoanID, inst.Seq, inst.DueDate, int64(inst.PrincipalDue), int64(inst.InterestDue), inst.Status, inst.LateFeeCharged, src); err != nil {
			return fmt.Errorf("insert installment: %w", err)
		}
	}
	for _, up := range u.Installments {
		if _, err := tx.Exec(ctx, `
			UPDATE installments SET status = $1, late_fee_charged = $2 WHERE id = $3
		`, up.Status, up.LateFeeCharged, up.ID); err != nil {
			return fmt.Errorf("update installment: %w", err)
		}
	}
	if p := u.Payment; p != nil {
		src := p.Source
		if src == "" {
			src = "run"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO payments (installment_id, attempt, amount, source, created_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (installment_id, attempt) DO NOTHING
		`, p.InstallmentID, p.Attempt, int64(p.Amount), src, p.CreatedAt); err != nil {
			return fmt.Errorf("insert payment: %w", err)
		}
	}
	if u.ExposureReduction > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE customer_exposure
			SET outstanding_principal = GREATEST(0, outstanding_principal - $1), updated_at = NOW()
			WHERE customer_id = $2
		`, int64(u.ExposureReduction), u.CustomerID); err != nil {
			return fmt.Errorf("reduce exposure: %w", err)
		}
	}
	if u.NewState != "" {
		if _, err := tx.Exec(ctx, `UPDATE loans SET state = $1 WHERE id = $2`, u.NewState, u.LoanID); err != nil {
			return fmt.Errorf("update loan state: %w", err)
		}
	}
	for _, e := range u.Events {
		if _, err := tx.Exec(ctx, `INSERT INTO outbox (topic, event_key, payload) VALUES ($1, $2, $3)`, e.Topic, e.EventKey, e.Payload); err != nil {
			return fmt.Errorf("insert outbox: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// MemStore implements in-memory Store for unit tests and crash simulation
type MemStore struct {
	mu           sync.Mutex
	merchants    map[string]*Merchant
	orders       map[string]*Order
	offers       map[string]*Offer
	loans        map[int64]*Loan
	loansByOrd   map[string]*Loan
	exposure     map[string]money.Money
	outbox       []OutboxEvent
	installments map[int64]*Installment
	payments     []Payment
	returns      map[string]*Return
	nextLoanID   int64
	nextEventID  int64
	nextInstID   int64
	nextPayID    int64
	nextReturnID int64
}

func NewMemStore() *MemStore {
	return &MemStore{
		merchants:    make(map[string]*Merchant),
		orders:       make(map[string]*Order),
		offers:       make(map[string]*Offer),
		loans:        make(map[int64]*Loan),
		loansByOrd:   make(map[string]*Loan),
		exposure:     make(map[string]money.Money),
		installments: make(map[int64]*Installment),
		returns:      make(map[string]*Return),
		nextLoanID:   1,
		nextEventID:  1,
		nextInstID:   1,
		nextPayID:    1,
		nextReturnID: 1,
	}
}

func (m *MemStore) CreateMerchant(_ context.Context, merch Merchant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mCopy := merch
	m.merchants[merch.ID] = &mCopy
	return nil
}

func (m *MemStore) GetMerchant(_ context.Context, id string) (*Merchant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	merch, ok := m.merchants[id]
	if !ok {
		return nil, ErrMerchantNotFound
	}
	mCopy := *merch
	return &mCopy, nil
}

func (m *MemStore) CreateOrder(_ context.Context, o Order) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	oCopy := o
	m.orders[o.OrderID] = &oCopy
	return nil
}

func (m *MemStore) GetOrder(_ context.Context, orderID string) (*Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ord, ok := m.orders[orderID]
	if !ok {
		return nil, ErrOrderNotFound
	}
	oCopy := *ord
	return &oCopy, nil
}

func (m *MemStore) UpdateOrderStatus(_ context.Context, orderID, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ord, ok := m.orders[orderID]
	if !ok {
		return ErrOrderNotFound
	}
	ord.Status = status
	return nil
}

func (m *MemStore) CreateOffer(_ context.Context, off Offer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	offCopy := off
	m.offers[off.ID] = &offCopy
	return nil
}

func (m *MemStore) GetOffer(_ context.Context, offerID string) (*Offer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	off, ok := m.offers[offerID]
	if !ok {
		return nil, ErrOfferNotFound
	}
	offCopy := *off
	return &offCopy, nil
}

func (m *MemStore) UpdateOfferStatus(_ context.Context, offerID, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	off, ok := m.offers[offerID]
	if !ok {
		return ErrOfferNotFound
	}
	off.Status = status
	return nil
}

func (m *MemStore) CreatePendingLoan(_ context.Context, loan Loan) (*Loan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.loansByOrd[loan.OrderID]; ok {
		eCopy := *existing
		return &eCopy, nil
	}
	loanCopy := loan
	loanCopy.ID = m.nextLoanID
	m.nextLoanID++
	loanCopy.State = StatePendingFunding
	loanCopy.CreatedAt = time.Now().UTC()
	m.loans[loanCopy.ID] = &loanCopy
	m.loansByOrd[loanCopy.OrderID] = &loanCopy

	lCopy := loanCopy
	return &lCopy, nil
}

func (m *MemStore) GetLoan(_ context.Context, loanID int64) (*Loan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.loans[loanID]
	if !ok {
		return nil, ErrLoanNotFound
	}
	lCopy := *l
	return &lCopy, nil
}

func (m *MemStore) GetLoanByOrderID(_ context.Context, orderID string) (*Loan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.loansByOrd[orderID]
	if !ok {
		return nil, ErrLoanNotFound
	}
	lCopy := *l
	return &lCopy, nil
}

func (m *MemStore) ActivateLoan(_ context.Context, loanID int64, disbursedAt time.Time, outboxPayload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.loans[loanID]
	if !ok {
		return ErrLoanNotFound
	}
	if l.State != StatePendingFunding {
		return nil
	}
	l.State = StateActiveInterestFree
	l.DisbursedAt = &disbursedAt

	if ord, ok := m.orders[l.OrderID]; ok {
		ord.Status = OrderStatusFunded
	}

	m.outbox = append(m.outbox, OutboxEvent{
		ID:        m.nextEventID,
		Topic:     "loan.events",
		EventKey:  fmt.Sprintf("%d", loanID),
		Payload:   outboxPayload,
		CreatedAt: disbursedAt,
	})
	m.nextEventID++
	return nil
}

func (m *MemStore) GetPendingFundingLoans(_ context.Context) ([]*Loan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var pending []*Loan
	for _, l := range m.loans {
		if l.State == StatePendingFunding {
			lCopy := *l
			pending = append(pending, &lCopy)
		}
	}
	return pending, nil
}

func (m *MemStore) GetCustomerExposure(_ context.Context, customerID string) (money.Money, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exposure[customerID], nil
}

func (m *MemStore) GetCustomerRecord(_ context.Context, customerID string, asOf time.Time) (*CustomerRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := &CustomerRecord{}
	h := &rec.History
	h.CurrentExposure = m.exposure[customerID]

	firstTry := make(map[int64]bool)
	for _, p := range m.payments {
		if p.Attempt == 1 {
			firstTry[p.InstallmentID] = true
		}
	}
	recent, older := asOf.AddDate(0, -3, 0), asOf.AddDate(0, -12, 0)
	for _, l := range m.loans {
		if l.CustomerID != customerID {
			continue
		}
		rec.LoansCount++
		if l.State == StateClosed {
			h.LoansCompleted++
		}
		if o, ok := m.orders[l.OrderID]; ok {
			h.LargestPastOrder = max(h.LargestPastOrder, o.Amount)
		}
		for _, in := range m.installments {
			if in.LoanID != l.ID || in.PrincipalDue+in.InterestDue == 0 || (in.Status != InstallmentPaid && in.DueDate.After(asOf)) {
				continue
			}
			h.InstallmentsDue++
			if in.Status == InstallmentPaid && firstTry[in.ID] {
				h.InstallmentsPaidOnTime++
			}
			if in.LateFeeCharged {
				switch {
				case in.DueDate.After(recent):
					h.LatePaymentsLast3m++
				case in.DueDate.After(older):
					h.LatePayments4To12m++
				default:
					h.LatePaymentsOlder++
				}
			}
		}
	}
	h.IsNewCustomer = rec.LoansCount == 0
	return rec, nil
}

func (m *MemStore) LockAndCheckExposure(_ context.Context, customerID string, additionalAmount, exposureCap money.Money) (bool, money.Money, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	curr := m.exposure[customerID]
	if curr+additionalAmount > exposureCap {
		return false, curr, nil
	}
	return true, curr, nil
}

func (m *MemStore) CommitExposureIncrease(_ context.Context, customerID string, amount money.Money) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exposure[customerID] += amount
	return nil
}

func (m *MemStore) ReserveFunding(_ context.Context, customerID, orderID, offerID string, pendingLoan Loan, exposureCap money.Money) (*Loan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.loansByOrd[orderID]; ok {
		lCopy := *existing
		return &lCopy, nil
	}

	curr := m.exposure[customerID]
	if curr+pendingLoan.Principal > exposureCap {
		return nil, ErrExposureCapExceeded
	}

	lCopy := pendingLoan
	lCopy.ID = m.nextLoanID
	m.nextLoanID++
	lCopy.State = StatePendingFunding
	lCopy.CreatedAt = time.Now().UTC()
	m.loans[lCopy.ID] = &lCopy
	m.loansByOrd[orderID] = &lCopy

	if ord, ok := m.orders[orderID]; ok {
		ord.Status = OrderStatusFunding
	}
	if off, ok := m.offers[offerID]; ok {
		off.Status = OfferStatusAccepted
	}
	m.exposure[customerID] += pendingLoan.Principal

	ret := lCopy
	return &ret, nil
}

func (m *MemStore) ProcessReturnTx(
	_ context.Context,
	loanID int64,
	req ProcessReturnRequest,
	now time.Time,
) (*ProcessReturnResponse, *ReturnLedgerInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	loan, ok := m.loans[loanID]
	if !ok {
		return nil, nil, ErrLoanNotFound
	}

	var pCurr money.Money
	var unpaidInsts []Installment
	switch loan.State {
	case StateActiveInterestFree:
		pCurr = loan.Principal
	case StateActiveEMI, StateDelinquent:
		var loanInsts []Installment
		for _, inst := range m.installments {
			if inst.LoanID == loan.ID {
				loanInsts = append(loanInsts, *inst)
			}
		}
		sort.Slice(loanInsts, func(i, j int) bool {
			return loanInsts[i].Seq < loanInsts[j].Seq
		})
		for _, inst := range loanInsts {
			if inst.Status != InstallmentPaid && inst.Status != InstallmentDefaulted {
				unpaidInsts = append(unpaidInsts, inst)
				pCurr += inst.PrincipalDue
			}
		}
	}

	if existing, ok := m.returns[req.ReturnID]; ok {
		if existing.LoanID != loanID {
			return nil, nil, fmt.Errorf("%w: return_id %s belongs to a different loan", ErrReturnConflict, req.ReturnID)
		}
		if existing.Amount != req.Amount {
			return nil, nil, fmt.Errorf("%w: return_id %s already processed with a different amount", ErrReturnConflict, req.ReturnID)
		}
		return replayReturn(existing, loan, pCurr)
	}

	if loan.State != StateActiveInterestFree && loan.State != StateActiveEMI && loan.State != StateDelinquent && loan.State != StateClosed {
		return nil, nil, fmt.Errorf("%w: loan is in state %s and cannot accept returns", ErrInvalidReturn, loan.State)
	}

	var totalReturned money.Money
	for _, r := range m.returns {
		if r.LoanID == loan.ID {
			totalReturned += r.Amount
		}
	}
	var originalOrderAmount money.Money
	if ord, ok := m.orders[loan.OrderID]; ok && ord.Amount > 0 {
		originalOrderAmount = ord.Amount
	} else {
		originalOrderAmount = pCurr + loan.DownPayment + totalReturned
	}
	maxReturnable := originalOrderAmount - totalReturned
	if maxReturnable < 0 {
		maxReturnable = 0
	}
	R := req.Amount
	if R > maxReturnable {
		return nil, nil, fmt.Errorf("%w: return amount %d exceeds remaining returnable amount %d", ErrReturnExceedsCap, R, maxReturnable)
	}

	var P, E money.Money
	if R <= pCurr {
		P = R
		E = 0
	} else {
		P = pCurr
		E = R - pCurr
	}
	mdrReversal, clawback, err := money.ComputeMDR(R, 400)
	if err != nil {
		return nil, nil, fmt.Errorf("compute mdr reversal: %w", err)
	}

	rCopy := Return{
		ID:               m.nextReturnID,
		ReturnID:         req.ReturnID,
		LoanID:           loan.ID,
		Amount:           R,
		PrincipalReduced: P,
		ExcessRefund:     E,
		Source:           "run",
		CreatedAt:        now,
	}
	m.nextReturnID++
	m.returns[req.ReturnID] = &rCopy

	if P > 0 {
		if m.exposure[loan.CustomerID] >= P {
			m.exposure[loan.CustomerID] -= P
		} else {
			m.exposure[loan.CustomerID] = 0
		}
	}

	newPrincipal, newState, outboxPayload, updatedInsts := computeReturnStateAndEvent(loan, unpaidInsts, R, P, pCurr, req.ReturnID, now)
	for _, up := range updatedInsts {
		upCopy := up
		m.installments[up.ID] = &upCopy
	}
	loan.Principal -= P
	loan.State = newState
	m.outbox = append(m.outbox, OutboxEvent{
		ID:        m.nextEventID,
		Topic:     "loan.events",
		EventKey:  fmt.Sprintf("%d", loan.ID),
		Payload:   outboxPayload,
		CreatedAt: now,
	})
	m.nextEventID++

	resp := &ProcessReturnResponse{
		ReturnID:         req.ReturnID,
		LoanID:           loan.ID,
		Amount:           R,
		PrincipalReduced: P,
		ExcessRefund:     E,
		NewPrincipal:     newPrincipal,
		LoanState:        newState,
	}
	ledgerInfo := &ReturnLedgerInfo{
		CustomerID:       loan.CustomerID,
		MerchantID:       loan.MerchantID,
		PrincipalReduced: P,
		ExcessRefund:     E,
		Clawback:         clawback,
		MDRReversal:      mdrReversal,
	}
	return resp, ledgerInfo, nil
}

func (m *MemStore) GetOutboxEvents(_ context.Context, topic string) ([]OutboxEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var evs []OutboxEvent
	for _, e := range m.outbox {
		if e.Topic == topic {
			evs = append(evs, e)
		}
	}
	return evs, nil
}

func (m *MemStore) GetActiveInterestFreeLoansDue(_ context.Context, asOf time.Time) ([]*Loan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []*Loan
	for _, l := range m.loans {
		if l.State == StateActiveInterestFree && !l.FreeEndDate.After(asOf) {
			lCopy := *l
			result = append(result, &lCopy)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].FreeEndDate.Equal(result[j].FreeEndDate) {
			return result[i].ID < result[j].ID
		}
		return result[i].FreeEndDate.Before(result[j].FreeEndDate)
	})
	return result, nil
}

func (m *MemStore) UpdateLoanState(_ context.Context, loanID int64, state string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.loans[loanID]
	if !ok {
		return ErrLoanNotFound
	}
	l.State = state
	return nil
}

func (m *MemStore) ReduceExposure(_ context.Context, customerID string, amount money.Money) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exposure[customerID] -= amount
	if m.exposure[customerID] < 0 {
		m.exposure[customerID] = 0
	}
	return nil
}

func (m *MemStore) AddOutboxEvent(_ context.Context, topic, eventKey string, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outbox = append(m.outbox, OutboxEvent{
		ID:        m.nextEventID,
		Topic:     topic,
		EventKey:  eventKey,
		Payload:   payload,
		CreatedAt: time.Now().UTC(),
	})
	m.nextEventID++
	return nil
}

func (m *MemStore) CreateInstallments(_ context.Context, installments []Installment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, inst := range installments {
		instCopy := inst
		instCopy.ID = m.nextInstID
		m.nextInstID++
		m.installments[instCopy.ID] = &instCopy
	}
	return nil
}

func (m *MemStore) GetDueInstallments(_ context.Context, asOf time.Time) ([]Installment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Installment
	for _, inst := range m.installments {
		if inst.Status != InstallmentPaid && inst.Status != InstallmentDefaulted && !inst.DueDate.After(asOf) {
			result = append(result, *inst)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].DueDate.Equal(result[j].DueDate) {
			return result[i].ID < result[j].ID
		}
		return result[i].DueDate.Before(result[j].DueDate)
	})
	return result, nil
}

func (m *MemStore) GetInstallmentsByLoan(_ context.Context, loanID int64) ([]Installment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Installment
	for _, inst := range m.installments {
		if inst.LoanID == loanID {
			result = append(result, *inst)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Seq < result[j].Seq
	})
	return result, nil
}

func (m *MemStore) UpdateInstallmentStatus(_ context.Context, id int64, status string, lateFeeCharged bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.installments[id]
	if !ok {
		return fmt.Errorf("installment %d not found", id)
	}
	inst.Status = status
	inst.LateFeeCharged = lateFeeCharged
	return nil
}

func (m *MemStore) RecordPayment(_ context.Context, p Payment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	pCopy := p
	pCopy.ID = m.nextPayID
	m.nextPayID++
	m.payments = append(m.payments, pCopy)
	return nil
}

func (m *MemStore) CreateReturn(_ context.Context, r Return) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rCopy := r
	rCopy.ID = m.nextReturnID
	m.nextReturnID++
	m.returns[r.ReturnID] = &rCopy
	return nil
}

func (m *MemStore) GetReturnByReturnID(_ context.Context, returnID string) (*Return, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.returns[returnID]
	if !ok {
		return nil, nil
	}
	rCopy := *r
	return &rCopy, nil
}

func (m *MemStore) GetReturnsByLoanID(_ context.Context, loanID int64) ([]Return, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var res []Return
	for _, r := range m.returns {
		if r.LoanID == loanID {
			res = append(res, *r)
		}
	}
	sort.Slice(res, func(i, j int) bool {
		return res[i].ID < res[j].ID
	})
	return res, nil
}

func (m *MemStore) UpdateLoanPrincipalAndState(_ context.Context, loanID int64, principal money.Money, state string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.loans[loanID]
	if !ok {
		return ErrLoanNotFound
	}
	l.Principal = principal
	l.State = state
	return nil
}

func (m *MemStore) UpdateInstallments(_ context.Context, installments []Installment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, inst := range installments {
		if existing, ok := m.installments[inst.ID]; ok {
			existing.PrincipalDue = inst.PrincipalDue
			existing.InterestDue = inst.InterestDue
			existing.Status = inst.Status
			existing.LateFeeCharged = inst.LateFeeCharged
		}
	}
	return nil
}

func (m *MemStore) ApplyLoanUpdate(ctx context.Context, u LoanUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.loans[u.LoanID]
	if !ok {
		return ErrLoanNotFound
	}
	if l.State != u.ExpectState || l.Principal != u.ExpectPrincipal {
		return fmt.Errorf("%w: loan %d is %s with principal %d, expected %s with %d",
			ErrLoanStateChanged, u.LoanID, l.State, l.Principal, u.ExpectState, u.ExpectPrincipal)
	}
	for _, up := range u.Installments {
		if _, ok := m.installments[up.ID]; !ok {
			return fmt.Errorf("installment %d not found", up.ID)
		}
	}
	if u.PostLedger != nil {
		if err := u.PostLedger(ctx); err != nil {
			return err
		}
	}

	for _, inst := range u.NewInstallments {
		instCopy := inst
		instCopy.ID = m.nextInstID
		m.nextInstID++
		m.installments[instCopy.ID] = &instCopy
	}
	for _, up := range u.Installments {
		m.installments[up.ID].Status = up.Status
		m.installments[up.ID].LateFeeCharged = up.LateFeeCharged
	}
	if u.Payment != nil {
		p := *u.Payment
		p.ID = m.nextPayID
		m.nextPayID++
		m.payments = append(m.payments, p)
	}
	if u.ExposureReduction > 0 {
		m.exposure[u.CustomerID] = max(0, m.exposure[u.CustomerID]-u.ExposureReduction)
	}
	if u.NewState != "" {
		l.State = u.NewState
	}
	for _, e := range u.Events {
		e.ID = m.nextEventID
		e.CreatedAt = time.Now().UTC()
		m.nextEventID++
		m.outbox = append(m.outbox, e)
	}
	return nil
}

// Service manages orders, offers, loans, exposure lock, and the funding saga
type Service struct {
	store        Store
	ledgerClient LedgerClient
	clock        simclock.Clock
	defaultCap   money.Money
}

func NewService(store Store, ledgerClient LedgerClient, clock simclock.Clock) *Service {
	if clock == nil {
		clock = simclock.NewFixedClock(time.Now().UTC())
	}
	return &Service{
		store:        store,
		ledgerClient: ledgerClient,
		clock:        clock,
		defaultCap:   money.FromPaise(5000000), // Rs 50,000 default exposure cap
	}
}

// AcceptOfferRequest is the payload from the shop per Spec Section 6.2
type AcceptOfferRequest struct {
	OrderID     string `json:"order_id"`
	TenorMonths int    `json:"tenor_months"`
}

// AcceptOfferResponse is returned upon funding per Spec Section 6.2
type AcceptOfferResponse struct {
	LoanID           int64         `json:"loan_id"`
	OrderID          string        `json:"order_id"`
	CustomerID       string        `json:"customer_id"`
	Principal        money.Money   `json:"principal"`
	DownPayment      money.Money   `json:"down_payment"`
	State            string        `json:"state"`
	InterestFreeDays int           `json:"interest_free_days"`
	FreeEndDate      string        `json:"free_end_date"`
	TenorMonths      int           `json:"tenor_months"`
	AnnualRateBps    money.RateBps `json:"annual_rate_bps"`
}

func acceptOfferResponseFromLoan(l *Loan) *AcceptOfferResponse {
	return &AcceptOfferResponse{
		LoanID:           l.ID,
		OrderID:          l.OrderID,
		CustomerID:       l.CustomerID,
		Principal:        l.Principal,
		DownPayment:      l.DownPayment,
		State:            l.State,
		InterestFreeDays: l.FreeDays,
		FreeEndDate:      l.FreeEndDate.Format("2006-01-02"),
		TenorMonths:      l.TenorMonths,
		AnnualRateBps:    l.AnnualRateBps,
	}
}

// AcceptOffer executes the 3-step funding saga per Spec Section 10:
// 1. Validate offer & lock exposure, write PENDING_FUNDING loan in lending_db
// 2. Post disbursement entries to ledger-service with key "loan_{id}:disburse"
// 3. Mark loan ACTIVE_INTEREST_FREE and write loan.created event to outbox
func (s *Service) AcceptOffer(ctx context.Context, offerID string, req AcceptOfferRequest) (*AcceptOfferResponse, error) {
	if strings.TrimSpace(req.OrderID) == "" {
		return nil, ErrOrderIDRequired
	}

	offer, err := s.store.GetOffer(ctx, offerID)
	if err != nil {
		return nil, err
	}
	if offer.OrderID != req.OrderID {
		return nil, ErrOfferOrderMismatch
	}

	// Idempotency: if loan already exists for this order
	existingLoan, err := s.store.GetLoanByOrderID(ctx, req.OrderID)
	if err == nil && existingLoan != nil {
		if existingLoan.TenorMonths != req.TenorMonths {
			return nil, ErrInvalidTenor
		}
		if existingLoan.State == StatePendingFunding {
			return s.completeFunding(ctx, existingLoan)
		}
		return acceptOfferResponseFromLoan(existingLoan), nil
	}

	// Check offer status
	if offer.Status != OfferStatusPending {
		return nil, ErrOfferNotPending
	}

	// Check offer expiration against current time
	now := s.clock.Now(ctx)
	if !offer.ExpiresAt.IsZero() && now.After(offer.ExpiresAt) {
		_ = s.store.UpdateOfferStatus(ctx, offerID, OfferStatusExpired)
		return nil, ErrOfferExpired
	}

	// Validate requested tenor is allowed
	tenorAllowed := false
	for _, t := range offer.Terms.AllowedTenors {
		if t == req.TenorMonths {
			tenorAllowed = true
			break
		}
	}
	if !tenorAllowed {
		return nil, ErrInvalidTenor
	}

	order, err := s.store.GetOrder(ctx, req.OrderID)
	if err != nil {
		return nil, err
	}

	// Compute MDR: 4% of financed amount per Spec Section 2.8
	// mdr = round(financed * 400 / 10000)
	financedAmount := offer.Terms.FinancedAmount
	mdrVal, _ := money.RoundDiv(int64(financedAmount)*400, 10000)
	mdr := money.Money(mdrVal)

	// Free end date
	freeEndDate := now.AddDate(0, 0, offer.Terms.InterestFreeDays)

	// Step 1: Atomically lock exposure, check cap, insert PENDING_FUNDING loan, update order/offer, and increment exposure
	pendingLoan := Loan{
		OrderID:       req.OrderID,
		CustomerID:    order.CustomerID,
		MerchantID:    order.MerchantID,
		Principal:     financedAmount,
		DownPayment:   offer.Terms.DownPayment,
		MDR:           mdr,
		Tier:          offer.Terms.Tier,
		FreeDays:      offer.Terms.InterestFreeDays,
		FreeEndDate:   freeEndDate,
		AnnualRateBps: offer.Terms.AnnualRateBps,
		TenorMonths:   req.TenorMonths,
		State:         StatePendingFunding,
		Source:        "run",
	}

	loan, err := s.store.ReserveFunding(ctx, order.CustomerID, order.OrderID, offer.ID, pendingLoan, s.defaultCap)
	if err != nil {
		if errors.Is(err, ErrExposureCapExceeded) {
			return nil, ErrExposureCapExceeded
		}
		return nil, fmt.Errorf("reserve funding: %w", err)
	}

	if loan.TenorMonths != req.TenorMonths {
		return nil, ErrInvalidTenor
	}
	if loan.State != StatePendingFunding {
		return acceptOfferResponseFromLoan(loan), nil
	}

	return s.completeFunding(ctx, loan)
}

// completeFunding executes steps 2 and 3 of the funding saga.
// Can be called immediately or by the recovery worker after a crash.
func (s *Service) completeFunding(ctx context.Context, loan *Loan) (*AcceptOfferResponse, error) {
	if loan.State != StatePendingFunding {
		return acceptOfferResponseFromLoan(loan), nil
	}
	payout := loan.Principal - loan.MDR
	idempotencyKey := fmt.Sprintf("loan_%d:disburse", loan.ID)

	// Step 2: Post disbursement to ledger-service
	err := s.ledgerClient.PostDisbursement(
		ctx,
		idempotencyKey,
		loan.CustomerID,
		loan.MerchantID,
		loan.Principal,
		loan.MDR,
		payout,
	)
	if err != nil {
		return nil, fmt.Errorf("disbursement posting failed: %w", err)
	}

	// Step 3: Advance loan to ACTIVE_INTEREST_FREE and record outbox event
	now := s.clock.Now(ctx)
	outboxPayload, _ := json.Marshal(map[string]any{
		"event":           "loan.created",
		"loan_id":         loan.ID,
		"order_id":        loan.OrderID,
		"customer_id":     loan.CustomerID,
		"merchant_id":     loan.MerchantID,
		"principal":       loan.Principal,
		"down_payment":    loan.DownPayment,
		"tier":            loan.Tier,
		"free_days":       loan.FreeDays,
		"free_end_date":   loan.FreeEndDate.Format("2006-01-02"),
		"annual_rate_bps": loan.AnnualRateBps,
		"tenor_months":    loan.TenorMonths,
		"state":           StateActiveInterestFree,
		"created_at":      now,
	})

	if err := s.store.ActivateLoan(ctx, loan.ID, now, outboxPayload); err != nil {
		return nil, fmt.Errorf("activate loan: %w", err)
	}

	return &AcceptOfferResponse{
		LoanID:           loan.ID,
		OrderID:          loan.OrderID,
		CustomerID:       loan.CustomerID,
		Principal:        loan.Principal,
		DownPayment:      loan.DownPayment,
		State:            StateActiveInterestFree,
		InterestFreeDays: loan.FreeDays,
		FreeEndDate:      loan.FreeEndDate.Format("2006-01-02"),
		TenorMonths:      loan.TenorMonths,
		AnnualRateBps:    loan.AnnualRateBps,
	}, nil
}

// RecoverPendingLoans finds all loans stuck in PENDING_FUNDING and repairs them
func (s *Service) RecoverPendingLoans(ctx context.Context) (int, error) {
	pending, err := s.store.GetPendingFundingLoans(ctx)
	if err != nil {
		return 0, err
	}

	recovered := 0
	var errs []error
	for _, l := range pending {
		if _, err := s.completeFunding(ctx, l); err != nil {
			errs = append(errs, fmt.Errorf("failed to recover loan %d: %w", l.ID, err))
			continue
		}
		recovered++
	}
	return recovered, errors.Join(errs...)
}

// Routes builds HTTP router for loan-service endpoints
func (s *Service) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /v1/merchants", s.handleCreateMerchant)
	mux.HandleFunc("GET /v1/merchants/{id}", s.handleGetMerchant)
	mux.HandleFunc("POST /v1/orders", s.handleCreateOrder)
	mux.HandleFunc("GET /v1/orders/{order_id}", s.handleGetOrder)
	mux.HandleFunc("POST /v1/offers", s.handleCreateOffer)
	mux.HandleFunc("GET /v1/offers/{offer_id}", s.handleGetOffer)
	mux.HandleFunc("POST /v1/offers/{offer_id}/accept", s.handleAcceptOffer)
	mux.HandleFunc("GET /v1/loans/{loan_id}", s.handleGetLoan)
	mux.HandleFunc("GET /v1/exposure/{customer_id}", s.handleGetExposure)
	mux.HandleFunc("POST /v1/loans/recover", s.handleRecoverLoans)
	mux.HandleFunc("POST /v1/loans/{loan_id}/returns", s.handleProcessReturn)
	mux.HandleFunc("POST /v1/loans/{loan_id}/repayments", s.handleRepayEarly)
	return mux
}

func (s *Service) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Service) handleCreateMerchant(w http.ResponseWriter, r *http.Request) {
	var m Merchant
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.store.CreateMerchant(r.Context(), m); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Service) handleGetMerchant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "merchant id is required"})
		return
	}
	m, err := s.store.GetMerchant(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrMerchantNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "merchant not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Service) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	var o Order
	if err := json.NewDecoder(r.Body).Decode(&o); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.store.CreateOrder(r.Context(), o); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, o)
}

func (s *Service) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("order_id")
	o, err := s.store.GetOrder(r.Context(), orderID)
	if err != nil {
		if errors.Is(err, ErrOrderNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "order not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Service) handleCreateOffer(w http.ResponseWriter, r *http.Request) {
	var off Offer
	if err := json.NewDecoder(r.Body).Decode(&off); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	now := s.clock.Now(r.Context())
	if off.CreatedAt.IsZero() {
		off.CreatedAt = now
	}
	if off.ExpiresAt.IsZero() || off.ExpiresAt.Before(now) {
		off.ExpiresAt = now.Add(15 * time.Minute)
	}
	if err := s.store.CreateOffer(r.Context(), off); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, off)
}

func (s *Service) handleGetOffer(w http.ResponseWriter, r *http.Request) {
	offerID := r.PathValue("offer_id")
	off, err := s.store.GetOffer(r.Context(), offerID)
	if err != nil {
		if errors.Is(err, ErrOfferNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "offer not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, off)
}

func (s *Service) handleAcceptOffer(w http.ResponseWriter, r *http.Request) {
	offerID := r.PathValue("offer_id")
	var req AcceptOfferRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	resp, err := s.AcceptOffer(r.Context(), offerID, req)
	if err != nil {
		switch {
		case errors.Is(err, ErrOfferExpired):
			writeJSON(w, http.StatusGone, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrOfferNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrExposureCapExceeded):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrOfferNotPending):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrInvalidTenor), errors.Is(err, ErrOfferOrderMismatch), errors.Is(err, ErrOrderIDRequired):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}

	writeJSON(w, http.StatusCreated, resp)
}

func (s *Service) handleGetLoan(w http.ResponseWriter, r *http.Request) {
	loanID, err := strconv.ParseInt(r.PathValue("loan_id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid loan_id"})
		return
	}

	loan, err := s.store.GetLoan(r.Context(), loanID)
	if err != nil {
		if errors.Is(err, ErrLoanNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "loan not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, loan)
}

func (s *Service) handleGetExposure(w http.ResponseWriter, r *http.Request) {
	customerID := r.PathValue("customer_id")
	rec, err := s.store.GetCustomerRecord(r.Context(), customerID, s.clock.Now(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"customer_id": customerID,
		"exposure":    rec.History.CurrentExposure,
		"loans_count": rec.LoansCount,
		"history":     rec.History,
	})
}

// RepaymentRequest asks to pay off a loan during its interest-free period.
// Amount is what the customer offers; only the outstanding principal is collected.
type RepaymentRequest struct {
	Amount money.Money `json:"amount"`
}

// RepaymentResponse reports the outcome of an early repayment.
type RepaymentResponse struct {
	LoanID          int64       `json:"loan_id"`
	AmountCollected money.Money `json:"amount_collected"`
	LoanState       string      `json:"loan_state"`
}

// RepayEarly settles a loan in full, without interest, before its free period ends. Partial
// repayments are not supported. Repeating it on a closed loan collects nothing.
func (s *Service) RepayEarly(ctx context.Context, loanID int64, req RepaymentRequest) (*RepaymentResponse, error) {
	if req.Amount <= 0 {
		return nil, fmt.Errorf("%w: amount must be positive", ErrInvalidRepayment)
	}
	loan, err := s.store.GetLoan(ctx, loanID)
	if err != nil {
		return nil, err
	}
	if loan.State == StateClosed {
		return &RepaymentResponse{LoanID: loan.ID, LoanState: loan.State}, nil
	}
	if loan.State != StateActiveInterestFree {
		return nil, fmt.Errorf("%w: loan is in state %s", ErrRepaymentNotAllowed, loan.State)
	}
	if req.Amount < loan.Principal {
		return nil, fmt.Errorf("%w: amount %d is less than the outstanding %d", ErrInvalidRepayment, req.Amount, loan.Principal)
	}

	update := payInFullUpdate(s.ledgerClient, loan, s.clock.Now(ctx), "repaid_early")
	if err := s.store.ApplyLoanUpdate(ctx, update); err != nil {
		return nil, fmt.Errorf("repay loan: %w", err)
	}
	return &RepaymentResponse{LoanID: loan.ID, AmountCollected: loan.Principal, LoanState: StateClosed}, nil
}

// payInFullUpdate closes an interest-free loan by collecting its whole principal. Early repayment
// and the auto-debit at the end of the free period share the ledger key, so a loan is paid off once.
func payInFullUpdate(lc LedgerClient, loan *Loan, at time.Time, reason string) LoanUpdate {
	payload, _ := json.Marshal(map[string]any{
		"event":     "loan.closed",
		"loan_id":   loan.ID,
		"closed_at": at,
		"reason":    reason,
	})
	return LoanUpdate{
		LoanID:            loan.ID,
		ExpectState:       StateActiveInterestFree,
		ExpectPrincipal:   loan.Principal,
		NewState:          StateClosed,
		CustomerID:        loan.CustomerID,
		ExposureReduction: loan.Principal,
		Events:            []OutboxEvent{{Topic: "loan.events", EventKey: fmt.Sprintf("%d", loan.ID), Payload: payload}},
		PostLedger: func(ctx context.Context) error {
			if err := lc.PostPrincipalRepayment(ctx, fmt.Sprintf("loan_%d:full_pay", loan.ID), loan.CustomerID, loan.Principal); err != nil {
				return fmt.Errorf("ledger principal repayment: %w", err)
			}
			return nil
		},
	}
}

func (s *Service) handleRepayEarly(w http.ResponseWriter, r *http.Request) {
	loanID, err := strconv.ParseInt(r.PathValue("loan_id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid loan_id"})
		return
	}
	var req RepaymentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: " + err.Error()})
		return
	}
	resp, err := s.RepayEarly(r.Context(), loanID, req)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrLoanNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ErrInvalidRepayment):
			status = http.StatusBadRequest
		case errors.Is(err, ErrRepaymentNotAllowed), errors.Is(err, ErrLoanStateChanged):
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleRecoverLoans(w http.ResponseWriter, r *http.Request) {
	recovered, err := s.RecoverPendingLoans(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recovered_count": recovered})
}

// replayReturn rebuilds the result of an already recorded return. The ledger info is
// returned again so the caller can re-post it: if the original ledger call failed after
// the return was committed, the retry is what brings the ledger back in line.
func replayReturn(r *Return, loan *Loan, outstanding money.Money) (*ProcessReturnResponse, *ReturnLedgerInfo, error) {
	mdrReversal, clawback, err := money.ComputeMDR(r.Amount, money.DefaultMdrBps)
	if err != nil {
		return nil, nil, fmt.Errorf("compute mdr reversal: %w", err)
	}
	resp := &ProcessReturnResponse{
		ReturnID:         r.ReturnID,
		LoanID:           r.LoanID,
		Amount:           r.Amount,
		PrincipalReduced: r.PrincipalReduced,
		ExcessRefund:     r.ExcessRefund,
		NewPrincipal:     outstanding,
		LoanState:        loan.State,
	}
	ledgerInfo := &ReturnLedgerInfo{
		CustomerID:       loan.CustomerID,
		MerchantID:       loan.MerchantID,
		PrincipalReduced: r.PrincipalReduced,
		ExcessRefund:     r.ExcessRefund,
		Clawback:         clawback,
		MDRReversal:      mdrReversal,
	}
	return resp, ledgerInfo, nil
}

// ProcessReturn handles return of goods per Spec Section 2.7:
//   - During interest-free period: reduce outstanding principal by amount. Full return cancels loan with zero interest.
//   - After conversion: reduce outstanding principal by amount and regenerate remaining schedule at same rate over remaining tenor.
//   - If amount exceeds outstanding principal, excess is refunded to customer.
//   - Merchant payable and MDR reversals split so paise sum exactly:
//     mdr_reversal = round(R * MDR / 10000), clawback = R - mdr_reversal.
//   - Ledger postings:
//     Dr merchant_clawback_receivable (clawback)
//     Dr mdr_income (mdr_reversal)
//     Cr customer_principal_receivable (P)
//     Cr cash (E)
//   - Idempotent on return_id via Postgres unique constraint and storage lookup.
//
// computeReturnStateAndEvent returns the principal still outstanding after the return. The stored
// loan principal is a different number: it always drops by P, so that it stays equal to the sum of
// the installments' principal parts, paid ones included.
func computeReturnStateAndEvent(
	loan *Loan,
	unpaidInsts []Installment,
	R, P, pCurr money.Money,
	returnID string,
	now time.Time,
) (outstanding money.Money, newState string, outboxPayload []byte, updatedInsts []Installment) {
	outstanding = pCurr - P
	newState = loan.State
	event := map[string]any{
		"event":             "loan.returned",
		"loan_id":           loan.ID,
		"order_id":          loan.OrderID,
		"customer_id":       loan.CustomerID,
		"merchant_id":       loan.MerchantID,
		"return_id":         returnID,
		"amount":            R,
		"principal_reduced": P,
		"new_principal":     outstanding,
		"as_of":             now,
	}

	switch {
	case loan.State == StateClosed:
		// Nothing outstanding: the whole amount is refunded.

	case loan.State == StateActiveInterestFree:
		if outstanding == 0 {
			newState = StateCancelled
			event["event"] = "loan.cancelled"
		}

	case outstanding == 0:
		// Converted loan fully returned. The remaining installments were settled by the
		// return, not by a payment, so nothing is due on them any more.
		newState = StateClosed
		event["event"] = "loan.closed"
		event["reason"] = "paid_via_return"
		for i := range unpaidInsts {
			unpaidInsts[i].PrincipalDue = 0
			unpaidInsts[i].InterestDue = 0
			unpaidInsts[i].Status = InstallmentPaid
		}
		updatedInsts = unpaidInsts

	default:
		// Regenerate schedule over remaining tenor (len(unpaidInsts)) at loan.AnnualRateBps
		K := len(unpaidInsts)
		startDate := unpaidInsts[0].DueDate.AddDate(0, -1, 0)
		// Catch-up interest already billed is preserved (not refunded). It is whatever the first
		// EMI carries on top of its regular monthly interest; recomputing it from the loan
		// principal would shrink it on every further return.
		cuInterest := money.Money(0)
		if unpaidInsts[0].Seq == 1 {
			monthly, _ := money.RoundDiv(int64(pCurr)*int64(loan.AnnualRateBps), money.MonthlyBpsDivisor)
			cuInterest = max(0, unpaidInsts[0].InterestDue-money.Money(monthly))
		}
		sched, err := money.GenerateSchedule(outstanding, loan.AnnualRateBps, K, startDate, cuInterest)
		if err == nil && len(sched.Installments) == K {
			for i := range unpaidInsts {
				unpaidInsts[i].PrincipalDue = sched.Installments[i].PrincipalDue
				unpaidInsts[i].InterestDue = sched.Installments[i].InterestDue + sched.Installments[i].CatchUpInterest
			}
		}
		updatedInsts = unpaidInsts
	}

	outboxPayload, _ = json.Marshal(event)
	return outstanding, newState, outboxPayload, updatedInsts
}

func (s *Service) ProcessReturn(ctx context.Context, loanID int64, req ProcessReturnRequest) (*ProcessReturnResponse, error) {
	if strings.TrimSpace(req.ReturnID) == "" {
		return nil, fmt.Errorf("%w: return_id cannot be empty", ErrInvalidReturn)
	}
	if req.Amount <= 0 {
		return nil, fmt.Errorf("%w: return amount must be positive", ErrInvalidReturn)
	}

	now := s.clock.Now(ctx)
	ledgerKey := fmt.Sprintf("loan_%d:return_%s", loanID, req.ReturnID)

	resp, ledgerInfo, err := s.store.ProcessReturnTx(ctx, loanID, req, now)
	if err != nil {
		return nil, err
	}
	// Also posted on a replay: the ledger is idempotent on the key, and the first attempt may
	// have recorded the return without reaching the ledger.
	if err := s.ledgerClient.PostReturn(
		ctx,
		ledgerKey,
		ledgerInfo.CustomerID,
		ledgerInfo.MerchantID,
		ledgerInfo.PrincipalReduced,
		ledgerInfo.ExcessRefund,
		ledgerInfo.Clawback,
		ledgerInfo.MDRReversal,
	); err != nil {
		return nil, fmt.Errorf("ledger return posting failed: %w", err)
	}
	return resp, nil
}

func (s *Service) handleProcessReturn(w http.ResponseWriter, r *http.Request) {
	loanIDStr := r.PathValue("loan_id")
	loanID, err := strconv.ParseInt(loanIDStr, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid loan_id"})
		return
	}

	var req ProcessReturnRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: " + err.Error()})
		return
	}

	resp, err := s.ProcessReturn(r.Context(), loanID, req)
	if err != nil {
		switch {
		case errors.Is(err, ErrLoanNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "loan not found"})
		case errors.Is(err, ErrReturnConflict):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrInvalidReturn), errors.Is(err, ErrReturnExceedsCap):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
