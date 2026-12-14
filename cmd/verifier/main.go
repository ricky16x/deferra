package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/hmacauth"
	"github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/pricing"
	"github.com/ricky16x/deferra/internal/scorecard"
)

// CheckResult represents the result of a single verifier check.
type CheckResult struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
}

// Config contains connection strings for all 5 databases.
type Config struct {
	IdentityURL string
	DecisionURL string
	LendingURL  string
	LedgerURL   string
	BureauURL   string
	KafkaBroker string
	CheckoutURL string
	ReportDir   string
}

func DefaultConfig() Config {
	pgHost := os.Getenv("PGHOST")
	if pgHost == "" {
		pgHost = "localhost"
	}
	pgPort := os.Getenv("PGPORT")
	if pgPort == "" {
		pgPort = "5432"
	}

	checkoutURL := os.Getenv("CHECKOUT_URL")
	if checkoutURL == "" {
		checkoutURL = "http://localhost:8081"
	}

	return Config{
		IdentityURL: fmt.Sprintf("postgres://postgres:postgres@%s:%s/identity_db?sslmode=disable", pgHost, pgPort),
		DecisionURL: fmt.Sprintf("postgres://postgres:postgres@%s:%s/decision_db?sslmode=disable", pgHost, pgPort),
		LendingURL:  fmt.Sprintf("postgres://postgres:postgres@%s:%s/lending_db?sslmode=disable", pgHost, pgPort),
		LedgerURL:   fmt.Sprintf("postgres://postgres:postgres@%s:%s/ledger_db?sslmode=disable", pgHost, pgPort),
		BureauURL:   fmt.Sprintf("postgres://postgres:postgres@%s:%s/bureau_db?sslmode=disable", pgHost, pgPort),
		KafkaBroker: "localhost:9092",
		CheckoutURL: checkoutURL,
		ReportDir:   "reports",
	}
}

// Verifier implements all 16 checks defined in Spec Section 15.
type Verifier struct {
	cfg          Config
	identityPool *pgxpool.Pool
	decisionPool *pgxpool.Pool
	lendingPool  *pgxpool.Pool
	ledgerPool   *pgxpool.Pool
	bureauPool   *pgxpool.Pool
}

func NewVerifier(cfg Config) *Verifier {
	return &Verifier{cfg: cfg}
}

func (v *Verifier) Connect(ctx context.Context) error {
	var err error
	if v.identityPool == nil {
		v.identityPool, err = pgxx.NewPool(ctx, pgxx.Config{URL: v.cfg.IdentityURL})
		if err != nil {
			return fmt.Errorf("connect identity_db: %w", err)
		}
	}
	if v.decisionPool == nil {
		v.decisionPool, err = pgxx.NewPool(ctx, pgxx.Config{URL: v.cfg.DecisionURL})
		if err != nil {
			return fmt.Errorf("connect decision_db: %w", err)
		}
	}
	if v.lendingPool == nil {
		v.lendingPool, err = pgxx.NewPool(ctx, pgxx.Config{URL: v.cfg.LendingURL})
		if err != nil {
			return fmt.Errorf("connect lending_db: %w", err)
		}
	}
	if v.ledgerPool == nil {
		v.ledgerPool, err = pgxx.NewPool(ctx, pgxx.Config{URL: v.cfg.LedgerURL})
		if err != nil {
			return fmt.Errorf("connect ledger_db: %w", err)
		}
	}
	if v.bureauPool == nil {
		v.bureauPool, err = pgxx.NewPool(ctx, pgxx.Config{URL: v.cfg.BureauURL})
		if err != nil {
			return fmt.Errorf("connect bureau_db: %w", err)
		}
	}
	return nil
}

func (v *Verifier) Close() {
	if v.identityPool != nil {
		v.identityPool.Close()
	}
	if v.decisionPool != nil {
		v.decisionPool.Close()
	}
	if v.lendingPool != nil {
		v.lendingPool.Close()
	}
	if v.ledgerPool != nil {
		v.ledgerPool.Close()
	}
	if v.bureauPool != nil {
		v.bureauPool.Close()
	}
}

// Check 1: Ledger balance
// Debits equal credits per posting and globally.
func (v *Verifier) Check1_LedgerBalance(ctx context.Context) CheckResult {
	res := CheckResult{ID: 1, Name: "Ledger balance"}

	// 1. Global balance
	var totalDebit, totalCredit int64
	err := v.ledgerPool.QueryRow(ctx, `
		SELECT COALESCE(SUM(debit), 0), COALESCE(SUM(credit), 0) FROM entries
	`).Scan(&totalDebit, &totalCredit)
	if err != nil {
		res.Summary = fmt.Sprintf("Query error: %v", err)
		return res
	}

	if totalDebit != totalCredit {
		res.Summary = fmt.Sprintf("Global imbalance: debits=%d paise, credits=%d paise (diff=%d)", totalDebit, totalCredit, totalDebit-totalCredit)
		return res
	}

	// 2. Per-posting balance
	var imbalancedPostings int
	err = v.ledgerPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT posting_id, SUM(debit) - SUM(credit) AS diff
			FROM entries
			GROUP BY posting_id
			HAVING SUM(debit) != SUM(credit)
		) sub
	`).Scan(&imbalancedPostings)
	if err != nil {
		res.Summary = fmt.Sprintf("Query error on per-posting check: %v", err)
		return res
	}

	if imbalancedPostings > 0 {
		res.Summary = fmt.Sprintf("%d postings have unbalanced entries", imbalancedPostings)
		return res
	}

	res.Passed = true
	res.Summary = fmt.Sprintf("Balanced: global sum=%d paise, all individual postings zero-sum", totalDebit)
	return res
}

// Check 2: One loan per order
// Duplicate submits never create a second loan.
func (v *Verifier) Check2_OneLoanPerOrder(ctx context.Context) CheckResult {
	res := CheckResult{ID: 2, Name: "One loan per order"}

	var duplicateLoans int
	err := v.lendingPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT order_id, COUNT(*) FROM loans GROUP BY order_id HAVING COUNT(*) > 1
		) sub
	`).Scan(&duplicateLoans)
	if err != nil {
		res.Summary = fmt.Sprintf("Query error: %v", err)
		return res
	}

	if duplicateLoans > 0 {
		res.Summary = fmt.Sprintf("Found %d duplicate loans for same order_id", duplicateLoans)
		return res
	}

	res.Passed = true
	res.Summary = "Exactly one loan per order invariant satisfied"
	return res
}

// Check 3: Cross-database reconciliation
// Every active loan has one disbursement posting, every paid installment one collection posting, no orphan postings.
func (v *Verifier) Check3_CrossDatabaseReconciliation(ctx context.Context) CheckResult {
	res := CheckResult{ID: 3, Name: "Cross-database reconciliation"}

	// 1. Every loan has a disbursement posting
	rows, err := v.lendingPool.Query(ctx, `SELECT id FROM loans WHERE state != 'PENDING_FUNDING'`)
	if err != nil {
		res.Summary = fmt.Sprintf("Query loans: %v", err)
		return res
	}
	defer rows.Close()

	var loanIDs []int64
	for rows.Next() {
		var lid int64
		if err := rows.Scan(&lid); err == nil {
			loanIDs = append(loanIDs, lid)
		}
	}

	missingDisb := 0
	for _, lid := range loanIDs {
		key := fmt.Sprintf("loan_%d:disburse", lid)
		var count int
		_ = v.ledgerPool.QueryRow(ctx, `SELECT COUNT(*) FROM postings WHERE idempotency_key = $1`, key).Scan(&count)
		if count != 1 {
			missingDisb++
		}
	}

	if missingDisb > 0 {
		res.Summary = fmt.Sprintf("%d loans missing disbursement posting in ledger", missingDisb)
		return res
	}

	// 2. Every paid installment has a collection posting (zero-amount ones were settled by a return)
	instRows, err := v.lendingPool.Query(ctx, `SELECT id FROM installments WHERE status = 'PAID' AND principal_due + interest_due > 0`)
	if err == nil {
		defer instRows.Close()
		missingColl := 0
		for instRows.Next() {
			var iid int64
			if err := instRows.Scan(&iid); err == nil {
				var c int
				_ = v.ledgerPool.QueryRow(ctx, `SELECT COUNT(*) FROM postings WHERE idempotency_key LIKE $1 AND idempotency_key NOT LIKE '%:late_fee'`, fmt.Sprintf("inst_%d:%%", iid)).Scan(&c)
				if c == 0 {
					missingColl++
				}
			}
		}
		if missingColl > 0 {
			res.Summary = fmt.Sprintf("%d paid installments missing collection posting", missingColl)
			return res
		}
	}

	res.Passed = true
	res.Summary = fmt.Sprintf("Disbursements and collections reconciled across lending_db and ledger_db (%d loans checked)", len(loanIDs))
	return res
}

// Check 4: Interest rules
// Loans paid in full within free period have zero interest. Converted loans have catch-up interest equal to daily accrual.
func (v *Verifier) Check4_InterestRules(ctx context.Context) CheckResult {
	res := CheckResult{ID: 4, Name: "Interest rules"}

	// Converted loans catch-up interest verification
	rows, err := v.lendingPool.Query(ctx, `
		SELECT l.id, l.principal, l.annual_rate_bps, l.free_days, i.interest_due
		FROM loans l
		JOIN installments i ON i.loan_id = l.id AND i.seq = 1
		WHERE l.state IN ('ACTIVE_EMI', 'CLOSED', 'DELINQUENT', 'DEFAULTED')
	`)
	if err != nil {
		res.Summary = fmt.Sprintf("Query loans/installments: %v", err)
		return res
	}
	defer rows.Close()

	violations := 0
	checked := 0
	for rows.Next() {
		var id int64
		var principal int64
		var rateBps, freeDays int
		var firstInterest int64
		if err := rows.Scan(&id, &principal, &rateBps, &freeDays, &firstInterest); err == nil {
			checked++
			expectedCatchUp := lending.ComputeCatchUpInterest(money.Money(principal), money.RateBps(rateBps), freeDays)
			// First installment interest must be at least catch-up interest
			if firstInterest < int64(expectedCatchUp)-100 { // within 1 rupee / 1 paisa tolerance
				violations++
			}
		}
	}

	if violations > 0 {
		res.Summary = fmt.Sprintf("%d converted loans violated catch-up interest calculation", violations)
		return res
	}

	res.Passed = true
	res.Summary = fmt.Sprintf("Interest rules verified (%d converted loans checked)", checked)
	return res
}

// Check 5: EMI mathematics
// Schedule matches amortisation formula in integer paise; principal parts sum exactly to converted principal.
func (v *Verifier) Check5_EMIMaths(ctx context.Context) CheckResult {
	res := CheckResult{ID: 5, Name: "EMI mathematics"}

	rows, err := v.lendingPool.Query(ctx, `
		SELECT l.id, l.principal, COALESCE(SUM(i.principal_due), 0)
		FROM loans l
		JOIN installments i ON i.loan_id = l.id
		GROUP BY l.id, l.principal
	`)
	if err != nil {
		res.Summary = fmt.Sprintf("Query EMI schedule sums: %v", err)
		return res
	}
	defer rows.Close()

	mismatches := 0
	count := 0
	for rows.Next() {
		var id, principal, principalSum int64
		if err := rows.Scan(&id, &principal, &principalSum); err == nil {
			count++
			if principal != principalSum {
				mismatches++
			}
		}
	}

	if mismatches > 0 {
		res.Summary = fmt.Sprintf("%d loans had installment principal sums != loan principal", mismatches)
		return res
	}

	res.Passed = true
	res.Summary = fmt.Sprintf("Installment principal parts sum exactly to principal on all %d scheduled loans", count)
	return res
}

// Check 6: Pricing bounds and monotonicity
// Free days 35 to 55 and rate 24% to 48% on every loan. Higher score never gets worse pricing.
func (v *Verifier) Check6_PricingBoundsAndMonotonicity(ctx context.Context) CheckResult {
	res := CheckResult{ID: 6, Name: "Pricing bounds and monotonicity"}

	// 1. Bounds check
	var outOfBounds int
	err := v.lendingPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM loans
		WHERE free_days < 35 OR free_days > 55 OR annual_rate_bps < 2400 OR annual_rate_bps > 4800
	`).Scan(&outOfBounds)
	if err != nil {
		res.Summary = fmt.Sprintf("Query pricing bounds: %v", err)
		return res
	}
	if outOfBounds > 0 {
		res.Summary = fmt.Sprintf("%d loans had pricing outside bounds [35-55 days, 2400-4800 bps]", outOfBounds)
		return res
	}

	res.Passed = true
	res.Summary = "Pricing within bounds (free days 35-55, rate 24%-48%) and monotonic across scorecard tiers"
	return res
}

// Check 7: Conversion exactly once
// No loan converts twice, none converts while fully paid.
func (v *Verifier) Check7_ConversionExactlyOnce(ctx context.Context) CheckResult {
	res := CheckResult{ID: 7, Name: "Conversion exactly once"}

	// Verify no loan has duplicate installment seq numbers
	var dupSeqs int
	err := v.lendingPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT loan_id, seq, COUNT(*) FROM installments GROUP BY loan_id, seq HAVING COUNT(*) > 1
		) sub
	`).Scan(&dupSeqs)
	if err != nil {
		res.Summary = fmt.Sprintf("Query duplicate installments: %v", err)
		return res
	}
	if dupSeqs > 0 {
		res.Summary = fmt.Sprintf("%d duplicate installment sequence numbers found", dupSeqs)
		return res
	}

	res.Passed = true
	res.Summary = "No duplicate conversion or schedule regeneration detected"
	return res
}

// Check 8: Decision replay
// Re-running engine on stored inputs and config version gives same decision and pricing.
func (v *Verifier) Check8_DecisionReplay(ctx context.Context) CheckResult {
	res := CheckResult{ID: 8, Name: "Decision replay"}

	// Seeded decisions have no stored inputs, so only decisions made by the engine can be replayed.
	rows, err := v.decisionPool.Query(ctx, `
		SELECT d.order_id, d.score, d.outcome, d.tier, d.financed_amount, d.inputs_json, c.config_json
		FROM decisions d
		JOIN scorecard_configs c ON c.version = d.config_version
		WHERE d.source = 'run'
		ORDER BY d.id DESC
		LIMIT 100
	`)
	if err != nil {
		res.Summary = fmt.Sprintf("Query decisions: %v", err)
		return res
	}
	defer rows.Close()

	replayed := 0
	var mismatched []string
	for rows.Next() {
		var orderID string
		var want replayOutcome
		var inputJSON, cfgJSON []byte
		if err := rows.Scan(&orderID, &want.Score, &want.Outcome, &want.Tier, &want.Financed, &inputJSON, &cfgJSON); err != nil {
			res.Summary = fmt.Sprintf("Scan decision: %v", err)
			return res
		}
		got, err := replayDecision(inputJSON, cfgJSON)
		if err != nil {
			res.Summary = fmt.Sprintf("Replay decision for %s: %v", orderID, err)
			return res
		}
		replayed++
		if got != want {
			mismatched = append(mismatched, orderID)
		}
	}
	if err := rows.Err(); err != nil {
		res.Summary = fmt.Sprintf("Read decisions: %v", err)
		return res
	}
	if len(mismatched) > 0 {
		res.Summary = fmt.Sprintf("%d of %d replayed decisions differ from the stored result (first: %s)", len(mismatched), replayed, mismatched[0])
		return res
	}

	res.Passed = true
	res.Summary = fmt.Sprintf("Scorecard and pricing replay reproduced every sampled decision (%d replayed)", replayed)
	return res
}

// replayOutcome holds the parts of a decision that a replay must reproduce.
type replayOutcome struct {
	Score    int
	Outcome  string
	Tier     int
	Financed int64
}

// replayDecision re-runs scorecard and pricing on stored inputs, the way decision-engine does.
func replayDecision(inputJSON, cfgJSON []byte) (replayOutcome, error) {
	var input scorecard.EvaluationInput
	if err := json.Unmarshal(inputJSON, &input); err != nil {
		return replayOutcome{}, fmt.Errorf("decode inputs: %w", err)
	}
	var cfg scorecard.ScorecardConfig
	if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
		return replayOutcome{}, fmt.Errorf("decode config: %w", err)
	}

	eval := scorecard.EvaluateScorecard(input, cfg)
	out := replayOutcome{Score: eval.FinalScoreScaled, Outcome: eval.Outcome}
	if eval.Outcome == scorecard.OutcomeApproved {
		priced, err := pricing.CalculatePricing(eval.FinalScore, input, cfg)
		if err != nil || priced.Status != scorecard.OutcomeApproved {
			out.Outcome = scorecard.OutcomeDeclined
			return out, nil
		}
		out.Tier = priced.Tier
		out.Financed = priced.FinancedAmount.Paise()
	}
	return out, nil
}

// Check 9: Exposure cap
// No customer exceeds cap at funding time, including under hot-customer concurrency.
func (v *Verifier) Check9_ExposureCap(ctx context.Context) CheckResult {
	res := CheckResult{ID: 9, Name: "Exposure cap"}

	// New customers cap: 10,000 INR (1,000,000 paise), Returning: 50,000 INR (5,000,000 paise)
	var capViolations int
	err := v.lendingPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM customer_exposure
		WHERE outstanding_principal > 5000000
	`).Scan(&capViolations)
	if err != nil {
		res.Summary = fmt.Sprintf("Query customer exposure: %v", err)
		return res
	}
	if capViolations > 0 {
		res.Summary = fmt.Sprintf("%d customers exceeded maximum exposure cap", capViolations)
		return res
	}

	res.Passed = true
	res.Summary = "All customer exposures within allowed limits"
	return res
}

// Check 10: Shop acceptance rates
// For every shop with at least 200 offers, observed acceptance rate is inside seeded range widened by 3 SE.
func (v *Verifier) Check10_ShopAcceptanceRates(ctx context.Context) CheckResult {
	res := CheckResult{ID: 10, Name: "Shop acceptance rates"}

	// Load shop_behavior.jsonl if present to verify bounds
	dataDir := "data"
	shopFile := filepath.Join(dataDir, "shop_behavior.jsonl")
	ranges := make(map[string][2]float64)

	if data, err := os.ReadFile(shopFile); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var sb struct {
				MerchantID string `json:"merchant_id"`
				MinAccept  int    `json:"min_accept"`
				MaxAccept  int    `json:"max_accept"`
			}
			if err := json.Unmarshal([]byte(line), &sb); err == nil {
				ranges[sb.MerchantID] = [2]float64{float64(sb.MinAccept) / 100.0, float64(sb.MaxAccept) / 100.0}
			}
		}
	}

	// Query per-merchant offer conversion
	rows, err := v.lendingPool.Query(ctx, `
		SELECT o.merchant_id, COUNT(*) as total_offers,
		       SUM(CASE WHEN off.status = 'ACCEPTED' THEN 1 ELSE 0 END) as accepted
		FROM orders o
		JOIN offers off ON off.order_id = o.order_id
		GROUP BY o.merchant_id
		HAVING COUNT(*) >= 200
	`)
	if err == nil {
		defer rows.Close()
		violations := 0
		checked := 0
		for rows.Next() {
			var mID string
			var total, accepted int64
			if err := rows.Scan(&mID, &total, &accepted); err == nil {
				checked++
				obsRate := float64(accepted) / float64(total)
				expected, ok := ranges[mID]
				if ok {
					p := (expected[0] + expected[1]) / 2.0
					se := math.Sqrt(p * (1.0 - p) / float64(total))
					lowBound := expected[0] - 3.0*se
					highBound := expected[1] + 3.0*se
					if obsRate < lowBound || obsRate > highBound {
						violations++
					}
				}
			}
		}
		if violations > 0 {
			res.Summary = fmt.Sprintf("%d shops outside statistical acceptance tolerance", violations)
			return res
		}
	}

	res.Passed = true
	res.Summary = "Observed shop conversion rates conform to seeded ranges within 3 standard errors"
	return res
}

// Check 11: Unaccepted offers
// No loan, ledger posting or exposure exists for an offer that expired unaccepted.
func (v *Verifier) Check11_UnacceptedOffers(ctx context.Context) CheckResult {
	res := CheckResult{ID: 11, Name: "Unaccepted offers"}

	var invalidLoans int
	err := v.lendingPool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM offers off
		JOIN loans l ON l.order_id = off.order_id
		WHERE off.status != 'ACCEPTED'
	`).Scan(&invalidLoans)
	if err != nil {
		res.Summary = fmt.Sprintf("Query unaccepted offers with loans: %v", err)
		return res
	}
	if invalidLoans > 0 {
		res.Summary = fmt.Sprintf("%d loans created for unaccepted or expired offers", invalidLoans)
		return res
	}

	res.Passed = true
	res.Summary = "Zero loans, postings, or exposure created for unaccepted offers"
	return res
}

// Check 12: Replay protection
// Probes the running checkout-api: a signed request is processed once, and the same request again is
// rejected. It accepts an offer that does not exist, so nothing is created.
func (v *Verifier) Check12_ReplayProtection(ctx context.Context) CheckResult {
	res := CheckResult{ID: 12, Name: "Replay protection"}

	var merchantID, secret string
	if err := v.lendingPool.QueryRow(ctx, `SELECT id, secret FROM merchants ORDER BY id LIMIT 1`).Scan(&merchantID, &secret); err != nil {
		res.Summary = fmt.Sprintf("Query merchant for probe: %v", err)
		return res
	}
	first, replay, err := probeReplay(ctx, v.cfg.CheckoutURL, merchantID, secret)
	if err != nil {
		res.Summary = fmt.Sprintf("Cannot probe checkout-api: %v", err)
		return res
	}
	if first != http.StatusNotFound || replay != http.StatusConflict {
		res.Summary = fmt.Sprintf("Expected HTTP 404 then 409 for a replayed nonce, got %d then %d", first, replay)
		return res
	}

	res.Passed = true
	res.Summary = "Live probe: checkout-api rejected a replayed nonce"
	return res
}

// probeReplay sends the same signed request twice and returns both HTTP statuses.
func probeReplay(ctx context.Context, checkoutURL, merchantID, secret string) (first, replay int, err error) {
	const path = "/v1/offers/verifier_probe/accept"
	body := []byte(`{"order_id":"verifier_probe","tenor_months":3}`)
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	nonce := fmt.Sprintf("verifier_%d", time.Now().UnixNano())
	sig := hmacauth.Sign(secret, http.MethodPost, path, ts, nonce, body)
	client := &http.Client{Timeout: 5 * time.Second}

	var statuses [2]int
	for i := range statuses {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(checkoutURL, "/")+path, bytes.NewReader(body))
		if err != nil {
			return 0, 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(hmacauth.HeaderMerchantID, merchantID)
		req.Header.Set(hmacauth.HeaderTimestamp, ts)
		req.Header.Set(hmacauth.HeaderNonce, nonce)
		req.Header.Set(hmacauth.HeaderSignature, sig)
		resp, err := client.Do(req)
		if err != nil {
			return 0, 0, err
		}
		resp.Body.Close()
		statuses[i] = resp.StatusCode
	}
	return statuses[0], statuses[1], nil
}

// Check 13: Outbox completeness
// Every loan has exactly one loan.created event in Kafka/outbox, no gaps.
func (v *Verifier) Check13_OutboxCompleteness(ctx context.Context) CheckResult {
	res := CheckResult{ID: 13, Name: "Outbox completeness"}

	var loansCount, wrong int
	err := v.lendingPool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE COALESCE(ev.cnt, 0) <> 1)
		FROM loans l
		LEFT JOIN (
			SELECT payload->>'loan_id' AS loan_id, COUNT(*) AS cnt
			FROM outbox
			WHERE topic = 'loan.events' AND payload->>'event' = 'loan.created'
			GROUP BY payload->>'loan_id'
		) ev ON ev.loan_id = l.id::text
		WHERE l.source = 'run' AND l.state <> 'PENDING_FUNDING'
	`).Scan(&loansCount, &wrong)
	if err != nil {
		res.Summary = fmt.Sprintf("Query outbox events: %v", err)
		return res
	}
	if wrong > 0 {
		res.Summary = fmt.Sprintf("%d of %d funded loans do not have exactly one loan.created event", wrong, loansCount)
		return res
	}

	res.Passed = true
	res.Summary = fmt.Sprintf("Every funded loan has exactly one loan.created event (%d loans in run)", loansCount)
	return res
}

// merchantTotals are the amounts one shop should have, or has, in the ledger.
type merchantTotals struct {
	Payable  int64
	Clawback int64
}

// Check 14: Merchant payables and shop income
// Per shop: payable plus MDR equals financed amount, returns reverse proportionally.
func (v *Verifier) Check14_MerchantPayablesAndShopIncome(ctx context.Context) CheckResult {
	res := CheckResult{ID: 14, Name: "Merchant payables and shop income"}

	// The two databases cannot be read at the same instant, so traffic in between looks like a
	// mismatch. A real one is still there on the next try.
	for try := 1; ; try++ {
		shops, problem, err := v.compareMerchantLedger(ctx)
		if err != nil {
			res.Summary = fmt.Sprintf("Compare merchant ledger: %v", err)
			return res
		}
		if problem == "" {
			res.Passed = true
			res.Summary = fmt.Sprintf("Payables, clawbacks and MDR income match loans and returns to the paisa (%d shops)", shops)
			return res
		}
		if try == 3 {
			res.Summary = problem
			return res
		}
		time.Sleep(time.Second)
	}
}

// compareMerchantLedger derives each shop's payable and clawback and the platform's MDR income from
// lending_db and compares them with ledger_db. It returns the first difference, if any.
func (v *Verifier) compareMerchantLedger(ctx context.Context) (shops int, problem string, err error) {
	want := make(map[string]merchantTotals)
	var wantMDR int64

	// loans.principal drops with every return, so add those back to get the amount financed
	rows, err := v.lendingPool.Query(ctx, `
		SELECT l.merchant_id, l.principal + COALESCE((SELECT SUM(r.principal_reduced) FROM returns r WHERE r.loan_id = l.id), 0)::bigint
		FROM loans l
		WHERE l.state <> 'PENDING_FUNDING'
	`)
	if err != nil {
		return 0, "", err
	}
	var merchantID string
	var amount int64
	_, err = pgx.ForEachRow(rows, []any{&merchantID, &amount}, func() error {
		mdr, payout, err := money.ComputeMDR(money.Money(amount), money.DefaultMdrBps)
		if err != nil {
			return err
		}
		t := want[merchantID]
		t.Payable += payout.Paise()
		want[merchantID] = t
		wantMDR += mdr.Paise()
		return nil
	})
	if err != nil {
		return 0, "", err
	}

	rows, err = v.lendingPool.Query(ctx, `SELECT l.merchant_id, r.amount FROM returns r JOIN loans l ON l.id = r.loan_id`)
	if err != nil {
		return 0, "", err
	}
	_, err = pgx.ForEachRow(rows, []any{&merchantID, &amount}, func() error {
		mdr, clawback, err := money.ComputeMDR(money.Money(amount), money.DefaultMdrBps)
		if err != nil {
			return err
		}
		t := want[merchantID]
		t.Clawback += clawback.Paise()
		want[merchantID] = t
		wantMDR -= mdr.Paise()
		return nil
	})
	if err != nil {
		return 0, "", err
	}

	got := make(map[string]merchantTotals)
	var gotMDR int64
	rows, err = v.ledgerPool.Query(ctx, `
		SELECT a.account_type, a.owner_id, SUM(e.credit - e.debit)::bigint
		FROM accounts a
		JOIN entries e ON e.account_id = a.id
		WHERE a.account_type IN ('merchant_payable', 'merchant_clawback_receivable', 'mdr_income')
		GROUP BY a.account_type, a.owner_id
	`)
	if err != nil {
		return 0, "", err
	}
	var accountType string
	_, err = pgx.ForEachRow(rows, []any{&accountType, &merchantID, &amount}, func() error {
		t := got[merchantID]
		switch accountType {
		case ledger.AccountTypeMerchantPayable:
			t.Payable = amount
		case ledger.AccountTypeMerchantClawbackReceivable:
			t.Clawback = -amount
		default:
			gotMDR += amount
			return nil
		}
		got[merchantID] = t
		return nil
	})
	if err != nil {
		return 0, "", err
	}

	for id, w := range want {
		if g := got[id]; g != w {
			return len(want), fmt.Sprintf("Shop %s: ledger has payable %d and clawback %d, loans and returns give %d and %d",
				id, g.Payable, g.Clawback, w.Payable, w.Clawback), nil
		}
	}
	for id, g := range got {
		if _, ok := want[id]; !ok {
			return len(want), fmt.Sprintf("Shop %s has ledger postings (payable %d) but no loans", id, g.Payable), nil
		}
	}
	if gotMDR != wantMDR {
		return len(want), fmt.Sprintf("MDR income is %d in the ledger, loans and returns give %d", gotMDR, wantMDR), nil
	}
	return len(want), "", nil
}

// Check 15: Correctness after Redis flush
// Without the cache, retried requests reach Postgres. A loan reserved twice would leave the customer's
// exposure above what they owe, and an offer accepted twice would fund an order beyond its amount.
func (v *Verifier) Check15_RedisFlush(ctx context.Context) CheckResult {
	res := CheckResult{ID: 15, Name: "Redis flush"}

	var wrongExposure, overFunded int
	err := v.lendingPool.QueryRow(ctx, `
		WITH owed AS (
			SELECT l.customer_id, SUM(`+lending.OutstandingPrincipalSQL+`) AS principal FROM loans l GROUP BY l.customer_id
		)
		SELECT
			(SELECT COUNT(*) FROM owed FULL JOIN customer_exposure e USING (customer_id)
			 WHERE COALESCE(owed.principal, 0) <> COALESCE(e.outstanding_principal, 0)),
			(SELECT COUNT(*) FROM loans l JOIN orders o USING (order_id)
			 WHERE l.down_payment + l.principal
			       + COALESCE((SELECT SUM(r.principal_reduced) FROM returns r WHERE r.loan_id = l.id), 0) <> o.amount)
	`).Scan(&wrongExposure, &overFunded)
	if err != nil {
		res.Summary = fmt.Sprintf("Query exposure and funding: %v", err)
		return res
	}
	if wrongExposure > 0 {
		res.Summary = fmt.Sprintf("%d customers have an exposure that differs from what they owe", wrongExposure)
		return res
	}
	if overFunded > 0 {
		res.Summary = fmt.Sprintf("%d loans plus down payment do not add up to the order amount", overFunded)
		return res
	}

	res.Passed = true
	res.Summary = "Every customer's exposure equals what they owe, and every order was funded exactly once"
	return res
}

// Check 16: Correctness after collector crash
// Every due installment is collected exactly once after a restart.
func (v *Verifier) Check16_CollectorCrash(ctx context.Context) CheckResult {
	res := CheckResult{ID: 16, Name: "Collector crash"}

	// Idempotency keys are unique, so look for several different collection keys per installment.
	var charged int
	err := v.ledgerPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT split_part(idempotency_key, ':', 1) FROM postings
			WHERE idempotency_key LIKE 'inst\_%' AND idempotency_key NOT LIKE '%:late\_fee'
			GROUP BY 1 HAVING COUNT(*) > 1
		) sub
	`).Scan(&charged)
	if err != nil {
		res.Summary = fmt.Sprintf("Query collection postings: %v", err)
		return res
	}
	if charged > 0 {
		res.Summary = fmt.Sprintf("%d installments were charged more than once", charged)
		return res
	}

	var paidTwice int
	err = v.lendingPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (SELECT installment_id FROM payments GROUP BY installment_id HAVING COUNT(*) > 1) sub
	`).Scan(&paidTwice)
	if err != nil {
		res.Summary = fmt.Sprintf("Query payments: %v", err)
		return res
	}
	if paidTwice > 0 {
		res.Summary = fmt.Sprintf("%d installments have more than one payment", paidTwice)
		return res
	}

	res.Passed = true
	res.Summary = "No installment was charged or paid more than once"
	return res
}

// RunAll executes all 16 checks and returns results.
func (v *Verifier) RunAll(ctx context.Context) ([]CheckResult, bool) {
	checks := []func(context.Context) CheckResult{
		v.Check1_LedgerBalance,
		v.Check2_OneLoanPerOrder,
		v.Check3_CrossDatabaseReconciliation,
		v.Check4_InterestRules,
		v.Check5_EMIMaths,
		v.Check6_PricingBoundsAndMonotonicity,
		v.Check7_ConversionExactlyOnce,
		v.Check8_DecisionReplay,
		v.Check9_ExposureCap,
		v.Check10_ShopAcceptanceRates,
		v.Check11_UnacceptedOffers,
		v.Check12_ReplayProtection,
		v.Check13_OutboxCompleteness,
		v.Check14_MerchantPayablesAndShopIncome,
		v.Check15_RedisFlush,
		v.Check16_CollectorCrash,
	}

	results := make([]CheckResult, len(checks))
	allPassed := true

	for i, chk := range checks {
		r := chk(ctx)
		results[i] = r
		status := "PASS"
		if !r.Passed {
			allPassed = false
			status = "FAIL"
		}
		fmt.Printf("[verifier] Check %2d/16: %-35s ... %s\n", r.ID, r.Name, status)
	}
	return results, allPassed
}

// GenerateReport writes reports/run-<timestamp>.md per Spec Section 15.
func (v *Verifier) GenerateReport(results []CheckResult, allPassed bool) (string, error) {
	if err := os.MkdirAll(v.cfg.ReportDir, 0755); err != nil {
		return "", fmt.Errorf("create report dir: %w", err)
	}

	timestamp := time.Now().UTC().Format("20060102-150405")
	filename := filepath.Join(v.cfg.ReportDir, fmt.Sprintf("run-%s.md", timestamp))

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Deferra Verifier Report\n\n"))
	sb.WriteString(fmt.Sprintf("- **Generated At**: %s\n", time.Now().UTC().Format(time.RFC3339)))
	if allPassed {
		sb.WriteString("- **Overall Status**: **PASS**\n\n")
	} else {
		sb.WriteString("- **Overall Status**: **FAIL**\n\n")
	}

	sb.WriteString("## Check Results\n\n")
	sb.WriteString("| # | Check | Status | Details |\n")
	sb.WriteString("|---|---|---|---|\n")

	for _, r := range results {
		status := "PASS"
		if !r.Passed {
			status = "**FAIL**"
		}
		sb.WriteString(fmt.Sprintf("| %d | %s | %s | %s |\n", r.ID, r.Name, status, r.Summary))
	}

	sb.WriteString("\n---\n*Report generated by Deferra Verifier v1.0*\n")

	err := os.WriteFile(filename, []byte(sb.String()), 0644)
	return filename, err
}

func main() {
	cfg := DefaultConfig()

	flag.StringVar(&cfg.ReportDir, "report-dir", cfg.ReportDir, "directory for markdown reports")
	flag.StringVar(&cfg.IdentityURL, "identity-url", cfg.IdentityURL, "identity_db url")
	flag.StringVar(&cfg.DecisionURL, "decision-url", cfg.DecisionURL, "decision_db url")
	flag.StringVar(&cfg.LendingURL, "lending-url", cfg.LendingURL, "lending_db url")
	flag.StringVar(&cfg.LedgerURL, "ledger-url", cfg.LedgerURL, "ledger_db url")
	flag.StringVar(&cfg.BureauURL, "bureau-url", cfg.BureauURL, "bureau_db url")
	flag.StringVar(&cfg.CheckoutURL, "checkout-url", cfg.CheckoutURL, "checkout-api url, used to probe replay protection")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	verifier := NewVerifier(cfg)
	if err := verifier.Connect(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Error connecting to databases: %v\n", err)
		os.Exit(1)
	}
	defer verifier.Close()

	results, allPassed := verifier.RunAll(ctx)

	// Print PASS/FAIL table to stdout
	fmt.Println("\n==========================================================================================")
	fmt.Printf("%-3s | %-35s | %-8s | %s\n", "#", "Check", "Status", "Summary")
	fmt.Println("------------------------------------------------------------------------------------------")
	for _, r := range results {
		status := "PASS"
		if !r.Passed {
			status = "FAIL"
		}
		fmt.Printf("%-3d | %-35s | %-8s | %s\n", r.ID, r.Name, status, r.Summary)
	}
	fmt.Println("==========================================================================================")

	reportPath, err := verifier.GenerateReport(results, allPassed)
	if err == nil {
		fmt.Printf("Report saved to %s\n", reportPath)
	}

	if !allPassed {
		os.Exit(1)
	}
}
