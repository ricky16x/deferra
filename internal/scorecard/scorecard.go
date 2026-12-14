package scorecard

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/money"
)

// Outcome values for decision results.
const (
	OutcomeApproved      = "APPROVED"
	OutcomeDeclined      = "DECLINED"
	OutcomeNeedsMoreInfo = "NEEDS_MORE_INFO"
)

// Knockout reason codes per Spec Section 7.1.
const (
	KnockoutUnder18                 = "KNOCKOUT_UNDER_18"
	KnockoutInvalidPAN              = "KNOCKOUT_INVALID_PAN"
	KnockoutMissingConsent          = "KNOCKOUT_MISSING_CONSENT"
	KnockoutActiveDefaultOrWriteOff = "ACTIVE_DEFAULT_ON_BUREAU"
	KnockoutExposureCapExceeded     = "EXPOSURE_CAP_EXCEEDED"
	KnockoutVelocityBreachPAN       = "VELOCITY_BREACH_PAN"
	KnockoutVelocityBreachMobile    = "VELOCITY_BREACH_MOBILE"
	KnockoutBureauUnavailable       = "BUREAU_UNAVAILABLE"
)

// Rule explanation codes per Spec Section 7.2.
const (
	ReasonBureauScoreStrong     = "BUREAU_SCORE_STRONG"
	ReasonOnTimeHistory         = "ON_TIME_HISTORY"
	ReasonLowUtilisation        = "LOW_UTILISATION"
	ReasonHighAffordability     = "HIGH_AFFORDABILITY"
	ReasonBureauScoreFair       = "BUREAU_SCORE_FAIR"
	ReasonHighUtilisation       = "HIGH_UTILISATION"
	ReasonHighEnquiries         = "HIGH_ENQUIRIES"
	ReasonRecentDelinquency     = "RECENT_DELINQUENCY"
	ReasonScoreBelowThreshold   = "SCORE_BELOW_THRESHOLD"
	ReasonCombinationCapApplied = "COMBINATION_RISK_CAP"
	ReasonAffordabilityExceeded = "AFFORDABILITY_EXCEEDED"
)

// CustomerHistory contains our repayment and loan track record with the customer.
type CustomerHistory struct {
	IsNewCustomer          bool        `json:"is_new_customer"`
	LoansCompleted         int         `json:"loans_completed"`
	InstallmentsDue        int         `json:"installments_due"`
	InstallmentsPaidOnTime int         `json:"installments_paid_on_time"`
	LatePaymentsLast3m     int         `json:"late_payments_last_3m"`
	LatePayments4To12m     int         `json:"late_payments_4_to_12m"`
	LatePaymentsOlder      int         `json:"late_payments_older"`
	CurrentExposure        money.Money `json:"current_exposure"`
	LargestPastOrder       money.Money `json:"largest_past_order"`
}

// MerchantSignals contains merchant-provided trust and return metrics.
type MerchantSignals struct {
	MerchantRating        float64     `json:"merchant_rating"`
	CustomerOrders90d     int         `json:"customer_orders_90d"`
	CustomerReturns90d    int         `json:"customer_returns_90d"`
	HistoricalOrderVolume money.Money `json:"historical_order_volume"`
}

// IncomeBlock represents customer-declared or stored employment details.
type IncomeBlock struct {
	MonthlyIncome  money.Money `json:"monthly_income"`
	EmploymentType string      `json:"employment_type"` // salaried, self_employed
	DateOfBirth    string      `json:"date_of_birth,omitempty"`
}

// VelocityCounters tracks recent application frequency for fraud/velocity limits.
type VelocityCounters struct {
	ApplicationsPAN24h   int `json:"applications_pan_24h"`
	ApplicationsMobile1h int `json:"applications_mobile_1h"`
}

// ConsentBlock verifies customer consent.
type ConsentBlock struct {
	Given       bool   `json:"given"`
	Purpose     string `json:"purpose"`
	TextVersion string `json:"text_version"`
	Timestamp   int64  `json:"ts"`
}

// EvaluationInput is the complete, deterministic input for the decision engine.
// All timestamps and context are passed in; no I/O, no time.Now(), no randomness.
type EvaluationInput struct {
	OrderID           string               `json:"order_id"`
	CustomerID        string               `json:"customer_id"`
	OrderAmount       money.Money          `json:"order_amount"`
	Mobile            string               `json:"mobile"`
	PAN               string               `json:"pan"`
	DateOfBirth       time.Time            `json:"date_of_birth"`
	Consent           ConsentBlock         `json:"consent"`
	Income            *IncomeBlock         `json:"income,omitempty"`
	BureauReport      *bureau.BureauReport `json:"bureau_report,omitempty"`
	BureauUnavailable bool                 `json:"bureau_unavailable,omitempty"`
	History           CustomerHistory      `json:"history"`
	Signals           MerchantSignals      `json:"signals"`
	Velocity          VelocityCounters     `json:"velocity"`
	AsOf              time.Time            `json:"as_of"`
}

// RedactedPAN replaces a valid PAN in stored inputs. It passes the format check, the only use the
// scorecard makes of the PAN, so that replaying a stored decision still gives the same result.
const RedactedPAN = "XXXXX0000X"

// Redacted returns a copy of the input that is safe to store: without the customer's PAN.
func (in EvaluationInput) Redacted() EvaluationInput {
	if bureau.ValidatePAN(in.PAN) {
		in.PAN = RedactedPAN
	} else {
		in.PAN = "INVALID"
	}
	return in
}

// RuleResult represents the evaluation of one of the 15 scorecard rules.
type RuleResult struct {
	RuleID     int     `json:"rule_id"`
	RuleName   string  `json:"rule_name"`
	Weight     int     `json:"weight"`
	Rating     int     `json:"rating"` // 1 to 5
	Applicable bool    `json:"applicable"`
	Evidence   float64 `json:"evidence"` // 0.0 to 1.0
	Reason     string  `json:"reason"`
}

// ScorecardConfig version 1 starting configuration per Spec Section 7.2.
type ScorecardConfig struct {
	Version              int         `json:"version"`
	PrimeThresholdBps    int         `json:"prime_threshold_bps"`
	ExposureCapNew       money.Money `json:"exposure_cap_new"`
	ExposureCapReturning money.Money `json:"exposure_cap_returning"`
}

// DefaultConfigV1 returns version 1 of the scorecard configuration.
func DefaultConfigV1() ScorecardConfig {
	return ScorecardConfig{
		Version:              1,
		ExposureCapNew:       money.FromPaise(1000000), // Rs 10,000
		ExposureCapReturning: money.FromPaise(5000000), // Rs 50,000
	}
}

// EvaluationResult contains the full scorecard decision, final score, knockouts, and rule explanations.
type EvaluationResult struct {
	ConfigVersion     int          `json:"config_version"`
	Outcome           string       `json:"outcome"` // APPROVED, DECLINED, NEEDS_MORE_INFO
	KnockoutReason    string       `json:"knockout_reason,omitempty"`
	FinalScore        float64      `json:"final_score"`        // 1.0 to 5.0
	FinalScoreScaled  int          `json:"final_score_scaled"` // Score * 100 (e.g. 4.45 -> 445)
	CombinationCapped bool         `json:"combination_capped"`
	ThinFile          bool         `json:"thin_file"`
	TopReasons        []string     `json:"top_reasons"`
	RuleResults       []RuleResult `json:"rule_results"`
}

// EvaluateScorecard performs deterministic, pure Go evaluation of knockouts and the 15 scorecard rules.
func EvaluateScorecard(input EvaluationInput, cfg ScorecardConfig) EvaluationResult {
	res := EvaluationResult{
		ConfigVersion: cfg.Version,
		RuleResults:   make([]RuleResult, 0, 15),
	}

	// ============================================================
	// 1. Knockouts (Spec Section 7.1)
	// ============================================================

	// 1a. Missing consent
	if !input.Consent.Given || strings.TrimSpace(input.Consent.Purpose) == "" {
		res.Outcome = OutcomeDeclined
		res.KnockoutReason = KnockoutMissingConsent
		res.TopReasons = []string{KnockoutMissingConsent}
		return res
	}

	// 1b. Invalid PAN format
	if !bureau.ValidatePAN(input.PAN) {
		res.Outcome = OutcomeDeclined
		res.KnockoutReason = KnockoutInvalidPAN
		res.TopReasons = []string{KnockoutInvalidPAN}
		return res
	}

	// 1c. Under 18
	if !input.DateOfBirth.IsZero() {
		ageYears := input.AsOf.Year() - input.DateOfBirth.Year()
		if input.AsOf.Month() < input.DateOfBirth.Month() ||
			(input.AsOf.Month() == input.DateOfBirth.Month() && input.AsOf.Day() < input.DateOfBirth.Day()) {
			ageYears--
		}
		if ageYears < 18 {
			res.Outcome = OutcomeDeclined
			res.KnockoutReason = KnockoutUnder18
			res.TopReasons = []string{KnockoutUnder18}
			return res
		}
	}

	// 1d. Bureau unavailable after retry (never approve blind)
	if input.BureauUnavailable {
		res.Outcome = OutcomeDeclined
		res.KnockoutReason = KnockoutBureauUnavailable
		res.TopReasons = []string{KnockoutBureauUnavailable}
		return res
	}

	// 1e. Active default or write-off on bureau
	if input.BureauReport != nil {
		if input.BureauReport.Summary.HasActiveDefault || input.BureauReport.Summary.HasWriteOff {
			res.Outcome = OutcomeDeclined
			res.KnockoutReason = KnockoutActiveDefaultOrWriteOff
			res.TopReasons = []string{KnockoutActiveDefaultOrWriteOff}
			return res
		}
	}

	// 1f. Exposure cap exceeded
	exposureCap := cfg.ExposureCapReturning
	if input.History.IsNewCustomer {
		exposureCap = cfg.ExposureCapNew
	}
	if input.History.CurrentExposure+input.OrderAmount > exposureCap {
		res.Outcome = OutcomeDeclined
		res.KnockoutReason = KnockoutExposureCapExceeded
		res.TopReasons = []string{KnockoutExposureCapExceeded}
		return res
	}

	// 1g. Velocity breach: >3 apps per PAN in 24h or >10 apps per mobile in 1h
	if input.Velocity.ApplicationsPAN24h > 3 {
		res.Outcome = OutcomeDeclined
		res.KnockoutReason = KnockoutVelocityBreachPAN
		res.TopReasons = []string{KnockoutVelocityBreachPAN}
		return res
	}
	if input.Velocity.ApplicationsMobile1h > 10 {
		res.Outcome = OutcomeDeclined
		res.KnockoutReason = KnockoutVelocityBreachMobile
		res.TopReasons = []string{KnockoutVelocityBreachMobile}
		return res
	}

	// ============================================================
	// 2. Thin File Check & Needs More Info flow (Spec Section 2.1 & 7.3)
	// ============================================================
	hasBureau := input.BureauReport != nil && input.BureauReport.Archetype != bureau.ArchetypeNoRecord
	isThinFile := !hasBureau || input.BureauReport.Archetype == bureau.ArchetypeThinFile
	res.ThinFile = isThinFile

	// New customer with no stored income needs income block
	if isThinFile && input.History.IsNewCustomer && (input.Income == nil || input.Income.MonthlyIncome <= 0) {
		res.Outcome = OutcomeNeedsMoreInfo
		res.TopReasons = []string{"NEEDS_INCOME_BLOCK"}
		return res
	}

	// ============================================================
	// 3. The 15 Rules Evaluation (Spec Section 7.2)
	// ============================================================

	var weightedScoreSum float64
	var effectiveWeightSum float64

	// Helper to add rule
	evalRule := func(r RuleResult) {
		res.RuleResults = append(res.RuleResults, r)
		if r.Applicable && r.Evidence > 0 {
			effectiveWeight := float64(r.Weight) * r.Evidence
			weightedScoreSum += float64(r.Rating) * effectiveWeight
			effectiveWeightSum += effectiveWeight
		}
	}

	// --- Rule 1: Bureau Score (Weight 14) ---
	// Bands: <600 (1) / 600-649 (2) / 650-699 (3) / 700-749 (4) / 750+ (5)
	r1 := RuleResult{RuleID: 1, RuleName: "bureau_score", Weight: 14, Applicable: true, Evidence: 1.0}
	if !hasBureau {
		r1.Rating = 3
		r1.Evidence = 0.0 // neutral rating, 0 evidence for thin file per Section 7.3
		r1.Reason = "no bureau score"
	} else {
		score := input.BureauReport.Score
		switch {
		case score < 600:
			r1.Rating = 1
		case score <= 649:
			r1.Rating = 2
		case score <= 699:
			r1.Rating = 3
		case score <= 749:
			r1.Rating = 4
		default:
			r1.Rating = 5
		}
		r1.Reason = fmt.Sprintf("bureau score %d", score)
	}
	evalRule(r1)

	// --- Rule 2: Worst days past due, last 12 months (Weight 12) ---
	// Bands: 90+ (1) / 60-89 (2) / 30-59 (3) / 1-29 (4) / 0 (5)
	r2 := RuleResult{RuleID: 2, RuleName: "worst_dpd_12m", Weight: 12, Applicable: true, Evidence: 1.0}
	if !hasBureau {
		r2.Rating = 3
		r2.Evidence = 0.0
		r2.Reason = "no bureau history"
	} else {
		dpd := input.BureauReport.Summary.WorstDPD12m
		switch {
		case dpd >= 90:
			r2.Rating = 1
		case dpd >= 60:
			r2.Rating = 2
		case dpd >= 30:
			r2.Rating = 3
		case dpd >= 1:
			r2.Rating = 4
		default:
			r2.Rating = 5
		}
		r2.Reason = fmt.Sprintf("worst DPD 12m: %d", dpd)
	}
	evalRule(r2)

	// --- Rule 3: Missed payments, last 24 months (Weight 6) ---
	// Bands: 5+ (1) / 3-4 (2) / 2 (3) / 1 (4) / 0 (5)
	r3 := RuleResult{RuleID: 3, RuleName: "missed_payments_24m", Weight: 6, Applicable: true, Evidence: 1.0}
	if !hasBureau {
		r3.Rating = 3
		r3.Evidence = 0.0
		r3.Reason = "no bureau history"
	} else {
		missed := input.BureauReport.Summary.MissedPayments24m
		switch {
		case missed >= 5:
			r3.Rating = 1
		case missed >= 3:
			r3.Rating = 2
		case missed == 2:
			r3.Rating = 3
		case missed == 1:
			r3.Rating = 4
		default:
			r3.Rating = 5
		}
		r3.Reason = fmt.Sprintf("missed payments: %d", missed)
	}
	evalRule(r3)

	// --- Rule 4: Enquiries, last 90 days (Weight 6) ---
	// Bands: 6+ (1) / 4-5 (2) / 3 (3) / 2 (4) / 0-1 (5)
	r4 := RuleResult{RuleID: 4, RuleName: "enquiries_90d", Weight: 6, Applicable: true, Evidence: 1.0}
	enqCount := 0
	if hasBureau {
		enqCount = input.BureauReport.Summary.Enquiries90d
	}
	switch {
	case enqCount >= 6:
		r4.Rating = 1
	case enqCount >= 4:
		r4.Rating = 2
	case enqCount == 3:
		r4.Rating = 3
	case enqCount == 2:
		r4.Rating = 4
	default:
		r4.Rating = 5
	}
	r4.Reason = fmt.Sprintf("enquiries 90d: %d", enqCount)
	evalRule(r4)

	// --- Rule 5: Credit utilisation (Weight 5) ---
	// Bands: >90% (1) / 70-90% (2) / 50-69% (3) / 30-49% (4) / <30% (5)
	// Trend: rising >20 pts over 3m lowers rating by 1; falling >20 pts raises by 1 (stay within 1..5)
	r5 := RuleResult{RuleID: 5, RuleName: "credit_utilisation", Weight: 5, Applicable: true, Evidence: 1.0}
	utilBps := 0
	if !hasBureau {
		r5.Rating = 3
		r5.Evidence = 0.0
		r5.Reason = "no bureau utilisation"
	} else {
		utilBps = input.BureauReport.Summary.CreditUtilisationBps
		switch {
		case utilBps > 9000:
			r5.Rating = 1
		case utilBps >= 7000:
			r5.Rating = 2
		case utilBps >= 5000:
			r5.Rating = 3
		case utilBps >= 3000:
			r5.Rating = 4
		default:
			r5.Rating = 5
		}
		r5.Reason = fmt.Sprintf("utilisation: %d bps", utilBps)
	}
	evalRule(r5)

	// --- Rule 6: Credit history length (Weight 3) ---
	// Bands: <6m (1) / 6-11m (2) / 1-2y (3) / 2-5y (4) / >5y (5)
	r6 := RuleResult{RuleID: 6, RuleName: "credit_history_length", Weight: 3, Applicable: true, Evidence: 1.0}
	historyMonths := 0
	if !hasBureau {
		r6.Rating = 1
		r6.Reason = "no credit history"
	} else {
		historyMonths = input.BureauReport.Summary.CreditHistoryMonths
		switch {
		case historyMonths < 6:
			r6.Rating = 1
		case historyMonths < 12:
			r6.Rating = 2
		case historyMonths < 24:
			r6.Rating = 3
		case historyMonths < 60:
			r6.Rating = 4
		default:
			r6.Rating = 5
		}
		r6.Reason = fmt.Sprintf("history: %d months", historyMonths)
	}
	evalRule(r6)

	// --- Rule 7: (Existing EMIs + this EMI) / monthly income (Weight 12) ---
	// Bands: >60% (1) / 50-60% (2) / 40-49% (3) / 20-39% (4) / <20% (5)
	r7 := RuleResult{RuleID: 7, RuleName: "emi_to_income", Weight: 12}
	if input.Income != nil && input.Income.MonthlyIncome > 0 {
		r7.Applicable = true
		r7.Evidence = 1.0

		// Estimate this EMI at 6m tenor, 30% rate as baseline for rule 7
		estEMI, _ := money.ComputeEMI(input.OrderAmount, 3000, 6)
		existingEMI := money.Money(0)
		if hasBureau {
			existingEMI = input.BureauReport.Summary.TotalMonthlyEMI
		}
		totalEMI := existingEMI + estEMI
		emiRatioBps, _ := money.RoundDiv(int64(totalEMI)*int64(money.BpsBase), int64(input.Income.MonthlyIncome))

		switch {
		case emiRatioBps > 6000:
			r7.Rating = 1
		case emiRatioBps >= 5000:
			r7.Rating = 2
		case emiRatioBps >= 4000:
			r7.Rating = 3
		case emiRatioBps >= 2000:
			r7.Rating = 4
		default:
			r7.Rating = 5
		}
		r7.Reason = fmt.Sprintf("emi-to-income: %d bps", emiRatioBps)
	} else {
		r7.Applicable = false
		r7.Rating = 3
		r7.Reason = "income not provided"
	}
	evalRule(r7)

	// --- Rule 8: Active loans (Weight 3) ---
	// Bands: 5+ (1) / 4 (2) / 3 (3) / 2 (4) / 0-1 (5)
	r8 := RuleResult{RuleID: 8, RuleName: "active_loans", Weight: 3, Applicable: true, Evidence: 1.0}
	activeLoans := 0
	if hasBureau {
		activeLoans = input.BureauReport.Summary.ActiveLoans
	}
	switch {
	case activeLoans >= 5:
		r8.Rating = 1
	case activeLoans == 4:
		r8.Rating = 2
	case activeLoans == 3:
		r8.Rating = 3
	case activeLoans == 2:
		r8.Rating = 4
	default:
		r8.Rating = 5
	}
	r8.Reason = fmt.Sprintf("active loans: %d", activeLoans)
	evalRule(r8)

	// --- Rules 9 to 11: History with us ---
	// Evidence: min(1, installments_due / 12) per Spec Section 7.3
	histEvidence := math.Min(1.0, float64(input.History.InstallmentsDue)/12.0)
	hasHistory := !input.History.IsNewCustomer && input.History.InstallmentsDue > 0

	// --- Rule 9: On-time rate with us (Weight 12) ---
	// Bands: <70% (1) / 70-79 (2) / 80-89 (3) / 90-99 (4) / 100% (5)
	r9 := RuleResult{RuleID: 9, RuleName: "on_time_rate_with_us", Weight: 12}
	if hasHistory {
		r9.Applicable = true
		r9.Evidence = histEvidence
		onTimePct := float64(input.History.InstallmentsPaidOnTime) / float64(input.History.InstallmentsDue)
		switch {
		case onTimePct < 0.70:
			r9.Rating = 1
		case onTimePct < 0.80:
			r9.Rating = 2
		case onTimePct < 0.90:
			r9.Rating = 3
		case onTimePct < 1.00:
			r9.Rating = 4
		default:
			r9.Rating = 5
		}
		r9.Reason = fmt.Sprintf("on-time rate: %.0f%%", onTimePct*100)
	} else {
		r9.Applicable = false
		r9.Rating = 3
		r9.Reason = "no loan history with us"
	}
	evalRule(r9)

	// --- Rule 10: Late payments with us, last 6 months (Weight 6) ---
	// Bands: 3+ (1) / 2 (2) / 1 (3) / (unused) (4) / 0 (5)
	// Decay: late in last 3m weigh 1.0, months 4-12 weigh 0.6, older weigh 0.3
	r10 := RuleResult{RuleID: 10, RuleName: "late_payments_with_us", Weight: 6}
	if hasHistory {
		r10.Applicable = true
		r10.Evidence = histEvidence
		effectiveLate := float64(input.History.LatePaymentsLast3m)*1.0 + float64(input.History.LatePayments4To12m)*0.6 + float64(input.History.LatePaymentsOlder)*0.3
		switch {
		case effectiveLate >= 3.0:
			r10.Rating = 1
		case effectiveLate >= 2.0:
			r10.Rating = 2
		case effectiveLate >= 0.5:
			r10.Rating = 3
		default:
			r10.Rating = 5
		}
		r10.Reason = fmt.Sprintf("effective late: %.1f", effectiveLate)
	} else {
		r10.Applicable = false
		r10.Rating = 3
		r10.Reason = "no loan history with us"
	}
	evalRule(r10)

	// --- Rule 11: Loans completed with us (Weight 3) ---
	// Bands: 0 (1) / 1 (2) / (unused) (3) / 2-4 (4) / 5+ (5)
	r11 := RuleResult{RuleID: 11, RuleName: "loans_completed_with_us", Weight: 3}
	if hasHistory {
		r11.Applicable = true
		r11.Evidence = histEvidence
		completed := input.History.LoansCompleted
		switch {
		case completed == 0:
			r11.Rating = 1
		case completed == 1:
			r11.Rating = 2
		case completed >= 5:
			r11.Rating = 5
		default:
			r11.Rating = 4
		}
		r11.Reason = fmt.Sprintf("loans completed: %d", completed)
	} else {
		r11.Applicable = false
		r11.Rating = 3
		r11.Reason = "no loan history with us"
	}
	evalRule(r11)

	// --- Rule 12: Merchant rating (Weight 3) ---
	// Bands: <2 (1) / 2-2.99 (2) / 3-3.99 (3) / 4-4.49 (4) / 4.5+ (5)
	r12 := RuleResult{RuleID: 12, RuleName: "merchant_rating", Weight: 3, Applicable: true, Evidence: 1.0}
	mRating := input.Signals.MerchantRating
	switch {
	case mRating < 2.0:
		r12.Rating = 1
	case mRating < 3.0:
		r12.Rating = 2
	case mRating < 4.0:
		r12.Rating = 3
	case mRating < 4.5:
		r12.Rating = 4
	default:
		r12.Rating = 5
	}
	r12.Reason = fmt.Sprintf("merchant rating: %.2f", mRating)
	evalRule(r12)

	// --- Rule 13: Customer's return rate at this merchant (90 days) (Weight 3) ---
	// Bands: >40% (1) / 25-40 (2) / 15-24 (3) / 5-14 (4) / <5 (5)
	// Evidence: min(1, orders_90d / 5). Needs at least 3 orders (inapplicable otherwise)
	r13 := RuleResult{RuleID: 13, RuleName: "customer_return_rate", Weight: 3}
	if input.Signals.CustomerOrders90d >= 3 {
		r13.Applicable = true
		r13.Evidence = math.Min(1.0, float64(input.Signals.CustomerOrders90d)/5.0)
		returnPct := float64(input.Signals.CustomerReturns90d) / float64(input.Signals.CustomerOrders90d)
		switch {
		case returnPct > 0.40:
			r13.Rating = 1
		case returnPct >= 0.25:
			r13.Rating = 2
		case returnPct >= 0.15:
			r13.Rating = 3
		case returnPct >= 0.05:
			r13.Rating = 4
		default:
			r13.Rating = 5
		}
		r13.Reason = fmt.Sprintf("return rate: %.1f%%", returnPct*100)
	} else {
		r13.Applicable = false
		r13.Rating = 3
		r13.Reason = "less than 3 orders at merchant"
	}
	evalRule(r13)

	// --- Rule 14: Order amount vs monthly income (Weight 9) ---
	// Bands: >100% (1) / 60-100 (2) / 35-59 (3) / 15-34 (4) / <15 (5)
	// Returning customer without stored income: compare to largest earlier order (over 3x / 2-3x / 1.5-2x / 1-1.5x / up to 1x)
	r14 := RuleResult{RuleID: 14, RuleName: "order_vs_income", Weight: 9}
	orderIncomePct := 0.0
	if input.Income != nil && input.Income.MonthlyIncome > 0 {
		r14.Applicable = true
		r14.Evidence = 1.0
		orderIncomePct = float64(input.OrderAmount) / float64(input.Income.MonthlyIncome)
		switch {
		case orderIncomePct > 1.00:
			r14.Rating = 1
		case orderIncomePct >= 0.60:
			r14.Rating = 2
		case orderIncomePct >= 0.35:
			r14.Rating = 3
		case orderIncomePct >= 0.15:
			r14.Rating = 4
		default:
			r14.Rating = 5
		}
		r14.Reason = fmt.Sprintf("order is %.0f%% of income", orderIncomePct*100)
	} else if !input.History.IsNewCustomer && input.History.LargestPastOrder > 0 {
		r14.Applicable = true
		r14.Evidence = 0.8
		orderRatio := float64(input.OrderAmount) / float64(input.History.LargestPastOrder)
		switch {
		case orderRatio > 3.0:
			r14.Rating = 1
		case orderRatio >= 2.0:
			r14.Rating = 2
		case orderRatio >= 1.5:
			r14.Rating = 3
		case orderRatio >= 1.0:
			r14.Rating = 4
		default:
			r14.Rating = 5
		}
		r14.Reason = fmt.Sprintf("order is %.1fx largest past order", orderRatio)
	} else {
		r14.Applicable = false
		r14.Rating = 3
		r14.Reason = "no income or past orders"
	}
	evalRule(r14)

	// --- Rule 15: Identity strength (Weight 3) ---
	// Bands: PAN not at bureau (2), PAN found but mobile differs (3), PAN found and mobile matches (5)
	r15 := RuleResult{RuleID: 15, RuleName: "identity_strength", Weight: 3, Applicable: true, Evidence: 1.0}
	if !hasBureau {
		r15.Rating = 2
		r15.Reason = "PAN not found at bureau"
	} else {
		if input.BureauReport.Mobile == input.Mobile {
			r15.Rating = 5
			r15.Reason = "PAN found and mobile matches"
		} else {
			r15.Rating = 3
			r15.Reason = "PAN found but mobile differs"
		}
	}
	evalRule(r15)

	// ============================================================
	// 4. Compute Final Renormalized Score (Spec Section 7.3)
	// ============================================================
	if effectiveWeightSum <= 0 {
		effectiveWeightSum = 1.0
	}
	finalScore := weightedScoreSum / effectiveWeightSum

	// Ensure score is within bounds [1.0, 5.0]
	if finalScore < 1.0 {
		finalScore = 1.0
	}
	if finalScore > 5.0 {
		finalScore = 5.0
	}

	// Combination Cap per Spec Section 7.3:
	// "4 or more enquiries in 90 days AND utilisation over 70% AND order over 35% of income caps final score at 2.5"
	if enqCount >= 4 && utilBps > 7000 && orderIncomePct > 0.35 {
		if finalScore > 2.5 {
			finalScore = 2.5
			res.CombinationCapped = true
		}
	}

	// Scaled score as integer (score * 100)
	res.FinalScore = math.Round(finalScore*100) / 100 // round to 2 decimal places
	res.FinalScoreScaled = int(math.Round(res.FinalScore * 100))

	// Outcome decision per Spec Section 2.2:
	// Below 2.0 -> DECLINED
	// >= 2.0 -> APPROVED
	if res.FinalScore < 2.0 {
		res.Outcome = OutcomeDeclined
		res.TopReasons = []string{ReasonScoreBelowThreshold}
	} else {
		res.Outcome = OutcomeApproved
		// Derive top reasons
		var reasons []string
		if r1.Rating >= 4 {
			reasons = append(reasons, ReasonBureauScoreStrong)
		}
		if r9.Rating >= 4 {
			reasons = append(reasons, ReasonOnTimeHistory)
		}
		if r5.Rating >= 4 {
			reasons = append(reasons, ReasonLowUtilisation)
		}
		if r7.Rating >= 4 {
			reasons = append(reasons, ReasonHighAffordability)
		}
		if len(reasons) == 0 {
			reasons = append(reasons, ReasonBureauScoreFair)
		}
		if res.CombinationCapped {
			reasons = append(reasons, ReasonCombinationCapApplied)
		}
		res.TopReasons = reasons
	}

	return res
}
