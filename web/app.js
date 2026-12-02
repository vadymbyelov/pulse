/**
 * Pulse's browser application: rendering, JSON requests, and live refreshes.
 *
 * For a Java reader, this file combines a small controller with view templates.
 * The Go server owns authentication, authorization, checks, and persisted data;
 * this state object is only the browser's current view of that data.
 *
 * JavaScript runs these handlers on the browser event loop. An async function
 * returns a Promise (roughly a CompletableFuture); await yields while I/O is
 * pending rather than blocking a Java-style request thread. DOM changes still
 * happen synchronously when execution resumes.
 *
 * Security convention: escape API/user text with esc before interpolating it
 * into HTML. Trusted markup-producing helpers return HTML intentionally. The
 * HttpOnly session cookie stays under browser control and is never read here.
 *
 * @typedef {Object} Monitor
 * @property {string} id Database UUID used by the owner-scoped API.
 * @property {string} name Human-readable service name; escape before rendering.
 * @property {string} [url] Target URL, omitted from public snapshots.
 * @property {number} interval Configured time between checks, in seconds.
 * @property {number} [timeout] Request deadline in seconds, private to the owner.
 * @property {boolean} paused Whether automatic checks are paused.
 * @property {boolean} public Whether a published status page may show this monitor.
 * @property {string} state Last persisted state: pending, up, or down.
 * @property {?string} last_checked ISO timestamp, or null before the first check.
 * @property {?number} latency Last request duration in milliseconds.
 * @property {?number} uptime Sample-based success percentage over 24 hours.
 * @property {?number} average_latency Mean successful latency over 24 hours.
 * @property {number} check_count Number of samples in that 24-hour window.
 * @property {string} [error] Safe diagnostic text, omitted in public snapshots.
 *
 * @typedef {Object} Incident
 * @property {string} monitor_id UUID of the affected monitor.
 * @property {string} name Display name of the affected service.
 * @property {string} started ISO timestamp of the opening failed check.
 * @property {?string} resolved Recovery timestamp; null means still open.
 * @property {string} [cause] Private diagnostic summary, absent on public pages.
 *
 * @typedef {Object} ChartPoint
 * @property {string} at ISO timestamp at the five-minute bucket boundary.
 * @property {number} latency Mean successful latency in milliseconds.
 * @property {number} uptime Percentage of successful checks in this bucket.
 * @property {number} count Number of recorded checks in this bucket.
 */
"use strict";
// Keep one stable root element: delegated listeners survive replacing its children.
const root = document.getElementById("app");
// A small view model, not a second database. null means no value is loaded yet.
// selected/detail identify the open monitor. generation is a version stamp:
// changing identity or selection makes older asynchronous responses obsolete.
// stream owns the EventSource connection and must be closed when identity changes.
const state = {
  data: null,
  view: "monitors",
  selected: null,
  detail: null,
  signup: false,
  stream: null,
  generation: 0,
  refreshTask: null,
  freshness: null,
  connectionMessage: "",
  reconnectTimer: null,
  reconnectDelay: 1000,
  demoCommandPending: false,
  observabilityCommand: null,
};
// Public pages are selected by their URL, so they can work without signing in.
// The server still verifies that this slug exists and is currently published.
const slug = location.pathname.startsWith("/status/")
  ? location.pathname.split("/")[2]
  : null;
/**
 * Escape a value for insertion as HTML text or a quoted HTML attribute.
 *
 * This is the equivalent of HTML escaping in a Java template engine. It is
 * not a general URL sanitizer or a way to make arbitrary JavaScript safe.
 *
 * @param {*} value Any display value; null/undefined become an empty string.
 * @returns {string} Escaped text, not executable markup.
 */
const esc = (value) =>
  String(value ?? "").replace(
    /[&<>"']/g,
    (c) =>
      ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[
        c
      ],
  );
// Trusted, fixed SVG/HTML assets are embedded directly; no icon CDN is needed.
const logo = `<span class="brand"><svg viewBox="0 0 32 32" fill="none" aria-hidden="true"><rect width="32" height="32" rx="9" fill="#335de5"/><path d="M5 17h6l3-8 4 15 3-7h6" stroke="white" stroke-width="2" stroke-linejoin="round"/></svg>pulse<span class="dot"></span></span>`;
const icons = {
  monitors:
    '<rect x="3" y="4" width="18" height="13" rx="2"/><path d="M8 21h8M12 17v4M6 11h3l2-4 3 7 2-3h2"/>',
  incidents: '<circle cx="12" cy="12" r="9"/><path d="M12 7v6m0 3v1"/>',
  status:
    '<path d="M3 12h18M12 3a18 18 0 010 18 18 18 0 010-18z"/><circle cx="12" cy="12" r="9"/>',
};
/**
 * Wrap one built-in navigation drawing in an SVG element.
 *
 * The SVG is aria-hidden because the adjacent button text supplies its label.
 *
 * @param {string} name Key in the internal icons table, not arbitrary user input.
 * @returns {string} Trusted SVG markup for a decorative icon.
 */
const icon = (name) =>
  `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true">${icons[name]}</svg>`;
/**
 * Format a server timestamp for the browser’s locale and time zone.
 *
 * The server stores UTC; this helper changes presentation only. Java readers
 * can compare it to formatting an Instant with the viewer’s locale/zone.
 *
 * @param {?string} value ISO timestamp, or an absent value before any check exists.
 * @returns {string} A localized date/time or the awaiting-first-check message.
 */
const date = (value) =>
  value
    ? new Date(value).toLocaleString(undefined, {
        month: "short",
        day: "numeric",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
      })
    : "Awaiting first check";
/**
 * Describe an incident duration using whole seconds, minutes, or hours.
 *
 * Subtracting Date objects yields milliseconds. An unresolved duration is
 * recomputed when the page refreshes; this function starts no timer itself.
 *
 * @param {string} start Opening ISO timestamp.
 * @param {?string} end Recovery timestamp, or null for an ongoing incident.
 * @returns {string} Human-readable elapsed time, clamped to zero.
 */
const duration = (start, end) => {
  const sec = Math.max(
    0,
    Math.floor(((end ? new Date(end) : new Date()) - new Date(start)) / 1000),
  );
  return sec < 60
    ? `${sec}s`
    : sec < 3600
      ? `${Math.floor(sec / 60)}m ${sec % 60}s`
      : `${Math.floor(sec / 3600)}h ${Math.floor((sec % 3600) / 60)}m`;
};
/**
 * Format a nullable latency measurement.
 *
 * The deliberate == null check matches both null and undefined without
 * turning a real zero into “missing.” This differs from a truthiness test.
 *
 * @param {?number} value Milliseconds, including zero as a valid observation.
 * @returns {string} Rounded milliseconds, or an em dash when unknown.
 */
const ms = (value) => (value == null ? "—" : `${Math.round(value)} ms`);
/**
 * Format a nullable percentage with two decimal places.
 *
 * No multiplication by 100 belongs here; PostgreSQL already returns a percent.
 *
 * @param {?number} value Percentage already scaled from 0 to 100.
 * @returns {string} A percentage label or an em dash when unknown.
 */
const pct = (value) => (value == null ? "—" : `${Number(value).toFixed(2)}%`);
/**
 * Derive the display state from saved state, pause settings, and data age.
 *
 * This avoids calling a service healthy forever after workers stop. The age
 * threshold allows at least a minute and roughly two configured intervals.
 * It is a presentation rule; it does not create or resolve an incident.
 *
 * @param {Monitor} m Current monitor snapshot.
 * @returns {string} paused, pending, stale, up, or down.
 */
function effective(m) {
  if (m.paused) return "paused";
  if (!m.last_checked) return "pending";
  if (
    Date.now() - new Date(m.last_checked) >
    Math.max(m.interval * 2 + 20, 60) * 1000
  )
    return "stale";
  return m.state;
}
/**
 * Describe the time-sensitive states currently represented by the snapshot.
 *
 * Think of this as a small Java value-object fingerprint. Comparing strings
 * lets the clock redraw only when a service becomes stale, not every second.
 *
 * @returns {string} Ordered monitor IDs and their current effective states.
 */
function freshnessKey() {
  return state.data.monitors.map((m) => `${m.id}:${effective(m)}`).join("|");
}
/**
 * Reevaluate freshness even when the network cannot deliver another update.
 *
 * A stopped Pulse server cannot send a server-sent event announcing its own
 * outage.
 * This local clock therefore turns old observations into "No recent data."
 * Open dialogs remain intact so their unsaved input and keyboard focus survive.
 *
 * @returns {void} Redraws only if time has changed a displayed service state.
 */
function refreshFreshness() {
  if (
    !state.data ||
    state.freshness === freshnessKey() ||
    document.querySelector("dialog[open]")
  )
    return;
  if (slug) publicPage();
  else shell();
}
/**
 * Render the live-connection indicator from persistent browser state.
 *
 * Keeping the message outside the DOM prevents a freshness redraw from
 * accidentally replacing "Reconnecting" with an optimistic "Live" label.
 *
 * @returns {string} Escaped, accessible connection-indicator markup.
 */
function connectionIndicator() {
  return `<span class="live ${state.connectionMessage ? "offline" : ""}" id="live"><span class="dot"></span>${esc(state.connectionMessage || (slug ? "Live status" : "Live updates"))}</span>`;
}
/**
 * Update connection feedback without replacing the surrounding page.
 *
 * @param {string} message Connection warning, or an empty string when live.
 * @returns {void} Saves the message and updates the existing indicator, if any.
 */
function setConnectionMessage(message) {
  state.connectionMessage = message;
  const live = document.getElementById("live");
  if (live) {
    live.classList.toggle("offline", Boolean(message));
    live.innerHTML = `<span class="dot"></span>${esc(message || (slug ? "Live status" : "Live updates"))}`;
  }
}
/**
 * Cancel a manually scheduled stream reconnect, if one is waiting.
 *
 * EventSource normally owns its own retry timer. This timer belongs to our
 * fallback for streams that enter CLOSED after a failed HTTP handshake.
 *
 * @returns {void} Clears the browser timeout and forgets its identifier.
 */
function cancelReconnect() {
  clearTimeout(state.reconnectTimer);
  state.reconnectTimer = null;
}
/**
 * Discard account-specific browser state at an authentication boundary.
 *
 * Incrementing generation is like changing an optimistic-lock version in Java:
 * an older request may finish, but it no longer has permission to update views.
 * The signup/login choice is presentation state and is intentionally preserved.
 *
 * @returns {void} Clears workspace data, selection, and its live subscription.
 */
function resetWorkspace() {
  state.generation++;
  cancelReconnect();
  state.reconnectDelay = 1000;
  state.stream?.close();
  state.stream = null;
  state.data = null;
  state.selected = null;
  state.detail = null;
  state.view = "monitors";
  state.freshness = null;
  state.connectionMessage = "";
}
/**
 * Select a monitor, invalidating responses started for the previous selection.
 *
 * @param {?string} id Monitor UUID, or null to return to a workspace page.
 * @returns {void} Changes selection and clears the previous monitor's history.
 */
function selectMonitor(id) {
  state.generation++;
  state.selected = id;
  state.detail = null;
}
/**
 * Render a compact status badge for a monitor.
 *
 * Text labels remain meaningful to readers who cannot distinguish the colors.
 *
 * @param {Monitor} m Monitor whose effective display state should be shown.
 * @returns {string} Badge HTML with both text and color.
 */
function badge(m) {
  const value = effective(m);
  return `<span class="badge ${value}">${{ up: "● Operational", down: "● Down", paused: "Ⅱ Paused", pending: "◌ Pending", stale: "◌ No recent data" }[value] || "Unknown"}</span>`;
}
/**
 * Show a brief notification outside the replaceable page content.
 *
 * textContent inserts plain text safely. Storing timer on the function object
 * is legal JavaScript: functions are objects as well as callable values.
 *
 * @param {string} message Plain text describing an action or recoverable failure.
 * @returns {void} Updates the toast element and resets its five-second hide timer.
 */
function toast(message) {
  const el = document.getElementById("toast");
  el.textContent = message;
  el.hidden = false;
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => (el.hidden = true), 5000);
}
/**
 * Send a same-origin JSON request and normalize HTTP errors.
 *
 * The custom header is part of the server’s mutation/CSRF policy. Cookies are
 * sent by the browser, not copied into JavaScript. fetch rejects network errors
 * but does not reject 4xx/5xx automatically, so response.ok must be checked.
 * @throws {Error} Network, JSON-decoding, or API failure; API errors carry status.
 *
 * @param {string} path Application-relative API path.
 * @param {string} [method="GET"] HTTP verb.
 * @param {*} [data] JSON-serializable body; undefined means no body.
 * @returns {Promise<Object>} Parsed response body after a successful HTTP status.
 */
async function api(path, method = "GET", data) {
  const options = {
    method,
    credentials: "same-origin",
    headers: { "X-Pulse-Request": "1" },
  };
  if (data !== undefined) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(data);
  }
  // await pauses this async function until the Promise settles; other browser
  // events keep running. The request options are local to this call.
  const response = await fetch(path, options);
  let body;
  try {
    body = await response.json();
  } catch {
    throw Error("The server returned an unexpected response.");
  }
  if (!response.ok) {
    const error = Error(body.error || "Request failed");
    error.status = response.status;
    throw error;
  }
  return body;
}
/**
 * Render the sign-in or registration screen from state.signup.
 *
 * Form submission is handled by the delegated listener below. Closing the
 * stream prevents a logged-out view from keeping an old subscription alive.
 *
 * @returns {void} Replaces the root content and closes any previous live stream.
 */
function authPage() {
  // Clear identity-specific state as well as the DOM. A delayed request from
  // the previous workspace must never repaint this authentication screen.
  resetWorkspace();
  root.innerHTML = `<div class="auth"><section class="auth-story">${logo}<div><p class="eyebrow">Know before your customers do</p><h1>A clear view of<br>every heartbeat.</h1><p>Monitor your services, understand every outage, and keep your customers in the loop.</p><div class="mini-service"><span>One place for service health</span><span class="badge">Pulse V1</span></div></div><div class="auth-footer">HTTP monitoring · Incident history · Public status pages</div></section><main class="auth-card"><p class="eyebrow">Your operations, in focus</p><h1>${state.signup ? "Create your workspace" : "Welcome back"}</h1><p class="subtitle">${state.signup ? "Start with your first service." : "Sign in to see how your services are doing."}</p><form id="auth-form">${state.signup ? '<div class="field"><label for="name">Workspace name</label><input id="name" name="name" required maxlength="80" autocomplete="organization" placeholder="Acme Engineering"></div>' : ""}<div class="field"><label for="email">Email address</label><input id="email" name="email" type="email" required autocomplete="email" maxlength="254" placeholder="you@company.com"></div><div class="field"><label for="password">Password</label><input id="password" name="password" type="password" required ${state.signup ? 'minlength="12"' : ""} maxlength="128" autocomplete="${state.signup ? "new-password" : "current-password"}">${state.signup ? "<small>Use at least 12 characters.</small>" : ""}</div><div class="error" id="auth-error" role="alert"></div><button class="primary" type="submit">${state.signup ? "Create workspace" : "Sign in"} →</button></form><p class="auth-switch">${state.signup ? "Already have an account?" : "New to Pulse?"} <button class="text-button" data-action="auth-toggle">${state.signup ? "Sign in" : "Create a workspace"}</button></p></main></div>`;
}
/**
 * Render the authenticated workspace navigation and selected page.
 *
 * Requires state.data from an authenticated dashboard response. map transforms
 * fixed navigation entries into HTML, similar to Java Stream.map plus joining.
 *
 * @returns {void} Replaces the shell and then renders its content.
 */
function shell() {
  const a = state.data.account;
  const demoFocus = document.activeElement?.dataset?.demoCommand;
  const demoSummaryFocused = document.activeElement?.id === "demo-controls-summary";
  // Live snapshots rebuild the page. Preserve the disclosure while it is visible.
  const demoOpen = document.getElementById("demo-controls")?.open;
  const observabilityFocus = document.activeElement?.dataset?.observabilityCommand;
  root.innerHTML = `<div class="shell"><aside class="sidebar">${logo}<div class="workspace">WORKSPACE<strong>${esc(a.name)}</strong></div><nav class="nav" aria-label="Main navigation">${[
    ["monitors", "Overview"],
    ["incidents", "Incidents"],
    ["status", "Status page"],
  ]
    .map(
      ([key, label]) =>
        `<button data-view="${key}" class="${state.view === key ? "active" : ""}">${icon(key)}${label}</button>`,
    )
    .join(
      "",
    )}</nav><div class="sidebar-bottom"><span class="dot"></span> Single-location monitoring<br>${esc(a.email)}<button data-action="logout">Sign out</button></div></aside><main class="main"><div class="topbar"><span>Workspace / ${esc({ monitors: "Overview", incidents: "Incidents", status: "Status page" }[state.view])}</span>${connectionIndicator()}</div><div id="content"></div></main></div>`;
  renderContent(demoOpen);
  if (demoFocus) document.querySelector(`[data-demo-command="${demoFocus}"]`)?.focus();
  if (demoSummaryFocused) document.getElementById("demo-controls-summary")?.focus();
  if (observabilityFocus) document.querySelector(`[data-observability-command="${observabilityFocus}"]`)?.focus();
  state.freshness = freshnessKey();
}
/**
 * Build a reusable page heading and optional action area.
 *
 * This helper intentionally accepts markup and does not escape it again.
 * Callers supplying monitor names or URLs must call esc at the call site.
 *
 * @param {string} title Trusted/escaped heading content.
 * @param {string} subtitle Trusted/escaped descriptive content.
 * @param {string} [action=""] Trusted button or action markup.
 * @returns {string} Heading HTML.
 */
function heading(title, subtitle, action = "") {
  return `<div class="heading"><div><p class="eyebrow">Service monitoring</p><h1>${title}</h1><p class="subtitle">${subtitle}</p></div>${action}</div>`;
}
/**
 * Compute the overview cards from the current dashboard snapshot.
 *
 * Uptime is weighted by sample count, so a quiet monitor does not count as
 * much as one with many checks. Latency is instead the mean of per-monitor
 * means, as its label says. Empty data remains unknown instead of claiming 100%.
 *
 * @returns {string} HTML for service count, uptime, latency, and open incidents.
 */
function stats() {
  // reduce folds a collection into one value, much like a Java Stream reduction.
  // Only observed samples contribute; missing checks must not imply success.
  const monitors = state.data.monitors,
    active = monitors.filter((m) => !m.paused),
    up = active.filter((m) => effective(m) === "up").length,
    total = monitors.reduce((n, m) => n + m.check_count, 0),
    uptime = total
      ? monitors.reduce((n, m) => n + (m.uptime || 0) * m.check_count, 0) /
        total
      : null,
    latencies = monitors.filter((m) => m.average_latency != null),
    average = latencies.length
      ? latencies.reduce((n, m) => n + m.average_latency, 0) / latencies.length
      : null,
    incidents = state.data.incidents.filter((i) => !i.resolved).length;
  return `<div class="stats">${[
    [
      "Services online",
      `${up}<span class="note"> / ${active.length}</span>`,
      "Active monitors",
      "good",
    ],
    ["Uptime · 24 hours", pct(uptime), "Successful checks / all checks", ""],
    ["Average latency", ms(average), "Mean across monitors · 24h", ""],
    [
      "Open incidents",
      incidents,
      incidents ? "Investigation needed" : "No active outages",
      incidents ? "bad" : "good",
    ],
  ]
    .map(
      ([label, value, foot, cl]) =>
        `<div class="stat"><div class="label">${label}</div><div class="value ${cl}">${value}</div><div class="foot">${foot}</div></div>`,
    )
    .join("")}</div>`;
}
/**
 * Render monitor rows or the first-monitor empty state.
 *
 * Buttons carry data-monitor IDs consumed by the delegated click handler.
 * The local demo shortcut appears only when the server advertises a demo URL.
 *
 * @returns {string} Monitor-list HTML using state.data.monitors.
 */
function monitorList() {
  const monitors = state.data.monitors;
  return `<section class="panel"><div class="panel-head"><h2>Your monitors <span class="count">${monitors.length}</span></h2><span>Checks run automatically</span></div>${monitors.length ? `<div class="monitor-head"><span>Service</span><span>Status</span><span>Uptime · 24h</span><span>Latency</span><span>Interval</span></div>${monitors.map((m) => `<div class="monitor-row"><div><button class="monitor-name" data-monitor="${esc(m.id)}">${esc(m.name)} ↗</button><span class="url" title="${esc(m.url)}">${esc(m.url)}</span></div>${badge(m)}<span>${pct(m.uptime)}</span><span>${ms(m.latency)}</span><span class="note">${m.interval}s</span></div>`).join("")}` : `<div class="empty"><h3>Your first heartbeat starts here.</h3><p>Add a website or API and Pulse will check it automatically.</p><button class="primary" data-action="add">+ Add your first monitor</button>${state.data.demo_url ? '<p><button class="text-button" data-action="demo">Or add the local demo service</button></p>' : ""}</div>`}</section>`;
}
/**
 * Render an incident timeline, including ongoing and resolved outages.
 *
 * slice limits display without mutating the source array. The public API
 * omits causes, so public rendering falls back to a neutral service message.
 *
 * @param {Incident[]} items Ordered incident snapshot from the server.
 * @param {number} [limit=100] Maximum number of entries to display.
 * @returns {string} Timeline HTML or a descriptive empty state.
 */
function incidents(items, limit = 100) {
  const list = items.slice(0, limit);
  return list.length
    ? list
        .map(
          (i) =>
            `<article class="incident ${i.resolved ? "" : "open"}"><span class="symbol" aria-hidden="true">${i.resolved ? "✓" : "!"}</span><div class="text"><h3>${esc(i.name)} — ${i.resolved ? "recovered" : "outage detected"}</h3><p>${esc(i.cause || "Service unavailable")} · ${duration(i.started, i.resolved)}${i.resolved ? " total downtime" : " and counting"}</p><p>Started ${date(i.started)}${i.resolved ? ` · Recovered ${date(i.resolved)}` : ""}</p></div><span class="badge ${i.resolved ? "up" : "down"}">${i.resolved ? "Resolved" : "Ongoing"}</span></article>`,
        )
        .join("")
    : '<div class="empty"><h3>No incidents to report.</h3><p>When a check fails, its incident will appear here.</p></div>';
}
/**
 * Render the local demo controls and explain what the next scheduled check does.
 * @returns {string} A panel for local demo mode, or an empty string otherwise.
 */
function demoControls(open) {
  if (!state.data.demo_controls) return "";
  const monitors = state.data.monitors.filter((m) => m.url === state.data.demo_url);
  const active = monitors.some((m) => !m.paused);
  const pending = state.demoCommandPending ? ' aria-disabled="true"' : "";
  const setup = active
    ? "Start with the demo monitor Up. Cause an outage, wait for an incident to appear, then restore the service. Pulse records each change on its next check."
    : monitors.length
      ? "Resume the demo monitor before testing an outage."
      : 'Add the demo monitor so Pulse can detect the outage. <button class="text-button" data-action="demo">Add demo monitor</button>';
  return `<details class="panel" id="demo-controls"${open ? " open" : ""}><summary class="panel-head" id="demo-controls-summary"><h2>Demo service controls</h2></summary><div class="card-body"><p>Start the local sample with <code>make demo</code>. These controls affect the sample shared by local demo workspaces.</p><p>${setup}</p><div class="actions"><button class="danger" data-demo-command="fail"${active ? "" : " disabled"}${pending}>Cause outage</button><button data-demo-command="recover"${pending}>Restore service</button></div></div></details>`;
}

/**
 * Change the local sample's response, then wait for normal live check updates.
 * @param {string} command The demo service's fail or recover action.
 * @returns {Promise<void>} Shows the result for the workspace that sent it.
 */
async function runDemoCommand(command) {
  if (!state.data?.demo_controls || state.demoCommandPending) return;
  const accountID = state.data.account.id;
  state.demoCommandPending = true;
  shell();
  try {
    await api(`/api/demo/${command}`, "POST", {});
    if (state.data?.account.id === accountID) {
      toast(command === "fail"
        ? "Demo service is returning HTTP 503. Wait for the next check to open an incident."
        : "Demo service is returning HTTP 200. The next successful check records recovery.");
    }
  } catch (error) {
    if (state.data?.account.id === accountID) toast(error.message);
  } finally {
    state.demoCommandPending = false;
    if (state.data && state.view === "incidents" && !state.selected && !document.querySelector("dialog[open]")) shell();
  }
}

function observabilityControls() {
  if (!state.data.grafana_url) return "";
  const pending = state.observabilityCommand ? ' aria-disabled="true"' : "";
  return `<section class="panel" aria-labelledby="observability-heading"><div class="panel-head"><h2 id="observability-heading">Grafana and Prometheus</h2></div><div class="card-body"><a class="status-link" href="${esc(state.data.grafana_url)}" target="_blank" rel="noopener">Open Grafana dashboard ↗</a><div class="actions"><button data-observability-command="start"${pending}>${state.observabilityCommand === "start" ? "Starting…" : "Start"}</button><button data-observability-command="stop"${pending}>${state.observabilityCommand === "stop" ? "Stopping…" : "Stop"}</button></div></div></section>`;
}

async function runObservabilityCommand(action) {
  if (!state.data?.grafana_url || state.observabilityCommand) return;
  const accountID = state.data.account.id;
  state.observabilityCommand = action;
  shell();
  try {
    await api("/api/demo/observability", "POST", { action });
    if (state.data?.account.id === accountID) {
      toast(action === "start" ? "Grafana and Prometheus started." : "Grafana and Prometheus stopped.");
    }
  } catch (error) {
    if (state.data?.account.id === accountID) toast(error.message);
  } finally {
    state.observabilityCommand = null;
    if (state.data && state.view === "status" && !state.selected) shell();
  }
}

/**
 * Choose and render the current private workspace view.
 *
 * The view model selects overview, incidents, or publication settings.
 * Publication is a server-side flag; hiding or showing a browser panel alone
 * never changes who can access data.
 *
 * @returns {void} Updates #content or delegates to the selected monitor detail view.
 */
function renderContent(demoOpen = false) {
  if (state.selected) {
    renderDetail();
    return;
  }
  const el = document.getElementById("content");
  if (state.view === "monitors") {
    el.innerHTML =
      heading(
        "Service overview",
        "A live picture of your services. Every check, in one place.",
        '<button class="primary" data-action="add">+ Add monitor</button>',
      ) +
      stats() +
      monitorList() +
      `<section class="panel"><div class="panel-head"><h2>Recent incidents</h2><button class="text-button" data-view="incidents">View all →</button></div>${incidents(state.data.incidents, 4)}</section><p class="note">Checks originate from this Pulse server. Uptime is sample-based; paused periods and missed checks are not counted as successes.</p>`;
  } else if (state.view === "incidents") {
    el.innerHTML =
      heading(
        "Incident history",
        "From the first failed check to confirmed recovery.",
      ) +
      `<section class="panel"><div class="panel-head"><h2>Latest incidents</h2><span>Most recent 100 · ongoing first</span></div>${incidents(state.data.incidents)}</section>` +
      demoControls(demoOpen);
  } else {
    const a = state.data.account;
    el.innerHTML =
      heading(
        "Your public status page",
        "Keep your customers informed with a page they can trust.",
      ) +
      `<section class="panel"><div class="panel-head"><h2>${esc(a.name)} status</h2><span class="badge ${a.published ? "up" : ""}">${a.published ? "Published" : "Unpublished"}</span></div><div class="card-body"><h3>One link. A shared view of reliability.</h3><p class="subtitle">Visitors see public monitor names, service health, uptime, and incidents. URLs and private diagnostics stay in your workspace.</p><a class="status-link" href="/status/${esc(a.slug)}" target="_blank" rel="noopener">${esc(location.origin)}/status/${esc(a.slug)} ↗</a><div class="actions"><button class="primary" data-action="publish">${a.published ? "Unpublish page" : "Publish status page"}</button><button data-action="copy">Copy link</button></div><p class="note">${state.data.monitors.filter((m) => m.public).length} monitors are visible on this page. Manage each monitor’s visibility in its detail view.</p></div></section>` +
      observabilityControls();
  }
}
/**
 * Build an SVG chart from real five-minute database aggregates.
 *
 * Coordinates map timestamps and values into an SVG viewBox. A new M command
 * starts a segment after a gap; L extends one. No synthetic observations are
 * added. A latency bucket with no successful check is currently represented
 * as zero by the API, and the detail-page note explains that convention.
 *
 * @param {ChartPoint[]} points Chronological observations from the last 24 hours.
 * @param {string} key Either latency or uptime, selecting the vertical measurement.
 * @returns {string} Chart HTML or a no-observations placeholder.
 */
function chart(points, key) {
  if (!points.length)
    return '<div class="empty">Charts appear after the first completed check.</div>';
  // SVG has a top-left origin, so larger measurements move y upward by
  // subtracting from the chart baseline. A minimum range handles a single bucket.
  const start = new Date(points[0].at).getTime(),
    last = new Date(points.at(-1).at).getTime(),
    range = Math.max(last - start, 300000),
    max =
      key === "uptime"
        ? 100
        : Math.max(1, ...points.map((p) => p.latency)) * 1.15;
  const coords = points.map((p) => ({
    x: 45 + ((new Date(p.at).getTime() - start) / range) * 650,
    y: 145 - (p[key] / max) * 120,
    at: new Date(p.at).getTime(),
  }));
  let path = "";
  coords.forEach((p, i) => {
    path += `${i === 0 || p.at - coords[i - 1].at > 600000 ? "M" : "L"}${p.x},${p.y} `;
  });
  return `<div class="chart"><svg viewBox="0 0 720 170" role="img" aria-label="${key === "uptime" ? "Uptime percentage" : "Average successful response latency in milliseconds"} over time">${[0, 0.5, 1].map((n) => `<line x1="45" x2="700" y1="${145 - n * 120}" y2="${145 - n * 120}" class="grid-line"/><text x="0" y="${149 - n * 120}">${Math.round(max * n)}${key === "uptime" ? "%" : ""}</text>`).join("")}<path d="${path}" class="line ${key === "uptime" ? "uptime" : ""}"/>${coords.map((p, i) => `<circle cx="${p.x}" cy="${p.y}" r="3" fill="${key === "uptime" ? "#28a78c" : "#4670ec"}"><title>${esc(date(points[i].at))}: ${points[i][key].toFixed(2)}${key === "uptime" ? "%" : " ms"} (${points[i].count} checks)</title></circle>`).join("")}</svg></div><div class="chart-labels"><span>${date(points[0].at)}</span><span>${date(points.at(-1).at)}</span></div>`;
}
/**
 * Render the selected monitor’s controls, charts, checks, and incidents.
 *
 * Shows loading state until detail is present. Ownership is enforced by the
 * API before this data reaches the browser; filtering incident rows here is
 * only a display convenience, never the security boundary.
 *
 * @returns {void} Updates #content using state.detail and the latest monitor snapshot.
 */
function renderDetail() {
  const el = document.getElementById("content");
  if (!state.detail) {
    el.innerHTML = '<div class="empty">Loading monitor…</div>';
    return;
  }
  const d = state.detail,
    m = state.data.monitors.find((x) => x.id === state.selected) || d.monitor;
  el.innerHTML = `<button class="text-button back" data-action="back">← All monitors</button>${heading(esc(m.name), esc(m.url), badge(m))}<div class="actions spacer"><button data-action="pause">${m.paused ? "Resume checks" : "Pause checks"}</button><button data-action="visibility">${m.public ? "Make private" : "Show on status page"}</button><button class="danger" data-action="delete">Delete monitor</button></div><p class="note">Every ${m.interval}s · ${m.timeout}s timeout · Last checked ${date(m.last_checked)}${m.error ? ` · <span class="bad">${esc(m.error)}</span>` : ""}</p><div class="charts"><section class="panel"><div class="panel-head"><h2>Response time</h2><span>5-minute mean · ms</span></div>${chart(d.chart, "latency")}</section><section class="panel"><div class="panel-head"><h2>Uptime</h2><span>5-minute success rate</span></div>${chart(d.chart, "uptime")}</section></div><p class="note">Last 24 hours of recorded checks. Response time includes successful checks only; buckets with no successes show 0. Gaps longer than 10 minutes are disconnected.</p><section class="panel"><div class="panel-head"><h2>Recent checks</h2><span>Latest 30</span></div>${d.checks.length ? `<div class="table-scroll"><table><thead><tr><th>Time</th><th>Result</th><th>HTTP</th><th>Duration</th><th>Details</th></tr></thead><tbody>${d.checks.map((c) => `<tr><td>${date(c.at)}</td><td><span class="badge ${c.success ? "up" : "down"}">${c.success ? "Passed" : "Failed"}</span></td><td>${c.status || "—"}</td><td>${ms(c.latency)}</td><td>${esc(c.error) || "OK"}</td></tr>`).join("")}</tbody></table></div>` : '<div class="empty">Waiting for the first check.</div>'}</section><section class="panel"><div class="panel-head"><h2>Incident timeline</h2></div>${incidents(state.data.incidents.filter((i) => i.monitor_id === m.id))}</section>`;
}
/**
 * Render the unauthenticated, published service status page.
 *
 * A down service takes priority in the banner. Pending, paused, stale, or no
 * services produce an uncertain state rather than an all-operational claim.
 * Public data is filtered by the Go server before this function sees it.
 *
 * @returns {void} Replaces the root with redacted status and incident information.
 */
function publicPage() {
  const d = state.data,
    monitors = d.monitors,
    down = monitors.some((m) => effective(m) === "down"),
    unknown =
      monitors.length === 0 ||
      monitors.some((m) => !["up", "down"].includes(effective(m))),
    title = down
      ? "Some services are experiencing issues"
      : unknown
        ? "Waiting for current service data"
        : "All systems operational";
  root.innerHTML = `<main class="public-shell"><header class="public-head">${logo}${connectionIndicator()}</header><p class="eyebrow">Service status</p><h1>${esc(d.account.name)}</h1><p class="subtitle">Service health and incident updates, all in one place.</p><section class="status-banner ${down ? "down" : unknown ? "unknown" : ""}"><span class="symbol">${down ? "!" : unknown ? "◌" : "✓"}</span><div><h2>${title}</h2><p>Updated ${date(d.now)} · Checks from one location</p></div></section><section class="panel"><div class="panel-head"><h2>Services</h2><span>Uptime over the last 24 hours</span></div>${monitors.length ? monitors.map((m) => `<div class="public-service"><div><h3>${esc(m.name)}</h3><p>${pct(m.uptime)} uptime · ${ms(m.latency)} last response</p></div>${badge(m)}</div>`).join("") : '<div class="empty">No public services have been added yet.</div>'}</section><section class="panel"><div class="panel-head"><h2>Incident history</h2></div>${incidents(d.incidents)}</section><p class="footer">Powered by Pulse · Uptime reflects recorded checks, not unobserved time.</p></main>`;
  state.freshness = freshnessKey();
}
/**
 * Queue a snapshot reload for the current identity and monitor selection.
 *
 * Calls for the same generation share one Promise, like sharing an in-flight
 * CompletableFuture in Java. Another event queues one more pass instead of
 * losing that update. A changed generation can start immediately, even if an
 * obsolete network request is slow; its response will be ignored below.
 *
 * @returns {Promise<void>} Settles after this generation's queued refreshes finish.
 */
function refresh() {
  if (state.refreshTask?.generation === state.generation) {
    state.refreshTask.queued = true;
    return state.refreshTask.promise;
  }
  const task = { generation: state.generation, queued: false, promise: null };
  state.refreshTask = task;
  task.promise = (async () => {
    do {
      task.queued = false;
      await loadSnapshot(task.generation);
    } while (task.queued && state.generation === task.generation);
  })().finally(() => {
    // An old request must not clear the task belonging to a newer selection.
    if (state.refreshTask === task) state.refreshTask = null;
  });
  return task.promise;
}
/**
 * Fetch and commit one coherent snapshot for a particular view generation.
 *
 * Keep responses local until every await completes and the version still
 * matches. This prevents monitor A's checks appearing under monitor B's name,
 * and prevents a delayed response from restoring a workspace after logout.
 * A missing monitor returns to the overview, including deletion in another tab.
 *
 * @param {number} generation Identity/selection version captured by refresh.
 * @returns {Promise<void>} Resolves after rendering or handling a current error.
 */
async function loadSnapshot(generation) {
  let selected = state.selected;
  try {
    const data = await api(
      slug ? `/api/public/${encodeURIComponent(slug)}` : "/api/dashboard",
    );
    if (generation !== state.generation) return;
    const changedAccount =
      !slug && state.data && state.data.account.id !== data.account.id;
    if (changedAccount || !data.monitors.some((m) => m.id === selected))
      selected = null;
    let detail = null;
    if (selected) {
      try {
        detail = await api(`/api/monitors/${selected}`);
      } catch (error) {
        if (error.status !== 404) throw error;
        // Deletion may happen between the dashboard and detail requests. Do
        // not let that otherwise valid dashboard get trapped behind an error.
        data.monitors = data.monitors.filter((m) => m.id !== selected);
        selected = null;
      }
    }
    if (generation !== state.generation) return;
    state.data = data;
    state.selected = selected;
    state.detail = detail;
    if (changedAccount) {
      state.view = "monitors";
      connect();
    }
    if (state.stream?.readyState === EventSource.OPEN) setConnectionMessage("");
    // Data may refresh while a form is open, but rebuilding the DOM here would
    // discard the user's unsaved input. The close handler redraws afterward.
    if (!changedAccount && document.querySelector("dialog[open]")) return;
    if (slug) publicPage();
    else shell();
  } catch (error) {
    // An obsolete 401 is just as stale as an obsolete successful response.
    if (generation !== state.generation) return;
    if (error.status === 401 && !slug) {
      state.signup = false;
      authPage();
    } else if (error.status === 404 && slug) {
      resetWorkspace();
      root.innerHTML = `<main class="public-shell">${logo}<div class="empty"><h1>Status page unavailable</h1><p>This page is unpublished or does not exist.</p></div></main>`;
    } else {
      toast(error.message);
      setConnectionMessage("Updates unavailable · retrying");
      if (!state.data) {
        root.innerHTML = `<main class="public-shell">${logo}<div class="empty"><h1>Could not connect</h1><p>${esc(error.message)}</p><button data-action="retry">Try again</button></div></main>`;
      }
    }
  }
}
/**
 * Open a single server-sent event subscription for the current page.
 *
 * EventSource reconnects automatically after transport failures. update events
 * request a fresh snapshot; revoked explicitly closes the connection and
 * reloads access state. Empty events carry no private account or monitor data.
 * A rejected reconnect handshake can leave EventSource permanently CLOSED;
 * that case gets a separate retry with a delay capped at thirty seconds.
 *
 * @returns {void} Replaces state.stream and attaches event callbacks.
 */
function connect() {
  cancelReconnect();
  state.stream?.close();
  const stream = new EventSource(
    slug ? `/api/public/${encodeURIComponent(slug)}/events` : "/api/events",
  );
  state.stream = stream;
  setConnectionMessage("Connecting…");
  // The stream reports “something changed”; the JSON endpoint remains the
  // source of data and the place where authorization/redaction are enforced.
  stream.addEventListener("update", () => {
    if (state.stream === stream) refresh();
  });
  // Revocation is an application event, not a transient connection error.
  // Explicitly close so EventSource does not reconnect indefinitely.
  stream.addEventListener("revoked", () => {
    if (state.stream !== stream) return;
    cancelReconnect();
    state.stream = null;
    stream.close();
    refresh();
  });
  stream.onopen = () => {
    if (state.stream !== stream) return;
    cancelReconnect();
    state.reconnectDelay = 1000;
    setConnectionMessage("");
  };
  stream.onerror = () => {
    if (state.stream !== stream) return;
    setConnectionMessage("Reconnecting…");
    // CONNECTING means the browser already intends to retry. Starting another
    // connection then would duplicate traffic and deliver competing events.
    if (
      stream.readyState !== EventSource.CLOSED ||
      state.reconnectTimer !== null
    )
      return;
    state.reconnectTimer = setTimeout(async () => {
      // Like checking an owner token in Java, this identity guard also protects
      // against callbacks already queued when logout cancels their timeout.
      if (state.stream !== stream) return;
      state.reconnectTimer = null;
      if (stream.readyState !== EventSource.CLOSED) return;
      // EventSource hides the HTTP status of a failed handshake. A normal JSON
      // request can distinguish a temporary outage from 401/404 access loss.
      // refresh clears revoked identity/public data, but retains the snapshot
      // on transient errors so a bounded reconnect can still recover later.
      await refresh();
      // Logout, account switching, or another connection may have happened
      // while we awaited the snapshot. Only the stream we own may reconnect.
      if (state.stream === stream && state.data) connect();
    }, state.reconnectDelay);
    state.reconnectDelay = Math.min(state.reconnectDelay * 2, 30000);
  };
}
/**
 * Open the create-monitor form using the browser’s native dialog.
 *
 * The native dialog provides focus/modal behavior. Its close listener removes
 * the element and redraws the workspace. Submission is handled centrally so
 * recreating the dialog does not require another permanent root listener.
 *
 * @returns {void} Appends a modal dialog and displays it with showModal().
 */
function monitorDialog() {
  const dialog = document.createElement("dialog");
  dialog.innerHTML = `<h2>Add a monitor</h2><p class="subtitle">A simple HTTP check. A clear signal.</p><form id="monitor-form"><div class="field"><label for="monitor-name">Service name</label><input id="monitor-name" name="name" required maxlength="80" placeholder="Production API"></div><div class="field"><label for="monitor-url">URL to check</label><input id="monitor-url" name="url" type="url" required maxlength="2048" placeholder="https://api.example.com/health"><small>HTTP GET · 2xx responses count as healthy.</small></div><div class="row"><div class="field"><label for="interval">Check every</label><select name="interval" id="interval"><option value="30">30 seconds</option><option value="60" selected>1 minute</option><option value="300">5 minutes</option></select></div><div class="field"><label for="timeout">Timeout</label><select name="timeout" id="timeout"><option value="5">5 seconds</option><option value="10" selected>10 seconds</option><option value="15">15 seconds</option></select></div></div><label class="check-label"><input type="checkbox" name="public"> Show on public status page</label><div class="error" id="monitor-error" role="alert"></div><div class="dialog-actions"><button type="button" data-action="cancel">Cancel</button><button class="primary" type="submit">Create monitor</button></div></form>`;
  root.append(dialog);
  dialog.addEventListener("close", () => {
    dialog.remove();
    if (state.data) shell();
  });
  dialog.showModal();
}
/**
 * Handle auth and create-monitor forms through one delegated listener.
 *
 * @param {SubmitEvent} event Bubbling submission from a form under root.
 * @returns {Promise<void>} Persists the input, refreshes the screen, or displays an error.
 *
 * preventDefault stops native page navigation. FormData reads the current fields;
 * Boolean checkboxes use has(), and numeric select values need Number conversion.
 * The submit button is disabled while the request runs and re-enabled in finally.
 */
root.addEventListener("submit", async (event) => {
  event.preventDefault();
  const form = event.target,
    button = form.querySelector('button[type="submit"]');
  button.disabled = true;
  try {
    const f = new FormData(form);
    if (form.id === "auth-form") {
      const payload = { email: f.get("email"), password: f.get("password") };
      if (state.signup) payload.name = f.get("name");
      await api(state.signup ? "/api/register" : "/api/login", "POST", payload);
      resetWorkspace();
      state.signup = false;
      await refresh();
      if (state.data) connect();
    } else if (form.id === "monitor-form") {
      await api("/api/monitors", "POST", {
        name: f.get("name"),
        url: f.get("url"),
        interval: Number(f.get("interval")),
        timeout: Number(f.get("timeout")),
        public: f.has("public"),
      });
      form.closest("dialog").close();
      await refresh();
      toast("Monitor created. Its first check will run shortly.");
    }
  } catch (error) {
    const el = form.querySelector(".error");
    if (el) el.textContent = error.message;
    else toast(error.message);
  } finally {
    button.disabled = false;
  }
});
/**
 * Dispatch navigation and workspace actions from buttons under the stable root.
 *
 * @param {MouseEvent} event Bubbling click, possibly originating inside an SVG/icon.
 * @returns {Promise<void>} Completes the chosen action or shows a failure toast.
 *
 * closest("button") finds the owning control even when a nested element was hit.
 * data-* attributes express intent; they are not authorization. The Go handlers
 * check ownership for every mutation. Deletion requires explicit UI confirmation.
 */
root.addEventListener("click", async (event) => {
  const button = event.target.closest("button");
  if (!button) return;
  const command = button.dataset.demoCommand;
  if (command === "fail" || command === "recover") {
    if (!button.disabled) await runDemoCommand(command);
    return;
  }
  const observabilityCommand = button.dataset.observabilityCommand;
  if (observabilityCommand === "start" || observabilityCommand === "stop") {
    await runObservabilityCommand(observabilityCommand);
    return;
  }
  const action = button.dataset.action;
  try {
    if (button.dataset.view) {
      state.view = button.dataset.view;
      selectMonitor(null);
      shell();
      return;
    }
    if (button.dataset.monitor) {
      selectMonitor(button.dataset.monitor);
      renderContent();
      await refresh();
      return;
    }
    if (!action) return;
    if (action === "auth-toggle") {
      state.signup = !state.signup;
      authPage();
      return;
    }
    if (action === "add") {
      monitorDialog();
      return;
    }
    if (action === "cancel") {
      button.closest("dialog").close();
      return;
    }
    if (action === "back") {
      selectMonitor(null);
      renderContent();
      return;
    }
    if (action === "retry") {
      await refresh();
      if (state.data) connect();
      return;
    }
    button.disabled = true;
    if (action === "logout") {
      await api("/api/logout", "POST", {});
      state.signup = false;
      authPage();
      return;
    }
    if (action === "demo") {
      await api("/api/monitors", "POST", {
        name: "Demo API",
        url: state.data.demo_url,
        interval: 5,
        timeout: 5,
        public: true,
      });
      toast("Demo monitor added. Start the demo service with make demo.");
    }
    if (action === "publish") {
      // A live refresh may replace state while this request is pending. Keep
      // its intended value local so the success message describes this action.
      const published = !state.data.account.published;
      await api("/api/status", "PATCH", { published });
      toast(published ? "Status page published." : "Status page unpublished.");
    }
    if (action === "copy") {
      await navigator.clipboard.writeText(
        `${location.origin}/status/${state.data.account.slug}`,
      );
      toast("Status page link copied.");
      return;
    }
    if (["pause", "visibility"].includes(action)) {
      const m = state.data.monitors.find((m) => m.id === state.selected);
      // PATCH expresses only the user's chosen change. Sending the other
      // flag from this snapshot could undo a concurrent action or another tab.
      const change =
        action === "pause" ? { paused: !m.paused } : { public: !m.public };
      await api(`/api/monitors/${m.id}`, "PATCH", change);
    }
    if (action === "delete") {
      if (!confirm("Delete this monitor and all its checks and incidents?"))
        return;
      const deletedID = state.selected;
      await api(`/api/monitors/${deletedID}`, "DELETE");
      // Navigating to another monitor is allowed while deletion runs. Only
      // close the detail page if it still belongs to the removed monitor.
      if (state.selected === deletedID) selectMonitor(null);
      toast("Monitor deleted.");
    }
    await refresh();
  } catch (error) {
    toast(error.message);
  } finally {
    button.disabled = false;
  }
});
// This clock is local to the browser: unlike a server-sent event heartbeat,
// it keeps working
// when the server or network is unavailable. It redraws only state transitions.
setInterval(refreshFreshness, 1000);
/**
 * Bootstrap the current URL: load its initial data, then subscribe to updates.
 *
 * @returns {Promise<void>} Completes initial loading and stream setup.
 *
 * The trailing () invokes this anonymous async function immediately. This is an
 * IIFE, a small alternative to a Java main-like bootstrap class in browser code.
 * A login/unavailable screen has no state.data and therefore opens no stream.
 */
(async () => {
  await refresh();
  if (state.data) connect();
})();
