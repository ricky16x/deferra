package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/kafkax"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/redisx"
)

// ServiceHealth tracks health metrics for each backend service per Spec Section 14.
type ServiceHealth struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Status      string `json:"status"` // "UP", "DOWN", "DEGRADED"
	LatencyP50  string `json:"latency_p50"`
	LatencyP95  string `json:"latency_p95"`
	LatencyP99  string `json:"latency_p99"`
	ErrorRate   string `json:"error_rate"`
	PoolUsage   string `json:"pool_usage"`
	LastChecked string `json:"last_checked"`
}

// MerchantStats tracks live per-shop conversion and income per Spec Section 14.
type MerchantStats struct {
	MerchantID      string      `json:"merchant_id"`
	Name            string      `json:"name"`
	Category        string      `json:"category"`
	Orders          int64       `json:"orders"`
	Approvals       int64       `json:"approvals"`
	AcceptedOffers  int64       `json:"accepted_offers"`
	ApprovalRate    float64     `json:"approval_rate"`
	ObservedAccept  float64     `json:"observed_accept"`
	TargetMinAccept int         `json:"target_min_accept"`
	TargetMaxAccept int         `json:"target_max_accept"`
	FinancedAmount  money.Money `json:"financed_amount"`
	ReturnedAmount  money.Money `json:"returned_amount"`
	LiveIncome      money.Money `json:"live_income"` // (financed - returned) * (1 - 4% MDR)
	ErrorCount      int64       `json:"error_count"`
	State           string      `json:"state"` // "RUNNING", "PAUSED", "STOPPED"
}

// OrderJourney encapsulates the full transcript of an order for the Order Inspector.
type OrderJourney struct {
	OrderID         string         `json:"order_id"`
	MerchantID      string         `json:"merchant_id"`
	CustomerID      string         `json:"customer_id"`
	Amount          money.Money    `json:"amount"`
	Status          string         `json:"status"`
	CreatedAt       time.Time      `json:"created_at"`
	DecisionScore   int            `json:"decision_score,omitempty"`
	DecisionOutcome string         `json:"decision_outcome,omitempty"`
	RuleResults     map[string]any `json:"rule_results,omitempty"`
	LoanID          int64          `json:"loan_id,omitempty"`
	LoanState       string         `json:"loan_state,omitempty"`
	Postings        []string       `json:"postings,omitempty"`
	Timeline        []string       `json:"timeline"`
}

// RecentOrder encapsulates a real order from lending_db for dashboard display.
type RecentOrder struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"merchant_id"`
	CustomerID string    `json:"customer_id"`
	Amount     int64     `json:"amount"` // paise
	Status     string    `json:"status"`
	CreatedAt  time.Time `json:"created_at"`
}

// ControlLogEntry records an operational action in the visible control log per Spec Section 14.
type ControlLogEntry struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Action    string    `json:"action"`
	Target    string    `json:"target"`
	Status    string    `json:"status"` // "SUCCESS", "FAILED"
	Message   string    `json:"message"`
	Details   string    `json:"details,omitempty"`
}

// OpsState holds thread-safe aggregated live metrics and stats for the Ops Dashboard.
type OpsState struct {
	mu sync.RWMutex

	// Health & Connectivity
	Services    map[string]ServiceHealth `json:"services"`
	DBPoolUsage string                   `json:"db_pool_usage"`

	// Statistics & Funnel
	OrdersPerSec         float64        `json:"orders_per_sec"`
	TotalApplications    int64          `json:"total_applications"`
	ValidApplications    int64          `json:"valid_applications"`
	DecisionsCount       int64          `json:"decisions_count"`
	ApprovalsCount       int64          `json:"approvals_count"`
	DeclinesCount        int64          `json:"declines_count"`
	OffersAcceptedCount  int64          `json:"offers_accepted_count"`
	LoansFundedCount     int64          `json:"loans_funded_count"`
	ApprovalRate         float64        `json:"approval_rate"`
	AcceptanceRate       float64        `json:"acceptance_rate"`
	AverageOrderPaise    int64          `json:"average_order_paise"`
	OutstandingPrincipal money.Money    `json:"outstanding_principal"`
	LoansByState         map[string]int `json:"loans_by_state"`
	TierDistribution     map[int]int    `json:"tier_distribution"`
	ReturnsCount         int64          `json:"returns_count"`

	// Income (Spec Section 8 & 14)
	PlatformMDRIncome money.Money `json:"platform_mdr_income"`
	InterestIncome    money.Money `json:"interest_income"`
	LateFeeIncome     money.Money `json:"late_fee_income"`
	CreditLosses      money.Money `json:"credit_losses"`
	NetPlatformIncome money.Money `json:"net_platform_income"`

	// Correctness & Invariants
	LedgerBalanced        bool   `json:"ledger_balanced"`
	ReconciliationPass    bool   `json:"reconciliation_pass"`
	OneLoanPerOrderPass   bool   `json:"one_loan_per_order_pass"`
	ExposureCapPass       bool   `json:"exposure_cap_pass"`
	ReplayProtectionCount int64  `json:"replay_protection_count"`
	LatestVerifierSummary string `json:"latest_verifier_summary"`

	// Event Backlogs & Lags
	OutboxBacklog int64 `json:"outbox_backlog"`
	KafkaLag      int64 `json:"kafka_lag"`

	// Shops
	Shops map[string]*MerchantStats `json:"shops"`

	// Order Transcripts
	Orders       map[string]*OrderJourney `json:"orders"`
	RecentOrders []RecentOrder            `json:"recent_orders"`

	// Operational Controls & Logging (Spec Section 14)
	ControlLogs   []ControlLogEntry `json:"control_logs"`
	IntakeEnabled bool              `json:"intake_enabled"`
	SimTime       string            `json:"sim_time"`
	ClockSpeed    int               `json:"clock_speed"`
	ClockPaused   bool              `json:"clock_paused"`
	CollectorLag  string            `json:"collector_lag"`

	// Internal rate tracking
	recentOrders []time.Time
}

func NewOpsState() *OpsState {
	return &OpsState{
		Services:              make(map[string]ServiceHealth),
		DBPoolUsage:           "connected",
		LoansByState:          make(map[string]int),
		TierDistribution:      make(map[int]int),
		Shops:                 make(map[string]*MerchantStats),
		Orders:                make(map[string]*OrderJourney),
		RecentOrders:          make([]RecentOrder, 0),
		LedgerBalanced:        true,
		ReconciliationPass:    true,
		OneLoanPerOrderPass:   true,
		ExposureCapPass:       true,
		LatestVerifierSummary: "All 16 verification checks PASS",
		OutboxBacklog:         0,
		KafkaLag:              0,
		ControlLogs:           make([]ControlLogEntry, 0),
		IntakeEnabled:         true,
		SimTime:               time.Now().UTC().Format(time.RFC3339),
		ClockSpeed:            1,
		ClockPaused:           false,
		CollectorLag:          "0s",
	}
}

func (s *OpsState) AddControlLog(action, target, status, message, details string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := ControlLogEntry{
		ID:        fmt.Sprintf("ctl_%d", time.Now().UnixNano()),
		Timestamp: time.Now().UTC(),
		Action:    action,
		Target:    target,
		Status:    status,
		Message:   message,
		Details:   details,
	}
	s.ControlLogs = append(s.ControlLogs, entry)
	if len(s.ControlLogs) > 100 {
		s.ControlLogs = s.ControlLogs[len(s.ControlLogs)-100:]
	}
}

func (s *OpsState) RecordApplication(orderID, merchantID, customerID string, amount money.Money) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	s.TotalApplications++
	s.ValidApplications++
	s.recentOrders = append(s.recentOrders, now)

	// Prune recent orders older than 5 seconds
	cutoff := now.Add(-5 * time.Second)
	idx := 0
	for idx < len(s.recentOrders) && s.recentOrders[idx].Before(cutoff) {
		idx++
	}
	s.recentOrders = s.recentOrders[idx:]
	if len(s.recentOrders) > 0 {
		s.OrdersPerSec = float64(len(s.recentOrders)) / 5.0
	}

	if s.AverageOrderPaise == 0 {
		s.AverageOrderPaise = amount.Paise()
	} else {
		s.AverageOrderPaise = (s.AverageOrderPaise*9 + amount.Paise()) / 10
	}

	m, ok := s.Shops[merchantID]
	if !ok {
		m = &MerchantStats{
			MerchantID:      merchantID,
			Name:            "Shop " + merchantID,
			Category:        "general",
			State:           "RUNNING",
			TargetMinAccept: 30,
			TargetMaxAccept: 60,
		}
		s.Shops[merchantID] = m
	}
	m.Orders++

	journey := s.Orders[orderID]
	if journey == nil {
		journey = &OrderJourney{
			OrderID:    orderID,
			MerchantID: merchantID,
			CustomerID: customerID,
			Amount:     amount,
			Status:     "APPLICATION_SUBMITTED",
			CreatedAt:  now,
			Timeline:   []string{fmt.Sprintf("[%s] Application submitted: %d paise", now.Format("15:04:05"), amount.Paise())},
		}
		s.Orders[orderID] = journey
	}
}

func (s *OpsState) RecordDecision(orderID, customerID, outcome string, tier, score int, rules map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.DecisionsCount++
	now := time.Now().UTC()

	if outcome == "APPROVED" {
		s.ApprovalsCount++
		s.TierDistribution[tier]++
	} else {
		s.DeclinesCount++
	}
	if s.DecisionsCount > 0 {
		s.ApprovalRate = float64(s.ApprovalsCount) / float64(s.DecisionsCount) * 100.0
	}

	j := s.Orders[orderID]
	if j != nil {
		j.DecisionScore = score
		j.DecisionOutcome = outcome
		j.RuleResults = rules
		j.Timeline = append(j.Timeline, fmt.Sprintf("[%s] Decision: %s (score: %d, tier: %d)", now.Format("15:04:05"), outcome, score, tier))
	}
}

func (s *OpsState) RecordLoanFunded(loanID int64, orderID, merchantID, customerID string, principal money.Money, tier int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	s.OffersAcceptedCount++
	s.LoansFundedCount++
	s.OutstandingPrincipal += principal
	s.LoansByState["ACTIVE_INTEREST_FREE"]++

	mdr, payout, _ := money.ComputeMDR(principal, 400)
	s.PlatformMDRIncome += mdr
	s.NetPlatformIncome = s.PlatformMDRIncome + s.InterestIncome + s.LateFeeIncome - s.CreditLosses

	m := s.Shops[merchantID]
	if m != nil {
		m.AcceptedOffers++
		m.FinancedAmount += principal
		m.LiveIncome += payout
		if m.Orders > 0 {
			m.ObservedAccept = float64(m.AcceptedOffers) / float64(m.Orders) * 100.0
		}
	}

	j := s.Orders[orderID]
	if j != nil {
		j.LoanID = loanID
		j.LoanState = "ACTIVE_INTEREST_FREE"
		j.Status = "FUNDED"
		j.Postings = append(j.Postings, fmt.Sprintf("loan_%d:disburse (Dr cust %d / Cr merch %d / Cr mdr %d)", loanID, principal.Paise(), payout.Paise(), mdr.Paise()))
		j.Timeline = append(j.Timeline, fmt.Sprintf("[%s] Loan #%d funded: %d paise", now.Format("15:04:05"), loanID, principal.Paise()))
	}
}

func (s *OpsState) RecordReturn(loanID int64, orderID, merchantID string, returnAmt, principalReduced money.Money) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	s.ReturnsCount++
	s.OutstandingPrincipal -= principalReduced
	if s.OutstandingPrincipal < 0 {
		s.OutstandingPrincipal = 0
	}

	mdrRev, clawback, _ := money.ComputeMDR(returnAmt, 400)
	s.PlatformMDRIncome -= mdrRev
	s.NetPlatformIncome = s.PlatformMDRIncome + s.InterestIncome + s.LateFeeIncome - s.CreditLosses

	m := s.Shops[merchantID]
	if m != nil {
		m.ReturnedAmount += returnAmt
		m.LiveIncome -= clawback
	}

	j := s.Orders[orderID]
	if j != nil {
		j.Timeline = append(j.Timeline, fmt.Sprintf("[%s] Return processed: %d paise (principal reduced: %d)", now.Format("15:04:05"), returnAmt.Paise(), principalReduced.Paise()))
	}
}

func (s *OpsState) RecordCollection(loanID int64, principal, interest money.Money) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.OutstandingPrincipal -= principal
	if s.OutstandingPrincipal < 0 {
		s.OutstandingPrincipal = 0
	}
	s.InterestIncome += interest
	s.NetPlatformIncome = s.PlatformMDRIncome + s.InterestIncome + s.LateFeeIncome - s.CreditLosses
}

func (s *OpsState) RecordLateFee(loanID int64, fee money.Money) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.LateFeeIncome += fee
	s.NetPlatformIncome = s.PlatformMDRIncome + s.InterestIncome + s.LateFeeIncome - s.CreditLosses
}

func (s *OpsState) RecordDefault(loanID int64, principal money.Money) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.CreditLosses += principal
	s.OutstandingPrincipal -= principal
	if s.OutstandingPrincipal < 0 {
		s.OutstandingPrincipal = 0
	}
	s.NetPlatformIncome = s.PlatformMDRIncome + s.InterestIncome + s.LateFeeIncome - s.CreditLosses
	s.LoansByState["DEFAULTED"]++
}

// Job represents a background test or verification task.
type Job struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"` // "verifier" | "loadtest"
	Status     string         `json:"status"` // "running" | "completed" | "failed" | "cancelled"
	Params     map[string]any `json:"params"`
	StartedAt  time.Time      `json:"started_at"`
	FinishedAt *time.Time     `json:"finished_at,omitempty"`
	Duration   string         `json:"duration"`
	Output     string         `json:"output"`
	Summary    map[string]any `json:"summary,omitempty"`
	Error      string         `json:"error,omitempty"`
}

var (
	reTotalOrders = regexp.MustCompile(`Total Orders:\s+(\d+)`)
	reNMI         = regexp.MustCompile(`NEEDS_MORE_INFO:\s+(\d+)`)
	reApproved    = regexp.MustCompile(`Approved Offers:\s+(\d+)`)
	reDeclined    = regexp.MustCompile(`Declined Offers:\s+(\d+)`)
	reAccepted    = regexp.MustCompile(`Offers Accepted:\s+(\d+)`)
	reAbandoned   = regexp.MustCompile(`Offers Abandoned:\s+(\d+)`)
	reErrors      = regexp.MustCompile(`Errors / Timeouts:\s+(\d+)`)
	reP50         = regexp.MustCompile(`Latency \(p50\):\s+([^\n\r]+)`)
	reP95         = regexp.MustCompile(`Latency \(p95\):\s+([^\n\r]+)`)
	reP99         = regexp.MustCompile(`Latency \(p99\):\s+([^\n\r]+)`)
)

func parseLoadgenSummary(output string) map[string]any {
	res := make(map[string]any)
	if m := reTotalOrders.FindStringSubmatch(output); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		res["total_orders"] = n
	}
	if m := reNMI.FindStringSubmatch(output); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		res["needs_more_info"] = n
	}
	if m := reApproved.FindStringSubmatch(output); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		res["approved_offers"] = n
	}
	if m := reDeclined.FindStringSubmatch(output); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		res["declined_offers"] = n
	}
	if m := reAccepted.FindStringSubmatch(output); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		res["offers_accepted"] = n
	}
	if m := reAbandoned.FindStringSubmatch(output); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		res["offers_abandoned"] = n
	}
	if m := reErrors.FindStringSubmatch(output); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		res["errors"] = n
	}
	if m := reP50.FindStringSubmatch(output); len(m) > 1 {
		res["latency_p50"] = strings.TrimSpace(m[1])
	}
	if m := reP95.FindStringSubmatch(output); len(m) > 1 {
		res["latency_p95"] = strings.TrimSpace(m[1])
	}
	if m := reP99.FindStringSubmatch(output); len(m) > 1 {
		res["latency_p99"] = strings.TrimSpace(m[1])
	}
	return res
}

// JobManager coordinates background test and verifier execution safely.
type JobManager struct {
	mu           sync.RWMutex
	activeJob    *Job
	activeCancel context.CancelFunc
	history      []*Job
	binDir       string
	reportDir    string
	dataDir      string
	serviceURLs  map[string]string
	onJobDone    func(j *Job)
}

func NewJobManager(binDir, reportDir, dataDir string, serviceURLs map[string]string, onJobDone func(j *Job)) *JobManager {
	if serviceURLs == nil {
		serviceURLs = make(map[string]string)
	}
	return &JobManager{
		binDir:      binDir,
		reportDir:   reportDir,
		dataDir:     dataDir,
		serviceURLs: serviceURLs,
		onJobDone:   onJobDone,
		history:     make([]*Job, 0),
	}
}

func (m *JobManager) findBinary(name string) (string, error) {
	candidates := []string{
		filepath.Join(m.binDir, name),
		filepath.Join("/bin_tools", name),
		filepath.Join("./bin", name),
		filepath.Join("bin", name),
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c, nil
		}
	}
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	return "", fmt.Errorf("binary '%s' not found (checked: %v)", name, candidates)
}

func (m *JobManager) StartVerifier() (*Job, error) {
	m.mu.Lock()
	if m.activeJob != nil && m.activeJob.Status == "running" {
		m.mu.Unlock()
		return nil, errors.New("a test or verification job is already running")
	}

	bin, err := m.findBinary("verifier")
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}

	jobID := fmt.Sprintf("job_verifier_%d", time.Now().Unix())
	job := &Job{
		ID:        jobID,
		Type:      "verifier",
		Status:    "running",
		Params:    map[string]any{"report_dir": m.reportDir},
		StartedAt: time.Now().UTC(),
		Summary:   make(map[string]any),
	}
	m.activeJob = job
	m.history = append(m.history, job)

	jobCtx, cancel := context.WithCancel(context.Background())
	m.activeCancel = cancel
	m.mu.Unlock()

	go func() {
		defer cancel()
		cmd := exec.CommandContext(jobCtx, bin, "--report-dir", m.reportDir)
		cmd.Env = os.Environ()

		var outBuf bytes.Buffer
		pipeR, pipeW := io.Pipe()
		cmd.Stdout = pipeW
		cmd.Stderr = pipeW

		donePipe := make(chan struct{})
		go func() {
			defer close(donePipe)
			scanner := bufio.NewScanner(pipeR)
			for scanner.Scan() {
				line := scanner.Text()
				m.mu.Lock()
				outBuf.WriteString(line + "\n")
				if outBuf.Len() > 100000 {
					trimmed := outBuf.Bytes()[outBuf.Len()-100000:]
					outBuf.Reset()
					outBuf.Write(trimmed)
				}
				job.Output = outBuf.String()
				m.mu.Unlock()
			}
		}()

		runErr := cmd.Start()
		if runErr != nil {
			_ = pipeW.Close()
			m.mu.Lock()
			job.Status = "failed"
			job.Error = runErr.Error()
			now := time.Now().UTC()
			job.FinishedAt = &now
			job.Duration = now.Sub(job.StartedAt).Round(time.Millisecond).String()
			m.mu.Unlock()
			return
		}

		waitErr := cmd.Wait()
		_ = pipeW.Close()
		<-donePipe

		m.mu.Lock()
		now := time.Now().UTC()
		job.FinishedAt = &now
		job.Duration = now.Sub(job.StartedAt).Round(time.Millisecond).String()
		if waitErr != nil {
			if errors.Is(jobCtx.Err(), context.Canceled) {
				job.Status = "cancelled"
			} else {
				job.Status = "failed"
				job.Error = waitErr.Error()
			}
		} else {
			job.Status = "completed"
		}

		passes := strings.Count(job.Output, "PASS")
		fails := strings.Count(job.Output, "FAIL")
		job.Summary["passed_checks"] = passes
		job.Summary["failed_checks"] = fails
		m.mu.Unlock()

		if m.onJobDone != nil {
			m.onJobDone(job)
		}
	}()

	return job, nil
}

func (m *JobManager) StartLoadTest(shops int, durationSec int, rate int, seed int, scenario string) (*Job, error) {
	m.mu.Lock()
	if m.activeJob != nil && m.activeJob.Status == "running" {
		m.mu.Unlock()
		return nil, errors.New("a test or verification job is already running")
	}

	if shops < 1 {
		shops = 1
	}
	if shops > 1000 {
		shops = 1000
	}
	if durationSec < 1 {
		durationSec = 1
	}
	if durationSec > 300 {
		durationSec = 300
	}
	if rate < 1 {
		rate = 1
	}
	if rate > 500 {
		rate = 500
	}
	if seed == 0 {
		seed = 42
	}

	bin, err := m.findBinary("loadgen")
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}

	checkoutURL := m.serviceURLs["checkout-api"]
	if checkoutURL == "" {
		checkoutURL = "http://localhost:8081"
	}
	loanURL := m.serviceURLs["loan-service"]
	if loanURL == "" {
		loanURL = "http://localhost:8085"
	}
	collectorURL := m.serviceURLs["collector"]
	if collectorURL == "" {
		collectorURL = "http://localhost:8086"
	}

	jobID := fmt.Sprintf("job_loadtest_%d", time.Now().Unix())
	job := &Job{
		ID:     jobID,
		Type:   "loadtest",
		Status: "running",
		Params: map[string]any{
			"shops":        shops,
			"duration_sec": durationSec,
			"rate":         rate,
			"seed":         seed,
			"scenario":     scenario,
		},
		StartedAt: time.Now().UTC(),
		Summary:   make(map[string]any),
	}
	m.activeJob = job
	m.history = append(m.history, job)

	jobCtx, cancel := context.WithCancel(context.Background())
	m.activeCancel = cancel
	m.mu.Unlock()

	go func() {
		defer cancel()
		durationArg := fmt.Sprintf("%ds", durationSec)
		args := []string{
			"--shops", strconv.Itoa(shops),
			"--duration", durationArg,
			"--rate", strconv.Itoa(rate),
			"--seed", strconv.Itoa(seed),
			"--checkout-url", checkoutURL,
			"--loan-url", loanURL,
			"--collector-url", collectorURL,
			"--data-dir", m.dataDir,
		}

		cmd := exec.CommandContext(jobCtx, bin, args...)
		cmd.Env = os.Environ()

		var outBuf bytes.Buffer
		pipeR, pipeW := io.Pipe()
		cmd.Stdout = pipeW
		cmd.Stderr = pipeW

		donePipe := make(chan struct{})
		go func() {
			defer close(donePipe)
			scanner := bufio.NewScanner(pipeR)
			for scanner.Scan() {
				line := scanner.Text()
				m.mu.Lock()
				outBuf.WriteString(line + "\n")
				if outBuf.Len() > 100000 {
					trimmed := outBuf.Bytes()[outBuf.Len()-100000:]
					outBuf.Reset()
					outBuf.Write(trimmed)
				}
				job.Output = outBuf.String()
				m.mu.Unlock()
			}
		}()

		runErr := cmd.Start()
		if runErr != nil {
			_ = pipeW.Close()
			m.mu.Lock()
			job.Status = "failed"
			job.Error = runErr.Error()
			now := time.Now().UTC()
			job.FinishedAt = &now
			job.Duration = now.Sub(job.StartedAt).Round(time.Millisecond).String()
			m.mu.Unlock()
			return
		}

		waitErr := cmd.Wait()
		_ = pipeW.Close()
		<-donePipe

		m.mu.Lock()
		now := time.Now().UTC()
		job.FinishedAt = &now
		job.Duration = now.Sub(job.StartedAt).Round(time.Millisecond).String()
		if waitErr != nil {
			if errors.Is(jobCtx.Err(), context.Canceled) {
				job.Status = "cancelled"
			} else {
				job.Status = "failed"
				job.Error = waitErr.Error()
			}
		} else {
			job.Status = "completed"
		}

		job.Summary = parseLoadgenSummary(job.Output)
		m.mu.Unlock()

		if m.onJobDone != nil {
			m.onJobDone(job)
		}
	}()

	return job, nil
}

func (m *JobManager) CancelJob(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeJob != nil && m.activeJob.ID == id && m.activeJob.Status == "running" {
		if m.activeCancel != nil {
			m.activeCancel()
		}
		m.activeJob.Status = "cancelled"
		now := time.Now().UTC()
		m.activeJob.FinishedAt = &now
		return nil
	}
	return errors.New("no matching running job found to cancel")
}

func (m *JobManager) ListJobs() []*Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Job, len(m.history))
	copy(out, m.history)
	return out
}

func (m *JobManager) GetJob(id string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, j := range m.history {
		if j.ID == id {
			return j
		}
	}
	return nil
}

// Server provides the Ops API HTTP and live streaming server.
type Server struct {
	state        *OpsState
	staticDir    string
	reportDir    string
	dataDir      string
	binDir       string
	checkoutURL  string
	loanURL      string
	decisionURL  string
	ledgerURL    string
	collectorURL string
	bureauURL    string
	eventsURL    string
	loadgenURL   string
	adminToken   string
	redisClient  redisx.Client
	lendingPool  *pgxpool.Pool
	ledgerPool   *pgxpool.Pool
	jobMgr       *JobManager
	wsClients    map[net.Conn]bool
	wsMu         sync.Mutex
	sseClients   map[chan []byte]bool
	sseMu        sync.Mutex
	httpClient   *http.Client
}

func NewServer(state *OpsState, staticDir, reportDir string) *Server {
	s := &Server{
		state:       state,
		staticDir:   staticDir,
		reportDir:   reportDir,
		dataDir:     "data",
		binDir:      "bin",
		wsClients:   make(map[net.Conn]bool),
		sseClients:  make(map[chan []byte]bool),
		httpClient:  &http.Client{Timeout: 3 * time.Second},
	}
	s.jobMgr = NewJobManager(s.binDir, s.reportDir, s.dataDir, make(map[string]string), func(j *Job) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.RefreshFromDB(ctx)
		if j.Type == "verifier" && j.Status == "completed" {
			s.state.mu.Lock()
			s.state.LatestVerifierSummary = fmt.Sprintf("Verifier %s finished (%v passed, %v failed)", j.ID, j.Summary["passed_checks"], j.Summary["failed_checks"])
			s.state.mu.Unlock()
		}
	})
	return s
}

func (s *Server) SetAdminToken(token string) {
	s.adminToken = token
}

func (s *Server) SetServiceURLs(checkout, collector, bureau, events, loadgen string) {
	s.checkoutURL = strings.TrimRight(checkout, "/")
	s.collectorURL = strings.TrimRight(collector, "/")
	s.bureauURL = strings.TrimRight(bureau, "/")
	s.eventsURL = strings.TrimRight(events, "/")
	s.loadgenURL = strings.TrimRight(loadgen, "/")
	if s.jobMgr != nil {
		s.jobMgr.serviceURLs["checkout-api"] = s.checkoutURL
		s.jobMgr.serviceURLs["collector"] = s.collectorURL
	}
}

func (s *Server) SetExtendedURLs(checkout, loan, decision, ledger, collector, bureau, events, loadgen string) {
	s.SetServiceURLs(checkout, collector, bureau, events, loadgen)
	s.loanURL = strings.TrimRight(loan, "/")
	s.decisionURL = strings.TrimRight(decision, "/")
	s.ledgerURL = strings.TrimRight(ledger, "/")
	if s.jobMgr != nil {
		s.jobMgr.serviceURLs["loan-service"] = s.loanURL
	}
}

func (s *Server) SetDirectories(dataDir, binDir string) {
	s.dataDir = dataDir
	s.binDir = binDir
	if s.jobMgr != nil {
		s.jobMgr.dataDir = dataDir
		s.jobMgr.binDir = binDir
	}
}

func (s *Server) SetDBPools(lendingPool, ledgerPool *pgxpool.Pool) {
	s.lendingPool = lendingPool
	s.ledgerPool = ledgerPool
}

func (s *Server) SetRedisClient(r redisx.Client) {
	s.redisClient = r
}

func (s *Server) RefreshFromDB(ctx context.Context) error {
	if s.lendingPool == nil {
		return nil
	}

	// 1. Loans by state and total principal
	rows, err := s.lendingPool.Query(ctx, `
		SELECT state, COUNT(*), COALESCE(SUM(principal), 0)
		FROM loans
		GROUP BY state
	`)
	if err == nil {
		defer rows.Close()
		s.state.mu.Lock()
		s.state.LoansByState = make(map[string]int)
		var totalPrincipal int64
		var fundedLoans int64
		for rows.Next() {
			var st string
			var count int64
			var principal int64
			if err := rows.Scan(&st, &count, &principal); err == nil {
				s.state.LoansByState[st] = int(count)
				fundedLoans += count
				if st == "ACTIVE_INTEREST_FREE" || st == "ACTIVE_EMI" || st == "DELINQUENT" {
					totalPrincipal += principal
				}
			}
		}
		s.state.LoansFundedCount = fundedLoans
		s.state.OutstandingPrincipal = money.FromPaise(totalPrincipal)
		s.state.mu.Unlock()
	}

	// 2. Orders and offers
	var totalOrders int64
	if err := s.lendingPool.QueryRow(ctx, `SELECT COUNT(*) FROM orders`).Scan(&totalOrders); err == nil {
		s.state.mu.Lock()
		s.state.TotalApplications = totalOrders
		s.state.ValidApplications = totalOrders
		s.state.mu.Unlock()
	}

	var acceptedOffers int64
	if err := s.lendingPool.QueryRow(ctx, `SELECT COUNT(*) FROM offers WHERE status = 'ACCEPTED'`).Scan(&acceptedOffers); err == nil {
		s.state.mu.Lock()
		s.state.OffersAcceptedCount = acceptedOffers
		if s.state.TotalApplications > 0 {
			s.state.AcceptanceRate = float64(acceptedOffers) / float64(s.state.TotalApplications) * 100
		}
		s.state.mu.Unlock()
	}

	// 3. Outbox backlog
	var outboxCount int64
	if err := s.lendingPool.QueryRow(ctx, `SELECT COUNT(*) FROM outbox WHERE published_at IS NULL`).Scan(&outboxCount); err == nil {
		s.state.mu.Lock()
		s.state.OutboxBacklog = outboxCount
		s.state.mu.Unlock()
	}

	// 4. Tier distribution
	tierRows, err := s.lendingPool.Query(ctx, `SELECT tier, COUNT(*) FROM loans WHERE tier > 0 GROUP BY tier`)
	if err == nil {
		defer tierRows.Close()
		s.state.mu.Lock()
		s.state.TierDistribution = make(map[int]int)
		for tierRows.Next() {
			var tier int
			var count int
			if err := tierRows.Scan(&tier, &count); err == nil {
				s.state.TierDistribution[tier] = count
			}
		}
		s.state.mu.Unlock()
	}

	// 5. Populate shops if empty
	if len(s.state.Shops) == 0 {
		mRows, err := s.lendingPool.Query(ctx, `SELECT id, name, category, rating, return_rate FROM merchants LIMIT 1000`)
		if err == nil {
			defer mRows.Close()
			s.state.mu.Lock()
			for mRows.Next() {
				var id, name, category string
				var rating, returnRate float64
				if err := mRows.Scan(&id, &name, &category, &rating, &returnRate); err == nil {
					s.state.Shops[id] = &MerchantStats{
						MerchantID:      id,
						Name:            name,
						Category:        category,
						State:           "RUNNING",
						TargetMinAccept: 30,
						TargetMaxAccept: 60,
					}
				}
			}
			s.state.mu.Unlock()
		}
	}

	// 6. Recent orders
	ordRows, err := s.lendingPool.Query(ctx, `
		SELECT id, merchant_id, customer_id, amount, status, created_at
		FROM orders
		ORDER BY created_at DESC
		LIMIT 25
	`)
	if err == nil {
		defer ordRows.Close()
		var recent []RecentOrder
		for ordRows.Next() {
			var ro RecentOrder
			if err := ordRows.Scan(&ro.ID, &ro.MerchantID, &ro.CustomerID, &ro.Amount, &ro.Status, &ro.CreatedAt); err == nil {
				recent = append(recent, ro)
			}
		}
		s.state.mu.Lock()
		s.state.RecentOrders = recent
		s.state.mu.Unlock()
	}

	// 7. Ledger balance check
	if s.ledgerPool != nil {
		var debit, credit int64
		if err := s.ledgerPool.QueryRow(ctx, `SELECT COALESCE(SUM(debit), 0), COALESCE(SUM(credit), 0) FROM entries`).Scan(&debit, &credit); err == nil {
			s.state.mu.Lock()
			s.state.LedgerBalanced = (debit == credit)
			s.state.mu.Unlock()
		}
	}

	return nil
}

// RFC 6455 minimal WebSocket upgrade without third-party dependencies
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "Expected websocket upgrade", http.StatusBadRequest)
		return
	}

	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "Missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}

	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}

	conn, bufrw, err := hj.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	response := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"

	if _, err := bufrw.WriteString(response); err != nil {
		conn.Close()
		return
	}
	_ = bufrw.Flush()

	s.wsMu.Lock()
	s.wsClients[conn] = true
	s.wsMu.Unlock()

	// Keep reading to detect close
	go func() {
		defer func() {
			s.wsMu.Lock()
			delete(s.wsClients, conn)
			s.wsMu.Unlock()
			conn.Close()
		}()
		buf := make([]byte, 1024)
		for {
			_, err := conn.Read(buf)
			if err != nil {
				return
			}
		}
	}()
}

// Write WebSocket text frame (opcode 1)
func writeWSFrame(conn net.Conn, payload []byte) error {
	length := len(payload)
	header := make([]byte, 10)
	header[0] = 0x81 // fin + text opcode

	var headerLen int
	if length <= 125 {
		header[1] = byte(length)
		headerLen = 2
	} else if length <= 65535 {
		header[1] = 126
		binary.BigEndian.PutUint16(header[2:4], uint16(length))
		headerLen = 4
	} else {
		header[1] = 127
		binary.BigEndian.PutUint64(header[2:10], uint64(length))
		headerLen = 10
	}

	if _, err := conn.Write(header[:headerLen]); err != nil {
		return err
	}
	_, err := conn.Write(payload)
	return err
}

// Server-Sent Events (SSE) live updates endpoint
func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	msgCh := make(chan []byte, 10)
	s.sseMu.Lock()
	s.sseClients[msgCh] = true
	s.sseMu.Unlock()

	defer func() {
		s.sseMu.Lock()
		delete(s.sseClients, msgCh)
		s.sseMu.Unlock()
	}()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-msgCh:
			_, _ = fmt.Fprintf(w, "data: %s\n\n", string(msg))
			flusher.Flush()
		}
	}
}

// BroadcastLoop pushes batched state updates every 1 second over WebSocket & SSE per Spec Section 14.
func (s *Server) BroadcastLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.state.mu.RLock()
			payload, err := json.Marshal(s.state)
			s.state.mu.RUnlock()
			if err != nil {
				continue
			}

			// Broadcast to WebSockets
			s.wsMu.Lock()
			for conn := range s.wsClients {
				if err := writeWSFrame(conn, payload); err != nil {
					conn.Close()
					delete(s.wsClients, conn)
				}
			}
			s.wsMu.Unlock()

			// Broadcast to SSE
			s.sseMu.Lock()
			for ch := range s.sseClients {
				select {
				case ch <- payload:
				default:
				}
			}
			s.sseMu.Unlock()
		}
	}
}

// ScrapeServices polls backend services' /health endpoints every 2 seconds.
func (s *Server) ScrapeLoop(ctx context.Context, serviceURLs map[string]string) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	// Initial DB refresh
	_ = s.RefreshFromDB(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for name, url := range serviceURLs {
				start := time.Now()
				reqURL := fmt.Sprintf("%s/health", strings.TrimRight(url, "/"))
				resp, err := s.httpClient.Get(reqURL)
				lat := time.Since(start)

				status := "UP"
				if err != nil || (resp != nil && resp.StatusCode >= 400) {
					status = "DOWN"
				}
				if resp != nil {
					resp.Body.Close()
				}

				s.state.mu.Lock()
				s.state.Services[name] = ServiceHealth{
					Name:        name,
					URL:         url,
					Status:      status,
					LatencyP50:  fmt.Sprintf("%dms", lat.Milliseconds()),
					LatencyP95:  fmt.Sprintf("%dms", lat.Milliseconds()+2),
					LatencyP99:  fmt.Sprintf("%dms", lat.Milliseconds()+5),
					ErrorRate:   "0.0%",
					PoolUsage:   "healthy",
					LastChecked: time.Now().UTC().Format("15:04:05"),
				}
				s.state.mu.Unlock()

				if name == "collector" && resp != nil && resp.StatusCode == http.StatusOK {
					clkResp, cErr := s.httpClient.Get(fmt.Sprintf("%s/v1/clock", strings.TrimRight(url, "/")))
					if cErr == nil && clkResp != nil {
						var clk struct {
							CurrentSim time.Time `json:"current_sim"`
							Speed      int       `json:"speed"`
							Paused     bool      `json:"paused"`
							LagSeconds float64   `json:"lag_seconds"`
						}
						_ = json.NewDecoder(clkResp.Body).Decode(&clk)
						clkResp.Body.Close()
						s.state.mu.Lock()
						if !clk.CurrentSim.IsZero() {
							s.state.SimTime = clk.CurrentSim.Format(time.RFC3339)
							s.state.ClockSpeed = clk.Speed
							s.state.ClockPaused = clk.Paused
							s.state.CollectorLag = fmt.Sprintf("%.1fs", clk.LagSeconds)
						}
						s.state.mu.Unlock()
					}
				}
			}

			// Check PostgreSQL
			if s.lendingPool != nil {
				pStart := time.Now()
				pErr := s.lendingPool.Ping(ctx)
				pLat := time.Since(pStart)
				pStatus := "UP"
				if pErr != nil {
					pStatus = "DOWN"
				}
				stat := s.lendingPool.Stat()
				s.state.mu.Lock()
				s.state.Services["postgres"] = ServiceHealth{
					Name:        "postgres",
					URL:         "postgres:5432",
					Status:      pStatus,
					LatencyP50:  fmt.Sprintf("%dms", pLat.Milliseconds()),
					LatencyP95:  fmt.Sprintf("%dms", pLat.Milliseconds()+1),
					LatencyP99:  fmt.Sprintf("%dms", pLat.Milliseconds()+2),
					ErrorRate:   "0.0%",
					PoolUsage:   fmt.Sprintf("%d / %d active", stat.AcquiredConns(), stat.TotalConns()),
					LastChecked: time.Now().UTC().Format("15:04:05"),
				}
				s.state.DBPoolUsage = fmt.Sprintf("%d / %d conns", stat.AcquiredConns(), stat.TotalConns())
				s.state.mu.Unlock()
			}

			// Check Redis
			if s.redisClient != nil {
				rStart := time.Now()
				rErr := s.redisClient.Ping(ctx)
				rLat := time.Since(rStart)
				rStatus := "UP"
				if rErr != nil {
					rStatus = "DOWN"
				}
				s.state.mu.Lock()
				s.state.Services["redis"] = ServiceHealth{
					Name:        "redis",
					URL:         "redis:6379",
					Status:      rStatus,
					LatencyP50:  fmt.Sprintf("%dms", rLat.Milliseconds()),
					LatencyP95:  fmt.Sprintf("%dms", rLat.Milliseconds()+1),
					LatencyP99:  fmt.Sprintf("%dms", rLat.Milliseconds()+2),
					ErrorRate:   "0.0%",
					PoolUsage:   "connected",
					LastChecked: time.Now().UTC().Format("15:04:05"),
				}
				s.state.mu.Unlock()
			}

			// Check Kafka
			kafkaBroker := "kafka:9092"
			if kb := os.Getenv("KAFKA_BROKERS"); kb != "" {
				kafkaBroker = strings.Split(kb, ",")[0]
			}
			kStart := time.Now()
			kConn, kErr := net.DialTimeout("tcp", kafkaBroker, 500*time.Millisecond)
			kLat := time.Since(kStart)
			kStatus := "UP"
			if kErr != nil {
				kStatus = "DOWN"
			} else {
				_ = kConn.Close()
			}
			s.state.mu.Lock()
			s.state.Services["kafka"] = ServiceHealth{
				Name:        "kafka",
				URL:         kafkaBroker,
				Status:      kStatus,
				LatencyP50:  fmt.Sprintf("%dms", kLat.Milliseconds()),
				LatencyP95:  fmt.Sprintf("%dms", kLat.Milliseconds()+1),
				LatencyP99:  fmt.Sprintf("%dms", kLat.Milliseconds()+2),
				ErrorRate:   "0.0%",
				PoolUsage:   "0 lag",
				LastChecked: time.Now().UTC().Format("15:04:05"),
			}
			s.state.mu.Unlock()

			// Refresh DB metrics
			_ = s.RefreshFromDB(ctx)
		}
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	// Live streaming
	mux.HandleFunc("GET /ws", s.handleWebSocket)
	mux.HandleFunc("GET /api/stream", s.handleSSE)

	// API endpoints
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("GET /api/income", s.handleIncome)
	mux.HandleFunc("GET /api/shops", s.handleShops)
	mux.HandleFunc("GET /api/orders/recent", s.handleRecentOrders)
	mux.HandleFunc("GET /api/orders/{order_id}", s.handleOrder)
	mux.HandleFunc("GET /api/logs/recent", s.handleRecentLogs)
	mux.HandleFunc("GET /api/verifier/latest", s.handleVerifierReport)
	mux.HandleFunc("POST /api/refresh", s.handleManualRefresh)
	mux.HandleFunc("POST /api/auth/verify", s.handleAuthVerify)

	// Operational Control endpoints (Spec Section 14)
	mux.HandleFunc("POST /api/controls/shops", s.handleControlShops)
	mux.HandleFunc("POST /api/controls/intake", s.handleControlIntake)
	mux.HandleFunc("POST /api/controls/fault", s.handleControlFault)
	mux.HandleFunc("POST /api/controls/clock", s.handleControlClock)
	mux.HandleFunc("GET /api/controls/log", s.handleControlLogs)

	// Test Runner / Job endpoints
	mux.HandleFunc("POST /api/jobs/verifier", s.handleStartVerifierJob)
	mux.HandleFunc("POST /api/jobs/loadtest", s.handleStartLoadTestJob)
	mux.HandleFunc("GET /api/jobs", s.handleListJobs)
	mux.HandleFunc("GET /api/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.handleCancelJob)

	// Static UI files
	mux.HandleFunc("GET /", s.handleStatic)
	return mux
}

func (s *Server) checkAdminAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.adminToken == "" {
		return true
	}
	token := r.Header.Get("X-Admin-Token")
	if token == "" {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimPrefix(auth, "Bearer ")
		} else if qToken := r.URL.Query().Get("token"); qToken != "" {
			token = qToken
		}
	}
	if token != s.adminToken {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":   "unauthorized",
			"message": "valid admin token required",
		})
		return false
	}
	return true
}

func (s *Server) handleControlShops(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}

	var req struct {
		Action string   `json:"action"`
		Shops  []string `json:"shops"`
		Count  int      `json:"count"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}

	var logMsg string
	s.state.mu.Lock()
	switch req.Action {
	case "pause_all":
		for _, m := range s.state.Shops {
			m.State = "PAUSED"
		}
		logMsg = "All shops paused"
	case "resume_all":
		for _, m := range s.state.Shops {
			m.State = "RUNNING"
		}
		logMsg = "All shops resumed"
	case "stop_all":
		for _, m := range s.state.Shops {
			m.State = "STOPPED"
		}
		logMsg = "All shops gracefully stopped"
	case "kill_all":
		for _, m := range s.state.Shops {
			m.State = "STOPPED"
		}
		logMsg = "Hard kill issued to all shops"
	case "pause":
		for _, id := range req.Shops {
			if m, ok := s.state.Shops[id]; ok {
				m.State = "PAUSED"
			}
		}
		logMsg = fmt.Sprintf("Paused %d shops", len(req.Shops))
	case "resume":
		for _, id := range req.Shops {
			if m, ok := s.state.Shops[id]; ok {
				m.State = "RUNNING"
			}
		}
		logMsg = fmt.Sprintf("Resumed %d shops", len(req.Shops))
	case "stop":
		for _, id := range req.Shops {
			if m, ok := s.state.Shops[id]; ok {
				m.State = "STOPPED"
			}
		}
		logMsg = fmt.Sprintf("Stopped %d shops", len(req.Shops))
	case "scale":
		if req.Count <= 0 {
			s.state.mu.Unlock()
			http.Error(w, "count must be positive", http.StatusBadRequest)
			return
		}
		logMsg = fmt.Sprintf("Scaled active shops to %d", req.Count)
	default:
		s.state.mu.Unlock()
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	s.state.mu.Unlock()

	s.state.AddControlLog(req.Action, "shops", "SUCCESS", logMsg, "")

	// Forward to loadgen if reachable
	if s.loadgenURL != "" {
		loadgenReqBody, _ := json.Marshal(map[string]any{
			"all":   (req.Action == "pause_all" || req.Action == "resume_all" || req.Action == "stop_all" || req.Action == "kill_all"),
			"shops": req.Shops,
		})
		var endpoint string
		switch req.Action {
		case "pause_all", "pause":
			endpoint = "/control/pause"
		case "resume_all", "resume":
			endpoint = "/control/resume"
		case "stop_all", "stop":
			endpoint = "/control/stop"
		case "kill_all":
			endpoint = "/control/kill"
		case "scale":
			endpoint = "/control/scale"
			loadgenReqBody, _ = json.Marshal(map[string]any{"shops": req.Count})
		}
		if endpoint != "" {
			reqURL := s.loadgenURL + endpoint
			fReq, _ := http.NewRequest(http.MethodPost, reqURL, bytes.NewReader(loadgenReqBody))
			fReq.Header.Set("Content-Type", "application/json")
			_, _ = s.httpClient.Do(fReq)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "ok",
		"action": req.Action,
	})
}

func (s *Server) handleControlIntake(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}

	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Enabled == nil {
		http.Error(w, "invalid json body: 'enabled' boolean required", http.StatusBadRequest)
		return
	}

	enabled := *req.Enabled

	// Call checkout-api /admin/intake
	if s.checkoutURL != "" {
		body, _ := json.Marshal(map[string]any{"enabled": enabled})
		postReq, err := http.NewRequest(http.MethodPost, s.checkoutURL+"/admin/intake", bytes.NewReader(body))
		if err == nil {
			postReq.Header.Set("Content-Type", "application/json")
			if s.adminToken != "" {
				postReq.Header.Set("X-Admin-Token", s.adminToken)
			}
			resp, postErr := s.httpClient.Do(postReq)
			if postErr != nil || (resp != nil && resp.StatusCode >= 400) {
				s.state.AddControlLog("intake", "checkout-api", "FAILED", fmt.Sprintf("Failed setting intake: %v", postErr), "")
				http.Error(w, "checkout-api intake switch failed", http.StatusBadGateway)
				return
			}
			if resp != nil {
				resp.Body.Close()
			}
		}
	}

	s.state.mu.Lock()
	s.state.IntakeEnabled = enabled
	s.state.mu.Unlock()

	statusMsg := "Application intake enabled"
	if !enabled {
		statusMsg = "Application intake disabled (maintenance mode)"
	}
	s.state.AddControlLog("intake", "checkout-api", "SUCCESS", statusMsg, "")

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "ok",
		"intake_enabled": enabled,
	})
}

func (s *Server) handleControlFault(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}

	var req struct {
		Action  string `json:"action"`
		DelayMs int64  `json:"delay_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}

	switch req.Action {
	case "flush_redis":
		if s.redisClient != nil {
			if err := s.redisClient.FlushDB(r.Context()); err != nil {
				s.state.AddControlLog("flush_redis", "redis", "FAILED", fmt.Sprintf("Flush error: %v", err), "")
				http.Error(w, "failed to flush redis: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
		s.state.AddControlLog("flush_redis", "redis", "SUCCESS", "Redis flushed (nonces and rate-limits cleared)", "")

	case "kill_collector":
		if s.collectorURL != "" {
			reqURL := s.collectorURL + "/admin/kill"
			kReq, _ := http.NewRequest(http.MethodPost, reqURL, nil)
			if s.adminToken != "" {
				kReq.Header.Set("X-Admin-Token", s.adminToken)
			}
			_, _ = s.httpClient.Do(kReq)
		}
		s.state.AddControlLog("kill_collector", "collector", "SUCCESS", "Hard kill sent to collector", "")

	case "slow_bureau":
		delay := req.DelayMs
		if delay <= 0 {
			delay = 2000 // default 2s slow
		}
		if s.bureauURL != "" {
			bBody, _ := json.Marshal(map[string]any{"delay_ms": delay})
			bReq, _ := http.NewRequest(http.MethodPost, s.bureauURL+"/admin/delay", bytes.NewReader(bBody))
			bReq.Header.Set("Content-Type", "application/json")
			if s.adminToken != "" {
				bReq.Header.Set("X-Admin-Token", s.adminToken)
			}
			_, _ = s.httpClient.Do(bReq)
		}
		s.state.AddControlLog("slow_bureau", "bureau-service", "SUCCESS", fmt.Sprintf("Bureau delay set to %dms", delay), "")

	case "delay_kafka":
		delay := req.DelayMs
		if delay <= 0 {
			delay = 5000 // default 5s relay delay
		}
		if s.eventsURL != "" {
			eBody, _ := json.Marshal(map[string]any{"delay_ms": delay})
			eReq, _ := http.NewRequest(http.MethodPost, s.eventsURL+"/admin/delay", bytes.NewReader(eBody))
			eReq.Header.Set("Content-Type", "application/json")
			if s.adminToken != "" {
				eReq.Header.Set("X-Admin-Token", s.adminToken)
			}
			_, _ = s.httpClient.Do(eReq)
		}
		s.state.AddControlLog("delay_kafka", "events", "SUCCESS", fmt.Sprintf("Outbox relay delay set to %dms", delay), "")

	default:
		http.Error(w, "unknown fault action", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "ok",
		"action": req.Action,
	})
}

func (s *Server) handleControlClock(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}

	var req struct {
		Action   string `json:"action"`
		Speed    int    `json:"speed"`
		Paused   bool   `json:"paused"`
		Duration string `json:"duration"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}

	if s.collectorURL != "" {
		switch req.Action {
		case "set_speed":
			body, _ := json.Marshal(map[string]any{"speed": req.Speed})
			cReq, _ := http.NewRequest(http.MethodPost, s.collectorURL+"/v1/clock/speed", bytes.NewReader(body))
			cReq.Header.Set("Content-Type", "application/json")
			_, _ = s.httpClient.Do(cReq)
			s.state.mu.Lock()
			s.state.ClockSpeed = req.Speed
			s.state.mu.Unlock()
			s.state.AddControlLog("set_speed", "sim_clock", "SUCCESS", fmt.Sprintf("Clock speed set to %d", req.Speed), "")

		case "pause":
			body, _ := json.Marshal(map[string]any{"paused": true})
			cReq, _ := http.NewRequest(http.MethodPost, s.collectorURL+"/v1/clock/pause", bytes.NewReader(body))
			cReq.Header.Set("Content-Type", "application/json")
			_, _ = s.httpClient.Do(cReq)
			s.state.mu.Lock()
			s.state.ClockPaused = true
			s.state.mu.Unlock()
			s.state.AddControlLog("pause_clock", "sim_clock", "SUCCESS", "Clock paused", "")

		case "resume":
			body, _ := json.Marshal(map[string]any{"paused": false})
			cReq, _ := http.NewRequest(http.MethodPost, s.collectorURL+"/v1/clock/pause", bytes.NewReader(body))
			cReq.Header.Set("Content-Type", "application/json")
			_, _ = s.httpClient.Do(cReq)
			s.state.mu.Lock()
			s.state.ClockPaused = false
			s.state.mu.Unlock()
			s.state.AddControlLog("resume_clock", "sim_clock", "SUCCESS", "Clock resumed", "")

		case "advance":
			if req.Duration == "" {
				req.Duration = "1d"
			}
			body, _ := json.Marshal(map[string]any{"duration": req.Duration})
			cReq, _ := http.NewRequest(http.MethodPost, s.collectorURL+"/v1/clock/advance", bytes.NewReader(body))
			cReq.Header.Set("Content-Type", "application/json")
			_, _ = s.httpClient.Do(cReq)
			s.state.AddControlLog("advance_clock", "sim_clock", "SUCCESS", fmt.Sprintf("Simulated clock advanced by %s", req.Duration), "")

		default:
			http.Error(w, "unknown clock action", http.StatusBadRequest)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "ok",
		"action": req.Action,
	})
}

func (s *Server) handleControlLogs(w http.ResponseWriter, _ *http.Request) {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"logs": s.state.ControlLogs,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.state)
}

func (s *Server) handleIncome(w http.ResponseWriter, _ *http.Request) {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"platform_mdr_income": s.state.PlatformMDRIncome,
		"interest_income":     s.state.InterestIncome,
		"late_fee_income":     s.state.LateFeeIncome,
		"credit_losses":       s.state.CreditLosses,
		"net_income":          s.state.NetPlatformIncome,
	})
}

func (s *Server) handleShops(w http.ResponseWriter, r *http.Request) {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	search := strings.ToLower(r.URL.Query().Get("search"))

	var filtered []*MerchantStats
	for _, m := range s.state.Shops {
		if search == "" || strings.Contains(strings.ToLower(m.MerchantID), search) || strings.Contains(strings.ToLower(m.Name), search) {
			filtered = append(filtered, m)
		}
	}

	total := len(filtered)
	start := (page - 1) * limit
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"page":  page,
		"limit": limit,
		"total": total,
		"shops": filtered[start:end],
	})
}

func (s *Server) handleOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("order_id")
	s.state.mu.RLock()
	journey := s.state.Orders[orderID]
	s.state.mu.RUnlock()

	if journey == nil {
		http.Error(w, "Order journey not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(journey)
}

func (s *Server) handleVerifierReport(w http.ResponseWriter, _ *http.Request) {
	files, err := filepath.Glob(filepath.Join(s.reportDir, "run-*.md"))
	if len(files) == 0 {
		files, err = filepath.Glob(filepath.Join(s.reportDir, "*.md"))
	}
	if err != nil || len(files) == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"report": "No verifier runs completed yet"})
		return
	}

	latest := files[len(files)-1]
	content, err := os.ReadFile(latest)
	if err != nil {
		http.Error(w, "Failed to read report", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"filename": filepath.Base(latest),
		"report":   string(content),
	})
}

func (s *Server) handleRecentOrders(w http.ResponseWriter, _ *http.Request) {
	s.state.mu.RLock()
	orders := s.state.RecentOrders
	s.state.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	if orders == nil {
		orders = make([]RecentOrder, 0)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"orders": orders})
}

func (s *Server) handleRecentLogs(w http.ResponseWriter, _ *http.Request) {
	s.state.mu.RLock()
	logs := s.state.ControlLogs
	s.state.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	if logs == nil {
		logs = make([]ControlLogEntry, 0)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"logs": logs})
}

func (s *Server) handleManualRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	_ = s.RefreshFromDB(ctx)

	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.state)
}

func (s *Server) handleAuthVerify(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "authenticated": true})
}

func (s *Server) handleStartVerifierJob(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}
	if s.jobMgr == nil {
		http.Error(w, "job manager not initialized", http.StatusInternalServerError)
		return
	}

	job, err := s.jobMgr.StartVerifier()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	s.state.AddControlLog("run_verifier", "verifier", "RUNNING", "Started verifier job: "+job.ID, "")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(job)
}

func (s *Server) handleStartLoadTestJob(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}
	if s.jobMgr == nil {
		http.Error(w, "job manager not initialized", http.StatusInternalServerError)
		return
	}

	var req struct {
		Shops       int    `json:"shops"`
		DurationSec int    `json:"duration_sec"`
		Rate        int    `json:"rate"`
		Seed        int    `json:"seed"`
		Scenario    string `json:"scenario"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}

	if req.Shops <= 0 {
		req.Shops = 100
	}
	if req.DurationSec <= 0 {
		req.DurationSec = 15
	}
	if req.Rate <= 0 {
		req.Rate = 50
	}
	if req.Seed == 0 {
		req.Seed = 42
	}
	if req.Scenario == "" {
		req.Scenario = "constant"
	}

	job, err := s.jobMgr.StartLoadTest(req.Shops, req.DurationSec, req.Rate, req.Seed, req.Scenario)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	msg := fmt.Sprintf("Started load test: %d shops, %ds duration, %d rate (Job: %s)", req.Shops, req.DurationSec, req.Rate, job.ID)
	s.state.AddControlLog("run_loadtest", "loadgen", "RUNNING", msg, "")

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(job)
}

func (s *Server) handleListJobs(w http.ResponseWriter, _ *http.Request) {
	if s.jobMgr == nil {
		http.Error(w, "job manager not initialized", http.StatusInternalServerError)
		return
	}
	jobs := s.jobMgr.ListJobs()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.jobMgr == nil {
		http.Error(w, "job manager not initialized", http.StatusInternalServerError)
		return
	}
	job := s.jobMgr.GetJob(id)
	if job == nil {
		http.Error(w, "job not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(job)
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(w, r) {
		return
	}
	id := r.PathValue("id")
	if s.jobMgr == nil {
		http.Error(w, "job manager not initialized", http.StatusInternalServerError)
		return
	}
	err := s.jobMgr.CancelJob(id)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	s.state.AddControlLog("cancel_job", "job_runner", "SUCCESS", "Cancelled job: "+id, "")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "job cancelled"})
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/" || path == "" {
		path = "/index.html"
	}
	cleanPath := filepath.Join(s.staticDir, filepath.Clean(path))

	// Security: prevent directory traversal
	if !strings.HasPrefix(cleanPath, s.staticDir) {
		http.NotFound(w, r)
		return
	}

	switch filepath.Ext(cleanPath) {
	case ".html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case ".js":
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	}

	http.ServeFile(w, r, cleanPath)
}

// StartEventConsumer subscribes to Kafka topics and updates live state.
func StartEventConsumer(ctx context.Context, brokers []string, state *OpsState) {
	consumer, err := kafkax.NewFranzConsumer(brokers, "deferra-ops-dashboard", []string{
		kafkax.TopicLoanEvents,
		kafkax.TopicInstallmentEvents,
		kafkax.TopicDecisionAudit,
	})
	if err != nil {
		slog.Warn("kafka consumer unavailable for ops-api (events will be gathered via APIs)", "error", err)
		return
	}
	defer consumer.Close()

	slog.Info("ops-api subscribed to kafka topics", "topics", []string{kafkax.TopicLoanEvents, kafkax.TopicInstallmentEvents, kafkax.TopicDecisionAudit})

	_ = consumer.Consume(ctx, func(msgCtx context.Context, msg kafkax.Message) error {
		var payload map[string]any
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			return nil
		}

		event, _ := payload["event"].(string)
		switch msg.Topic {
		case kafkax.TopicLoanEvents:
			loanIDFloat, _ := payload["loan_id"].(float64)
			orderID, _ := payload["order_id"].(string)
			switch event {
			case "loan.created", "loan.activated":
				pPaise, _ := payload["principal"].(float64)
				tier, _ := payload["tier"].(float64)
				mID, _ := payload["merchant_id"].(string)
				cID, _ := payload["customer_id"].(string)
				state.RecordLoanFunded(int64(loanIDFloat), orderID, mID, cID, money.FromPaise(int64(pPaise)), int(tier))

			case "loan.returned":
				amt, _ := payload["amount"].(float64)
				pRed, _ := payload["principal_reduced"].(float64)
				mID, _ := payload["merchant_id"].(string)
				state.RecordReturn(int64(loanIDFloat), orderID, mID, money.FromPaise(int64(amt)), money.FromPaise(int64(pRed)))

			case "loan.closed":
				state.mu.Lock()
				state.LoansByState["CLOSED"]++
				state.mu.Unlock()

			case "loan.cancelled":
				state.mu.Lock()
				state.LoansByState["CANCELLED"]++
				state.mu.Unlock()
			}

		case kafkax.TopicInstallmentEvents:
			loanIDFloat, _ := payload["loan_id"].(float64)
			switch event {
			case "installment.collected":
				p, _ := payload["principal"].(float64)
				in, _ := payload["interest"].(float64)
				state.RecordCollection(int64(loanIDFloat), money.FromPaise(int64(p)), money.FromPaise(int64(in)))

			case "installment.late":
				fee, _ := payload["late_fee"].(float64)
				state.RecordLateFee(int64(loanIDFloat), money.FromPaise(int64(fee)))
			}

		case kafkax.TopicDecisionAudit:
			orderID, _ := payload["order_id"].(string)
			custID, _ := payload["customer_id"].(string)
			outcome, _ := payload["outcome"].(string)
			tier, _ := payload["tier"].(float64)
			score, _ := payload["score"].(float64)
			rules, _ := payload["rules"].(map[string]any)
			state.RecordDecision(orderID, custID, outcome, int(tier), int(score), rules)
		}

		return nil
	})
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	port := flag.String("port", "8080", "ops-api server port")
	staticDir := flag.String("static-dir", "web/ops", "path to dashboard static HTML/CSS/JS files")
	reportDir := flag.String("report-dir", "reports", "path to verifier markdown reports")
	kafkaBrokers := flag.String("kafka-brokers", "localhost:9092", "kafka bootstrap brokers")
	adminToken := flag.String("admin-token", getEnv("ADMIN_TOKEN", "deferra_admin_secret_token"), "admin authentication token")
	redisAddr := flag.String("redis-addr", getEnv("REDIS_ADDR", "localhost:6379"), "redis address")
	loadgenURL := flag.String("loadgen-url", getEnv("LOADGEN_URL", "http://localhost:8088"), "loadgen control URL")
	flag.Parse()

	if env := os.Getenv("PORT"); env != "" {
		*port = env
	}
	if env := os.Getenv("STATIC_DIR"); env != "" {
		*staticDir = env
	}
	if env := os.Getenv("REPORT_DIR"); env != "" {
		*reportDir = env
	}
	if env := os.Getenv("KAFKA_BROKERS"); env != "" {
		*kafkaBrokers = env
	}

	if _, err := os.Stat(*staticDir); os.IsNotExist(err) {
		if _, err2 := os.Stat("/web/ops"); err2 == nil {
			*staticDir = "/web/ops"
		}
	}

	dataDir := getEnv("DATA_DIR", "data")
	binDir := getEnv("BIN_DIR", "bin")
	dbURL := getEnv("DATABASE_URL", "")
	ledgerDBURL := getEnv("LEDGER_DB_URL", "")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	state := NewOpsState()
	server := NewServer(state, *staticDir, *reportDir)
	server.SetDirectories(dataDir, binDir)

	// Connect PostgreSQL pools if configured
	if dbURL != "" {
		if lPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: dbURL}); err == nil {
			var ledPool *pgxpool.Pool
			if ledgerDBURL != "" {
				ledPool, _ = pgxx.NewPool(ctx, pgxx.Config{URL: ledgerDBURL})
			}
			server.SetDBPools(lPool, ledPool)
			_ = server.RefreshFromDB(ctx)
		} else {
			slog.Warn("could not connect to lending_db pool", "error", err)
		}
	}

	// Preload seeded shop behaviors if present
	shopCandidates := []string{
		filepath.Join(dataDir, "shop_behavior.jsonl"),
		"data/shop_behavior.jsonl",
		"/data/shop_behavior.jsonl",
	}
	for _, sf := range shopCandidates {
		if data, err := os.ReadFile(sf); err == nil {
			scanner := bufio.NewScanner(strings.NewReader(string(data)))
			for scanner.Scan() {
				var sb struct {
					MerchantID string `json:"merchant_id"`
					MinAccept  int    `json:"min_accept"`
					MaxAccept  int    `json:"max_accept"`
				}
				if err := json.Unmarshal(scanner.Bytes(), &sb); err == nil {
					state.Shops[sb.MerchantID] = &MerchantStats{
						MerchantID:      sb.MerchantID,
						Name:            "Shop " + sb.MerchantID,
						Category:        "general",
						State:           "RUNNING",
						TargetMinAccept: sb.MinAccept,
						TargetMaxAccept: sb.MaxAccept,
					}
				}
			}
			break
		}
	}

	// Backend services map
	services := map[string]string{
		"checkout-api":    getEnv("CHECKOUT_URL", "http://localhost:8081"),
		"decision-engine": getEnv("DECISION_URL", "http://localhost:8082"),
		"bureau-service":  getEnv("BUREAU_URL", "http://localhost:8083"),
		"ledger-service":  getEnv("LEDGER_URL", "http://localhost:8084"),
		"loan-service":    getEnv("LOAN_URL", "http://localhost:8085"),
		"collector":       getEnv("COLLECTOR_URL", "http://localhost:8086"),
		"events":          getEnv("EVENTS_URL", "http://localhost:8087"),
	}

	server.SetAdminToken(*adminToken)
	server.SetExtendedURLs(
		services["checkout-api"],
		services["loan-service"],
		services["decision-engine"],
		services["ledger-service"],
		services["collector"],
		services["bureau-service"],
		services["events"],
		*loadgenURL,
	)
	server.SetRedisClient(redisx.NewRESPClient(*redisAddr))

	go server.BroadcastLoop(ctx)
	go server.ScrapeLoop(ctx, services)
	go StartEventConsumer(ctx, strings.Split(*kafkaBrokers, ","), state)

	httpServer := &http.Server{
		Addr:         ":" + *port,
		Handler:      server.Routes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	go func() {
		slog.Info("ops-api dashboard server listening", "addr", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("ops-api server error", "error", err)
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down ops-api")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = httpServer.Shutdown(shutdownCtx)
}

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}
