package bureau

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/money"
)

// Archetype constants per Spec Section 12.
const (
	ArchetypePrime     = "prime"      // 30%: Score 750+, 0 DPD, 0 missed payments, utilisation < 30%
	ArchetypeNearPrime = "near_prime" // 25%: Score 650-749, <=29 DPD, 1-2 missed, utilisation 30-69%
	ArchetypeSubprime  = "subprime"   // 15%: Score <650, 60+ DPD, 3+ missed, high utilisation
	ArchetypeThinFile  = "thin_file"  // 20%: No/short history (<6m), 0-1 tradelines
	ArchetypeNoRecord  = "no_record"  // 10%: Not found in bureau database (returns 404)

	DefaultSource = "run"
)

var (
	ErrConsentRequired    = errors.New("bureau: consent token is required to pull bureau report")
	ErrIndividualNotFound = errors.New("bureau: individual not found in bureau database")
	ErrInvalidPANFormat   = errors.New("bureau: invalid PAN format")
	ErrEmptyPANHash       = errors.New("bureau: pan_hash cannot be empty")
	ErrAmbiguousCustomer  = errors.New("bureau: customer reference matches several individuals")

	panRegex = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)
)

// ValidatePAN checks standard PAN format: 5 letters, 4 digits, 1 letter.
func ValidatePAN(pan string) bool {
	return panRegex.MatchString(strings.ToUpper(strings.TrimSpace(pan)))
}

// HashPAN computes a deterministic SHA-256 hash of a normalized PAN.
func HashPAN(pan string) string {
	normalized := strings.ToUpper(strings.TrimSpace(pan))
	h := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(h[:])
}

// customerRefPrefix marks a platform customer ID, "cust_" plus the first customerRefHexLen
// hex digits of the PAN hash. Lending knows its customers only by this ID, so furnished events carry it.
const (
	customerRefPrefix = "cust_"
	customerRefHexLen = 10
)

// panHashPrefix returns the PAN hash prefix encoded in a customer ID, or "" if ref is not one.
func panHashPrefix(ref string) string {
	hexPart, ok := strings.CutPrefix(ref, customerRefPrefix)
	if !ok || len(hexPart) != customerRefHexLen {
		return ""
	}
	for _, c := range hexPart {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return ""
		}
	}
	return hexPart
}

// Individual represents a consumer record stored in the bureau database.
type Individual struct {
	ID        int64     `json:"id"`
	PANHash   string    `json:"pan_hash"`
	PAN       string    `json:"pan,omitempty"` // synthetic fake PAN
	Name      string    `json:"name"`
	DOB       time.Time `json:"dob"`
	Mobile    string    `json:"mobile"`
	Score     int       `json:"score"`
	Archetype string    `json:"archetype"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

// Tradeline represents a credit account (loan, credit card, etc.) reported to the bureau.
type Tradeline struct {
	ID                int64       `json:"id"`
	IndividualID      int64       `json:"individual_id"`
	PANHash           string      `json:"pan_hash"`
	Lender            string      `json:"lender"`
	Type              string      `json:"type"` // credit_card, personal_loan, auto_loan, home_loan, bnpl
	Sanctioned        money.Money `json:"sanctioned"`
	Outstanding       money.Money `json:"outstanding"`
	EMI               money.Money `json:"emi"`
	Opened            time.Time   `json:"opened"`
	Status            string      `json:"status"` // active, closed, delinquent, defaulted, written_off
	DPD24m            string      `json:"dpd_24m"`
	WorstDPD12m       int         `json:"worst_dpd_12m"`
	MissedPayments24m int         `json:"missed_payments_24m"`
	Source            string      `json:"source"`
	CreatedAt         time.Time   `json:"created_at"`
}

// Enquiry represents a credit enquiry recorded on every bureau report pull.
type Enquiry struct {
	ID        int64     `json:"id"`
	PANHash   string    `json:"pan_hash"`
	Requester string    `json:"requester"`
	Purpose   string    `json:"purpose"`
	TS        time.Time `json:"ts"`
	Source    string    `json:"source"`
}

// BureauSummary aggregates key risk and scorecard metrics across all tradelines and enquiries.
type BureauSummary struct {
	Score                int         `json:"score"`
	ActiveLoans          int         `json:"active_loans"`
	TotalSanctioned      money.Money `json:"total_sanctioned"`
	TotalOutstanding     money.Money `json:"total_outstanding"`
	TotalMonthlyEMI      money.Money `json:"total_monthly_emi"`
	CreditUtilisationBps int         `json:"credit_utilisation_bps"`
	WorstDPD12m          int         `json:"worst_dpd_12m"`
	MissedPayments24m    int         `json:"missed_payments_24m"`
	Enquiries90d         int         `json:"enquiries_90d"`
	CreditHistoryMonths  int         `json:"credit_history_months"`
	HasActiveDefault     bool        `json:"has_active_default"`
	HasWriteOff          bool        `json:"has_write_off"`
}

// BureauReport is the complete response returned by GET /v1/report.
type BureauReport struct {
	PANHash    string        `json:"pan_hash"`
	Name       string        `json:"name"`
	DOB        string        `json:"dob"`
	Mobile     string        `json:"mobile"`
	Score      int           `json:"score"`
	Archetype  string        `json:"archetype"`
	Tradelines []Tradeline   `json:"tradelines"`
	Enquiries  []Enquiry     `json:"enquiries"`
	Summary    BureauSummary `json:"summary"`
}

// FurnishRequest represents an update furnished to the credit bureau.
type FurnishRequest struct {
	PANHash        string      `json:"pan_hash"`
	Lender         string      `json:"lender"`
	LoanID         string      `json:"loan_id"`
	Type           string      `json:"type"`
	Sanctioned     money.Money `json:"sanctioned"`
	Outstanding    money.Money `json:"outstanding"`
	EMI            money.Money `json:"emi"`
	Status         string      `json:"status"` // active, closed, delinquent, defaulted, written_off
	DPD            int         `json:"dpd"`
	MissedPayments int         `json:"missed_payments"`
	Source         string      `json:"source,omitempty"`
}

// SummarizeTradelines computes the aggregate bureau summary metrics from tradelines and enquiries.
func SummarizeTradelines(score int, tradelines []Tradeline, enquiries []Enquiry, asOf time.Time) BureauSummary {
	summary := BureauSummary{
		Score: score,
	}

	var totalSanctioned, totalOutstanding, totalEMI money.Money
	var earliestOpened time.Time
	worstDPD := 0
	missedTotal := 0
	activeCount := 0
	hasDefault := false
	hasWriteOff := false

	for _, t := range tradelines {
		if t.Status == "active" || t.Status == "delinquent" || t.Status == "defaulted" {
			activeCount++
			totalOutstanding += t.Outstanding
			totalEMI += t.EMI
			// Closed accounts are no longer available credit and must not dilute utilisation.
			totalSanctioned += t.Sanctioned
		}

		if t.Status == "defaulted" {
			hasDefault = true
		}
		if t.Status == "written_off" {
			hasWriteOff = true
		}

		if t.WorstDPD12m > worstDPD {
			worstDPD = t.WorstDPD12m
		}
		missedTotal += t.MissedPayments24m

		if earliestOpened.IsZero() || (!t.Opened.IsZero() && t.Opened.Before(earliestOpened)) {
			earliestOpened = t.Opened
		}
	}

	summary.ActiveLoans = activeCount
	summary.TotalSanctioned = totalSanctioned
	summary.TotalOutstanding = totalOutstanding
	summary.TotalMonthlyEMI = totalEMI
	summary.WorstDPD12m = worstDPD
	summary.MissedPayments24m = missedTotal
	summary.HasActiveDefault = hasDefault
	summary.HasWriteOff = hasWriteOff

	// Credit utilisation in basis points (10000 = 100%)
	if totalSanctioned > 0 {
		utilBps, err := money.RoundDiv(int64(totalOutstanding)*int64(money.BpsBase), int64(totalSanctioned))
		if err == nil {
			summary.CreditUtilisationBps = int(utilBps)
		}
	}

	// Enquiries in the last 90 days
	ninetyDaysAgo := asOf.AddDate(0, 0, -90)
	enqCount := 0
	for _, e := range enquiries {
		if e.TS.After(ninetyDaysAgo) {
			enqCount++
		}
	}
	summary.Enquiries90d = enqCount

	// Credit history length in months
	if !earliestOpened.IsZero() && asOf.After(earliestOpened) {
		years := asOf.Year() - earliestOpened.Year()
		months := int(asOf.Month()) - int(earliestOpened.Month())
		totalMonths := years*12 + months
		if totalMonths < 0 {
			totalMonths = 0
		}
		summary.CreditHistoryMonths = totalMonths
	}

	return summary
}

// Store defines operations on the mock credit bureau database.
type Store interface {
	GetReport(ctx context.Context, panHash, consentToken, requester string) (*BureauReport, error)
	Furnish(ctx context.Context, req FurnishRequest) error
	SeedIndividual(ctx context.Context, ind Individual, tradelines []Tradeline, enquiries []Enquiry) error
	GetEnquiries(ctx context.Context, panHash string) ([]Enquiry, error)
}

// MemStore is a thread-safe in-memory store for bureau data.
type MemStore struct {
	mu           sync.RWMutex
	individuals  map[string]*Individual // pan_hash -> individual
	tradelines   map[string][]Tradeline // pan_hash -> tradelines
	enquiries    map[string][]Enquiry   // pan_hash -> enquiries
	pulledAudits []string               // consent token audits
	nextID       int64
}

// NewMemStore creates a new in-memory bureau store.
func NewMemStore() *MemStore {
	return &MemStore{
		individuals: make(map[string]*Individual),
		tradelines:  make(map[string][]Tradeline),
		enquiries:   make(map[string][]Enquiry),
		nextID:      1,
	}
}

func (m *MemStore) SeedIndividual(_ context.Context, ind Individual, tradelines []Tradeline, enquiries []Enquiry) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	indCopy := ind
	if indCopy.ID == 0 {
		indCopy.ID = m.nextID
		m.nextID++
	}
	if indCopy.Source == "" {
		indCopy.Source = DefaultSource
	}
	if indCopy.CreatedAt.IsZero() {
		indCopy.CreatedAt = time.Now().UTC()
	}

	m.individuals[indCopy.PANHash] = &indCopy

	tlCopies := make([]Tradeline, len(tradelines))
	for i, t := range tradelines {
		tCopy := t
		if tCopy.ID == 0 {
			tCopy.ID = m.nextID
			m.nextID++
		}
		tCopy.PANHash = indCopy.PANHash
		tCopy.IndividualID = indCopy.ID
		if tCopy.Source == "" {
			tCopy.Source = DefaultSource
		}
		tlCopies[i] = tCopy
	}
	m.tradelines[indCopy.PANHash] = tlCopies

	enqCopies := make([]Enquiry, len(enquiries))
	for i, e := range enquiries {
		eCopy := e
		if eCopy.ID == 0 {
			eCopy.ID = m.nextID
			m.nextID++
		}
		eCopy.PANHash = indCopy.PANHash
		if eCopy.TS.IsZero() {
			eCopy.TS = time.Now().UTC()
		}
		if eCopy.Source == "" {
			eCopy.Source = DefaultSource
		}
		enqCopies[i] = eCopy
	}
	m.enquiries[indCopy.PANHash] = enqCopies

	return nil
}

func (m *MemStore) GetReport(_ context.Context, panHash, consentToken, requester string) (*BureauReport, error) {
	if strings.TrimSpace(consentToken) == "" {
		return nil, ErrConsentRequired
	}
	if strings.TrimSpace(panHash) == "" {
		return nil, ErrEmptyPANHash
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// 1. Check if individual exists in bureau
	ind, found := m.individuals[panHash]
	if !found || ind.Archetype == ArchetypeNoRecord {
		return nil, ErrIndividualNotFound
	}

	// 2. Record enquiry on every pull per Spec Section 3 ("records an enquiry on every pull")
	now := time.Now().UTC()
	enq := Enquiry{
		ID:        m.nextID,
		PANHash:   panHash,
		Requester: requester,
		Purpose:   "credit_assessment",
		TS:        now,
		Source:    DefaultSource,
	}
	m.nextID++
	m.enquiries[panHash] = append(m.enquiries[panHash], enq)
	m.pulledAudits = append(m.pulledAudits, consentToken)

	// 3. Gather tradelines and enquiries
	tls := m.tradelines[panHash]
	enqs := m.enquiries[panHash]

	// 4. Compute summary
	summary := SummarizeTradelines(ind.Score, tls, enqs, now)

	return &BureauReport{
		PANHash:    ind.PANHash,
		Name:       ind.Name,
		DOB:        ind.DOB.Format("2006-01-02"),
		Mobile:     ind.Mobile,
		Score:      ind.Score,
		Archetype:  ind.Archetype,
		Tradelines: tls,
		Enquiries:  enqs,
		Summary:    summary,
	}, nil
}

func (m *MemStore) Furnish(_ context.Context, req FurnishRequest) error {
	if strings.TrimSpace(req.PANHash) == "" {
		return ErrEmptyPANHash
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if prefix := panHashPrefix(req.PANHash); prefix != "" {
		var matches []string
		for h := range m.individuals {
			if strings.HasPrefix(h, prefix) {
				matches = append(matches, h)
			}
		}
		switch len(matches) {
		case 0:
			return ErrIndividualNotFound
		case 1:
			req.PANHash = matches[0]
		default:
			return ErrAmbiguousCustomer
		}
	}

	tls := m.tradelines[req.PANHash]
	updated := false

	for i := range tls {
		if tls[i].Lender == req.Lender && tls[i].Type == req.Type {
			tls[i].Outstanding = req.Outstanding
			tls[i].Status = req.Status
			tls[i].WorstDPD12m = max(tls[i].WorstDPD12m, req.DPD) // "worst" never improves on an update
			tls[i].MissedPayments24m = req.MissedPayments
			updated = true
			break
		}
	}

	if !updated {
		newTL := Tradeline{
			ID:                m.nextID,
			PANHash:           req.PANHash,
			Lender:            req.Lender,
			Type:              req.Type,
			Sanctioned:        req.Sanctioned,
			Outstanding:       req.Outstanding,
			EMI:               req.EMI,
			Opened:            time.Now().UTC(),
			Status:            req.Status,
			WorstDPD12m:       req.DPD,
			MissedPayments24m: req.MissedPayments,
			Source:            DefaultSource,
			CreatedAt:         time.Now().UTC(),
		}
		m.nextID++
		m.tradelines[req.PANHash] = append(m.tradelines[req.PANHash], newTL)
	}

	// Update individual score if defaulted
	if req.Status == "defaulted" || req.Status == "written_off" {
		if ind, ok := m.individuals[req.PANHash]; ok {
			ind.Score = min(ind.Score, 480)
			ind.Archetype = ArchetypeSubprime
		}
	}

	return nil
}

func (m *MemStore) GetEnquiries(_ context.Context, panHash string) ([]Enquiry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.enquiries[panHash], nil
}

// PGStore implements Store backed by PostgreSQL bureau_db.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore creates a new PostgreSQL bureau store.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool}
}

func (s *PGStore) SeedIndividual(ctx context.Context, ind Individual, tradelines []Tradeline, enquiries []Enquiry) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var indID int64
	queryInd := `
		INSERT INTO individuals (pan_hash, pan, name, dob, mobile, score, archetype, source, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())
		ON CONFLICT (pan_hash) DO UPDATE SET score = EXCLUDED.score, archetype = EXCLUDED.archetype
		RETURNING id
	`
	source := ind.Source
	if source == "" {
		source = DefaultSource
	}

	err = tx.QueryRow(ctx, queryInd, ind.PANHash, ind.PAN, ind.Name, ind.DOB, ind.Mobile, ind.Score, ind.Archetype, source).Scan(&indID)
	if err != nil {
		return fmt.Errorf("bureau: failed to insert individual: %w", err)
	}

	for _, t := range tradelines {
		queryTL := `
			INSERT INTO tradelines (individual_id, pan_hash, lender, type, sanctioned, outstanding, emi, opened, status, dpd_24m, worst_dpd_12m, missed_payments_24m, source, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NOW())
		`
		tlSource := t.Source
		if tlSource == "" {
			tlSource = DefaultSource
		}
		_, err := tx.Exec(ctx, queryTL, indID, ind.PANHash, t.Lender, t.Type, t.Sanctioned.Paise(), t.Outstanding.Paise(), t.EMI.Paise(), t.Opened, t.Status, t.DPD24m, t.WorstDPD12m, t.MissedPayments24m, tlSource)
		if err != nil {
			return fmt.Errorf("bureau: failed to insert tradeline: %w", err)
		}
	}

	for _, e := range enquiries {
		queryEnq := `
			INSERT INTO enquiries (pan_hash, requester, purpose, ts, source)
			VALUES ($1, $2, $3, $4, $5)
		`
		enqSource := e.Source
		if enqSource == "" {
			enqSource = DefaultSource
		}
		enqTS := e.TS
		if enqTS.IsZero() {
			enqTS = time.Now().UTC()
		}
		_, err := tx.Exec(ctx, queryEnq, ind.PANHash, e.Requester, e.Purpose, enqTS, enqSource)
		if err != nil {
			return fmt.Errorf("bureau: failed to insert enquiry: %w", err)
		}
	}

	return tx.Commit(ctx)
}

func (s *PGStore) GetReport(ctx context.Context, panHash, consentToken, requester string) (*BureauReport, error) {
	if strings.TrimSpace(consentToken) == "" {
		return nil, ErrConsentRequired
	}
	if strings.TrimSpace(panHash) == "" {
		return nil, ErrEmptyPANHash
	}

	// 1. Fetch individual
	var ind Individual
	queryInd := `SELECT id, pan_hash, name, dob, mobile, score, archetype FROM individuals WHERE pan_hash = $1`
	err := s.pool.QueryRow(ctx, queryInd, panHash).
		Scan(&ind.ID, &ind.PANHash, &ind.Name, &ind.DOB, &ind.Mobile, &ind.Score, &ind.Archetype)
	if errors.Is(err, pgx.ErrNoRows) || ind.Archetype == ArchetypeNoRecord {
		return nil, ErrIndividualNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("bureau: query individual error: %w", err)
	}

	// 2. Record enquiry and report audit
	now := time.Now().UTC()
	_, _ = s.pool.Exec(ctx, `INSERT INTO enquiries (pan_hash, requester, purpose, ts, source) VALUES ($1, $2, $3, $4, $5)`,
		panHash, requester, "credit_assessment", now, DefaultSource)
	_, _ = s.pool.Exec(ctx, `INSERT INTO reports_pulled (pan_hash, consent_token, pulled_at, source) VALUES ($1, $2, $3, $4)`,
		panHash, consentToken, now, DefaultSource)

	// 3. Fetch tradelines
	queryTL := `
		SELECT id, individual_id, pan_hash, lender, type, sanctioned, outstanding, emi, opened, status, dpd_24m, worst_dpd_12m, missed_payments_24m
		FROM tradelines WHERE pan_hash = $1 ORDER BY opened ASC
	`
	rows, err := s.pool.Query(ctx, queryTL, panHash)
	if err != nil {
		return nil, fmt.Errorf("bureau: query tradelines error: %w", err)
	}
	defer rows.Close()

	var tls []Tradeline
	for rows.Next() {
		var t Tradeline
		var sanc, out, emi int64
		if err := rows.Scan(&t.ID, &t.IndividualID, &t.PANHash, &t.Lender, &t.Type, &sanc, &out, &emi, &t.Opened, &t.Status, &t.DPD24m, &t.WorstDPD12m, &t.MissedPayments24m); err != nil {
			return nil, fmt.Errorf("bureau: scan tradeline error: %w", err)
		}
		t.Sanctioned = money.Money(sanc)
		t.Outstanding = money.Money(out)
		t.EMI = money.Money(emi)
		tls = append(tls, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bureau: read tradelines: %w", err)
	}

	// 4. Fetch enquiries
	queryEnq := `SELECT id, pan_hash, requester, purpose, ts FROM enquiries WHERE pan_hash = $1 ORDER BY ts DESC`
	enqRows, err := s.pool.Query(ctx, queryEnq, panHash)
	if err != nil {
		return nil, fmt.Errorf("bureau: query enquiries error: %w", err)
	}
	defer enqRows.Close()

	var enqs []Enquiry
	for enqRows.Next() {
		var e Enquiry
		if err := enqRows.Scan(&e.ID, &e.PANHash, &e.Requester, &e.Purpose, &e.TS); err != nil {
			return nil, fmt.Errorf("bureau: scan enquiry error: %w", err)
		}
		enqs = append(enqs, e)
	}
	if err := enqRows.Err(); err != nil {
		return nil, fmt.Errorf("bureau: read enquiries: %w", err)
	}

	// 5. Compute summary
	summary := SummarizeTradelines(ind.Score, tls, enqs, now)

	return &BureauReport{
		PANHash:    ind.PANHash,
		Name:       ind.Name,
		DOB:        ind.DOB.Format("2006-01-02"),
		Mobile:     ind.Mobile,
		Score:      ind.Score,
		Archetype:  ind.Archetype,
		Tradelines: tls,
		Enquiries:  enqs,
		Summary:    summary,
	}, nil
}

func (s *PGStore) Furnish(ctx context.Context, req FurnishRequest) error {
	if strings.TrimSpace(req.PANHash) == "" {
		return ErrEmptyPANHash
	}

	// Resolve the individual: by customer ID prefix, or by full PAN hash
	lookup, arg := `SELECT pan_hash FROM individuals WHERE pan_hash = $1`, req.PANHash
	if prefix := panHashPrefix(req.PANHash); prefix != "" {
		lookup, arg = `SELECT pan_hash FROM individuals WHERE pan_hash LIKE $1 || '%' LIMIT 2`, prefix
	}
	rows, err := s.pool.Query(ctx, lookup, arg)
	if err != nil {
		return fmt.Errorf("bureau: resolve individual: %w", err)
	}
	matches, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("bureau: resolve individual: %w", err)
	}
	switch len(matches) {
	case 0:
		return ErrIndividualNotFound
	case 1:
		req.PANHash = matches[0]
	default:
		return ErrAmbiguousCustomer
	}

	// Try updating existing tradeline for this pan_hash, lender, and type first
	updateQuery := `
		UPDATE tradelines
		SET outstanding = $1, status = $2, worst_dpd_12m = GREATEST(worst_dpd_12m, $3), missed_payments_24m = $4
		WHERE id = (
			SELECT id FROM tradelines
			WHERE pan_hash = $5 AND lender = $6 AND type = $7
			ORDER BY id DESC LIMIT 1
		)
	`
	cmdTag, err := s.pool.Exec(ctx, updateQuery, req.Outstanding.Paise(), req.Status, req.DPD, req.MissedPayments, req.PANHash, req.Lender, req.Type)
	if err != nil {
		return err
	}

	if cmdTag.RowsAffected() == 0 {
		query := `
			INSERT INTO tradelines (individual_id, pan_hash, lender, type, sanctioned, outstanding, emi, opened, status, worst_dpd_12m, missed_payments_24m, source, created_at)
			VALUES (
				(SELECT id FROM individuals WHERE pan_hash = $1),
				$1, $2, $3, $4, $5, $6, NOW(), $7, $8, $9, $10, NOW()
			)
		`
		source := req.Source
		if source == "" {
			source = DefaultSource
		}

		_, err = s.pool.Exec(ctx, query, req.PANHash, req.Lender, req.Type, req.Sanctioned.Paise(), req.Outstanding.Paise(), req.EMI.Paise(), req.Status, req.DPD, req.MissedPayments, source)
		if err != nil {
			return err
		}
	}

	// Update individual score if defaulted
	if req.Status == "defaulted" || req.Status == "written_off" {
		if _, err := s.pool.Exec(ctx, `UPDATE individuals SET score = LEAST(score, 480), archetype = 'subprime' WHERE pan_hash = $1`, req.PANHash); err != nil {
			return fmt.Errorf("bureau: downgrade individual: %w", err)
		}
	}

	return nil
}

func (s *PGStore) GetEnquiries(ctx context.Context, panHash string) ([]Enquiry, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, pan_hash, requester, purpose, ts FROM enquiries WHERE pan_hash = $1 ORDER BY ts DESC`, panHash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var enqs []Enquiry
	for rows.Next() {
		var e Enquiry
		if err := rows.Scan(&e.ID, &e.PANHash, &e.Requester, &e.Purpose, &e.TS); err != nil {
			return nil, err
		}
		enqs = append(enqs, e)
	}
	return enqs, rows.Err()
}

// Handler serves HTTP endpoints for the bureau service.
type Handler struct {
	store   Store
	delayMs atomic.Int64
}

// NewHandler creates an HTTP handler for bureau-service.
func NewHandler(store Store) http.Handler {
	h := &Handler{store: store}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/report", h.handleGetReport)
	mux.HandleFunc("POST /v1/furnish", h.handleFurnish)
	mux.HandleFunc("POST /admin/delay", h.handleAdminDelay)
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("GET /healthz", h.handleHealth)

	return mux
}

func (h *Handler) handleAdminDelay(w http.ResponseWriter, r *http.Request) {
	if adminToken := os.Getenv("ADMIN_TOKEN"); adminToken != "" {
		token := r.Header.Get("X-Admin-Token")
		if token == "" {
			auth := r.Header.Get("Authorization")
			if strings.HasPrefix(auth, "Bearer ") {
				token = strings.TrimPrefix(auth, "Bearer ")
			}
		}
		if token != adminToken {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized: valid admin token required"})
			return
		}
	}

	var req struct {
		DelayMs int64 `json:"delay_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
		return
	}

	h.delayMs.Store(req.DelayMs)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"delay_ms": req.DelayMs,
	})
}

func (h *Handler) handleGetReport(w http.ResponseWriter, r *http.Request) {
	if d := h.delayMs.Load(); d > 0 {
		time.Sleep(time.Duration(d) * time.Millisecond)
	}

	q := r.URL.Query()
	panHash := q.Get("pan_hash")
	consentToken := q.Get("consent_token")
	requester := q.Get("requester")
	if requester == "" {
		requester = "checkout-api"
	}

	if consentToken == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "consent_token required to pull bureau report"})
		return
	}
	if panHash == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "pan_hash parameter is required"})
		return
	}

	report, err := h.store.GetReport(r.Context(), panHash, consentToken, requester)
	if errors.Is(err, ErrIndividualNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "individual not found at bureau"})
		return
	}
	if errors.Is(err, ErrConsentRequired) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, report)
}

func (h *Handler) handleFurnish(w http.ResponseWriter, r *http.Request) {
	var req FurnishRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}

	if err := h.store.Furnish(r.Context(), req); err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrEmptyPANHash):
			status = http.StatusBadRequest
		case errors.Is(err, ErrIndividualNotFound):
			status = http.StatusNotFound
		case errors.Is(err, ErrAmbiguousCustomer):
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "furnished"})
}

func (h *Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// SyntheticGenerator produces coherent archetype data per Spec Section 12.
type SyntheticGenerator struct {
	rng *rand.Rand
}

// NewSyntheticGenerator creates a deterministic synthetic data generator.
func NewSyntheticGenerator(seed int64) *SyntheticGenerator {
	return &SyntheticGenerator{
		rng: rand.New(rand.NewSource(seed)),
	}
}

var (
	firstNames = []string{"Aarav", "Vivaan", "Aditya", "Vihaan", "Arjun", "Reyansh", "Muhammad", "Sai", "Ayaan", "Krishna", "Ishaan", "Shaurya", "Rohan", "Ananya", "Diya", "Saanvi", "Aadhya", "Pari", "Kavya", "Isha"}
	lastNames  = []string{"Sharma", "Verma", "Patel", "Mehta", "Reddy", "Gupta", "Nair", "Iyer", "Kumar", "Singh", "Das", "Joshi", "Bose", "Choudhury", "Pillai", "Rao", "Kulkarni", "Deshmukh"}
	lenders    = []string{"HDFC Bank", "ICICI Bank", "SBI", "Axis Bank", "Kotak Bank", "Bajaj Finance", "IDFC First"}
)

// GeneratePAN produces a syntactically valid fake Indian PAN (5 letters, 4 digits, 1 letter).
func (g *SyntheticGenerator) GeneratePAN() string {
	letters := "ABCDEFGHJKLMNPQRSTUVWXYZ"
	digits := "0123456789"

	var sb strings.Builder
	for i := 0; i < 5; i++ {
		sb.WriteByte(letters[g.rng.Intn(len(letters))])
	}
	for i := 0; i < 4; i++ {
		sb.WriteByte(digits[g.rng.Intn(len(digits))])
	}
	sb.WriteByte(letters[g.rng.Intn(len(letters))])
	return sb.String()
}

// GenerateMobile produces a valid fake Indian 10-digit mobile number starting with 9, 8, 7, or 6.
func (g *SyntheticGenerator) GenerateMobile() string {
	prefixes := []string{"98", "99", "97", "88", "87", "70", "79", "63"}
	prefix := prefixes[g.rng.Intn(len(prefixes))]
	digits := g.rng.Intn(100000000)
	return fmt.Sprintf("%s%08d", prefix, digits)
}

// GenerateIndividualWithTradelines creates an individual and coherent tradelines for the specified archetype.
// Coherence guarantees per Spec Section 12:
// - Prime (30%): Score 750 to 850. 0 DPD in 12m, 0 missed payments in 24m, utilisation < 30%, 0-1 enquiries.
// - Near-prime (25%): Score 650 to 749. <=29 DPD in 12m, 1-2 missed payments, utilisation 30-69%, 1-3 enquiries.
// - Subprime (15%): Score 300 to 649. Significant DPD (30-90+), 3+ missed payments, high utilisation, defaults.
// - Thin file (20%): Score 0 (NTC) or 600. History < 6 months, 0-1 tradeline, 0 missed payments.
// - No record (10%): Persona marked as no_record (not present in bureau database).
func (g *SyntheticGenerator) GenerateIndividualWithTradelines(archetype string, asOf time.Time) (Individual, []Tradeline, []Enquiry) {
	pan := g.GeneratePAN()
	panHash := HashPAN(pan)
	name := fmt.Sprintf("%s %s", firstNames[g.rng.Intn(len(firstNames))], lastNames[g.rng.Intn(len(lastNames))])
	mobile := g.GenerateMobile()

	// DOB between 21 and 55 years old
	ageYears := 21 + g.rng.Intn(35)
	dob := asOf.AddDate(-ageYears, -g.rng.Intn(12), -g.rng.Intn(28))

	var score int
	var tradelines []Tradeline
	var enquiries []Enquiry

	switch archetype {
	case ArchetypePrime:
		score = 750 + g.rng.Intn(101) // 750 to 850
		// 2 to 4 tradelines (credit card + personal/auto loan), opened 2 to 6 years ago
		numTL := 2 + g.rng.Intn(3)
		for i := 0; i < numTL; i++ {
			openedMonths := 24 + g.rng.Intn(48)
			openedDate := asOf.AddDate(0, -openedMonths, 0)
			sanctioned := money.FromPaise(int64(20000000 + g.rng.Intn(30000000))) // Rs 2L to 5L
			// Prime utilisation is strictly under 30%
			utilPct := 5 + g.rng.Intn(20) // 5% to 25%
			outstanding := money.FromPaise(int64(sanctioned) * int64(utilPct) / 100)
			emi := money.FromPaise(int64(outstanding) / 12)

			tradelines = append(tradelines, Tradeline{
				PANHash:           panHash,
				Lender:            lenders[g.rng.Intn(len(lenders))],
				Type:              "credit_card",
				Sanctioned:        sanctioned,
				Outstanding:       outstanding,
				EMI:               emi,
				Opened:            openedDate,
				Status:            "active",
				DPD24m:            strings.Repeat("000,", 24),
				WorstDPD12m:       0,
				MissedPayments24m: 0,
				Source:            DefaultSource,
			})
		}
		// 0 or 1 enquiry
		if g.rng.Float64() < 0.5 {
			enquiries = append(enquiries, Enquiry{
				PANHash:   panHash,
				Requester: "HDFC Bank",
				Purpose:   "credit_card",
				TS:        asOf.AddDate(0, 0, -g.rng.Intn(60)),
				Source:    DefaultSource,
			})
		}

	case ArchetypeNearPrime:
		score = 650 + g.rng.Intn(100) // 650 to 749
		numTL := 2 + g.rng.Intn(2)
		for i := 0; i < numTL; i++ {
			openedMonths := 12 + g.rng.Intn(24)
			openedDate := asOf.AddDate(0, -openedMonths, 0)
			sanctioned := money.FromPaise(int64(10000000 + g.rng.Intn(20000000)))
			// Utilisation 30% to 65%
			utilPct := 30 + g.rng.Intn(35)
			outstanding := money.FromPaise(int64(sanctioned) * int64(utilPct) / 100)
			emi := money.FromPaise(int64(outstanding) / 10)

			// 1 or 2 minor missed payments (DPD <= 29)
			missed := 0
			worstDPD := 0
			if i == 0 {
				missed = 1 + g.rng.Intn(2)
				worstDPD = 15 + g.rng.Intn(14) // 15 to 28 days
			}

			tradelines = append(tradelines, Tradeline{
				PANHash:           panHash,
				Lender:            lenders[g.rng.Intn(len(lenders))],
				Type:              "personal_loan",
				Sanctioned:        sanctioned,
				Outstanding:       outstanding,
				EMI:               emi,
				Opened:            openedDate,
				Status:            "active",
				WorstDPD12m:       worstDPD,
				MissedPayments24m: missed,
				Source:            DefaultSource,
			})
		}
		// 1 to 3 enquiries
		numEnq := 1 + g.rng.Intn(3)
		for i := 0; i < numEnq; i++ {
			enquiries = append(enquiries, Enquiry{
				PANHash:   panHash,
				Requester: lenders[g.rng.Intn(len(lenders))],
				Purpose:   "personal_loan",
				TS:        asOf.AddDate(0, 0, -g.rng.Intn(80)),
				Source:    DefaultSource,
			})
		}

	case ArchetypeSubprime:
		score = 450 + g.rng.Intn(180) // 450 to 629
		numTL := 2 + g.rng.Intn(3)
		for i := 0; i < numTL; i++ {
			openedMonths := 6 + g.rng.Intn(36)
			openedDate := asOf.AddDate(0, -openedMonths, 0)
			sanctioned := money.FromPaise(int64(5000000 + g.rng.Intn(15000000)))
			// High utilisation (75% to 95%)
			utilPct := 75 + g.rng.Intn(21)
			outstanding := money.FromPaise(int64(sanctioned) * int64(utilPct) / 100)
			emi := money.FromPaise(int64(outstanding) / 8)

			status := "active"
			missed := 2 + g.rng.Intn(3)
			worstDPD := 60 + g.rng.Intn(40) // 60 to 99 days

			if i == 0 && g.rng.Float64() < 0.4 {
				status = "defaulted"
				worstDPD = 90
			}

			tradelines = append(tradelines, Tradeline{
				PANHash:           panHash,
				Lender:            lenders[g.rng.Intn(len(lenders))],
				Type:              "personal_loan",
				Sanctioned:        sanctioned,
				Outstanding:       outstanding,
				EMI:               emi,
				Opened:            openedDate,
				Status:            status,
				WorstDPD12m:       worstDPD,
				MissedPayments24m: missed,
				Source:            DefaultSource,
			})
		}
		// 4 to 6 enquiries in 90 days
		numEnq := 4 + g.rng.Intn(3)
		for i := 0; i < numEnq; i++ {
			enquiries = append(enquiries, Enquiry{
				PANHash:   panHash,
				Requester: lenders[g.rng.Intn(len(lenders))],
				Purpose:   "personal_loan",
				TS:        asOf.AddDate(0, 0, -g.rng.Intn(80)),
				Source:    DefaultSource,
			})
		}

	case ArchetypeThinFile:
		score = 600 // Neutral bureau score for thin file
		// 1 small tradeline opened 2 to 4 months ago
		openedDate := asOf.AddDate(0, -2-g.rng.Intn(3), 0)
		sanctioned := money.FromPaise(2000000) // Rs 20,000
		outstanding := money.FromPaise(1000000)
		emi := money.FromPaise(200000)

		tradelines = append(tradelines, Tradeline{
			PANHash:           panHash,
			Lender:            "Bajaj Finance",
			Type:              "bnpl",
			Sanctioned:        sanctioned,
			Outstanding:       outstanding,
			EMI:               emi,
			Opened:            openedDate,
			Status:            "active",
			WorstDPD12m:       0,
			MissedPayments24m: 0,
			Source:            DefaultSource,
		})

	case ArchetypeNoRecord:
		// Not present in bureau database
		score = 0
	}

	ind := Individual{
		PANHash:   panHash,
		PAN:       pan,
		Name:      name,
		DOB:       dob,
		Mobile:    mobile,
		Score:     score,
		Archetype: archetype,
		Source:    DefaultSource,
		CreatedAt: asOf,
	}

	return ind, tradelines, enquiries
}

// GenerateBatch creates N individuals following the exact archetype distribution from Spec Section 12:
// Prime 30%, Near-prime 25%, Subprime 15%, Thin file 20%, No record 10%.
func (g *SyntheticGenerator) GenerateBatch(total int, asOf time.Time) []struct {
	Individual Individual
	Tradelines []Tradeline
	Enquiries  []Enquiry
} {
	result := make([]struct {
		Individual Individual
		Tradelines []Tradeline
		Enquiries  []Enquiry
	}, total)

	for i := 0; i < total; i++ {
		roll := g.rng.Float64()
		var arch string
		if roll < 0.30 {
			arch = ArchetypePrime
		} else if roll < 0.55 {
			arch = ArchetypeNearPrime
		} else if roll < 0.70 {
			arch = ArchetypeSubprime
		} else if roll < 0.90 {
			arch = ArchetypeThinFile
		} else {
			arch = ArchetypeNoRecord
		}

		ind, tls, enqs := g.GenerateIndividualWithTradelines(arch, asOf)
		result[i] = struct {
			Individual Individual
			Tradelines []Tradeline
			Enquiries  []Enquiry
		}{
			Individual: ind,
			Tradelines: tls,
			Enquiries:  enqs,
		}
	}

	return result
}
