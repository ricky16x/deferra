package money

import (
	"errors"
	"fmt"
	"math/big"
	"time"
)

// Money represents an amount in integer paise (1 INR = 100 paise).
// Negative values represent debits or refunds depending on context.
// Floating-point arithmetic is strictly forbidden for money.
type Money int64

// RateBps represents an interest rate or fee rate in integer basis points
// (1% = 100 bps, 24% = 2400 bps, 100% = 10000 bps).
type RateBps int64

const (
	// BpsBase is the denominator for basis points (100% = 10,000 bps).
	BpsBase int64 = 10000

	// AnnualMonths is the number of months in a year.
	AnnualMonths int64 = 12

	// DaysPerYear is the standard 365-day year used for daily simple interest.
	DaysPerYear int64 = 365

	// MonthlyBpsDivisor is 12 * 10,000 = 120,000, used to convert annual bps to monthly interest.
	MonthlyBpsDivisor int64 = AnnualMonths * BpsBase

	// DailyBpsDivisor is 365 * 10,000 = 3,650,000, used for daily simple interest.
	DailyBpsDivisor int64 = DaysPerYear * BpsBase

	// DefaultLateFee is the flat Rs 100 late fee (10,000 paise) per missed installment.
	DefaultLateFee Money = 10000

	// DefaultMdrBps is the standard 4% merchant discount rate (400 bps).
	DefaultMdrBps RateBps = 400
)

var (
	ErrNegativeAmount     = errors.New("money: amount cannot be negative")
	ErrNonPositiveAmount  = errors.New("money: amount must be strictly positive")
	ErrNegativeRate       = errors.New("money: rate cannot be negative")
	ErrInvalidTenor       = errors.New("money: tenor must be at least 1 month")
	ErrArithmeticOverflow = errors.New("money: arithmetic overflow")
	ErrDivisionByZero     = errors.New("money: division by zero")
	ErrNilSchedule        = errors.New("money: schedule cannot be nil")
)

// FromPaise creates Money from integer paise.
func FromPaise(paise int64) Money {
	return Money(paise)
}

// FromRupees creates Money from whole Rupees (1 INR = 100 paise).
func FromRupees(rupees int64) (Money, error) {
	if rupees > (1<<62)/100 || rupees < -(1<<62)/100 {
		return 0, ErrArithmeticOverflow
	}
	return Money(rupees * 100), nil
}

// Paise returns the int64 paise value.
func (m Money) Paise() int64 {
	return int64(m)
}

// Rupees returns the whole rupees part (truncated toward zero).
func (m Money) Rupees() int64 {
	return int64(m) / 100
}

// SubPaise returns the remaining paise part [0, 99].
func (m Money) SubPaise() int64 {
	p := int64(m) % 100
	if p < 0 {
		return -p
	}
	return p
}

// String formats Money as "Rs. X.YY" or "-Rs. X.YY".
func (m Money) String() string {
	if m < 0 {
		abs := -m
		return fmt.Sprintf("-Rs. %d.%02d", abs/100, abs%100)
	}
	return fmt.Sprintf("Rs. %d.%02d", m/100, m%100)
}

// Add adds two Money amounts with overflow detection.
func (m Money) Add(other Money) (Money, error) {
	r := m + other
	if (other > 0 && r < m) || (other < 0 && r > m) {
		return 0, ErrArithmeticOverflow
	}
	return r, nil
}

// Sub subtracts other from m with overflow detection.
func (m Money) Sub(other Money) (Money, error) {
	r := m - other
	if (other < 0 && r < m) || (other > 0 && r > m) {
		return 0, ErrArithmeticOverflow
	}
	return r, nil
}

// Abs returns the absolute value of Money.
func (m Money) Abs() Money {
	if m < 0 {
		return -m
	}
	return m
}

// RoundDiv performs integer division with half-up rounding (ties round away from zero for positive numbers).
// For positive integers: round(num / denom) = (num + denom/2) / denom.
func RoundDiv(num, denom int64) (int64, error) {
	if denom == 0 {
		return 0, ErrDivisionByZero
	}
	if denom < 0 {
		num = -num
		denom = -denom
	}
	if num >= 0 {
		return (num + denom/2) / denom, nil
	}
	// For negative numerator: half-down toward negative infinity (consistent magnitude rounding)
	return (num - denom/2) / denom, nil
}

// RoundDivBig performs integer division on *big.Int with half-up rounding.
func RoundDivBig(num, denom *big.Int) *big.Int {
	zero := big.NewInt(0)
	if denom.Cmp(zero) == 0 {
		panic("money: division by zero in RoundDivBig")
	}

	d := new(big.Int).Set(denom)
	n := new(big.Int).Set(num)

	if d.Sign() < 0 {
		n.Neg(n)
		d.Neg(d)
	}

	half := new(big.Int).Div(d, big.NewInt(2))
	if n.Sign() >= 0 {
		n.Add(n, half)
	} else {
		n.Sub(n, half)
	}
	return n.Quo(n, d) // truncating, like RoundDiv; Div would floor negative results
}

// ComputeMDR computes the merchant discount rate deduction and net merchant payout.
// Spec Section 2.8:
// mdr = round(financed * mdr_bps / 10000)
// payout = financed - mdr
// Both sum exactly to financed.
func ComputeMDR(financed Money, mdrBps RateBps) (Money, Money, error) {
	if financed < 0 {
		return 0, 0, ErrNegativeAmount
	}
	if mdrBps < 0 {
		return 0, 0, ErrNegativeRate
	}

	num := int64(financed) * int64(mdrBps)
	mdrPaise, err := RoundDiv(num, BpsBase)
	if err != nil {
		return 0, 0, err
	}
	mdr := Money(mdrPaise)
	payout := financed - mdr
	return mdr, payout, nil
}

// SplitReturnMDR splits a goods return amount R between merchant payable reversal and MDR reversal.
// Spec Section 2.7 & 8:
// payable reversed by amount * (1 - MDR)
// MDR income reversed by amount * MDR
// split so the paise sum exactly: payableReversal + mdrReversal == returnAmount.
func SplitReturnMDR(returnAmount Money, mdrBps RateBps) (Money, Money, error) {
	if returnAmount < 0 {
		return 0, 0, ErrNegativeAmount
	}
	if mdrBps < 0 {
		return 0, 0, ErrNegativeRate
	}

	mdrPart, _, err := ComputeMDR(returnAmount, mdrBps)
	if err != nil {
		return 0, 0, err
	}
	return returnAmount - mdrPart, mdrPart, nil
}

// ComputeDownPayment computes the down payment and financed amount based on the down payment percentage (in bps).
// financed + downPayment == orderAmount.
func ComputeDownPayment(orderAmount Money, downPaymentBps RateBps) (Money, Money, error) {
	if orderAmount < 0 {
		return 0, 0, ErrNegativeAmount
	}
	if downPaymentBps < 0 || downPaymentBps > RateBps(BpsBase) {
		return 0, 0, errors.New("money: down payment bps must be between 0 and 10000")
	}

	dpPaise, err := RoundDiv(int64(orderAmount)*int64(downPaymentBps), BpsBase)
	if err != nil {
		return 0, 0, err
	}
	downPayment := Money(dpPaise)
	financed := orderAmount - downPayment
	return financed, downPayment, nil
}

// ComputeCatchUpInterest calculates retroactive simple interest across daily balances.
// Spec Section 2.4:
// catch_up_interest = round( sum over days d of balance_d * annual_bps / (10000 * 365) )
// Sum in integer arithmetic first and round once at the end, so there is no per-day rounding drift.
func ComputeCatchUpInterest(dailyBalances []Money, annualRate RateBps) (Money, error) {
	if annualRate < 0 {
		return 0, ErrNegativeRate
	}
	if len(dailyBalances) == 0 || annualRate == 0 {
		return 0, nil
	}

	var sumBalances big.Int
	for _, bal := range dailyBalances {
		if bal < 0 {
			return 0, errors.New("money: daily balance cannot be negative")
		}
		sumBalances.Add(&sumBalances, big.NewInt(int64(bal)))
	}

	// numerator = sumBalances * annualRate
	num := new(big.Int).Mul(&sumBalances, big.NewInt(int64(annualRate)))
	denom := big.NewInt(DailyBpsDivisor) // 10000 * 365 = 3,650,000

	res := RoundDivBig(num, denom)
	if !res.IsInt64() {
		return 0, ErrArithmeticOverflow
	}
	return Money(res.Int64()), nil
}

// ComputeCatchUpInterestFlat calculates retroactive simple interest for a constant principal balance over N days.
func ComputeCatchUpInterestFlat(principal Money, days int, annualRate RateBps) (Money, error) {
	if principal < 0 {
		return 0, ErrNegativeAmount
	}
	if days < 0 {
		return 0, errors.New("money: days cannot be negative")
	}
	if days == 0 || principal == 0 || annualRate == 0 {
		return 0, nil
	}

	balances := make([]Money, days)
	for i := range balances {
		balances[i] = principal
	}
	return ComputeCatchUpInterest(balances, annualRate)
}

// ComputeEMI calculates the monthly reducing-balance installment amount in integer paise.
// Spec Section 2.4:
// reducing balance, monthly rate i = annual_bps / 12 / 10000
// EMI = P * i * (1+i)^n / ((1+i)^n - 1)
// Computed using pure rational arithmetic (*big.Int) with half-up rounding to nearest paisa.
func ComputeEMI(principal Money, annualRate RateBps, tenorMonths int) (Money, error) {
	if principal <= 0 {
		return 0, ErrNonPositiveAmount
	}
	if annualRate < 0 {
		return 0, ErrNegativeRate
	}
	if tenorMonths <= 0 {
		return 0, ErrInvalidTenor
	}

	// 0% interest loan: simple integer division with rounding
	if annualRate == 0 {
		emiPaise, err := RoundDiv(int64(principal), int64(tenorMonths))
		if err != nil {
			return 0, err
		}
		return Money(emiPaise), nil
	}

	// Monthly rate i = annualRate / 120,000
	// Let D = 120,000, r = annualRate.
	// 1 + i = (D + r) / D.
	// Reduce (D + r) / D by gcd(r, D) to keep intermediate powers smaller:
	D := MonthlyBpsDivisor
	r := int64(annualRate)

	g := gcd(r, D)
	a := (D + r) / g // numerator of 1+i reduced
	b := D / g       // denominator of 1+i reduced
	rPrime := r / g

	// Compute a^n and b^n
	bigA := big.NewInt(a)
	bigB := big.NewInt(b)

	aPowN := new(big.Int).Exp(bigA, big.NewInt(int64(tenorMonths)), nil)
	bPowN := new(big.Int).Exp(bigB, big.NewInt(int64(tenorMonths)), nil)

	// diff = a^n - b^n
	diff := new(big.Int).Sub(aPowN, bPowN)
	if diff.Sign() == 0 {
		return 0, ErrDivisionByZero
	}

	// EMI = P * r' * a^n / (b * (a^n - b^n))
	// Numerator = P * r' * a^n
	num := new(big.Int).SetInt64(int64(principal))
	num.Mul(num, big.NewInt(rPrime))
	num.Mul(num, aPowN)

	// Denominator = b * diff
	denom := new(big.Int).SetInt64(b)
	denom.Mul(denom, diff)

	emiBig := RoundDivBig(num, denom)
	if !emiBig.IsInt64() {
		return 0, ErrArithmeticOverflow
	}
	return Money(emiBig.Int64()), nil
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	if a < 0 {
		return -a
	}
	return a
}

// Installment represents a single scheduled monthly repayment.
type Installment struct {
	Seq                  int       `json:"seq"`
	DueDate              time.Time `json:"due_date"`
	PrincipalDue         Money     `json:"principal_due"`
	InterestDue          Money     `json:"interest_due"`
	CatchUpInterest      Money     `json:"catch_up_interest,omitempty"`
	TotalDue             Money     `json:"total_due"`
	OutstandingPrincipal Money     `json:"outstanding_principal"` // Remaining principal after this installment
}

// Schedule contains the full repayment plan for a converted loan.
type Schedule struct {
	Principal       Money         `json:"principal"`
	AnnualRate      RateBps       `json:"annual_rate_bps"`
	TenorMonths     int           `json:"tenor_months"`
	EMI             Money         `json:"emi"`
	CatchUpInterest Money         `json:"catch_up_interest"`
	Installments    []Installment `json:"installments"`
	TotalPrincipal  Money         `json:"total_principal"`
	TotalInterest   Money         `json:"total_interest"`
	TotalPayable    Money         `json:"total_payable"`
}

// addMonths adds n calendar months, clamping to the last day of the target month.
// time.AddDate would turn Jan 31 + 1 month into Mar 3, skipping February's EMI.
func addMonths(t time.Time, n int) time.Time {
	d := t.AddDate(0, n, 0)
	if d.Day() != t.Day() {
		d = d.AddDate(0, 0, -d.Day())
	}
	return d
}

// GenerateSchedule creates a complete installment schedule for a loan.
// Spec Section 2.4:
// - Reducing balance, monthly rate i = annual_bps / 12 / 10000
// - Each month's interest is round(outstanding * annual_bps / 120000) in paise
// - Principal part is EMI - interest
// - The last installment absorbs the remainder so principal parts sum exactly to converted principal
// - Catch-up interest is billed with the first EMI (added to interest part, not compounded into principal)
// - First EMI is due one month after startDate
func GenerateSchedule(principal Money, annualRate RateBps, tenorMonths int, startDate time.Time, catchUpInterest Money) (*Schedule, error) {
	if principal <= 0 {
		return nil, ErrNonPositiveAmount
	}
	if annualRate < 0 {
		return nil, ErrNegativeRate
	}
	if tenorMonths <= 0 {
		return nil, ErrInvalidTenor
	}
	if catchUpInterest < 0 {
		return nil, errors.New("money: catch-up interest cannot be negative")
	}

	emi, err := ComputeEMI(principal, annualRate, tenorMonths)
	if err != nil {
		return nil, err
	}

	installments := make([]Installment, tenorMonths)
	outstanding := principal
	var totalPrincipalPaid Money
	var totalInterestPaid Money

	for m := 1; m <= tenorMonths; m++ {
		dueDate := addMonths(startDate, m)
		var principalPart Money
		var interestPart Money
		var cuPart Money

		// Interest on remaining balance: round(outstanding * annual_bps / 120000)
		interestPaise, err := RoundDiv(int64(outstanding)*int64(annualRate), MonthlyBpsDivisor)
		if err != nil {
			return nil, err
		}
		interestPart = Money(interestPaise)

		if m == 1 {
			cuPart = catchUpInterest
		}

		if m == tenorMonths {
			// Spec 2.4: The last installment absorbs the remainder so principal parts sum exactly to converted principal
			principalPart = outstanding
		} else {
			principalPart = emi - interestPart
			// Defensive check: in reducing balance, principal part must be positive
			if principalPart <= 0 {
				principalPart = 1
			}
			// Don't overshoot remaining principal before final month
			if principalPart > outstanding {
				principalPart = outstanding
			}
		}

		outstanding -= principalPart
		totalDue := principalPart + interestPart + cuPart

		installments[m-1] = Installment{
			Seq:                  m,
			DueDate:              dueDate,
			PrincipalDue:         principalPart,
			InterestDue:          interestPart,
			CatchUpInterest:      cuPart,
			TotalDue:             totalDue,
			OutstandingPrincipal: outstanding,
		}

		totalPrincipalPaid += principalPart
		totalInterestPaid += (interestPart + cuPart)
	}

	return &Schedule{
		Principal:       principal,
		AnnualRate:      annualRate,
		TenorMonths:     tenorMonths,
		EMI:             emi,
		CatchUpInterest: catchUpInterest,
		Installments:    installments,
		TotalPrincipal:  totalPrincipalPaid,
		TotalInterest:   totalInterestPaid,
		TotalPayable:    totalPrincipalPaid + totalInterestPaid,
	}, nil
}

// RegenerateSchedule creates a new schedule for remaining principal over remaining tenor.
// Spec Section 2.7:
// After conversion: reduce outstanding principal by the return amount and regenerate
// the remaining schedule at the same rate over the remaining tenor.
func RegenerateSchedule(remainingPrincipal Money, annualRate RateBps, remainingTenorMonths int, fromDate time.Time) (*Schedule, error) {
	if remainingPrincipal <= 0 {
		return nil, ErrNonPositiveAmount
	}
	// Catch-up interest was already billed at conversion and is not re-billed on returns
	return GenerateSchedule(remainingPrincipal, annualRate, remainingTenorMonths, fromDate, 0)
}
