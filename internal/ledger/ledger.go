package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/money"
)

// Standard account types defined in Spec Section 8.
const (
	AccountTypeCustomerPrincipalReceivable = "customer_principal_receivable"
	AccountTypeMerchantPayable             = "merchant_payable"
	AccountTypeMDRIncome                   = "mdr_income"
	AccountTypeCash                        = "cash"
	AccountTypeInterestIncome              = "interest_income"
	AccountTypeFeeIncome                   = "fee_income"
	AccountTypeMerchantClawbackReceivable  = "merchant_clawback_receivable"
	AccountTypeCreditLossExpense           = "credit_loss_expense"

	DefaultSource = "run"
)

var (
	ErrUnbalancedPosting   = errors.New("ledger: unbalanced posting: total debits must equal total credits")
	ErrEmptyIdempotencyKey = errors.New("ledger: idempotency key cannot be empty")
	ErrInsufficientEntries = errors.New("ledger: a posting must have at least two entries")
	ErrInvalidEntryAmount  = errors.New("ledger: entry must have exactly one positive debit or credit amount")
	ErrMissingAccountInfo  = errors.New("ledger: entry must specify either AccountID or both AccountType and OwnerID")
	ErrPostingNotFound     = errors.New("ledger: posting not found")
	ErrAccountNotFound     = errors.New("ledger: account not found")
)

// Account represents a ledger account keyed by (AccountType, OwnerID).
type Account struct {
	ID          int64     `json:"id"`
	AccountType string    `json:"account_type"`
	OwnerID     string    `json:"owner_id"`
	Source      string    `json:"source"`
	CreatedAt   time.Time `json:"created_at"`
}

// Entry represents a single debit or credit line in a balanced posting.
type Entry struct {
	ID          int64       `json:"id"`
	PostingID   int64       `json:"posting_id"`
	AccountID   int64       `json:"account_id"`
	AccountType string      `json:"account_type,omitempty"`
	OwnerID     string      `json:"owner_id,omitempty"`
	Debit       money.Money `json:"debit"`
	Credit      money.Money `json:"credit"`
	Source      string      `json:"source"`
	CreatedAt   time.Time   `json:"created_at"`
}

// Posting represents an immutable double-entry transaction.
type Posting struct {
	ID             int64     `json:"id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Description    string    `json:"description"`
	Source         string    `json:"source"`
	CreatedAt      time.Time `json:"created_at"`
	Entries        []Entry   `json:"entries"`
}

// EntryRequest represents an entry line submitted in a posting request.
type EntryRequest struct {
	AccountID   int64       `json:"account_id,omitempty"`
	AccountType string      `json:"account_type,omitempty"`
	OwnerID     string      `json:"owner_id,omitempty"`
	Debit       money.Money `json:"debit"`
	Credit      money.Money `json:"credit"`
}

// PostingRequest represents a request to record a double-entry posting.
type PostingRequest struct {
	IdempotencyKey string         `json:"idempotency_key"`
	Description    string         `json:"description,omitempty"`
	Source         string         `json:"source,omitempty"`
	Entries        []EntryRequest `json:"entries"`
}

// Validate checks double-entry rules:
// 1. Non-empty idempotency key
// 2. At least two entries
// 3. For every entry: exactly one of debit or credit is > 0
// 4. Sum of debits equals sum of credits (zero-sum invariant)
func (req *PostingRequest) Validate() error {
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return ErrEmptyIdempotencyKey
	}
	if len(req.Entries) < 2 {
		return ErrInsufficientEntries
	}

	var totalDebit money.Money
	var totalCredit money.Money

	for _, e := range req.Entries {
		if e.Debit < 0 || e.Credit < 0 || (e.Debit == 0 && e.Credit == 0) || (e.Debit > 0 && e.Credit > 0) {
			return ErrInvalidEntryAmount
		}
		if e.AccountID <= 0 && (strings.TrimSpace(e.AccountType) == "" || strings.TrimSpace(e.OwnerID) == "") {
			return ErrMissingAccountInfo
		}

		var err error
		totalDebit, err = totalDebit.Add(e.Debit)
		if err != nil {
			return fmt.Errorf("ledger: debit overflow: %w", err)
		}
		totalCredit, err = totalCredit.Add(e.Credit)
		if err != nil {
			return fmt.Errorf("ledger: credit overflow: %w", err)
		}
	}

	if totalDebit != totalCredit {
		return fmt.Errorf("%w: debits=%d paise, credits=%d paise", ErrUnbalancedPosting, totalDebit.Paise(), totalCredit.Paise())
	}

	return nil
}

// Store defines the interface for recording and querying double-entry postings.
type Store interface {
	RecordPosting(ctx context.Context, req PostingRequest) (*Posting, bool, error)
	GetPostingByKey(ctx context.Context, key string) (*Posting, error)
	GetAccountBalance(ctx context.Context, accountType, ownerID string) (money.Money, money.Money, money.Money, error)
	GetGlobalBalance(ctx context.Context) (money.Money, money.Money, error)
}

// PGStore implements Store backed by PostgreSQL ledger_db.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore creates a new PostgreSQL ledger store.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool}
}

// RecordPosting records a posting and its entries atomically in a single transaction.
// If a posting with the given idempotency_key already exists, it returns the existing
// posting with isNew = false (idempotent replay).
func (s *PGStore) RecordPosting(ctx context.Context, req PostingRequest) (*Posting, bool, error) {
	if err := req.Validate(); err != nil {
		return nil, false, err
	}

	source := req.Source
	if source == "" {
		source = DefaultSource
	}

	// First, check if posting already exists (fast path / idempotency)
	existing, err := s.GetPostingByKey(ctx, req.IdempotencyKey)
	if err == nil && existing != nil {
		return existing, false, nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("ledger: failed to start transaction: %w", err)
	}
	defer tx.Rollback(ctx) // Safe to call: no-op if committed

	// 1. Insert posting with ON CONFLICT DO NOTHING
	var postingID int64
	var createdAt time.Time
	queryPosting := `
		INSERT INTO postings (idempotency_key, description, source, created_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING id, created_at
	`
	err = tx.QueryRow(ctx, queryPosting, req.IdempotencyKey, req.Description, source).Scan(&postingID, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Conflict occurred: fetch and return existing posting
		tx.Rollback(ctx)
		existing, getErr := s.GetPostingByKey(ctx, req.IdempotencyKey)
		if getErr != nil {
			return nil, false, getErr
		}
		return existing, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("ledger: failed to insert posting: %w", err)
	}

	// 2. Resolve or create accounts, then insert entries
	entries := make([]Entry, len(req.Entries))
	for i, e := range req.Entries {
		accountID := e.AccountID
		accType := e.AccountType
		ownerID := e.OwnerID

		if accountID <= 0 {
			// Resolve or insert account: first check if it exists
			err = tx.QueryRow(ctx, `SELECT id FROM accounts WHERE account_type = $1 AND owner_id = $2`, accType, ownerID).Scan(&accountID)
			if errors.Is(err, pgx.ErrNoRows) {
				// Insert new account with ON CONFLICT DO NOTHING (respects append-only role permissions)
				queryAcc := `
					INSERT INTO accounts (account_type, owner_id, source, created_at)
					VALUES ($1, $2, $3, NOW())
					ON CONFLICT (account_type, owner_id) DO NOTHING
					RETURNING id
				`
				err = tx.QueryRow(ctx, queryAcc, accType, ownerID, source).Scan(&accountID)
				if errors.Is(err, pgx.ErrNoRows) {
					// Concurrent insert won: fetch existing id
					err = tx.QueryRow(ctx, `SELECT id FROM accounts WHERE account_type = $1 AND owner_id = $2`, accType, ownerID).Scan(&accountID)
				}
			}
			if err != nil {
				return nil, false, fmt.Errorf("ledger: failed to upsert account: %w", err)
			}
		} else {
			// Fetch type and owner if not provided
			if accType == "" || ownerID == "" {
				err = tx.QueryRow(ctx, `SELECT account_type, owner_id FROM accounts WHERE id = $1`, accountID).
					Scan(&accType, &ownerID)
				if err != nil {
					return nil, false, fmt.Errorf("ledger: account id %d not found: %w", accountID, err)
				}
			}
		}

		var entryID int64
		var entryCreated time.Time
		queryEntry := `
			INSERT INTO entries (posting_id, account_id, debit, credit, source, created_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
			RETURNING id, created_at
		`
		err = tx.QueryRow(ctx, queryEntry, postingID, accountID, e.Debit.Paise(), e.Credit.Paise(), source).
			Scan(&entryID, &entryCreated)
		if err != nil {
			return nil, false, fmt.Errorf("ledger: failed to insert entry: %w", err)
		}

		entries[i] = Entry{
			ID:          entryID,
			PostingID:   postingID,
			AccountID:   accountID,
			AccountType: accType,
			OwnerID:     ownerID,
			Debit:       e.Debit,
			Credit:      e.Credit,
			Source:      source,
			CreatedAt:   entryCreated,
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("ledger: failed to commit posting: %w", err)
	}

	return &Posting{
		ID:             postingID,
		IdempotencyKey: req.IdempotencyKey,
		Description:    req.Description,
		Source:         source,
		CreatedAt:      createdAt,
		Entries:        entries,
	}, true, nil
}

// GetPostingByKey retrieves a posting and its entries by its unique idempotency key.
func (s *PGStore) GetPostingByKey(ctx context.Context, key string) (*Posting, error) {
	queryPosting := `SELECT id, description, source, created_at FROM postings WHERE idempotency_key = $1`
	var p Posting
	p.IdempotencyKey = key
	err := s.pool.QueryRow(ctx, queryPosting, key).Scan(&p.ID, &p.Description, &p.Source, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPostingNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: query posting error: %w", err)
	}

	queryEntries := `
		SELECT e.id, e.account_id, a.account_type, a.owner_id, e.debit, e.credit, e.source, e.created_at
		FROM entries e
		JOIN accounts a ON e.account_id = a.id
		WHERE e.posting_id = $1
		ORDER BY e.id ASC
	`
	rows, err := s.pool.Query(ctx, queryEntries, p.ID)
	if err != nil {
		return nil, fmt.Errorf("ledger: query entries error: %w", err)
	}
	defer rows.Close()

	var entries []Entry
	for rows.Next() {
		var e Entry
		var debitPaise, creditPaise int64
		e.PostingID = p.ID
		if err := rows.Scan(&e.ID, &e.AccountID, &e.AccountType, &e.OwnerID, &debitPaise, &creditPaise, &e.Source, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("ledger: scan entry error: %w", err)
		}
		e.Debit = money.Money(debitPaise)
		e.Credit = money.Money(creditPaise)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: read entries error: %w", err)
	}

	p.Entries = entries
	return &p, nil
}

// GetAccountBalance returns total debits, total credits, and net balance (debits - credits) for an account.
func (s *PGStore) GetAccountBalance(ctx context.Context, accountType, ownerID string) (money.Money, money.Money, money.Money, error) {
	query := `
		SELECT COALESCE(SUM(e.debit), 0), COALESCE(SUM(e.credit), 0)
		FROM entries e
		JOIN accounts a ON e.account_id = a.id
		WHERE a.account_type = $1 AND a.owner_id = $2
	`
	var debitPaise, creditPaise int64
	err := s.pool.QueryRow(ctx, query, accountType, ownerID).Scan(&debitPaise, &creditPaise)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("ledger: query account balance error: %w", err)
	}

	d := money.Money(debitPaise)
	c := money.Money(creditPaise)
	return d, c, d - c, nil
}

// GetGlobalBalance returns the sum of all debits and sum of all credits in the entire ledger.
// Used for Verifier Check 1: Debits equal credits per posting and globally.
func (s *PGStore) GetGlobalBalance(ctx context.Context) (money.Money, money.Money, error) {
	query := `SELECT COALESCE(SUM(debit), 0), COALESCE(SUM(credit), 0) FROM entries`
	var debitPaise, creditPaise int64
	err := s.pool.QueryRow(ctx, query).Scan(&debitPaise, &creditPaise)
	if err != nil {
		return 0, 0, fmt.Errorf("ledger: query global balance error: %w", err)
	}
	return money.Money(debitPaise), money.Money(creditPaise), nil
}

// MemStore is an in-memory, thread-safe implementation of Store for pure unit/property testing.
type MemStore struct {
	mu           sync.RWMutex
	accounts     map[string]*Account // key: "type:owner"
	accountsByID map[int64]*Account
	postings     map[string]*Posting // key: idempotency_key
	nextAccID    int64
	nextPostID   int64
	nextEntryID  int64
}

// NewMemStore creates a thread-safe in-memory ledger store.
func NewMemStore() *MemStore {
	return &MemStore{
		accounts:     make(map[string]*Account),
		accountsByID: make(map[int64]*Account),
		postings:     make(map[string]*Posting),
		nextAccID:    1,
		nextPostID:   1,
		nextEntryID:  1,
	}
}

func (m *MemStore) RecordPosting(_ context.Context, req PostingRequest) (*Posting, bool, error) {
	if err := req.Validate(); err != nil {
		return nil, false, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Idempotency check: if key already exists, return existing posting
	if existing, found := m.postings[req.IdempotencyKey]; found {
		return existing, false, nil
	}

	source := req.Source
	if source == "" {
		source = DefaultSource
	}

	now := time.Now().UTC()
	postingID := m.nextPostID
	m.nextPostID++

	entries := make([]Entry, len(req.Entries))
	for i, e := range req.Entries {
		accType := e.AccountType
		ownerID := e.OwnerID
		accKey := fmt.Sprintf("%s:%s", accType, ownerID)

		var acc *Account
		if e.AccountID > 0 {
			var ok bool
			acc, ok = m.accountsByID[e.AccountID]
			if !ok {
				return nil, false, fmt.Errorf("ledger: account id %d not found", e.AccountID)
			}
			accType = acc.AccountType
			ownerID = acc.OwnerID
		} else {
			var ok bool
			acc, ok = m.accounts[accKey]
			if !ok {
				acc = &Account{
					ID:          m.nextAccID,
					AccountType: accType,
					OwnerID:     ownerID,
					Source:      source,
					CreatedAt:   now,
				}
				m.nextAccID++
				m.accounts[accKey] = acc
				m.accountsByID[acc.ID] = acc
			}
		}

		entryID := m.nextEntryID
		m.nextEntryID++

		entries[i] = Entry{
			ID:          entryID,
			PostingID:   postingID,
			AccountID:   acc.ID,
			AccountType: accType,
			OwnerID:     ownerID,
			Debit:       e.Debit,
			Credit:      e.Credit,
			Source:      source,
			CreatedAt:   now,
		}
	}

	posting := &Posting{
		ID:             postingID,
		IdempotencyKey: req.IdempotencyKey,
		Description:    req.Description,
		Source:         source,
		CreatedAt:      now,
		Entries:        entries,
	}

	m.postings[req.IdempotencyKey] = posting
	return posting, true, nil
}

func (m *MemStore) GetPostingByKey(_ context.Context, key string) (*Posting, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	p, ok := m.postings[key]
	if !ok {
		return nil, ErrPostingNotFound
	}
	return p, nil
}

func (m *MemStore) GetAccountBalance(_ context.Context, accountType, ownerID string) (money.Money, money.Money, money.Money, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var totalDebit, totalCredit money.Money
	for _, p := range m.postings {
		for _, e := range p.Entries {
			if e.AccountType == accountType && e.OwnerID == ownerID {
				totalDebit += e.Debit
				totalCredit += e.Credit
			}
		}
	}
	return totalDebit, totalCredit, totalDebit - totalCredit, nil
}

func (m *MemStore) GetGlobalBalance(_ context.Context) (money.Money, money.Money, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var totalDebit, totalCredit money.Money
	for _, p := range m.postings {
		for _, e := range p.Entries {
			totalDebit += e.Debit
			totalCredit += e.Credit
		}
	}
	return totalDebit, totalCredit, nil
}

// Handler provides HTTP endpoints for ledger operations.
type Handler struct {
	store Store
}

// NewHandler creates a new HTTP handler for ledger-service.
func NewHandler(store Store) http.Handler {
	h := &Handler{store: store}
	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/postings", h.handleRecordPosting)
	mux.HandleFunc("GET /v1/postings/{key}", h.handleGetPosting)
	mux.HandleFunc("GET /v1/accounts/balance", h.handleGetAccountBalance)
	mux.HandleFunc("GET /v1/ledger/balance", h.handleGetGlobalBalance)
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("GET /healthz", h.handleHealth)

	return mux
}

func (h *Handler) handleRecordPosting(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req PostingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}

	posting, isNew, err := h.store.RecordPosting(r.Context(), req)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrUnbalancedPosting) ||
			errors.Is(err, ErrEmptyIdempotencyKey) ||
			errors.Is(err, ErrInsufficientEntries) ||
			errors.Is(err, ErrInvalidEntryAmount) ||
			errors.Is(err, ErrMissingAccountInfo) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	if isNew {
		writeJSON(w, http.StatusCreated, posting)
	} else {
		// Idempotent duplicate: 200 OK with existing posting
		writeJSON(w, http.StatusOK, posting)
	}
}

func (h *Handler) handleGetPosting(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing posting key"})
		return
	}

	p, err := h.store.GetPostingByKey(r.Context(), key)
	if errors.Is(err, ErrPostingNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "posting not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) handleGetAccountBalance(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	accType := q.Get("type")
	ownerID := q.Get("owner_id")
	if accType == "" || ownerID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "type and owner_id query params required"})
		return
	}

	debit, credit, balance, err := h.store.GetAccountBalance(r.Context(), accType, ownerID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"account_type": accType,
		"owner_id":     ownerID,
		"total_debit":  debit.Paise(),
		"total_credit": credit.Paise(),
		"balance":      balance.Paise(),
	})
}

func (h *Handler) handleGetGlobalBalance(w http.ResponseWriter, r *http.Request) {
	debit, credit, err := h.store.GetGlobalBalance(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"total_debit":  debit.Paise(),
		"total_credit": credit.Paise(),
		"balanced":     debit == credit,
	})
}

func (h *Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
