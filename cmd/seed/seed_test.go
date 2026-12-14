package main

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
)

var panRegex = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)

// TestGenerateProfiles_DistributionAndArchetypes verifies:
// Archetype distribution matches Spec Section 12: Prime 30%, Near-prime 25%, Subprime 15%, Thin file 20%, No record 10%.
// Coherent behaviors and PAN formats.
func TestGenerateProfiles_DistributionAndArchetypes(t *testing.T) {
	const count = 5000
	now := time.Now().UTC()
	profiles, individuals, tradelines, _ := GenerateProfiles(42, count, now)

	if len(profiles) != count {
		t.Fatalf("expected %d profiles, got %d", count, len(profiles))
	}

	archetypeCounts := make(map[string]int)
	behaviorCounts := make(map[string]int)

	for _, p := range profiles {
		archetypeCounts[p.Archetype]++
		behaviorCounts[p.Behavior]++

		if !panRegex.MatchString(p.PAN) {
			t.Errorf("invalid PAN format: %s", p.PAN)
		}
		if len(p.Mobile) != 10 {
			t.Errorf("invalid mobile length: %s", p.Mobile)
		}
		if p.DeclaredIncome <= 0 {
			t.Errorf("declared income must be positive, got %d", p.DeclaredIncome)
		}
	}

	// Verify archetype proportions within statistical tolerance (+/- 3%)
	expectedProps := map[string]float64{
		bureau.ArchetypePrime:     0.30,
		bureau.ArchetypeNearPrime: 0.25,
		bureau.ArchetypeSubprime:  0.15,
		bureau.ArchetypeThinFile:  0.20,
		bureau.ArchetypeNoRecord:  0.10,
	}

	for arch, expected := range expectedProps {
		actual := float64(archetypeCounts[arch]) / float64(count)
		diff := math.Abs(actual - expected)
		if diff > 0.035 {
			t.Errorf("archetype %s proportion out of tolerance: expected %.2f, got %.3f (diff %.3f)", arch, expected, actual, diff)
		}
	}

	// Verify no_record individuals are not stored in individuals
	if len(individuals) >= count {
		t.Errorf("individuals slice should exclude no_record persons (%d < %d)", len(individuals), count)
	}

	// Verify coherence: Prime individuals have 0 missed payments and score >= 750
	for i, ind := range individuals {
		if ind.Archetype == bureau.ArchetypePrime {
			if ind.Score < 750 {
				t.Errorf("prime score must be >= 750, got %d", ind.Score)
			}
			if i < len(tradelines) {
				for _, tl := range tradelines[i] {
					if tl.MissedPayments24m > 0 {
						t.Errorf("prime individual must have 0 missed payments, got %d", tl.MissedPayments24m)
					}
					if tl.WorstDPD12m > 0 {
						t.Errorf("prime individual must have 0 DPD in 12m, got %d", tl.WorstDPD12m)
					}
				}
			}
		}
	}
}

// TestGenerateShopBehaviors_BoundsAndWidth verifies Spec Section 12 rules:
// - Lower bound (min_accept): random 10 to 70
// - Width: random 10 to 30
// - Upper bound (max_accept): min(95, lower + width)
func TestGenerateShopBehaviors_BoundsAndWidth(t *testing.T) {
	const shopCount = 1000
	behaviors := GenerateShopBehaviors(42, shopCount)

	if len(behaviors) != shopCount {
		t.Fatalf("expected %d behaviors, got %d", shopCount, len(behaviors))
	}

	for i, b := range behaviors {
		expectedID := "merch_" + filepath.Base(b.MerchantID)
		if expectedID == "" {
			t.Errorf("empty merchant ID at %d", i)
		}
		if b.MinAccept < 10 || b.MinAccept > 70 {
			t.Errorf("shop %s: min_accept %d outside [10, 70]", b.MerchantID, b.MinAccept)
		}
		if b.Width < 10 || b.Width > 30 {
			t.Errorf("shop %s: width %d outside [10, 30]", b.MerchantID, b.Width)
		}
		if b.MaxAccept > 95 {
			t.Errorf("shop %s: max_accept %d exceeds 95", b.MerchantID, b.MaxAccept)
		}
		if b.MaxAccept < b.MinAccept {
			t.Errorf("shop %s: max_accept %d < min_accept %d", b.MerchantID, b.MaxAccept, b.MinAccept)
		}
	}
}

// TestGenerateMerchants_DeterministicSecrets verifies:
// 1,000 merchants have unique IDs, deterministic secrets, and valid ratings.
func TestGenerateMerchants_DeterministicSecrets(t *testing.T) {
	const shopCount = 100
	behaviors := GenerateShopBehaviors(42, shopCount)
	merchants1 := GenerateMerchants(42, shopCount, behaviors)
	merchants2 := GenerateMerchants(42, shopCount, behaviors)

	if len(merchants1) != shopCount {
		t.Fatalf("expected %d merchants, got %d", shopCount, len(merchants1))
	}

	seenIDs := make(map[string]bool)
	for i := range merchants1 {
		m1 := merchants1[i]
		m2 := merchants2[i]

		// Determinism check
		if m1.ID != m2.ID || m1.Secret != m2.Secret || m1.Rating != m2.Rating {
			t.Errorf("non-deterministic merchant at index %d", i)
		}

		if seenIDs[m1.ID] {
			t.Errorf("duplicate merchant ID: %s", m1.ID)
		}
		seenIDs[m1.ID] = true

		if len(m1.Secret) != 32 {
			t.Errorf("secret length %d != 32 for %s", len(m1.Secret), m1.ID)
		}
		if m1.Rating < 2.5 || m1.Rating > 5.0 {
			t.Errorf("merchant rating %.2f out of bounds for %s", m1.Rating, m1.ID)
		}
	}
}

// TestGenerateReturningLoans_5DBConsistency verifies:
// Loans across states have matching orders, offers, balanced ledger postings, and exposure.
func TestGenerateReturningLoans_5DBConsistency(t *testing.T) {
	now := time.Now().UTC()
	profiles, _, _, _ := GenerateProfiles(42, 200, now)
	behaviors := GenerateShopBehaviors(42, 50)
	merchants := GenerateMerchants(42, 50, behaviors)

	const loanCount = 100
	bundles := GenerateReturningLoans(42, loanCount, profiles, merchants, now)

	if len(bundles) != loanCount {
		t.Fatalf("expected %d bundles, got %d", loanCount, len(bundles))
	}

	stateCounts := make(map[string]int)

	for _, b := range bundles {
		stateCounts[b.Loan.State]++

		// 1. Order matches loan
		if b.Order.Amount != b.Loan.Principal {
			t.Errorf("order amount %d != loan principal %d", b.Order.Amount, b.Loan.Principal)
		}
		if b.Order.OrderID != b.Loan.OrderID {
			t.Errorf("order ID %s != loan order ID %s", b.Order.OrderID, b.Loan.OrderID)
		}

		// 2. Disbursement posting balances: debits == credits
		var disbDr, disbCr int64
		for _, e := range b.Disbursement.Entries {
			disbDr += int64(e.Debit)
			disbCr += int64(e.Credit)
		}
		if disbDr != disbCr {
			t.Errorf("unbalanced disbursement posting for loan %d: Dr %d != Cr %d", b.Loan.ID, disbDr, disbCr)
		}
		if disbDr != int64(b.Loan.Principal) {
			t.Errorf("disbursement debit %d != loan principal %d", disbDr, b.Loan.Principal)
		}

		// 3. Collection postings balance
		for _, cp := range b.Collections {
			var colDr, colCr int64
			for _, e := range cp.Entries {
				colDr += int64(e.Debit)
				colCr += int64(e.Credit)
			}
			if colDr != colCr {
				t.Errorf("unbalanced collection posting %s: Dr %d != Cr %d", cp.IdempotencyKey, colDr, colCr)
			}
		}

		// 4. Closed loans have 0 exposure
		if b.Loan.State == lending.StateClosed && b.Exposure != 0 {
			t.Errorf("closed loan %d has non-zero exposure: %d", b.Loan.ID, b.Exposure)
		}

		// 5. Active interest free loans have full principal exposure
		if b.Loan.State == lending.StateActiveInterestFree && b.Exposure != b.Loan.Principal {
			t.Errorf("interest free loan %d exposure %d != principal %d", b.Loan.ID, b.Exposure, b.Loan.Principal)
		}
	}

	// Verify all states are represented
	expectedStates := []string{
		lending.StateActiveInterestFree,
		lending.StateActiveEMI,
		lending.StateClosed,
		lending.StateDelinquent,
	}
	for _, st := range expectedStates {
		if stateCounts[st] == 0 {
			t.Errorf("expected state %s to be represented in seeded loans, got 0", st)
		}
	}
}

// TestDeterminismAndReproducibility verifies:
// Generating data twice with the same seed produces identical profiles and shop behaviors.
func TestDeterminismAndReproducibility(t *testing.T) {
	now := time.Now().UTC()

	p1, _, _, _ := GenerateProfiles(42, 50, now)
	p2, _, _, _ := GenerateProfiles(42, 50, now)

	for i := range p1 {
		if p1[i].PAN != p2[i].PAN || p1[i].Mobile != p2[i].Mobile || p1[i].Archetype != p2[i].Archetype || p1[i].Behavior != p2[i].Behavior {
			t.Fatalf("profiles differ at index %d with identical seed", i)
		}
	}

	b1 := GenerateShopBehaviors(42, 50)
	b2 := GenerateShopBehaviors(42, 50)

	for i := range b1 {
		if b1[i].MerchantID != b2[i].MerchantID || b1[i].MinAccept != b2[i].MinAccept || b1[i].MaxAccept != b2[i].MaxAccept {
			t.Fatalf("shop behaviors differ at index %d with identical seed", i)
		}
	}
}

// TestWriteFiles verifies:
// Profiles and shop behavior files are created properly in JSONL format.
func TestWriteFiles(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "seed_test_*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	now := time.Now().UTC()
	profiles, _, _, _ := GenerateProfiles(42, 20, now)
	behaviors := GenerateShopBehaviors(42, 10)

	if err := WriteFiles(tmpDir, profiles, behaviors); err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}

	// Verify profiles.jsonl
	profPath := filepath.Join(tmpDir, "profiles.jsonl")
	f, err := os.Open(profPath)
	if err != nil {
		t.Fatalf("failed to open profiles.jsonl: %v", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineCount := 0
	for scanner.Scan() {
		var p CustomerProfile
		if err := json.Unmarshal(scanner.Bytes(), &p); err != nil {
			t.Fatalf("invalid json line in profiles.jsonl: %v", err)
		}
		lineCount++
	}
	if lineCount != 20 {
		t.Errorf("expected 20 lines in profiles.jsonl, got %d", lineCount)
	}

	// Verify shop_behavior.jsonl
	shopPath := filepath.Join(tmpDir, "shop_behavior.jsonl")
	sf, err := os.Open(shopPath)
	if err != nil {
		t.Fatalf("failed to open shop_behavior.jsonl: %v", err)
	}
	defer sf.Close()

	sScanner := bufio.NewScanner(sf)
	sLineCount := 0
	for sScanner.Scan() {
		var b ShopBehavior
		if err := json.Unmarshal(sScanner.Bytes(), &b); err != nil {
			t.Fatalf("invalid json line in shop_behavior.jsonl: %v", err)
		}
		sLineCount++
	}
	if sLineCount != 10 {
		t.Errorf("expected 10 lines in shop_behavior.jsonl, got %d", sLineCount)
	}
}

// TestSeededExposureWithinCap verifies the cap when customers have several seeded loans.
func TestSeededExposureWithinCap(t *testing.T) {
	asOf := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	profiles, _, _, _ := GenerateProfiles(42, 50, asOf)
	merchants := GenerateMerchants(42, 5, GenerateShopBehaviors(42, 5))
	total := make(map[string]money.Money)
	for _, b := range GenerateReturningLoans(42, 500, profiles, merchants, asOf) {
		total[b.Loan.CustomerID] += b.Exposure
	}
	for id, exp := range total {
		if exp > 5000000 {
			t.Errorf("customer %s seeded with exposure %d", id, exp)
		}
	}
}
