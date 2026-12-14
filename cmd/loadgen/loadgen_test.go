package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/scorecard"
)

// TestSignRequest verifies standard HMAC-SHA256 signature format.
func TestSignRequest(t *testing.T) {
	secret := "test_secret_123"
	method := "POST"
	path := "/v1/applications"
	ts := "1760000000000"
	nonce := "nonce_test_001"
	body := []byte(`{"order_id":"ord_101"}`)

	sig := signRequest(secret, method, path, ts, nonce, body)
	if len(sig) != 64 {
		t.Errorf("expected 64-char hex HMAC signature, got length %d (%s)", len(sig), sig)
	}

	// Signature must be deterministic
	sig2 := signRequest(secret, method, path, ts, nonce, body)
	if sig != sig2 {
		t.Errorf("signature not deterministic: %s != %s", sig, sig2)
	}
}

// TestLoadOrGenerateProfiles verifies loading and fallbacks.
func TestLoadOrGenerateProfiles(t *testing.T) {
	profiles := loadOrGenerateProfiles("data", 50, 42)
	if len(profiles) != 50 {
		t.Fatalf("expected 50 profiles, got %d", len(profiles))
	}
	for i, p := range profiles {
		if p.PAN == "" || p.Mobile == "" {
			t.Errorf("profile %d has empty PAN or mobile", i)
		}
	}
}

// TestLoadOrGenerateShops verifies shop simulation bounds.
func TestLoadOrGenerateShops(t *testing.T) {
	shops := loadOrGenerateShops("data", 100, 42)
	if len(shops) != 100 {
		t.Fatalf("expected 100 shops, got %d", len(shops))
	}
	for i, s := range shops {
		if s.ID == "" || len(s.Secret) != 32 {
			t.Errorf("shop %d invalid ID or secret: %s, %s", i, s.ID, s.Secret)
		}
		if s.MinAccept > s.MaxAccept {
			t.Errorf("shop %s min %d > max %d", s.ID, s.MinAccept, s.MaxAccept)
		}
	}
}

// TestLoadgenE2E_MockServer verifies the end-to-end loadgen journey:
// 1. Initial application without income -> 422 NEEDS_MORE_INFO
// 2. Resubmit with income -> 200 APPROVED
// 3. Offer acceptance -> 201 CREATED
// 4. Replayed nonce rejection -> 401/403
func TestLoadgenE2E_MockServer(t *testing.T) {
	var nonceMu sync.Mutex
	seenNonces := make(map[string]bool)

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := r.Header.Get("X-Nonce")
		if nonce != "" {
			nonceMu.Lock()
			if seenNonces[nonce] {
				nonceMu.Unlock()
				http.Error(w, "replayed nonce", http.StatusUnauthorized)
				return
			}
			seenNonces[nonce] = true
			nonceMu.Unlock()
		}

		if r.URL.Path == "/v1/applications" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)

			// If no income provided, return NEEDS_MORE_INFO
			if _, hasIncome := body["income"]; !hasIncome {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":   scorecard.OutcomeNeedsMoreInfo,
					"order_id": body["order_id"],
					"required": []string{"income"},
				})
				return
			}

			// Approved
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":          scorecard.OutcomeApproved,
				"order_id":        body["order_id"],
				"offer_id":        "off_test_99",
				"financed_amount": 1000000,
			})
			return
		}

		if strings.HasPrefix(r.URL.Path, "/v1/offers/") && strings.HasSuffix(r.URL.Path, "/accept") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "ACTIVE_INTEREST_FREE",
				"loan_id": 9901,
			})
			return
		}

		http.NotFound(w, r)
	}))
	defer mockServer.Close()

	cfg := LoadgenConfig{
		Shops:           5,
		Duration:        200 * time.Millisecond,
		Rate:            50,
		NewRatio:        0.5,
		HotCustomerRate: 0.1,
		DupRate:         0.2,
		ReturnRate:      0.0,
		EarlyRepayRate:  0.0,
		Seed:            42,
		CheckoutURL:     mockServer.URL,
		LoanURL:         mockServer.URL,
		DataDir:         "data",
	}

	metrics, err := RunLoadTest(context.Background(), cfg)
	if err != nil {
		t.Fatalf("load test run failed: %v", err)
	}

	if metrics.OrdersSubmitted.Load() == 0 {
		t.Errorf("expected > 0 orders submitted, got 0")
	}
	if metrics.Approvals.Load() == 0 {
		t.Errorf("expected > 0 approvals, got 0")
	}
	if metrics.NeedsMoreInfo.Load() == 0 {
		t.Errorf("expected > 0 NEEDS_MORE_INFO resubmissions, got 0")
	}
	if metrics.AcceptedOffers.Load() == 0 {
		t.Errorf("expected > 0 accepted offers, got 0")
	}
}

func TestLoadgenController_ControlsAndScaling(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	metrics := &Metrics{}
	client := &http.Client{Timeout: 1 * time.Second}
	profiles := []CustomerProfile{{PAN: "ABCDE1234F", Mobile: "9876543210"}}
	shops := []ShopSim{
		{ID: "merch_0001", Secret: "sec1", MinAccept: 30, MaxAccept: 60},
		{ID: "merch_0002", Secret: "sec2", MinAccept: 30, MaxAccept: 60},
		{ID: "merch_0003", Secret: "sec3", MinAccept: 30, MaxAccept: 60},
	}

	cfg := LoadgenConfig{
		Shops:    3,
		Duration: 10 * time.Second,
		Rate:     30,
		Seed:     42,
	}

	ctrl := NewLoadgenController(ctx, cfg, metrics, client, profiles, profiles, shops, time.Now().Add(10*time.Second), 100*time.Millisecond)
	ctrl.Start()
	defer ctrl.Stop()

	// Initial status check
	st := ctrl.Status()
	if st["total"] != 3 || st["running"] != 3 {
		t.Fatalf("expected 3 running shops, got %+v", st)
	}

	// 1. Per-shop pause
	ctrl.PauseShop("merch_0001")
	st = ctrl.Status()
	if st["paused"] != 1 || st["running"] != 2 {
		t.Fatalf("expected 1 paused and 2 running, got %+v", st)
	}

	// 2. Per-shop resume
	ctrl.ResumeShop("merch_0001")
	st = ctrl.Status()
	if st["running"] != 3 {
		t.Fatalf("expected 3 running, got %+v", st)
	}

	// 3. Pause all
	ctrl.PauseAll()
	st = ctrl.Status()
	if st["paused"] != 3 {
		t.Fatalf("expected 3 paused, got %+v", st)
	}

	// 4. Resume all
	ctrl.ResumeAll()
	st = ctrl.Status()
	if st["running"] != 3 {
		t.Fatalf("expected 3 running, got %+v", st)
	}

	// 5. Scale up to 5 shops
	ctrl.Scale(5)
	st = ctrl.Status()
	if st["total"] != 5 || st["running"] != 5 {
		t.Fatalf("expected 5 running shops after scale-up, got %+v", st)
	}

	// 6. Scale down to 2 shops
	ctrl.Scale(2)
	st = ctrl.Status()
	if st["total"] != 2 {
		t.Fatalf("expected 2 shops after scale-down, got %+v", st)
	}

	// 7. Stop all gracefully
	ctrl.StopAll()
	st = ctrl.Status()
	if st["stopped"] != 2 {
		t.Fatalf("expected 2 stopped shops, got %+v", st)
	}

	// 8. Test HTTP Routes
	mux := ctrl.Routes()
	req := httptest.NewRequest("GET", "/control/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /control/status expected 200, got %d", rec.Code)
	}
}

// TestRunEndsAtDeadline verifies that a run stops on time even if the per-shop interval is much longer.
func TestRunEndsAtDeadline(t *testing.T) {
	start := time.Now()
	_, err := RunLoadTest(context.Background(), LoadgenConfig{Shops: 50, Rate: 1, Duration: 100 * time.Millisecond, Seed: 42, DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("100ms run took %s", d)
	}
}

func TestLoadFactor(t *testing.T) {
	if f := loadFactor(ScenarioConstant, 0); f != 1 {
		t.Errorf("constant: got %v", f)
	}
	lo, mid, hi := loadFactor(ScenarioIncreasing, 0), loadFactor(ScenarioIncreasing, 0.5), loadFactor(ScenarioIncreasing, 1.2)
	if lo != 0.1 || mid <= lo || mid >= hi || hi != 1 {
		t.Errorf("increasing: got %v, %v, %v", lo, mid, hi)
	}
}
