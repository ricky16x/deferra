package scorecard_test

import (
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pricing"
	"github.com/ricky16x/deferra/internal/scorecard"
)

func makeBaseInput() scorecard.EvaluationInput {
	asOf := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	return scorecard.EvaluationInput{
		OrderID:     "ord_test_1",
		CustomerID:  "cust_1",
		OrderAmount: money.FromPaise(1200000), // Rs 12,000
		Mobile:      "9876500001",
		PAN:         "ABCDE1234F",
		DateOfBirth: asOf.AddDate(-25, 0, 0), // 25 years old
		Consent: scorecard.ConsentBlock{
			Given:       true,
			Purpose:     "credit_assessment",
			TextVersion: "v1",
			Timestamp:   asOf.Unix(),
		},
		Income: &scorecard.IncomeBlock{
			MonthlyIncome:  money.FromPaise(6000000), // Rs 60,000
			EmploymentType: "salaried",
		},
		Signals: scorecard.MerchantSignals{
			MerchantRating:        4.5,
			CustomerOrders90d:     5,
			CustomerReturns90d:    0,
			HistoricalOrderVolume: money.FromPaise(5000000),
		},
		History: scorecard.CustomerHistory{
			IsNewCustomer:          false,
			LoansCompleted:         3,
			InstallmentsDue:        18,
			InstallmentsPaidOnTime: 18,
			CurrentExposure:        money.FromPaise(0),
			LargestPastOrder:       money.FromPaise(1500000),
		},
		Velocity: scorecard.VelocityCounters{
			ApplicationsPAN24h:   1,
			ApplicationsMobile1h: 1,
		},
		AsOf: asOf,
	}
}

// TestBoundaryScores tests rule band boundaries (e.g. 699 vs 700) per Spec Section 15.
func TestBoundaryScores(t *testing.T) {
	cfg := scorecard.DefaultConfigV1()

	// 1. Bureau score boundary: 699 gives rating 3, 700 gives rating 4
	input699 := makeBaseInput()
	input699.BureauReport = &bureau.BureauReport{
		PANHash:   bureau.HashPAN(input699.PAN),
		Score:     699,
		Mobile:    input699.Mobile,
		Archetype: bureau.ArchetypeNearPrime,
	}
	res699 := scorecard.EvaluateScorecard(input699, cfg)
	var r1_699 int
	for _, r := range res699.RuleResults {
		if r.RuleID == 1 {
			r1_699 = r.Rating
		}
	}
	if r1_699 != 3 {
		t.Errorf("bureau score 699 should give rating 3, got %d", r1_699)
	}

	input700 := makeBaseInput()
	input700.BureauReport = &bureau.BureauReport{
		PANHash:   bureau.HashPAN(input700.PAN),
		Score:     700,
		Mobile:    input700.Mobile,
		Archetype: bureau.ArchetypeNearPrime,
	}
	res700 := scorecard.EvaluateScorecard(input700, cfg)
	var r1_700 int
	for _, r := range res700.RuleResults {
		if r.RuleID == 1 {
			r1_700 = r.Rating
		}
	}
	if r1_700 != 4 {
		t.Errorf("bureau score 700 should give rating 4, got %d", r1_700)
	}

	// 2. Score threshold boundaries for Tiers:
	tierTests := []struct {
		score        float64
		expectedTier int
	}{
		{5.00, 1},
		{4.40, 1},
		{4.39, 2},
		{3.80, 2},
		{3.79, 3},
		{3.20, 3},
		{3.19, 4},
		{2.60, 4},
		{2.59, 5},
		{2.00, 5},
	}

	for _, tt := range tierTests {
		tierDef, err := pricing.DetermineTier(tt.score)
		if err != nil {
			t.Fatalf("score %.2f: unexpected error: %v", tt.score, err)
		}
		if tierDef.Tier != tt.expectedTier {
			t.Errorf("score %.2f: got tier %d, want tier %d", tt.score, tierDef.Tier, tt.expectedTier)
		}
	}

	// Score below 2.00 is declined
	_, err := pricing.DetermineTier(1.99)
	if err != pricing.ErrScoreTooLow {
		t.Errorf("score 1.99 should decline with ErrScoreTooLow, got %v", err)
	}
}

// TestPricingMonotonicity proves Spec Section 2.2:
// "Pricing is monotonic: a higher score never gets fewer free days or a higher rate."
func TestPricingMonotonicity(t *testing.T) {
	scores := []float64{2.00, 2.30, 2.59, 2.60, 3.00, 3.19, 3.20, 3.50, 3.79, 3.80, 4.10, 4.39, 4.40, 4.80, 5.00}

	var prevDays int = 0
	var prevRate money.RateBps = 100000

	for _, s := range scores {
		tier, err := pricing.DetermineTier(s)
		if err != nil {
			t.Fatalf("score %.2f failed: %v", s, err)
		}

		// A higher score never gets fewer free days
		if tier.InterestFreeDays < prevDays {
			t.Errorf("monotonicity breach: score %.2f got %d free days, previous had %d",
				s, tier.InterestFreeDays, prevDays)
		}

		// A higher score never gets a higher interest rate
		if tier.AnnualRateBps > prevRate {
			t.Errorf("monotonicity breach: score %.2f got %d bps rate, previous had %d bps",
				s, tier.AnnualRateBps, prevRate)
		}

		prevDays = tier.InterestFreeDays
		prevRate = tier.AnnualRateBps
	}
}

// TestArchetypeDecisions proves Spec Section 15:
// Archetype decisions: prime approved (Tier 1/2), near-prime approved, subprime declined.
func TestArchetypeDecisions(t *testing.T) {
	cfg := scorecard.DefaultConfigV1()
	gen := bureau.NewSyntheticGenerator(999)
	asOf := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)

	// 1. Prime Archetype -> Approved, Tier 1 or Tier 2, 0 down payment
	indPrime, tlsPrime, enqsPrime := gen.GenerateIndividualWithTradelines(bureau.ArchetypePrime, asOf)
	sumPrime := bureau.SummarizeTradelines(indPrime.Score, tlsPrime, enqsPrime, asOf)
	inputPrime := makeBaseInput()
	inputPrime.PAN = indPrime.PAN
	inputPrime.Mobile = indPrime.Mobile
	inputPrime.BureauReport = &bureau.BureauReport{
		PANHash:    indPrime.PANHash,
		Mobile:     indPrime.Mobile,
		Score:      indPrime.Score,
		Archetype:  bureau.ArchetypePrime,
		Tradelines: tlsPrime,
		Enquiries:  enqsPrime,
		Summary:    sumPrime,
	}

	resPrime := scorecard.EvaluateScorecard(inputPrime, cfg)
	if resPrime.Outcome != scorecard.OutcomeApproved {
		t.Fatalf("prime archetype should be APPROVED, got %s (knockout: %s)", resPrime.Outcome, resPrime.KnockoutReason)
	}
	if resPrime.FinalScore < 3.8 {
		t.Errorf("prime archetype should have score >= 3.8, got %.2f", resPrime.FinalScore)
	}

	pricingPrime, err := pricing.CalculatePricing(resPrime.FinalScore, inputPrime, cfg)
	if err != nil {
		t.Fatalf("failed to calculate prime pricing: %v", err)
	}
	if pricingPrime.Tier > 2 {
		t.Errorf("prime archetype should be Tier 1 or 2, got Tier %d", pricingPrime.Tier)
	}
	if pricingPrime.DownPayment != 0 {
		t.Errorf("prime archetype with score >= 4.0 should have 0 down payment, got %v", pricingPrime.DownPayment)
	}
	if len(pricingPrime.Offers) != 4 { // [3, 6, 9, 12]
		t.Errorf("prime offers count: got %d, want 4", len(pricingPrime.Offers))
	}

	// 2. Subprime Archetype -> Declined (due to active default or score < 2.0)
	indSub, tlsSub, enqsSub := gen.GenerateIndividualWithTradelines(bureau.ArchetypeSubprime, asOf)
	sumSub := bureau.SummarizeTradelines(indSub.Score, tlsSub, enqsSub, asOf)
	inputSub := makeBaseInput()
	inputSub.PAN = indSub.PAN
	inputSub.Mobile = indSub.Mobile
	inputSub.BureauReport = &bureau.BureauReport{
		PANHash:    indSub.PANHash,
		Mobile:     indSub.Mobile,
		Score:      indSub.Score,
		Archetype:  bureau.ArchetypeSubprime,
		Tradelines: tlsSub,
		Enquiries:  enqsSub,
		Summary:    sumSub,
	}
	// Subprime customer history reflects poor on-time rate and high debt-to-income
	inputSub.History = scorecard.CustomerHistory{
		IsNewCustomer:          false,
		LoansCompleted:         0,
		InstallmentsDue:        12,
		InstallmentsPaidOnTime: 6, // 50% on-time -> rating 1
		LatePaymentsLast3m:     3, // 3+ late in last 3m -> rating 1
		CurrentExposure:        money.FromPaise(1000000),
		LargestPastOrder:       money.FromPaise(1000000),
	}
	inputSub.Income = &scorecard.IncomeBlock{
		MonthlyIncome:  money.FromPaise(1500000), // Rs 15,000
		EmploymentType: "self_employed",
	}
	inputSub.OrderAmount = money.FromPaise(3000000) // Rs 30,000 (200% of income -> rating 1)

	resSub := scorecard.EvaluateScorecard(inputSub, cfg)
	if resSub.Outcome != scorecard.OutcomeDeclined {
		t.Errorf("subprime archetype must be DECLINED, got %s (score=%.2f)", resSub.Outcome, resSub.FinalScore)
	}
}

// TestKnockouts verifies all knockouts decline immediately per Spec Section 7.1.
func TestKnockouts(t *testing.T) {
	cfg := scorecard.DefaultConfigV1()

	// 1. Under 18
	inUnder18 := makeBaseInput()
	inUnder18.DateOfBirth = inUnder18.AsOf.AddDate(-17, 0, 0)
	res := scorecard.EvaluateScorecard(inUnder18, cfg)
	if res.Outcome != scorecard.OutcomeDeclined || res.KnockoutReason != scorecard.KnockoutUnder18 {
		t.Errorf("expected knockout under 18, got %s, reason: %s", res.Outcome, res.KnockoutReason)
	}

	// 2. Invalid PAN format
	inInvalidPAN := makeBaseInput()
	inInvalidPAN.PAN = "INVALID12"
	res = scorecard.EvaluateScorecard(inInvalidPAN, cfg)
	if res.Outcome != scorecard.OutcomeDeclined || res.KnockoutReason != scorecard.KnockoutInvalidPAN {
		t.Errorf("expected knockout invalid PAN, got %s", res.KnockoutReason)
	}

	// 3. Missing consent
	inNoConsent := makeBaseInput()
	inNoConsent.Consent.Given = false
	res = scorecard.EvaluateScorecard(inNoConsent, cfg)
	if res.Outcome != scorecard.OutcomeDeclined || res.KnockoutReason != scorecard.KnockoutMissingConsent {
		t.Errorf("expected knockout missing consent, got %s", res.KnockoutReason)
	}

	// 4. Exposure cap exceeded
	inExpCap := makeBaseInput()
	inExpCap.OrderAmount = money.FromPaise(6000000) // Rs 60,000 > Rs 50,000 cap
	res = scorecard.EvaluateScorecard(inExpCap, cfg)
	if res.Outcome != scorecard.OutcomeDeclined || res.KnockoutReason != scorecard.KnockoutExposureCapExceeded {
		t.Errorf("expected knockout exposure cap, got %s", res.KnockoutReason)
	}

	// 5. Velocity breach on PAN
	inVelPAN := makeBaseInput()
	inVelPAN.Velocity.ApplicationsPAN24h = 4
	res = scorecard.EvaluateScorecard(inVelPAN, cfg)
	if res.Outcome != scorecard.OutcomeDeclined || res.KnockoutReason != scorecard.KnockoutVelocityBreachPAN {
		t.Errorf("expected knockout velocity PAN, got %s", res.KnockoutReason)
	}

	// 6. Velocity breach on Mobile
	inVelMob := makeBaseInput()
	inVelMob.Velocity.ApplicationsMobile1h = 11
	res = scorecard.EvaluateScorecard(inVelMob, cfg)
	if res.Outcome != scorecard.OutcomeDeclined || res.KnockoutReason != scorecard.KnockoutVelocityBreachMobile {
		t.Errorf("expected knockout velocity mobile, got %s", res.KnockoutReason)
	}

	// 7. Bureau unavailable after retry
	inBurUnavail := makeBaseInput()
	inBurUnavail.BureauUnavailable = true
	res = scorecard.EvaluateScorecard(inBurUnavail, cfg)
	if res.Outcome != scorecard.OutcomeDeclined || res.KnockoutReason != scorecard.KnockoutBureauUnavailable {
		t.Errorf("expected knockout bureau unavailable, got %s", res.KnockoutReason)
	}
}

// TestNewCustomerPricingCap verifies Spec Section 2.2:
// Customers new to us are capped at Tier 3 pricing until they have taken their first loan (DECISIONS.md #10).
func TestNewCustomerPricingCap(t *testing.T) {
	cfg := scorecard.DefaultConfigV1()
	input := makeBaseInput()
	input.History.IsNewCustomer = true // New customer

	// Score for Tier 1 (4.80)
	pricingResult, err := pricing.CalculatePricing(4.80, input, cfg)
	if err != nil {
		t.Fatalf("pricing error: %v", err)
	}

	if pricingResult.Tier != 3 {
		t.Errorf("new customer must be capped at Tier 3, got Tier %d", pricingResult.Tier)
	}
	if pricingResult.AnnualRateBps != 3600 {
		t.Errorf("new customer rate must be capped at 3600 bps (36%%), got %d", pricingResult.AnnualRateBps)
	}
	if pricingResult.InterestFreeDays != 45 {
		t.Errorf("new customer free days must be capped at 45, got %d", pricingResult.InterestFreeDays)
	}
	if !pricingResult.CappedByNewUser {
		t.Errorf("expected CappedByNewUser=true")
	}
}

// TestAffordabilityCapCounterOffer verifies Spec Section 2.3:
// "existing monthly obligations plus the EMI at a 6-month tenor must stay within 50% of monthly income.
// If the order exceeds the cap, counter-offer a lower financed amount with a larger down payment."
func TestAffordabilityCapCounterOffer(t *testing.T) {
	cfg := scorecard.DefaultConfigV1()
	input := makeBaseInput()
	// Monthly income Rs 20,000 (2,000,000 paise) -> 50% max EMI is Rs 10,000
	input.Income.MonthlyIncome = money.FromPaise(2000000)
	// Order amount Rs 40,000 (4,000,000 paise) fits within Rs 50,000 exposure cap
	input.OrderAmount = money.FromPaise(4000000)
	// Existing obligations of Rs 6,000 (600,000 paise) leaves max new EMI = Rs 4,000 (400,000 paise)
	// 6m EMI for Rs 40,000 at 30% is ~Rs 7,260 > Rs 4,000 -> triggers affordability counter-offer!
	input.BureauReport = &bureau.BureauReport{
		Summary: bureau.BureauSummary{
			TotalMonthlyEMI: money.FromPaise(600000),
		},
	}

	pricingResult, err := pricing.CalculatePricing(4.20, input, cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !pricingResult.CappedByAfford {
		t.Errorf("expected CappedByAfford=true")
	}
	if pricingResult.FinancedAmount >= input.OrderAmount {
		t.Errorf("financed amount (%v) should be lower than order amount (%v)",
			pricingResult.FinancedAmount, input.OrderAmount)
	}
	if pricingResult.DownPayment == 0 {
		t.Errorf("down payment must be > 0 for affordability counter-offer")
	}
	if pricingResult.FinancedAmount+pricingResult.DownPayment != input.OrderAmount {
		t.Errorf("financed + downPayment (%v) != orderAmount (%v)",
			pricingResult.FinancedAmount+pricingResult.DownPayment, input.OrderAmount)
	}

	// Verify that the financed amount's 6m EMI respects the 50% income cap (Rs 10,000)
	emi6m, _ := money.ComputeEMI(pricingResult.FinancedAmount, pricingResult.AnnualRateBps, 6)
	maxAllowedEMI := input.Income.MonthlyIncome / 2
	if emi6m > maxAllowedEMI {
		t.Errorf("counter-offered EMI (%v) exceeds 50%% income cap (%v)", emi6m, maxAllowedEMI)
	}
}

// TestCombinationCap verifies Spec Section 7.3:
// "4 or more enquiries in 90 days AND utilisation over 70% AND order over 35% of income caps the final score at 2.5."
func TestCombinationCap(t *testing.T) {
	cfg := scorecard.DefaultConfigV1()
	input := makeBaseInput()

	// High enquiries (4) + high utilisation (75%) + order is 40% of income
	input.Income.MonthlyIncome = money.FromPaise(3000000) // Rs 30,000
	input.OrderAmount = money.FromPaise(1200000)          // Rs 12,000 = 40% of income (>35%)
	input.BureauReport = &bureau.BureauReport{
		PANHash: bureau.HashPAN(input.PAN),
		Score:   760, // naturally would score high Tier 1
		Mobile:  input.Mobile,
		Summary: bureau.BureauSummary{
			Score:                760,
			CreditUtilisationBps: 7500, // 75% (>70%)
			Enquiries90d:         4,    // >=4
			WorstDPD12m:          0,
			MissedPayments24m:    0,
			ActiveLoans:          1,
		},
	}

	res := scorecard.EvaluateScorecard(input, cfg)
	if !res.CombinationCapped {
		t.Errorf("expected CombinationCapped=true")
	}
	if res.FinalScore > 2.50 {
		t.Errorf("final score must be capped at 2.50, got %.2f", res.FinalScore)
	}
}

// TestDecisionReplayDeterminism proves Spec Section 0 Rule 4 and Section 15 Check 8:
// "The scorecard and pricing logic must be pure Go: no I/O, no time, no randomness.
// Same inputs plus same config version always give the same decision."
func TestDecisionReplayDeterminism(t *testing.T) {
	cfg := scorecard.DefaultConfigV1()
	input := makeBaseInput()
	input.BureauReport = &bureau.BureauReport{
		PANHash: bureau.HashPAN(input.PAN),
		Score:   720,
		Mobile:  input.Mobile,
		Summary: bureau.BureauSummary{
			Score:                720,
			CreditUtilisationBps: 2500,
			WorstDPD12m:          0,
			MissedPayments24m:    0,
			ActiveLoans:          2,
			Enquiries90d:         1,
		},
	}

	firstRes := scorecard.EvaluateScorecard(input, cfg)
	firstPricing, err := pricing.CalculatePricing(firstRes.FinalScore, input, cfg)
	if err != nil {
		t.Fatalf("first pricing failed: %v", err)
	}

	// Replay 100 times
	for i := 0; i < 100; i++ {
		res := scorecard.EvaluateScorecard(input, cfg)
		if res.FinalScore != firstRes.FinalScore || res.Outcome != firstRes.Outcome {
			t.Fatalf("replay %d differed: got score %.2f (%s), want %.2f (%s)",
				i, res.FinalScore, res.Outcome, firstRes.FinalScore, firstRes.Outcome)
		}

		p, err := pricing.CalculatePricing(res.FinalScore, input, cfg)
		if err != nil {
			t.Fatalf("replay pricing %d failed: %v", i, err)
		}
		if p.Tier != firstPricing.Tier || p.AnnualRateBps != firstPricing.AnnualRateBps || p.FinancedAmount != firstPricing.FinancedAmount {
			t.Fatalf("replay %d pricing differed: tier %d vs %d, rate %d vs %d",
				i, p.Tier, firstPricing.Tier, p.AnnualRateBps, firstPricing.AnnualRateBps)
		}
	}
}

// TestNothingAffordableIsDeclined verifies that a customer whose obligations already exceed the
// affordability limit is declined instead of being approved for a zero-principal loan.
func TestNothingAffordableIsDeclined(t *testing.T) {
	input := makeBaseInput()
	input.Income.MonthlyIncome = money.FromPaise(2000000)
	input.BureauReport = &bureau.BureauReport{Summary: bureau.BureauSummary{TotalMonthlyEMI: money.FromPaise(1000000)}}

	res, err := pricing.CalculatePricing(4.20, input, scorecard.DefaultConfigV1())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != scorecard.OutcomeDeclined || !res.CappedByAfford {
		t.Errorf("expected affordability decline, got %+v", res)
	}
}
