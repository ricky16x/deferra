// Deferra Operations Dashboard — Full Implementation (Phases 11, 12, 13)

function escapeHtml(val) {
  if (val === null || val === undefined) return "";
  return String(val)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

document.addEventListener("click", (ev) => {
  const el = ev.target.closest("[data-action]");
  if (!el) return;
  if (el.tagName === "A") ev.preventDefault();
  const modalToClose = el.getAttribute("data-close-modal");
  if (modalToClose) closeModal(modalToClose);
  const action = el.getAttribute("data-action");
  const id = el.getAttribute("data-id") || "";
  if (action === "view-loan") viewLoanDetails(id);
  else if (action === "inspect-order") inspectOrder(id);
  else if (action === "view-customer") viewCustomerDetails(id);
  else if (action === "view-merchant") viewMerchantDetails(id);
});

// Pagination State
let ordersPage = 1;
let loansPage = 1;
let customersPage = 1;
let merchantsPage = 1;
let repaymentsPage = 1;
let returnsPage = 1;
let postingsPage = 1;

// Job Runner State
let currentJobId = null;
let jobPollInterval = null;
let jobStartTime = null;
let timerInterval = null;

// Currency & Data Formatters
function formatPaise(paise) {
  if (paise === undefined || paise === null) return "₹0";
  const inr = Math.floor(paise / 100);
  return "₹" + inr.toLocaleString("en-IN");
}

function formatPct(val) {
  if (val === undefined || isNaN(val)) return "0.0%";
  return Number(val).toFixed(1) + "%";
}

function formatScore(score) {
  if (score === undefined || score === null || isNaN(score) || score <= 0) return "-";
  if (score > 10) return (score / 100).toFixed(2);
  return Number(score).toFixed(2);
}

function formatDateTime(isoStr) {
  if (!isoStr) return "-";
  try {
    const d = new Date(isoStr);
    return d.toLocaleTimeString() + " (" + d.toISOString().substring(11, 19) + "Z)";
  } catch (e) {
    return isoStr;
  }
}

function formatFullDate(isoStr) {
  if (!isoStr) return "-";
  try {
    const d = new Date(isoStr);
    return d.toISOString().substring(0, 10);
  } catch (e) {
    return isoStr;
  }
}

// Modal Helpers
function openModal(id) {
  const el = document.getElementById(id);
  if (el) el.style.display = "flex";
}

function closeModal(id) {
  const el = document.getElementById(id);
  if (el) el.style.display = "none";
}

// Close modals on escape key or clicking backdrop
window.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    document.querySelectorAll(".modal-backdrop").forEach(m => m.style.display = "none");
  }
});
window.addEventListener("click", (e) => {
  if (e.target.classList.contains("modal-backdrop")) {
    e.target.style.display = "none";
  }
});

// Tab Navigation
document.querySelectorAll(".tab-btn").forEach(btn => {
  btn.addEventListener("click", () => {
    document.querySelectorAll(".tab-btn").forEach(b => b.classList.remove("active"));
    document.querySelectorAll(".panel").forEach(p => p.classList.remove("active"));
    btn.classList.add("active");
    const target = btn.getAttribute("data-tab");
    const panel = document.getElementById(target);
    if (panel) panel.classList.add("active");

    // Dynamic data loading on tab switch
    if (target === "tab-overview") {
      pollStats();
    } else if (target === "tab-requests") {
      loadOrders(1);
    } else if (target === "tab-loans") {
      loadLoans(1);
    } else if (target === "tab-customers") {
      loadCustomers(1);
    } else if (target === "tab-merchants") {
      loadMerchants(1);
    } else if (target === "tab-repayments") {
      loadRepayments(1);
      loadReturns(1);
    } else if (target === "tab-ledger") {
      loadLedgerAccounts();
      loadLedgerPostings(1);
    } else if (target === "tab-diagnostics") {
      loadDiagnostics();
    } else if (target === "tab-testrunner") {
      loadJobHistory();
    } else if (target === "tab-controls") {
      loadRecentLogs();
    }
  });
});

// ==========================================
// AUTHENTICATION MANAGEMENT
// ==========================================
function getAdminToken() {
  const token = localStorage.getItem("deferra_admin_token");
  if (!token || token.trim() === "" || token === "undefined" || token === "null") {
    return "";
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
  const input = document.getElementById("input-admin-token");
  const statusDiv = document.getElementById("auth-modal-status");
  if (input) input.value = getAdminToken();
  if (statusDiv) statusDiv.innerHTML = "";
  openModal("auth-modal");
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
      if (statusDiv) statusDiv.innerHTML = '<span class="text-red">✗ Authentication failed (HTTP ' + res.status + '). Ensure token matches ADMIN_TOKEN.</span>';
      updateAuthPillStatus(false);
    }
  } catch (err) {
    if (statusDiv) statusDiv.innerHTML = `<span class="text-red">Network error: ${escapeHtml(err.message)}</span>`;
  }
}

const authPill = document.getElementById("btn-auth-pill");
if (authPill) {
  authPill.addEventListener("click", openAuthModal);
}

// Authenticated fetch wrapper for administrative mutations only
async function adminFetch(url, body, method = "POST") {
  let token = getAdminToken();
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
    if (statusDiv) statusDiv.innerHTML = '<span class="text-red">Administrative action requires valid Admin Token. Please enter or update token.</span>';
    throw new Error("HTTP 401 Unauthorized: Invalid Admin Token");
  } else if (res.ok) {
    updateAuthPillStatus(true);
  }
  return res;
}

// ==========================================
// 1. OVERVIEW & METRICS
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
  const simTimeVal = data.clock_sim_time || data.sim_time;
  if (cTime && simTimeVal) {
    cTime.textContent = formatDateTime(simTimeVal);
  }
  const cSpeed = document.getElementById("clock-speed");
  if (cSpeed && data.clock_speed !== undefined) {
    cSpeed.textContent = data.clock_speed + "x";
  }
  const cLag = document.getElementById("clock-lag");
  if (cLag) {
    cLag.textContent = data.collector_lag || (data.clock_lag_ms !== undefined ? (data.clock_lag_ms / 1000).toFixed(1) + "s" : "0s");
  }
  const cStatus = document.getElementById("clock-status");
  if (cStatus) {
    const isPaused = data.clock_paused === true || data.clock_status === "PAUSED";
    cStatus.textContent = isPaused ? "PAUSED" : "RUNNING";
    cStatus.style.color = isPaused ? "var(--accent-yellow)" : "var(--accent-green)";
  }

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

// Manual Refresh button
const btnManualRefresh = document.getElementById("btn-manual-refresh");
if (btnManualRefresh) {
  btnManualRefresh.addEventListener("click", async () => {
    btnManualRefresh.disabled = true;
    btnManualRefresh.textContent = "Refreshing...";
    try {
      await fetch("/api/refresh", { method: "POST" });
      await pollStats();
    } catch (err) {
      console.warn("Manual refresh failed:", err);
    } finally {
      btnManualRefresh.disabled = false;
      btnManualRefresh.textContent = "↻ Refresh";
    }
  });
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
// 2. CHECKOUT REQUESTS (lending_db.orders)
// ==========================================
async function loadOrders(page = 1) {
  ordersPage = page;
  const search = document.getElementById("req-search") ? document.getElementById("req-search").value.trim() : "";
  const status = document.getElementById("req-status-filter") ? document.getElementById("req-status-filter").value : "ALL";
  const merchant = document.getElementById("req-merchant-filter") ? document.getElementById("req-merchant-filter").value.trim() : "";

  const tbody = document.getElementById("orders-table-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="10" style="text-align: center; color: var(--text-muted);">Loading checkout requests...</td></tr>`;

  try {
    const query = new URLSearchParams({
      page: ordersPage,
      limit: 15,
      search: search,
      status: status,
      merchant_id: merchant
    });
    const res = await fetch(`/api/orders?${query.toString()}`);
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    if (!data.orders || data.orders.length === 0) {
      tbody.innerHTML = `<tr><td colspan="10" style="text-align: center; color: var(--text-muted);">No checkout requests found</td></tr>`;
      updateOrdersPagination(0, ordersPage, 15);
      return;
    }

    tbody.innerHTML = data.orders.map(o => {
      const statusBadge = (o.status === "FUNDED" || o.status === "ACCEPTED") ? "badge-green" : (o.status === "REJECTED" || o.status === "CANCELLED" ? "badge-red" : "badge-blue");
      const decBadge = o.decision_outcome === "APPROVED" ? "badge-green" : (o.decision_outcome === "DECLINED" ? "badge-red" : "badge-yellow");
      const scoreStr = formatScore(o.decision_score);
      const loanRef = o.loan_id ? `<a href="#" data-action="view-loan" data-id="${escapeHtml(o.loan_id)}">#${escapeHtml(o.loan_id)} (${escapeHtml(o.loan_state || "ACTIVE")})</a>` : "-";

      return `
        <tr>
          <td><code>${escapeHtml(o.order_id)}</code></td>
          <td>${escapeHtml(formatDateTime(o.created_at))}</td>
          <td><code>${escapeHtml(o.merchant_id)}</code></td>
          <td><code>${escapeHtml(o.customer_id)}</code></td>
          <td><strong>${escapeHtml(formatPaise(o.amount))}</strong></td>
          <td><span class="badge ${statusBadge}">${escapeHtml(o.status)}</span></td>
          <td><span class="badge ${decBadge}">${escapeHtml(o.decision_outcome || "PENDING")}</span></td>
          <td>${escapeHtml(scoreStr)}</td>
          <td>${loanRef}</td>
          <td>
            <button class="btn btn-secondary btn-sm" data-action="inspect-order" data-id="${escapeHtml(o.order_id)}">Inspect</button>
          </td>
        </tr>
      `;
    }).join("");

    updateOrdersPagination(data.total || 0, data.page || ordersPage, data.limit || 15);
  } catch (err) {
    console.warn("Failed to load orders:", err);
    if (tbody) tbody.innerHTML = `<tr><td colspan="10" style="text-align: center; color: var(--accent-red);">Error loading orders: ${escapeHtml(err.message)}</td></tr>`;
  }
}

function updateOrdersPagination(total, page, limit) {
  const maxPage = Math.max(1, Math.ceil(total / limit));
  const ind = document.getElementById("orders-page-indicator");
  if (ind) ind.textContent = `Page ${page} of ${maxPage} (${total} total)`;
  const btnPrev = document.getElementById("btn-orders-prev");
  if (btnPrev) btnPrev.disabled = (page <= 1);
  const btnNext = document.getElementById("btn-orders-next");
  if (btnNext) btnNext.disabled = (page >= maxPage);
}

function changeOrdersPage(delta) {
  ordersPage = Math.max(1, ordersPage + delta);
  loadOrders(ordersPage);
}

// ==========================================
// 3. LOANS PORTFOLIO (lending_db.loans)
// ==========================================
async function loadLoans(page = 1) {
  loansPage = page;
  const search = document.getElementById("loan-search") ? document.getElementById("loan-search").value.trim() : "";
  const state = document.getElementById("loan-state-filter") ? document.getElementById("loan-state-filter").value : "ALL";
  const merchant = document.getElementById("loan-merchant-filter") ? document.getElementById("loan-merchant-filter").value.trim() : "";

  const tbody = document.getElementById("loans-table-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="13" style="text-align: center; color: var(--text-muted);">Loading loans portfolio...</td></tr>`;

  try {
    const query = new URLSearchParams({
      page: loansPage,
      limit: 15,
      search: search,
      state: state,
      merchant_id: merchant
    });
    const res = await fetch(`/api/loans?${query.toString()}`);
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    if (!data.loans || data.loans.length === 0) {
      tbody.innerHTML = `<tr><td colspan="13" style="text-align: center; color: var(--text-muted);">No loans found</td></tr>`;
      updateLoansPagination(0, loansPage, 15);
      return;
    }

    tbody.innerHTML = data.loans.map(l => {
      const loanId = l.loan_id || l.id;
      const tierVal = l.pricing_tier || l.tier;
      const outstandingVal = l.outstanding_balance !== undefined ? l.outstanding_balance : 0;
      const stateBadge = (l.state === "ACTIVE_INTEREST_FREE" || l.state === "CLOSED") ? "badge-green" : (l.state === "DELINQUENT" || l.state === "DEFAULTED" ? "badge-red" : "badge-blue");
      const annualRatePct = (l.annual_rate_bps !== undefined) ? (l.annual_rate_bps / 100).toFixed(1) + "%" : "-";

      return `
        <tr>
          <td><code>#${escapeHtml(loanId)}</code></td>
          <td><code>${escapeHtml(l.order_id)}</code></td>
          <td><code>${escapeHtml(l.customer_id)}</code></td>
          <td><code>${escapeHtml(l.merchant_id)}</code></td>
          <td><strong>${escapeHtml(formatPaise(l.principal))}</strong></td>
          <td class="${outstandingVal > 0 ? 'text-yellow' : 'text-green'}"><strong>${escapeHtml(formatPaise(outstandingVal))}</strong></td>
          <td><span class="tag">Tier ${escapeHtml(tierVal)}</span></td>
          <td>${escapeHtml(l.free_days)}d</td>
          <td>${escapeHtml(annualRatePct)}</td>
          <td>${escapeHtml(l.tenor_months)}m</td>
          <td><span class="badge ${stateBadge}">${escapeHtml(l.state)}</span></td>
          <td>${escapeHtml(formatDateTime(l.created_at))}</td>
          <td>
            <button class="btn btn-secondary btn-sm" data-action="view-loan" data-id="${escapeHtml(loanId)}">Details</button>
          </td>
        </tr>
      `;
    }).join("");

    updateLoansPagination(data.total || 0, data.page || loansPage, data.limit || 15);
  } catch (err) {
    console.warn("Failed to load loans:", err);
    if (tbody) tbody.innerHTML = `<tr><td colspan="13" style="text-align: center; color: var(--accent-red);">Error loading loans: ${escapeHtml(err.message)}</td></tr>`;
  }
}

function updateLoansPagination(total, page, limit) {
  const maxPage = Math.max(1, Math.ceil(total / limit));
  const ind = document.getElementById("loans-page-indicator");
  if (ind) ind.textContent = `Page ${page} of ${maxPage} (${total} total)`;
  const btnPrev = document.getElementById("btn-loans-prev");
  if (btnPrev) btnPrev.disabled = (page <= 1);
  const btnNext = document.getElementById("btn-loans-next");
  if (btnNext) btnNext.disabled = (page >= maxPage);
}

function changeLoansPage(delta) {
  loansPage = Math.max(1, loansPage + delta);
  loadLoans(loansPage);
}

// Detailed Loan Inspection Modal
async function viewLoanDetails(loanId) {
  if (!loanId) return;
  const title = document.getElementById("modal-loan-title");
  const content = document.getElementById("modal-loan-content");
  if (title) title.textContent = `Loan #${loanId} Comprehensive Breakdown`;
  if (content) content.innerHTML = `<p style="color: var(--text-muted); text-align: center; padding: 20px;">Fetching loan schedule, payments, returns, and ledger entries...</p>`;
  openModal("loan-details-modal");

  try {
    const res = await fetch(`/api/loans/${encodeURIComponent(loanId)}`);
    if (!res.ok) {
      if (content) content.innerHTML = `<p class="text-red" style="padding: 20px;">Loan #${escapeHtml(loanId)} not found.</p>`;
      return;
    }
    const data = await res.json();
    const l = data.loan || {};
    const dec = data.decision || {};
    const insts = data.installments || [];
    const pmts = data.payments || [];
    const rets = data.returns || [];
    const posts = data.postings || [];
    const timeline = data.timeline || [];

    const currentLoanId = l.loan_id || l.id || loanId;
    const tierVal = l.pricing_tier || l.tier;
    const stateBadge = (l.state === "ACTIVE_INTEREST_FREE" || l.state === "CLOSED") ? "badge-green" : (l.state === "DELINQUENT" || l.state === "DEFAULTED" ? "badge-red" : "badge-blue");
    const ratePct = (l.annual_rate_bps !== undefined) ? (l.annual_rate_bps / 100).toFixed(2) + "% p.a." : "-";
    const scoreVal = formatScore(dec.score);

    if (content) {
      content.innerHTML = `
        <!-- Loan Overview Summary -->
        <div class="grid-cards">
          <div class="card card-sm">
            <span class="h-label">PRINCIPAL</span>
            <span class="h-val text-green">${formatPaise(l.principal)}</span>
            <span class="subtext">Original financed amount</span>
          </div>
          <div class="card card-sm">
            <span class="h-label">OUTSTANDING BALANCE</span>
            <span class="h-val ${l.outstanding_balance > 0 ? 'text-yellow' : 'text-green'}">${formatPaise(l.outstanding_balance)}</span>
            <span class="subtext">Paid: ${formatPaise(l.paid_amount || 0)}</span>
          </div>
          <div class="card card-sm">
            <span class="h-label">PRICING TIER & TERMS</span>
            <span class="h-val text-blue">Tier ${escapeHtml(tierVal)}</span>
            <span class="subtext">${escapeHtml(l.free_days)} free days | ${escapeHtml(ratePct)}</span>
          </div>
          <div class="card card-sm">
            <span class="h-label">CURRENT STATE</span>
            <span class="badge ${stateBadge}" style="display: inline-block; margin-top: 6px;">${escapeHtml(l.state)}</span>
            <span class="subtext" style="display: block; margin-top: 4px;">Created: ${escapeHtml(formatDateTime(l.created_at))}</span>
          </div>
        </div>

        <!-- Associated Entities -->
        <div class="card mt-2">
          <h4>Associated Journey References</h4>
          <div class="grid-2 mt-1">
            <div>
              <p><strong>Order ID:</strong> <code>${escapeHtml(l.order_id)}</code> <button class="btn btn-secondary btn-sm" data-action="inspect-order" data-close-modal="loan-details-modal" data-id="${escapeHtml(l.order_id)}">Inspect</button></p>
              <p><strong>Merchant ID:</strong> <code>${escapeHtml(l.merchant_id)}</code></p>
              <p><strong>Customer ID:</strong> <code>${escapeHtml(l.customer_id)}</code> <button class="btn btn-secondary btn-sm" data-action="view-customer" data-close-modal="loan-details-modal" data-id="${escapeHtml(l.customer_id)}">Profile</button></p>
            </div>
            <div>
              <p><strong>Decision Outcome:</strong> <span class="badge ${dec.outcome === 'APPROVED' ? 'badge-green' : 'badge-red'}">${escapeHtml(dec.outcome || 'N/A')}</span></p>
              <p><strong>Scorecard Score:</strong> ${escapeHtml(scoreVal)}</p>
              <p><strong>Decision Reasons:</strong> ${(dec.reasons && dec.reasons.length > 0) ? escapeHtml(dec.reasons.join(', ')) : 'None'}</p>
            </div>
          </div>
        </div>

        <!-- Installment Repayment Schedule -->
        <div class="card mt-2">
          <h4>Installment Amortization Schedule (lending_db.installments)</h4>
          <table class="data-table mt-1">
            <thead>
              <tr>
                <th>Seq #</th>
                <th>Due Date</th>
                <th>Principal Due</th>
                <th>Interest Due</th>
                <th>Late Fee</th>
                <th>Paid Amount</th>
                <th>Status</th>
                <th>Grace Period Ends</th>
              </tr>
            </thead>
            <tbody>
              ${insts.length === 0 ? '<tr><td colspan="8" style="text-align: center; color: var(--text-muted);">No installments generated yet</td></tr>' : insts.map(i => {
                const seq = i.sequence_number || i.seq;
                const status = i.state || i.status || "UNPAID";
                const isPaid = status === "PAID";
                const paidVal = i.paid_amount !== undefined ? i.paid_amount : (isPaid ? (i.principal_due + i.interest_due) : 0);
                const lateVal = i.late_fee !== undefined ? i.late_fee : (i.late_fee_charged ? 10000 : 0);
                return `
                  <tr>
                    <td><strong>#${escapeHtml(seq)}</strong></td>
                    <td>${escapeHtml(formatFullDate(i.due_date))}</td>
                    <td>${escapeHtml(formatPaise(i.principal_due))}</td>
                    <td>${escapeHtml(formatPaise(i.interest_due))}</td>
                    <td class="${lateVal > 0 ? 'text-red' : ''}">${escapeHtml(formatPaise(lateVal))}</td>
                    <td class="text-green">${escapeHtml(formatPaise(paidVal))}</td>
                    <td><span class="badge ${isPaid ? 'badge-green' : (status === 'OVERDUE' ? 'badge-red' : 'badge-yellow')}">${escapeHtml(status)}</span></td>
                    <td>${escapeHtml(formatFullDate(i.grace_period_end || i.grace_ends))}</td>
                  </tr>
                `;
              }).join('')}
            </tbody>
          </table>
        </div>

        <!-- Payment Transactions -->
        <div class="card mt-2">
          <h4>Payment Transactions (lending_db.payments)</h4>
          <table class="data-table mt-1">
            <thead>
              <tr>
                <th>Payment ID</th>
                <th>Installment Seq</th>
                <th>Amount Paid</th>
                <th>Status</th>
                <th>Timestamp</th>
              </tr>
            </thead>
            <tbody>
              ${pmts.length === 0 ? '<tr><td colspan="5" style="text-align: center; color: var(--text-muted);">No payment attempts recorded</td></tr>' : pmts.map(p => `
                <tr>
                  <td><code>${escapeHtml(p.payment_id || p.id)}</code></td>
                  <td>#${escapeHtml(p.sequence_number || p.seq || (p.installment_id ? '#' + p.installment_id : '-'))}</td>
                  <td class="text-green"><strong>${escapeHtml(formatPaise(p.amount_paid || p.amount))}</strong></td>
                  <td><span class="badge ${(p.status === 'SUCCESS' || p.status === 'PAID') ? 'badge-green' : 'badge-red'}">${escapeHtml(p.status || 'PAID')}</span></td>
                  <td>${escapeHtml(formatDateTime(p.created_at))}</td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>

        <!-- Merchandise Returns -->
        <div class="card mt-2">
          <h4>Merchandise Returns & Clawbacks (lending_db.returns)</h4>
          <table class="data-table mt-1">
            <thead>
              <tr>
                <th>Return ID</th>
                <th>Return Amount</th>
                <th>Principal Reduced</th>
                <th>Excess Refund</th>
                <th>Timestamp</th>
              </tr>
            </thead>
            <tbody>
              ${rets.length === 0 ? '<tr><td colspan="5" style="text-align: center; color: var(--text-muted);">No returns processed for this loan</td></tr>' : rets.map(r => `
                <tr>
                  <td><code>${escapeHtml(r.return_id || r.id)}</code></td>
                  <td><strong>${escapeHtml(formatPaise(r.return_amount || r.amount))}</strong></td>
                  <td>${escapeHtml(formatPaise(r.principal_reduced || 0))}</td>
                  <td>${escapeHtml(formatPaise(r.excess_refund || 0))}</td>
                  <td>${escapeHtml(formatDateTime(r.created_at))}</td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>

        <!-- Double Entry Ledger Postings -->
        <div class="card mt-2">
          <h4>Double-Entry Postings (ledger_db.postings & entries)</h4>
          <ul class="timeline-list mt-1">
            ${posts.length === 0 ? '<li>No direct ledger postings recorded for this loan ID</li>' : posts.map(p => `<li><code>${escapeHtml(p)}</code></li>`).join('')}
          </ul>
        </div>

        <!-- Timeline -->
        <div class="card mt-2">
          <h4>Lifecycle Timeline</h4>
          <ul class="timeline-list mt-1">
            ${timeline.length === 0 ? '<li>Loan created</li>' : timeline.map(t => `<li>${escapeHtml(t)}</li>`).join('')}
          </ul>
        </div>
      `;
    }
  } catch (err) {
    console.warn("Failed to load loan details:", err);
    if (content) content.innerHTML = `<p class="text-red">Error loading loan: ${escapeHtml(err.message)}</p>`;
  }
}

// ==========================================
// 4. CUSTOMERS DIRECTORY (identity_db.customers)
// ==========================================
async function loadCustomers(page = 1) {
  customersPage = page;
  const search = document.getElementById("cust-search") ? document.getElementById("cust-search").value.trim() : "";
  const tbody = document.getElementById("customers-table-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="9" style="text-align: center; color: var(--text-muted);">Loading customers directory...</td></tr>`;

  try {
    const query = new URLSearchParams({
      page: customersPage,
      limit: 15,
      search: search
    });
    const res = await fetch(`/api/customers?${query.toString()}`);
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    if (!data.customers || data.customers.length === 0) {
      tbody.innerHTML = `<tr><td colspan="9" style="text-align: center; color: var(--text-muted);">No customers found</td></tr>`;
      updateCustomersPagination(0, customersPage, 15);
      return;
    }

    tbody.innerHTML = data.customers.map(c => {
      const custId = c.customer_id || c.id;
      const exposureVal = c.active_exposure !== undefined ? c.active_exposure : (c.exposure || 0);

      return `
        <tr>
          <td><code>${escapeHtml(custId)}</code></td>
          <td>${escapeHtml(c.mobile)}</td>
          <td><strong>${escapeHtml(formatPaise(c.monthly_income))}</strong></td>
          <td><span class="tag">${escapeHtml(c.employment_type || "salaried")}</span></td>
          <td>${escapeHtml(formatFullDate(c.date_of_birth))}</td>
          <td class="${exposureVal > 0 ? 'text-yellow' : 'text-green'}"><strong>${escapeHtml(formatPaise(exposureVal))}</strong></td>
          <td>${escapeHtml(c.loans_count || 0)}</td>
          <td>${escapeHtml(formatDateTime(c.created_at))}</td>
          <td>
            <button class="btn btn-secondary btn-sm" data-action="view-customer" data-id="${escapeHtml(custId)}">Profile</button>
          </td>
        </tr>
      `;
    }).join("");

    updateCustomersPagination(data.total || 0, data.page || customersPage, data.limit || 15);
  } catch (err) {
    console.warn("Failed to load customers:", err);
    if (tbody) tbody.innerHTML = `<tr><td colspan="9" style="text-align: center; color: var(--accent-red);">Error loading customers: ${escapeHtml(err.message)}</td></tr>`;
  }
}

function updateCustomersPagination(total, page, limit) {
  const maxPage = Math.max(1, Math.ceil(total / limit));
  const ind = document.getElementById("cust-page-indicator");
  if (ind) ind.textContent = `Page ${page} of ${maxPage} (${total} total)`;
  const btnPrev = document.getElementById("btn-cust-prev");
  if (btnPrev) btnPrev.disabled = (page <= 1);
  const btnNext = document.getElementById("btn-cust-next");
  if (btnNext) btnNext.disabled = (page >= maxPage);
}

function changeCustomersPage(delta) {
  customersPage = Math.max(1, customersPage + delta);
  loadCustomers(customersPage);
}

async function viewCustomerDetails(customerId) {
  if (!customerId) return;
  const title = document.getElementById("modal-customer-title");
  const content = document.getElementById("modal-customer-content");
  if (title) title.textContent = `Customer Profile: ${customerId}`;
  if (content) content.innerHTML = `<p style="color: var(--text-muted); text-align: center; padding: 20px;">Loading customer exposure and history...</p>`;
  openModal("customer-details-modal");

  try {
    const res = await fetch(`/api/customers/${encodeURIComponent(customerId)}`);
    if (!res.ok) {
      if (content) content.innerHTML = `<p class="text-red" style="padding: 20px;">Customer not found</p>`;
      return;
    }
    const data = await res.json();
    const c = data.customer || {};
    const loans = data.loans || [];
    const custId = c.customer_id || c.id || customerId;
    const exposureVal = c.active_exposure !== undefined ? c.active_exposure : (c.exposure || 0);

    if (content) {
      content.innerHTML = `
        <div class="grid-2">
          <div>
            <p><strong>Customer ID:</strong> <code>${escapeHtml(custId)}</code></p>
            <p><strong>Mobile:</strong> ${escapeHtml(c.mobile)}</p>
            <p><strong>Date of Birth:</strong> ${escapeHtml(formatFullDate(c.date_of_birth))}</p>
            <p><strong>Employment:</strong> <span class="tag">${escapeHtml(c.employment_type || 'salaried')}</span></p>
          </div>
          <div>
            <p><strong>Monthly Income:</strong> <span class="text-green font-mono">${escapeHtml(formatPaise(c.monthly_income))}</span></p>
            <p><strong>Calculated Exposure Cap:</strong> ${escapeHtml(formatPaise(c.monthly_income * 0.4))}</p>
            <p><strong>Active Exposure:</strong> <span class="text-yellow font-mono">${escapeHtml(formatPaise(exposureVal))}</span></p>
            <p><strong>Customer Created:</strong> ${escapeHtml(formatDateTime(c.created_at))}</p>
          </div>
        </div>

        <h4 class="mt-2">Customer Loans (${loans.length})</h4>
        <table class="data-table mt-1">
          <thead>
            <tr>
              <th>Loan ID</th>
              <th>Order ID</th>
              <th>Principal</th>
              <th>Outstanding</th>
              <th>State</th>
              <th>Action</th>
            </tr>
          </thead>
          <tbody>
            ${loans.length === 0 ? '<tr><td colspan="6" style="text-align: center; color: var(--text-muted);">No loans for this customer</td></tr>' : loans.map(l => {
              const lId = l.loan_id || l.id;
              const outVal = l.outstanding_balance !== undefined ? l.outstanding_balance : 0;
              return `
                <tr>
                  <td><code>#${escapeHtml(lId)}</code></td>
                  <td><code>${escapeHtml(l.order_id)}</code></td>
                  <td>${escapeHtml(formatPaise(l.principal))}</td>
                  <td class="${outVal > 0 ? 'text-yellow' : 'text-green'}">${escapeHtml(formatPaise(outVal))}</td>
                  <td><span class="badge ${l.state === 'ACTIVE_INTEREST_FREE' || l.state === 'CLOSED' ? 'badge-green' : 'badge-yellow'}">${escapeHtml(l.state)}</span></td>
                  <td><button class="btn btn-secondary btn-sm" data-action="view-loan" data-close-modal="customer-details-modal" data-id="${escapeHtml(lId)}">Details</button></td>
                </tr>
              `;
            }).join('')}
          </tbody>
        </table>
      `;
    }
  } catch (err) {
    if (content) content.innerHTML = `<p class="text-red">Error: ${escapeHtml(err.message)}</p>`;
  }
}

// ==========================================
// 5. MERCHANTS DIRECTORY (100–1,000 Shops)
// ==========================================
async function loadMerchants(page = 1) {
  merchantsPage = page;
  const search = document.getElementById("merch-search") ? document.getElementById("merch-search").value.trim() : "";
  const tbody = document.getElementById("merchants-table-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="12" style="text-align: center; color: var(--text-muted);">Loading merchant network...</td></tr>`;

  try {
    const query = new URLSearchParams({
      page: merchantsPage,
      limit: 15,
      search: search
    });
    const res = await fetch(`/api/merchants?${query.toString()}`);
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    const list = data.merchants || data.shops || [];
    if (list.length === 0) {
      tbody.innerHTML = `<tr><td colspan="12" style="text-align: center; color: var(--text-muted);">No merchants found</td></tr>`;
      updateMerchantsPagination(0, merchantsPage, 15);
      return;
    }

    tbody.innerHTML = list.map(m => `
      <tr>
        <td><code>${escapeHtml(m.merchant_id)}</code></td>
        <td><strong>${escapeHtml(m.name)}</strong></td>
        <td><span class="tag">${escapeHtml(m.category)}</span></td>
        <td>★ ${m.rating ? escapeHtml(Number(m.rating).toFixed(1)) : "4.0"}</td>
        <td>${escapeHtml(m.orders || 0)}</td>
        <td>${escapeHtml(m.approvals || 0)}</td>
        <td>${escapeHtml(formatPct(m.observed_accept))}</td>
        <td>${escapeHtml(m.target_min_accept)}% - ${escapeHtml(m.target_max_accept)}%</td>
        <td>${escapeHtml(formatPaise(m.financed_amount))}</td>
        <td class="text-green"><strong>${escapeHtml(formatPaise(m.live_income))}</strong></td>
        <td><span class="badge badge-green">${escapeHtml(m.state || "ACTIVE")}</span></td>
        <td>
          <button class="btn btn-secondary btn-sm" data-action="view-merchant" data-id="${escapeHtml(m.merchant_id)}">Details</button>
        </td>
      </tr>
    `).join("");

    updateMerchantsPagination(data.total || 0, data.page || merchantsPage, data.limit || 15);
  } catch (err) {
    console.warn("Failed to load merchants:", err);
    if (tbody) tbody.innerHTML = `<tr><td colspan="12" style="text-align: center; color: var(--accent-red);">Error loading merchants: ${escapeHtml(err.message)}</td></tr>`;
  }
}

function updateMerchantsPagination(total, page, limit) {
  const maxPage = Math.max(1, Math.ceil(total / limit));
  const ind = document.getElementById("merch-page-indicator");
  if (ind) ind.textContent = `Page ${page} of ${maxPage} (${total} total)`;
  const btnPrev = document.getElementById("btn-merch-prev");
  if (btnPrev) btnPrev.disabled = (page <= 1);
  const btnNext = document.getElementById("btn-merch-next");
  if (btnNext) btnNext.disabled = (page >= maxPage);
}

function changeMerchantsPage(delta) {
  merchantsPage = Math.max(1, merchantsPage + delta);
  loadMerchants(merchantsPage);
}

async function viewMerchantDetails(merchantId) {
  if (!merchantId) return;
  const title = document.getElementById("modal-merchant-title");
  const content = document.getElementById("modal-merchant-content");
  if (title) title.textContent = `Merchant Details: ${merchantId}`;
  if (content) content.innerHTML = `<p style="color: var(--text-muted); text-align: center; padding: 20px;">Loading merchant orders and live metrics...</p>`;
  openModal("merchant-details-modal");

  try {
    const res = await fetch(`/api/merchants/${encodeURIComponent(merchantId)}`);
    if (!res.ok) {
      if (content) content.innerHTML = `<p class="text-red" style="padding: 20px;">Merchant not found</p>`;
      return;
    }
    const data = await res.json();
    const m = data.merchant || {};
    const orders = data.orders || [];

    if (content) {
      content.innerHTML = `
        <div class="grid-2">
          <div>
            <p><strong>Merchant ID:</strong> <code>${escapeHtml(m.id || m.merchant_id)}</code></p>
            <p><strong>Shop Name:</strong> ${escapeHtml(m.name)}</p>
            <p><strong>Category:</strong> <span class="tag">${escapeHtml(m.category)}</span></p>
            <p><strong>Rating:</strong> ★ ${m.rating ? escapeHtml(Number(m.rating).toFixed(1)) : '4.0'}</p>
          </div>
          <div>
            <p><strong>Total Orders:</strong> ${escapeHtml(m.orders || m.orders_count || 0)}</p>
            <p><strong>Approvals:</strong> ${escapeHtml(m.approvals || m.approvals_count || 0)}</p>
            <p><strong>Loans Funded:</strong> ${escapeHtml(m.loans || m.loans_count || 0)}</p>
            <p><strong>Platform MDR Income (4%):</strong> <span class="text-green font-mono">${escapeHtml(formatPaise(m.mdr_income !== undefined ? m.mdr_income : m.live_income * 0.04))}</span></p>
            <p><strong>Shop Net Payout:</strong> <span class="text-blue font-mono">${escapeHtml(formatPaise(m.live_income))}</span></p>
          </div>
        </div>

        <h4 class="mt-2">Recent Merchant Orders (${orders.length})</h4>
        <table class="data-table mt-1">
          <thead>
            <tr>
              <th>Order ID</th>
              <th>Customer</th>
              <th>Amount</th>
              <th>Status</th>
              <th>Created</th>
              <th>Action</th>
            </tr>
          </thead>
          <tbody>
            ${orders.length === 0 ? '<tr><td colspan="6" style="text-align: center; color: var(--text-muted);">No orders recorded for this merchant</td></tr>' : orders.map(o => `
              <tr>
                <td><code>${escapeHtml(o.order_id)}</code></td>
                <td><code>${escapeHtml(o.customer_id)}</code></td>
                <td>${escapeHtml(formatPaise(o.amount))}</td>
                <td><span class="badge ${(o.status === 'FUNDED' || o.status === 'ACCEPTED') ? 'badge-green' : 'badge-blue'}">${escapeHtml(o.status)}</span></td>
                <td>${escapeHtml(formatDateTime(o.created_at))}</td>
                <td><button class="btn btn-secondary btn-sm" data-action="inspect-order" data-close-modal="merchant-details-modal" data-id="${escapeHtml(o.order_id)}">Inspect</button></td>
              </tr>
            `).join('')}
          </tbody>
        </table>
      `;
    }
  } catch (err) {
    if (content) content.innerHTML = `<p class="text-red">Error: ${escapeHtml(err.message)}</p>`;
  }
}

// ==========================================
// 6. REPAYMENTS & RETURNS
// ==========================================
async function loadRepayments(page = 1) {
  repaymentsPage = page;
  const tbody = document.getElementById("repayments-table-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="11" style="text-align: center; color: var(--text-muted);">Loading repayments...</td></tr>`;

  try {
    const res = await fetch(`/api/repayments?page=${repaymentsPage}&limit=15`);
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    const list = data.repayments || data.payments || [];
    if (list.length === 0) {
      tbody.innerHTML = `<tr><td colspan="11" style="text-align: center; color: var(--text-muted);">No repayment records found</td></tr>`;
      updateRepaymentsPagination(0, repaymentsPage, 15);
      return;
    }

    tbody.innerHTML = list.map(p => {
      const pmtId = p.payment_id || p.id;
      const amt = p.amount_paid !== undefined ? p.amount_paid : p.amount;
      const seq = p.sequence_number || p.seq || 1;
      const status = p.status || "PAID";

      return `
        <tr>
          <td><code>${escapeHtml(pmtId)}</code></td>
          <td><code>${escapeHtml(p.installment_id || "-")}</code></td>
          <td><a href="#" data-action="view-loan" data-id="${escapeHtml(p.loan_id)}">#${escapeHtml(p.loan_id)}</a></td>
          <td>#${escapeHtml(seq)}</td>
          <td>${escapeHtml(p.attempt_number || p.attempt || 1)}</td>
          <td class="text-green"><strong>${escapeHtml(formatPaise(amt))}</strong></td>
          <td>${escapeHtml(formatFullDate(p.due_date))}</td>
          <td>${escapeHtml(formatPaise(p.principal_due || 0))}</td>
          <td>${escapeHtml(formatPaise(p.interest_due || 0))}</td>
          <td><span class="badge ${status === 'PAID' || status === 'SUCCESS' ? 'badge-green' : 'badge-red'}">${escapeHtml(status)}</span></td>
          <td>${escapeHtml(formatDateTime(p.created_at))}</td>
        </tr>
      `;
    }).join("");

    updateRepaymentsPagination(data.total || 0, data.page || repaymentsPage, data.limit || 15);
  } catch (err) {
    if (tbody) tbody.innerHTML = `<tr><td colspan="11" style="text-align: center; color: var(--accent-red);">Error: ${escapeHtml(err.message)}</td></tr>`;
  }
}

function updateRepaymentsPagination(total, page, limit) {
  const maxPage = Math.max(1, Math.ceil(total / limit));
  const ind = document.getElementById("repay-page-indicator");
  if (ind) ind.textContent = `Page ${page} of ${maxPage} (${total} total)`;
  const btnPrev = document.getElementById("btn-repay-prev");
  if (btnPrev) btnPrev.disabled = (page <= 1);
  const btnNext = document.getElementById("btn-repay-next");
  if (btnNext) btnNext.disabled = (page >= maxPage);
}

function changeRepaymentsPage(delta) {
  repaymentsPage = Math.max(1, repaymentsPage + delta);
  loadRepayments(repaymentsPage);
}

async function loadReturns(page = 1) {
  returnsPage = page;
  const tbody = document.getElementById("returns-table-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="9" style="text-align: center; color: var(--text-muted);">Loading returns...</td></tr>`;

  try {
    const res = await fetch(`/api/returns?page=${returnsPage}&limit=15`);
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    if (!data.returns || data.returns.length === 0) {
      tbody.innerHTML = `<tr><td colspan="9" style="text-align: center; color: var(--text-muted);">No merchandise returns recorded yet</td></tr>`;
      updateReturnsPagination(0, returnsPage, 15);
      return;
    }

    tbody.innerHTML = data.returns.map(r => `
      <tr>
        <td><code>${escapeHtml(r.return_id || r.id)}</code></td>
        <td><a href="#" data-action="view-loan" data-id="${escapeHtml(r.loan_id)}">#${escapeHtml(r.loan_id)}</a></td>
        <td><code>${escapeHtml(r.order_id)}</code></td>
        <td><code>${escapeHtml(r.merchant_id)}</code></td>
        <td><code>${escapeHtml(r.customer_id)}</code></td>
        <td class="text-blue"><strong>${escapeHtml(formatPaise(r.return_amount || r.amount))}</strong></td>
        <td>${escapeHtml(formatPaise(r.principal_reduced || 0))}</td>
        <td>${escapeHtml(formatPaise(r.excess_refund || 0))}</td>
        <td>${escapeHtml(formatDateTime(r.created_at))}</td>
      </tr>
    `).join("");

    updateReturnsPagination(data.total || 0, data.page || returnsPage, data.limit || 15);
  } catch (err) {
    if (tbody) tbody.innerHTML = `<tr><td colspan="9" style="text-align: center; color: var(--accent-red);">Error: ${escapeHtml(err.message)}</td></tr>`;
  }
}

function updateReturnsPagination(total, page, limit) {
  const maxPage = Math.max(1, Math.ceil(total / limit));
  const ind = document.getElementById("return-page-indicator");
  if (ind) ind.textContent = `Page ${page} of ${maxPage} (${total} total)`;
  const btnPrev = document.getElementById("btn-return-prev");
  if (btnPrev) btnPrev.disabled = (page <= 1);
  const btnNext = document.getElementById("btn-return-next");
  if (btnNext) btnNext.disabled = (page >= maxPage);
}

function changeReturnsPage(delta) {
  returnsPage = Math.max(1, returnsPage + delta);
  loadReturns(returnsPage);
}

// ==========================================
// 7. DOUBLE-ENTRY LEDGER (ledger_db)
// ==========================================
async function loadLedgerAccounts() {
  const tbody = document.getElementById("ledger-accounts-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: var(--text-muted);">Loading ledger accounts...</td></tr>`;

  try {
    const res = await fetch("/api/ledger/accounts");
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    if (!data.accounts || data.accounts.length === 0) {
      tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: var(--text-muted);">No ledger accounts initialized yet</td></tr>`;
      return;
    }

    tbody.innerHTML = data.accounts.map(a => `
      <tr>
        <td><strong>${escapeHtml(a.account_type)}</strong></td>
        <td>${escapeHtml(a.owners_count || a.distinct_owners || 1)}</td>
        <td>${escapeHtml(formatPaise(a.total_debit))}</td>
        <td>${escapeHtml(formatPaise(a.total_credit))}</td>
        <td class="${a.net_balance >= 0 ? 'text-green' : 'text-yellow'}"><strong>${escapeHtml(formatPaise(a.net_balance))}</strong></td>
      </tr>
    `).join("");
  } catch (err) {
    if (tbody) tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: var(--accent-red);">Error: ${escapeHtml(err.message)}</td></tr>`;
  }
}

async function loadLedgerPostings(page = 1) {
  postingsPage = page;
  const tbody = document.getElementById("ledger-postings-body");
  if (tbody) tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: var(--text-muted);">Loading ledger postings...</td></tr>`;

  try {
    const res = await fetch(`/api/ledger/postings?page=${postingsPage}&limit=15`);
    if (!res.ok) return;
    const data = await res.json();
    if (!tbody) return;

    if (!data.postings || data.postings.length === 0) {
      tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: var(--text-muted);">No postings recorded</td></tr>`;
      updatePostingsPagination(0, postingsPage, 15);
      return;
    }

    tbody.innerHTML = data.postings.map(p => {
      const entriesHtml = (p.entries || []).map(e => {
        if (e.debit > 0) {
          return `
            <div style="font-family: var(--font-mono); font-size: 11px;">
              <span class="text-blue">DR</span> <code>${escapeHtml(e.owner_id || e.account_id)}</code> (${escapeHtml(e.account_type)}): <strong>${escapeHtml(formatPaise(e.debit))}</strong>
            </div>
          `;
        } else if (e.credit > 0) {
          return `
            <div style="font-family: var(--font-mono); font-size: 11px;">
              <span class="text-green">CR</span> <code>${escapeHtml(e.owner_id || e.account_id)}</code> (${escapeHtml(e.account_type)}): <strong>${escapeHtml(formatPaise(e.credit))}</strong>
            </div>
          `;
        } else {
          return `
            <div style="font-family: var(--font-mono); font-size: 11px;">
              ${e.direction === 'DEBIT' ? '<span class="text-blue">DR</span>' : '<span class="text-green">CR</span>'}
              <code>${escapeHtml(e.account_id || e.owner_id)}</code> (${escapeHtml(e.account_type)}): <strong>${escapeHtml(formatPaise(e.amount || 0))}</strong>
            </div>
          `;
        }
      }).join("");

      return `
        <tr>
          <td><code>${escapeHtml(p.posting_id || p.id)}</code></td>
          <td><code>${escapeHtml(p.idempotency_key)}</code></td>
          <td>${escapeHtml(p.description)}</td>
          <td>${escapeHtml(formatDateTime(p.created_at))}</td>
          <td>${entriesHtml}</td>
        </tr>
      `;
    }).join("");

    updatePostingsPagination(data.total || 0, data.page || postingsPage, data.limit || 15);
  } catch (err) {
    if (tbody) tbody.innerHTML = `<tr><td colspan="5" style="text-align: center; color: var(--accent-red);">Error: ${escapeHtml(err.message)}</td></tr>`;
  }
}

function updatePostingsPagination(total, page, limit) {
  const maxPage = Math.max(1, Math.ceil(total / limit));
  const ind = document.getElementById("postings-page-indicator");
  if (ind) ind.textContent = `Page ${page} of ${maxPage} (${total} total)`;
  const btnPrev = document.getElementById("btn-postings-prev");
  if (btnPrev) btnPrev.disabled = (page <= 1);
  const btnNext = document.getElementById("btn-postings-next");
  if (btnNext) btnNext.disabled = (page >= maxPage);
}

function changeLedgerPostingsPage(delta) {
  postingsPage = Math.max(1, postingsPage + delta);
  loadLedgerPostings(postingsPage);
}

// ==========================================
// 8. DIAGNOSTICS & SYSTEM HEALTH
// ==========================================
async function loadDiagnostics() {
  const servGrid = document.getElementById("diag-services-grid");
  const dbTbody = document.getElementById("diag-db-tbody");

  try {
    const res = await fetch("/api/diagnostics");
    if (!res.ok) return;
    const data = await res.json();

    // Render microservices
    if (servGrid && data.services) {
      const names = Object.keys(data.services).sort();
      servGrid.innerHTML = names.map(n => {
        const s = data.services[n];
        const isUp = s.status === "UP";
        return `
          <div class="card card-sm">
            <div class="card-header">
              <h4>${escapeHtml(s.name)}</h4>
              <span class="badge ${isUp ? 'badge-green' : 'badge-red'}">${escapeHtml(s.status)}</span>
            </div>
            <p><strong>Latency:</strong> ${escapeHtml(s.latency_p50 || "1ms")}</p>
            <p><strong>Error Rate:</strong> ${escapeHtml(s.error_rate || "0.0%")}</p>
            <span class="subtext">Checked: ${escapeHtml(s.last_checked || "just now")}</span>
          </div>
        `;
      }).join("");
    }

    // Render 5 DB Pools
    if (dbTbody && data.databases) {
      dbTbody.innerHTML = data.databases.map(db => {
        const tot = db.total_conns || db.total_connections || 1;
        const act = db.acquired_conns !== undefined ? db.acquired_conns : (db.active_connections || 0);
        const idl = db.idle_conns !== undefined ? db.idle_conns : (db.idle_connections || 1);
        const lat = db.latency_ms !== undefined ? db.latency_ms : (db.ping_latency_ms || 0);

        return `
          <tr>
            <td><strong>${escapeHtml(db.name)}</strong></td>
            <td><span class="badge ${db.status === 'CONNECTED' ? 'badge-green' : 'badge-red'}">${escapeHtml(db.status)}</span></td>
            <td>${escapeHtml(tot)} / ${escapeHtml(db.max_connections || 25)}</td>
            <td><span class="text-blue">${escapeHtml(act)}</span></td>
            <td>${escapeHtml(idl)}</td>
            <td>${escapeHtml(lat)}ms</td>
          </tr>
        `;
      }).join("");
    }

    // Infrastructure queues
    const outEl = document.getElementById("stat-diag-outbox");
    if (outEl) {
      const outTotal = data.outbox ? (data.outbox.total || 0) : (data.outbox_backlog || 0);
      outEl.textContent = outTotal + " Events";
    }

    const kfEl = document.getElementById("stat-diag-kafka");
    if (kfEl) kfEl.textContent = (data.kafka_lag || 0) + " Lag (" + (data.kafka_status || "Connected") + ")";

    const rdEl = document.getElementById("stat-diag-redis");
    if (rdEl) rdEl.textContent = data.redis_status || "Connected";

    const clkEl = document.getElementById("stat-diag-clock");
    if (clkEl) {
      const speed = data.collector ? data.collector.speed : (data.clock_speed || 1);
      const lag = data.collector ? data.collector.lag : (data.clock_lag_ms ? ((data.clock_lag_ms / 1000).toFixed(1) + "s") : "0s");
      clkEl.textContent = `${speed}x (${lag} lag)`;
    }
  } catch (err) {
    console.warn("Failed to load diagnostics:", err);
  }
}

// ==========================================
// 9. TEST RUNNER (Incremental Phase 13 Workflow)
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
    await startCustomLoadTest({ shops: 1000, duration: 15, rate: 300, seed: 42, scenario: "constant" });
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
    const jobId = data.id || data.job_id;
    if (!jobId) {
      alert("Failed to start verifier: Invalid job response from server");
      return;
    }
    monitorJob(jobId);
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

  if (shops > 1000) {
    alert("Scale is limited to 1,000 shops.");
    return;
  }

  clearConsole();
  appendConsole(`Submitting load test job: ${shops} shops, ${duration}s duration, ${rate} req/s rate, scenario ${scenario}...\n`);

  try {
    const res = await adminFetch("/api/jobs/loadtest", {
      shops,
      duration,
      duration_sec: duration,
      rate,
      seed,
      scenario
    });
    const data = await res.json();
    if (!res.ok) {
      alert("Failed to start load test: " + (data.error || res.statusText));
      return;
    }
    const jobId = data.id || data.job_id;
    if (!jobId) {
      alert("Failed to start load test: Invalid job response from server");
      return;
    }
    monitorJob(jobId);
  } catch (err) {
    alert("Error: " + err.message);
  }
}

async function cancelCurrentJob() {
  const targetId = currentJobId || "active";
  try {
    const res = await adminFetch(`/api/jobs/${targetId}/cancel`, {});
    const data = await res.json();
    const terminal = document.getElementById("job-terminal-output");
    appendConsole((terminal ? terminal.textContent : "") + "\n[OPS DASHBOARD] Cancellation request sent: " + JSON.stringify(data) + "\n");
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
      let text = job.output || "";
      if (!text) {
        text = `[OPS] Job ${jobId} (${job.type}) status: ${job.status}... Waiting for execution stream...`;
      }
      if (job.error) {
        text += `\n[ERROR] ${job.error}`;
      }
      appendConsole(text);

      const st = (job.status || "").toLowerCase();
      if (st === "completed" || st === "failed" || st === "cancelled") {
        clearInterval(jobPollInterval);
        jobPollInterval = null;
        stopTimer();

        if (statusBadge) {
          statusBadge.textContent = st.toUpperCase();
          statusBadge.className = st === "completed" ? "badge badge-green" : "badge badge-red";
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

        // Post-run refresh
        await fetch("/api/refresh", { method: "POST" });
        pollStats();
        loadJobHistory();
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
          <td><code>${escapeHtml(j.id)}</code></td>
          <td><strong>${escapeHtml(j.type)}</strong></td>
          <td><span class="badge ${statusClass}">${escapeHtml(j.status)}</span></td>
          <td><code>${escapeHtml(JSON.stringify(j.params || {}))}</code></td>
          <td>${escapeHtml(formatDateTime(j.started_at))}</td>
          <td>${escapeHtml(durationSec)}</td>
        </tr>
      `;
    }).join("");
  } catch (err) {
    console.warn("Failed to load jobs history:", err);
  }
}

// ==========================================
// 10. ORDER INSPECTOR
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
    document.getElementById("insp-score").textContent = formatScore(data.decision_score);
    
    const loanSpan = document.getElementById("insp-loan-id");
    if (loanSpan) {
      loanSpan.innerHTML = data.loan_id ? `<a href="#" data-action="view-loan" data-id="${escapeHtml(data.loan_id)}">#${escapeHtml(data.loan_id)}</a>` : "-";
    }
    document.getElementById("insp-loan-state").textContent = data.loan_state || "-";
    document.getElementById("insp-status").textContent = data.status || "-";

    const tUl = document.getElementById("insp-timeline");
    if (tUl) {
      tUl.innerHTML = (data.timeline || []).map(t => `<li>${escapeHtml(t)}</li>`).join("");
    }
    const pUl = document.getElementById("insp-postings");
    if (pUl) {
      pUl.innerHTML = (data.postings && data.postings.length > 0)
        ? data.postings.map(p => `<li><code>${escapeHtml(p)}</code></li>`).join("")
        : "<li>No ledger postings for this journey.</li>";
    }
  } catch (err) {
    console.warn("Order inspector error:", err);
  }
}

// ==========================================
// 11. CONTROLS & FAULT INJECTION (Phase 12)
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
        <td><code>${l.timestamp ? escapeHtml(new Date(l.timestamp).toLocaleTimeString()) : "-"}</code></td>
        <td><strong>${escapeHtml(l.action)}</strong></td>
        <td><code>${escapeHtml(l.target)}</code></td>
        <td><span class="badge ${statusClass}">${escapeHtml(l.status)}</span></td>
        <td>${escapeHtml(l.message || "")}</td>
      </tr>
    `;
  }).join("");
}

async function loadRecentLogs() {
  try {
    const res = await fetch("/api/logs/recent?limit=25");
    if (!res.ok) return;
    const logs = await res.json();
    renderControlLogs(logs);
  } catch (err) {
    console.warn("Failed to load logs:", err);
  }
}

async function controlShops(action, shops) {
  try {
    const res = await adminFetch("/api/controls/shops", { action, shops: shops || [] });
    const data = await res.json();
    if (!res.ok) {
      alert("Shop Control Error: " + (data.error || res.statusText));
    }
    await fetch("/api/refresh", { method: "POST" });
    pollStats();
    loadRecentLogs();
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
    await fetch("/api/refresh", { method: "POST" });
    pollStats();
    loadRecentLogs();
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
    await fetch("/api/refresh", { method: "POST" });
    pollStats();
    loadRecentLogs();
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
    await fetch("/api/refresh", { method: "POST" });
    pollStats();
    loadRecentLogs();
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
    await fetch("/api/refresh", { method: "POST" });
    pollStats();
    loadRecentLogs();
  } catch (err) {
    alert("Error: " + err.message);
  }
}

// ==========================================
// WEBSOCKET & SSE STREAMING
// ==========================================
let statsPollInterval = null;
let streamReconnectTimer = null;
let streamRetryCount = 0;

function startStatsPolling() {
  if (statsPollInterval !== null) return;
  statsPollInterval = setInterval(pollStats, 2000);
}

function stopStatsPolling() {
  if (statsPollInterval !== null) {
    clearInterval(statsPollInterval);
    statsPollInterval = null;
  }
}

function scheduleStreamReconnect(fn) {
  if (streamReconnectTimer !== null) {
    clearTimeout(streamReconnectTimer);
  }
  const delay = Math.min(30000, 1000 * Math.pow(2, streamRetryCount));
  streamRetryCount = Math.min(streamRetryCount + 1, 10);
  streamReconnectTimer = setTimeout(() => {
    streamReconnectTimer = null;
    fn();
  }, delay);
}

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
      streamRetryCount = 0;
      stopStatsPolling();
      if (wsDot) wsDot.className = "status-dot connected";
      if (wsStatus) wsStatus.textContent = "LIVE STREAM";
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
      streamRetryCount = 0;
      stopStatsPolling();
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
      startStatsPolling();
      scheduleStreamReconnect(connectStream);
    };
  } catch (err) {
    startStatsPolling();
    scheduleStreamReconnect(connectStream);
  }
}

// ==========================================
// INITIAL BOOTSTRAP
// ==========================================
window.addEventListener("DOMContentLoaded", () => {
  getAdminToken();
  testAuthToken();
  connectStream();
  pollStats();
  loadOrders(1);
});
