package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/hmacauth"
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/pricing"
	"github.com/ricky16x/deferra/internal/redisx"
	"github.com/ricky16x/deferra/internal/scorecard"
)

var panRegex = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)

// Customer identity record in identity_db per Spec Section 5.1
type Customer struct {
	ID             string    `json:"id"`
	Mobile         string    `json:"mobile"`
	PANHash        string    `json:"pan_hash"`
	MonthlyIncome  int64     `json:"monthly_income"` // paise
	EmploymentType string    `json:"employment_type"`
	DateOfBirth    *string   `json:"date_of_birth,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// ApplicationRequest is the incoming payload per Spec Section 6.1
type ApplicationRequest struct {
	OrderID         string                     `json:"order_id"`
	Amount          money.Money                `json:"amount"` // in paise
	Mobile          string                     `json:"mobile"`
	PAN             string                     `json:"pan"`
	Consent         scorecard.ConsentBlock     `json:"consent"`
	MerchantSignals *scorecard.MerchantSignals `json:"merchant_signals,omitempty"`
	Income          *scorecard.IncomeBlock     `json:"income,omitempty"`
}

// ApprovedOfferResponse is returned upon approved application per Spec Section 6.1
type ApprovedOfferResponse struct {
	Status           string               `json:"status"` // "APPROVED"
	OrderID          string               `json:"order_id"`
	OfferID          string               `json:"offer_id"`
	FinancedAmount   money.Money          `json:"financed_amount"`
	DownPayment      money.Money          `json:"down_payment"`
	Tier             int                  `json:"tier"`
	InterestFreeDays int                  `json:"interest_free_days"`
	InterestFreeEnd  string               `json:"interest_free_end"`
	AnnualRateBps    money.RateBps        `json:"annual_rate_bps"`
	Offers           []pricing.TenorOffer `json:"offers"`
	Reasons          []string             `json:"reasons"`
	ExpiresAt        string               `json:"expires_at"`
}

// DeclinedResponse is returned upon declined application per Spec Section 6.1
type DeclinedResponse struct {
	Status      string   `json:"status"` // "DECLINED"
	OrderID     string   `json:"order_id"`
	ReasonCodes []string `json:"reason_codes"`
}

// NeedsMoreInfoResponse is returned when income is required per Spec Section 6.1
type NeedsMoreInfoResponse struct {
	Status   string   `json:"status"` // "NEEDS_MORE_INFO"
	OrderID  string   `json:"order_id"`
	Required []string `json:"required"`
}

// IdentityStore abstracts identity_db persistence
type IdentityStore interface {
	GetCustomerByPANHash(ctx context.Context, panHash string) (*Customer, error)
	CreateCustomer(ctx context.Context, c Customer) error
	RecordConsent(ctx context.Context, customerID, purpose, textVersion string, ts int64) error
}

// PGIdentityStore implements IdentityStore backed by PostgreSQL (identity_db)
type PGIdentityStore struct {
	pool *pgxpool.Pool
}

func NewPGIdentityStore(pool *pgxpool.Pool) *PGIdentityStore {
	return &PGIdentityStore{pool: pool}
}

func (s *PGIdentityStore) GetCustomerByPANHash(ctx context.Context, panHash string) (*Customer, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, mobile, pan_hash, monthly_income, employment_type, date_of_birth::text, created_at
		FROM customers
		WHERE pan_hash = $1
	`, panHash)
	var c Customer
	if err := row.Scan(&c.ID, &c.Mobile, &c.PANHash, &c.MonthlyIncome, &c.EmploymentType, &c.DateOfBirth, &c.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

func (s *PGIdentityStore) CreateCustomer(ctx context.Context, c Customer) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO customers (id, mobile, pan_hash, monthly_income, employment_type, date_of_birth, source)
		VALUES ($1, $2, $3, $4, $5, $6, 'run')
		ON CONFLICT (pan_hash) DO NOTHING
	`, c.ID, c.Mobile, c.PANHash, c.MonthlyIncome, c.EmploymentType, c.DateOfBirth)
	return err
}

func (s *PGIdentityStore) RecordConsent(ctx context.Context, customerID, purpose, textVersion string, ts int64) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO consents (customer_id, purpose, text_version, ts, source)
		VALUES ($1, $2, $3, $4, 'run')
	`, customerID, purpose, textVersion, ts)
	return err
}

// MemIdentityStore implements in-memory IdentityStore for tests
type MemIdentityStore struct {
	customers map[string]*Customer
	consents  map[string][]string
}

func NewMemIdentityStore() *MemIdentityStore {
	return &MemIdentityStore{
		customers: make(map[string]*Customer),
		consents:  make(map[string][]string),
	}
}

func (m *MemIdentityStore) GetCustomerByPANHash(_ context.Context, panHash string) (*Customer, error) {
	c, ok := m.customers[panHash]
	if !ok {
		return nil, nil
	}
	cCopy := *c
	return &cCopy, nil
}

func (m *MemIdentityStore) CreateCustomer(_ context.Context, c Customer) error {
	cCopy := c
	m.customers[c.PANHash] = &cCopy
	return nil
}

func (m *MemIdentityStore) RecordConsent(_ context.Context, customerID, purpose, textVersion string, ts int64) error {
	m.consents[customerID] = append(m.consents[customerID], fmt.Sprintf("%s:%s:%d", purpose, textVersion, ts))
	return nil
}

// Server coordinates the checkout-api orchestration
type Server struct {
	identityStore IdentityStore
	redisClient   redisx.Client
	bureauURL     string
	loanURL       string
	decisionURL   string
	httpClient    *http.Client
	intakeEnabled atomic.Bool
	mu            sync.RWMutex
	merchants     map[string]string // merchantID -> secret cache / mock
}

func NewServer(
	identityStore IdentityStore,
	redisClient redisx.Client,
	bureauURL, loanURL, decisionURL string,
) *Server {
	s := &Server{
		identityStore: identityStore,
		redisClient:   redisClient,
		bureauURL:     strings.TrimRight(bureauURL, "/"),
		loanURL:       strings.TrimRight(loanURL, "/"),
		decisionURL:   strings.TrimRight(decisionURL, "/"),
		httpClient:    &http.Client{Timeout: 5 * time.Second},
		merchants:     make(map[string]string),
	}
	s.intakeEnabled.Store(true)
	return s
}

func (s *Server) SetMerchantSecret(merchantID, secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.merchants[merchantID] = secret
}

func (s *Server) getMerchantSecret(ctx context.Context, merchantID string) string {
	s.mu.RLock()
	sec, ok := s.merchants[merchantID]
	s.mu.RUnlock()
	if ok && sec != "" {
		return sec
	}

	if s.loanURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.loanURL+"/v1/merchants/"+url.PathEscape(merchantID), nil)
		if err == nil {
			resp, err := s.httpClient.Do(req)
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var m struct {
						Secret string `json:"secret"`
					}
					if err := json.NewDecoder(resp.Body).Decode(&m); err == nil && m.Secret != "" {
						s.mu.Lock()
						s.merchants[merchantID] = m.Secret
						s.mu.Unlock()
						return m.Secret
					}
				}
			}
		}
	}

	return ""
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /admin/intake", s.handleAdminIntake)
	mux.HandleFunc("POST /v1/applications", s.handleApplication)
	mux.HandleFunc("POST /v1/offers/{offer_id}/accept", s.handleAcceptOfferProxy)
	mux.HandleFunc("POST /v1/loans/{loan_id}/returns", s.handleReturnProxy)
	mux.HandleFunc("POST /v1/loans/{loan_id}/repayments", s.handleRepaymentProxy)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.redisClient.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded", "redis": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminIntake(w http.ResponseWriter, r *http.Request) {
	adminToken := os.Getenv("ADMIN_TOKEN")
	if adminToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized: admin token not configured"})
		return
	}
	token := r.Header.Get("X-Admin-Token")
	if token == "" {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(adminToken)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized: valid admin token required"})
		return
	}

	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected JSON body with 'enabled' boolean"})
		return
	}

	s.intakeEnabled.Store(*body.Enabled)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"intake_enabled": *body.Enabled,
	})
}

const maxRequestBodyBytes = 1 << 20 // 1 MiB

// authenticateMerchant reads the request body, verifies HMAC headers, enforces replay protection,
// and applies per-merchant rate limiting.
func (s *Server) authenticateMerchant(w http.ResponseWriter, r *http.Request) (string, []byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return "", nil, false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return "", nil, false
	}

	merchantID := r.Header.Get(hmacauth.HeaderMerchantID)
	timestampStr := r.Header.Get(hmacauth.HeaderTimestamp)
	nonce := r.Header.Get(hmacauth.HeaderNonce)
	signature := r.Header.Get(hmacauth.HeaderSignature)

	if merchantID == "" || timestampStr == "" || nonce == "" || signature == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing authentication headers"})
		return "", nil, false
	}

	secret := s.getMerchantSecret(r.Context(), merchantID)
	if secret == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unknown merchant or invalid credentials"})
		return "", nil, false
	}

	now := time.Now().UTC()
	if err := hmacauth.VerifySignature(secret, r.Method, r.URL.Path, timestampStr, nonce, signature, bodyBytes, now); err != nil {
		if errors.Is(err, hmacauth.ErrTimestampExpired) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "timestamp expired or invalid"})
			return "", nil, false
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid request signature"})
		return "", nil, false
	}

	// Replay protection via Redis SET NX (TTL 10 min to cover ±5 min timestamp window)
	ok, err := s.redisClient.CheckAndSetNonce(r.Context(), merchantID, nonce, 10*time.Minute)
	if err != nil {
		// Fail-closed per Spec Section 5.2
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "rate limit service unavailable (fail-closed)"})
		return "", nil, false
	}
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "nonce already used (replay rejected)"})
		return "", nil, false
	}

	// Rate limiting via Redis
	minuteKey := fmt.Sprintf("rl:%s:%d", merchantID, now.Unix()/60)
	reqCount, err := s.redisClient.IncrRateLimit(r.Context(), minuteKey, 2*time.Minute)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "rate limit service unavailable (fail-closed)"})
		return "", nil, false
	}
	if reqCount > 1000 { // Max 1000 requests per minute per merchant
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "merchant rate limit exceeded"})
		return "", nil, false
	}

	return merchantID, bodyBytes, true
}

// recordRejectedOrder stores a declined order in loan-service. Failures are only logged:
// the decline itself does not depend on it.
func (s *Server) recordRejectedOrder(ctx context.Context, orderID, merchantID, customerID string, amount money.Money) {
	if s.loanURL == "" {
		return
	}
	body, _ := json.Marshal(lending.Order{
		OrderID:    orderID,
		MerchantID: merchantID,
		CustomerID: customerID,
		Amount:     amount,
		Status:     lending.OrderStatusRejected,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.loanURL+"/v1/orders", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		slog.Warn("failed to record rejected order", "order_id", orderID, "error", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		slog.Warn("loan-service refused rejected order", "order_id", orderID, "status", resp.StatusCode)
	}
}

func (s *Server) handleApplication(w http.ResponseWriter, r *http.Request) {
	// 1. Authenticate merchant and verify HMAC signature
	merchantID, bodyBytes, ok := s.authenticateMerchant(w, r)
	if !ok {
		return
	}
	now := time.Now().UTC()

	// 2. Check maintenance mode
	if !s.intakeEnabled.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "maintenance mode: application intake is currently paused",
		})
		return
	}

	// 3. Decode JSON request
	var appReq ApplicationRequest
	if err := json.Unmarshal(bodyBytes, &appReq); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}

	if strings.TrimSpace(appReq.OrderID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "order_id is required"})
		return
	}
	const maxOrderAmount = money.Money(100_000_000) // ₹10,00,000 max
	if appReq.Amount <= 0 || appReq.Amount > maxOrderAmount {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "amount must be between 1 paise and 100000000 paise"})
		return
	}

	// Idempotency fast path check via Redis (scoped by merchantID + body hash)
	idemScope := "app:" + merchantID
	bodyHashSum := sha256.Sum256(bodyBytes)
	bodyHash := hex.EncodeToString(bodyHashSum[:])
	type cachedIdemEntry struct {
		BodyHash string          `json:"body_hash"`
		Payload  json.RawMessage `json:"payload"`
	}
	if cached, _ := s.redisClient.GetIdempotency(r.Context(), idemScope, appReq.OrderID); len(cached) > 0 {
		var entry cachedIdemEntry
		if err := json.Unmarshal(cached, &entry); err == nil && entry.BodyHash != "" && len(entry.Payload) > 0 {
			if entry.BodyHash != bodyHash {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "order_id already used with a different request payload"})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(entry.Payload)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		return
	}

	// Validate PAN format
	appReq.PAN = strings.ToUpper(strings.TrimSpace(appReq.PAN))
	if !panRegex.MatchString(appReq.PAN) {
		s.recordRejectedOrder(r.Context(), appReq.OrderID, merchantID, "unknown", appReq.Amount)
		declined := DeclinedResponse{
			Status:      scorecard.OutcomeDeclined,
			OrderID:     appReq.OrderID,
			ReasonCodes: []string{scorecard.KnockoutInvalidPAN},
		}
		writeJSON(w, http.StatusOK, declined)
		return
	}

	// Validate Consent
	if !appReq.Consent.Given || strings.TrimSpace(appReq.Consent.Purpose) == "" {
		s.recordRejectedOrder(r.Context(), appReq.OrderID, merchantID, "unknown", appReq.Amount)
		declined := DeclinedResponse{
			Status:      scorecard.OutcomeDeclined,
			OrderID:     appReq.OrderID,
			ReasonCodes: []string{scorecard.KnockoutMissingConsent},
		}
		writeJSON(w, http.StatusOK, declined)
		return
	}

	// Compute PAN Hash
	panSum := sha256.Sum256([]byte(appReq.PAN))
	panHash := hex.EncodeToString(panSum[:])

	// 4. Check customer identity in identity_db
	customer, err := s.identityStore.GetCustomerByPANHash(r.Context(), panHash)
	if err != nil {
		slog.Error("error checking customer identity", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "identity lookup failed"})
		return
	}

	if customer == nil {
		// Unknown customer: requires income block per Spec Section 6.1
		if appReq.Income == nil || appReq.Income.MonthlyIncome <= 0 {
			writeJSON(w, http.StatusUnprocessableEntity, NeedsMoreInfoResponse{
				Status:   scorecard.OutcomeNeedsMoreInfo,
				OrderID:  appReq.OrderID,
				Required: []string{"income"},
			})
			return
		}

		// New customer with provided income: store record in identity_db
		customerID := fmt.Sprintf("cust_%s", panHash[:10])
		newCust := Customer{
			ID:             customerID,
			Mobile:         appReq.Mobile,
			PANHash:        panHash,
			MonthlyIncome:  int64(appReq.Income.MonthlyIncome),
			EmploymentType: appReq.Income.EmploymentType,
			CreatedAt:      now,
		}
		// Keep the date of birth: without it later applications would skip the age check.
		if _, err := time.Parse("2006-01-02", appReq.Income.DateOfBirth); err == nil {
			newCust.DateOfBirth = &appReq.Income.DateOfBirth
		}
		if err := s.identityStore.CreateCustomer(r.Context(), newCust); err != nil {
			slog.Error("failed to create customer", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to record customer identity"})
			return
		}
		customer = &newCust
	}

	// Record consent in identity_db
	_ = s.identityStore.RecordConsent(r.Context(), customer.ID, appReq.Consent.Purpose, appReq.Consent.TextVersion, appReq.Consent.Timestamp)

	// 5. Pull bureau report (checking Redis cache first)
	var bureauReport *bureau.BureauReport
	bureauUnavailable := false

	cachedReport, _ := s.redisClient.GetBureauCache(r.Context(), panHash)
	if len(cachedReport) > 0 {
		var rep bureau.BureauReport
		if err := json.Unmarshal(cachedReport, &rep); err == nil {
			bureauReport = &rep
		}
	}

	if bureauReport == nil && s.bureauURL != "" {
		reqURL := fmt.Sprintf("%s/v1/report?pan_hash=%s&consent_token=valid_token", s.bureauURL, panHash)
		bResp, bErr := s.httpClient.Get(reqURL)
		if bErr != nil {
			slog.Warn("bureau service unavailable", "error", bErr)
			bureauUnavailable = true
		} else {
			defer bResp.Body.Close()
			switch bResp.StatusCode {
			case http.StatusOK:
				var rep bureau.BureauReport
				if err := json.NewDecoder(bResp.Body).Decode(&rep); err != nil {
					// Never approve blind: an unreadable report is not a thin file.
					slog.Warn("bureau report unreadable", "error", err)
					bureauUnavailable = true
				} else {
					bureauReport = &rep
					// Cache in Redis for up to 24h
					repBytes, _ := json.Marshal(rep)
					_ = s.redisClient.SetBureauCache(r.Context(), panHash, repBytes, 24*time.Hour)
				}
			case http.StatusNotFound:
				// Thin file / no record
				bureauReport = nil
			default:
				bureauUnavailable = true
			}
		}
	}

	// 6. Pull customer exposure and loan history from loan-service (fail-closed).
	// A customer is new until they take their first loan, however often they applied before.
	history := scorecard.CustomerHistory{IsNewCustomer: true}
	if s.loanURL != "" {
		expURL := fmt.Sprintf("%s/v1/exposure/%s", s.loanURL, url.PathEscape(customer.ID))
		eResp, err := s.httpClient.Get(expURL)
		if err != nil {
			slog.Error("exposure lookup failed", "error", err, "customer_id", customer.ID)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "exposure service unavailable"})
			return
		}
		defer eResp.Body.Close()
		if eResp.StatusCode != http.StatusOK {
			slog.Error("exposure lookup returned non-200", "status", eResp.StatusCode, "customer_id", customer.ID)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "exposure service error"})
			return
		}
		var expData struct {
			Exposure   money.Money               `json:"exposure"`
			LoansCount int                       `json:"loans_count"`
			History    scorecard.CustomerHistory `json:"history"`
		}
		if err := json.NewDecoder(eResp.Body).Decode(&expData); err != nil {
			slog.Error("exposure decode failed", "error", err, "customer_id", customer.ID)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "invalid exposure response"})
			return
		}
		history = expData.History
		history.IsNewCustomer = expData.LoansCount == 0
		history.CurrentExposure = expData.Exposure
	}

	// 7. Track velocity counters via Redis
	panVelKey := fmt.Sprintf("vel:pan:%s", panHash)
	mobVelKey := fmt.Sprintf("vel:mobile:%s", appReq.Mobile)
	panCount, _ := s.redisClient.IncrVelocity(r.Context(), panVelKey, 24*time.Hour)
	mobCount, _ := s.redisClient.IncrVelocity(r.Context(), mobVelKey, 1*time.Hour)

	// 8. Assemble EvaluationInput and call decision-engine
	// The stored income counts: a known customer cannot raise their limit by declaring more.
	incomeBlock := &scorecard.IncomeBlock{
		MonthlyIncome:  money.Money(customer.MonthlyIncome),
		EmploymentType: customer.EmploymentType,
	}

	dob := now.AddDate(-28, 0, 0)
	if customer.DateOfBirth != nil && *customer.DateOfBirth != "" {
		if parsedDOB, err := time.Parse("2006-01-02", *customer.DateOfBirth); err == nil {
			dob = parsedDOB
		}
	} else if appReq.Income != nil && appReq.Income.DateOfBirth != "" {
		if parsedDOB, err := time.Parse("2006-01-02", appReq.Income.DateOfBirth); err == nil {
			dob = parsedDOB
		}
	}

	merchantSignals := scorecard.MerchantSignals{
		MerchantRating:     4.0,
		CustomerOrders90d:  1,
		CustomerReturns90d: 0,
	}
	if appReq.MerchantSignals != nil {
		merchantSignals = *appReq.MerchantSignals
	}

	evalInput := scorecard.EvaluationInput{
		OrderID:           appReq.OrderID,
		CustomerID:        customer.ID,
		OrderAmount:       appReq.Amount,
		Mobile:            appReq.Mobile,
		PAN:               appReq.PAN,
		DateOfBirth:       dob,
		Consent:           appReq.Consent,
		Income:            incomeBlock,
		BureauReport:      bureauReport,
		BureauUnavailable: bureauUnavailable,
		History:           history,
		Signals:           merchantSignals,
		Velocity: scorecard.VelocityCounters{
			ApplicationsPAN24h:   int(panCount),
			ApplicationsMobile1h: int(mobCount),
		},
		AsOf: now,
	}

	// Call decision engine
	decisionPayload, _ := json.Marshal(evalInput)
	decReqURL := s.decisionURL + "/v1/decisions"
	if s.decisionURL == "" {
		decReqURL = "http://localhost:8082/v1/decisions"
	}

	decResp, err := s.httpClient.Post(decReqURL, "application/json", bytes.NewReader(decisionPayload))
	if err != nil {
		slog.Error("failed to call decision-engine", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "decision engine unavailable"})
		return
	}
	defer decResp.Body.Close()

	if decResp.StatusCode != http.StatusOK {
		slog.Error("decision-engine returned non-200", "status", decResp.StatusCode)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "decision engine error"})
		return
	}

	var decResult struct {
		DecisionID     int64                `json:"id"`
		Outcome        string               `json:"outcome"`
		KnockoutReason string               `json:"knockout_reason"`
		FinalScore     float64              `json:"final_score"`
		Tier           int                  `json:"tier"`
		FreeDays       int                  `json:"free_days"`
		AnnualRateBps  money.RateBps        `json:"annual_rate_bps"`
		FinancedAmount money.Money          `json:"financed_amount"`
		DownPayment    money.Money          `json:"down_payment"`
		AllowedTenors  []int                `json:"allowed_tenors"`
		Offers         []pricing.TenorOffer `json:"offers"`
		TopReasons     []string             `json:"top_reasons"`
	}

	if err := json.NewDecoder(decResp.Body).Decode(&decResult); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to decode decision response"})
		return
	}

	// 9. Respond based on outcome
	switch decResult.Outcome {
	case scorecard.OutcomeApproved:
		offerID := fmt.Sprintf("off_%s", appReq.OrderID)
		expiresAt := now.Add(15 * time.Minute)

		// Create order and offer in loan-service
		if s.loanURL != "" {
			// Create order
			orderBody, _ := json.Marshal(lending.Order{
				OrderID:    appReq.OrderID,
				MerchantID: merchantID,
				CustomerID: customer.ID,
				Amount:     appReq.Amount,
				Status:     lending.OrderStatusCreated,
			})
			ordResp, ordErr := s.httpClient.Post(s.loanURL+"/v1/orders", "application/json", bytes.NewReader(orderBody))
			if ordErr != nil {
				slog.Error("failed to create order in loan-service", "error", ordErr)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "loan service unavailable"})
				return
			}
			ordResp.Body.Close()
			if ordResp.StatusCode >= 400 {
				slog.Error("loan-service rejected order creation", "status", ordResp.StatusCode)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "failed to persist order"})
				return
			}

			decID := decResult.DecisionID
			if decID == 0 {
				decID = 1
			}
			// Create offer
			offerBody, _ := json.Marshal(lending.Offer{
				ID:         offerID,
				OrderID:    appReq.OrderID,
				DecisionID: decID,
				Terms: lending.OfferTerms{
					FinancedAmount:   decResult.FinancedAmount,
					DownPayment:      decResult.DownPayment,
					Tier:             decResult.Tier,
					InterestFreeDays: decResult.FreeDays,
					InterestFreeEnd:  now.AddDate(0, 0, decResult.FreeDays).Format("2006-01-02"),
					AnnualRateBps:    decResult.AnnualRateBps,
					AllowedTenors:    decResult.AllowedTenors,
					Offers:           decResult.Offers,
					Reasons:          decResult.TopReasons,
				},
				ExpiresAt: expiresAt,
				Status:    lending.OfferStatusPending,
			})
			offResp, offErr := s.httpClient.Post(s.loanURL+"/v1/offers", "application/json", bytes.NewReader(offerBody))
			if offErr != nil {
				slog.Error("failed to create offer in loan-service", "error", offErr)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "loan service unavailable"})
				return
			}
			offResp.Body.Close()
			if offResp.StatusCode >= 400 {
				slog.Error("loan-service rejected offer creation", "status", offResp.StatusCode)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "failed to persist offer"})
				return
			}
		}

		resp := ApprovedOfferResponse{
			Status:           scorecard.OutcomeApproved,
			OrderID:          appReq.OrderID,
			OfferID:          offerID,
			FinancedAmount:   decResult.FinancedAmount,
			DownPayment:      decResult.DownPayment,
			Tier:             decResult.Tier,
			InterestFreeDays: decResult.FreeDays,
			InterestFreeEnd:  now.AddDate(0, 0, decResult.FreeDays).Format("2006-01-02"),
			AnnualRateBps:    decResult.AnnualRateBps,
			Offers:           decResult.Offers,
			Reasons:          decResult.TopReasons,
			ExpiresAt:        expiresAt.Format(time.RFC3339),
		}

		respBytes, _ := json.Marshal(resp)
		idemVal, _ := json.Marshal(cachedIdemEntry{BodyHash: bodyHash, Payload: respBytes})
		_ = s.redisClient.SetIdempotency(r.Context(), idemScope, appReq.OrderID, idemVal, 1*time.Hour)
		writeJSON(w, http.StatusOK, resp)

	case scorecard.OutcomeNeedsMoreInfo:
		resp := NeedsMoreInfoResponse{
			Status:   scorecard.OutcomeNeedsMoreInfo,
			OrderID:  appReq.OrderID,
			Required: []string{"income"},
		}
		writeJSON(w, http.StatusUnprocessableEntity, resp)

	default: // Declined
		// Record rejected order in loan-service
		s.recordRejectedOrder(r.Context(), appReq.OrderID, merchantID, customer.ID, appReq.Amount)

		reasons := decResult.TopReasons
		if len(reasons) == 0 && decResult.KnockoutReason != "" {
			reasons = []string{decResult.KnockoutReason}
		}
		resp := DeclinedResponse{
			Status:      scorecard.OutcomeDeclined,
			OrderID:     appReq.OrderID,
			ReasonCodes: reasons,
		}
		respBytes, _ := json.Marshal(resp)
		idemVal, _ := json.Marshal(cachedIdemEntry{BodyHash: bodyHash, Payload: respBytes})
		_ = s.redisClient.SetIdempotency(r.Context(), idemScope, appReq.OrderID, idemVal, 1*time.Hour)
		writeJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) fetchLoanServiceJSON(ctx context.Context, path string, dst any) (int, error) {
	if s.loanURL == "" {
		return http.StatusServiceUnavailable, errors.New("loan service not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.loanURL+path, nil)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable, errors.New("loan service unavailable")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("loan service returned status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return http.StatusBadGateway, err
	}
	return http.StatusOK, nil
}

// handleAcceptOfferProxy proxies offer acceptance to loan-service
func (s *Server) handleAcceptOfferProxy(w http.ResponseWriter, r *http.Request) {
	merchantID, bodyBytes, ok := s.authenticateMerchant(w, r)
	if !ok {
		return
	}

	offerID := r.PathValue("offer_id")
	if offerID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offer_id is required"})
		return
	}

	var off lending.Offer
	if status, err := s.fetchLoanServiceJSON(r.Context(), "/v1/offers/"+url.PathEscape(offerID), &off); err != nil {
		if status == http.StatusNotFound {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "offer not found"})
			return
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	var ord lending.Order
	if status, err := s.fetchLoanServiceJSON(r.Context(), "/v1/orders/"+url.PathEscape(off.OrderID), &ord); err != nil {
		if status == http.StatusNotFound {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "order not found"})
			return
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	if ord.MerchantID != merchantID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: offer does not belong to merchant"})
		return
	}

	acceptURL := fmt.Sprintf("%s/v1/offers/%s/accept", s.loanURL, url.PathEscape(offerID))
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, acceptURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "loan service unavailable"})
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// handleReturnProxy proxies goods returns to loan-service per Spec Section 2.7
func (s *Server) handleReturnProxy(w http.ResponseWriter, r *http.Request) {
	s.proxyLoanAction(w, r, "returns")
}

// handleRepaymentProxy proxies early repayments to loan-service
func (s *Server) handleRepaymentProxy(w http.ResponseWriter, r *http.Request) {
	s.proxyLoanAction(w, r, "repayments")
}

// proxyLoanAction authenticates the merchant, checks that the loan is theirs and forwards the request.
func (s *Server) proxyLoanAction(w http.ResponseWriter, r *http.Request, action string) {
	merchantID, bodyBytes, ok := s.authenticateMerchant(w, r)
	if !ok {
		return
	}

	loanID := r.PathValue("loan_id")
	if loanID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "loan_id is required"})
		return
	}

	var loan lending.Loan
	if status, err := s.fetchLoanServiceJSON(r.Context(), "/v1/loans/"+url.PathEscape(loanID), &loan); err != nil {
		if status == http.StatusNotFound {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "loan not found"})
			return
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	if loan.MerchantID != merchantID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: loan does not belong to merchant"})
		return
	}

	actionURL := fmt.Sprintf("%s/v1/loans/%s/%s", s.loanURL, url.PathEscape(loanID), action)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, actionURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "loan service unavailable"})
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func redactDBURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid>"
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), "REDACTED")
		}
	}
	return u.String()
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8081"
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://checkout_svc:checkout_pass@localhost:5432/identity_db?sslmode=disable"
	}

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}

	bureauURL := os.Getenv("BUREAU_URL")
	if bureauURL == "" {
		bureauURL = "http://localhost:8083"
	}

	loanURL := os.Getenv("LOAN_URL")
	if loanURL == "" {
		loanURL = "http://localhost:8085"
	}

	decisionURL := os.Getenv("DECISION_URL")
	if decisionURL == "" {
		decisionURL = "http://localhost:8082"
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	slog.Info("starting checkout-api", "port", port, "db", redactDBURL(dbURL), "redis", redisAddr)

	pgConfig := pgxx.Config{URL: dbURL}
	pool, err := pgxx.NewPool(ctx, pgConfig)
	if err != nil {
		slog.Error("failed to connect to identity_db", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	slog.Info("connected to identity_db")

	identityStore := NewPGIdentityStore(pool)
	redisClient := redisx.NewRESPClient(redisAddr)
	defer redisClient.Close()

	server := NewServer(identityStore, redisClient, bureauURL, loanURL, decisionURL)

	httpServer := &http.Server{
		Addr:         ":" + port,
		Handler:      server.Routes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("checkout-api listening", "addr", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		slog.Error("checkout-api server error", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		slog.Info("shutting down checkout-api")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			slog.Error("graceful shutdown failed", "error", err)
		}
		slog.Info("checkout-api stopped")
	}
}
