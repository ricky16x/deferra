package pricing

import (
	"errors"
	"time"

	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/scorecard"
)

var (
	ErrScoreTooLow   = errors.New("pricing: score below 2.0 is declined")
	ErrInvalidAmount = errors.New("pricing: order amount must be positive")
)

// TierDefinition holds terms for each pricing tier per Spec Section 2.2.
type TierDefinition struct {
	Tier             int           `json:"tier"`
	MinScore         float64       `json:"min_score"`
	MaxScore         float64       `json:"max_score"`
	InterestFreeDays int           `json:"interest_free_days"`
	AnnualRateBps    money.RateBps `json:"annual_rate_bps"`
	AllowedTenors    []int         `json:"allowed_tenors"`
}

// TenorOffer represents pricing and repayment terms for an allowed tenor.
type TenorOffer struct {
	TenorMonths     int         `json:"tenor_months"`
	EMI             money.Money `json:"emi"`
	CatchUpInterest money.Money `json:"catch_up_interest"`
	TotalPayable    money.Money `json:"total_payable"`
}

// PricingResult holds the final pricing, financed amount, down payment, tier, and offers.
type PricingResult struct {
	Status           string        `json:"status"` // APPROVED, DECLINED
	FinancedAmount   money.Money   `json:"financed_amount"`
	DownPayment      money.Money   `json:"down_payment"`
	Tier             int           `json:"tier"`
	InterestFreeDays int           `json:"interest_free_days"`
	InterestFreeEnd  string        `json:"interest_free_end"`
	AnnualRateBps    money.RateBps `json:"annual_rate_bps"`
	AllowedTenors    []int         `json:"allowed_tenors"`
	Offers           []TenorOffer  `json:"offers"`
	CappedByNewUser  bool          `json:"capped_by_new_user"`
	CappedByAfford   bool          `json:"capped_by_affordability"`
	CappedByExposure bool          `json:"capped_by_exposure"`
}

// Standard tiers defined in Spec Section 2.2.
var StandardTiers = []TierDefinition{
	{Tier: 1, MinScore: 4.40, MaxScore: 5.00, InterestFreeDays: 55, AnnualRateBps: 2400, AllowedTenors: []int{3, 6, 9, 12}},
	{Tier: 2, MinScore: 3.80, MaxScore: 4.39, InterestFreeDays: 50, AnnualRateBps: 3000, AllowedTenors: []int{3, 6, 9, 12}},
	{Tier: 3, MinScore: 3.20, MaxScore: 3.79, InterestFreeDays: 45, AnnualRateBps: 3600, AllowedTenors: []int{3, 6, 9, 12}},
	{Tier: 4, MinScore: 2.60, MaxScore: 3.19, InterestFreeDays: 40, AnnualRateBps: 4200, AllowedTenors: []int{3, 6}},
	{Tier: 5, MinScore: 2.00, MaxScore: 2.59, InterestFreeDays: 35, AnnualRateBps: 4800, AllowedTenors: []int{3, 6}},
}

// DetermineTier resolves score into a pricing tier per Spec Section 2.2.
func DetermineTier(score float64) (TierDefinition, error) {
	if score < 2.00 {
		return TierDefinition{}, ErrScoreTooLow
	}

	for _, t := range StandardTiers {
		if score >= t.MinScore {
			return t, nil
		}
	}

	// Fallback to Tier 5 if >= 2.0
	return StandardTiers[4], nil
}

// CalculatePricing determines tier, caps, down payments, and offers for an approved scorecard decision.
func CalculatePricing(score float64, input scorecard.EvaluationInput, cfg scorecard.ScorecardConfig) (PricingResult, error) {
	if score < 2.00 {
		return PricingResult{Status: scorecard.OutcomeDeclined}, ErrScoreTooLow
	}
	if input.OrderAmount <= 0 {
		return PricingResult{}, ErrInvalidAmount
	}

	tierDef, err := DetermineTier(score)
	if err != nil {
		return PricingResult{Status: scorecard.OutcomeDeclined}, err
	}

	res := PricingResult{
		Status:           scorecard.OutcomeApproved,
		Tier:             tierDef.Tier,
		InterestFreeDays: tierDef.InterestFreeDays,
		AnnualRateBps:    tierDef.AnnualRateBps,
		AllowedTenors:    tierDef.AllowedTenors,
	}

	// Spec Section 2.2: Customers new to us are capped at Tier 3 pricing until they have taken their first loan (DECISIONS.md #10).
	if input.History.IsNewCustomer && tierDef.Tier < 3 {
		res.Tier = 3
		res.InterestFreeDays = 45
		res.AnnualRateBps = 3600
		res.AllowedTenors = []int{3, 6, 9, 12}
		res.CappedByNewUser = true
	}

	// Spec Section 2.3: Amount rules based on final score
	var financed money.Money
	var downPayment money.Money

	switch {
	case score >= 4.00:
		// Full order, no down payment
		financed = input.OrderAmount
		downPayment = 0
	case score >= 3.00:
		// Full order with 20% down payment (we finance 80%)
		financed, downPayment, _ = money.ComputeDownPayment(input.OrderAmount, 2000)
	default:
		// 2.0 to 2.99: Finance at most Rs 5,000 (500000 paise), rest is down payment
		maxSmallLoan := money.FromPaise(500000)
		if input.OrderAmount <= maxSmallLoan {
			financed = input.OrderAmount
			downPayment = 0
		} else {
			financed = maxSmallLoan
			downPayment = input.OrderAmount - maxSmallLoan
		}
	}

	// Spec Section 2.3: Exposure cap check
	exposureCap := cfg.ExposureCapReturning
	if input.History.IsNewCustomer {
		exposureCap = cfg.ExposureCapNew
	}
	availableLimit := exposureCap - input.History.CurrentExposure
	if availableLimit < 0 {
		availableLimit = 0
	}
	if financed > availableLimit {
		financed = availableLimit
		downPayment = input.OrderAmount - financed
		res.CappedByExposure = true
	}

	// Spec Section 2.3: Affordability Cap
	// Existing monthly obligations plus EMI at a 6-month tenor must stay within 50% of monthly income.
	// If the order exceeds the cap, counter-offer a lower financed amount with a larger down payment.
	if input.Income != nil && input.Income.MonthlyIncome > 0 {
		existingObligations := money.Money(0)
		if input.BureauReport != nil {
			existingObligations = input.BureauReport.Summary.TotalMonthlyEMI
		}
		maxTotalMonthlyEMI := input.Income.MonthlyIncome / 2
		maxAllowedNewEMI := maxTotalMonthlyEMI - existingObligations

		if maxAllowedNewEMI <= 0 {
			financed = 0
			downPayment = input.OrderAmount
			res.CappedByAfford = true
		} else if financed > 0 {
			// Check if EMI at 6-month exceeds cap
			currentEMI6m, _ := money.ComputeEMI(financed, res.AnnualRateBps, 6)
			if currentEMI6m > maxAllowedNewEMI {
				// Binary search for highest financed amount where EMI <= maxAllowedNewEMI
				maxFinanced := findMaxFinancedForEMI(maxAllowedNewEMI, res.AnnualRateBps, 6, financed)
				financed = maxFinanced
				downPayment = input.OrderAmount - financed
				res.CappedByAfford = true
			}
		}
	}

	// Nothing left to finance: an approval would create a zero-principal loan.
	if financed <= 0 {
		return PricingResult{
			Status:           scorecard.OutcomeDeclined,
			CappedByAfford:   res.CappedByAfford,
			CappedByExposure: res.CappedByExposure,
		}, nil
	}

	res.FinancedAmount = financed
	res.DownPayment = downPayment

	// Calculate interest free end date
	freeEndDate := input.AsOf.AddDate(0, 0, res.InterestFreeDays)
	res.InterestFreeEnd = freeEndDate.Format("2006-01-02")

	res.Offers = BuildOffers(financed, res.AnnualRateBps, res.InterestFreeDays, res.AllowedTenors, freeEndDate)

	return res, nil
}

// BuildOffers computes the repayment terms for each allowed tenor (Spec Section 2.4 & 6.1).
// The result depends only on its inputs, so a stored decision can be turned back into its offers.
func BuildOffers(financed money.Money, rate money.RateBps, freeDays int, tenors []int, freeEnd time.Time) []TenorOffer {
	if financed <= 0 {
		return []TenorOffer{}
	}
	offers := make([]TenorOffer, len(tenors))
	for i, tenor := range tenors {
		emi, _ := money.ComputeEMI(financed, rate, tenor)
		catchUp, _ := money.ComputeCatchUpInterestFlat(financed, freeDays, rate)
		sched, _ := money.GenerateSchedule(financed, rate, tenor, freeEnd, catchUp)

		totalPayable := financed
		if sched != nil {
			totalPayable = sched.TotalPayable
		}

		offers[i] = TenorOffer{
			TenorMonths:     tenor,
			EMI:             emi,
			CatchUpInterest: catchUp,
			TotalPayable:    totalPayable,
		}
	}
	return offers
}

// findMaxFinancedForEMI binary searches for the maximum principal whose 6-month EMI does not exceed maxEMI.
func findMaxFinancedForEMI(maxEMI money.Money, rate money.RateBps, tenor int, upperLimit money.Money) money.Money {
	low := money.Money(1)
	high := upperLimit
	best := money.Money(0)

	for low <= high {
		mid := low + (high-low)/2
		emi, err := money.ComputeEMI(mid, rate, tenor)
		if err == nil && emi <= maxEMI {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best
}
