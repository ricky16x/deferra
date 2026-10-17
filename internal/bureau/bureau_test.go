package bureau_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/money"
)

// TestArchetypeDataCoherence proves the core Phase 3 acceptance criterion:
// "Archetype data coherent (a 780 score must not come with five missed payments)"
func TestArchetypeDataCoherence(t *testing.T) {
	gen := bureau.NewSyntheticGenerator(42)
	asOf := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)

	// Test 100 individuals of each archetype
	for i := 0; i < 100; i++ {
		// 1. Prime archetype coherence
		indPrime, tlsPrime, enqsPrime := gen.GenerateIndividualWithTradelines(bureau.ArchetypePrime, asOf)
		sumPrime := bureau.SummarizeTradelines(indPrime.Score, tlsPrime, enqsPrime, asOf)

		if sumPrime.Score < 750 || sumPrime.Score > 850 {
			t.Errorf("prime: score %d not in [750, 850]", sumPrime.Score)
		}
		if sumPrime.WorstDPD12m != 0 {
			t.Errorf("prime: worst DPD must be 0, got %d", sumPrime.WorstDPD12m)
		}
		if sumPrime.MissedPayments24m != 0 {
			t.Errorf("prime: a 780 score must not come with missed payments, got %d", sumPrime.MissedPayments24m)
		}
		if sumPrime.CreditUtilisationBps >= 3000 { // 30%
			t.Errorf("prime: credit utilisation must be < 30%%, got %d bps", sumPrime.CreditUtilisationBps)
		}
		if sumPrime.Enquiries90d > 1 {
			t.Errorf("prime: enquiries in 90d must be <= 1, got %d", sumPrime.Enquiries90d)
		}
		if sumPrime.HasActiveDefault || sumPrime.HasWriteOff {
			t.Errorf("prime: cannot have active default or write-off")
		}

		// 2. Near-prime archetype coherence
		indNear, tlsNear, enqsNear := gen.GenerateIndividualWithTradelines(bureau.ArchetypeNearPrime, asOf)
		sumNear := bureau.SummarizeTradelines(indNear.Score, tlsNear, enqsNear, asOf)

		if sumNear.Score < 650 || sumNear.Score > 749 {
			t.Errorf("near-prime: score %d not in [650, 749]", sumNear.Score)
		}
		if sumNear.WorstDPD12m > 29 {
			t.Errorf("near-prime: worst DPD must be <= 29, got %d", sumNear.WorstDPD12m)
		}
		if sumNear.MissedPayments24m > 2 {
			t.Errorf("near-prime: missed payments must be <= 2, got %d", sumNear.MissedPayments24m)
		}
		if sumNear.CreditUtilisationBps > 7000 {
			t.Errorf("near-prime: utilisation should not exceed 70%%, got %d bps", sumNear.CreditUtilisationBps)
		}

		// 3. Subprime archetype coherence
		indSub, tlsSub, enqsSub := gen.GenerateIndividualWithTradelines(bureau.ArchetypeSubprime, asOf)
		sumSub := bureau.SummarizeTradelines(indSub.Score, tlsSub, enqsSub, asOf)

		if sumSub.Score >= 650 {
			t.Errorf("subprime: score must be < 650, got %d", sumSub.Score)
		}
		if sumSub.WorstDPD12m < 30 {
			t.Errorf("subprime: worst DPD must be >= 30, got %d", sumSub.WorstDPD12m)
		}
		if sumSub.MissedPayments24m < 2 {
			t.Errorf("subprime: missed payments must be >= 2, got %d", sumSub.MissedPayments24m)
		}
		if sumSub.CreditUtilisationBps < 7000 {
			t.Errorf("subprime: utilisation should be >= 70%%, got %d bps", sumSub.CreditUtilisationBps)
		}

		// 4. Thin file archetype coherence
		indThin, tlsThin, enqsThin := gen.GenerateIndividualWithTradelines(bureau.ArchetypeThinFile, asOf)
		sumThin := bureau.SummarizeTradelines(indThin.Score, tlsThin, enqsThin, asOf)

		if sumThin.CreditHistoryMonths > 6 {
			t.Errorf("thin file: credit history must be <= 6 months, got %d", sumThin.CreditHistoryMonths)
		}
		if len(tlsThin) > 1 {
			t.Errorf("thin file: tradelines must be <= 1, got %d", len(tlsThin))
		}
		if sumThin.MissedPayments24m != 0 {
			t.Errorf("thin file: missed payments must be 0, got %d", sumThin.MissedPayments24m)
		}
	}
}

// TestEnquiriesRecordedOnEveryPull verifies that every report pull records an enquiry.
func TestEnquiriesRecordedOnEveryPull(t *testing.T) {
	ctx := context.Background()
	store := bureau.NewMemStore()
	gen := bureau.NewSyntheticGenerator(101)
	asOf := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)

	ind, tls, enqs := gen.GenerateIndividualWithTradelines(bureau.ArchetypePrime, asOf)
	if err := store.SeedIndividual(ctx, ind, tls, enqs); err != nil {
		t.Fatalf("failed to seed: %v", err)
	}

	initialEnqCount := len(enqs)

	// First pull
	report1, err := store.GetReport(ctx, ind.PANHash, "consent_tok_1", "checkout-api")
	if err != nil {
		t.Fatalf("first pull failed: %v", err)
	}
	if len(report1.Enquiries) != initialEnqCount+1 {
		t.Errorf("expected %d enquiries after 1st pull, got %d", initialEnqCount+1, len(report1.Enquiries))
	}

	// Second pull
	report2, err := store.GetReport(ctx, ind.PANHash, "consent_tok_2", "checkout-api")
	if err != nil {
		t.Fatalf("second pull failed: %v", err)
	}
	if len(report2.Enquiries) != initialEnqCount+2 {
		t.Errorf("expected %d enquiries after 2nd pull, got %d", initialEnqCount+2, len(report2.Enquiries))
	}

	// Verify enquiries query
	allEnqs, err := store.GetEnquiries(ctx, ind.PANHash)
	if err != nil {
		t.Fatalf("failed to get enquiries: %v", err)
	}
	if len(allEnqs) != initialEnqCount+2 {
		t.Errorf("total enquiries stored: got %d, want %d", len(allEnqs), initialEnqCount+2)
	}
}

// TestReportAPIWithConsent verifies the Report API requires consent and returns coherent data.
func TestReportAPIWithConsent(t *testing.T) {
	ctx := context.Background()
	store := bureau.NewMemStore()
	gen := bureau.NewSyntheticGenerator(202)
	asOf := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)

	ind, tls, enqs := gen.GenerateIndividualWithTradelines(bureau.ArchetypePrime, asOf)
	_ = store.SeedIndividual(ctx, ind, tls, enqs)

	handler := bureau.NewHandler(store)

	// 1. Missing consent token -> 403 Forbidden
	reqNoConsent := httptest.NewRequest(http.MethodGet, "/v1/report?pan_hash="+ind.PANHash, nil)
	recNoConsent := httptest.NewRecorder()
	handler.ServeHTTP(recNoConsent, reqNoConsent)

	if recNoConsent.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden without consent, got %d", recNoConsent.Code)
	}

	// 2. Valid consent token -> 200 OK with full BureauReport
	reqValid := httptest.NewRequest(http.MethodGet, "/v1/report?pan_hash="+ind.PANHash+"&consent_token=consent_123", nil)
	recValid := httptest.NewRecorder()
	handler.ServeHTTP(recValid, reqValid)

	if recValid.Code != http.StatusOK {
		t.Fatalf("expected 200 OK with consent, got %d (body: %s)", recValid.Code, recValid.Body.String())
	}

	var rep bureau.BureauReport
	if err := json.NewDecoder(recValid.Body).Decode(&rep); err != nil {
		t.Fatalf("failed to decode report JSON: %v", err)
	}

	if rep.PANHash != ind.PANHash {
		t.Errorf("pan_hash mismatch: got %s, want %s", rep.PANHash, ind.PANHash)
	}
	if rep.Score != ind.Score {
		t.Errorf("score mismatch: got %d, want %d", rep.Score, ind.Score)
	}
	if rep.Summary.Score != ind.Score {
		t.Errorf("summary score mismatch: got %d, want %d", rep.Summary.Score, ind.Score)
	}

	// 3. Unknown PAN -> 404 Not Found
	unknownHash := bureau.HashPAN("ZZZZZ9999Z")
	reqUnknown := httptest.NewRequest(http.MethodGet, "/v1/report?pan_hash="+unknownHash+"&consent_token=consent_123", nil)
	recUnknown := httptest.NewRecorder()
	handler.ServeHTTP(recUnknown, reqUnknown)

	if recUnknown.Code != http.StatusNotFound {
		t.Errorf("expected 404 Not Found for unknown PAN, got %d", recUnknown.Code)
	}
}

// TestFurnishAPI tests that lender data updates tradelines and marks default.
func TestFurnishAPI(t *testing.T) {
	ctx := context.Background()
	store := bureau.NewMemStore()
	gen := bureau.NewSyntheticGenerator(303)
	asOf := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)

	ind, tls, enqs := gen.GenerateIndividualWithTradelines(bureau.ArchetypePrime, asOf)
	_ = store.SeedIndividual(ctx, ind, tls, enqs)

	handler := bureau.NewHandler(store)

	// Furnish a default on an existing loan
	furnishBody := bureau.FurnishRequest{
		PANHash:        ind.PANHash,
		Lender:         "deferra",
		LoanID:         "loan_def_1",
		Type:           "bnpl",
		Sanctioned:     money.FromPaise(1200000),
		Outstanding:    money.FromPaise(1200000),
		EMI:            money.FromPaise(217860),
		Status:         "defaulted",
		DPD:            90,
		MissedPayments: 3,
	}
	bodyBytes, _ := json.Marshal(furnishBody)

	rec := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/furnish", bytes.NewReader(bodyBytes))
	handler.ServeHTTP(rec, httpReq)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from furnish, got %d", rec.Code)
	}

	// Check report reflects the furnished default
	report, err := store.GetReport(ctx, ind.PANHash, "audit_tok", "internal")
	if err != nil {
		t.Fatalf("failed to get report after furnish: %v", err)
	}
	if !report.Summary.HasActiveDefault {
		t.Errorf("expected report summary to show HasActiveDefault=true after furnish")
	}
	if report.Score > 500 {
		t.Errorf("expected score to degrade after default, got %d", report.Score)
	}
}

// TestSyntheticBatchDistribution verifies the distribution of archetypes from Spec Section 12:
// Prime 30%, Near-prime 25%, Subprime 15%, Thin file 20%, No record 10%.
func TestSyntheticBatchDistribution(t *testing.T) {
	gen := bureau.NewSyntheticGenerator(777)
	const total = 5000
	batch := gen.GenerateBatch(total, time.Now().UTC())

	counts := make(map[string]int)
	for _, item := range batch {
		counts[item.Individual.Archetype]++
	}

	// Check percentages within ~3% standard deviation for 5,000 samples
	primePct := float64(counts[bureau.ArchetypePrime]) / float64(total)
	nearPct := float64(counts[bureau.ArchetypeNearPrime]) / float64(total)
	subPct := float64(counts[bureau.ArchetypeSubprime]) / float64(total)
	thinPct := float64(counts[bureau.ArchetypeThinFile]) / float64(total)
	noRecPct := float64(counts[bureau.ArchetypeNoRecord]) / float64(total)

	if primePct < 0.27 || primePct > 0.33 {
		t.Errorf("prime distribution out of expected range: got %.3f, want ~0.30", primePct)
	}
	if nearPct < 0.22 || nearPct > 0.28 {
		t.Errorf("near-prime distribution out of expected range: got %.3f, want ~0.25", nearPct)
	}
	if subPct < 0.12 || subPct > 0.18 {
		t.Errorf("subprime distribution out of expected range: got %.3f, want ~0.15", subPct)
	}
	if thinPct < 0.17 || thinPct > 0.23 {
		t.Errorf("thin-file distribution out of expected range: got %.3f, want ~0.20", thinPct)
	}
	if noRecPct < 0.08 || noRecPct > 0.13 {
		t.Errorf("no-record distribution out of expected range: got %.3f, want ~0.10", noRecPct)
	}
}

// TestPANValidation tests PAN format validation and hashing.
func TestPANValidation(t *testing.T) {
	validPANs := []string{"ABCDE1234F", "abcde1234f", "XYZPQ9876A", "KJHGF5678B"}
	for _, pan := range validPANs {
		if !bureau.ValidatePAN(pan) {
			t.Errorf("PAN %s should be valid", pan)
		}
		hash := bureau.HashPAN(pan)
		if len(hash) != 64 {
			t.Errorf("hash length must be 64 characters, got %d", len(hash))
		}
	}

	invalidPANs := []string{"ABC1234F", "ABCDEF1234F", "12345ABCDE", "ABCDE12345", ""}
	for _, pan := range invalidPANs {
		if bureau.ValidatePAN(pan) {
			t.Errorf("PAN %s should be invalid", pan)
		}
	}
}
