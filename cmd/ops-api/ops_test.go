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
	"github.com/ricky16x/deferra/internal/redisx"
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

func TestOpsServer_ControlEndpoints(t *testing.T) {
	tempDir := t.TempDir()
	state := NewOpsState()
	state.Shops["merch_1001"] = &MerchantStats{
		MerchantID: "merch_1001",
		State:      "RUNNING",
	}

	server := NewServer(state, tempDir, tempDir)
	server.SetAdminToken("secret-admin-token")

	memRedis := redisx.NewMemClient()
	server.SetRedisClient(memRedis)

	// Mock backend services
	mockSvr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	}))
	defer mockSvr.Close()

	server.SetServiceURLs(mockSvr.URL, mockSvr.URL, mockSvr.URL, mockSvr.URL, mockSvr.URL)
	mux := server.Routes()

	// 1. Admin Token Auth Check
	{
		// Without token -> 401
		req := httptest.NewRequest("POST", "/api/controls/intake", strings.NewReader(`{"enabled": false}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 without admin token, got %d", rec.Code)
		}

		// With invalid token -> 401
		reqBad := httptest.NewRequest("POST", "/api/controls/intake", strings.NewReader(`{"enabled": false}`))
		reqBad.Header.Set("X-Admin-Token", "wrong-token")
		recBad := httptest.NewRecorder()
		mux.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 with wrong admin token, got %d", recBad.Code)
		}
	}

	// 2. Intake Switch
	{
		body := `{"enabled": false}`
		req := httptest.NewRequest("POST", "/api/controls/intake", strings.NewReader(body))
		req.Header.Set("X-Admin-Token", "secret-admin-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/controls/intake expected 200, got %d", rec.Code)
		}
		if state.IntakeEnabled {
			t.Fatalf("expected IntakeEnabled to be false")
		}

		// Re-enable
		bodyOn := `{"enabled": true}`
		reqOn := httptest.NewRequest("POST", "/api/controls/intake", strings.NewReader(bodyOn))
		reqOn.Header.Set("X-Admin-Token", "secret-admin-token")
		recOn := httptest.NewRecorder()
		mux.ServeHTTP(recOn, reqOn)
		if recOn.Code != http.StatusOK {
			t.Fatalf("POST /api/controls/intake re-enable expected 200, got %d", recOn.Code)
		}
		if !state.IntakeEnabled {
			t.Fatalf("expected IntakeEnabled to be true")
		}
	}

	// 3. Shop Controls
	{
		// Pause all
		pReq := httptest.NewRequest("POST", "/api/controls/shops", strings.NewReader(`{"action":"pause_all"}`))
		pReq.Header.Set("X-Admin-Token", "secret-admin-token")
		pRec := httptest.NewRecorder()
		mux.ServeHTTP(pRec, pReq)
		if pRec.Code != http.StatusOK {
			t.Fatalf("pause_all expected 200, got %d", pRec.Code)
		}
		if state.Shops["merch_1001"].State != "PAUSED" {
			t.Fatalf("expected shop to be PAUSED, got %s", state.Shops["merch_1001"].State)
		}

		// Resume all
		rReq := httptest.NewRequest("POST", "/api/controls/shops", strings.NewReader(`{"action":"resume_all"}`))
		rReq.Header.Set("X-Admin-Token", "secret-admin-token")
		rRec := httptest.NewRecorder()
		mux.ServeHTTP(rRec, rReq)
		if rRec.Code != http.StatusOK {
			t.Fatalf("resume_all expected 200, got %d", rRec.Code)
		}
		if state.Shops["merch_1001"].State != "RUNNING" {
			t.Fatalf("expected shop to be RUNNING, got %s", state.Shops["merch_1001"].State)
		}

		// Per-shop pause
		psReq := httptest.NewRequest("POST", "/api/controls/shops", strings.NewReader(`{"action":"pause","shops":["merch_1001"]}`))
		psReq.Header.Set("X-Admin-Token", "secret-admin-token")
		psRec := httptest.NewRecorder()
		mux.ServeHTTP(psRec, psReq)
		if psRec.Code != http.StatusOK {
			t.Fatalf("per-shop pause expected 200, got %d", psRec.Code)
		}
		if state.Shops["merch_1001"].State != "PAUSED" {
			t.Fatalf("expected shop to be PAUSED, got %s", state.Shops["merch_1001"].State)
		}

		// Scale
		scReq := httptest.NewRequest("POST", "/api/controls/shops", strings.NewReader(`{"action":"scale","count":50}`))
		scReq.Header.Set("X-Admin-Token", "secret-admin-token")
		scRec := httptest.NewRecorder()
		mux.ServeHTTP(scRec, scReq)
		if scRec.Code != http.StatusOK {
			t.Fatalf("scale expected 200, got %d", scRec.Code)
		}
	}

	// 4. Fault Injection
	{
		// Flush redis
		fReq := httptest.NewRequest("POST", "/api/controls/fault", strings.NewReader(`{"action":"flush_redis"}`))
		fReq.Header.Set("X-Admin-Token", "secret-admin-token")
		fRec := httptest.NewRecorder()
		mux.ServeHTTP(fRec, fReq)
		if fRec.Code != http.StatusOK {
			t.Fatalf("flush_redis expected 200, got %d", fRec.Code)
		}

		// Kill collector
		kcReq := httptest.NewRequest("POST", "/api/controls/fault", strings.NewReader(`{"action":"kill_collector"}`))
		kcReq.Header.Set("X-Admin-Token", "secret-admin-token")
		kcRec := httptest.NewRecorder()
		mux.ServeHTTP(kcRec, kcReq)
		if kcRec.Code != http.StatusOK {
			t.Fatalf("kill_collector expected 200, got %d", kcRec.Code)
		}

		// Slow bureau
		sbReq := httptest.NewRequest("POST", "/api/controls/fault", strings.NewReader(`{"action":"slow_bureau","delay_ms":1500}`))
		sbReq.Header.Set("X-Admin-Token", "secret-admin-token")
		sbRec := httptest.NewRecorder()
		mux.ServeHTTP(sbRec, sbReq)
		if sbRec.Code != http.StatusOK {
			t.Fatalf("slow_bureau expected 200, got %d", sbRec.Code)
		}

		// Reset bureau (delay_ms: 0)
		rbReq := httptest.NewRequest("POST", "/api/controls/fault", strings.NewReader(`{"action":"slow_bureau","delay_ms":0}`))
		rbReq.Header.Set("X-Admin-Token", "secret-admin-token")
		rbRec := httptest.NewRecorder()
		mux.ServeHTTP(rbRec, rbReq)
		if rbRec.Code != http.StatusOK {
			t.Fatalf("reset bureau expected 200, got %d", rbRec.Code)
		}

		// Delay kafka
		dkReq := httptest.NewRequest("POST", "/api/controls/fault", strings.NewReader(`{"action":"delay_kafka","delay_ms":3000}`))
		dkReq.Header.Set("X-Admin-Token", "secret-admin-token")
		dkRec := httptest.NewRecorder()
		mux.ServeHTTP(dkRec, dkReq)
		if dkRec.Code != http.StatusOK {
			t.Fatalf("delay_kafka expected 200, got %d", dkRec.Code)
		}

		// Reset kafka (delay_ms: 0)
		rkReq := httptest.NewRequest("POST", "/api/controls/fault", strings.NewReader(`{"action":"delay_kafka","delay_ms":0}`))
		rkReq.Header.Set("X-Admin-Token", "secret-admin-token")
		rkRec := httptest.NewRecorder()
		mux.ServeHTTP(rkRec, rkReq)
		if rkRec.Code != http.StatusOK {
			t.Fatalf("reset kafka expected 200, got %d", rkRec.Code)
		}
	}

	// 5. Simulated Clock Controls
	{
		// Set speed
		csReq := httptest.NewRequest("POST", "/api/controls/clock", strings.NewReader(`{"action":"set_speed","speed":1440}`))
		csReq.Header.Set("X-Admin-Token", "secret-admin-token")
		csRec := httptest.NewRecorder()
		mux.ServeHTTP(csRec, csReq)
		if csRec.Code != http.StatusOK {
			t.Fatalf("set_speed expected 200, got %d", csRec.Code)
		}
		if state.ClockSpeed != 1440 {
			t.Fatalf("expected clock speed 1440, got %d", state.ClockSpeed)
		}

		// Pause clock
		cpReq := httptest.NewRequest("POST", "/api/controls/clock", strings.NewReader(`{"action":"pause"}`))
		cpReq.Header.Set("X-Admin-Token", "secret-admin-token")
		cpRec := httptest.NewRecorder()
		mux.ServeHTTP(cpRec, cpReq)
		if cpRec.Code != http.StatusOK {
			t.Fatalf("pause clock expected 200, got %d", cpRec.Code)
		}
		if !state.ClockPaused || state.ClockStatus != "PAUSED" {
			t.Fatalf("expected clock paused to be true and status PAUSED, got paused=%v, status=%s", state.ClockPaused, state.ClockStatus)
		}

		// Resume clock
		crReq := httptest.NewRequest("POST", "/api/controls/clock", strings.NewReader(`{"action":"resume"}`))
		crReq.Header.Set("X-Admin-Token", "secret-admin-token")
		crRec := httptest.NewRecorder()
		mux.ServeHTTP(crRec, crReq)
		if crRec.Code != http.StatusOK {
			t.Fatalf("resume clock expected 200, got %d", crRec.Code)
		}
		if state.ClockPaused || state.ClockStatus != "RUNNING" {
			t.Fatalf("expected clock resumed (paused=false, status=RUNNING), got paused=%v, status=%s", state.ClockPaused, state.ClockStatus)
		}

		// Advance clock
		caReq := httptest.NewRequest("POST", "/api/controls/clock", strings.NewReader(`{"action":"advance","duration":"7d"}`))
		caReq.Header.Set("X-Admin-Token", "secret-admin-token")
		caRec := httptest.NewRecorder()
		mux.ServeHTTP(caRec, caReq)
		if caRec.Code != http.StatusOK {
			t.Fatalf("advance clock expected 200, got %d", caRec.Code)
		}
	}

	// 6. Visible Control Logs
	{
		logReq := httptest.NewRequest("GET", "/api/controls/log", nil)
		logRec := httptest.NewRecorder()
		mux.ServeHTTP(logRec, logReq)
		if logRec.Code != http.StatusOK {
			t.Fatalf("GET /api/controls/log expected 200, got %d", logRec.Code)
		}
		var logResp struct {
			Logs []ControlLogEntry `json:"logs"`
		}
		if err := json.NewDecoder(logRec.Body).Decode(&logResp); err != nil {
			t.Fatalf("failed decoding control logs: %v", err)
		}
		if len(logResp.Logs) < 10 {
			t.Fatalf("expected at least 10 logged control entries, got %d", len(logResp.Logs))
		}
	}
}

func TestOpsServer_NewEndpointsAndJobs(t *testing.T) {
	state := NewOpsState()
	server := NewServer(state, t.TempDir(), t.TempDir())
	server.SetAdminToken("test-token-xyz")
	mux := server.Routes()

	// 1. Auth verify
	{
		// Unauthorized
		req := httptest.NewRequest("POST", "/api/auth/verify", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d", rec.Code)
		}

		// Authorized
		reqAuth := httptest.NewRequest("POST", "/api/auth/verify", nil)
		reqAuth.Header.Set("X-Admin-Token", "test-token-xyz")
		recAuth := httptest.NewRecorder()
		mux.ServeHTTP(recAuth, reqAuth)
		if recAuth.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", recAuth.Code)
		}
	}

	// 2. Recent orders & logs
	{
		reqOrders := httptest.NewRequest("GET", "/api/orders/recent", nil)
		recOrders := httptest.NewRecorder()
		mux.ServeHTTP(recOrders, reqOrders)
		if recOrders.Code != http.StatusOK {
			t.Fatalf("expected 200 for recent orders, got %d", recOrders.Code)
		}

		reqLogs := httptest.NewRequest("GET", "/api/logs/recent", nil)
		recLogs := httptest.NewRecorder()
		mux.ServeHTTP(recLogs, reqLogs)
		if recLogs.Code != http.StatusOK {
			t.Fatalf("expected 200 for recent logs, got %d", recLogs.Code)
		}
	}

	// 3. Manual refresh
	{
		reqRef := httptest.NewRequest("POST", "/api/refresh", nil)
		recRef := httptest.NewRecorder()
		mux.ServeHTTP(recRef, reqRef)
		if recRef.Code != http.StatusOK {
			t.Fatalf("expected 200 for refresh, got %d", recRef.Code)
		}
	}

	// 4. Jobs endpoint listing
	{
		reqJobs := httptest.NewRequest("GET", "/api/jobs", nil)
		recJobs := httptest.NewRecorder()
		mux.ServeHTTP(recJobs, reqJobs)
		if recJobs.Code != http.StatusOK {
			t.Fatalf("expected 200 for list jobs, got %d", recJobs.Code)
		}
	}
}

func TestOpsServer_DataExplorationEndpoints(t *testing.T) {
	state := NewOpsState()
	state.RecordApplication("ord_exp_1", "shp_alpha", "cust_exp_1", money.FromPaise(1000000))
	state.RecordDecision("ord_exp_1", "cust_exp_1", "APPROVED", 1, 800, map[string]any{"rating": 5})
	state.RecordLoanFunded(555, "ord_exp_1", "shp_alpha", "cust_exp_1", money.FromPaise(1000000), 1)

	server := NewServer(state, t.TempDir(), t.TempDir())
	server.SetAdminToken("admin_secret_token")
	mux := server.Routes()

	// 1. Browsing data requires NO token (read-only endpoints)
	endpoints := []string{
		"/api/orders",
		"/api/loans",
		"/api/customers",
		"/api/shops",
		"/api/merchants",
		"/api/repayments",
		"/api/returns",
		"/api/ledger/postings",
		"/api/ledger/accounts",
		"/api/diagnostics",
		"/api/orders/ord_exp_1",
	}

	for _, ep := range endpoints {
		req := httptest.NewRequest("GET", ep, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for %s, got %d (body: %s)", ep, rec.Code, rec.Body.String())
		}
	}

	// 2. Mutations REQUIRE token
	mutations := []struct {
		method string
		url    string
		body   string
	}{
		{"POST", "/api/controls/shops", `{"action":"pause_all"}`},
		{"POST", "/api/controls/intake", `{"enabled":false}`},
		{"POST", "/api/controls/fault", `{"action":"flush_redis"}`},
		{"POST", "/api/controls/clock", `{"action":"pause"}`},
		{"POST", "/api/jobs/verifier", `{}`},
	}

	for _, m := range mutations {
		// Without token -> 401
		req := httptest.NewRequest(m.method, m.url, strings.NewReader(m.body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthorized %s %s, got %d", m.method, m.url, rec.Code)
		}

		// With token -> Accepted or OK (not 401)
		reqAuth := httptest.NewRequest(m.method, m.url, strings.NewReader(m.body))
		reqAuth.Header.Set("X-Admin-Token", "admin_secret_token")
		recAuth := httptest.NewRecorder()
		mux.ServeHTTP(recAuth, reqAuth)
		if recAuth.Code == http.StatusUnauthorized {
			t.Fatalf("expected authorized status for %s %s, got 401", m.method, m.url)
		}
	}
}

func TestOpsServer_CheckAdminAuthHardening(t *testing.T) {
	// 1. Empty admin token fails closed
	state := NewOpsState()
	serverEmpty := NewServer(state, "", "")
	muxEmpty := serverEmpty.Routes()

	req := httptest.NewRequest("POST", "/api/auth/verify", nil)
	rec := httptest.NewRecorder()
	muxEmpty.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when ADMIN_TOKEN is empty, got %d", rec.Code)
	}

	// 2. Configured token rejects default backdoor token and query string token, and doesn't leak secret
	server := NewServer(state, "", "")
	server.SetAdminToken("real-prod-secret")
	mux := server.Routes()

	reqBackdoor := httptest.NewRequest("POST", "/api/auth/verify", nil)
	reqBackdoor.Header.Set("X-Admin-Token", "deferra_admin_secret_token")
	recBackdoor := httptest.NewRecorder()
	mux.ServeHTTP(recBackdoor, reqBackdoor)
	if recBackdoor.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for default backdoor token, got %d", recBackdoor.Code)
	}
	if strings.Contains(recBackdoor.Body.String(), "deferra_admin_secret_token") {
		t.Fatalf("401 response body leaked default token: %s", recBackdoor.Body.String())
	}

	reqQuery := httptest.NewRequest("POST", "/api/auth/verify?token=real-prod-secret", nil)
	recQuery := httptest.NewRecorder()
	mux.ServeHTTP(recQuery, reqQuery)
	if recQuery.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for query string token, got %d", recQuery.Code)
	}

	reqValid := httptest.NewRequest("POST", "/api/auth/verify", nil)
	reqValid.Header.Set("Authorization", "Bearer real-prod-secret")
	recValid := httptest.NewRecorder()
	mux.ServeHTTP(recValid, reqValid)
	if recValid.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid Bearer token, got %d", recValid.Code)
	}
}

func TestCountVerifierChecks(t *testing.T) {
	out := "[verifier] Check  1/16: Ledger balance ... PASS\n[verifier] Check  2/16: One loan ... FAIL\n" +
		"1   | Ledger balance | PASS     | ok\n2   | One loan | FAIL     | bad\n"
	if p, f := countVerifierChecks(out); p != 1 || f != 1 {
		t.Fatalf("expected 1 passed and 1 failed, got %d and %d", p, f)
	}
}

func TestOpsServer_ControlFailuresAreReported(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer down.Close()
	server := NewServer(NewOpsState(), t.TempDir(), t.TempDir())
	server.SetAdminToken("tok")
	server.SetServiceURLs(down.URL, down.URL, down.URL, down.URL, down.URL)
	mux := server.Routes()

	for url, body := range map[string]string{
		"/api/controls/fault": `{"action":"slow_bureau"}`,
		"/api/controls/clock": `{"action":"advance","duration":"1d"}`,
	} {
		req := httptest.NewRequest("POST", url, strings.NewReader(body))
		req.Header.Set("X-Admin-Token", "tok")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("%s: expected 502 when the service fails, got %d", url, rec.Code)
		}
	}
}
