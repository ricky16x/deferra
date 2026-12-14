package money_test

import (
	"math/big"
	"math/rand"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/money"
)

// TestReferenceValues verifies the exact reference calculation from Spec Section 2.4:
// "Reference values: Rs 12,000 at 30% p.a., 50 free days, 6-month tenor.
// Not paid in full: catch-up interest = 1200000 x 3000 x 50 / (10000 x 365) = 49315 paise (Rs 493.15),
// EMI about Rs 2,178.60 (217860 paise) for 6 months, total about Rs 13,564.75 (1356475 paise).
// Integer rounding may differ by a few paise."
func TestReferenceValues(t *testing.T) {
	principal := money.FromPaise(1200000) // Rs 12,000
	annualRate := money.RateBps(3000)     // 30% p.a.
	freeDays := 50
	tenor := 6

	// 1. Catch-up interest
	catchUp, err := money.ComputeCatchUpInterestFlat(principal, freeDays, annualRate)
	if err != nil {
		t.Fatalf("unexpected error computing catch-up interest: %v", err)
	}
	expectedCatchUp := money.FromPaise(49315) // Rs 493.15
	if catchUp != expectedCatchUp {
		t.Errorf("catch-up interest: got %v (%d paise), want %v (%d paise)",
			catchUp, catchUp.Paise(), expectedCatchUp, expectedCatchUp.Paise())
	}

	// 2. EMI
	emi, err := money.ComputeEMI(principal, annualRate, tenor)
	if err != nil {
		t.Fatalf("unexpected error computing EMI: %v", err)
	}
	expectedEMI := money.FromPaise(217860) // Rs 2,178.60
	if emi != expectedEMI {
		t.Errorf("EMI: got %v (%d paise), want %v (%d paise)",
			emi, emi.Paise(), expectedEMI, expectedEMI.Paise())
	}

	// 3. Full schedule generation
	startDate := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	sched, err := money.GenerateSchedule(principal, annualRate, tenor, startDate, catchUp)
	if err != nil {
		t.Fatalf("unexpected error generating schedule: %v", err)
	}

	if sched.Principal != principal {
		t.Errorf("schedule principal: got %v, want %v", sched.Principal, principal)
	}
	if sched.EMI != expectedEMI {
		t.Errorf("schedule EMI: got %v, want %v", sched.EMI, expectedEMI)
	}
	if sched.CatchUpInterest != expectedCatchUp {
		t.Errorf("schedule catch-up: got %v, want %v", sched.CatchUpInterest, expectedCatchUp)
	}

	// Invariant: principal parts must sum exactly to converted principal
	if sched.TotalPrincipal != principal {
		t.Errorf("schedule total principal: got %v, want %v", sched.TotalPrincipal, principal)
	}

	var sumPrincipalParts money.Money
	for i, inst := range sched.Installments {
		sumPrincipalParts += inst.PrincipalDue
		// Verify total due equation for every installment
		expectedTotal := inst.PrincipalDue + inst.InterestDue + inst.CatchUpInterest
		if inst.TotalDue != expectedTotal {
			t.Errorf("installment %d: TotalDue (%v) != PrincipalDue (%v) + InterestDue (%v) + CatchUp (%v)",
				i+1, inst.TotalDue, inst.PrincipalDue, inst.InterestDue, inst.CatchUpInterest)
		}
	}

	if sumPrincipalParts != principal {
		t.Errorf("sum of installment principal parts: got %v, want %v", sumPrincipalParts, principal)
	}

	// Total payable check: should be ~13,564.75 (within 1 paisa rounding per spec)
	// Spec: "total about Rs 13,564.75 (1356475 paise). Integer rounding may differ by a few paise."
	diff := (sched.TotalPayable - money.FromPaise(1356475)).Abs()
	if diff > money.FromPaise(2) {
		t.Errorf("total payable diff exceeds 2 paise: got %v (%d paise), want ~1356475 paise",
			sched.TotalPayable, sched.TotalPayable.Paise())
	}
}

// TestScheduleAbsorbsRemainder verifies that the final installment absorbs the remainder
// so principal parts sum exactly to the converted principal.
func TestScheduleAbsorbsRemainder(t *testing.T) {
	testCases := []struct {
		principal   money.Money
		annualRate  money.RateBps
		tenorMonths int
	}{
		{money.FromPaise(100000), 2400, 3},   // Rs 1,000, 24%, 3 months
		{money.FromPaise(100000), 3000, 6},   // Rs 1,000, 30%, 6 months
		{money.FromPaise(100000), 3600, 9},   // Rs 1,000, 36%, 9 months
		{money.FromPaise(100000), 4800, 12},  // Rs 1,000, 48%, 12 months
		{money.FromPaise(5000000), 4200, 12}, // Rs 50,000, 42%, 12 months
		{money.FromPaise(333333), 2400, 6},   // Rs 3,333.33 (odd amount)
		{money.FromPaise(777777), 4800, 9},   // Rs 7,777.77 (odd amount)
		{money.FromPaise(1200000), 0, 6},     // 0% interest
		{money.FromPaise(100), 2400, 3},      // 1 Rupee (100 paise)
	}

	startDate := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)

	for _, tc := range testCases {
		sched, err := money.GenerateSchedule(tc.principal, tc.annualRate, tc.tenorMonths, startDate, 0)
		if err != nil {
			t.Fatalf("failed to generate schedule for %v, %v, %d: %v",
				tc.principal, tc.annualRate, tc.tenorMonths, err)
		}

		var sumPrincipal money.Money
		for _, inst := range sched.Installments {
			sumPrincipal += inst.PrincipalDue
			if inst.PrincipalDue <= 0 {
				t.Errorf("installment principal due must be > 0: got %v", inst.PrincipalDue)
			}
		}

		if sumPrincipal != tc.principal {
			t.Errorf("principal mismatch for principal %v, rate %v, tenor %d: sum = %v, want = %v",
				tc.principal, tc.annualRate, tc.tenorMonths, sumPrincipal, tc.principal)
		}

		if sched.Installments[len(sched.Installments)-1].OutstandingPrincipal != 0 {
			t.Errorf("last installment outstanding principal must be 0: got %v",
				sched.Installments[len(sched.Installments)-1].OutstandingPrincipal)
		}
	}
}

// TestPropertySchedulesSumExactly performs property-based testing over 1,000 random loans
// to prove that for all combinations of principal, rate, and tenor,
// the installments sum exactly to the converted principal and invariants hold.
func TestPropertySchedulesSumExactly(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	startDate := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for i := 0; i < 1000; i++ {
		// Principal between 100 paise (Rs 1) and 10,000,000 paise (Rs 100,000)
		principal := money.FromPaise(rng.Int63n(9999901) + 100)

		// Annual rate: 0 to 5000 bps (0% to 50%)
		annualRate := money.RateBps(rng.Int63n(5001))

		// Tenor: 1 to 24 months
		tenor := rng.Intn(24) + 1

		// Optional catch up interest between 0 and 50,000 paise
		catchUp := money.FromPaise(rng.Int63n(50000))

		sched, err := money.GenerateSchedule(principal, annualRate, tenor, startDate, catchUp)
		if err != nil {
			t.Fatalf("iteration %d: failed to generate schedule: %v", i, err)
		}

		// Property 1: Schedule total principal == input principal
		if sched.TotalPrincipal != principal {
			t.Fatalf("iteration %d: sched.TotalPrincipal (%v) != principal (%v)",
				i, sched.TotalPrincipal, principal)
		}

		// Property 2: Sum of principal parts == input principal
		var sumPrincipal money.Money
		var sumInterest money.Money
		for seq, inst := range sched.Installments {
			sumPrincipal += inst.PrincipalDue
			sumInterest += inst.InterestDue

			// Property 3: TotalDue == PrincipalDue + InterestDue + CatchUpInterest
			expectedDue := inst.PrincipalDue + inst.InterestDue + inst.CatchUpInterest
			if inst.TotalDue != expectedDue {
				t.Fatalf("iteration %d, month %d: TotalDue (%v) != expected (%v)",
					i, seq+1, inst.TotalDue, expectedDue)
			}

			// Property 4: PrincipalDue must be > 0
			if inst.PrincipalDue <= 0 {
				t.Fatalf("iteration %d, month %d: PrincipalDue (%v) <= 0",
					i, seq+1, inst.PrincipalDue)
			}
		}

		if sumPrincipal != principal {
			t.Fatalf("iteration %d: sum of principal parts (%v) != principal (%v)",
				i, sumPrincipal, principal)
		}

		// Property 5: Total interest equals sum of interest parts + catch-up interest
		if sched.TotalInterest != sumInterest+catchUp {
			t.Fatalf("iteration %d: TotalInterest (%v) != sumInterest+catchUp (%v)",
				i, sched.TotalInterest, sumInterest+catchUp)
		}

		// Property 6: Total payable == TotalPrincipal + TotalInterest
		if sched.TotalPayable != sched.TotalPrincipal+sched.TotalInterest {
			t.Fatalf("iteration %d: TotalPayable (%v) != TotalPrincipal (%v) + TotalInterest (%v)",
				i, sched.TotalPayable, sched.TotalPrincipal, sched.TotalInterest)
		}

		// Property 7: Final outstanding principal is 0
		lastInst := sched.Installments[tenor-1]
		if lastInst.OutstandingPrincipal != 0 {
			t.Fatalf("iteration %d: final outstanding principal is %v, want 0",
				i, lastInst.OutstandingPrincipal)
		}
	}
}

// TestMDRCalculation tests Merchant Discount Rate calculation and exact sum invariant.
func TestMDRCalculation(t *testing.T) {
	// Reference: 1,200,000 paise, 400 bps (4%)
	financed := money.FromPaise(1200000)
	mdr, payout, err := money.ComputeMDR(financed, money.DefaultMdrBps)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedMDR := money.FromPaise(48000)      // Rs 480
	expectedPayout := money.FromPaise(1152000) // Rs 11,520

	if mdr != expectedMDR {
		t.Errorf("MDR: got %v, want %v", mdr, expectedMDR)
	}
	if payout != expectedPayout {
		t.Errorf("Payout: got %v, want %v", payout, expectedPayout)
	}
	if mdr+payout != financed {
		t.Errorf("MDR + Payout (%v) != financed (%v)", mdr+payout, financed)
	}

	// Property test: mdr + payout == financed for random amounts and bps
	rng := rand.New(rand.NewSource(123))
	for i := 0; i < 500; i++ {
		f := money.FromPaise(rng.Int63n(10000000) + 1)
		bps := money.RateBps(rng.Int63n(2000)) // 0 to 20%
		m, p, err := money.ComputeMDR(f, bps)
		if err != nil {
			t.Fatalf("iteration %d: error %v", i, err)
		}
		if m+p != f {
			t.Fatalf("iteration %d: mdr (%v) + payout (%v) != financed (%v)", i, m, p, f)
		}
	}
}

// TestReturnMDRSplitting tests goods return splitting per Spec 2.7 & 8:
// payableReversal + mdrReversal == returnAmount
func TestReturnMDRSplitting(t *testing.T) {
	returnAmount := money.FromPaise(500000) // Rs 5,000 return
	mdrBps := money.DefaultMdrBps           // 400 bps

	payRev, mdrRev, err := money.SplitReturnMDR(returnAmount, mdrBps)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedMDRRev := money.FromPaise(20000)  // Rs 200
	expectedPayRev := money.FromPaise(480000) // Rs 4,800

	if mdrRev != expectedMDRRev {
		t.Errorf("MDR reversal: got %v, want %v", mdrRev, expectedMDRRev)
	}
	if payRev != expectedPayRev {
		t.Errorf("Payable reversal: got %v, want %v", payRev, expectedPayRev)
	}
	if payRev+mdrRev != returnAmount {
		t.Errorf("Payable reversal + MDR reversal (%v) != returnAmount (%v)", payRev+mdrRev, returnAmount)
	}

	// Property test: sum always equals return amount
	rng := rand.New(rand.NewSource(456))
	for i := 0; i < 500; i++ {
		r := money.FromPaise(rng.Int63n(5000000) + 1)
		pr, mr, err := money.SplitReturnMDR(r, mdrBps)
		if err != nil {
			t.Fatalf("iteration %d: error %v", i, err)
		}
		if pr+mr != r {
			t.Fatalf("iteration %d: pr (%v) + mr (%v) != r (%v)", i, pr, mr, r)
		}
	}
}

// TestDownPaymentCalculation tests down payment splitting: financed + downPayment == orderAmount.
func TestDownPaymentCalculation(t *testing.T) {
	orderAmount := money.FromPaise(1200000) // Rs 12,000
	dpBps := money.RateBps(2000)            // 20% down payment

	financed, dp, err := money.ComputeDownPayment(orderAmount, dpBps)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedDP := money.FromPaise(240000)       // Rs 2,400
	expectedFinanced := money.FromPaise(960000) // Rs 9,600

	if dp != expectedDP {
		t.Errorf("down payment: got %v, want %v", dp, expectedDP)
	}
	if financed != expectedFinanced {
		t.Errorf("financed: got %v, want %v", financed, expectedFinanced)
	}
	if financed+dp != orderAmount {
		t.Errorf("financed + dp (%v) != orderAmount (%v)", financed+dp, orderAmount)
	}
}

// TestCatchUpInterestDailyBalances tests retroactive interest calculation with changing daily balances.
func TestCatchUpInterestDailyBalances(t *testing.T) {
	// Day 0 to 19 (20 days): balance Rs 12,000 (1,200,000 paise)
	// Day 20: repayment of Rs 2,000 (200,000 paise)
	// Day 20 to 49 (30 days): balance Rs 10,000 (1,000,000 paise)
	balances := make([]money.Money, 50)
	for i := 0; i < 20; i++ {
		balances[i] = money.FromPaise(1200000)
	}
	for i := 20; i < 50; i++ {
		balances[i] = money.FromPaise(1000000)
	}

	rate := money.RateBps(3000) // 30% p.a.
	cu, err := money.ComputeCatchUpInterest(balances, rate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Manual calculation:
	// sum = 20 * 1200000 + 30 * 1000000 = 24,000,000 + 30,000,000 = 54,000,000 paise-days
	// interest = round(54000000 * 3000 / (10000 * 365))
	// numerator = 162,000,000,000
	// denominator = 3,650,000
	// 162000000000 / 3650000 = 44383.5616...
	// rounded half-up: 44384 paise
	expected := money.FromPaise(44384)
	if cu != expected {
		t.Errorf("catch up with partial repayment: got %v (%d paise), want %v (%d paise)",
			cu, cu.Paise(), expected, expected.Paise())
	}
}

// TestRegenerateSchedule tests schedule regeneration after a return of goods.
func TestRegenerateSchedule(t *testing.T) {
	remainingPrincipal := money.FromPaise(800000) // Rs 8,000
	rate := money.RateBps(3000)
	remainingTenor := 4
	fromDate := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	sched, err := money.RegenerateSchedule(remainingPrincipal, rate, remainingTenor, fromDate)
	if err != nil {
		t.Fatalf("unexpected error regenerating schedule: %v", err)
	}

	if sched.Principal != remainingPrincipal {
		t.Errorf("schedule principal: got %v, want %v", sched.Principal, remainingPrincipal)
	}
	if sched.TotalPrincipal != remainingPrincipal {
		t.Errorf("total principal parts (%v) != remaining principal (%v)",
			sched.TotalPrincipal, remainingPrincipal)
	}
	if len(sched.Installments) != remainingTenor {
		t.Errorf("installments count: got %d, want %d", len(sched.Installments), remainingTenor)
	}
}

// TestMoneyFormatting tests String representation of Money.
func TestMoneyFormatting(t *testing.T) {
	testCases := []struct {
		m        money.Money
		expected string
		rupees   int64
		paise    int64
	}{
		{money.FromPaise(1200000), "Rs. 12000.00", 12000, 0},
		{money.FromPaise(217860), "Rs. 2178.60", 2178, 60},
		{money.FromPaise(49315), "Rs. 493.15", 493, 15},
		{money.FromPaise(5), "Rs. 0.05", 0, 5},
		{money.FromPaise(0), "Rs. 0.00", 0, 0},
		{money.FromPaise(-150), "-Rs. 1.50", -1, 50},
	}

	for _, tc := range testCases {
		if tc.m.String() != tc.expected {
			t.Errorf("m.String() for %d paise: got %q, want %q",
				tc.m.Paise(), tc.m.String(), tc.expected)
		}
		if tc.m.Rupees() != tc.rupees {
			t.Errorf("m.Rupees() for %d paise: got %d, want %d",
				tc.m.Paise(), tc.m.Rupees(), tc.rupees)
		}
		if tc.m.SubPaise() != tc.paise {
			t.Errorf("m.SubPaise() for %d paise: got %d, want %d",
				tc.m.Paise(), tc.m.SubPaise(), tc.paise)
		}
	}
}

// TestMoneyArithmeticErrors tests overflow detection and validation errors.
func TestMoneyArithmeticErrors(t *testing.T) {
	// Negative principal error in EMI
	_, err := money.ComputeEMI(-100, 3000, 6)
	if err == nil {
		t.Errorf("expected error for negative principal in ComputeEMI, got nil")
	}

	// 0 tenor error
	_, err = money.ComputeEMI(100000, 3000, 0)
	if err == nil {
		t.Errorf("expected error for 0 tenor, got nil")
	}

	// Negative rate error
	_, err = money.ComputeEMI(100000, -100, 6)
	if err == nil {
		t.Errorf("expected error for negative rate, got nil")
	}

	// Division by zero in RoundDiv
	_, err = money.RoundDiv(100, 0)
	if err == nil {
		t.Errorf("expected error for RoundDiv by zero, got nil")
	}

	// Add overflow
	maxMoney := money.Money(1<<63 - 1)
	_, err = maxMoney.Add(1)
	if err != money.ErrArithmeticOverflow {
		t.Errorf("expected overflow error on Add, got %v", err)
	}

	// Sub overflow
	minMoney := money.Money(-1 << 63)
	_, err = minMoney.Sub(1)
	if err != money.ErrArithmeticOverflow {
		t.Errorf("expected overflow error on Sub, got %v", err)
	}
}

func TestScheduleMonthEndDueDates(t *testing.T) {
	start := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	sched, err := money.GenerateSchedule(money.FromPaise(300000), 2400, 3, start, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"2027-02-28", "2027-03-31", "2027-04-30"} {
		if got := sched.Installments[i].DueDate.Format("2006-01-02"); got != want {
			t.Errorf("installment %d due %s, want %s", i+1, got, want)
		}
	}
}

func TestRoundDivBigMatchesRoundDiv(t *testing.T) {
	for num := int64(-20); num <= 20; num++ {
		want, _ := money.RoundDiv(num, 3)
		if got := money.RoundDivBig(big.NewInt(num), big.NewInt(3)).Int64(); got != want {
			t.Errorf("RoundDivBig(%d, 3) = %d, RoundDiv = %d", num, got, want)
		}
	}
}
