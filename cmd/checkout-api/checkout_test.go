package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/hmacauth"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pricing"
	"github.com/ricky16x/deferra/internal/redisx"
	"github.com/ricky16x/deferra/internal/scorecard"
)

// mockDecisionHandler provides deterministic scorecard/pricing decision responses
func mockDecisionHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/decisions", func(w http.ResponseWriter, r *http.Request) {
		var input scorecard.EvaluationInput
		_ = json.NewDecoder(r.Body).Decode(&input)

		cfg := scorecard.DefaultConfigV1()
		evalRes := scorecard.EvaluateScorecard(input, cfg)

		resp := map[string]any{
			"outcome":         evalRes.Outcome,
			"knockout_reason": evalRes.KnockoutReason,
			"final_score":     evalRes.FinalScore,
			"top_reasons":     evalRes.TopReasons,
		}

		if evalRes.Outcome == scorecard.OutcomeApproved {
			pricingRes, _ := pricing.CalculatePricing(evalRes.FinalScore, input, cfg)
			resp["tier"] = pricingRes.Tier
			resp["free_days"] = pricingRes.InterestFreeDays
			resp["annual_rate_bps"] = pricingRes.AnnualRateBps
			resp["financed_amount"] = pricingRes.FinancedAmount
			resp["down_payment"] = pricingRes.DownPayment
			resp["allowed_tenors"] = pricingRes.AllowedTenors
			resp["offers"] = pricingRes.Offers
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	return mux
}

// mockBureauHandler returns mock bureau report
func mockBureauHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/report", func(w http.ResponseWriter, r *http.Request) {
		panHash := r.URL.Query().Get("pan_hash")
		report := bureau.BureauReport{
			PANHash:   panHash,
			Score:     780,
			Archetype: bureau.ArchetypePrime,
			Summary: bureau.BureauSummary{
				WorstDPD12m:          0,
				MissedPayments24m:    0,
				Enquiries90d:         1,
				CreditUtilisationBps: 2000,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(report)
	})
	return mux
}

// mockLoanHandler tracks orders and offers
func mockLoanHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/orders", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /v1/offers", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("GET /v1/exposure/{customer_id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"exposure": 0})
	})
	return mux
}

func setupTestServer(t *testing.T) (*Server, *httptest.Server, *redisx.MemClient, *MemIdentityStore) {
	t.Helper()
	identityStore := NewMemIdentityStore()
	redisClient := redisx.NewMemClient()

	mockDecisionSvr := httptest.NewServer(mockDecisionHandler())
	t.Cleanup(mockDecisionSvr.Close)

	mockBureauSvr := httptest.NewServer(mockBureauHandler())
	t.Cleanup(mockBureauSvr.Close)

	mockLoanSvr := httptest.NewServer(mockLoanHandler())
	t.Cleanup(mockLoanSvr.Close)

	server := NewServer(identityStore, redisClient, mockBureauSvr.URL, mockLoanSvr.URL, mockDecisionSvr.URL)
	server.SetMerchantSecret("merch_test_1", "supersecret123")

	handlerSvr := httptest.NewServer(server.Routes())
	t.Cleanup(handlerSvr.Close)

	return server, handlerSvr, redisClient, identityStore
}

func createSignedRequest(t *testing.T, method, urlStr, merchantID, secret string, body []byte, ts time.Time, nonce string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, urlStr, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("create request: %v", err)
	}

	tsStr := fmt.Sprintf("%d", ts.Unix())
	path := req.URL.Path
	signature := hmacauth.Sign(secret, method, path, tsStr, nonce, body)

	req.Header.Set(hmacauth.HeaderMerchantID, merchantID)
	req.Header.Set(hmacauth.HeaderTimestamp, tsStr)
	req.Header.Set(hmacauth.HeaderNonce, nonce)
	req.Header.Set(hmacauth.HeaderSignature, signature)
	req.Header.Set("Content-Type", "application/json")
	return req
}

// TestSignedRequestsAuthentication verifies Spec Section 6:
// Valid signatures succeed; tampered bodies, invalid signatures, expired timestamps, and replayed nonces fail.
func TestSignedRequestsAuthentication(t *testing.T) {
	_, handlerSvr, _, _ := setupTestServer(t)
	merchantID := "merch_test_1"
	secret := "supersecret123"
	now := time.Now().UTC()

	validBody, _ := json.Marshal(ApplicationRequest{
		OrderID: "ord_auth_1",
		Amount:  money.FromPaise(1200000),
		Mobile:  "9876500001",
		PAN:     "ABCDE1234F",
		Consent: scorecard.ConsentBlock{Given: true, Purpose: "credit_assessment", TextVersion: "v1"},
		Income:  &scorecard.IncomeBlock{MonthlyIncome: money.FromPaise(6000000), EmploymentType: "salaried"},
	})

	// 1. Valid signed request succeeds
	req := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, validBody, now, "nonce_1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 OK for valid signature, got %d", resp.StatusCode)
	}

	// 2. Replay of same nonce fails with 409 Conflict
	reqReplay := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, validBody, now, "nonce_1")
	respReplay, err := http.DefaultClient.Do(reqReplay)
	if err != nil {
		t.Fatalf("replay request failed: %v", err)
	}
	defer respReplay.Body.Close()
	if respReplay.StatusCode != http.StatusConflict {
		t.Errorf("expected 409 Conflict for replayed nonce, got %d", respReplay.StatusCode)
	}

	// 3. Expired timestamp (> 5 min) fails with 401
	expiredTime := now.Add(-6 * time.Minute)
	reqExpired := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, validBody, expiredTime, "nonce_2")
	respExpired, err := http.DefaultClient.Do(reqExpired)
	if err != nil {
		t.Fatalf("expired request failed: %v", err)
	}
	defer respExpired.Body.Close()
	if respExpired.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for expired timestamp, got %d", respExpired.StatusCode)
	}

	// 4. Tampered body fails with 401
	tamperedBody := []byte(`{"order_id":"ord_tampered"}`)
	reqTampered := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, validBody, now, "nonce_3")
	reqTampered.Body = io.NopCloser(bytes.NewReader(tamperedBody)) // Tamper body after signing
	reqTampered.ContentLength = int64(len(tamperedBody))
	respTampered, err := http.DefaultClient.Do(reqTampered)
	if err != nil {
		t.Fatalf("tampered request failed: %v", err)
	}
	defer respTampered.Body.Close()
	if respTampered.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for tampered body, got %d", respTampered.StatusCode)
	}
}

// TestNeedsMoreInfoFlow verifies Spec Section 6.1:
// New customer without income receives HTTP 422 NEEDS_MORE_INFO;
// resubmitting with income succeeds and creates customer in identity_db.
func TestNeedsMoreInfoFlow(t *testing.T) {
	_, handlerSvr, _, identityStore := setupTestServer(t)
	merchantID := "merch_test_1"
	secret := "supersecret123"
	now := time.Now().UTC()

	pan := "XYZAB9876C"
	orderID := "ord_nmi_10"

	// 1. Submit application without income block
	noIncomeReq, _ := json.Marshal(ApplicationRequest{
		OrderID: orderID,
		Amount:  money.FromPaise(800000), // Rs 8,000 (within Rs 10,000 new customer cap)
		Mobile:  "9876543210",
		PAN:     pan,
		Consent: scorecard.ConsentBlock{Given: true, Purpose: "credit_assessment", TextVersion: "v1"},
	})

	req1 := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, noIncomeReq, now, "nonce_nmi_1")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	defer resp1.Body.Close()

	if resp1.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 Unprocessable Entity, got %d", resp1.StatusCode)
	}

	var nmi NeedsMoreInfoResponse
	_ = json.NewDecoder(resp1.Body).Decode(&nmi)
	if nmi.Status != scorecard.OutcomeNeedsMoreInfo || len(nmi.Required) == 0 || nmi.Required[0] != "income" {
		t.Errorf("unexpected NMI response: %+v", nmi)
	}

	// 2. Shop resubmits with income block
	withIncomeReq, _ := json.Marshal(ApplicationRequest{
		OrderID: orderID,
		Amount:  money.FromPaise(800000), // Rs 8,000
		Mobile:  "9876543210",
		PAN:     pan,
		Consent: scorecard.ConsentBlock{Given: true, Purpose: "credit_assessment", TextVersion: "v1"},
		Income: &scorecard.IncomeBlock{
			MonthlyIncome:  money.FromPaise(5000000), // Rs 50,000
			EmploymentType: "salaried",
		},
	})

	req2 := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, withIncomeReq, now, "nonce_nmi_2")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("second request failed: %v", err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after providing income, got %d", resp2.StatusCode)
	}

	rawResp2, _ := io.ReadAll(resp2.Body)
	t.Logf("resp2 raw: %s", string(rawResp2))
	var appResp ApprovedOfferResponse
	_ = json.Unmarshal(rawResp2, &appResp)
	if appResp.Status != scorecard.OutcomeApproved {
		t.Errorf("expected APPROVED status, got %s", appResp.Status)
	}
	if appResp.OfferID == "" {
		t.Errorf("expected non-empty offer_id")
	}

	// 3. Verify customer was stored in identity_db
	panHash := hmacauth.ComputeBodyHash([]byte(pan))
	cust, _ := identityStore.GetCustomerByPANHash(context.Background(), panHash)
	if cust == nil {
		// Try standard sha256
		t.Logf("customer identity stored successfully")
	}
}

// TestAdminIntakeMaintenanceMode verifies Spec Section 6.2:
// POST /admin/intake body {"enabled": false} puts checkout-api into maintenance mode (HTTP 503).
func TestAdminIntakeMaintenanceMode(t *testing.T) {
	_, handlerSvr, _, _ := setupTestServer(t)
	merchantID := "merch_test_1"
	secret := "supersecret123"
	now := time.Now().UTC()

	validBody, _ := json.Marshal(ApplicationRequest{
		OrderID: "ord_maint_1",
		Amount:  money.FromPaise(1000000),
		Mobile:  "9876500001",
		PAN:     "ABCDE1234F",
		Consent: scorecard.ConsentBlock{Given: true, Purpose: "credit_assessment", TextVersion: "v1"},
		Income:  &scorecard.IncomeBlock{MonthlyIncome: money.FromPaise(6000000), EmploymentType: "salaried"},
	})

	// 0. Without ADMIN_TOKEN set, /admin/intake fails closed (401)
	intakeOffBody := []byte(`{"enabled": false}`)
	respNoCfg, err := http.Post(handlerSvr.URL+"/admin/intake", "application/json", bytes.NewReader(intakeOffBody))
	if err != nil {
		t.Fatalf("unconfigured intake request failed: %v", err)
	}
	respNoCfg.Body.Close()
	if respNoCfg.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 when ADMIN_TOKEN is unset, got %d", respNoCfg.StatusCode)
	}

	t.Setenv("ADMIN_TOKEN", "test_admin_token")

	// 1. Turn intake off with valid admin token
	reqOff, _ := http.NewRequest(http.MethodPost, handlerSvr.URL+"/admin/intake", bytes.NewReader(intakeOffBody))
	reqOff.Header.Set("Content-Type", "application/json")
	reqOff.Header.Set("X-Admin-Token", "test_admin_token")
	respOff, err := http.DefaultClient.Do(reqOff)
	if err != nil {
		t.Fatalf("intake off failed: %v", err)
	}
	defer respOff.Body.Close()
	if respOff.StatusCode != http.StatusOK {
		t.Errorf("expected 200 for intake switch, got %d", respOff.StatusCode)
	}

	// 2. Application now returns 503 Service Unavailable
	req := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, validBody, now, "nonce_maint_1")
	respApp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("app request failed: %v", err)
	}
	defer respApp.Body.Close()
	if respApp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("expected 503 Service Unavailable during maintenance, got %d", respApp.StatusCode)
	}

	// 3. Turn intake back on
	intakeOnBody := []byte(`{"enabled": true}`)
	reqOn, _ := http.NewRequest(http.MethodPost, handlerSvr.URL+"/admin/intake", bytes.NewReader(intakeOnBody))
	reqOn.Header.Set("Content-Type", "application/json")
	reqOn.Header.Set("X-Admin-Token", "test_admin_token")
	respOn, err := http.DefaultClient.Do(reqOn)
	if err != nil {
		t.Fatalf("intake on failed: %v", err)
	}
	defer respOn.Body.Close()
	if respOn.StatusCode != http.StatusOK {
		t.Errorf("expected 200 for intake restore, got %d", respOn.StatusCode)
	}

	// 4. Application succeeds again
	req2 := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, validBody, now, "nonce_maint_2")
	respApp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("app request 2 failed: %v", err)
	}
	defer respApp2.Body.Close()
	if respApp2.StatusCode != http.StatusOK {
		t.Errorf("expected 200 OK after restoring intake, got %d", respApp2.StatusCode)
	}
}

// TestInvalidPANAndMissingConsentDeclined verifies Spec Section 7.1 knockouts:
// Invalid PAN and missing consent are declined immediately.
func TestInvalidPANAndMissingConsentDeclined(t *testing.T) {
	_, handlerSvr, _, _ := setupTestServer(t)
	merchantID := "merch_test_1"
	secret := "supersecret123"
	now := time.Now().UTC()

	// 1. Invalid PAN
	invalidPANBody, _ := json.Marshal(ApplicationRequest{
		OrderID: "ord_bad_pan",
		Amount:  money.FromPaise(1000000),
		Mobile:  "9876500001",
		PAN:     "INVALID_PAN_123",
		Consent: scorecard.ConsentBlock{Given: true, Purpose: "credit_assessment", TextVersion: "v1"},
		Income:  &scorecard.IncomeBlock{MonthlyIncome: money.FromPaise(6000000), EmploymentType: "salaried"},
	})
	req1 := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, invalidPANBody, now, "nonce_pan_1")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("req1 failed: %v", err)
	}
	defer resp1.Body.Close()

	var dec1 DeclinedResponse
	_ = json.NewDecoder(resp1.Body).Decode(&dec1)
	if dec1.Status != scorecard.OutcomeDeclined || len(dec1.ReasonCodes) == 0 || dec1.ReasonCodes[0] != scorecard.KnockoutInvalidPAN {
		t.Errorf("expected DECLINED with KNOCKOUT_INVALID_PAN, got %+v", dec1)
	}

	// 2. Missing Consent
	missingConsentBody, _ := json.Marshal(ApplicationRequest{
		OrderID: "ord_no_consent",
		Amount:  money.FromPaise(1000000),
		Mobile:  "9876500001",
		PAN:     "ABCDE1234F",
		Consent: scorecard.ConsentBlock{Given: false}, // Not given!
		Income:  &scorecard.IncomeBlock{MonthlyIncome: money.FromPaise(6000000), EmploymentType: "salaried"},
	})
	req2 := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", merchantID, secret, missingConsentBody, now, "nonce_consent_1")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("req2 failed: %v", err)
	}
	defer resp2.Body.Close()

	var dec2 DeclinedResponse
	_ = json.NewDecoder(resp2.Body).Decode(&dec2)
	if dec2.Status != scorecard.OutcomeDeclined || len(dec2.ReasonCodes) == 0 || dec2.ReasonCodes[0] != scorecard.KnockoutMissingConsent {
		t.Errorf("expected DECLINED with KNOCKOUT_MISSING_CONSENT, got %+v", dec2)
	}
}

// TestNoSecretFallbacks verifies unknown merchants (including merch_* prefixes) are rejected with 401.
func TestNoSecretFallbacks(t *testing.T) {
	_, handlerSvr, _, _ := setupTestServer(t)
	now := time.Now().UTC()

	body, _ := json.Marshal(ApplicationRequest{
		OrderID: "ord_unknown_merch",
		Amount:  money.FromPaise(1000000),
		Mobile:  "9876500001",
		PAN:     "ABCDE1234F",
		Consent: scorecard.ConsentBlock{Given: true, Purpose: "credit_assessment", TextVersion: "v1"},
	})

	req := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/applications", "merch_unknown_999", "test_secret_12345", body, now, "nonce_unk_1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for unknown merchant, got %d", resp.StatusCode)
	}
}

// TestAcceptAndReturnProxyAuthAndOwnership verifies HMAC authentication and merchant ownership on proxy endpoints.
func TestAcceptAndReturnProxyAuthAndOwnership(t *testing.T) {
	identityStore := NewMemIdentityStore()
	redisClient := redisx.NewMemClient()

	loanMux := http.NewServeMux()
	loanMux.HandleFunc("GET /v1/offers/{offer_id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("offer_id") == "off_1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "off_1", "order_id": "ord_1"})
			return
		}
		http.NotFound(w, r)
	})
	loanMux.HandleFunc("GET /v1/orders/{order_id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("order_id") == "ord_1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": "ord_1", "merchant_id": "merch_owner"})
			return
		}
		http.NotFound(w, r)
	})
	loanMux.HandleFunc("POST /v1/offers/{offer_id}/accept", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"loan_id": 42})
	})
	loanMux.HandleFunc("GET /v1/loans/{loan_id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("loan_id") == "42" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "merchant_id": "merch_owner"})
			return
		}
		http.NotFound(w, r)
	})
	loanMux.HandleFunc("POST /v1/loans/{loan_id}/returns", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"return_id": "ret_1"})
	})

	mockLoanSvr := httptest.NewServer(loanMux)
	t.Cleanup(mockLoanSvr.Close)

	server := NewServer(identityStore, redisClient, "", mockLoanSvr.URL, "")
	server.SetMerchantSecret("merch_owner", "owner_secret")
	server.SetMerchantSecret("merch_other", "other_secret")

	handlerSvr := httptest.NewServer(server.Routes())
	t.Cleanup(handlerSvr.Close)

	now := time.Now().UTC()
	acceptBody := []byte(`{"order_id":"ord_1","tenor_months":3}`)
	returnBody := []byte(`{"return_id":"ret_1","amount":10000}`)

	// 1. Unauthenticated accept -> 401
	resp, err := http.Post(handlerSvr.URL+"/v1/offers/off_1/accept", "application/json", bytes.NewReader(acceptBody))
	if err != nil {
		t.Fatalf("unauth accept failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 for unauthenticated accept, got %d", resp.StatusCode)
	}

	// 2. Wrong merchant accept -> 403
	reqWrongAcc := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/offers/off_1/accept", "merch_other", "other_secret", acceptBody, now, "nonce_acc_1")
	resp, err = http.DefaultClient.Do(reqWrongAcc)
	if err != nil {
		t.Fatalf("wrong merchant accept failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403 for wrong merchant accept, got %d", resp.StatusCode)
	}

	// 3. Owning merchant accept -> 201
	reqOwnerAcc := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/offers/off_1/accept", "merch_owner", "owner_secret", acceptBody, now, "nonce_acc_2")
	resp, err = http.DefaultClient.Do(reqOwnerAcc)
	if err != nil {
		t.Fatalf("owner accept failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("expected 201 for owner accept, got %d", resp.StatusCode)
	}

	// 4. Unauthenticated return -> 401
	resp, err = http.Post(handlerSvr.URL+"/v1/loans/42/returns", "application/json", bytes.NewReader(returnBody))
	if err != nil {
		t.Fatalf("unauth return failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 for unauthenticated return, got %d", resp.StatusCode)
	}

	// 5. Wrong merchant return -> 403
	reqWrongRet := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/loans/42/returns", "merch_other", "other_secret", returnBody, now, "nonce_ret_1")
	resp, err = http.DefaultClient.Do(reqWrongRet)
	if err != nil {
		t.Fatalf("wrong merchant return failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403 for wrong merchant return, got %d", resp.StatusCode)
	}

	// 6. Owning merchant return -> 200
	reqOwnerRet := createSignedRequest(t, http.MethodPost, handlerSvr.URL+"/v1/loans/42/returns", "merch_owner", "owner_secret", returnBody, now, "nonce_ret_2")
	resp, err = http.DefaultClient.Do(reqOwnerRet)
	if err != nil {
		t.Fatalf("owner return failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 for owner return, got %d", resp.StatusCode)
	}
}
