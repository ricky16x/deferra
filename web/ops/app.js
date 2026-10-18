// Deferra Ops Dashboard — Vanilla JS Frontend (Phase 11)

let currentPage = 1;
let currentSearch = "";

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

// Tab Switching
document.querySelectorAll(".tab-btn").forEach(btn => {
  btn.addEventListener("click", () => {
    document.querySelectorAll(".tab-btn").forEach(b => b.classList.remove("active"));
    document.querySelectorAll(".panel").forEach(p => p.classList.remove("active"));
    btn.classList.add("active");
    const target = btn.getAttribute("data-tab");
    const panel = document.getElementById(target);
    if (panel) panel.classList.add("active");
  });
});

// Update Top Metrics & Statistics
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

// Fetch & render shops table with pagination & search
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

// Search input debounce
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

// Order Inspector search
const btnInspect = document.getElementById("btn-inspect");
const orderInput = document.getElementById("inspector-order-id");
if (btnInspect && orderInput) {
  btnInspect.addEventListener("click", async () => {
    const orderID = orderInput.value.trim();
    if (!orderID) return;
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
  });
}

// Fetch Verifier Report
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

// Live Streaming: WebSocket with SSE fallback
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
      // Fallback to SSE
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
      // Polling fallback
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

// Initial Boot
window.addEventListener("DOMContentLoaded", () => {
  connectStream();
  loadShops();
  loadVerifierReport();
});

