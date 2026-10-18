// Deferra Ops Dashboard — Vanilla JS Frontend (Phase 11 & Phase 12 & Phase 13)

let currentPage = 1;
let currentSearch = "";
let currentJobId = null;
let jobPollInterval = null;
let jobStartTime = null;
let timerInterval = null;

// Currency formatter for integer paise -> INR (₹)
function formatPaise(paise) {
  if (paise === undefined || paise === null) return "₹0";
  const inr = Math.floor(paise / 100);
  return "₹" + inr.toLocaleString("en-IN");
}

// Format percent
function formatPct(val) {
  if (val === undefined || isNaN(val)) return "0.0%";
  return val.toFixed(1) + "%";
}

// Format date time
function formatDateTime(isoStr) {
  if (!isoStr) return "-";
  try {
    const d = new Date(isoStr);
    return d.toLocaleTimeString() + " (" + d.toISOString().substring(11, 19) + "Z)";
  } catch (e) {
    return isoStr;
  }
}

// Tab Switching
document.querySelectorAll(".tab-btn").forEach(btn => {
  btn.addEventListener("click", () => {
    document.querySelectorAll(".tab-btn").forEach(b => b.classList.remove("active"));
    document.querySelectorAll(".panel").forEach(p => p.classList.remove("active"));
    btn.classList.add("active");
    const target = btn.getAttribute("data-tab");
    const panel = document.getElementById(target);
    if (panel) panel.classList.add("active");

    // Contextual refresh on tab switch
    if (target === "tab-activity") {
      loadRecentOrders();
      loadRecentLogs();
    } else if (target === "tab-testrunner") {
      loadJobHistory();
    } else if (target === "tab-shops") {
      loadShops();
    } else if (target === "tab-correctness") {
      loadVerifierReport();
    }
  });
});

// ==========================================
// AUTHENTICATION MANAGEMENT
// ==========================================
const DEFAULT_ADMIN_TOKEN = "deferra_admin_secret_token";

function getAdminToken() {
  let token = localStorage.getItem("deferra_admin_token");
  if (!token || token === "deferra-admin-token") {
    token = DEFAULT_ADMIN_TOKEN;
    localStorage.setItem("deferra_admin_token", token);
  }
  return token;
}

function updateAuthPillStatus(verified) {
  const pillText = document.getElementById("auth-status-text");
  if (!pillText) return;
  if (verified) {
    pillText.textContent = "Admin (Active)";
  } else {
    pillText.textContent = "Auth Token";
  }
}

function openAuthModal() {
  const modal = document.getElementById("auth-modal");
  const input = document.getElementById("input-admin-token");
  const statusDiv = document.getElementById("auth-modal-status");
  if (input) input.value = getAdminToken();
  if (statusDiv) statusDiv.innerHTML = "";
  if (modal) modal.style.display = "flex";
}

function closeAuthModal() {
  const modal = document.getElementById("auth-modal");
  if (modal) modal.style.display = "none";
}

function toggleTokenVisibility() {
  const input = document.getElementById("input-admin-token");
  const btn = document.getElementById("btn-toggle-token");
  if (!input) return;
  if (input.type === "password") {
    input.type = "text";
    if (btn) btn.textContent = "🔒";
  } else {
    input.type = "password";
    if (btn) btn.textContent = "👁";
  }
}

async function saveAuthToken() {
  const input = document.getElementById("input-admin-token");
  const statusDiv = document.getElementById("auth-modal-status");
  if (!input) return;
  const token = input.value.trim();
  if (!token) {
    if (statusDiv) statusDiv.innerHTML = '<span class="text-red">Token cannot be empty</span>';
    return;
  }
  localStorage.setItem("deferra_admin_token", token);
  await testAuthToken();
}

async function testAuthToken() {
  const input = document.getElementById("input-admin-token");
  const statusDiv = document.getElementById("auth-modal-status");
  const token = input ? input.value.trim() : getAdminToken();
  if (statusDiv) statusDiv.innerHTML = '<span class="text-blue">Verifying token with Ops API...</span>';

  try {
    const res = await fetch("/api/auth/verify", {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "X-Admin-Token": token
      }
    });
    if (res.ok) {
      if (statusDiv) statusDiv.innerHTML = '<span class="text-green">✓ Valid Admin Token! Successfully authenticated.</span>';
      updateAuthPillStatus(true);
    } else {
      if (statusDiv) statusDiv.innerHTML = '<span class="text-red">✗ Authentication failed (HTTP ' + res.status + '). Verify token matches ADMIN_TOKEN.</span>';
      updateAuthPillStatus(false);
    }
  } catch (err) {
    if (statusDiv) statusDiv.innerHTML = '<span class="text-red">Network error: ' + err.message + '</span>';
  }
}

const authPill = document.getElementById("btn-auth-pill");
if (authPill) {
  authPill.addEventListener("click", openAuthModal);
}

// Authenticated fetch wrapper
async function adminFetch(url, body, method = "POST") {
  const token = getAdminToken();
  let opts = {
    method: method,
    headers: {
      "Content-Type": "application/json",
      "X-Admin-Token": token
    }
  };
  if (body !== undefined && body !== null) {
    opts.body = JSON.stringify(body);
  }

  let res = await fetch(url, opts);
  if (res.status === 401) {
    updateAuthPillStatus(false);
    openAuthModal();
    const statusDiv = document.getElementById("auth-modal-status");
    if (statusDiv) statusDiv.innerHTML = '<span class="text-red">Operation requires valid Admin Token. Please enter or update token.</span>';
    throw new Error("HTTP 401 Unauthorized: Invalid Admin Token");
  } else if (res.ok) {
    updateAuthPillStatus(true);
  }
  return res;
}

// ==========================================
// METRICS & DASHBOARD UI UPDATES
// ==========================================
function updateUI(data) {
  if (!data) return;

  // Header quick stats
  const ops = document.getElementById("top-ops");
  if (ops) ops.textContent = (data.orders_per_sec || 0).toFixed(1);

  const appRate = document.getElementById("top-app-rate");
  if (appRate) appRate.textContent = formatPct(data.approval_rate);

  const out = document.getElementById("top-outstanding");
  if (out) out.textContent = formatPaise(data.outstanding_principal);

  const netRev = document.getElementById("top-net-rev");
  if (netRev) netRev.textContent = formatPaise(data.net_platform_income);

  // Funnel
  const fnApps = document.getElementById("fn-apps");
  if (fnApps) fnApps.textContent = data.total_applications || 0;

  const fnDec = document.getElementById("fn-decisions");
  if (fnDec) fnDec.textContent = data.decisions_count || 0;

  const fnAppr = document.getElementById("fn-approvals");
  if (fnAppr) fnAppr.textContent = data.approvals_count || 0;

  const fnAcc = document.getElementById("fn-accepted");
  if (fnAcc) fnAcc.textContent = data.offers_accepted_count || 0;

  const fnFund = document.getElementById("fn-funded");
  if (fnFund) fnFund.textContent = data.loans_funded_count || 0;

  // Loan states
  const states = data.loans_by_state || {};
  const stFree = document.getElementById("st-free");
  if (stFree) stFree.textContent = states["ACTIVE_INTEREST_FREE"] || 0;
  const stEmi = document.getElementById("st-emi");
  if (stEmi) stEmi.textContent = states["ACTIVE_EMI"] || 0;
  const stClosed = document.getElementById("st-closed");
  if (stClosed) stClosed.textContent = states["CLOSED"] || 0;
  const stDelinq = document.getElementById("st-delinquent");
  if (stDelinq) stDelinq.textContent = states["DELINQUENT"] || 0;
  const stDef = document.getElementById("st-defaulted");
  if (stDef) stDef.textContent = states["DEFAULTED"] || 0;

  // Tiers
  const tiers = data.tier_distribution || {};
  const t1 = document.getElementById("tier-1-cnt");
  if (t1) t1.textContent = tiers[1] || 0;
  const t2 = document.getElementById("tier-2-cnt");
  if (t2) t2.textContent = tiers[2] || 0;
  const t3 = document.getElementById("tier-3-cnt");
  if (t3) t3.textContent = tiers[3] || 0;

  // Income
  const mdr = document.getElementById("inc-mdr");
  if (mdr) mdr.textContent = formatPaise(data.platform_mdr_income);

  const intInc = document.getElementById("inc-interest");
  if (intInc) intInc.textContent = formatPaise(data.interest_income);

  const lateInc = document.getElementById("inc-late");
  if (lateInc) lateInc.textContent = formatPaise(data.late_fee_income);

  const losses = document.getElementById("inc-losses");
  if (losses) losses.textContent = formatPaise(data.credit_losses);

  const netInc = document.getElementById("inc-net");
  if (netInc) netInc.textContent = formatPaise(data.net_platform_income);

  // Correctness cards
  updateCorrectnessCard("cor-ledger", data.ledger_balanced);
  updateCorrectnessCard("cor-recon", data.reconciliation_pass);
  updateCorrectnessCard("cor-oneloan", data.one_loan_per_order_pass);
  updateCorrectnessCard("cor-exposure", data.exposure_cap_pass);

  // Health Services Grid
  renderServices(data.services || {});

  // Infra Summary cards
  const pgStat = document.getElementById("stat-pg-pool");
  if (pgStat) pgStat.textContent = data.postgres_status || "Connected";

  const redisStat = document.getElementById("stat-redis");
  if (redisStat) redisStat.textContent = data.redis_status || "Connected";

  const kafkaStat = document.getElementById("stat-kafka");
  if (kafkaStat) kafkaStat.textContent = (data.kafka_lag || 0) + " Lag (" + (data.kafka_status || "Connected") + ")";

  const outboxStat = document.getElementById("stat-outbox");
  if (outboxStat) outboxStat.textContent = (data.outbox_backlog || 0) + " Events";

  const clockStat = document.getElementById("stat-collector");
  if (clockStat) clockStat.textContent = (data.clock_speed || 1) + "x (" + ((data.clock_lag_ms || 0) / 1000).toFixed(1) + "s lag)";

  // Intake status badge (Phase 12)
  const intakeBadge = document.getElementById("intake-badge");
  if (intakeBadge) {
    if (data.intake_enabled === false) {
      intakeBadge.textContent = "DISABLED (503)";
      intakeBadge.className = "badge badge-red";
    } else {
      intakeBadge.textContent = "ACTIVE";
      intakeBadge.className = "badge badge-green";
    }
  }

  // Simulated clock (Phase 12)
  const cTime = document.getElementById("clock-sim-time");
  if (cTime && data.clock_sim_time) cTime.textContent = data.clock_sim_time;
  const cSpeed = document.getElementById("clock-speed");
  if (cSpeed && data.clock_speed !== undefined) cSpeed.textContent = data.clock_speed + "x";
  const cLag = document.getElementById("clock-lag");
  if (cLag && data.clock_lag_ms !== undefined) cLag.textContent = (data.clock_lag_ms / 1000).toFixed(1) + "s";
  const cStatus = document.getElementById("clock-status");
  if (cStatus && data.clock_status) cStatus.textContent = data.clock_status;

  // Control Logs (Phase 12)
  if (data.control_logs) {
    renderControlLogs(data.control_logs);
  }
}

function updateCorrectnessCard(id, pass) {
  const el = document.getElementById(id);
  if (!el) return;
  if (pass) {
    el.className = "card correctness-card pass";
    const icon = el.querySelector(".c-icon");
    if (icon) { icon.textContent = "✓"; icon.style.color = "var(--accent-green)"; }
  } else {
    el.className = "card correctness-card fail";
    const icon = el.querySelector(".c-icon");
    if (icon) { icon.textContent = "✗"; icon.style.color = "var(--accent-red)"; }
  }
}

function renderServices(services) {
  const container = document.getElementById("services-grid");
  if (!container) return;

  const names = Object.keys(services).sort();
  if (names.length === 0) return;

  container.innerHTML = names.map(name => {
    const s = services[name];
    const isUp = s.status === "UP";
    const statusClass = isUp ? "badge-green" : "badge-red";
    return `
      <div class="card">
        <div class="card-header">
          <h3>${s.name}</h3>
          <span class="badge ${statusClass}">${s.status}</span>
        </div>
        <p><strong>Latency (p50):</strong> ${s.latency_p50 || "1ms"}</p>
        <p><strong>Latency (p99):</strong> ${s.latency_p99 || "5ms"}</p>
        <p><strong>Error Rate:</strong> ${s.error_rate || "0.0%"}</p>
        <span class="subtext">Last checked: ${s.last_checked || "just now"}</span>
      </div>
    `;
  }).join("");
}

// Manual Refresh button
const btnManualRefresh = document.getElementById("btn-manual-refresh");
if (btnManualRefresh) {
  btnManualRefresh.addEventListener("click", async () => {
    btnManualRefresh.disabled = true;
    btnManualRefresh.textContent = "Refreshing...";
    try {
      await fetch("/api/refresh", { method: "POST" });
      await pollStats();
      await loadShops();
      await loadRecentOrders();
      await loadRecentLogs();
      await loadVerifierReport();
    } catch (err) {
      console.warn("Manual refresh failed:", err);
    } finally {
      btnManualRefresh.disabled = false;
      btnManualRefresh.textContent = "↻ Refresh";
    }
  });
}

// ==========================================
// SHOPS TABLE (PAGINATION & SEARCH)
// ==========================================
async function loadShops() {
  try {
    const res = await fetch(`/api/shops?page=${currentPage}&limit=15&search=${encodeURIComponent(currentSearch)}`);
    if (!res.ok) return;
    const data = await res.json();
    const tbody = document.getElementById("shops-table-body");
    if (!tbody) return;

    if (!data.shops || data.shops.length === 0) {
      tbody.innerHTML = `<tr><td colspan="10" style="text-align:center; color: var(--text-muted);">No shops found</td></tr>`;
      return;
    }

    tbody.innerHTML = data.shops.map(m => `
      <tr>
        <td><code>${m.merchant_id}</code></td>
        <td>${m.name}</td>
        <td><span class="tag">${m.category}</span></td>
        <td>${m.orders}</td>
        <td>${m.approvals}</td>
        <td>${formatPct(m.observed_accept)}</td>
        <td>${m.target_min_accept}% - ${m.target_max_accept}%</td>
        <td>${formatPaise(m.financed_amount)}</td>
        <td class="text-green">${formatPaise(m.live_income)}</td>
        <td><span class="badge badge-green">${m.state}</span></td>
      </tr>
    `).join("");

    const pageInd = document.getElementById("page-indicator");
    if (pageInd) {
      const maxPage = Math.max(1, Math.ceil((data.total || 0) / 15));
      pageInd.textContent = `Page ${data.page} of ${maxPage} (${data.total} total)`;
    }
  } catch (err) {
    console.warn("Failed to load shops:", err);
  }
}

// Search debounce
let searchDebounce;
const searchInput = document.getElementById("shop-search");
if (searchInput) {
  searchInput.addEventListener("input", e => {
    clearTimeout(searchDebounce);
    searchDebounce = setTimeout(() => {
      currentSearch = e.target.value.trim();
      currentPage = 1;
      loadShops();
    }, 300);
  });
}

// Pagination buttons
const btnPrev = document.getElementById("btn-prev-page");
if (btnPrev) {
  btnPrev.addEventListener("click", () => {
    if (currentPage > 1) {
      currentPage--;
      loadShops();
    }
  });
}
const btnNext = document.getElementById("btn-next-page");
if (btnNext) {
  btnNext.addEventListener("click", () => {
    currentPage++;
    loadShops();
  });
}

// ==========================================
// ORDER INSPECTOR
// ==========================================
async function inspectOrder(orderID) {
  if (!orderID) return;
  const orderInput = document.getElementById("inspector-order-id");
  if (orderInput) orderInput.value = orderID;

  // Switch to inspector tab
  document.querySelectorAll(".tab-btn").forEach(b => b.classList.remove("active"));
  document.querySelectorAll(".panel").forEach(p => p.classList.remove("active"));
  const tabBtn = document.querySelector('[data-tab="tab-inspector"]');
  if (tabBtn) tabBtn.classList.add("active");
  const panel = document.getElementById("tab-inspector");
  if (panel) panel.classList.add("active");

  try {
    const res = await fetch(`/api/orders/${encodeURIComponent(orderID)}`);
    const container = document.getElementById("inspector-results");
    if (!res.ok) {
      if (container) {
        container.style.display = "block";
        document.getElementById("insp-order-title").textContent = `Order "${orderID}" not found`;
        document.getElementById("insp-merch").textContent = "-";
        document.getElementById("insp-cust").textContent = "-";
        document.getElementById("insp-amount").textContent = "-";
        document.getElementById("insp-outcome").textContent = "NOT_FOUND";
        document.getElementById("insp-score").textContent = "-";
        document.getElementById("insp-loan-id").textContent = "-";
        document.getElementById("insp-loan-state").textContent = "-";
        document.getElementById("insp-status").textContent = "-";
        document.getElementById("insp-timeline").innerHTML = "<li>No journey recorded yet for this order.</li>";
        document.getElementById("insp-postings").innerHTML = "<li>No postings.</li>";
      }
      return;
    }
    const data = await res.json();
    if (container) container.style.display = "block";

    document.getElementById("insp-order-title").textContent = `Order Journey: ${data.order_id}`;
    document.getElementById("insp-merch").textContent = data.merchant_id || "-";
    document.getElementById("insp-cust").textContent = data.customer_id || "-";
    document.getElementById("insp-amount").textContent = formatPaise(data.amount);
    document.getElementById("insp-outcome").textContent = data.decision_outcome || "PENDING";
    document.getElementById("insp-outcome").className = data.decision_outcome === "APPROVED" ? "badge badge-green" : "badge badge-red";
    document.getElementById("insp-score").textContent = data.decision_score ? (data.decision_score / 100).toFixed(2) : "-";
    document.getElementById("insp-loan-id").textContent = data.loan_id ? `#${data.loan_id}` : "-";
    document.getElementById("insp-loan-state").textContent = data.loan_state || "-";
    document.getElementById("insp-status").textContent = data.status || "-";

    const tUl = document.getElementById("insp-timeline");
    if (tUl) {
      tUl.innerHTML = (data.timeline || []).map(t => `<li>${t}</li>`).join("");
    }
    const pUl = document.getElementById("insp-postings");
    if (pUl) {
      pUl.innerHTML = (data.postings && data.postings.length > 0)
        ? data.postings.map(p => `<li><code>${p}</code></li>`).join("")
        : "<li>No ledger postings for this journey.</li>";
    }
  } catch (err) {
    console.warn("Order inspector error:", err);
  }
}

const btnInspect = document.getElementById("btn-inspect");
const orderInput = document.getElementById("inspector-order-id");
if (btnInspect && orderInput) {
  btnInspect.addEventListener("click", () => inspectOrder(orderInput.value.trim()));
}

// ==========================================
// VERIFIER REPORT
// ==========================================
async function loadVerifierReport() {
  try {
    const res = await fetch("/api/verifier/latest");
    if (!res.ok) return;
    const data = await res.json();
    const pre = document.getElementById("verifier-output");
    if (pre) {
      pre.textContent = data.report || "No reports generated yet.";
    }
  } catch (err) {
    console.warn("Failed to load verifier report:", err);
  }
}
const btnRefVer = document.getElementById("btn-refresh-verifier");
if (btnRefVer) {
  btnRefVer.addEventListener("click", loadVerifierReport);
}

// ==========================================
// TEST RUNNER WORKFLOW (PHASE 13)
// ==========================================
function clearConsole() {
  const terminal = document.getElementById("job-terminal-output");
  if (terminal) terminal.textContent = "";
}

function appendConsole(text) {
  const terminal = document.getElementById("job-terminal-output");
  if (!terminal) return;
  terminal.textContent = text;
  terminal.scrollTop = terminal.scrollHeight;
}

function updateJobTimer() {
  if (!jobStartTime) return;
  const elapsedSec = Math.floor((Date.now() - jobStartTime) / 1000);
  const mm = String(Math.floor(elapsedSec / 60)).padStart(2, "0");
  const ss = String(elapsedSec % 60).padStart(2, "0");
  const el = document.getElementById("job-timer");
  if (el) el.textContent = `${mm}:${ss}`;
}

function startTimer() {
  jobStartTime = Date.now();
  if (timerInterval) clearInterval(timerInterval);
  timerInterval = setInterval(updateJobTimer, 1000);
  updateJobTimer();
}

function stopTimer() {
  if (timerInterval) {
    clearInterval(timerInterval);
    timerInterval = null;
  }
}

async function runWorkflowStep(step) {
  if (step === "verifier") {
    await startVerifierJob();
  } else if (step === "smoke") {
    await startCustomLoadTest({ shops: 5, duration: 2, rate: 10, seed: 42, scenario: "constant" });
  } else if (step === "100_const") {
    await startCustomLoadTest({ shops: 100, duration: 15, rate: 50, seed: 42, scenario: "constant" });
  } else if (step === "100_incr") {
    await startCustomLoadTest({ shops: 100, duration: 15, rate: 100, seed: 42, scenario: "increasing" });
  } else if (step === "300") {
    await startCustomLoadTest({ shops: 300, duration: 15, rate: 150, seed: 42, scenario: "constant" });
  } else if (step === "1000") {
    alert("Phase 13 Safeguard: 1,000 Shops Benchmark is locked.\n\nPer Phase 13 specifications, you must first run and verify 100 shops and 300 shops, and obtain explicit user authorization before running the 1,000-shop test.");
  }
}

async function startVerifierJob() {
  clearConsole();
  appendConsole("Submitting 16-point financial invariant verifier job...\n");
  try {
    const res = await adminFetch("/api/jobs/verifier", {});
    const data = await res.json();
    if (!res.ok) {
      alert("Failed to start verifier: " + (data.error || res.statusText));
      return;
    }
    monitorJob(data.job_id);
  } catch (err) {
    alert("Error: " + err.message);
  }
}

async function startCustomLoadTest(overrideParams) {
  let shops = overrideParams ? overrideParams.shops : parseInt(document.getElementById("test-param-shops").value, 10);
  let duration = overrideParams ? overrideParams.duration : parseInt(document.getElementById("test-param-duration").value, 10);
  let rate = overrideParams ? overrideParams.rate : parseInt(document.getElementById("test-param-rate").value, 10);
  let seed = overrideParams ? overrideParams.seed : parseInt(document.getElementById("test-param-seed").value, 10);
  let scenario = overrideParams ? overrideParams.scenario : document.getElementById("test-param-scenario").value;

  if (shops > 300) {
    alert("Phase 13 Safeguard: Shops scale is limited to 300 until explicit user approval for 1,000 shops is granted.");
    return;
  }

  clearConsole();
  appendConsole(`Submitting load test job: ${shops} shops, ${duration}s duration, ${rate} req/s rate, scenario ${scenario}...\n`);

  try {
    const res = await adminFetch("/api/jobs/loadtest", {
      shops,
      duration,
      rate,
      seed,
      scenario
    });
    const data = await res.json();
    if (!res.ok) {
      alert("Failed to start load test: " + (data.error || res.statusText));
      return;
    }
    monitorJob(data.job_id);
  } catch (err) {
    alert("Error: " + err.message);
  }
}

async function cancelCurrentJob() {
  if (!currentJobId) return;
  try {
    const res = await adminFetch(`/api/jobs/${currentJobId}/cancel`, {});
    const data = await res.json();
    appendConsole("\n[OPS DASHBOARD] Cancellation request sent: " + JSON.stringify(data) + "\n");
  } catch (err) {
    alert("Cancel error: " + err.message);
  }
}

function monitorJob(jobId) {
  currentJobId = jobId;
  startTimer();

  const idText = document.getElementById("job-id-text");
  if (idText) idText.textContent = "Job ID: " + jobId;

  const statusBadge = document.getElementById("job-status-badge");
  if (statusBadge) {
    statusBadge.textContent = "RUNNING";
    statusBadge.className = "badge badge-blue";
  }

  const btnCancel = document.getElementById("btn-cancel-job");
  if (btnCancel) btnCancel.style.display = "inline-block";

  const summaryGrid = document.getElementById("job-summary-grid");
  if (summaryGrid) summaryGrid.style.display = "none";

  if (jobPollInterval) clearInterval(jobPollInterval);

  jobPollInterval = setInterval(async () => {
    try {
      const res = await fetch(`/api/jobs/${jobId}`);
      if (!res.ok) return;
      const job = await res.json();

      appendConsole(job.output || "");

      if (job.status === "COMPLETED" || job.status === "FAILED" || job.status === "CANCELLED") {
        clearInterval(jobPollInterval);
        jobPollInterval = null;
        stopTimer();

        if (statusBadge) {
          statusBadge.textContent = job.status;
          statusBadge.className = job.status === "COMPLETED" ? "badge badge-green" : "badge badge-red";
        }
        if (btnCancel) btnCancel.style.display = "none";

        // Render summary if available
        if (job.summary) {
          if (summaryGrid) summaryGrid.style.display = "grid";
          const th = document.getElementById("res-throughput");
          if (th) th.textContent = (job.summary.actual_rate || 0).toFixed(1) + " req/s";
          const ord = document.getElementById("res-total-orders");
          if (ord) ord.textContent = job.summary.total_orders || 0;
          const nmi = document.getElementById("res-nmi");
          if (nmi) nmi.textContent = job.summary.needs_more_info || 0;
          const acc = document.getElementById("res-accepted");
          if (acc) acc.textContent = job.summary.accepted || 0;
          const errs = document.getElementById("res-errors");
          if (errs) errs.textContent = job.summary.errors || 0;
          const lat = document.getElementById("res-latencies");
          if (lat) lat.textContent = `${job.summary.latency_p50_ms || 0}ms / ${job.summary.latency_p95_ms || 0}ms / ${job.summary.latency_p99_ms || 0}ms`;
        }

        // Post-run system sync
        await fetch("/api/refresh", { method: "POST" });
        pollStats();
        loadVerifierReport();
        loadJobHistory();
        loadRecentOrders();
        loadRecentLogs();
      }
    } catch (e) {
      console.warn("Job polling error:", e);
    }
  }, 1000);
}

async function loadJobHistory() {
  try {
    const res = await fetch("/api/jobs");
    if (!res.ok) return;
    const jobs = await res.json();
    const tbody = document.getElementById("job-history-tbody");
    if (!tbody) return;

    if (!jobs || jobs.length === 0) {
      tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: #888;">No test jobs executed yet in this session</td></tr>`;
      return;
    }

    tbody.innerHTML = jobs.slice().reverse().map(j => {
      const isSuccess = j.status === "COMPLETED";
      const statusClass = isSuccess ? "badge-green" : (j.status === "RUNNING" ? "badge-blue" : "badge-red");
      const durationSec = j.completed_at ? Math.round((new Date(j.completed_at) - new Date(j.started_at)) / 1000) + "s" : "running";
      return `
        <tr>
          <td><code>${j.id}</code></td>
          <td><strong>${j.type}</strong></td>
          <td><span class="badge ${statusClass}">${j.status}</span></td>
          <td><code>${JSON.stringify(j.params || {})}</code></td>
          <td>${formatDateTime(j.started_at)}</td>
          <td>${durationSec}</td>
        </tr>
      `;
    }).join("");
  } catch (err) {
    console.warn("Failed to load jobs history:", err);
  }
}

// ==========================================
// RECENT ACTIVITY & LOGS
// ==========================================
async function loadRecentOrders() {
  try {
    const res = await fetch("/api/orders/recent?limit=15");
    if (!res.ok) return;
    const orders = await res.json();
    const tbody = document.getElementById("recent-orders-tbody");
    if (!tbody) return;

    if (!orders || orders.length === 0) {
      tbody.innerHTML = `<tr><td colspan="7" style="text-align: center; color: #888;">No orders recorded in lending_db yet</td></tr>`;
      return;
    }

    tbody.innerHTML = orders.map(o => {
      const statusClass = (o.status === "FUNDED" || o.status === "ACCEPTED") ? "badge-green" : "badge-blue";
      return `
        <tr>
          <td><code>${o.order_id}</code></td>
          <td><code>${o.merchant_id}</code></td>
          <td><code>${o.customer_id}</code></td>
          <td>${formatPaise(o.amount)}</td>
          <td><span class="badge ${statusClass}">${o.status}</span></td>
          <td>${formatDateTime(o.created_at)}</td>
          <td><button class="btn btn-secondary btn-sm" onclick="inspectOrder('${o.order_id}')">Inspect</button></td>
        </tr>
      `;
    }).join("");
  } catch (err) {
    console.warn("Failed to load recent orders:", err);
  }
}

async function loadRecentLogs() {
  try {
    const res = await fetch("/api/logs/recent?limit=25");
    if (!res.ok) return;
    const logs = await res.json();
    const tbody = document.getElementById("recent-logs-tbody");
    if (!tbody) return;

    if (!logs || logs.length === 0) {
      tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: #888;">No recent logs</td></tr>`;
      return;
    }

    tbody.innerHTML = logs.map(l => {
      const isSuccess = l.status === "SUCCESS";
      const statusClass = isSuccess ? "badge-green" : "badge-red";
      return `
        <tr>
          <td><code>${l.timestamp ? new Date(l.timestamp).toLocaleTimeString() : "-"}</code></td>
          <td><code>${l.target}</code></td>
          <td><strong>${l.action}</strong></td>
          <td><span class="badge ${statusClass}">${l.status}</span></td>
          <td>${l.message || ""}</td>
        </tr>
      `;
    }).join("");
  } catch (err) {
    console.warn("Failed to load recent logs:", err);
  }
}

// ==========================================
// WEBSOCKET & SSE STREAMING
// ==========================================
function connectStream() {
  const wsDot = document.getElementById("ws-dot");
  const wsStatus = document.getElementById("ws-status");

  const protocol = window.location.protocol === "https:" ? "wss:" : "ws:";
  const wsUrl = `${protocol}//${window.location.host}/ws`;

  let ws = null;
  try {
    ws = new WebSocket(wsUrl);
  } catch (e) {
    ws = null;
  }

  if (ws) {
    ws.onopen = () => {
      if (wsDot) wsDot.className = "status-dot connected";
      if (wsStatus) wsStatus.textContent = "WEBSOCKET LIVE";
    };

    ws.onmessage = (event) => {
      try {
        const data = JSON.parse(event.data);
        updateUI(data);
      } catch (err) {}
    };

    ws.onclose = () => {
      if (wsDot) wsDot.className = "status-dot";
      if (wsStatus) wsStatus.textContent = "CONNECTING (SSE)...";
      connectSSE();
    };

    ws.onerror = () => {
      ws.close();
    };
  } else {
    connectSSE();
  }
}

function connectSSE() {
  const wsDot = document.getElementById("ws-dot");
  const wsStatus = document.getElementById("ws-status");

  try {
    const evtSource = new EventSource("/api/stream");
    evtSource.onopen = () => {
      if (wsDot) wsDot.className = "status-dot connected";
      if (wsStatus) wsStatus.textContent = "SSE LIVE";
    };
    evtSource.onmessage = (e) => {
      try {
        const data = JSON.parse(e.data);
        updateUI(data);
      } catch (err) {}
    };
    evtSource.onerror = () => {
      if (wsDot) wsDot.className = "status-dot";
      if (wsStatus) wsStatus.textContent = "POLLING";
      evtSource.close();
      setInterval(pollStats, 2000);
    };
  } catch (err) {
    setInterval(pollStats, 2000);
  }
}

async function pollStats() {
  try {
    const res = await fetch("/api/stats");
    if (res.ok) {
      const data = await res.json();
      updateUI(data);
    }
  } catch (e) {}
}

// ==========================================
// CONTROLS & FAULT INJECTION (PHASE 12)
// ==========================================
function renderControlLogs(logs) {
  const tbody = document.getElementById("logs-tbody");
  if (!tbody) return;
  if (!logs || logs.length === 0) {
    tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: #888;">No control actions logged yet</td></tr>`;
    return;
  }
  tbody.innerHTML = logs.slice().reverse().map(l => {
    const isSuccess = l.status === "SUCCESS";
    const statusClass = isSuccess ? "badge-green" : "badge-red";
    return `
      <tr>
        <td><code>${l.timestamp ? new Date(l.timestamp).toLocaleTimeString() : "-"}</code></td>
        <td><strong>${l.action}</strong></td>
        <td><code>${l.target}</code></td>
        <td><span class="badge ${statusClass}">${l.status}</span></td>
        <td>${l.message || ""}</td>
      </tr>
    `;
  }).join("");
}

async function controlShops(action, shops) {
  try {
    const res = await adminFetch("/api/controls/shops", { action, shops: shops || [] });
    const data = await res.json();
    if (!res.ok) {
      alert("Shop Control Error: " + (data.error || res.statusText));
    }
    pollStats();
  } catch (err) {
    alert("Error: " + err.message);
  }
}

async function scaleShops() {
  const input = document.getElementById("input-scale-shops");
  const count = parseInt(input ? input.value : 100, 10);
  if (isNaN(count) || count < 0) return;
  try {
    const res = await adminFetch("/api/controls/shops", { action: "scale", count });
    const data = await res.json();
    if (!res.ok) {
      alert("Scale Error: " + (data.error || res.statusText));
    }
    pollStats();
  } catch (err) {
    alert("Error: " + err.message);
  }
}

async function toggleIntake(enabled) {
  try {
    const res = await adminFetch("/api/controls/intake", { enabled });
    const data = await res.json();
    if (!res.ok) {
      alert("Intake Control Error: " + (data.error || res.statusText));
    }
    pollStats();
  } catch (err) {
    alert("Error: " + err.message);
  }
}

async function controlClock(action, speed, duration) {
  try {
    const payload = { action };
    if (speed !== undefined) payload.speed = speed;
    if (duration !== undefined) payload.duration = duration;
    const res = await adminFetch("/api/controls/clock", payload);
    const data = await res.json();
    if (!res.ok) {
      alert("Clock Control Error: " + (data.error || res.statusText));
    }
    pollStats();
  } catch (err) {
    alert("Error: " + err.message);
  }
}

async function injectFault(action, delayMs) {
  try {
    const payload = { action };
    if (delayMs !== undefined) payload.delay_ms = delayMs;
    const res = await adminFetch("/api/controls/fault", payload);
    const data = await res.json();
    if (!res.ok) {
      alert("Fault Injection Error: " + (data.error || res.statusText));
    }
    pollStats();
  } catch (err) {
    alert("Error: " + err.message);
  }
}

// Initial Boot
window.addEventListener("DOMContentLoaded", () => {
  getAdminToken();
  testAuthToken();
  connectStream();
  loadShops();
  loadVerifierReport();
  loadRecentOrders();
  loadRecentLogs();
  loadJobHistory();
});
