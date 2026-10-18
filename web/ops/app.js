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

// Operational Control Handlers & Audit Log (Phase 12)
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

async function adminFetch(url, body) {
  let token = localStorage.getItem("deferra_admin_token") || "deferra-admin-token";
  let res = await fetch(url, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Admin-Token": token
    },
    body: JSON.stringify(body)
  });
  if (res.status === 401) {
    const inputToken = prompt("Enter Admin Token for operational control authorization:");
    if (inputToken) {
      localStorage.setItem("deferra_admin_token", inputToken);
      res = await fetch(url, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-Admin-Token": inputToken
        },
        body: JSON.stringify(body)
      });
    }
  }
  return res;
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
    alert("Network error: " + err.message);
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
    alert("Network error: " + err.message);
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
    alert("Network error: " + err.message);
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
    alert("Network error: " + err.message);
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
    alert("Network error: " + err.message);
  }
}

// Initial Boot
window.addEventListener("DOMContentLoaded", () => {
  connectStream();
  loadShops();
  loadVerifierReport();
});


