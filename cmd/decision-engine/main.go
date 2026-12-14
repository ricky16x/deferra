package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/kafkax"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/pricing"
	"github.com/ricky16x/deferra/internal/scorecard"
)

// DecisionResponse represents the full API response for a decision evaluation.
type DecisionResponse struct {
	ID                    int64                  `json:"id,omitempty"`
	OrderID               string                 `json:"order_id"`
	CustomerID            string                 `json:"customer_id"`
	Outcome               string                 `json:"outcome"`
	KnockoutReason        string                 `json:"knockout_reason,omitempty"`
	FinalScore            float64                `json:"final_score"`
	FinalScoreScaled      int                    `json:"final_score_scaled"`
	ConfigVersion         int                    `json:"config_version"`
	Tier                  int                    `json:"tier"`
	FreeDays              int                    `json:"free_days"`
	AnnualRateBps         money.RateBps          `json:"annual_rate_bps"`
	FinancedAmount        money.Money            `json:"financed_amount"`
	DownPayment           money.Money            `json:"down_payment"`
	AllowedTenors         []int                  `json:"allowed_tenors"`
	Offers                []pricing.TenorOffer   `json:"offers"`
	TopReasons            []string               `json:"top_reasons"`
	RuleResults           []scorecard.RuleResult `json:"rule_results,omitempty"`
	CappedByNewUser       bool                   `json:"capped_by_new_user"`
	CappedByAffordability bool                   `json:"capped_by_affordability"`
	CappedByExposure      bool                   `json:"capped_by_exposure"`
	ThinFile              bool                   `json:"thin_file"`
	CreatedAt             time.Time              `json:"created_at"`
}

type Server struct {
	pool *pgxpool.Pool
}

func NewServer(pool *pgxpool.Pool) *Server {
	return &Server{pool: pool}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /v1/decisions", s.handleEvaluateDecision)
	mux.HandleFunc("GET /v1/decisions/{order_id}", s.handleGetDecision)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := s.pool.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// loadActiveConfig loads active scorecard config from decision_db or defaults to v1.
func (s *Server) loadActiveConfig(ctx context.Context) scorecard.ScorecardConfig {
	defaultCfg := scorecard.DefaultConfigV1()

	row := s.pool.QueryRow(ctx, `
		SELECT config_json
		FROM scorecard_configs
		WHERE active = true
		ORDER BY version DESC
		LIMIT 1
	`)

	var configJSON []byte
	if err := row.Scan(&configJSON); err != nil {
		return defaultCfg
	}

	var cfg scorecard.ScorecardConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return defaultCfg
	}
	return cfg
}

func (s *Server) handleEvaluateDecision(w http.ResponseWriter, r *http.Request) {
	var input scorecard.EvaluationInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request JSON: " + err.Error()})
		return
	}

	if strings.TrimSpace(input.OrderID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "order_id is required"})
		return
	}
	if strings.TrimSpace(input.CustomerID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "customer_id is required"})
		return
	}
	if input.OrderAmount <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "order_amount must be greater than zero"})
		return
	}

	// Deterministic evaluation: if AsOf is not provided, use now
	if input.AsOf.IsZero() {
		input.AsOf = time.Now().UTC()
	}

	cfg := s.loadActiveConfig(r.Context())

	// Check if a decision already exists for this order_id (idempotency)
	existing, err := s.getDecisionByOrderID(r.Context(), input.OrderID)
	if err == nil && existing != nil {
		writeJSON(w, http.StatusOK, existing)
		return
	}

	// Evaluate pure scorecard
	evalResult := scorecard.EvaluateScorecard(input, cfg)

	resp := DecisionResponse{
		OrderID:          input.OrderID,
		CustomerID:       input.CustomerID,
		Outcome:          evalResult.Outcome,
		KnockoutReason:   evalResult.KnockoutReason,
		FinalScore:       evalResult.FinalScore,
		FinalScoreScaled: evalResult.FinalScoreScaled,
		ConfigVersion:    evalResult.ConfigVersion,
		TopReasons:       evalResult.TopReasons,
		RuleResults:      evalResult.RuleResults,
		ThinFile:         evalResult.ThinFile,
		AllowedTenors:    []int{},
		Offers:           []pricing.TenorOffer{},
	}

	if evalResult.Outcome == scorecard.OutcomeApproved {
		pricingRes, pErr := pricing.CalculatePricing(evalResult.FinalScore, input, cfg)
		if pErr != nil || pricingRes.Status != scorecard.OutcomeApproved {
			// Replace the approval reasons: they do not explain a decline.
			resp.Outcome = scorecard.OutcomeDeclined
			resp.CappedByAffordability = pricingRes.CappedByAfford
			resp.CappedByExposure = pricingRes.CappedByExposure
			switch {
			case pricingRes.CappedByExposure && !pricingRes.CappedByAfford:
				resp.TopReasons = []string{scorecard.KnockoutExposureCapExceeded}
			case pricingRes.CappedByAfford:
				resp.TopReasons = []string{scorecard.ReasonAffordabilityExceeded}
			default:
				resp.TopReasons = []string{scorecard.ReasonScoreBelowThreshold}
			}
		} else {
			resp.Tier = pricingRes.Tier
			resp.FreeDays = pricingRes.InterestFreeDays
			resp.AnnualRateBps = pricingRes.AnnualRateBps
			resp.FinancedAmount = pricingRes.FinancedAmount
			resp.DownPayment = pricingRes.DownPayment
			resp.AllowedTenors = pricingRes.AllowedTenors
			resp.Offers = pricingRes.Offers
			resp.CappedByNewUser = pricingRes.CappedByNewUser
			resp.CappedByAffordability = pricingRes.CappedByAfford
			resp.CappedByExposure = pricingRes.CappedByExposure
		}
	}

	// Persist decision, rule results, and outbox event in decision_db transaction
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		slog.Error("failed to begin decision transaction", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to record decision"})
		return
	}
	defer tx.Rollback(ctx)

	inputJSON, _ := json.Marshal(input.Redacted())
	tenorsJSON, _ := json.Marshal(resp.AllowedTenors)
	reasonsJSON, _ := json.Marshal(resp.TopReasons)

	var decisionID int64
	var createdAt time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO decisions (
			order_id, customer_id, config_version, inputs_json,
			score, outcome, financed_amount, down_payment,
			tier, free_days, annual_rate_bps, tenors, reasons_json, source
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10, $11, $12, $13, $14
		)
		ON CONFLICT (order_id) DO NOTHING
		RETURNING id, created_at
	`,
		resp.OrderID, resp.CustomerID, resp.ConfigVersion, inputJSON,
		resp.FinalScoreScaled, resp.Outcome, int64(resp.FinancedAmount), int64(resp.DownPayment),
		resp.Tier, resp.FreeDays, int(resp.AnnualRateBps), tenorsJSON, reasonsJSON, "run",
	).Scan(&decisionID, &createdAt)

	if errors.Is(err, pgx.ErrNoRows) {
		// A concurrent request decided this order first: return its decision.
		_ = tx.Rollback(ctx)
		winner, getErr := s.getDecisionByOrderID(ctx, input.OrderID)
		if getErr != nil {
			slog.Error("failed to load concurrent decision", "error", getErr)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load decision"})
			return
		}
		writeJSON(w, http.StatusOK, winner)
		return
	}
	if err != nil {
		slog.Error("failed to insert decision", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist decision: " + err.Error()})
		return
	}

	resp.ID = decisionID
	resp.CreatedAt = createdAt

	// Insert rule results
	for _, rr := range resp.RuleResults {
		evidenceBps := int(rr.Evidence * 10000)
		_, err = tx.Exec(ctx, `
			INSERT INTO decision_rule_results (
				decision_id, rule_id, rating, weight, evidence, reason
			) VALUES ($1, $2, $3, $4, $5, $6)
		`, decisionID, rr.RuleID, rr.Rating, rr.Weight, evidenceBps, rr.Reason)
		if err != nil {
			slog.Error("failed to insert decision rule result", "rule_id", rr.RuleID, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist rule results"})
			return
		}
	}

	// Insert outbox event
	outboxPayload, _ := json.Marshal(map[string]any{
		"decision_id":     decisionID,
		"order_id":        resp.OrderID,
		"customer_id":     resp.CustomerID,
		"outcome":         resp.Outcome,
		"score":           resp.FinalScoreScaled,
		"tier":            resp.Tier,
		"financed_amount": resp.FinancedAmount,
		"down_payment":    resp.DownPayment,
		"created_at":      createdAt,
	})

	_, err = tx.Exec(ctx, `
		INSERT INTO outbox (topic, event_key, payload)
		VALUES ($1, $2, $3)
	`, kafkax.TopicDecisionAudit, resp.OrderID, outboxPayload)
	if err != nil {
		slog.Error("failed to insert decision outbox event", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to record outbox event"})
		return
	}

	if err := tx.Commit(ctx); err != nil {
		slog.Error("failed to commit decision transaction", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to commit decision"})
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) getDecisionByOrderID(ctx context.Context, orderID string) (*DecisionResponse, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, order_id, customer_id, config_version, score, outcome,
		       financed_amount, down_payment, tier, free_days, annual_rate_bps,
		       tenors, reasons_json, created_at
		FROM decisions
		WHERE order_id = $1
	`, orderID)

	var resp DecisionResponse
	var tenorsJSON, reasonsJSON []byte
	var financed, downPayment int64
	var rateBps int

	err := row.Scan(
		&resp.ID, &resp.OrderID, &resp.CustomerID, &resp.ConfigVersion, &resp.FinalScoreScaled, &resp.Outcome,
		&financed, &downPayment, &resp.Tier, &resp.FreeDays, &rateBps,
		&tenorsJSON, &reasonsJSON, &resp.CreatedAt,
	)
	if err != nil {
		return nil, err
	}

	resp.FinalScore = float64(resp.FinalScoreScaled) / 100.0
	resp.FinancedAmount = money.Money(financed)
	resp.DownPayment = money.Money(downPayment)
	resp.AnnualRateBps = money.RateBps(rateBps)

	_ = json.Unmarshal(tenorsJSON, &resp.AllowedTenors)
	_ = json.Unmarshal(reasonsJSON, &resp.TopReasons)

	// Offers are not stored, but follow from the stored terms.
	if resp.Outcome == scorecard.OutcomeApproved {
		freeEnd := resp.CreatedAt.AddDate(0, 0, resp.FreeDays)
		resp.Offers = pricing.BuildOffers(resp.FinancedAmount, resp.AnnualRateBps, resp.FreeDays, resp.AllowedTenors, freeEnd)
	}

	// Fetch rule results
	rows, err := s.pool.Query(ctx, `
		SELECT rule_id, rating, weight, evidence, reason
		FROM decision_rule_results
		WHERE decision_id = $1
		ORDER BY rule_id ASC
	`, resp.ID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var rr scorecard.RuleResult
			var evidenceBps int
			if err := rows.Scan(&rr.RuleID, &rr.Rating, &rr.Weight, &evidenceBps, &rr.Reason); err == nil {
				rr.Evidence = float64(evidenceBps) / 10000.0
				rr.Applicable = evidenceBps > 0
				resp.RuleResults = append(resp.RuleResults, rr)
			}
		}
	}

	return &resp, nil
}

func (s *Server) handleGetDecision(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("order_id")
	if strings.TrimSpace(orderID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "order_id is required"})
		return
	}

	resp, err := s.getDecisionByOrderID(r.Context(), orderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "decision not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8082"
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://decision_svc:decision_pass@localhost:5432/decision_db?sslmode=disable"
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	slog.Info("starting decision-engine", "port", port)

	pgConfig := pgxx.Config{URL: dbURL}
	pool, err := pgxx.NewPool(ctx, pgConfig)
	if err != nil {
		slog.Error("failed to connect to decision_db", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	slog.Info("connected to decision_db")

	// Ensure v1 config is seeded if table exists and is empty
	v1Cfg := scorecard.DefaultConfigV1()
	cfgJSON, _ := json.Marshal(v1Cfg)
	_, _ = pool.Exec(ctx, `
		INSERT INTO scorecard_configs (version, config_json, active)
		VALUES ($1, $2, true)
		ON CONFLICT (version) DO NOTHING
	`, v1Cfg.Version, cfgJSON)

	server := NewServer(pool)

	httpServer := &http.Server{
		Addr:         ":" + port,
		Handler:      server.Routes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("decision-engine listening", "addr", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		slog.Error("decision-engine server error", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		slog.Info("shutting down decision-engine")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			slog.Error("graceful shutdown failed", "error", err)
		}
		slog.Info("decision-engine stopped")
	}
}
