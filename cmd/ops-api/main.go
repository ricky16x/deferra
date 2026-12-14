package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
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
	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/redisx"
	"github.com/ricky16x/deferra/internal/simclock"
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
	ClockSimTime  string            `json:"clock_sim_time"`
	ClockSpeed    int               `json:"clock_speed"`
	ClockPaused   bool              `json:"clock_paused"`
	ClockStatus   string            `json:"clock_status"`
	CollectorLag  string            `json:"collector_lag"`
	ClockLagMs    int64             `json:"clock_lag_ms"`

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
		LatestVerifierSummary: "No verifier run yet",
		OutboxBacklog:         0,
		KafkaLag:              0,
		ControlLogs:           make([]ControlLogEntry, 0),
		IntakeEnabled:         true,
		SimTime:               time.Now().UTC().Format(time.RFC3339),
		ClockSimTime:          time.Now().UTC().Format(time.RFC3339),
		ClockSpeed:            1,
		ClockPaused:           false,
		ClockStatus:           "RUNNING",
		CollectorLag:          "0s",
		ClockLagMs:            0,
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
	if s.DecisionsCount > s.TotalApplications {
		s.TotalApplications = s.DecisionsCount
		s.ValidApplications = s.DecisionsCount
	}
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
	Type       string         `json:"type"`   // "verifier" | "loadtest"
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

// snapshot copies the job so it can be read and encoded while the job is still running.
// The caller must hold the JobManager lock.
func (j *Job) snapshot() *Job {
	c := *j
	c.Summary = maps.Clone(j.Summary)
	return &c
}

// countVerifierChecks counts the verifier's per-check progress lines. The results table and the
// report repeat PASS and FAIL, so counting the bare words would count every check twice.
func countVerifierChecks(output string) (passed, failed int) {
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "[verifier] Check") {
			continue
		}
		if strings.HasSuffix(line, "PASS") {
			passed++
		} else if strings.HasSuffix(line, "FAIL") {
			failed++
		}
	}
	return passed, failed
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
		if time.Since(m.activeJob.StartedAt) > 15*time.Minute {
			if m.activeCancel != nil {
				m.activeCancel()
			}
			m.activeJob.Status = "failed"
			m.activeJob.Error = "job timed out"
			now := time.Now().UTC()
			m.activeJob.FinishedAt = &now
		} else {
			m.mu.Unlock()
			return nil, errors.New("a test or verification job is already running")
		}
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
	started := job.snapshot()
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
		var scanErr error
		go func() {
			defer close(donePipe)
			scanner := bufio.NewScanner(pipeR)
			for scanner.Scan() {
				line := scanner.Text()
				m.mu.Lock()
				outBuf.WriteString(line)
				outBuf.WriteByte('\n')
				if outBuf.Len() > 100000 {
					trimmed := outBuf.Bytes()[outBuf.Len()-100000:]
					outBuf.Reset()
					outBuf.Write(trimmed)
				}
				job.Output = outBuf.String()
				m.mu.Unlock()
			}
			scanErr = scanner.Err()
			// Keep draining after a scan error, or the process blocks on a full pipe.
			_, _ = io.Copy(io.Discard, pipeR)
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
		} else if scanErr != nil {
			job.Status = "failed"
			job.Error = scanErr.Error()
		} else {
			job.Status = "completed"
		}

		passes, fails := countVerifierChecks(job.Output)
		job.Summary["passed_checks"] = passes
		job.Summary["failed_checks"] = fails
		finished := job.snapshot()
		m.mu.Unlock()

		if m.onJobDone != nil {
			m.onJobDone(finished)
		}
	}()

	return started, nil
}

func (m *JobManager) StartLoadTest(shops int, durationSec int, rate int, seed int, scenario string) (*Job, error) {
	m.mu.Lock()
	if m.activeJob != nil && m.activeJob.Status == "running" {
		if time.Since(m.activeJob.StartedAt) > 15*time.Minute {
			if m.activeCancel != nil {
				m.activeCancel()
			}
			m.activeJob.Status = "failed"
			m.activeJob.Error = "job timed out"
			now := time.Now().UTC()
			m.activeJob.FinishedAt = &now
		} else {
			m.mu.Unlock()
			return nil, errors.New("a test or verification job is already running")
		}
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
	if durationSec > 3600 {
		durationSec = 3600
	}
	if rate < 1 {
		rate = 1
	}
	if rate > 1000 {
		rate = 1000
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
	started := job.snapshot()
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
			"--control-addr", ":8088",
			"--scenario", scenario,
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
				outBuf.WriteString(line)
				outBuf.WriteByte('\n')
				if outBuf.Len() > 100000 {
					trimmed := outBuf.Bytes()[outBuf.Len()-100000:]
					outBuf.Reset()
					outBuf.Write(trimmed)
				}
				job.Output = outBuf.String()
				m.mu.Unlock()
			}
			if err := scanner.Err(); err != nil {
				slog.Warn("loadtest output scan error", "error", err)
			}
			_, _ = io.Copy(io.Discard, pipeR)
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
		finished := job.snapshot()
		m.mu.Unlock()

		if m.onJobDone != nil {
			m.onJobDone(finished)
		}
	}()

	return started, nil
}

func (m *JobManager) CancelJob(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeJob != nil && (m.activeJob.ID == id || id == "active" || id == "") && m.activeJob.Status == "running" {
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

// loadTestRunning reports whether a load test started from the dashboard is active.
func (m *JobManager) loadTestRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeJob != nil && m.activeJob.Type == "loadtest" && m.activeJob.Status == "running"
}

func (m *JobManager) ListJobs() []*Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Job, len(m.history))
	for i, j := range m.history {
		out[i] = j.snapshot()
	}
	return out
}

func (m *JobManager) GetJob(id string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, j := range m.history {
		if j.ID == id {
			return j.snapshot()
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
	decisionPool *pgxpool.Pool
	identityPool *pgxpool.Pool
	bureauPool   *pgxpool.Pool
	jobMgr       *JobManager
	wsClients    map[net.Conn]bool
	wsMu         sync.Mutex
	sseClients   map[chan []byte]bool
	sseMu        sync.Mutex
	httpClient   *http.Client
}

func NewServer(state *OpsState, staticDir, reportDir string) *Server {
	s := &Server{
		state:      state,
		staticDir:  staticDir,
		reportDir:  reportDir,
		dataDir:    "data",
		binDir:     "bin",
		wsClients:  make(map[net.Conn]bool),
		sseClients: make(map[chan []byte]bool),
		httpClient: &http.Client{Timeout: 3 * time.Second},
	}
	s.jobMgr = NewJobManager(s.binDir, s.reportDir, s.dataDir, make(map[string]string), func(j *Job) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.RefreshFromDB(ctx)
		// The verifier exits non-zero when a check fails, so a "failed" job can carry results too.
		passed, _ := j.Summary["passed_checks"].(int)
		failed, _ := j.Summary["failed_checks"].(int)
		if j.Type == "verifier" && passed+failed > 0 {
			s.state.mu.Lock()
			s.state.LatestVerifierSummary = fmt.Sprintf("Verifier %s finished (%d passed, %d failed)", j.ID, passed, failed)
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

func (s *Server) SetAllDBPools(lendingPool, ledgerPool, decisionPool, identityPool, bureauPool *pgxpool.Pool) {
	s.lendingPool = lendingPool
	s.ledgerPool = ledgerPool
	s.decisionPool = decisionPool
	s.identityPool = identityPool
	s.bureauPool = bureauPool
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
		SELECT l.state, COUNT(*), COALESCE(SUM(`+lending.OutstandingPrincipalSQL+`), 0)::bigint
		FROM loans l
		GROUP BY l.state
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
				totalPrincipal += principal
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
		maxApps := totalOrders
		if s.state.DecisionsCount > maxApps {
			maxApps = s.state.DecisionsCount
		}
		s.state.TotalApplications = maxApps
		s.state.ValidApplications = maxApps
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
	s.state.mu.RLock()
	noShops := len(s.state.Shops) == 0
	s.state.mu.RUnlock()
	if noShops {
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
		SELECT order_id, merchant_id, customer_id, amount, status, created_at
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

	// 8. Decisions and approvals from decision_db
	if s.decisionPool != nil {
		var totalDec, approvedDec, declinedDec int64
		if err := s.decisionPool.QueryRow(ctx, `
			SELECT 
				COUNT(*),
				COUNT(*) FILTER (WHERE outcome = 'APPROVED'),
				COUNT(*) FILTER (WHERE outcome = 'DECLINED')
			FROM decisions
		`).Scan(&totalDec, &approvedDec, &declinedDec); err == nil {
			s.state.mu.Lock()
			s.state.DecisionsCount = totalDec
			s.state.ApprovalsCount = approvedDec
			s.state.DeclinesCount = declinedDec
			if totalDec > s.state.TotalApplications {
				s.state.TotalApplications = totalDec
				s.state.ValidApplications = totalDec
			}
			if totalDec > 0 {
				s.state.ApprovalRate = float64(approvedDec) / float64(totalDec) * 100.0
			}
			s.state.mu.Unlock()
		}
	}

	// 9. Revenue breakdown: MDR, Interest, Late fees, Credit losses
	var mdrPaise, interestPaise, lateFeePaise, creditLossPaise int64

	if s.ledgerPool != nil {
		lRows, err := s.ledgerPool.Query(ctx, `
			SELECT a.account_type, COALESCE(SUM(e.credit), 0) - COALESCE(SUM(e.debit), 0)
			FROM accounts a
			JOIN entries e ON e.account_id = a.id
			WHERE a.account_type IN ('mdr_income', 'interest_income')
			GROUP BY a.account_type
		`)
		if err == nil {
			defer lRows.Close()
			for lRows.Next() {
				var accType string
				var bal int64
				if err := lRows.Scan(&accType, &bal); err == nil {
					switch accType {
					case "mdr_income":
						mdrPaise = bal
					case "interest_income":
						interestPaise = bal
					}
				}
			}
		}
	}

	if mdrPaise == 0 && s.lendingPool != nil {
		_ = s.lendingPool.QueryRow(ctx, `SELECT COALESCE(SUM(mdr), 0) FROM loans`).Scan(&mdrPaise)
	}

	if s.lendingPool != nil {
		_ = s.lendingPool.QueryRow(ctx, `
			SELECT COUNT(*) FILTER (WHERE late_fee_charged) * 10000 
			FROM installments
		`).Scan(&lateFeePaise)

		_ = s.lendingPool.QueryRow(ctx, `
			SELECT COALESCE(SUM(principal_due), 0)
			FROM installments
			WHERE status = 'DEFAULTED'
		`).Scan(&creditLossPaise)
	}

	netPlatformPaise := mdrPaise + interestPaise + lateFeePaise - creditLossPaise

	s.state.mu.Lock()
	s.state.PlatformMDRIncome = money.FromPaise(mdrPaise)
	s.state.InterestIncome = money.FromPaise(interestPaise)
	s.state.LateFeeIncome = money.FromPaise(lateFeePaise)
	s.state.CreditLosses = money.FromPaise(creditLossPaise)
	s.state.NetPlatformIncome = money.FromPaise(netPlatformPaise)
	s.state.mu.Unlock()

	// 10. Sync simulated clock from lending_db.sim_clock
	if s.lendingPool != nil {
		var baseReal, baseSim time.Time
		var speed int
		var paused bool
		if err := s.lendingPool.QueryRow(ctx, `SELECT base_real_ts, base_sim_ts, speed, paused FROM sim_clock WHERE id = 1`).Scan(&baseReal, &baseSim, &speed, &paused); err == nil {
			currentSim := baseSim
			if !paused {
				elapsed := time.Since(baseReal)
				currentSim = baseSim.Add(time.Duration(int64(elapsed) * int64(speed)))
			}
			s.state.mu.Lock()
			s.state.SimTime = currentSim.UTC().Format(time.RFC3339)
			s.state.ClockSimTime = s.state.SimTime
			s.state.ClockSpeed = speed
			s.state.ClockPaused = paused
			if paused {
				s.state.ClockStatus = "PAUSED"
			} else {
				s.state.ClockStatus = "RUNNING"
			}
			s.state.mu.Unlock()
		}
	}

	return nil
}

// RFC 6455 minimal WebSocket upgrade without third-party dependencies
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "Forbidden origin", http.StatusForbidden)
			return
		}
	}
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
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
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

	// The server's write timeout would cut the stream off after a few seconds.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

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

			// Broadcast to WebSockets without holding wsMu across network writes
			s.wsMu.Lock()
			conns := make([]net.Conn, 0, len(s.wsClients))
			for conn := range s.wsClients {
				conns = append(conns, conn)
			}
			s.wsMu.Unlock()

			var failedConns []net.Conn
			for _, conn := range conns {
				if err := writeWSFrame(conn, payload); err != nil {
					failedConns = append(failedConns, conn)
				}
			}
			if len(failedConns) > 0 {
				s.wsMu.Lock()
				for _, conn := range failedConns {
					conn.Close()
					delete(s.wsClients, conn)
				}
				s.wsMu.Unlock()
			}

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
	var scrapeCount int

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var wg sync.WaitGroup
			for name, url := range serviceURLs {
				wg.Add(1)
				go func(n, u string) {
					defer wg.Done()
					start := time.Now()
					reqURL := fmt.Sprintf("%s/health", strings.TrimRight(u, "/"))
					client := &http.Client{Timeout: 300 * time.Millisecond}
					resp, err := client.Get(reqURL)
					lat := time.Since(start)

					status := "UP"
					if err != nil || (resp != nil && resp.StatusCode >= 400) {
						status = "DOWN"
					}
					if resp != nil {
						resp.Body.Close()
					}

					s.state.mu.Lock()
					s.state.Services[n] = ServiceHealth{
						Name:        n,
						URL:         u,
						Status:      status,
						LatencyP50:  fmt.Sprintf("%dms", lat.Milliseconds()),
						LatencyP95:  fmt.Sprintf("%dms", lat.Milliseconds()+2),
						LatencyP99:  fmt.Sprintf("%dms", lat.Milliseconds()+5),
						ErrorRate:   "0.0%",
						PoolUsage:   "healthy",
						LastChecked: time.Now().UTC().Format("15:04:05"),
					}
					s.state.mu.Unlock()

					if n == "collector" && resp != nil && resp.StatusCode == http.StatusOK {
						clkResp, cErr := client.Get(fmt.Sprintf("%s/v1/clock", strings.TrimRight(u, "/")))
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
								s.state.ClockSimTime = s.state.SimTime
								s.state.ClockSpeed = clk.Speed
								s.state.ClockPaused = clk.Paused
								if clk.Paused {
									s.state.ClockStatus = "PAUSED"
								} else {
									s.state.ClockStatus = "RUNNING"
								}
								s.state.CollectorLag = fmt.Sprintf("%.1fs", clk.LagSeconds)
								s.state.ClockLagMs = int64(clk.LagSeconds * 1000)
							}
							s.state.mu.Unlock()
						}
					}
				}(name, url)
			}
			wg.Wait()

			// Check PostgreSQL
			if s.lendingPool != nil {
				pPingCtx, pCancel := context.WithTimeout(ctx, 300*time.Millisecond)
				pStart := time.Now()
				pErr := s.lendingPool.Ping(pPingCtx)
				pLat := time.Since(pStart)
				pCancel()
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
				rPingCtx, rCancel := context.WithTimeout(ctx, 300*time.Millisecond)
				rStart := time.Now()
				rErr := s.redisClient.Ping(rPingCtx)
				rLat := time.Since(rStart)
				rCancel()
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
			kConn, kErr := net.DialTimeout("tcp", kafkaBroker, 300*time.Millisecond)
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

			// Refresh DB metrics every 6 seconds (3 ticks)
			scrapeCount++
			if scrapeCount%3 == 0 {
				_ = s.RefreshFromDB(ctx)
			}
		}
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	// Live streaming
	mux.HandleFunc("GET /ws", s.handleWebSocket)
	mux.HandleFunc("GET /api/stream", s.handleSSE)

	// API endpoints (Read-only data browsing - public for operations observation)
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("GET /api/income", s.handleIncome)
	mux.HandleFunc("GET /api/shops", s.handleShops)
	mux.HandleFunc("GET /api/merchants", s.handleShops)
	mux.HandleFunc("GET /api/merchants/{id}", s.handleMerchantDetails)
	mux.HandleFunc("GET /api/orders", s.handleOrders)
	mux.HandleFunc("GET /api/orders/recent", s.handleRecentOrders)
	mux.HandleFunc("GET /api/orders/{order_id}", s.handleOrder)
	mux.HandleFunc("GET /api/loans", s.handleLoans)
	mux.HandleFunc("GET /api/loans/{id}", s.handleLoanDetails)
	mux.HandleFunc("GET /api/customers", s.handleCustomers)
	mux.HandleFunc("GET /api/customers/{id}", s.handleCustomerDetails)
	mux.HandleFunc("GET /api/repayments", s.handleRepayments)
	mux.HandleFunc("GET /api/returns", s.handleReturns)
	mux.HandleFunc("GET /api/ledger/postings", s.handleLedgerPostings)
	mux.HandleFunc("GET /api/ledger/accounts", s.handleLedgerAccounts)
	mux.HandleFunc("GET /api/diagnostics", s.handleDiagnostics)
	mux.HandleFunc("GET /api/logs/recent", s.handleRecentLogs)
	mux.HandleFunc("GET /api/verifier/latest", s.handleVerifierReport)
	mux.HandleFunc("POST /api/refresh", s.handleManualRefresh)
	mux.HandleFunc("POST /api/auth/verify", s.handleAuthVerify)

	// Operational Control endpoints (Protected via checkAdminAuth)
	mux.HandleFunc("POST /api/controls/shops", s.handleControlShops)
	mux.HandleFunc("POST /api/controls/intake", s.handleControlIntake)
	mux.HandleFunc("POST /api/controls/fault", s.handleControlFault)
	mux.HandleFunc("POST /api/controls/clock", s.handleControlClock)
	mux.HandleFunc("GET /api/controls/log", s.handleControlLogs)

	// Test Runner / Job endpoints (Protected via checkAdminAuth for executions, read-only for listing)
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
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":   "unauthorized",
			"message": "Admin token not configured.",
		})
		return false
	}
	token := r.Header.Get("X-Admin-Token")
	if token == "" {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.adminToken)) != 1 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":   "unauthorized",
			"message": "Valid admin token required for operational controls and test execution.",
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
			m.State = "KILLED"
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

	// Forward to loadgen if reachable before recording SUCCESS
	loadgenURL := s.loadgenURL
	if s.jobMgr != nil && s.jobMgr.loadTestRunning() {
		// Load tests started from the dashboard run as a child process of this server.
		loadgenURL = "http://localhost:8088"
	}
	if loadgenURL != "" {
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
			reqURL := loadgenURL + endpoint
			fReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, reqURL, bytes.NewReader(loadgenReqBody))
			fReq.Header.Set("Content-Type", "application/json")
			fResp, fErr := s.httpClient.Do(fReq)
			if fErr != nil {
				s.state.AddControlLog(req.Action, "shops", "ERROR", logMsg+" (loadgen unreachable)", fErr.Error())
				http.Error(w, "failed to reach loadgen: "+fErr.Error(), http.StatusBadGateway)
				return
			}
			fResp.Body.Close()
			if fResp.StatusCode >= 400 {
				s.state.AddControlLog(req.Action, "shops", "ERROR", logMsg, fmt.Sprintf("loadgen returned HTTP %d", fResp.StatusCode))
				http.Error(w, fmt.Sprintf("loadgen returned HTTP %d", fResp.StatusCode), http.StatusBadGateway)
				return
			}
		}
	}

	s.state.AddControlLog(req.Action, "shops", "SUCCESS", logMsg, "")

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "ok",
		"action": req.Action,
	})
}

// postInternal sends a JSON POST with the admin token to another service.
// Transport errors and HTTP error statuses are both reported as errors.
func (s *Server) postInternal(ctx context.Context, client *http.Client, target string, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.adminToken != "" {
		req.Header.Set("X-Admin-Token", s.adminToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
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
		if err := s.postInternal(r.Context(), s.httpClient, s.checkoutURL+"/admin/intake", map[string]any{"enabled": enabled}); err != nil {
			s.state.AddControlLog("intake", "checkout-api", "FAILED", fmt.Sprintf("Failed setting intake: %v", err), "")
			http.Error(w, "checkout-api intake switch failed", http.StatusBadGateway)
			return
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
		DelayMs *int64 `json:"delay_ms"`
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
			if err := s.postInternal(r.Context(), s.httpClient, s.collectorURL+"/admin/kill", map[string]any{}); err != nil {
				s.state.AddControlLog("kill_collector", "collector", "FAILED", "Kill failed: "+err.Error(), "")
				http.Error(w, "failed to kill collector: "+err.Error(), http.StatusBadGateway)
				return
			}
		}
		s.state.AddControlLog("kill_collector", "collector", "SUCCESS", "Hard kill sent to collector", "")

	case "slow_bureau":
		delay := int64(2000) // default 2s slow
		if req.DelayMs != nil {
			delay = *req.DelayMs
		}
		if s.bureauURL != "" {
			if err := s.postInternal(r.Context(), s.httpClient, s.bureauURL+"/admin/delay", map[string]any{"delay_ms": delay}); err != nil {
				s.state.AddControlLog("slow_bureau", "bureau-service", "FAILED", "Setting bureau delay failed: "+err.Error(), "")
				http.Error(w, "failed to set bureau delay: "+err.Error(), http.StatusBadGateway)
				return
			}
		}
		if delay == 0 {
			s.state.AddControlLog("reset_bureau", "bureau-service", "SUCCESS", "Bureau delay reset to 0ms", "")
		} else {
			s.state.AddControlLog("slow_bureau", "bureau-service", "SUCCESS", fmt.Sprintf("Bureau delay set to %dms", delay), "")
		}

	case "delay_kafka":
		delay := int64(5000) // default 5s relay delay
		if req.DelayMs != nil {
			delay = *req.DelayMs
		}
		if s.eventsURL != "" {
			if err := s.postInternal(r.Context(), s.httpClient, s.eventsURL+"/admin/delay", map[string]any{"delay_ms": delay}); err != nil {
				s.state.AddControlLog("delay_kafka", "events", "FAILED", "Setting relay delay failed: "+err.Error(), "")
				http.Error(w, "failed to set relay delay: "+err.Error(), http.StatusBadGateway)
				return
			}
		}
		if delay == 0 {
			s.state.AddControlLog("reset_kafka", "events", "SUCCESS", "Outbox relay delay reset to 0ms", "")
		} else {
			s.state.AddControlLog("delay_kafka", "events", "SUCCESS", fmt.Sprintf("Outbox relay delay set to %dms", delay), "")
		}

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

// clockAdvanceTimeout matches the collector's own limit for one fast-forward.
const clockAdvanceTimeout = 5 * time.Minute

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
			if req.Speed < 1 {
				req.Speed = 1
			}
			err := s.postInternal(r.Context(), s.httpClient, s.collectorURL+"/v1/clock/speed", map[string]any{"speed": req.Speed})
			if err != nil && s.lendingPool != nil {
				// Collector down: the clock lives in lending_db, so set it there directly
				err = simclock.NewDBClock(s.lendingPool).SetSpeed(r.Context(), req.Speed)
			}
			if err != nil {
				s.state.AddControlLog("set_speed", "sim_clock", "FAILED", err.Error(), "")
				http.Error(w, "clock update failed: "+err.Error(), http.StatusBadGateway)
				return
			}
			s.state.mu.Lock()
			s.state.ClockSpeed = req.Speed
			s.state.mu.Unlock()
			s.state.AddControlLog("set_speed", "sim_clock", "SUCCESS", fmt.Sprintf("Clock speed set to %d", req.Speed), "")

		case "pause":
			err := s.postInternal(r.Context(), s.httpClient, s.collectorURL+"/v1/clock/pause", map[string]any{"paused": true})
			if err != nil && s.lendingPool != nil {
				// Collector down: the clock lives in lending_db, so set it there directly
				err = simclock.NewDBClock(s.lendingPool).SetPaused(r.Context(), true)
			}
			if err != nil {
				s.state.AddControlLog("pause_clock", "sim_clock", "FAILED", err.Error(), "")
				http.Error(w, "clock update failed: "+err.Error(), http.StatusBadGateway)
				return
			}
			s.state.mu.Lock()
			s.state.ClockPaused = true
			s.state.ClockStatus = "PAUSED"
			s.state.mu.Unlock()
			s.state.AddControlLog("pause_clock", "sim_clock", "SUCCESS", "Clock paused", "")

		case "resume":
			err := s.postInternal(r.Context(), s.httpClient, s.collectorURL+"/v1/clock/pause", map[string]any{"paused": false})
			if err != nil && s.lendingPool != nil {
				// Collector down: the clock lives in lending_db, so set it there directly
				err = simclock.NewDBClock(s.lendingPool).SetPaused(r.Context(), false)
			}
			if err != nil {
				s.state.AddControlLog("resume_clock", "sim_clock", "FAILED", err.Error(), "")
				http.Error(w, "clock update failed: "+err.Error(), http.StatusBadGateway)
				return
			}
			s.state.mu.Lock()
			s.state.ClockPaused = false
			s.state.ClockStatus = "RUNNING"
			s.state.mu.Unlock()
			s.state.AddControlLog("resume_clock", "sim_clock", "SUCCESS", "Clock resumed", "")

		case "advance":
			if req.Duration == "" {
				req.Duration = "1d"
			}
			// Fast-forwarding sweeps every simulated day in between and can take far longer than
			// the normal client and server timeouts.
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(clockAdvanceTimeout))
			advClient := &http.Client{Timeout: clockAdvanceTimeout}
			if err := s.postInternal(r.Context(), advClient, s.collectorURL+"/v1/clock/advance", map[string]any{"duration": req.Duration}); err != nil {
				s.state.AddControlLog("advance_clock", "sim_clock", "FAILED", "Advance failed: "+err.Error(), "")
				http.Error(w, "clock advance failed: "+err.Error(), http.StatusBadGateway)
				return
			}
			_ = s.RefreshFromDB(r.Context()) // picks up the new clock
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

// writeState encodes the state under its lock but writes it after releasing it, so a slow
// client cannot block updates.
func (s *Server) writeState(w http.ResponseWriter) {
	s.state.mu.RLock()
	payload, err := json.Marshal(s.state)
	s.state.mu.RUnlock()
	if err != nil {
		http.Error(w, "failed to encode state", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	s.writeState(w)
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
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))
	category := strings.TrimSpace(r.URL.Query().Get("category"))

	type MerchantItem struct {
		MerchantID      string  `json:"merchant_id"`
		Name            string  `json:"name"`
		Category        string  `json:"category"`
		Rating          float64 `json:"rating"`
		ReturnRate      float64 `json:"return_rate"`
		Orders          int64   `json:"orders"`
		Approvals       int64   `json:"approvals"`
		AcceptedOffers  int64   `json:"accepted_offers"`
		ObservedAccept  float64 `json:"observed_accept"`
		TargetMinAccept int     `json:"target_min_accept"`
		TargetMaxAccept int     `json:"target_max_accept"`
		FinancedAmount  int64   `json:"financed_amount"`
		LiveIncome      int64   `json:"live_income"`
		MDRIncome       int64   `json:"mdr_income"`
		State           string  `json:"state"`
	}

	if s.lendingPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		whereClauses := []string{"1=1"}
		var args []any
		argIdx := 1

		if search != "" {
			whereClauses = append(whereClauses, fmt.Sprintf("(m.id ILIKE $%d OR m.name ILIKE $%d)", argIdx, argIdx))
			args = append(args, "%"+search+"%")
			argIdx++
		}
		if category != "" && category != "ALL" {
			whereClauses = append(whereClauses, fmt.Sprintf("m.category = $%d", argIdx))
			args = append(args, category)
			argIdx++
		}
		whereSQL := strings.Join(whereClauses, " AND ")

		var total int
		_ = s.lendingPool.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM merchants m WHERE %s", whereSQL), args...).Scan(&total)

		querySQL := fmt.Sprintf(`
			SELECT m.id, m.name, m.category, m.rating, m.return_rate,
			       COALESCE(ord_agg.cnt, 0) as orders_cnt,
			       COALESCE(off_agg.cnt, 0) as approvals_cnt,
			       COALESCE(loan_agg.cnt, 0) as loans_cnt,
			       COALESCE(loan_agg.principal_sum, 0) as financed_amt,
			       COALESCE(loan_agg.mdr_sum, 0) as mdr_amt
			FROM merchants m
			LEFT JOIN (SELECT merchant_id, COUNT(*) as cnt FROM orders GROUP BY merchant_id) ord_agg ON ord_agg.merchant_id = m.id
			LEFT JOIN (SELECT o.merchant_id, COUNT(*) as cnt FROM offers off JOIN orders o ON o.order_id = off.order_id GROUP BY o.merchant_id) off_agg ON off_agg.merchant_id = m.id
			LEFT JOIN (SELECT merchant_id, COUNT(*) as cnt, SUM(principal) as principal_sum, SUM(mdr) as mdr_sum FROM loans GROUP BY merchant_id) loan_agg ON loan_agg.merchant_id = m.id
			WHERE %s
			ORDER BY m.id ASC
			LIMIT $%d OFFSET $%d
		`, whereSQL, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := s.lendingPool.Query(ctx, querySQL, args...)
		if err == nil {
			defer rows.Close()
			var items []MerchantItem
			for rows.Next() {
				var mi MerchantItem
				var approvalsCount, financed, mdrAmt int64
				if err := rows.Scan(&mi.MerchantID, &mi.Name, &mi.Category, &mi.Rating, &mi.ReturnRate,
					&mi.Orders, &approvalsCount, &mi.AcceptedOffers, &financed, &mdrAmt); err == nil {
					mi.Approvals = approvalsCount
					mi.FinancedAmount = financed
					mi.MDRIncome = mdrAmt
					mi.LiveIncome = financed - mdrAmt
					mi.State = "RUNNING"
					mi.TargetMinAccept = 30
					mi.TargetMaxAccept = 60
					if mi.Approvals > 0 {
						mi.ObservedAccept = float64(mi.AcceptedOffers) / float64(mi.Approvals) * 100.0
					} else if mi.Orders > 0 {
						mi.ObservedAccept = float64(mi.AcceptedOffers) / float64(mi.Orders) * 100.0
					}
					s.state.mu.RLock()
					if existing, ok := s.state.Shops[mi.MerchantID]; ok {
						mi.State = existing.State
						if existing.TargetMinAccept > 0 {
							mi.TargetMinAccept = existing.TargetMinAccept
							mi.TargetMaxAccept = existing.TargetMaxAccept
						}
					}
					s.state.mu.RUnlock()
					items = append(items, mi)
				}
			}

			w.Header().Set("Content-Type", "application/json")
			if items == nil {
				items = make([]MerchantItem, 0)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page":  page,
				"limit": limit,
				"total": total,
				"shops": items,
			})
			return
		}
	}

	// In-memory fallback
	s.state.mu.RLock()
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
	shopsSlice := filtered[start:end]
	s.state.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	if shopsSlice == nil {
		shopsSlice = make([]*MerchantStats, 0)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"page":  page,
		"limit": limit,
		"total": total,
		"shops": shopsSlice,
	})
}

func (s *Server) handleMerchantDetails(w http.ResponseWriter, r *http.Request) {
	merchantID := r.PathValue("id")
	if merchantID == "" {
		http.Error(w, "missing merchant id", http.StatusBadRequest)
		return
	}

	if s.lendingPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		var name, category string
		var rating, returnRate float64
		var createdAt time.Time
		err := s.lendingPool.QueryRow(ctx, `
			SELECT name, category, rating, return_rate, created_at
			FROM merchants
			WHERE id = $1
		`, merchantID).Scan(&name, &category, &rating, &returnRate, &createdAt)
		if err == nil {
			var ordersCount, offersCount, loansCount, financedAmount, mdrEarned int64
			_ = s.lendingPool.QueryRow(ctx, `SELECT COUNT(*) FROM orders WHERE merchant_id = $1`, merchantID).Scan(&ordersCount)
			_ = s.lendingPool.QueryRow(ctx, `SELECT COUNT(*) FROM offers off JOIN orders o ON o.order_id = off.order_id WHERE o.merchant_id = $1`, merchantID).Scan(&offersCount)
			_ = s.lendingPool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(principal), 0), COALESCE(SUM(mdr), 0) FROM loans WHERE merchant_id = $1`, merchantID).Scan(&loansCount, &financedAmount, &mdrEarned)

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"merchant": map[string]any{
					"id":              merchantID,
					"merchant_id":     merchantID,
					"name":            name,
					"category":        category,
					"rating":          rating,
					"return_rate":     returnRate,
					"orders":          ordersCount,
					"orders_count":    ordersCount,
					"approvals":       offersCount,
					"approvals_count": offersCount,
					"loans":           loansCount,
					"loans_count":     loansCount,
					"accepted_offers": loansCount,
					"financed_amount": financedAmount,
					"mdr_income":      mdrEarned,
					"live_income":     financedAmount - mdrEarned,
					"created_at":      createdAt,
				},
			})
			return
		}
	}

	s.state.mu.RLock()
	m, ok := s.state.Shops[merchantID]
	s.state.mu.RUnlock()
	if !ok {
		http.Error(w, "merchant not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"merchant": m})
}

// merchantParam reads the merchant filter. The dashboard sends merchant_id; merchant is the older name.
func merchantParam(r *http.Request) string {
	q := r.URL.Query()
	if v := strings.TrimSpace(q.Get("merchant_id")); v != "" {
		return v
	}
	return strings.TrimSpace(q.Get("merchant"))
}

func (s *Server) handleOrders(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	merchantFilter := merchantParam(r)

	if s.lendingPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		whereClauses := []string{"1=1"}
		var args []any
		argIdx := 1

		if search != "" {
			whereClauses = append(whereClauses, fmt.Sprintf("(o.order_id ILIKE $%d OR o.customer_id ILIKE $%d)", argIdx, argIdx))
			args = append(args, "%"+search+"%")
			argIdx++
		}
		if statusFilter != "" && statusFilter != "ALL" {
			whereClauses = append(whereClauses, fmt.Sprintf("o.status = $%d", argIdx))
			args = append(args, statusFilter)
			argIdx++
		}
		if merchantFilter != "" {
			whereClauses = append(whereClauses, fmt.Sprintf("o.merchant_id = $%d", argIdx))
			args = append(args, merchantFilter)
			argIdx++
		}

		whereSQL := strings.Join(whereClauses, " AND ")

		var total int
		countSQL := fmt.Sprintf("SELECT COUNT(*) FROM orders o WHERE %s", whereSQL)
		_ = s.lendingPool.QueryRow(ctx, countSQL, args...).Scan(&total)

		orderSQL := fmt.Sprintf(`
			SELECT o.id, o.order_id, o.merchant_id, o.customer_id, o.amount, o.status, o.created_at,
			       l.id, l.state
			FROM orders o
			LEFT JOIN loans l ON l.order_id = o.order_id
			WHERE %s
			ORDER BY o.created_at DESC
			LIMIT $%d OFFSET $%d
		`, whereSQL, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := s.lendingPool.Query(ctx, orderSQL, args...)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		type OrderItem struct {
			ID              int64     `json:"id"`
			OrderID         string    `json:"order_id"`
			MerchantID      string    `json:"merchant_id"`
			CustomerID      string    `json:"customer_id"`
			Amount          int64     `json:"amount"`
			Status          string    `json:"status"`
			DecisionOutcome string    `json:"decision_outcome"`
			DecisionScore   float64   `json:"decision_score"`
			FailureReason   string    `json:"failure_reason"`
			LoanID          *int64    `json:"loan_id,omitempty"`
			LoanState       string    `json:"loan_state,omitempty"`
			CreatedAt       time.Time `json:"created_at"`
		}

		var items []OrderItem
		var orderIDs []string
		for rows.Next() {
			var it OrderItem
			var loanID *int64
			var loanState *string
			if err := rows.Scan(&it.ID, &it.OrderID, &it.MerchantID, &it.CustomerID, &it.Amount, &it.Status, &it.CreatedAt, &loanID, &loanState); err == nil {
				it.LoanID = loanID
				if loanState != nil {
					it.LoanState = *loanState
				}
				items = append(items, it)
				orderIDs = append(orderIDs, it.OrderID)
			}
		}

		// Enrich from decision_db if available
		if s.decisionPool != nil && len(orderIDs) > 0 {
			decRows, decErr := s.decisionPool.Query(ctx, `
				SELECT order_id, score, outcome, reasons_json
				FROM decisions
				WHERE order_id = ANY($1)
			`, orderIDs)
			if decErr == nil {
				defer decRows.Close()
				decMap := make(map[string]struct {
					Score   int
					Outcome string
					Reasons []string
				})
				for decRows.Next() {
					var oID string
					var score int
					var outcome string
					var reasonsRaw []byte
					if err := decRows.Scan(&oID, &score, &outcome, &reasonsRaw); err == nil {
						var reasons []string
						_ = json.Unmarshal(reasonsRaw, &reasons)
						decMap[oID] = struct {
							Score   int
							Outcome string
							Reasons []string
						}{Score: score, Outcome: outcome, Reasons: reasons}
					}
				}
				for i := range items {
					if d, ok := decMap[items[i].OrderID]; ok {
						items[i].DecisionOutcome = d.Outcome
						items[i].DecisionScore = float64(d.Score)
						if len(d.Reasons) > 0 {
							items[i].FailureReason = strings.Join(d.Reasons, ", ")
						}
					}
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if items == nil {
			items = make([]OrderItem, 0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"orders": items,
			"total":  total,
			"page":   page,
			"limit":  limit,
		})
		return
	}

	// In-memory fallback
	s.state.mu.RLock()
	var allOrders []RecentOrder
	for _, j := range s.state.Orders {
		if search == "" || strings.Contains(strings.ToLower(j.OrderID), strings.ToLower(search)) || strings.Contains(strings.ToLower(j.CustomerID), strings.ToLower(search)) {
			if statusFilter == "" || statusFilter == "ALL" || j.Status == statusFilter {
				allOrders = append(allOrders, RecentOrder{
					ID:         j.OrderID,
					MerchantID: j.MerchantID,
					CustomerID: j.CustomerID,
					Amount:     j.Amount.Paise(),
					Status:     j.Status,
					CreatedAt:  j.CreatedAt,
				})
			}
		}
	}
	s.state.mu.RUnlock()

	total := len(allOrders)
	start := (page - 1) * limit
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}

	w.Header().Set("Content-Type", "application/json")
	var resultSlice []RecentOrder
	if start < end {
		resultSlice = allOrders[start:end]
	} else {
		resultSlice = []RecentOrder{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"orders": resultSlice,
		"total":  total,
		"page":   page,
		"limit":  limit,
	})
}

// loanPostingPatterns returns LIKE patterns for the idempotency keys of all ledger postings
// of a loan: the loan's own ("loan_<id>:...") and those of its installments ("inst_<id>:...").
func (s *Server) loanPostingPatterns(ctx context.Context, loanID int64) []string {
	patterns := []string{fmt.Sprintf(`loan\_%d:%%`, loanID)}
	rows, err := s.lendingPool.Query(ctx, `SELECT id FROM installments WHERE loan_id = $1 ORDER BY seq`, loanID)
	if err != nil {
		return patterns
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			patterns = append(patterns, fmt.Sprintf(`inst\_%d:%%`, id))
		}
	}
	return patterns
}

func (s *Server) handleOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("order_id")

	// 1. Try DB lookup first if lendingPool is available
	if s.lendingPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		var oID, mID, cID, status string
		var amount int64
		var createdAt time.Time
		err := s.lendingPool.QueryRow(ctx, `
			SELECT order_id, merchant_id, customer_id, amount, status, created_at
			FROM orders
			WHERE order_id = $1
		`, orderID).Scan(&oID, &mID, &cID, &amount, &status, &createdAt)
		if err == nil {
			journey := &OrderJourney{
				OrderID:    oID,
				MerchantID: mID,
				CustomerID: cID,
				Amount:     money.FromPaise(amount),
				Status:     status,
				CreatedAt:  createdAt,
				Timeline:   []string{fmt.Sprintf("[%s] Application submitted: %d paise", createdAt.Format("15:04:05"), amount)},
			}

			// Decision lookup from decision_db
			if s.decisionPool != nil {
				var score int
				var outcome string
				var reasonsRaw []byte
				var decCreatedAt time.Time
				if decErr := s.decisionPool.QueryRow(ctx, `
					SELECT score, outcome, reasons_json, created_at
					FROM decisions
					WHERE order_id = $1
				`, orderID).Scan(&score, &outcome, &reasonsRaw, &decCreatedAt); decErr == nil {
					journey.DecisionOutcome = outcome
					journey.DecisionScore = score
					var reasons []string
					_ = json.Unmarshal(reasonsRaw, &reasons)
					reasonStr := strings.Join(reasons, ", ")
					journey.Timeline = append(journey.Timeline, fmt.Sprintf("[%s] Decision: %s (score: %.2f, reasons: %s)",
						decCreatedAt.Format("15:04:05"), outcome, float64(score)/100.0, reasonStr))
				}
			}

			// Loan lookup from lending_db
			var loanID int64
			var loanState string
			var disbursedAt *time.Time
			var principal, mdr int64
			var tenor int
			if loanErr := s.lendingPool.QueryRow(ctx, `
				SELECT id, state, disbursed_at, principal, mdr, tenor_months
				FROM loans
				WHERE order_id = $1
			`, orderID).Scan(&loanID, &loanState, &disbursedAt, &principal, &mdr, &tenor); loanErr == nil {
				journey.LoanID = loanID
				journey.LoanState = loanState
				ts := createdAt
				if disbursedAt != nil {
					ts = *disbursedAt
				}
				journey.Timeline = append(journey.Timeline, fmt.Sprintf("[%s] Loan #%d funded (%s, tenor: %dm): %d paise (MDR: %d)",
					ts.Format("15:04:05"), loanID, loanState, tenor, principal, mdr))

				// Postings lookup from ledger_db
				if s.ledgerPool != nil {
					postRows, pErr := s.ledgerPool.Query(ctx, `
						SELECT p.idempotency_key, p.description, a.account_type, a.owner_id, e.debit, e.credit
						FROM postings p
						JOIN entries e ON e.posting_id = p.id
						JOIN accounts a ON a.id = e.account_id
						WHERE p.idempotency_key LIKE ANY($1)
						ORDER BY p.id ASC, e.id ASC
					`, s.loanPostingPatterns(ctx, loanID))
					if pErr == nil {
						defer postRows.Close()
						var postKeys []string // keeps posting order, which a map would lose
						postMap := make(map[string][]string)
						for postRows.Next() {
							var key, desc, accType, ownerID string
							var debit, credit int64
							if err := postRows.Scan(&key, &desc, &accType, &ownerID, &debit, &credit); err == nil {
								entryStr := fmt.Sprintf("%s (%s): Dr %d / Cr %d", accType, ownerID, debit, credit)
								if _, seen := postMap[key]; !seen {
									postKeys = append(postKeys, key)
								}
								postMap[key] = append(postMap[key], entryStr)
							}
						}
						for _, k := range postKeys {
							journey.Postings = append(journey.Postings, fmt.Sprintf("%s: [%s]", k, strings.Join(postMap[k], "; ")))
						}
					}
				}
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(journey)
			return
		}
	}

	// Fallback to in-memory state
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

func (s *Server) handleLoans(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	stateFilter := strings.TrimSpace(r.URL.Query().Get("state"))
	merchantFilter := merchantParam(r)
	customerFilter := strings.TrimSpace(r.URL.Query().Get("customer"))

	type LoanItem struct {
		ID                 int64      `json:"id"`
		OrderID            string     `json:"order_id"`
		CustomerID         string     `json:"customer_id"`
		MerchantID         string     `json:"merchant_id"`
		Principal          int64      `json:"principal"`
		DownPayment        int64      `json:"down_payment"`
		MDR                int64      `json:"mdr"`
		Tier               int        `json:"tier"`
		FreeDays           int        `json:"free_days"`
		FreeEndDate        time.Time  `json:"free_end_date"`
		AnnualRateBps      int        `json:"annual_rate_bps"`
		TenorMonths        int        `json:"tenor_months"`
		State              string     `json:"state"`
		OutstandingBalance int64      `json:"outstanding_balance"`
		PaidAmount         int64      `json:"paid_amount"`
		DisbursedAt        *time.Time `json:"disbursed_at,omitempty"`
		CreatedAt          time.Time  `json:"created_at"`
	}

	if s.lendingPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		whereClauses := []string{"1=1"}
		var args []any
		argIdx := 1

		if search != "" {
			if idNum, err := strconv.ParseInt(search, 10, 64); err == nil {
				whereClauses = append(whereClauses, fmt.Sprintf("(l.id = $%d OR l.order_id ILIKE $%d OR l.customer_id ILIKE $%d)", argIdx, argIdx+1, argIdx+1))
				args = append(args, idNum, "%"+search+"%")
				argIdx += 2
			} else {
				whereClauses = append(whereClauses, fmt.Sprintf("(l.order_id ILIKE $%d OR l.customer_id ILIKE $%d OR l.merchant_id ILIKE $%d)", argIdx, argIdx, argIdx))
				args = append(args, "%"+search+"%")
				argIdx++
			}
		}
		if stateFilter != "" && stateFilter != "ALL" {
			whereClauses = append(whereClauses, fmt.Sprintf("l.state = $%d", argIdx))
			args = append(args, stateFilter)
			argIdx++
		}
		if merchantFilter != "" {
			whereClauses = append(whereClauses, fmt.Sprintf("l.merchant_id = $%d", argIdx))
			args = append(args, merchantFilter)
			argIdx++
		}
		if customerFilter != "" {
			whereClauses = append(whereClauses, fmt.Sprintf("l.customer_id = $%d", argIdx))
			args = append(args, customerFilter)
			argIdx++
		}

		whereSQL := strings.Join(whereClauses, " AND ")

		var total int
		countSQL := fmt.Sprintf("SELECT COUNT(*) FROM loans l WHERE %s", whereSQL)
		_ = s.lendingPool.QueryRow(ctx, countSQL, args...).Scan(&total)

		loanSQL := fmt.Sprintf(`
			SELECT l.id, l.order_id, l.customer_id, l.merchant_id, l.principal, l.down_payment, l.mdr,
			       l.tier, l.free_days, l.free_end_date, l.annual_rate_bps, l.tenor_months, l.state,
			       l.disbursed_at, l.created_at,
			       COALESCE((SELECT SUM(p.amount) FROM installments i JOIN payments p ON p.installment_id = i.id WHERE i.loan_id = l.id), 0)::bigint as paid_amount,
			       (`+lending.OutstandingPrincipalSQL+`)::bigint as outstanding
			FROM loans l
			WHERE %s
			ORDER BY l.id DESC
			LIMIT $%d OFFSET $%d
		`, whereSQL, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := s.lendingPool.Query(ctx, loanSQL, args...)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var items []LoanItem
		for rows.Next() {
			var it LoanItem
			if err := rows.Scan(&it.ID, &it.OrderID, &it.CustomerID, &it.MerchantID, &it.Principal, &it.DownPayment, &it.MDR,
				&it.Tier, &it.FreeDays, &it.FreeEndDate, &it.AnnualRateBps, &it.TenorMonths, &it.State,
				&it.DisbursedAt, &it.CreatedAt, &it.PaidAmount, &it.OutstandingBalance); err == nil {
				items = append(items, it)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if items == nil {
			items = make([]LoanItem, 0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"loans": items,
			"total": total,
			"page":  page,
			"limit": limit,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"loans": []LoanItem{},
		"total": 0,
		"page":  page,
		"limit": limit,
	})
}

func (s *Server) handleLoanDetails(w http.ResponseWriter, r *http.Request) {
	loanIDStr := r.PathValue("id")
	loanID, err := strconv.ParseInt(loanIDStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid loan id", http.StatusBadRequest)
		return
	}

	if s.lendingPool == nil {
		http.Error(w, "database pool unavailable", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	type InstallmentRow struct {
		ID             int64     `json:"id"`
		Seq            int       `json:"seq"`
		DueDate        time.Time `json:"due_date"`
		PrincipalDue   int64     `json:"principal_due"`
		InterestDue    int64     `json:"interest_due"`
		Status         string    `json:"status"`
		LateFeeCharged bool      `json:"late_fee_charged"`
	}

	type PaymentRow struct {
		ID            int64     `json:"id"`
		InstallmentID int64     `json:"installment_id"`
		Attempt       int       `json:"attempt"`
		Amount        int64     `json:"amount"`
		CreatedAt     time.Time `json:"created_at"`
	}

	type ReturnRow struct {
		ID               int64     `json:"id"`
		ReturnID         string    `json:"return_id"`
		Amount           int64     `json:"amount"`
		PrincipalReduced int64     `json:"principal_reduced"`
		ExcessRefund     int64     `json:"excess_refund"`
		CreatedAt        time.Time `json:"created_at"`
	}

	type LedgerPostingRow struct {
		ID             int64     `json:"id"`
		IdempotencyKey string    `json:"idempotency_key"`
		Description    string    `json:"description"`
		CreatedAt      time.Time `json:"created_at"`
		Entries        []any     `json:"entries"`
	}

	// 1. Query loan
	var orderID, custID, merchID, state string
	var principal, downPayment, mdr int64
	var tier, freeDays, annualRateBps, tenorMonths int
	var freeEndDate, createdAt time.Time
	var disbursedAt *time.Time
	err = s.lendingPool.QueryRow(ctx, `
		SELECT order_id, customer_id, merchant_id, principal, down_payment, mdr,
		       tier, free_days, free_end_date, annual_rate_bps, tenor_months, state,
		       disbursed_at, created_at
		FROM loans
		WHERE id = $1
	`, loanID).Scan(&orderID, &custID, &merchID, &principal, &downPayment, &mdr,
		&tier, &freeDays, &freeEndDate, &annualRateBps, &tenorMonths, &state,
		&disbursedAt, &createdAt)
	if err != nil {
		http.Error(w, "loan not found", http.StatusNotFound)
		return
	}

	timeline := []string{
		fmt.Sprintf("[%s] Loan #%d created for Order %s (%d paise, Tier %d)",
			createdAt.Format("15:04:05"), loanID, orderID, principal, tier),
	}
	if disbursedAt != nil {
		timeline = append(timeline, fmt.Sprintf("[%s] Loan funded and disbursed to merchant %s (MDR: %d paise)",
			disbursedAt.Format("15:04:05"), merchID, mdr))
	}

	// 2. Query installments
	var installments []InstallmentRow
	var instIDs []int64
	instRows, iErr := s.lendingPool.Query(ctx, `
		SELECT id, seq, due_date, principal_due, interest_due, status, late_fee_charged
		FROM installments
		WHERE loan_id = $1
		ORDER BY seq ASC
	`, loanID)
	if iErr == nil {
		defer instRows.Close()
		for instRows.Next() {
			var ir InstallmentRow
			if err := instRows.Scan(&ir.ID, &ir.Seq, &ir.DueDate, &ir.PrincipalDue, &ir.InterestDue, &ir.Status, &ir.LateFeeCharged); err == nil {
				installments = append(installments, ir)
				instIDs = append(instIDs, ir.ID)
			}
		}
	}

	// 3. Query payments
	var payments []PaymentRow
	var totalPaid int64
	if len(instIDs) > 0 {
		pRows, pErr := s.lendingPool.Query(ctx, `
			SELECT id, installment_id, attempt, amount, created_at
			FROM payments
			WHERE installment_id = ANY($1)
			ORDER BY created_at ASC
		`, instIDs)
		if pErr == nil {
			defer pRows.Close()
			for pRows.Next() {
				var pr PaymentRow
				if err := pRows.Scan(&pr.ID, &pr.InstallmentID, &pr.Attempt, &pr.Amount, &pr.CreatedAt); err == nil {
					payments = append(payments, pr)
					totalPaid += pr.Amount
					timeline = append(timeline, fmt.Sprintf("[%s] Payment received: %d paise on Installment #%d (attempt %d)",
						pr.CreatedAt.Format("15:04:05"), pr.Amount, pr.InstallmentID, pr.Attempt))
				}
			}
		}
	}

	// 4. Query returns
	var returns []ReturnRow
	rRows, rErr := s.lendingPool.Query(ctx, `
		SELECT id, return_id, amount, principal_reduced, excess_refund, created_at
		FROM returns
		WHERE loan_id = $1
		ORDER BY created_at ASC
	`, loanID)
	if rErr == nil {
		defer rRows.Close()
		for rRows.Next() {
			var rr ReturnRow
			if err := rRows.Scan(&rr.ID, &rr.ReturnID, &rr.Amount, &rr.PrincipalReduced, &rr.ExcessRefund, &rr.CreatedAt); err == nil {
				returns = append(returns, rr)
				timeline = append(timeline, fmt.Sprintf("[%s] Return processed %s: %d paise (principal reduced: %d, refund: %d)",
					rr.CreatedAt.Format("15:04:05"), rr.ReturnID, rr.Amount, rr.PrincipalReduced, rr.ExcessRefund))
			}
		}
	}

	// 5. Query ledger postings from ledger_db
	var postings []LedgerPostingRow
	if s.ledgerPool != nil {
		lpRows, lpErr := s.ledgerPool.Query(ctx, `
			SELECT p.id, p.idempotency_key, p.description, p.created_at,
			       COALESCE((SELECT json_agg(json_build_object(
			           'account_type', a.account_type,
			           'owner_id', a.owner_id,
			           'debit', e.debit,
			           'credit', e.credit
			       )) FROM entries e JOIN accounts a ON a.id = e.account_id WHERE e.posting_id = p.id), '[]'::json)
			FROM postings p
			WHERE p.idempotency_key LIKE ANY($1)
			ORDER BY p.id ASC
		`, s.loanPostingPatterns(ctx, loanID))
		if lpErr == nil {
			defer lpRows.Close()
			for lpRows.Next() {
				var lpr LedgerPostingRow
				var rawEntries []byte
				if err := lpRows.Scan(&lpr.ID, &lpr.IdempotencyKey, &lpr.Description, &lpr.CreatedAt, &rawEntries); err == nil {
					_ = json.Unmarshal(rawEntries, &lpr.Entries)
					postings = append(postings, lpr)
				}
			}
		}
	}

	// 6. Query decision details if decision_db available
	var decisionData map[string]any
	if s.decisionPool != nil {
		var score int
		var outcome string
		var reasonsRaw []byte
		var decCreatedAt time.Time
		if dErr := s.decisionPool.QueryRow(ctx, `
			SELECT score, outcome, reasons_json, created_at
			FROM decisions
			WHERE order_id = $1
		`, orderID).Scan(&score, &outcome, &reasonsRaw, &decCreatedAt); dErr == nil {
			var reasons []string
			_ = json.Unmarshal(reasonsRaw, &reasons)
			decisionData = map[string]any{
				"score":      float64(score) / 100.0,
				"outcome":    outcome,
				"reasons":    reasons,
				"created_at": decCreatedAt,
			}
		}
	}

	var bal int64
	if err := s.lendingPool.QueryRow(ctx, `SELECT (`+lending.OutstandingPrincipalSQL+`)::bigint FROM loans l WHERE l.id = $1`, loanID).Scan(&bal); err != nil {
		http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if installments == nil {
		installments = make([]InstallmentRow, 0)
	}
	if payments == nil {
		payments = make([]PaymentRow, 0)
	}
	if returns == nil {
		returns = make([]ReturnRow, 0)
	}
	if postings == nil {
		postings = make([]LedgerPostingRow, 0)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"loan": map[string]any{
			"id":                  loanID,
			"order_id":            orderID,
			"customer_id":         custID,
			"merchant_id":         merchID,
			"principal":           principal,
			"down_payment":        downPayment,
			"mdr":                 mdr,
			"tier":                tier,
			"free_days":           freeDays,
			"free_end_date":       freeEndDate,
			"annual_rate_bps":     annualRateBps,
			"tenor_months":        tenorMonths,
			"state":               state,
			"outstanding_balance": bal,
			"paid_amount":         totalPaid,
			"disbursed_at":        disbursedAt,
			"created_at":          createdAt,
		},
		"decision":     decisionData,
		"installments": installments,
		"payments":     payments,
		"returns":      returns,
		"postings":     postings,
		"timeline":     timeline,
	})
}

func (s *Server) handleCustomers(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	search := strings.TrimSpace(r.URL.Query().Get("search"))

	type CustomerItem struct {
		ID             string    `json:"id"`
		Mobile         string    `json:"mobile"`
		MonthlyIncome  int64     `json:"monthly_income"`
		EmploymentType string    `json:"employment_type"`
		DateOfBirth    string    `json:"date_of_birth"`
		Exposure       int64     `json:"exposure"`
		LoansCount     int       `json:"loans_count"`
		OrdersCount    int       `json:"orders_count"`
		CreatedAt      time.Time `json:"created_at"`
	}

	if s.identityPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		whereClauses := []string{"1=1"}
		var args []any
		argIdx := 1

		if search != "" {
			whereClauses = append(whereClauses, fmt.Sprintf("(c.id ILIKE $%d OR c.mobile ILIKE $%d)", argIdx, argIdx))
			args = append(args, "%"+search+"%")
			argIdx++
		}
		whereSQL := strings.Join(whereClauses, " AND ")

		var total int
		_ = s.identityPool.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM customers c WHERE %s", whereSQL), args...).Scan(&total)

		querySQL := fmt.Sprintf(`
			SELECT c.id, c.mobile, c.monthly_income, c.employment_type, COALESCE(c.date_of_birth::text, ''), c.created_at
			FROM customers c
			WHERE %s
			ORDER BY c.created_at DESC
			LIMIT $%d OFFSET $%d
		`, whereSQL, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := s.identityPool.Query(ctx, querySQL, args...)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var items []CustomerItem
		var custIDs []string
		for rows.Next() {
			var ci CustomerItem
			if err := rows.Scan(&ci.ID, &ci.Mobile, &ci.MonthlyIncome, &ci.EmploymentType, &ci.DateOfBirth, &ci.CreatedAt); err == nil {
				items = append(items, ci)
				custIDs = append(custIDs, ci.ID)
			}
		}

		// Enrich exposure from lending_db if available
		if s.lendingPool != nil && len(custIDs) > 0 {
			expRows, eErr := s.lendingPool.Query(ctx, `
				SELECT customer_id, outstanding_principal
				FROM customer_exposure
				WHERE customer_id = ANY($1)
			`, custIDs)
			if eErr == nil {
				defer expRows.Close()
				expMap := make(map[string]int64)
				for expRows.Next() {
					var cid string
					var p int64
					if err := expRows.Scan(&cid, &p); err == nil {
						expMap[cid] = p
					}
				}
				for i := range items {
					items[i].Exposure = expMap[items[i].ID]
				}
			}

			// Loan counts
			cntRows, cErr := s.lendingPool.Query(ctx, `
				SELECT customer_id, COUNT(*)
				FROM loans
				WHERE customer_id = ANY($1)
				GROUP BY customer_id
			`, custIDs)
			if cErr == nil {
				defer cntRows.Close()
				cntMap := make(map[string]int)
				for cntRows.Next() {
					var cid string
					var cnt int
					if err := cntRows.Scan(&cid, &cnt); err == nil {
						cntMap[cid] = cnt
					}
				}
				for i := range items {
					items[i].LoansCount = cntMap[items[i].ID]
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if items == nil {
			items = make([]CustomerItem, 0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"customers": items,
			"total":     total,
			"page":      page,
			"limit":     limit,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"customers": []CustomerItem{},
		"total":     0,
		"page":      page,
		"limit":     limit,
	})
}

func (s *Server) handleCustomerDetails(w http.ResponseWriter, r *http.Request) {
	custID := r.PathValue("id")
	if custID == "" {
		http.Error(w, "missing customer id", http.StatusBadRequest)
		return
	}

	if s.identityPool == nil {
		http.Error(w, "identity database pool unavailable", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	var mobile, empType, dob string
	var income int64
	var createdAt time.Time
	err := s.identityPool.QueryRow(ctx, `
		SELECT mobile, monthly_income, employment_type, COALESCE(date_of_birth::text, ''), created_at
		FROM customers
		WHERE id = $1
	`, custID).Scan(&mobile, &income, &empType, &dob, &createdAt)
	if err != nil {
		http.Error(w, "customer not found", http.StatusNotFound)
		return
	}

	// Consents
	var consents []map[string]any
	cRows, cErr := s.identityPool.Query(ctx, `
		SELECT purpose, text_version, ts, created_at
		FROM consents
		WHERE customer_id = $1
		ORDER BY created_at DESC
	`, custID)
	if cErr == nil {
		defer cRows.Close()
		for cRows.Next() {
			var pur, ver string
			var ts int64
			var ca time.Time
			if err := cRows.Scan(&pur, &ver, &ts, &ca); err == nil {
				consents = append(consents, map[string]any{
					"purpose":      pur,
					"text_version": ver,
					"ts":           ts,
					"created_at":   ca,
				})
			}
		}
	}

	// Exposure & Loans from lending_db
	var exposure int64
	var loans []map[string]any
	if s.lendingPool != nil {
		_ = s.lendingPool.QueryRow(ctx, `SELECT outstanding_principal FROM customer_exposure WHERE customer_id = $1`, custID).Scan(&exposure)

		lRows, lErr := s.lendingPool.Query(ctx, `
			SELECT l.id, l.order_id, l.merchant_id, l.principal, l.state, l.tier, l.free_days, l.tenor_months, l.created_at,
			       (`+lending.OutstandingPrincipalSQL+`)::bigint
			FROM loans l
			WHERE l.customer_id = $1
			ORDER BY l.id DESC
		`, custID)
		if lErr == nil {
			defer lRows.Close()
			for lRows.Next() {
				var lid int64
				var oid, mid, st string
				var princ, outstanding int64
				var tr, fd, tm int
				var lca time.Time
				if err := lRows.Scan(&lid, &oid, &mid, &princ, &st, &tr, &fd, &tm, &lca, &outstanding); err == nil {
					loans = append(loans, map[string]any{
						"id":                  lid,
						"order_id":            oid,
						"merchant_id":         mid,
						"principal":           princ,
						"state":               st,
						"tier":                tr,
						"free_days":           fd,
						"tenor_months":        tm,
						"created_at":          lca,
						"outstanding_balance": outstanding,
					})
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if consents == nil {
		consents = make([]map[string]any, 0)
	}
	if loans == nil {
		loans = make([]map[string]any, 0)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"customer": map[string]any{
			"id":              custID,
			"mobile":          mobile,
			"monthly_income":  income,
			"employment_type": empType,
			"date_of_birth":   dob,
			"exposure":        exposure,
			"created_at":      createdAt,
		},
		"consents": consents,
		"loans":    loans,
	})
}

func (s *Server) handleRepayments(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	search := strings.TrimSpace(r.URL.Query().Get("search"))

	type RepaymentItem struct {
		ID            int64     `json:"id"`
		InstallmentID int64     `json:"installment_id"`
		LoanID        int64     `json:"loan_id"`
		Seq           int       `json:"seq"`
		Attempt       int       `json:"attempt"`
		Amount        int64     `json:"amount"`
		DueDate       time.Time `json:"due_date"`
		PrincipalDue  int64     `json:"principal_due"`
		InterestDue   int64     `json:"interest_due"`
		Status        string    `json:"status"`
		CreatedAt     time.Time `json:"created_at"`
	}

	if s.lendingPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		whereClauses := []string{"1=1"}
		var args []any
		argIdx := 1

		if search != "" {
			if idNum, err := strconv.ParseInt(search, 10, 64); err == nil {
				whereClauses = append(whereClauses, fmt.Sprintf("(i.loan_id = $%d OR p.installment_id = $%d OR p.id = $%d)", argIdx, argIdx, argIdx))
				args = append(args, idNum)
				argIdx++
			} else {
				// Repayments can only be searched by ID, so other text matches nothing.
				whereClauses = append(whereClauses, "FALSE")
			}
		}
		whereSQL := strings.Join(whereClauses, " AND ")

		var total int
		_ = s.lendingPool.QueryRow(ctx, fmt.Sprintf(`
			SELECT COUNT(*)
			FROM payments p
			JOIN installments i ON i.id = p.installment_id
			WHERE %s
		`, whereSQL), args...).Scan(&total)

		querySQL := fmt.Sprintf(`
			SELECT p.id, p.installment_id, i.loan_id, i.seq, p.attempt, p.amount,
			       i.due_date, i.principal_due, i.interest_due, i.status, p.created_at
			FROM payments p
			JOIN installments i ON i.id = p.installment_id
			WHERE %s
			ORDER BY p.created_at DESC
			LIMIT $%d OFFSET $%d
		`, whereSQL, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := s.lendingPool.Query(ctx, querySQL, args...)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var items []RepaymentItem
		for rows.Next() {
			var it RepaymentItem
			if err := rows.Scan(&it.ID, &it.InstallmentID, &it.LoanID, &it.Seq, &it.Attempt, &it.Amount,
				&it.DueDate, &it.PrincipalDue, &it.InterestDue, &it.Status, &it.CreatedAt); err == nil {
				items = append(items, it)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if items == nil {
			items = make([]RepaymentItem, 0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"repayments": items,
			"total":      total,
			"page":       page,
			"limit":      limit,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"repayments": []RepaymentItem{},
		"total":      0,
		"page":       page,
		"limit":      limit,
	})
}

func (s *Server) handleReturns(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	search := strings.TrimSpace(r.URL.Query().Get("search"))

	type ReturnItem struct {
		ID               int64     `json:"id"`
		ReturnID         string    `json:"return_id"`
		LoanID           int64     `json:"loan_id"`
		OrderID          string    `json:"order_id"`
		MerchantID       string    `json:"merchant_id"`
		CustomerID       string    `json:"customer_id"`
		Amount           int64     `json:"amount"`
		PrincipalReduced int64     `json:"principal_reduced"`
		ExcessRefund     int64     `json:"excess_refund"`
		Source           string    `json:"source"`
		CreatedAt        time.Time `json:"created_at"`
	}

	if s.lendingPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		whereClauses := []string{"1=1"}
		var args []any
		argIdx := 1

		if search != "" {
			if idNum, err := strconv.ParseInt(search, 10, 64); err == nil {
				whereClauses = append(whereClauses, fmt.Sprintf("(r.loan_id = $%d OR r.id = $%d)", argIdx, argIdx))
				args = append(args, idNum)
				argIdx++
			} else {
				whereClauses = append(whereClauses, fmt.Sprintf("(r.return_id ILIKE $%d OR l.order_id ILIKE $%d OR l.customer_id ILIKE $%d)", argIdx, argIdx, argIdx))
				args = append(args, "%"+search+"%")
				argIdx++
			}
		}
		whereSQL := strings.Join(whereClauses, " AND ")

		var total int
		_ = s.lendingPool.QueryRow(ctx, fmt.Sprintf(`
			SELECT COUNT(*)
			FROM returns r
			JOIN loans l ON l.id = r.loan_id
			WHERE %s
		`, whereSQL), args...).Scan(&total)

		querySQL := fmt.Sprintf(`
			SELECT r.id, r.return_id, r.loan_id, l.order_id, l.merchant_id, l.customer_id,
			       r.amount, r.principal_reduced, r.excess_refund, r.source, r.created_at
			FROM returns r
			JOIN loans l ON l.id = r.loan_id
			WHERE %s
			ORDER BY r.created_at DESC
			LIMIT $%d OFFSET $%d
		`, whereSQL, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := s.lendingPool.Query(ctx, querySQL, args...)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var items []ReturnItem
		for rows.Next() {
			var it ReturnItem
			if err := rows.Scan(&it.ID, &it.ReturnID, &it.LoanID, &it.OrderID, &it.MerchantID, &it.CustomerID,
				&it.Amount, &it.PrincipalReduced, &it.ExcessRefund, &it.Source, &it.CreatedAt); err == nil {
				items = append(items, it)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if items == nil {
			items = make([]ReturnItem, 0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"returns": items,
			"total":   total,
			"page":    page,
			"limit":   limit,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"returns": []ReturnItem{},
		"total":   0,
		"page":    page,
		"limit":   limit,
	})
}

func (s *Server) handleLedgerPostings(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	search := strings.TrimSpace(r.URL.Query().Get("search"))

	type EntryRow struct {
		AccountType string `json:"account_type"`
		OwnerID     string `json:"owner_id"`
		Debit       int64  `json:"debit"`
		Credit      int64  `json:"credit"`
	}

	type PostingItem struct {
		ID             int64      `json:"id"`
		IdempotencyKey string     `json:"idempotency_key"`
		Description    string     `json:"description"`
		CreatedAt      time.Time  `json:"created_at"`
		Entries        []EntryRow `json:"entries"`
	}

	if s.ledgerPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		whereClauses := []string{"1=1"}
		var args []any
		argIdx := 1

		if search != "" {
			if idNum, err := strconv.ParseInt(search, 10, 64); err == nil {
				whereClauses = append(whereClauses, fmt.Sprintf("(p.id = $%d OR p.idempotency_key ILIKE $%d)", argIdx, argIdx+1))
				args = append(args, idNum, "%"+search+"%")
				argIdx += 2
			} else {
				whereClauses = append(whereClauses, fmt.Sprintf("(p.idempotency_key ILIKE $%d OR p.description ILIKE $%d)", argIdx, argIdx))
				args = append(args, "%"+search+"%")
				argIdx++
			}
		}
		whereSQL := strings.Join(whereClauses, " AND ")

		var total int
		_ = s.ledgerPool.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM postings p WHERE %s", whereSQL), args...).Scan(&total)

		querySQL := fmt.Sprintf(`
			SELECT p.id, p.idempotency_key, p.description, p.created_at,
			       COALESCE((SELECT json_agg(json_build_object(
			           'account_type', a.account_type,
			           'owner_id', a.owner_id,
			           'debit', e.debit,
			           'credit', e.credit
			       )) FROM entries e JOIN accounts a ON a.id = e.account_id WHERE e.posting_id = p.id), '[]'::json)
			FROM postings p
			WHERE %s
			ORDER BY p.id DESC
			LIMIT $%d OFFSET $%d
		`, whereSQL, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := s.ledgerPool.Query(ctx, querySQL, args...)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var items []PostingItem
		for rows.Next() {
			var it PostingItem
			var rawEntries []byte
			if err := rows.Scan(&it.ID, &it.IdempotencyKey, &it.Description, &it.CreatedAt, &rawEntries); err == nil {
				_ = json.Unmarshal(rawEntries, &it.Entries)
				items = append(items, it)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if items == nil {
			items = make([]PostingItem, 0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"postings": items,
			"total":    total,
			"page":     page,
			"limit":    limit,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"postings": []PostingItem{},
		"total":    0,
		"page":     page,
		"limit":    limit,
	})
}

func (s *Server) handleLedgerAccounts(w http.ResponseWriter, r *http.Request) {
	if s.ledgerPool == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accounts": []any{}})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	rows, err := s.ledgerPool.Query(ctx, `
		SELECT a.account_type, COUNT(DISTINCT a.owner_id) as owners_count,
		       COALESCE(SUM(e.debit), 0) as total_debit,
		       COALESCE(SUM(e.credit), 0) as total_credit
		FROM accounts a
		LEFT JOIN entries e ON e.account_id = a.id
		GROUP BY a.account_type
		ORDER BY a.account_type ASC
	`)
	if err != nil {
		http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type AccountSummary struct {
		AccountType string `json:"account_type"`
		OwnersCount int    `json:"owners_count"`
		TotalDebit  int64  `json:"total_debit"`
		TotalCredit int64  `json:"total_credit"`
		NetBalance  int64  `json:"net_balance"`
	}

	var items []AccountSummary
	for rows.Next() {
		var it AccountSummary
		if err := rows.Scan(&it.AccountType, &it.OwnersCount, &it.TotalDebit, &it.TotalCredit); err == nil {
			it.NetBalance = it.TotalDebit - it.TotalCredit
			items = append(items, it)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if items == nil {
		items = make([]AccountSummary, 0)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"accounts": items})
}

func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	type PoolHealth struct {
		Name          string `json:"name"`
		Status        string `json:"status"` // "CONNECTED", "DISCONNECTED"
		TotalConns    int32  `json:"total_conns"`
		AcquiredConns int32  `json:"acquired_conns"`
		IdleConns     int32  `json:"idle_conns"`
		LatencyMs     int64  `json:"latency_ms"`
	}

	checkPool := func(name string, pool *pgxpool.Pool) PoolHealth {
		if pool == nil {
			return PoolHealth{Name: name, Status: "DISCONNECTED"}
		}
		start := time.Now()
		pCtx, pCancel := context.WithTimeout(ctx, 300*time.Millisecond)
		err := pool.Ping(pCtx)
		pCancel()
		lat := time.Since(start).Milliseconds()
		stat := pool.Stat()
		status := "CONNECTED"
		if err != nil {
			status = "DISCONNECTED"
		}
		return PoolHealth{
			Name:          name,
			Status:        status,
			TotalConns:    stat.TotalConns(),
			AcquiredConns: stat.AcquiredConns(),
			IdleConns:     stat.IdleConns(),
			LatencyMs:     lat,
		}
	}

	databases := []PoolHealth{
		checkPool("lending_db", s.lendingPool),
		checkPool("ledger_db", s.ledgerPool),
		checkPool("decision_db", s.decisionPool),
		checkPool("identity_db", s.identityPool),
		checkPool("bureau_db", s.bureauPool),
	}

	// Outbox backlogs
	var lendingOutbox, decisionOutbox int64
	if s.lendingPool != nil {
		_ = s.lendingPool.QueryRow(ctx, "SELECT COUNT(*) FROM outbox WHERE published_at IS NULL").Scan(&lendingOutbox)
	}
	if s.decisionPool != nil {
		_ = s.decisionPool.QueryRow(ctx, "SELECT COUNT(*) FROM outbox WHERE published_at IS NULL").Scan(&decisionOutbox)
	}

	s.state.mu.RLock()
	servicesCopy := make(map[string]ServiceHealth)
	for k, v := range s.state.Services {
		servicesCopy[k] = v
	}
	controlLogsCopy := make([]ControlLogEntry, len(s.state.ControlLogs))
	copy(controlLogsCopy, s.state.ControlLogs)
	clockSimTime := s.state.SimTime
	clockSpeed := s.state.ClockSpeed
	clockLag := s.state.CollectorLag
	clockPaused := s.state.ClockPaused
	intakeEnabled := s.state.IntakeEnabled
	s.state.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"databases": databases,
		"outbox": map[string]int64{
			"lending_db":  lendingOutbox,
			"decision_db": decisionOutbox,
			"total":       lendingOutbox + decisionOutbox,
		},
		"collector": map[string]any{
			"sim_time":    clockSimTime,
			"speed":       clockSpeed,
			"lag":         clockLag,
			"paused":      clockPaused,
			"intake_mode": intakeEnabled,
		},
		"services": servicesCopy,
		"logs":     controlLogsCopy,
	})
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

	s.writeState(w)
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
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":         job.ID,
		"job_id":     job.ID,
		"type":       job.Type,
		"status":     job.Status,
		"started_at": job.StartedAt,
		"params":     job.Params,
	})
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
		Duration    int    `json:"duration"`
		Rate        int    `json:"rate"`
		Seed        int    `json:"seed"`
		Scenario    string `json:"scenario"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}

	if req.DurationSec <= 0 && req.Duration > 0 {
		req.DurationSec = req.Duration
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

	if req.Scenario != "constant" && req.Scenario != "increasing" {
		http.Error(w, "scenario must be constant or increasing", http.StatusBadRequest)
		return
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
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":         job.ID,
		"job_id":     job.ID,
		"type":       job.Type,
		"status":     job.Status,
		"started_at": job.StartedAt,
		"params":     job.Params,
	})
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
	if !strings.HasPrefix(cleanPath, filepath.Clean(s.staticDir)+string(filepath.Separator)) {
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

func deriveDBURL(baseURL, targetDB string) string {
	switch targetDB {
	case "lending_db":
		if env := os.Getenv("LENDING_DB_URL"); env != "" {
			return env
		}
	case "ledger_db":
		if env := os.Getenv("LEDGER_DB_URL"); env != "" {
			return env
		}
	case "decision_db":
		if env := os.Getenv("DECISION_DB_URL"); env != "" {
			return env
		}
	case "identity_db":
		if env := os.Getenv("IDENTITY_DB_URL"); env != "" {
			return env
		}
	case "bureau_db":
		if env := os.Getenv("BUREAU_DB_URL"); env != "" {
			return env
		}
	}
	if baseURL == "" {
		return ""
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	u.Path = "/" + targetDB
	return u.String()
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
	adminToken := flag.String("admin-token", getEnv("ADMIN_TOKEN", ""), "admin authentication token")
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

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	state := NewOpsState()
	server := NewServer(state, *staticDir, *reportDir)
	server.SetDirectories(dataDir, binDir)

	// Connect PostgreSQL pools across all 5 databases
	if dbURL == "" {
		pgHost := getEnv("PGHOST", "localhost")
		pgPort := getEnv("PGPORT", "5432")
		dbURL = fmt.Sprintf("postgres://postgres:postgres@%s:%s/lending_db?sslmode=disable", pgHost, pgPort)
	}

	if dbURL != "" {
		lendingURL := deriveDBURL(dbURL, "lending_db")
		ledgerURL := deriveDBURL(dbURL, "ledger_db")
		decisionURL := deriveDBURL(dbURL, "decision_db")
		identityURL := deriveDBURL(dbURL, "identity_db")
		bureauURL := deriveDBURL(dbURL, "bureau_db")

		lPool, errL := pgxx.NewPool(ctx, pgxx.Config{URL: lendingURL, MaxConns: 5})
		ledPool, _ := pgxx.NewPool(ctx, pgxx.Config{URL: ledgerURL, MaxConns: 5})
		decPool, _ := pgxx.NewPool(ctx, pgxx.Config{URL: decisionURL, MaxConns: 5})
		idPool, _ := pgxx.NewPool(ctx, pgxx.Config{URL: identityURL, MaxConns: 5})
		burPool, _ := pgxx.NewPool(ctx, pgxx.Config{URL: bureauURL, MaxConns: 5})

		if errL == nil {
			server.SetAllDBPools(lPool, ledPool, decPool, idPool, burPool)
			_ = server.RefreshFromDB(ctx)
		} else {
			slog.Warn("could not connect to lending_db pool", "error", errL)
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
			cancel()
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
