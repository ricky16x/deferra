package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/scorecard"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CustomerProfile represents a customer profile in data/profiles.jsonl per Spec Section 12.
type CustomerProfile struct {
	PAN            string      `json:"pan"`
	PANHash        string      `json:"pan_hash"`
	Mobile         string      `json:"mobile"`
	Name           string      `json:"name"`
	DateOfBirth    string      `json:"date_of_birth"`
	DeclaredIncome money.Money `json:"declared_income"` // paise
	Employment     string      `json:"employment"`
	Archetype      string      `json:"archetype"`
	Behavior       string      `json:"behavior"`
	ReturnRate     float64     `json:"return_rate"`
}

// ShopBehavior represents a shop acceptance range in data/shop_behavior.jsonl per Spec Section 12.
type ShopBehavior struct {
	MerchantID string `json:"merchant_id"`
	MinAccept  int    `json:"min_accept"`
	MaxAccept  int    `json:"max_accept"`
	Width      int    `json:"width"`
}

// SeededLoanBundle packages all entities needed for 5-database consistency.
type SeededLoanBundle struct {
	Customer     CustomerProfile
	Merchant     lending.Merchant
	Order        lending.Order
	Offer        lending.Offer
	Loan         lending.Loan
	Installments []lending.Installment
	Payments     []lending.Payment
	Disbursement ledger.PostingRequest
	Collections  []ledger.PostingRequest
	Exposure     money.Money
}

// GenerateProfiles produces synthetic customer profiles and bureau records per Spec Section 12.
func GenerateProfiles(seed int64, count int, asOf time.Time) ([]CustomerProfile, []bureau.Individual, [][]bureau.Tradeline, [][]bureau.Enquiry) {
	rng := rand.New(rand.NewSource(seed))
	gen := bureau.NewSyntheticGenerator(seed)

	profiles := make([]CustomerProfile, count)
	individuals := make([]bureau.Individual, 0, count)
	tradelines := make([][]bureau.Tradeline, 0, count)
	enquiries := make([][]bureau.Enquiry, 0, count)

	employments := []string{"salaried", "self_employed"}

	for i := 0; i < count; i++ {
		roll := rng.Float64()
		var arch string
		switch {
		case roll < 0.30:
			arch = bureau.ArchetypePrime
		case roll < 0.55:
			arch = bureau.ArchetypeNearPrime
		case roll < 0.70:
			arch = bureau.ArchetypeSubprime
		case roll < 0.90:
			arch = bureau.ArchetypeThinFile
		default:
			arch = bureau.ArchetypeNoRecord
		}

		ind, tls, enqs := gen.GenerateIndividualWithTradelines(arch, asOf)

		// Income correlated with archetype
		var income money.Money
		switch arch {
		case bureau.ArchetypePrime:
			income = money.FromPaise(int64((50000 + rng.Intn(100000)) * 100))
		case bureau.ArchetypeNearPrime:
			income = money.FromPaise(int64((35000 + rng.Intn(45000)) * 100))
		case bureau.ArchetypeSubprime:
			income = money.FromPaise(int64((20000 + rng.Intn(30000)) * 100))
		default:
			income = money.FromPaise(int64((25000 + rng.Intn(40000)) * 100))
		}

		// Behavior correlated with archetype per Spec Section 12
		var behavior string
		bRoll := rng.Float64()
		var retRate float64
		switch arch {
		case bureau.ArchetypePrime:
			retRate = 0.02 + rng.Float64()*0.03 // 2-5%
			if bRoll < 0.60 {
				behavior = "pays_free_period"
			} else if bRoll < 0.95 {
				behavior = "converts_pays_emi"
			} else {
				behavior = "misses_emi"
			}
		case bureau.ArchetypeNearPrime:
			retRate = 0.04 + rng.Float64()*0.04 // 4-8%
			if bRoll < 0.25 {
				behavior = "pays_free_period"
			} else if bRoll < 0.85 {
				behavior = "converts_pays_emi"
			} else if bRoll < 0.97 {
				behavior = "misses_emi"
			} else {
				behavior = "defaults"
			}
		case bureau.ArchetypeSubprime:
			retRate = 0.06 + rng.Float64()*0.08 // 6-14%
			if bRoll < 0.05 {
				behavior = "pays_free_period"
			} else if bRoll < 0.25 {
				behavior = "converts_pays_emi"
			} else if bRoll < 0.65 {
				behavior = "misses_emi"
			} else {
				behavior = "defaults"
			}
		default: // thin file & no record
			retRate = 0.03 + rng.Float64()*0.05
			if bRoll < 0.35 {
				behavior = "pays_free_period"
			} else if bRoll < 0.75 {
				behavior = "converts_pays_emi"
			} else if bRoll < 0.90 {
				behavior = "misses_emi"
			} else {
				behavior = "defaults"
			}
		}

		emp := employments[rng.Intn(len(employments))]

		profiles[i] = CustomerProfile{
			PAN:            ind.PAN,
			PANHash:        ind.PANHash,
			Mobile:         ind.Mobile,
			Name:           ind.Name,
			DateOfBirth:    ind.DOB.Format("2006-01-02"),
			DeclaredIncome: income,
			Employment:     emp,
			Archetype:      arch,
			Behavior:       behavior,
			ReturnRate:     retRate,
		}

		if arch != bureau.ArchetypeNoRecord {
			individuals = append(individuals, ind)
			tradelines = append(tradelines, tls)
			enquiries = append(enquiries, enqs)
		}
	}

	return profiles, individuals, tradelines, enquiries
}

// GenerateShopBehaviors produces per-shop acceptance ranges per Spec Section 12:
// Each shop gets a random lower bound (default 10 to 70) and a random width (default 10 to 30, capped at 95).
func GenerateShopBehaviors(seed int64, shopCount int) []ShopBehavior {
	rng := rand.New(rand.NewSource(seed + 100))
	behaviors := make([]ShopBehavior, shopCount)

	for i := 0; i < shopCount; i++ {
		minAccept := 10 + rng.Intn(61) // 10 to 70
		width := 10 + rng.Intn(21)     // 10 to 30
		maxAccept := minAccept + width
		if maxAccept > 95 {
			maxAccept = 95
		}

		behaviors[i] = ShopBehavior{
			MerchantID: fmt.Sprintf("merch_%04d", i+1),
			MinAccept:  minAccept,
			MaxAccept:  maxAccept,
			Width:      width,
		}
	}
	return behaviors
}

// GenerateMerchants produces merchant records for lending_db.merchants per Spec Section 12.
func GenerateMerchants(seed int64, shopCount int, behaviors []ShopBehavior) []lending.Merchant {
	rng := rand.New(rand.NewSource(seed + 200))
	categories := []string{"electronics", "fashion", "appliances", "home_decor", "travel", "fitness", "books"}

	merchants := make([]lending.Merchant, shopCount)
	for i := 0; i < shopCount; i++ {
		mID := behaviors[i].MerchantID
		cat := categories[rng.Intn(len(categories))]
		rating := 3.0 + rng.Float64()*2.0 // 3.00 to 5.00
		if rating > 5.0 {
			rating = 5.0
		}

		// Deterministic 32-char secret
		mac := hmac.New(sha256.New, []byte(fmt.Sprintf("secret_seed_%d", seed)))
		mac.Write([]byte(mID))
		secret := hex.EncodeToString(mac.Sum(nil))[:32]

		retRate := 0.02 + rng.Float64()*0.08 // 2% to 10%

		merchants[i] = lending.Merchant{
			ID:         mID,
			Name:       fmt.Sprintf("Shop %04d %s", i+1, strings.Title(cat)),
			Category:   cat,
			Rating:     rating,
			Secret:     secret,
			ReturnRate: retRate,
		}
	}
	return merchants
}

// GenerateReturningLoans creates ~20,000 returning customer loans with full 5-database consistency.
func GenerateReturningLoans(seed int64, count int, profiles []CustomerProfile, merchants []lending.Merchant, asOf time.Time) []SeededLoanBundle {
	rng := rand.New(rand.NewSource(seed + 300))
	if len(profiles) == 0 || len(merchants) == 0 {
		return nil
	}

	bundles := make([]SeededLoanBundle, count)
	exposureCap := scorecard.DefaultConfigV1().ExposureCapReturning
	openPrincipal := make(map[string]money.Money)

	states := []string{
		lending.StateActiveInterestFree,
		lending.StateActiveEMI,
		lending.StateClosed,
		lending.StateDelinquent,
	}

	for i := 0; i < count; i++ {
		prof := profiles[i%len(profiles)]
		merch := merchants[rng.Intn(len(merchants))]

		custID := fmt.Sprintf("cust_%s", prof.PANHash[:10])
		orderID := fmt.Sprintf("ord_seed_%05d", i+1)
		offerID := fmt.Sprintf("off_seed_%05d", i+1)
		loanID := int64(i + 1)

		state := states[rng.Intn(len(states))]
		// Overwrite state based on customer hidden behavior if subprime/defaults
		if prof.Behavior == "defaults" {
			state = lending.StateDelinquent
		} else if prof.Behavior == "pays_free_period" {
			if rng.Float64() < 0.60 {
				state = lending.StateClosed
			} else {
				state = lending.StateActiveInterestFree
			}
		}

		// Principal between Rs 5,000 and Rs 40,000
		principalPaise := int64((5000 + rng.Intn(35000)) * 100)
		principal := money.FromPaise(principalPaise)
		// With more loans than people a customer gets several: keep the open ones within the cap
		if state != lending.StateClosed {
			if openPrincipal[custID]+principal > exposureCap {
				state = lending.StateClosed
			} else {
				openPrincipal[custID] += principal
			}
		}
		freeDays := 35 + rng.Intn(21) // 35 to 55 days
		annualRateBps := money.RateBps(2400 + rng.Intn(2400))
		tenor := 3
		if rng.Float64() < 0.5 {
			tenor = 6
		}

		disbursedAt := asOf.AddDate(0, 0, -(freeDays + 30))
		freeEndDate := disbursedAt.AddDate(0, 0, freeDays)

		mdr, payout, _ := money.ComputeMDR(principal, 400)

		loan := lending.Loan{
			ID:            loanID,
			OrderID:       orderID,
			CustomerID:    custID,
			MerchantID:    merch.ID,
			Principal:     principal,
			DownPayment:   0,
			MDR:           mdr,
			Tier:          2,
			FreeDays:      freeDays,
			FreeEndDate:   freeEndDate,
			AnnualRateBps: annualRateBps,
			TenorMonths:   tenor,
			State:         state,
			DisbursedAt:   &disbursedAt,
			Source:        "seed",
			CreatedAt:     disbursedAt,
		}

		order := lending.Order{
			OrderID:    orderID,
			MerchantID: merch.ID,
			CustomerID: custID,
			Amount:     principal,
			Status:     lending.OrderStatusFunded,
			Source:     "seed",
			CreatedAt:  disbursedAt,
		}

		offer := lending.Offer{
			ID:         offerID,
			OrderID:    orderID,
			DecisionID: int64(i + 1),
			Status:     lending.OfferStatusAccepted,
			Source:     "seed",
			CreatedAt:  disbursedAt,
		}

		// Ledger disbursement posting:
		// Dr customer_principal_receivable (financed)
		// Cr merchant_payable (financed - mdr)
		// Cr mdr_income (mdr)
		disbPosting := ledger.PostingRequest{
			IdempotencyKey: fmt.Sprintf("loan_%d:disburse", loanID),
			Description:    "loan disbursement",
			Source:         "seed",
			Entries: []ledger.EntryRequest{
				{
					AccountType: ledger.AccountTypeCustomerPrincipalReceivable,
					OwnerID:     custID,
					Debit:       principal,
					Credit:      0,
				},
				{
					AccountType: ledger.AccountTypeMerchantPayable,
					OwnerID:     merch.ID,
					Debit:       0,
					Credit:      payout,
				},
				{
					AccountType: ledger.AccountTypeMDRIncome,
					OwnerID:     "platform",
					Debit:       0,
					Credit:      mdr,
				},
			},
		}

		var installments []lending.Installment
		var payments []lending.Payment
		var collPostings []ledger.PostingRequest
		exposure := principal

		if state != lending.StateActiveInterestFree {
			// Loan has installments
			catchUp := lending.ComputeCatchUpInterest(principal, annualRateBps, freeDays)
			sched, err := money.GenerateSchedule(principal, annualRateBps, tenor, freeEndDate, catchUp)
			if err == nil {
				installments = make([]lending.Installment, len(sched.Installments))
				paidPrincipal := money.Money(0)

				for sIdx, s := range sched.Installments {
					instID := int64(loanID*10 + int64(s.Seq))
					status := lending.InstallmentScheduled

					if state == lending.StateClosed {
						status = lending.InstallmentPaid
					} else if state == lending.StateActiveEMI && sIdx == 0 {
						status = lending.InstallmentPaid
					} else if state == lending.StateDelinquent && sIdx == 0 {
						status = lending.InstallmentLate
					}

					interest := s.InterestDue + s.CatchUpInterest
					installments[sIdx] = lending.Installment{
						ID:             instID,
						LoanID:         loanID,
						Seq:            s.Seq,
						DueDate:        s.DueDate,
						PrincipalDue:   s.PrincipalDue,
						InterestDue:    interest,
						Status:         status,
						LateFeeCharged: (status == lending.InstallmentLate),
						Source:         "seed",
					}

					if status == lending.InstallmentPaid {
						paidPrincipal += s.PrincipalDue
						payments = append(payments, lending.Payment{
							InstallmentID: instID,
							Attempt:       1,
							Amount:        s.PrincipalDue + interest,
							Source:        "seed",
						})

						// Collection posting
						collPostings = append(collPostings, ledger.PostingRequest{
							IdempotencyKey: fmt.Sprintf("inst_%d:attempt_1", instID),
							Description:    "installment collection",
							Source:         "seed",
							Entries: []ledger.EntryRequest{
								{
									AccountType: ledger.AccountTypeCash,
									OwnerID:     "platform",
									Debit:       s.PrincipalDue + interest,
									Credit:      0,
								},
								{
									AccountType: ledger.AccountTypeCustomerPrincipalReceivable,
									OwnerID:     custID,
									Debit:       0,
									Credit:      s.PrincipalDue,
								},
								{
									AccountType: ledger.AccountTypeInterestIncome,
									OwnerID:     "platform",
									Debit:       0,
									Credit:      interest,
								},
							},
						})
					}
				}

				if state == lending.StateClosed {
					exposure = 0
				} else {
					exposure = principal - paidPrincipal
				}
			}
		}

		bundles[i] = SeededLoanBundle{
			Customer:     prof,
			Merchant:     merch,
			Order:        order,
			Offer:        offer,
			Loan:         loan,
			Installments: installments,
			Payments:     payments,
			Disbursement: disbPosting,
			Collections:  collPostings,
			Exposure:     exposure,
		}
	}

	return bundles
}

// WriteFiles writes profiles.jsonl and shop_behavior.jsonl to data directory.
func WriteFiles(dataDir string, profiles []CustomerProfile, behaviors []ShopBehavior) error {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	// 1. Write profiles.jsonl
	profFile, err := os.Create(filepath.Join(dataDir, "profiles.jsonl"))
	if err != nil {
		return fmt.Errorf("create profiles.jsonl: %w", err)
	}
	defer profFile.Close()

	pWriter := bufio.NewWriter(profFile)
	for _, p := range profiles {
		bytes, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := pWriter.Write(append(bytes, '\n')); err != nil {
			return err
		}
	}
	if err := pWriter.Flush(); err != nil {
		return err
	}

	// 2. Write shop_behavior.jsonl
	shopFile, err := os.Create(filepath.Join(dataDir, "shop_behavior.jsonl"))
	if err != nil {
		return fmt.Errorf("create shop_behavior.jsonl: %w", err)
	}
	defer shopFile.Close()

	sWriter := bufio.NewWriter(shopFile)
	for _, b := range behaviors {
		bytes, err := json.Marshal(b)
		if err != nil {
			return err
		}
		if _, err := sWriter.Write(append(bytes, '\n')); err != nil {
			return err
		}
	}
	return sWriter.Flush()
}

// DatabaseConfig holds connection strings for the five databases.
type DatabaseConfig struct {
	BureauURL   string
	IdentityURL string
	DecisionURL string
	LendingURL  string
	LedgerURL   string
}

func DefaultDBConfig() DatabaseConfig {
	pgHost := os.Getenv("PGHOST")
	if pgHost == "" {
		pgHost = "localhost"
	}
	pgPort := os.Getenv("PGPORT")
	if pgPort == "" {
		pgPort = "5432"
	}

	return DatabaseConfig{
		BureauURL:   fmt.Sprintf("postgres://postgres:postgres@%s:%s/bureau_db?sslmode=disable", pgHost, pgPort),
		IdentityURL: fmt.Sprintf("postgres://postgres:postgres@%s:%s/identity_db?sslmode=disable", pgHost, pgPort),
		DecisionURL: fmt.Sprintf("postgres://postgres:postgres@%s:%s/decision_db?sslmode=disable", pgHost, pgPort),
		LendingURL:  fmt.Sprintf("postgres://postgres:postgres@%s:%s/lending_db?sslmode=disable", pgHost, pgPort),
		LedgerURL:   fmt.Sprintf("postgres://postgres:postgres@%s:%s/ledger_db?sslmode=disable", pgHost, pgPort),
	}
}

// ResetRunData removes only rows where source = 'run' across all 5 databases per Spec Section 12.
func ResetRunData(ctx context.Context, cfg DatabaseConfig) error {
	slog.Info("resetting run-generated data across all five databases")

	cleanups := []struct {
		dbName string
		url    string
		stmts  []string
	}{
		{
			dbName: "identity_db",
			url:    cfg.IdentityURL,
			stmts: []string{
				"DELETE FROM consents WHERE source = 'run'",
				"DELETE FROM customers WHERE source = 'run'",
			},
		},
		{
			dbName: "decision_db",
			url:    cfg.DecisionURL,
			stmts: []string{
				"DELETE FROM outbox WHERE topic != ''",
				"DELETE FROM decision_rule_results WHERE decision_id IN (SELECT id FROM decisions WHERE source = 'run')",
				"DELETE FROM decisions WHERE source = 'run'",
			},
		},
		{
			dbName: "lending_db",
			url:    cfg.LendingURL,
			stmts: []string{
				"DELETE FROM outbox WHERE topic != ''",
				"DELETE FROM returns WHERE source = 'run'",
				"DELETE FROM payments WHERE source = 'run'",
				"DELETE FROM installments WHERE source = 'run'",
				"DELETE FROM loans WHERE source = 'run'",
				"DELETE FROM offers WHERE source = 'run'",
				"DELETE FROM orders WHERE source = 'run'",
				"DELETE FROM customer_exposure WHERE source = 'run'",
				// Run loans of seeded customers are gone: bring their exposure back in line.
				`UPDATE customer_exposure e SET outstanding_principal = (
					SELECT COALESCE(SUM(` + lending.OutstandingPrincipalSQL + `), 0) FROM loans l WHERE l.customer_id = e.customer_id)`,
			},
		},
		{
			dbName: "ledger_db",
			url:    cfg.LedgerURL,
			stmts: []string{
				"DELETE FROM entries WHERE posting_id IN (SELECT id FROM postings WHERE source = 'run')",
				"DELETE FROM postings WHERE source = 'run'",
			},
		},
		{
			dbName: "bureau_db",
			url:    cfg.BureauURL,
			stmts: []string{
				"DELETE FROM reports_pulled WHERE source = 'run'",
				"DELETE FROM enquiries WHERE source = 'run'",
				"DELETE FROM tradelines WHERE source = 'run'",
				"DELETE FROM individuals WHERE source = 'run'",
			},
		},
	}

	for _, c := range cleanups {
		pool, err := pgxx.NewPool(ctx, pgxx.Config{URL: c.url})
		if err != nil {
			return fmt.Errorf("connect to %s for reset: %w", c.dbName, err)
		}
		for _, stmt := range c.stmts {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				pool.Close()
				return fmt.Errorf("reset %s failed on %s: %w", c.dbName, stmt, err)
			}
		}
		pool.Close()
	}
	slog.Info("reset-run completed successfully")
	return nil
}

// SeedDatabases executes idempotent bulk inserts into all 5 databases.
func SeedDatabases(ctx context.Context, cfg DatabaseConfig, individuals []bureau.Individual, tradelines [][]bureau.Tradeline, enquiries [][]bureau.Enquiry, merchants []lending.Merchant, bundles []SeededLoanBundle) error {
	slog.Info("seeding bureau_db", "individuals", len(individuals))
	bureauPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: cfg.BureauURL})
	if err != nil {
		return fmt.Errorf("connect bureau_db: %w", err)
	}
	defer bureauPool.Close()

	// 1. Seed bureau_db
	tx, err := bureauPool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	for i, ind := range individuals {
		var indID int64
		err := tx.QueryRow(ctx, `
			INSERT INTO individuals (pan_hash, pan, name, dob, mobile, score, archetype, source, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'seed', $8)
			ON CONFLICT (pan_hash) DO UPDATE SET score = EXCLUDED.score
			RETURNING id
		`, ind.PANHash, ind.PAN, ind.Name, ind.DOB, ind.Mobile, ind.Score, ind.Archetype, ind.CreatedAt).Scan(&indID)
		if err != nil {
			return fmt.Errorf("insert individual %s: %w", ind.PANHash, err)
		}

		if i < len(tradelines) {
			for _, tl := range tradelines[i] {
				_, _ = tx.Exec(ctx, `
					INSERT INTO tradelines (individual_id, pan_hash, lender, type, sanctioned, outstanding, emi, opened, status, worst_dpd_12m, missed_payments_24m, source, created_at)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'seed', NOW())
				`, indID, ind.PANHash, tl.Lender, tl.Type, tl.Sanctioned.Paise(), tl.Outstanding.Paise(), tl.EMI.Paise(), tl.Opened, tl.Status, tl.WorstDPD12m, tl.MissedPayments24m)
			}
		}

		if i < len(enquiries) {
			for _, enq := range enquiries[i] {
				_, _ = tx.Exec(ctx, `
					INSERT INTO enquiries (pan_hash, requester, purpose, ts, source)
					VALUES ($1, $2, $3, $4, 'seed')
				`, enq.PANHash, enq.Requester, enq.Purpose, enq.TS)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit bureau_db: %w", err)
	}

	// 2. Seed identity_db
	slog.Info("seeding identity_db")
	idPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: cfg.IdentityURL})
	if err != nil {
		return fmt.Errorf("connect identity_db: %w", err)
	}
	defer idPool.Close()

	idTx, err := idPool.Begin(ctx)
	if err != nil {
		return err
	}
	defer idTx.Rollback(ctx)

	for _, b := range bundles {
		custID := fmt.Sprintf("cust_%s", b.Customer.PANHash[:10])
		_, err := idTx.Exec(ctx, `
			INSERT INTO customers (id, mobile, pan_hash, monthly_income, employment_type, date_of_birth, source, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'seed', NOW())
			ON CONFLICT (id) DO NOTHING
		`, custID, b.Customer.Mobile, b.Customer.PANHash, b.Customer.DeclaredIncome.Paise(), b.Customer.Employment, b.Customer.DateOfBirth)
		if err != nil {
			return fmt.Errorf("insert customer %s: %w", custID, err)
		}

		_, _ = idTx.Exec(ctx, `
			INSERT INTO consents (customer_id, purpose, text_version, ts, source, created_at)
			VALUES ($1, 'credit_assessment', 'v1', $2, 'seed', NOW())
		`, custID, time.Now().UnixMilli())
	}
	if err := idTx.Commit(ctx); err != nil {
		return fmt.Errorf("commit identity_db: %w", err)
	}

	// 3. Seed decision_db
	slog.Info("seeding decision_db")
	decPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: cfg.DecisionURL})
	if err != nil {
		return fmt.Errorf("connect decision_db: %w", err)
	}
	defer decPool.Close()

	decTx, err := decPool.Begin(ctx)
	if err != nil {
		return err
	}
	defer decTx.Rollback(ctx)

	// Ensure scorecard_config v1 exists
	v1JSON, _ := json.Marshal(scorecard.DefaultConfigV1())
	_, _ = decTx.Exec(ctx, `
		INSERT INTO scorecard_configs (version, config_json, active, created_at)
		VALUES (1, $1, true, NOW())
		ON CONFLICT (version) DO UPDATE SET config_json = EXCLUDED.config_json
	`, v1JSON)

	for _, b := range bundles {
		custID := fmt.Sprintf("cust_%s", b.Customer.PANHash[:10])
		_, _ = decTx.Exec(ctx, `
			INSERT INTO decisions (order_id, customer_id, config_version, inputs_json, score, outcome, financed_amount, down_payment, tier, free_days, annual_rate_bps, tenors, reasons_json, source, created_at)
			VALUES ($1, $2, 1, '{}', 750, 'APPROVED', $3, 0, $4, $5, $6, '[]', '[]', 'seed', $7)
			ON CONFLICT (order_id) DO NOTHING
		`, b.Order.OrderID, custID, b.Loan.Principal.Paise(), b.Loan.Tier, b.Loan.FreeDays, b.Loan.AnnualRateBps, b.Loan.CreatedAt)
	}
	if err := decTx.Commit(ctx); err != nil {
		return fmt.Errorf("commit decision_db: %w", err)
	}

	// 4. Seed lending_db
	slog.Info("seeding lending_db", "merchants", len(merchants), "loans", len(bundles))
	lendPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: cfg.LendingURL})
	if err != nil {
		return fmt.Errorf("connect lending_db: %w", err)
	}
	defer lendPool.Close()

	lendTx, err := lendPool.Begin(ctx)
	if err != nil {
		return err
	}
	defer lendTx.Rollback(ctx)

	for _, m := range merchants {
		_, _ = lendTx.Exec(ctx, `
			INSERT INTO merchants (id, name, category, rating, secret, return_rate, source)
			VALUES ($1, $2, $3, $4, $5, $6, 'seed')
			ON CONFLICT (id) DO UPDATE SET secret = EXCLUDED.secret, rating = EXCLUDED.rating
		`, m.ID, m.Name, m.Category, m.Rating, m.Secret, m.ReturnRate)
	}

	// A customer can have several seeded loans: their exposure is the sum.
	exposure := make(map[string]money.Money)
	for _, b := range bundles {
		exposure[b.Loan.CustomerID] += b.Exposure
	}

	for _, b := range bundles {
		if _, err := lendTx.Exec(ctx, `
			INSERT INTO orders (order_id, merchant_id, customer_id, amount, status, source, created_at)
			VALUES ($1, $2, $3, $4, $5, 'seed', $6)
			ON CONFLICT (order_id) DO NOTHING
		`, b.Order.OrderID, b.Order.MerchantID, b.Order.CustomerID, b.Order.Amount.Paise(), b.Order.Status, b.Order.CreatedAt); err != nil {
			return fmt.Errorf("insert order %s: %w", b.Order.OrderID, err)
		}

		expiresAt := b.Offer.CreatedAt.Add(15 * time.Minute)
		if _, err := lendTx.Exec(ctx, `
			INSERT INTO offers (id, order_id, decision_id, terms_json, expires_at, status, source, created_at)
			VALUES ($1, $2, $3, '{}', $4, $5, 'seed', $6)
			ON CONFLICT (id) DO NOTHING
		`, b.Offer.ID, b.Offer.OrderID, b.Offer.DecisionID, expiresAt, b.Offer.Status, b.Offer.CreatedAt); err != nil {
			return fmt.Errorf("insert offer %s: %w", b.Offer.ID, err)
		}

		var loanID int64
		err := lendTx.QueryRow(ctx, `
			INSERT INTO loans (id, order_id, customer_id, merchant_id, principal, down_payment, mdr, tier, free_days, free_end_date, annual_rate_bps, tenor_months, state, disbursed_at, source, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, 'seed', $15)
			ON CONFLICT (order_id) DO UPDATE SET state = EXCLUDED.state
			RETURNING id
		`, b.Loan.ID, b.Loan.OrderID, b.Loan.CustomerID, b.Loan.MerchantID, b.Loan.Principal.Paise(), b.Loan.DownPayment.Paise(), b.Loan.MDR.Paise(), b.Loan.Tier, b.Loan.FreeDays, b.Loan.FreeEndDate, b.Loan.AnnualRateBps, b.Loan.TenorMonths, b.Loan.State, b.Loan.DisbursedAt, b.Loan.CreatedAt).Scan(&loanID)
		if err != nil {
			return fmt.Errorf("insert loan %s: %w", b.Loan.OrderID, err)
		}

		if _, err := lendTx.Exec(ctx, `
			INSERT INTO customer_exposure (customer_id, outstanding_principal, source)
			VALUES ($1, $2, 'seed')
			ON CONFLICT (customer_id) DO UPDATE SET outstanding_principal = EXCLUDED.outstanding_principal
		`, b.Loan.CustomerID, exposure[b.Loan.CustomerID].Paise()); err != nil {
			return fmt.Errorf("insert exposure %s: %w", b.Loan.CustomerID, err)
		}

		for _, in := range b.Installments {
			var instID int64
			err := lendTx.QueryRow(ctx, `
				INSERT INTO installments (id, loan_id, seq, due_date, principal_due, interest_due, status, late_fee_charged, source)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'seed')
				ON CONFLICT (loan_id, seq) DO UPDATE SET status = EXCLUDED.status
				RETURNING id
			`, in.ID, loanID, in.Seq, in.DueDate, in.PrincipalDue.Paise(), in.InterestDue.Paise(), in.Status, in.LateFeeCharged).Scan(&instID)
			if err != nil {
				return fmt.Errorf("insert installment for loan %d: %w", loanID, err)
			}
			if in.Status == lending.InstallmentPaid {
				if _, err := lendTx.Exec(ctx, `
					INSERT INTO payments (installment_id, attempt, amount, source, created_at)
					VALUES ($1, 1, $2, 'seed', $3)
					ON CONFLICT (installment_id, attempt) DO NOTHING
				`, instID, in.PrincipalDue.Paise()+in.InterestDue.Paise(), in.DueDate); err != nil {
					return fmt.Errorf("insert payment for inst %d: %w", instID, err)
				}
			}
		}
	}
	_, _ = lendTx.Exec(ctx, `SELECT setval(pg_get_serial_sequence('loans', 'id'), COALESCE((SELECT MAX(id) FROM loans), 1))`)
	_, _ = lendTx.Exec(ctx, `SELECT setval(pg_get_serial_sequence('installments', 'id'), COALESCE((SELECT MAX(id) FROM installments), 1))`)
	if err := lendTx.Commit(ctx); err != nil {
		return fmt.Errorf("commit lending_db: %w", err)
	}

	// 5. Seed ledger_db
	slog.Info("seeding ledger_db")
	ledgerPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: cfg.LedgerURL})
	if err != nil {
		return fmt.Errorf("connect ledger_db: %w", err)
	}
	defer ledgerPool.Close()

	ledgerStore := ledger.NewPGStore(ledgerPool)
	for _, b := range bundles {
		_, _, _ = ledgerStore.RecordPosting(ctx, b.Disbursement)
		for _, cp := range b.Collections {
			_, _, _ = ledgerStore.RecordPosting(ctx, cp)
		}
	}

	slog.Info("database seeding completed successfully")
	return nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	seedFlag := flag.Int64("seed", 42, "random seed for reproducibility")
	shopsFlag := flag.Int("shops", 1000, "number of merchants to seed")
	peopleFlag := flag.Int("people", 50000, "number of synthetic individuals")
	returningFlag := flag.Int("returning-customers", 20000, "number of returning customer loans")
	dataDirFlag := flag.String("data-dir", "data", "directory for profiles and shop behavior JSONL")
	skipDBFlag := flag.Bool("skip-db", false, "skip database seeding and generate files only")
	resetRunFlag := flag.Bool("reset-run", false, "only execute reset-run to purge run data")
	flag.Parse()

	ctx := context.Background()
	cfg := DefaultDBConfig()

	if *resetRunFlag {
		if err := ResetRunData(ctx, cfg); err != nil {
			slog.Error("reset-run failed", "error", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	slog.Info("starting seed generator", "seed", *seedFlag, "shops", *shopsFlag, "people", *peopleFlag, "returning", *returningFlag)

	asOf := time.Now().UTC()

	// 1. Generate synthetic profiles and bureau data
	profiles, individuals, tradelines, enquiries := GenerateProfiles(*seedFlag, *peopleFlag, asOf)
	slog.Info("generated profiles", "count", len(profiles), "individuals", len(individuals))

	// 2. Generate shop behaviors and merchants
	behaviors := GenerateShopBehaviors(*seedFlag, *shopsFlag)
	merchants := GenerateMerchants(*seedFlag, *shopsFlag, behaviors)
	slog.Info("generated shops", "count", len(merchants))

	// 3. Write data/profiles.jsonl and data/shop_behavior.jsonl
	if err := WriteFiles(*dataDirFlag, profiles, behaviors); err != nil {
		slog.Error("failed to write data files", "error", err)
		os.Exit(1)
	}
	slog.Info("wrote data files", "dir", *dataDirFlag)

	if *skipDBFlag {
		slog.Info("skipping database seeding as requested (--skip-db)")
		return
	}

	// 4. Generate returning customer loans
	bundles := GenerateReturningLoans(*seedFlag, *returningFlag, profiles, merchants, asOf)
	slog.Info("generated returning loan bundles", "count", len(bundles))

	// 5. Seed databases
	if err := SeedDatabases(ctx, cfg, individuals, tradelines, enquiries, merchants, bundles); err != nil {
		slog.Error("database seeding failed", "error", err)
		os.Exit(1)
	}

	slog.Info("seed completed successfully")
}
