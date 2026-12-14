package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/scorecard"
)

// TestGenerateReport verifies markdown report generation per Spec Section 15.
func TestGenerateReport(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "verifier_report_*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	cfg := Config{
		ReportDir: tmpDir,
	}
	v := NewVerifier(cfg)

	results := []CheckResult{
		{ID: 1, Name: "Ledger balance", Passed: true, Summary: "Debits equal credits globally and per posting"},
		{ID: 2, Name: "One loan per order", Passed: true, Summary: "Zero duplicate order IDs"},
		{ID: 3, Name: "Cross-database reconciliation", Passed: true, Summary: "All loans and installments reconciled"},
		{ID: 4, Name: "Interest rules", Passed: true, Summary: "Accrual formulas verified"},
		{ID: 5, Name: "EMI mathematics", Passed: true, Summary: "Amortisation sums exact"},
		{ID: 6, Name: "Pricing bounds and monotonicity", Passed: true, Summary: "Bounds [35-55, 2400-4800] strictly held"},
		{ID: 7, Name: "Conversion exactly once", Passed: true, Summary: "No double conversions"},
		{ID: 8, Name: "Decision replay", Passed: true, Summary: "Deterministic scorecard verified"},
		{ID: 9, Name: "Exposure cap", Passed: true, Summary: "Exposures under cap"},
		{ID: 10, Name: "Shop acceptance rates", Passed: true, Summary: "Conform within 3 SE"},
		{ID: 11, Name: "Unaccepted offers", Passed: true, Summary: "No orphan loans for unaccepted offers"},
		{ID: 12, Name: "Replay protection", Passed: true, Summary: "Duplicate nonces rejected"},
		{ID: 13, Name: "Outbox completeness", Passed: true, Summary: "Kafka outbox complete"},
		{ID: 14, Name: "Merchant payables and shop income", Passed: true, Summary: "Payable + MDR matches principal"},
		{ID: 15, Name: "Redis flush", Passed: true, Summary: "No duplicate charge on cache flush"},
		{ID: 16, Name: "Collector crash", Passed: true, Summary: "Collector idempotency verified"},
	}

	reportPath, err := v.GenerateReport(results, true)
	if err != nil {
		t.Fatalf("GenerateReport failed: %v", err)
	}

	if !strings.HasPrefix(filepath.Base(reportPath), "run-") {
		t.Errorf("expected report filename to start with 'run-', got %s", filepath.Base(reportPath))
	}
	if !strings.HasSuffix(reportPath, ".md") {
		t.Errorf("expected report file extension .md, got %s", reportPath)
	}

	content, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("failed to read report: %v", err)
	}

	strContent := string(content)
	if !strings.Contains(strContent, "# Deferra Verifier Report") {
		t.Errorf("report missing header")
	}
	if !strings.Contains(strContent, "Overall Status**: **PASS**") {
		t.Errorf("report missing PASS status")
	}
	if !strings.Contains(strContent, "| 1 | Ledger balance | PASS |") {
		t.Errorf("report missing Check 1 row")
	}
	if !strings.Contains(strContent, "| 16 | Collector crash | PASS |") {
		t.Errorf("report missing Check 16 row")
	}
}

// TestCheckResultFailures verifies that failing checks mark overall status as FAIL.
func TestCheckResultFailures(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "verifier_report_fail_*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	cfg := Config{ReportDir: tmpDir}
	v := NewVerifier(cfg)

	results := []CheckResult{
		{ID: 1, Name: "Ledger balance", Passed: false, Summary: "Imbalance detected"},
	}

	reportPath, err := v.GenerateReport(results, false)
	if err != nil {
		t.Fatalf("failed to write fail report: %v", err)
	}

	content, _ := os.ReadFile(reportPath)
	if !strings.Contains(string(content), "Overall Status**: **FAIL**") {
		t.Errorf("report did not record FAIL status")
	}
	if !strings.Contains(string(content), "| 1 | Ledger balance | **FAIL** |") {
		t.Errorf("report did not mark failing check row")
	}
}

// TestReplayWithRedactedInputs verifies that decisions stored without the PAN replay to the same result.
func TestReplayWithRedactedInputs(t *testing.T) {
	asOf := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	input := scorecard.EvaluationInput{
		OrderID: "o", CustomerID: "c", OrderAmount: 300000, PAN: "ABCDE1234F", AsOf: asOf,
		Consent: scorecard.ConsentBlock{Given: true, Purpose: "credit"},
		Income:  &scorecard.IncomeBlock{MonthlyIncome: 9000000},
	}
	cfg, _ := json.Marshal(scorecard.DefaultConfigV1())
	plain, _ := json.Marshal(input)
	stored, _ := json.Marshal(input.Redacted())
	if strings.Contains(string(stored), input.PAN) {
		t.Fatal("stored inputs contain the PAN")
	}
	want, err := replayDecision(plain, cfg)
	if err != nil || want.Outcome != scorecard.OutcomeApproved {
		t.Fatalf("unexpected decision %+v, %v", want, err)
	}
	if got, err := replayDecision(stored, cfg); err != nil || got != want {
		t.Errorf("replay gives %+v, %v; want %+v", got, err, want)
	}
}
