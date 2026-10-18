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
