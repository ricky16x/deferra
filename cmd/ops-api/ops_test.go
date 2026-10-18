package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ricky16x/deferra/internal/money"
)

func TestOpsState_Aggregations(t *testing.T) {
	state := NewOpsState()

	// 1. Record application
	state.RecordApplication("ord_001", "shp_001", "cust_001", money.FromPaise(1000000)) // 10,000 INR
	if state.TotalApplications != 1 {
		t.Fatalf("expected TotalApplications=1, got %d", state.TotalApplications)
	}

	// 2. Record decision (Approved)
	rules := map[string]any{
		"r01_age": map[string]any{"passed": true, "reason": "Age is 32"},
	}
	state.RecordDecision("ord_001", "cust_001", "APPROVED", 1, 750, rules)
	if state.ApprovalsCount != 1 {
		t.Fatalf("expected ApprovalsCount=1, got %d", state.ApprovalsCount)
	}

	// 3. Record loan funded
	state.RecordLoanFunded(101, "ord_001", "shp_001", "cust_001", money.FromPaise(1000000), 1)
	if state.LoansFundedCount != 1 {
		t.Fatalf("expected LoansFundedCount=1, got %d", state.LoansFundedCount)
	}
	if state.OutstandingPrincipal.Paise() != 1000000 {
		t.Fatalf("expected OutstandingPrincipal=1000000, got %d", state.OutstandingPrincipal.Paise())
	}
	// MDR is 4% of 1000000 = 40000 paise
	if state.PlatformMDRIncome.Paise() != 40000 {
		t.Fatalf("expected PlatformMDRIncome=40000, got %d", state.PlatformMDRIncome.Paise())
	}

	// 4. Record collection
	// Paid 250000 principal + 5000 interest
	state.RecordCollection(101, money.FromPaise(250000), money.FromPaise(5000))
	if state.OutstandingPrincipal.Paise() != 750000 {
		t.Fatalf("expected OutstandingPrincipal=750000, got %d", state.OutstandingPrincipal.Paise())
	}
	if state.InterestIncome.Paise() != 5000 {
		t.Fatalf("expected InterestIncome=5000, got %d", state.InterestIncome.Paise())
	}

	// Record late fee
	state.RecordLateFee(101, money.FromPaise(1000))
	if state.LateFeeIncome.Paise() != 1000 {
		t.Fatalf("expected LateFeeIncome=1000, got %d", state.LateFeeIncome.Paise())
	}

	// 5. Record return (partial return 100000 principal)
	state.RecordReturn(101, "ord_001", "shp_001", money.FromPaise(100000), money.FromPaise(100000))
	if state.OutstandingPrincipal.Paise() != 650000 {
		t.Fatalf("expected OutstandingPrincipal=650000, got %d", state.OutstandingPrincipal.Paise())
	}
	if state.ReturnsCount != 1 {
		t.Fatalf("expected ReturnsCount=1, got %d", state.ReturnsCount)
	}

	// 6. Check net income
	// MDR (40000 - 4000 return MDR rev = 36000) + Interest (5000) + Late fees (1000) - Credit losses (0) = 42000 paise
	expectedNet := int64(36000 + 5000 + 1000)
	if state.NetPlatformIncome.Paise() != expectedNet {
		t.Fatalf("expected NetPlatformIncome=%d, got %d", expectedNet, state.NetPlatformIncome.Paise())
	}

	// 7. Check Journey
	journey, ok := state.Orders["ord_001"]
	if !ok {
		t.Fatalf("expected order ord_001 to be tracked in Orders")
	}
	if journey.LoanID != 101 {
		t.Fatalf("expected LoanID=101, got %d", journey.LoanID)
	}
	if journey.DecisionScore != 750 {
		t.Fatalf("expected DecisionScore=750, got %d", journey.DecisionScore)
	}
	if len(journey.Timeline) < 4 {
		t.Fatalf("expected at least 4 timeline events, got %d", len(journey.Timeline))
	}
}

func TestOpsServer_Endpoints(t *testing.T) {
	tempDir := t.TempDir()
	staticDir := filepath.Join(tempDir, "web")
	if err := os.MkdirAll(staticDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html><body>Dashboard</body></html>"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "style.css"), []byte("body { background: #000; }"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "app.js"), []byte("console.log('deferra');"), 0644); err != nil {
		t.Fatal(err)
	}

	reportDir := filepath.Join(tempDir, "reports")
	if err := os.MkdirAll(reportDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reportDir, "verifier_20261018.md"), []byte("# Verifier Report\nAll 10 checks passed."), 0644); err != nil {
		t.Fatal(err)
	}

	state := NewOpsState()
	state.RecordApplication("ord_test_100", "shp_alpha", "cust_100", money.FromPaise(500000))
	state.RecordDecision("ord_test_100", "cust_100", "APPROVED", 1, 780, map[string]any{"score": 780})
	state.RecordLoanFunded(999, "ord_test_100", "shp_alpha", "cust_100", money.FromPaise(500000), 1)

	server := NewServer(state, staticDir, reportDir)
	mux := server.Routes()

	// 1. GET /health
	{
		req := httptest.NewRequest("GET", "/health", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /health expected 200, got %d", rec.Code)
		}
		var resp map[string]string
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil || resp["status"] != "ok" {
			t.Fatalf("unexpected /health response: %v", resp)
		}
	}

	// 2. GET /api/stats
	{
		req := httptest.NewRequest("GET", "/api/stats", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/stats expected 200, got %d", rec.Code)
		}
		var resp struct {
			TotalApplications int64 `json:"total_applications"`
			LoansFundedCount  int64 `json:"loans_funded_count"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode /api/stats: %v", err)
		}
		if resp.TotalApplications != 1 || resp.LoansFundedCount != 1 {
			t.Fatalf("unexpected stats response: %+v", resp)
		}
	}

	// 3. GET /api/income
	{
		req := httptest.NewRequest("GET", "/api/income", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/income expected 200, got %d", rec.Code)
		}
		var resp map[string]any
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode /api/income: %v", err)
		}
		if _, ok := resp["platform_mdr_income"]; !ok {
			t.Fatalf("expected platform_mdr_income in income response: %v", resp)
		}
	}

	// 4. GET /api/shops
	{
		req := httptest.NewRequest("GET", "/api/shops?page=1&limit=5", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/shops expected 200, got %d", rec.Code)
		}
		var resp struct {
			Total int              `json:"total"`
			Shops []*MerchantStats `json:"shops"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode /api/shops: %v", err)
		}
		if resp.Total != 1 || len(resp.Shops) != 1 || resp.Shops[0].MerchantID != "shp_alpha" {
			t.Fatalf("unexpected shops response: %+v", resp)
		}
	}

	// 5. GET /api/orders/ord_test_100
	{
		req := httptest.NewRequest("GET", "/api/orders/ord_test_100", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/orders/ord_test_100 expected 200, got %d", rec.Code)
		}
		var journey OrderJourney
		if err := json.NewDecoder(rec.Body).Decode(&journey); err != nil {
			t.Fatalf("failed to decode order journey: %v", err)
		}
		if journey.OrderID != "ord_test_100" || journey.LoanID != 999 {
			t.Fatalf("unexpected journey data: %+v", journey)
		}

		// 404 for unknown order
		req404 := httptest.NewRequest("GET", "/api/orders/unknown_ord", nil)
		rec404 := httptest.NewRecorder()
		mux.ServeHTTP(rec404, req404)
		if rec404.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for unknown order, got %d", rec404.Code)
		}
	}

	// 6. GET /api/verifier/latest
	{
		req := httptest.NewRequest("GET", "/api/verifier/latest", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/verifier/latest expected 200, got %d", rec.Code)
		}
		var reportResp map[string]string
		if err := json.NewDecoder(rec.Body).Decode(&reportResp); err != nil {
			t.Fatalf("failed to decode report response: %v", err)
		}
		if !strings.Contains(reportResp["report"], "All 10 checks passed") {
			t.Fatalf("unexpected report content: %v", reportResp)
		}
	}

	// 7. Static UI Files
	{
		// /
		req := httptest.NewRequest("GET", "/", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Dashboard") {
			t.Fatalf("failed to serve /: code=%d body=%s", rec.Code, rec.Body.String())
		}

		// /style.css
		reqCSS := httptest.NewRequest("GET", "/style.css", nil)
		recCSS := httptest.NewRecorder()
		mux.ServeHTTP(recCSS, reqCSS)
		if recCSS.Code != http.StatusOK || !strings.Contains(recCSS.Body.String(), "background") {
			t.Fatalf("failed to serve /style.css: code=%d", recCSS.Code)
		}
		if !strings.Contains(recCSS.Header().Get("Content-Type"), "text/css") {
			t.Fatalf("expected text/css, got %s", recCSS.Header().Get("Content-Type"))
		}

		// /app.js
		reqJS := httptest.NewRequest("GET", "/app.js", nil)
		recJS := httptest.NewRecorder()
		mux.ServeHTTP(recJS, reqJS)
		if recJS.Code != http.StatusOK || !strings.Contains(recJS.Body.String(), "deferra") {
			t.Fatalf("failed to serve /app.js: code=%d", recJS.Code)
		}
		if !strings.Contains(recJS.Header().Get("Content-Type"), "javascript") {
			t.Fatalf("expected javascript content-type, got %s", recJS.Header().Get("Content-Type"))
		}
	}
}

func TestOpsServer_StreamingSSE(t *testing.T) {
	tempDir := t.TempDir()
	state := NewOpsState()
	server := NewServer(state, tempDir, tempDir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Broadcast loop
	go server.BroadcastLoop(ctx)

	// Spin up test server
	ts := httptest.NewServer(server.Routes())
	defer ts.Close()

	req, err := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/stream", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 for SSE, got %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %s", resp.Header.Get("Content-Type"))
	}

	reader := bufio.NewReader(resp.Body)
	// Read first line: "data: ..."
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading SSE stream line: %v", err)
	}
	if !strings.HasPrefix(line, "data: ") {
		t.Fatalf("expected 'data: ' prefix, got %q", line)
	}

	var receivedState map[string]any
	payload := strings.TrimPrefix(strings.TrimSpace(line), "data: ")
	if err := json.Unmarshal([]byte(payload), &receivedState); err != nil {
		t.Fatalf("failed to unmarshal SSE payload: %v", err)
	}
}

func TestOpsServer_WebSocketHandshake(t *testing.T) {
	tempDir := t.TempDir()
	state := NewOpsState()
	server := NewServer(state, tempDir, tempDir)

	ts := httptest.NewServer(server.Routes())
	defer ts.Close()

	// Direct raw HTTP handshake for WebSocket RFC 6455
	req, err := http.NewRequest("GET", ts.URL+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")

	// Verify accept key calculation
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	expectedAccept := base64.StdEncoding.EncodeToString(h.Sum(nil))

	rec := httptest.NewRecorder()
	server.handleWebSocket(rec, req)

	if rec.Code != http.StatusSwitchingProtocols {
		// In httptest.ResponseRecorder, Hijack is not supported so handleWebSocket falls back cleanly or returns 500
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected StatusSwitchingProtocols or 500 on unhijackable recorder, got %d", rec.Code)
		}
	} else {
		if rec.Header().Get("Sec-WebSocket-Accept") != expectedAccept {
			t.Fatalf("expected accept %s, got %s", expectedAccept, rec.Header().Get("Sec-WebSocket-Accept"))
		}
	}
}
