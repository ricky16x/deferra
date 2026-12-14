package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/scorecard"
)

// CustomerProfile represents a customer profile loaded from data/profiles.jsonl.
type CustomerProfile struct {
	PAN            string      `json:"pan"`
	PANHash        string      `json:"pan_hash"`
	Mobile         string      `json:"mobile"`
	Name           string      `json:"name"`
	DateOfBirth    string      `json:"date_of_birth"`
	DeclaredIncome money.Money `json:"declared_income"`
	Employment     string      `json:"employment"`
	Archetype      string      `json:"archetype"`
	Behavior       string      `json:"behavior"`
	ReturnRate     float64     `json:"return_rate"`
}

// ShopBehavior represents a shop acceptance range loaded from data/shop_behavior.jsonl.
type ShopBehavior struct {
	MerchantID string `json:"merchant_id"`
	MinAccept  int    `json:"min_accept"`
	MaxAccept  int    `json:"max_accept"`
	Width      int    `json:"width"`
}

// ShopSim represents an autonomous shop simulator running as a goroutine.
type ShopSim struct {
	ID        string
	Secret    string
	MinAccept int
	MaxAccept int
}

// LoadgenConfig holds configuration for the load test run per Spec Section 13.
type LoadgenConfig struct {
	Shops           int
	Duration        time.Duration
	Rate            int // target orders per second across all shops
	NewRatio        float64
	HotCustomerRate float64
	DupRate         float64
	ReturnRate      float64
	EarlyRepayRate  float64
	Seed            int64
	CheckoutURL     string
	LoanURL         string
	CollectorURL    string
	DataDir         string
	TranscriptDir   string
	ControlAddr     string
	Scenario        string // ScenarioConstant (default) or ScenarioIncreasing
}

const (
	ScenarioConstant   = "constant"   // the target rate throughout
	ScenarioIncreasing = "increasing" // grows linearly from 10% to 100% of the target rate
)

// loadFactor returns the share of the target rate to send after the given share of the run.
func loadFactor(scenario string, progress float64) float64 {
	if scenario != ScenarioIncreasing {
		return 1
	}
	return min(1, 0.1+0.9*max(0, progress))
}

// Metrics tracks real throughput, latency, and error counts.
type Metrics struct {
	OrdersSubmitted  atomic.Int64
	NeedsMoreInfo    atomic.Int64
	Approvals        atomic.Int64
	Declines         atomic.Int64
	AcceptedOffers   atomic.Int64
	Walkaways        atomic.Int64
	LoansFunded      atomic.Int64
	ReturnsProcessed atomic.Int64
	RepaymentsDone   atomic.Int64
	DuplicateRejects atomic.Int64
	ReplayRejects    atomic.Int64
	Errors           atomic.Int64
	mu               sync.Mutex
	Latencies        []time.Duration
}

func (m *Metrics) RecordLatency(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Latencies = append(m.Latencies, d)
}

func (m *Metrics) Percentiles() (p50, p95, p99 time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.Latencies)
	if n == 0 {
		return 0, 0, 0
	}
	// Quick selection / sort slice copy
	sorted := make([]time.Duration, n)
	copy(sorted, m.Latencies)
	slices.Sort(sorted)
	p50 = sorted[n*50/100]
	p95 = sorted[n*95/100]
	p99 = sorted[n*99/100]
	return
}

func signRequest(secret, method, path, ts, nonce string, body []byte) string {
	h := sha256.Sum256(body)
	bodyHash := hex.EncodeToString(h[:])
	payload := method + "\n" + path + "\n" + ts + "\n" + nonce + "\n" + bodyHash
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func loadOrGenerateProfiles(dataDir string, count int, seed int64) []CustomerProfile {
	profFile := filepath.Join(dataDir, "profiles.jsonl")
	var profiles []CustomerProfile

	if data, err := os.ReadFile(profFile); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var p CustomerProfile
			if err := json.Unmarshal([]byte(line), &p); err == nil {
				profiles = append(profiles, p)
			}
		}
		if len(profiles) >= count {
			return profiles[:count]
		}
	}

	// Generate synthetically if file missing
	rng := rand.New(rand.NewSource(seed))
	gen := bureau.NewSyntheticGenerator(seed)
	now := time.Now().UTC()

	profiles = make([]CustomerProfile, count)
	for i := 0; i < count; i++ {
		arch := bureau.ArchetypePrime
		if i%3 == 0 {
			arch = bureau.ArchetypeNearPrime
		}
		ind, _, _ := gen.GenerateIndividualWithTradelines(arch, now)
		profiles[i] = CustomerProfile{
			PAN:            ind.PAN,
			PANHash:        ind.PANHash,
			Mobile:         ind.Mobile,
			Name:           ind.Name,
			DateOfBirth:    ind.DOB.Format("2006-01-02"),
			DeclaredIncome: money.FromPaise(int64((30000 + rng.Intn(40000)) * 100)),
			Employment:     "salaried",
			Archetype:      arch,
			Behavior:       "pays_free_period",
			ReturnRate:     0.05,
		}
	}
	return profiles
}

// merchantSecret derives the same signing secret that cmd/seed stores for the merchant.
func merchantSecret(seed int64, merchantID string) string {
	mac := hmac.New(sha256.New, fmt.Appendf(nil, "secret_seed_%d", seed))
	mac.Write([]byte(merchantID))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

func loadOrGenerateShops(dataDir string, count int, seed int64) []ShopSim {
	shopFile := filepath.Join(dataDir, "shop_behavior.jsonl")
	var shops []ShopSim
	rng := rand.New(rand.NewSource(seed + 100))

	ranges := make(map[string][2]int)
	if data, err := os.ReadFile(shopFile); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var sb ShopBehavior
			if err := json.Unmarshal([]byte(line), &sb); err == nil {
				ranges[sb.MerchantID] = [2]int{sb.MinAccept, sb.MaxAccept}
			}
		}
	}

	for i := 0; i < count; i++ {
		mID := fmt.Sprintf("merch_%04d", i+1)
		secret := merchantSecret(seed, mID)

		minA := 30
		maxA := 60
		if r, ok := ranges[mID]; ok {
			minA, maxA = r[0], r[1]
		} else {
			minA = 10 + rng.Intn(51)
			maxA = minA + 10 + rng.Intn(21)
			if maxA > 95 {
				maxA = 95
			}
		}

		shops = append(shops, ShopSim{
			ID:        mID,
			Secret:    secret,
			MinAccept: minA,
			MaxAccept: maxA,
		})
	}
	return shops
}

type ShopStatus string

const (
	ShopRunning ShopStatus = "RUNNING"
	ShopPaused  ShopStatus = "PAUSED"
	ShopStopped ShopStatus = "STOPPED"
)

// ShopHandle manages the lifecycle of an individual shop simulator.
type ShopHandle struct {
	sim      ShopSim
	idx      int
	status   atomic.Value // stores ShopStatus
	inFlight atomic.Int32
	ctx      context.Context
	cancel   context.CancelFunc
}

// LoadgenController orchestrates multi-shop simulators and live operational controls.
type LoadgenController struct {
	mu           sync.RWMutex
	handles      map[string]*ShopHandle
	handleOrder  []string
	pausedAll    atomic.Bool
	stoppedAll   atomic.Bool
	cfg          LoadgenConfig
	metrics      *Metrics
	client       *http.Client
	profiles     []CustomerProfile
	hotCustomers []CustomerProfile
	allShops     []ShopSim
	deadline     time.Time
	shopInterval time.Duration
	ctx          context.Context
	cancelAll    context.CancelFunc
	wg           sync.WaitGroup
	server       *http.Server
	runID        string       // makes order IDs unique across runs
	orderSeq     atomic.Int64 // shared, so a shop that is stopped and re-added never reuses an ID
}

// NewLoadgenController constructs a new controller instance.
func NewLoadgenController(
	ctx context.Context,
	cfg LoadgenConfig,
	metrics *Metrics,
	client *http.Client,
	profiles []CustomerProfile,
	hotCustomers []CustomerProfile,
	shops []ShopSim,
	deadline time.Time,
	shopInterval time.Duration,
) *LoadgenController {
	ctrlCtx, cancelAll := context.WithCancel(ctx)
	return &LoadgenController{
		handles:      make(map[string]*ShopHandle),
		cfg:          cfg,
		metrics:      metrics,
		client:       client,
		profiles:     profiles,
		hotCustomers: hotCustomers,
		allShops:     shops,
		deadline:     deadline,
		shopInterval: shopInterval,
		ctx:          ctrlCtx,
		cancelAll:    cancelAll,
		runID:        strconv.FormatInt(time.Now().UnixMilli(), 36),
	}
}

// Start launches all shop simulators and optional HTTP control server.
func (c *LoadgenController) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for i, s := range c.allShops {
		shopCtx, shopCancel := context.WithCancel(c.ctx)
		h := &ShopHandle{
			sim:    s,
			idx:    i,
			ctx:    shopCtx,
			cancel: shopCancel,
		}
		h.status.Store(ShopRunning)
		c.handles[s.ID] = h
		c.handleOrder = append(c.handleOrder, s.ID)

		c.wg.Add(1)
		go c.runShop(h)
	}

	if c.cfg.ControlAddr != "" {
		c.server = &http.Server{
			Addr:    c.cfg.ControlAddr,
			Handler: c.Routes(),
		}
		go func() {
			slog.Info("loadgen control server listening", "addr", c.server.Addr)
			if err := c.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Warn("loadgen control server error", "error", err)
			}
		}()
	}
}

// Wait blocks until all shops finish or the deadline is reached.
func (c *LoadgenController) Wait() {
	c.wg.Wait()
}

// Stop gracefully shuts down the controller and its control server.
func (c *LoadgenController) Stop() {
	c.StopAll()
	if c.server != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutdownCancel()
		_ = c.server.Shutdown(shutdownCtx)
	}
}

// PauseAll halts starting new journeys; in-flight ones finish.
func (c *LoadgenController) PauseAll() {
	c.pausedAll.Store(true)
	slog.Info("loadgen: paused all shops")
}

// ResumeAll allows paused shops to resume processing.
func (c *LoadgenController) ResumeAll() {
	c.pausedAll.Store(false)
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, h := range c.handles {
		h.status.Store(ShopRunning)
	}
	slog.Info("loadgen: resumed all shops")
}

// StopAll allows in-flight journeys to finish, then exits shop goroutines.
func (c *LoadgenController) StopAll() {
	c.stoppedAll.Store(true)
	slog.Info("loadgen: gracefully stopping all shops")
}

// KillAll immediately cancels all shop contexts, mid-journey.
func (c *LoadgenController) KillAll() {
	slog.Warn("loadgen: hard kill issued to all shops")
	c.cancelAll()
}

// PauseShop pauses a specific shop.
func (c *LoadgenController) PauseShop(id string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if h, ok := c.handles[id]; ok {
		h.status.Store(ShopPaused)
		slog.Info("loadgen: paused shop", "id", id)
	}
}

// ResumeShop resumes a specific shop.
func (c *LoadgenController) ResumeShop(id string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if h, ok := c.handles[id]; ok {
		h.status.Store(ShopRunning)
		slog.Info("loadgen: resumed shop", "id", id)
	}
}

// StopShop gracefully stops a specific shop.
func (c *LoadgenController) StopShop(id string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if h, ok := c.handles[id]; ok {
		h.status.Store(ShopStopped)
		slog.Info("loadgen: stopped shop", "id", id)
	}
}

// Scale dynamically resizes the active shop pool.
func (c *LoadgenController) Scale(target int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if target <= 0 {
		return
	}

	curr := len(c.handleOrder)
	if target == curr {
		return
	}

	slog.Info("loadgen: scaling active shops", "from", curr, "to", target)
	if target < curr {
		// Stop excess shops gracefully
		for i := target; i < curr; i++ {
			id := c.handleOrder[i]
			if h, ok := c.handles[id]; ok {
				h.status.Store(ShopStopped)
			}
		}
		c.handleOrder = c.handleOrder[:target]
		return
	}

	// Add more shops
	for i := curr; i < target; i++ {
		var sim ShopSim
		if i < len(c.allShops) {
			sim = c.allShops[i]
		} else {
			sim = ShopSim{
				ID:        fmt.Sprintf("merch_%04d", i+1),
				Secret:    merchantSecret(c.cfg.Seed, fmt.Sprintf("merch_%04d", i+1)),
				MinAccept: 30,
				MaxAccept: 60,
			}
		}

		shopCtx, shopCancel := context.WithCancel(c.ctx)
		h := &ShopHandle{
			sim:    sim,
			idx:    i,
			ctx:    shopCtx,
			cancel: shopCancel,
		}
		h.status.Store(ShopRunning)
		c.handles[sim.ID] = h
		c.handleOrder = append(c.handleOrder, sim.ID)

		c.wg.Add(1)
		go c.runShop(h)
	}
}

// Status returns count of running, paused, and stopped shops.
func (c *LoadgenController) Status() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()

	running := 0
	paused := 0
	stopped := 0
	for _, id := range c.handleOrder {
		h := c.handles[id]
		if h == nil {
			continue
		}
		st := h.status.Load().(ShopStatus)
		switch st {
		case ShopRunning:
			if c.pausedAll.Load() {
				paused++
			} else if c.stoppedAll.Load() {
				stopped++
			} else {
				running++
			}
		case ShopPaused:
			paused++
		case ShopStopped:
			stopped++
		}
	}
	return map[string]any{
		"running": running,
		"paused":  paused,
		"stopped": stopped,
		"total":   len(c.handleOrder),
	}
}

// Routes provides HTTP endpoints for external orchestration.
func (c *LoadgenController) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /control/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c.Status())
	})

	mux.HandleFunc("POST /control/pause", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			All   bool     `json:"all"`
			Shops []string `json:"shops"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.All || len(req.Shops) == 0 {
			c.PauseAll()
		} else {
			for _, id := range req.Shops {
				c.PauseShop(id)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "action": "pause"})
	})

	mux.HandleFunc("POST /control/resume", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			All   bool     `json:"all"`
			Shops []string `json:"shops"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.All || len(req.Shops) == 0 {
			c.ResumeAll()
		} else {
			for _, id := range req.Shops {
				c.ResumeShop(id)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "action": "resume"})
	})

	mux.HandleFunc("POST /control/stop", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			All   bool     `json:"all"`
			Shops []string `json:"shops"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.All || len(req.Shops) == 0 {
			c.StopAll()
		} else {
			for _, id := range req.Shops {
				c.StopShop(id)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "action": "stop"})
	})

	mux.HandleFunc("POST /control/kill", func(w http.ResponseWriter, r *http.Request) {
		c.KillAll()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "action": "kill"})
	})

	mux.HandleFunc("POST /control/scale", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Shops int `json:"shops"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Shops <= 0 {
			http.Error(w, "invalid shops count", http.StatusBadRequest)
			return
		}
		c.Scale(req.Shops)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "action": "scale", "target": req.Shops})
	})

	return mux
}

func (c *LoadgenController) runShop(h *ShopHandle) {
	defer c.wg.Done()
	rng := rand.New(rand.NewSource(c.cfg.Seed + int64(h.idx)*1000))
	ticker := time.NewTicker(c.shopInterval)
	defer ticker.Stop()

	// The tick interval can be longer than the whole run, so the deadline needs its own timer.
	start := time.Now()
	runLength := c.deadline.Sub(start)
	deadline := time.NewTimer(runLength)
	defer deadline.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-c.ctx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
			if time.Now().After(c.deadline) {
				return
			}

			// Check pause status
			if c.pausedAll.Load() || h.status.Load() == ShopPaused {
				continue
			}

			// Check stop status
			if c.stoppedAll.Load() || h.status.Load() == ShopStopped {
				return
			}

			progress := float64(time.Since(start)) / float64(max(1, runLength))
			if f := loadFactor(c.cfg.Scenario, progress); f < 1 && rng.Float64() >= f {
				continue
			}

			h.inFlight.Add(1)
			c.executeJourney(h.ctx, h.sim, c.orderSeq.Add(1), rng)
			h.inFlight.Add(-1)
		}
	}
}

func (c *LoadgenController) executeJourney(ctx context.Context, s ShopSim, orderSeq int64, rng *rand.Rand) {
	orderID := fmt.Sprintf("ord_%s_%s_%06d", c.runID, s.ID, orderSeq)

	// Pick customer: hot customer or normal customer
	var cust CustomerProfile
	if rng.Float64() < c.cfg.HotCustomerRate && len(c.hotCustomers) > 0 {
		cust = c.hotCustomers[rng.Intn(len(c.hotCustomers))]
	} else {
		cust = c.profiles[rng.Intn(len(c.profiles))]
	}

	amount := money.FromPaise(int64((5000 + rng.Intn(20000)) * 100))

	// Step 1: Initial Application
	appReq := map[string]any{
		"order_id": orderID,
		"amount":   amount,
		"mobile":   cust.Mobile,
		"pan":      cust.PAN,
		"consent": map[string]any{
			"given":        true,
			"purpose":      "credit_assessment",
			"text_version": "v1",
			"ts":           time.Now().UnixMilli(),
		},
		"merchant_signals": map[string]any{
			"merchant_rating":      4.2,
			"customer_orders_90d":  5,
			"customer_returns_90d": 0,
		},
	}

	// If new customer ratio triggers, do not send income initially to test NEEDS_MORE_INFO flow
	isNew := (rng.Float64() < c.cfg.NewRatio)
	if !isNew {
		appReq["income"] = map[string]any{
			"monthly_income":  cust.DeclaredIncome,
			"employment_type": cust.Employment,
			"date_of_birth":   cust.DateOfBirth,
		}
	}

	bodyBytes, _ := json.Marshal(appReq)
	start := time.Now()

	ts := fmt.Sprintf("%d", time.Now().UnixMilli())
	nonce := fmt.Sprintf("nonce_%s_%d", s.ID, time.Now().UnixNano())
	sig := signRequest(s.Secret, "POST", "/v1/applications", ts, nonce, bodyBytes)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.CheckoutURL+"/v1/applications", bytes.NewReader(bodyBytes))
	if err != nil {
		c.metrics.Errors.Add(1)
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Merchant-Id", s.ID)
	httpReq.Header.Set("X-Timestamp", ts)
	httpReq.Header.Set("X-Nonce", nonce)
	httpReq.Header.Set("X-Signature", sig)

	resp, err := c.client.Do(httpReq)
	c.metrics.OrdersSubmitted.Add(1)
	if err != nil {
		c.metrics.Errors.Add(1)
		return
	}
	c.metrics.RecordLatency(time.Since(start))

	respBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	var appResp map[string]any
	_ = json.Unmarshal(respBytes, &appResp)

	// Step 1b: If NEEDS_MORE_INFO, resubmit with income block
	if resp.StatusCode == http.StatusUnprocessableEntity {
		c.metrics.NeedsMoreInfo.Add(1)
		appReq["income"] = map[string]any{
			"monthly_income":  cust.DeclaredIncome,
			"employment_type": cust.Employment,
			"date_of_birth":   cust.DateOfBirth,
		}
		resubBytes, _ := json.Marshal(appReq)
		ts2 := fmt.Sprintf("%d", time.Now().UnixMilli())
		nonce2 := fmt.Sprintf("nonce_%s_%d_resub", s.ID, time.Now().UnixNano())
		sig2 := signRequest(s.Secret, "POST", "/v1/applications", ts2, nonce2, resubBytes)

		rReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.CheckoutURL+"/v1/applications", bytes.NewReader(resubBytes))
		rReq.Header.Set("Content-Type", "application/json")
		rReq.Header.Set("X-Merchant-Id", s.ID)
		rReq.Header.Set("X-Timestamp", ts2)
		rReq.Header.Set("X-Nonce", nonce2)
		rReq.Header.Set("X-Signature", sig2)

		rResp, rErr := c.client.Do(rReq)
		if rErr == nil {
			rBytes, _ := io.ReadAll(rResp.Body)
			rResp.Body.Close()
			_ = json.Unmarshal(rBytes, &appResp)
			resp.StatusCode = rResp.StatusCode
		}
	}

	// Check status
	status, _ := appResp["status"].(string)
	if status == scorecard.OutcomeApproved {
		c.metrics.Approvals.Add(1)
		offerID, _ := appResp["offer_id"].(string)

		// Step 2: Offer Acceptance
		// Draw acceptance threshold from shop's range
		targetP := s.MinAccept + rng.Intn(s.MaxAccept-s.MinAccept+1)
		roll := rng.Intn(100)
		if roll < targetP {
			c.metrics.AcceptedOffers.Add(1)

			acceptBody, _ := json.Marshal(map[string]any{
				"order_id":     orderID,
				"tenor_months": 3,
			})
			acceptPath := fmt.Sprintf("/v1/offers/%s/accept", offerID)
			acceptURL := c.cfg.CheckoutURL + acceptPath
			aReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, acceptURL, bytes.NewReader(acceptBody))
			aTS := fmt.Sprintf("%d", time.Now().UnixMilli())
			aNonce := fmt.Sprintf("nonce_%s_%d_acc", s.ID, time.Now().UnixNano())
			aSig := signRequest(s.Secret, http.MethodPost, acceptPath, aTS, aNonce, acceptBody)
			aReq.Header.Set("Content-Type", "application/json")
			aReq.Header.Set("X-Merchant-Id", s.ID)
			aReq.Header.Set("X-Timestamp", aTS)
			aReq.Header.Set("X-Nonce", aNonce)
			aReq.Header.Set("X-Signature", aSig)

			aResp, aErr := c.client.Do(aReq)
			if aErr == nil {
				defer aResp.Body.Close()
				if aResp.StatusCode == http.StatusCreated || aResp.StatusCode == http.StatusOK {
					c.metrics.LoansFunded.Add(1)
					var fResp map[string]any
					fBytes, _ := io.ReadAll(aResp.Body)
					_ = json.Unmarshal(fBytes, &fResp)
					loanIDFloat, _ := fResp["loan_id"].(float64)
					loanID := int64(loanIDFloat)

					// Step 3: Customer follow-up simulator actions
					if loanID > 0 {
						// Early repayment check
						if rng.Float64() < c.cfg.EarlyRepayRate {
							repayBody, _ := json.Marshal(map[string]any{"amount": amount})
							rpPath := fmt.Sprintf("/v1/loans/%d/repayments", loanID)
							rpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.CheckoutURL+rpPath, bytes.NewReader(repayBody))
							rpTS := fmt.Sprintf("%d", time.Now().UnixMilli())
							rpNonce := fmt.Sprintf("nonce_%s_%d_rep", s.ID, time.Now().UnixNano())
							rpReq.Header.Set("Content-Type", "application/json")
							rpReq.Header.Set("X-Merchant-Id", s.ID)
							rpReq.Header.Set("X-Timestamp", rpTS)
							rpReq.Header.Set("X-Nonce", rpNonce)
							rpReq.Header.Set("X-Signature", signRequest(s.Secret, http.MethodPost, rpPath, rpTS, rpNonce, repayBody))
							if rpResp, rpErr := c.client.Do(rpReq); rpErr == nil {
								rpResp.Body.Close()
								if rpResp.StatusCode < 300 {
									c.metrics.RepaymentsDone.Add(1)
								}
							}
						}

						// Return of goods check
						if rng.Float64() < c.cfg.ReturnRate {
							retBody, _ := json.Marshal(map[string]any{
								"return_id": fmt.Sprintf("ret_%s", orderID),
								"amount":    amount / 2, // partial return
							})
							retPath := fmt.Sprintf("/v1/loans/%d/returns", loanID)
							retURL := c.cfg.CheckoutURL + retPath
							rtReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, retURL, bytes.NewReader(retBody))
							rtTS := fmt.Sprintf("%d", time.Now().UnixMilli())
							rtNonce := fmt.Sprintf("nonce_%s_%d_ret", s.ID, time.Now().UnixNano())
							rtSig := signRequest(s.Secret, http.MethodPost, retPath, rtTS, rtNonce, retBody)
							rtReq.Header.Set("Content-Type", "application/json")
							rtReq.Header.Set("X-Merchant-Id", s.ID)
							rtReq.Header.Set("X-Timestamp", rtTS)
							rtReq.Header.Set("X-Nonce", rtNonce)
							rtReq.Header.Set("X-Signature", rtSig)
							if rtResp, rtErr := c.client.Do(rtReq); rtErr == nil {
								rtResp.Body.Close()
								if rtResp.StatusCode < 300 {
									c.metrics.ReturnsProcessed.Add(1)
								}
							}
						}
					}
				}
			}
		} else {
			c.metrics.Walkaways.Add(1)
		}
	} else if status == scorecard.OutcomeDeclined {
		c.metrics.Declines.Add(1)
	} else {
		// Rejected before a decision was made (rate limit, 5xx, maintenance mode, ...)
		c.metrics.Errors.Add(1)
	}

	// Fault Injection: Replay Nonce
	if rng.Float64() < c.cfg.DupRate {
		rReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.CheckoutURL+"/v1/applications", bytes.NewReader(bodyBytes))
		rReq.Header.Set("Content-Type", "application/json")
		rReq.Header.Set("X-Merchant-Id", s.ID)
		rReq.Header.Set("X-Timestamp", ts)
		rReq.Header.Set("X-Nonce", nonce) // Replayed nonce
		rReq.Header.Set("X-Signature", sig)
		if rResp, rErr := c.client.Do(rReq); rErr == nil {
			rResp.Body.Close()
			switch rResp.StatusCode {
			case http.StatusConflict, http.StatusUnauthorized, http.StatusForbidden:
				c.metrics.ReplayRejects.Add(1)
			}
		}
	}
}

// RunLoadTest executes the distributed multi-shop load test.
func RunLoadTest(ctx context.Context, cfg LoadgenConfig) (*Metrics, error) {
	metrics := &Metrics{}
	client := &http.Client{Timeout: 10 * time.Second}

	profiles := loadOrGenerateProfiles(cfg.DataDir, 5000, cfg.Seed)
	shops := loadOrGenerateShops(cfg.DataDir, cfg.Shops, cfg.Seed)

	slog.Info("starting load generator", "shops", len(shops), "profiles", len(profiles), "duration", cfg.Duration, "target_rate", cfg.Rate)

	// Identify hot customers for concurrent exposure testing
	hotCount := int(float64(len(profiles)) * cfg.HotCustomerRate)
	if hotCount < 1 {
		hotCount = 1
	}
	hotCustomers := profiles[:hotCount]

	deadline := time.Now().Add(cfg.Duration)

	// Rate limiting interval per shop
	ordersPerShopSec := float64(cfg.Rate) / float64(len(shops))
	if ordersPerShopSec <= 0 {
		ordersPerShopSec = 1
	}
	shopInterval := time.Duration(float64(time.Second) / ordersPerShopSec)
	if shopInterval < 10*time.Millisecond {
		shopInterval = 10 * time.Millisecond
	}
	controller := NewLoadgenController(ctx, cfg, metrics, client, profiles, hotCustomers, shops, deadline, shopInterval)
	controller.Start()
	defer controller.Stop()

	startTime := time.Now()
	doneProg := make(chan struct{})
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-doneProg:
				return
			case <-ticker.C:
				elapsed := time.Since(startTime).Round(time.Millisecond)
				submitted := metrics.OrdersSubmitted.Load()
				approved := metrics.Approvals.Load()
				accepted := metrics.AcceptedOffers.Load()
				funded := metrics.LoansFunded.Load()
				errs := metrics.Errors.Load()
				secs := elapsed.Seconds()
				rate := 0.0
				if secs > 0 {
					rate = float64(submitted) / secs
				}
				fmt.Printf("[loadgen] %s / %s | Orders: %d | Approved: %d | Accepted: %d | Funded: %d | Rate: %.1f req/s | Errors: %d\n",
					elapsed.Round(time.Second), cfg.Duration, submitted, approved, accepted, funded, rate, errs)
			}
		}
	}()

	controller.Wait()
	close(doneProg)
	return metrics, nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	var cfg LoadgenConfig
	flag.IntVar(&cfg.Shops, "shops", 100, "number of concurrent shop simulators")
	flag.DurationVar(&cfg.Duration, "duration", 10*time.Second, "duration of load test run")
	flag.IntVar(&cfg.Rate, "rate", 50, "target orders per second")
	flag.Float64Var(&cfg.NewRatio, "new-ratio", 0.3, "ratio of new customers (triggering NEEDS_MORE_INFO)")
	flag.Float64Var(&cfg.HotCustomerRate, "hot-customers", 0.02, "ratio of hot customer concurrent orders")
	flag.Float64Var(&cfg.DupRate, "dup-rate", 0.02, "fault injection: duplicate & replayed nonce rate")
	flag.Float64Var(&cfg.ReturnRate, "return-rate", 0.05, "ratio of goods returns")
	flag.Float64Var(&cfg.EarlyRepayRate, "early-repay", 0.20, "ratio of early repayments")
	flag.Int64Var(&cfg.Seed, "seed", 42, "random seed")
	flag.StringVar(&cfg.CheckoutURL, "checkout-url", "http://localhost:8081", "checkout-api URL")
	flag.StringVar(&cfg.LoanURL, "loan-url", "http://localhost:8085", "loan-service URL")
	flag.StringVar(&cfg.CollectorURL, "collector-url", "http://localhost:8086", "collector URL")
	flag.StringVar(&cfg.DataDir, "data-dir", "data", "directory for profiles and shop behavior")
	flag.StringVar(&cfg.TranscriptDir, "transcript-dir", "reports/transcripts", "directory for transcripts")
	flag.StringVar(&cfg.ControlAddr, "control-addr", "", "HTTP control address for ops-api controls (e.g. :8088)")
	flag.StringVar(&cfg.Scenario, "scenario", ScenarioConstant, "load profile: constant or increasing")
	flag.Parse()

	if cfg.Scenario != ScenarioConstant && cfg.Scenario != ScenarioIncreasing {
		fmt.Fprintf(os.Stderr, "Unknown scenario %q (use constant or increasing)\n", cfg.Scenario)
		os.Exit(2)
	}

	if env := os.Getenv("LOADGEN_PORT"); env != "" && cfg.ControlAddr == "" {
		cfg.ControlAddr = ":" + env
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	metrics, err := RunLoadTest(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Load test failed: %v\n", err)
		os.Exit(1)
	}

	p50, p95, p99 := metrics.Percentiles()

	fmt.Println("\n==========================================================================================")
	fmt.Println("                             DEFERRA LOAD TEST RESULTS                                   ")
	fmt.Println("==========================================================================================")
	fmt.Printf("Shops:              %d\n", cfg.Shops)
	fmt.Printf("Duration:           %v\n", cfg.Duration)
	fmt.Printf("Target Rate:        %d orders/sec\n", cfg.Rate)
	fmt.Printf("Total Orders:       %d\n", metrics.OrdersSubmitted.Load())
	fmt.Printf("NEEDS_MORE_INFO:    %d\n", metrics.NeedsMoreInfo.Load())
	fmt.Printf("Approved Offers:    %d\n", metrics.Approvals.Load())
	fmt.Printf("Declined Offers:    %d\n", metrics.Declines.Load())
	fmt.Printf("Offers Accepted:    %d\n", metrics.AcceptedOffers.Load())
	fmt.Printf("Offers Abandoned:   %d (walkaways)\n", metrics.Walkaways.Load())
	fmt.Printf("Loans Funded:       %d\n", metrics.LoansFunded.Load())
	fmt.Printf("Returns Processed:  %d\n", metrics.ReturnsProcessed.Load())
	fmt.Printf("Repayments Done:    %d\n", metrics.RepaymentsDone.Load())
	fmt.Printf("Replayed Nonce Rej: %d\n", metrics.ReplayRejects.Load())
	fmt.Printf("Errors / Timeouts:  %d\n", metrics.Errors.Load())
	fmt.Println("------------------------------------------------------------------------------------------")
	fmt.Printf("Latency (p50):      %v\n", p50)
	fmt.Printf("Latency (p95):      %v\n", p95)
	fmt.Printf("Latency (p99):      %v\n", p99)
	fmt.Println("==========================================================================================")
}
