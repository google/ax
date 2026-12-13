"use strict";

// uniharness web UI: a minimal chat and inspector backed by the private
// /ui/api/ bridge to ax.v1alpha1.AgentService on the same origin. All content
// is rendered with textContent; nothing is ever inserted as HTML.

const $ = (id) => document.getElementById(id);

const EVENT_TYPES = [
  "state", "input", "output", "thinking", "tool_use", "tool_result",
  "error", "permission_request", "permission_response",
];
const GROUPABLE = new Set(["output", "thinking"]);
const STORAGE_KEY = "uniharness.sessions.v2";     // [{id, title}] in localStorage
const INSPECTOR_KEY = "uniharness.inspector.open"; // "1" open, "0" closed, unset: default
const CURRENT_KEY = "uniharness.current";          // open session id, per tab
const AGENT_KEY = "uniharness.agent";              // agent last picked in the composer
const MOD = /Mac|iPhone|iPad/.test(navigator.platform) ? "⌘" : "Ctrl";

const state = {
  meta: null,              // GET /ui/api/meta
  agents: {},              // name -> agent entry from meta.agents
  permissionChoice: "PERMISSION_MODE_ASK",
  id: null,                // open session UUID, or null for a new session
  info: null,              // last GET /ui/api/sessions/{id}
  status: null,            // "idle" | "running" | "closed"
  es: null,
  lastSeq: 0,
  events: [],              // normalized entries holding the raw protojson event
  turns: [],               // one per input, see trackTurn
  agentMsg: null,          // agent message being streamed
  thinking: null,          // thinking block being streamed
  tools: new Map(),        // call_id -> tool <details> element
  turnAgent: null,         // agent of the latest input, to mark switches
  turnBody: null,          // steps of the turn being rendered; null appends to the thread
  permissions: new Map(),  // permission id -> card
  pending: new Set(),      // permission ids waiting for an answer
  activity: "",            // what the agent is doing, for the "now" line
  runStart: 0,             // when the current run started (ms)
  runAgent: "",            // agent of the current run
  doneUnseen: false,       // a run finished while the tab was in the background
  queues: new Map(),       // session id -> SendRequest bodies waiting for idle
  flushing: false,         // a queued request is being sent
  list: { last: null },    // inspector event list (incrementally grouped)
  typeFilter: "",          // event type picked in the inspector; "" shows all
  typeCounts: {},          // event type -> number of events in the open session
};

// ---- helpers ----------------------------------------------------------------

function el(tag, className, text) {
  const e = document.createElement(tag);
  if (className) e.className = className;
  if (text !== undefined && text !== null) e.textContent = text;
  return e;
}

function elapsed(ms) {
  const s = Math.max(0, Math.floor(ms / 1000));
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

async function api(method, path, body) {
  const opts = { method, headers: {} };
  if (method === "POST") {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body || {});
  }
  const res = await fetch(path, opts);
  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch (_) { /* not JSON */ }
  if (!res.ok) {
    const err = new Error((data && data.error && data.error.message) || `HTTP ${res.status}`);
    err.status = res.status;
    throw err;
  }
  return data;
}

function showError(err) {
  const node = $("error");
  node.textContent = err ? err.message || String(err) : "";
  node.hidden = !err;
}

function sessionPath(id) {
  return `/ui/api/sessions/${encodeURIComponent(id)}`;
}

function stripEnum(value, prefix) {
  if (!value || typeof value !== "string") return "";
  return value.startsWith(prefix) ? value.slice(prefix.length).toLowerCase() : value.toLowerCase();
}

function decisionLabel(value) {
  return value === "PERMISSION_DECISION_ALLOW" ? "allowed" : "denied";
}

function eventKind(raw) {
  for (const type of EVENT_TYPES) {
    if (raw[type] !== undefined) return type;
  }
  return "";
}

function clip(s, n) {
  s = String(s || "").replace(/\s+/g, " ").trim();
  return s.length > n ? s.slice(0, n - 1) + "…" : s;
}

function dur(t) {
  if (t === null || t === undefined || !isFinite(t)) return "–";
  return t < 1000 ? `${Math.round(t)}ms` : `${(t / 1000).toFixed(t < 10000 ? 2 : 1)}s`;
}

function autoGrow() {
  const t = $("input");
  t.style.height = "auto";
  t.style.height = `${Math.min(t.scrollHeight, 200)}px`;
}

async function copy(text, button) {
  try {
    await navigator.clipboard.writeText(text);
    const label = button.textContent;
    button.textContent = "copied";
    setTimeout(() => { button.textContent = label; }, 1000);
  } catch (err) {
    showError(err);
  }
}

// highlightJSON returns pretty JSON as text nodes and spans (never HTML).
function highlightJSON(value) {
  const text = JSON.stringify(value, null, 2);
  const frag = document.createDocumentFragment();
  const re = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g;
  let last = 0;
  let m;
  while ((m = re.exec(text))) {
    if (m.index > last) frag.append(text.slice(last, m.index));
    const cls = m[1] ? (m[2] ? "j-key" : "j-str") : m[3] ? "j-lit" : "j-num";
    frag.append(el("span", cls, m[1] || m[0]));
    if (m[2]) frag.append(m[2]);
    last = re.lastIndex;
  }
  frag.append(text.slice(last));
  return frag;
}

function checkIcon() {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  for (const [k, v] of Object.entries({ viewBox: "0 0 24 24", width: "15", height: "15", fill: "none",
    stroke: "currentColor", "stroke-width": "2.2", "stroke-linecap": "round", "stroke-linejoin": "round",
    role: "img", "aria-label": "Allowed" })) svg.setAttribute(k, v);
  const path = document.createElementNS(ns, "path");
  path.setAttribute("d", "M5 12.5l4.5 4.5L19 7.5");
  svg.append(path);
  return svg;
}

// ---- server metadata and sessions list --------------------------------------

async function loadMeta() {
  const select = $("agent");
  const list = $("agents");
  try {
    const m = await api("GET", "/ui/api/meta");
    state.meta = m;
    state.agents = {};
    $("server").textContent = m.version || "";
    $("workdir").textContent = m.workdir || "";
    $("workdir").hidden = !m.workdir;
    select.replaceChildren();
    list.replaceChildren();
    $("agent-switch").replaceChildren();
    for (const a of m.agents || []) {
      state.agents[a.name] = a;
      const opt = el("option", "", a.display_name);
      opt.value = a.name;
      opt.disabled = !a.available;
      select.appendChild(opt);
      const pick = el("button", "agent-btn", a.display_name);
      pick.type = "button";
      pick.dataset.agent = a.name;
      pick.disabled = !a.available;
      pick.addEventListener("click", () => setAgent(a.name));
      $("agent-switch").appendChild(pick);
      const row = el("div", a.available ? "on" : "off");
      row.dataset.agent = a.name;
      row.append(el("span", "agent-label", a.display_name), el("span", "agent-state", a.available ? "ready" : "not installed"));
      row.title = `${a.name}\n${a.binary || "not installed"}`;
      list.appendChild(row);
    }
    pickDefaultAgent();
    syncPermissionMode();
    renderSessions();
    renderInfo();
  } catch (_) {
    $("server").textContent = "offline";
    list.replaceChildren(el("div", "off", "Server offline"));
  }
}

function pickDefaultAgent() {
  const select = $("agent");
  const usable = [...select.options].filter((o) => !o.disabled);
  const last = usable.find((o) => o.value === localStorage.getItem(AGENT_KEY));
  const def = usable.find((o) => state.meta && o.value === state.meta.default_agent);
  if (last || def || usable[0]) select.value = (last || def || usable[0]).value;
  syncAgent();
}

// setAgent is the user picking an agent in the composer or the palette.
function setAgent(name) {
  $("agent").value = name;
  localStorage.setItem(AGENT_KEY, name);
  syncAgent();
  $("input").focus();
}

// syncAgent shows the picked agent in the switch and tints the page with it.
function syncAgent() {
  const picked = $("agent").value;
  document.body.dataset.agent = picked;
  for (const b of $("agent-switch").children) {
    const on = b.dataset.agent === picked;
    const name = agentName(b.dataset.agent);
    b.classList.toggle("active", on);
    b.setAttribute("aria-pressed", String(on));
    b.title = b.disabled ? `${name} is not installed`
      : on ? name
      : state.id ? `Hand the next message to ${name}. It takes over with the conversation so far.`
      : `Work with ${name}`;
  }
}

function syncPermissionMode(mode = state.permissionChoice) {
  const picker = $("permission-mode");
  picker.value = mode;
  $("mode-switch").dataset.mode = stripEnum(picker.value, "PERMISSION_MODE_");
  for (const b of $("mode-switch").querySelectorAll(".mode-btn")) {
    const on = b.dataset.mode === picker.value;
    b.classList.toggle("active", on);
    b.setAttribute("aria-pressed", String(on));
  }
}

function pickMode(mode) {
  const picker = $("permission-mode");
  picker.value = mode;
  picker.dispatchEvent(new Event("change"));
}

function agentName(id) {
  return (state.agents[id] && state.agents[id].display_name) || id;
}

function showSessionControls(open) {
  $("options-toggle").hidden = open;
  if (open) $("options").hidden = true;
  setCompactButton();
  syncAgent();
}

function knownSessions() {
  try {
    const v = JSON.parse(localStorage.getItem(STORAGE_KEY) || "[]");
    return Array.isArray(v) ? v.filter((x) => x && typeof x.id === "string") : [];
  } catch (_) {
    return [];
  }
}

function saveSessions(list) {
  localStorage.setItem(STORAGE_KEY, JSON.stringify(list.slice(0, 50)));
  renderSessions();
}

function rememberSession(entry) {
  const list = knownSessions();
  const i = list.findIndex((x) => x.id === entry.id);
  if (i >= 0) {
    list[i] = { ...list[i], ...entry };
    saveSessions(list);
  } else {
    saveSessions([entry, ...list]);
  }
}

function forgetSession(id) {
  saveSessions(knownSessions().filter((x) => x.id !== id));
}

function renderSessions() {
  const list = $("sessions");
  list.replaceChildren();
  const sessions = knownSessions();
  if (sessions.length === 0) {
    list.appendChild(el("li", "none", "No sessions yet"));
    return;
  }
  for (const s of sessions) {
    const b = el("button", s.id === state.id ? "active" : "");
    b.type = "button";
    b.title = s.id;
    b.appendChild(el("span", "s-title", s.title || s.id));
    b.addEventListener("click", () => openSession(s.id));
    const li = el("li", s.id === state.id ? "active" : "");
    li.dataset.agent = s.agent || "";
    if (s.id === state.id && state.status === "running") li.classList.add("running");
    li.append(b, deleteButton(s.id));
    list.appendChild(li);
  }
}

// ---- views ------------------------------------------------------------------

function resetView() {
  closeStream();
  state.lastSeq = 0;
  state.events = [];
  state.turns = [];
  state.agentMsg = null;
  state.thinking = null;
  state.tools.clear();
  state.turnAgent = null;
  state.turnBody = null;
  state.permissions.clear();
  state.pending.clear();
  state.activity = "";
  state.doneUnseen = false;
  state.list = { last: null };
  state.typeCounts = {};
  renderTypeFilter();
  $("transcript").replaceChildren();
  $("event-list").replaceChildren();
  $("ev-count").textContent = "0";
  closeDetail();
  renderInputs();
  showError(null);
  $("queue").hidden = true;
}

function newSession() {
  resetView();
  state.id = null;
  state.info = null;
  state.status = null;
  sessionStorage.removeItem(CURRENT_KEY);
  showLoading(false);
  $("main").classList.add("fresh");
  $("welcome").hidden = false;
  showSessionControls(false);
  pickDefaultAgent();
  syncPermissionMode();
  renderInfo();
  setSendButton();
  renderSessions();
  updateTitle();
  $("input").disabled = false;
  $("input").focus();
}

async function openSession(id) {
  let info;
  try {
    info = await api("GET", sessionPath(id));
  } catch (err) {
    if (err.status === 404 || err.status === 400) forgetSession(id);
    showError(new Error(`${id}: ${err.message}`));
    return;
  }
  resetView();
  state.id = id;
  state.info = info;
  rememberSession(info.agent ? { id, agent: info.agent } : { id });
  sessionStorage.setItem(CURRENT_KEY, id);

  $("main").classList.remove("fresh");
  $("welcome").hidden = true;
  showSessionControls(true);
  if (info.agent) $("agent").value = info.agent;
  syncAgent();
  renderQueue();
  renderInfo();
  setStatus(stripEnum(info.state, "SESSION_STATE_"));
  $("input").focus();

  const es = new EventSource(`${sessionPath(id)}/events?since=0`);
  for (const type of EVENT_TYPES) {
    es.addEventListener(type, (e) => {
      if (state.es !== es) return;
      let raw;
      try { raw = JSON.parse(e.data); } catch (_) { return; }
      accept(raw);
    });
  }
  state.es = es;
}

function closeStream() {
  if (state.es) {
    state.es.close();
    state.es = null;
  }
}

async function refreshInfo() {
  if (!state.id) return;
  try {
    state.info = await api("GET", sessionPath(state.id));
    renderInfo();
    renderQueue();
  } catch (err) {
    showError(err);
  }
}

function setCompactButton() {
  const b = $("compact");
  b.hidden = !state.id || state.status === "closed";
  b.disabled = state.status !== "idle";
}

async function compact() {
  if (!state.id || state.status !== "idle") return;
  $("compact").disabled = true;
  try {
    await api("POST", `${sessionPath(state.id)}/compact`);
  } catch (err) {
    showError(err);
    setCompactButton();
  }
}

function setStatus(status) {
  if (state.status === "running" && status === "idle" && document.hidden) state.doneUnseen = true;
  if (status !== "running") state.pending.clear();
  const changed = state.status !== status;
  state.status = status;
  showLoading(status === "running");
  if (changed) renderSessions();
  updateTitle();
  $("input").disabled = status === "closed";
  $("input").placeholder = status === "running" ? "Queue a message for when the agent is done" : "Message an agent";
  setSendButton();
  setCompactButton();
  renderInfo();
  if (status === "closed") {
    state.queues.delete(state.id);
    renderQueue();
  }
  if (status === "idle") setTimeout(sendQueued, 150);
}

// The "now" line above the message box says what the agent is doing, in
// words, and for how long.
let nowTimer = null;
function showLoading(on) {
  $("now").hidden = !on;
  clearInterval(nowTimer);
  nowTimer = on ? setInterval(renderNow, 1000) : null;
  if (on) renderNow();
}

function renderNow() {
  const waiting = state.pending.size > 0;
  const agent = state.runAgent || (state.info && state.info.agent) || "";
  $("now").classList.toggle("waiting", waiting);
  $("now").dataset.agent = agent;
  $("now-agent").textContent = agentName(agent) || "The agent";
  $("now-text").textContent = waiting ? `needs your OK · ${MOD} ⏎ to allow` : state.activity || "is working";
  $("now-time").textContent = state.runStart ? elapsed(Date.now() - state.runStart) : "";
}

function noteActivity(e) {
  const p = e.payload;
  switch (e.type) {
    case "state":
      if (stripEnum(p.state, "SESSION_STATE_") !== "running") return;
      state.runStart = Date.parse(e.time) || Date.now();
      state.runAgent = e.agent || (state.info && state.info.agent) || "";
      state.activity = p.compaction ? "is compacting the conversation" : "is getting started";
      break;
    case "thinking": state.activity = "is thinking"; break;
    case "output": state.activity = "is writing"; break;
    case "tool_use": state.activity = `is using ${p.tool || "a tool"}${p.text ? " · " + clip(p.text, 70) : ""}`; break;
    case "tool_result": state.activity = "is looking at the result"; break;
    case "permission_response": state.activity = "is carrying on"; break;
    default: return;
  }
  if (!$("now").hidden) renderNow();
}

// The tab title tells a human who looked away whether to come back.
function updateTitle() {
  const s = state.id && knownSessions().find((x) => x.id === state.id);
  const mark = state.pending.size ? "● Needs you" : state.status === "running" ? "◌ Working" : state.doneUnseen ? "✓ Done" : "";
  document.title = [mark, s && s.title ? clip(s.title, 40) : "", "uniharness"].filter(Boolean).join(" · ");
}

function setSendButton() {
  const b = $("send");
  const running = state.status === "running";
  const stop = running && !$("input").value.trim();
  b.textContent = stop ? "■" : "↑";
  b.classList.toggle("stop", stop);
  b.title = stop ? "Stop" : running ? "Queue" : "Send";
  b.setAttribute("aria-label", b.title);
  b.disabled = state.status === "closed";
}

// ---- events -----------------------------------------------------------------

function normalizeEvent(raw) {
  const type = eventKind(raw);
  const seq = Number(raw.seq);
  return { seq, time: raw.time, type, agent: raw.agent || "", payload: raw[type] || {}, raw };
}

function accept(raw) {
  const e = normalizeEvent(raw);
  if (!e.type) return;
  if (Number.isFinite(e.seq)) {
    if (e.seq <= state.lastSeq) return;
    state.lastSeq = e.seq;
  }
  state.events.push(e);
  $("ev-count").textContent = String(state.events.length);
  const turn = trackTurn(e);
  render(e);
  noteActivity(e);
  if (turn) renderTurnMeta(turn);
  addListRow(e);
  if (e.type === "state") {
    const st = stripEnum(e.payload.state, "SESSION_STATE_");
    if (["running", "idle", "closed"].includes(st)) setStatus(st);
    if (st === "idle") refreshInfo();
    if (st === "closed") closeStream();
  }
}

function eventTool(e) {
  if (e.type === "permission_request") return (e.payload.request && e.payload.request.tool) || "";
  return e.payload.tool || "";
}

function eventText(e) {
  const p = e.payload;
  switch (e.type) {
    case "state":
      return [stripEnum(p.state, "SESSION_STATE_"), p.error].filter(Boolean).join(" · ");
    case "permission_request": {
      const r = p.request || {};
      return r.title || summarizeInput(r.input) || "";
    }
    case "permission_response":
      return [decisionLabel(p.decision), p.message].filter(Boolean).join(" · ");
    default:
      return p.text || "";
  }
}

function group(events) {
  const out = [];
  for (const e of events) {
    const last = out[out.length - 1];
    if (last && GROUPABLE.has(e.type) && last.type === e.type) {
      last.events.push(e);
      last.text += e.payload.text || "";
    } else {
      out.push({ type: e.type, events: [e], text: eventText(e) });
    }
  }
  return out;
}

function groupValue(g) {
  if (g.events.length === 1) return g.events[0].raw;
  return { type: g.type, count: g.events.length, text: g.text, events: g.events.map((e) => e.raw) };
}

function groupLabel(g) {
  const a = g.events[0];
  const b = g.events[g.events.length - 1];
  return g.events.length > 1 ? `#${a.seq}–${b.seq} ${g.type} (${g.events.length} deltas)` : `#${a.seq} ${a.type}`;
}

function eventRow(g, start) {
  const row = el("button", `ev-row t-${g.type}`);
  row.type = "button";
  const t = Date.parse(g.events[0].time);
  const what = [eventTool(g.events[0]), clip(g.text, 160)].filter(Boolean).join(" · ");
  row.append(
    el("span", `ev-dot b-${g.type}`),
    el("span", "ev-type", g.type + (g.events.length > 1 ? ` ×${g.events.length}` : "")),
    el("span", "ev-text", what),
    el("span", "ev-t", start !== null && isFinite(t) ? `+${dur(t - start)}` : ""),
  );
  row.addEventListener("click", () => showDetail(g));
  return row;
}

// ---- turns: one per input, with timings -------------------------------------

function trackTurn(e) {
  const t = Date.parse(e.time);
  if (e.type === "state") {
    const st = stripEnum(e.payload.state, "SESSION_STATE_");
    if (st === "running" && e.payload.compaction) return null;
    if (st === "running") {
      const agent = e.agent || (state.info && state.info.agent) || "";
      const turn = { n: state.turns.length + 1, agent, input: "", start: t, ttfe: null, ttft: null,
        total: null, status: "running", usage: null, error: "", events: [e], meta: null, open: false };
      state.turns.push(turn);
      buildTurn(turn);
      return turn;
    }
    const turn = state.turns[state.turns.length - 1];
    if (!turn || turn.total !== null) return null;
    turn.events.push(e);
    if (st === "idle") {
      turn.total = t - turn.start;
      turn.error = e.payload.error || "";
      turn.status = turn.error ? (turn.error === "canceled" ? "canceled" : "failed") : "completed";
      turn.usage = e.payload.usage || null;
      turn.live = Date.now() - t < 5000;
    }
    renderInputs();
    return turn;
  }
  const turn = state.turns[state.turns.length - 1];
  if (!turn || turn.total !== null) return null;
  turn.events.push(e);
  if (e.type === "input") {
    turn.input = e.payload.text || "";
  } else if (e.type !== "permission_response") {
    if (turn.ttfe === null) turn.ttfe = t - turn.start;
    if (turn.ttft === null && e.type === "output") turn.ttft = t - turn.start;
  }
  renderInputs();
  return turn;
}

// buildTurn adds a turn to the thread: the ask as a headline, then the agent's
// work hanging from a line in the agent's colour.
function buildTurn(turn) {
  const prev = state.turns[state.turns.length - 2];
  const sec = el("section", "turn");
  sec.dataset.agent = turn.agent;
  turn.ask = el("h2", "ask");
  const who = el("div", "who");
  who.append(el("span", "line-start"), el("span", "who-name", agentName(turn.agent) || "Agent"));
  if (prev && prev.agent && turn.agent && prev.agent !== turn.agent) {
    who.append(el("span", "handoff", `picked up from ${agentName(prev.agent)}`));
  }
  turn.line = el("button", "meta-line");
  turn.line.type = "button";
  turn.line.title = "Show the events behind this turn";
  turn.line.addEventListener("click", () => {
    turn.open = !turn.open;
    renderTurnMeta(turn);
  });
  who.append(turn.line);
  turn.ribbon = el("div", "ribbon");
  turn.timeline = el("div", "timeline");
  turn.body = el("div", "steps");
  const work = el("div", "work");
  work.append(who, turn.ribbon, turn.timeline, turn.body);
  sec.append(turn.ask, work);
  turn.meta = sec;
  state.turnBody = null;
  append(sec);
  state.turnBody = turn.body;
}

function renderTurnMeta(turn) {
  if (!turn.meta) return;
  const parts = [];
  if (turn.status === "running") parts.push("working");
  else parts.push(turn.status === "completed" ? dur(turn.total) : `${turn.status} after ${dur(turn.total)}`);
  if (turn.ttft !== null) parts.push(`first token ${dur(turn.ttft)}`);
  else if (turn.ttfe !== null) parts.push(`first event ${dur(turn.ttfe)}`);
  if (turn.usage) parts.push(`${Number(turn.usage.input_tokens || 0)} → ${Number(turn.usage.output_tokens || 0)} tokens`);
  turn.line.textContent = parts.join(" · ");
  turn.line.className = `meta-line st-${turn.status}${turn.open ? " open" : ""}`;
  turn.meta.dataset.status = turn.status;
  if (turn.status === "completed" && turn.live) turn.meta.classList.add("landed");
  turn.timeline.hidden = !turn.open;
  if (turn.open) turn.timeline.replaceChildren(...group(turn.events).map((g) => eventRow(g, turn.start)));
  ribbons.add(turn);
  if (ribbons.size === 1) requestAnimationFrame(flushRibbons);
}

// The ribbon is the turn at a glance: one segment per stretch of thinking,
// writing, tool use or waiting, as wide as the time it took.
const ribbons = new Set();
function flushRibbons() {
  for (const turn of ribbons) {
    const groups = group(turn.events.filter((e, i) => e.type !== "input" && (e.type !== "state" || i === 0)));
    const end = turn.total !== null ? turn.start + turn.total : Date.parse(turn.events[turn.events.length - 1].time);
    const total = Math.max(end - turn.start, 1);
    turn.ribbon.replaceChildren(...groups.map((g, i) => {
      const from = Date.parse(g.events[0].time);
      const to = i + 1 < groups.length ? Date.parse(groups[i + 1].events[0].time) : end;
      const took = Math.max(to - from, 0);
      const seg = el("button", `seg b-${g.type}`);
      seg.type = "button";
      seg.style.flexGrow = String(Math.max(took / total, 0.004));
      const what = g.type === "state" ? "waiting for the agent" : [g.type, eventTool(g.events[0]), clip(g.text, 80)].filter(Boolean).join(" · ");
      seg.title = `${what} · ${dur(took)}`;
      seg.setAttribute("aria-label", seg.title);
      seg.addEventListener("click", () => showDetail(g));
      return seg;
    }));
  }
  ribbons.clear();
}

// ---- transcript rendering ---------------------------------------------------

function append(node) {
  const s = $("scroll");
  const nearBottom = s.scrollHeight - s.scrollTop - s.clientHeight < 120;
  (state.turnBody || $("transcript")).appendChild(node);
  if (nearBottom) s.scrollTop = s.scrollHeight;
  return node;
}

const rawText = new WeakMap();
const dirty = new Set();

function setAgentText(msg, text) {
  rawText.set(msg, text);
  if (dirty.size === 0) requestAnimationFrame(flushAgentText);
  dirty.add(msg);
}

function agentText(msg) {
  return rawText.get(msg) || "";
}

function flushAgentText() {
  const s = $("scroll");
  const nearBottom = s.scrollHeight - s.scrollTop - s.clientHeight < 120;
  for (const msg of dirty) {
    const text = agentText(msg);
    if (Markdown.looksLikeMarkdown(text)) {
      msg.classList.add("md");
      msg.replaceChildren(Markdown.render(text));
      for (const pre of msg.querySelectorAll("pre")) {
        const code = pre.textContent;
        const b = el("button", "copy-code", "copy");
        b.type = "button";
        b.addEventListener("click", () => copy(code, b));
        pre.appendChild(b);
      }
    } else {
      msg.classList.remove("md");
      msg.textContent = text;
    }
  }
  dirty.clear();
  if (nearBottom) s.scrollTop = s.scrollHeight;
}

function agentMessage() {
  if (!state.agentMsg) state.agentMsg = append(el("div", "msg agent"));
  return state.agentMsg;
}

function render(e) {
  const p = e.payload;
  switch (e.type) {
    case "state":
      renderStatus(e);
      break;
    case "input": {
      const turn = state.turns[state.turns.length - 1];
      const text = p.text || "";
      if (turn && turn.ask && turn.total === null && !turn.ask.textContent) {
        turn.ask.textContent = text;
        turn.ask.classList.toggle("long", text.length > 220 || text.split("\n").length > 3);
      } else {
        append(el("div", "msg user", text));
      }
      break;
    }
    case "output":
      state.thinking = null;
      setAgentText(agentMessage(), agentText(agentMessage()) + (p.text || ""));
      break;
    case "thinking":
      if (!state.thinking) {
        const d = el("details", "thinking");
        d.appendChild(el("summary", "", "Thinking"));
        state.thinking = d.appendChild(el("pre"));
        append(d);
      }
      state.thinking.textContent += p.text || "";
      break;
    case "tool_use":
      state.thinking = null;
      state.agentMsg = null;
      renderTool(e);
      break;
    case "tool_result": {
      const node = state.tools.get(p.call_id);
      if (node) {
        node.classList.add("done");
        state.tools.delete(p.call_id);
      }
      break;
    }
    case "error":
      append(el("div", "note error", p.text || "Error"));
      break;
    case "permission_request":
      if (p.request) renderPermission(p.request);
      break;
    case "permission_response":
      resolvePermission(p.id, decisionLabel(p.decision), p.message);
      break;
  }
}

function finishTools() {
  for (const node of state.tools.values()) node.classList.add("done");
  state.tools.clear();
}

function renderStatus(e) {
  const p = e.payload;
  const st = stripEnum(p.state, "SESSION_STATE_");
  switch (st) {
    case "running":
      state.agentMsg = null;
      state.thinking = null;
      finishTools();
      if (p.compaction) {
        state.turnBody = null;
        state.compactNote = append(el("div", "note rule", "Compacting the conversation…"));
        break;
      }
      if (e.agent) {
        state.turnAgent = e.agent;
        if (state.id) rememberSession({ id: state.id, agent: e.agent });
        renderQueue();
      }
      break;
    case "idle":
      finishTools();
      if (p.compaction) {
        if (p.error) {
          if (state.compactNote) state.compactNote.remove();
          append(el("div", "note error", p.error === "canceled" ? "canceled" : `failed: ${p.error}`));
        } else if (state.compactNote) {
          state.compactNote.textContent = "Conversation compacted";
        }
        state.compactNote = null;
      } else if (p.error) {
        append(el("div", "note error", p.error === "canceled" ? "canceled" : `failed: ${p.error}`));
      }
      break;
    case "closed":
      finishTools();
      state.turnBody = null;
      append(el("div", "note rule", "Session closed"));
      break;
  }
}

function renderTool(e) {
  const p = e.payload;
  const d = el("details", "tool");
  const s = el("summary");
  s.append(el("span", "tool-name", p.tool || "tool"));
  if (p.text) s.append(el("code", "tool-arg", clip(p.text, 200)));
  d.appendChild(s);
  d.addEventListener("toggle", () => {
    if (d.open && d.childNodes.length === 1) {
      const pre = el("pre", "json");
      pre.appendChild(highlightJSON(e.raw));
      d.appendChild(pre);
    }
  });
  state.tools.set(p.call_id, append(d));
}

function renderPermission(req) {
  const card = el("div", "permission");
  card.appendChild(el("span", "title", req.tool || "tool"));
  const hasInput = req.input && typeof req.input === "object" && Object.keys(req.input).length > 0;
  const summary = req.title || summarizeInput(req.input) || (hasInput ? JSON.stringify(req.input) : "");
  const what = el("code", "summary", summary);
  what.title = summary;
  card.appendChild(what);
  const actions = el("span", "actions");
  const deny = el("button", "", "Deny");
  const allow = el("button", "primary", "Allow");
  allow.appendChild(el("kbd", "", `${MOD} ⏎`));
  allow.type = deny.type = "button";
  allow.addEventListener("click", () => answerPermission(req.id, "PERMISSION_DECISION_ALLOW", card));
  deny.addEventListener("click", () => answerPermission(req.id, "PERMISSION_DECISION_DENY", card));
  actions.append(deny, allow);
  card.appendChild(actions);
  state.permissions.set(req.id, card);
  state.pending.add(req.id);
  append(card);
  renderNow();
  updateTitle();
}

// allowPending answers the oldest open permission request with "allow".
function allowPending() {
  for (const id of state.pending) {
    const b = state.permissions.get(id) && state.permissions.get(id).querySelector("button.primary");
    if (b && !b.disabled) b.click();
    return;
  }
}

function summarizeInput(input) {
  if (!input || typeof input !== "object") return "";
  for (const key of ["command", "CommandLine", "cmd", "file_path", "AbsolutePath", "TargetFile", "path", "url", "pattern", "query", "description"]) {
    if (typeof input[key] === "string" && input[key].trim()) return input[key];
  }
  return "";
}

async function answerPermission(id, decision, card) {
  for (const b of card.querySelectorAll("button")) b.disabled = true;
  try {
    await api("POST", `${sessionPath(state.id)}/permission`, { id, decision });
  } catch (err) {
    for (const b of card.querySelectorAll("button")) b.disabled = false;
    showError(err);
  }
}

function resolvePermission(id, status, message) {
  const card = state.permissions.get(id);
  state.pending.delete(id);
  renderNow();
  updateTitle();
  if (!card) return;
  const actions = card.querySelector(".actions");
  if (actions) actions.remove();
  card.classList.add("resolved");
  const decision = el("span", `decision ${status}`);
  if (status === "allowed") {
    decision.append(checkIcon());
    decision.title = "Allowed";
  } else {
    decision.append("Denied");
  }
  if (message) decision.append(` · ${message}`);
  card.appendChild(decision);
}

// ---- inspector --------------------------------------------------------------

function setInspector(open, remember = true) {
  $("inspector").hidden = !open;
  $("inspector-toggle").classList.toggle("active", open);
  document.body.classList.toggle("insp-open", open);
  if (remember) localStorage.setItem(INSPECTOR_KEY, open ? "1" : "0");
}

function renderInfo() {
  const dl = $("session-info");
  dl.replaceChildren();
  const info = state.info;
  $("refresh").hidden = !info;
  if (!info) {
    dl.append(el("dt", "", "No session"), el("dd", "", ""));
    return;
  }
  const add = (k, v, cls) => dl.append(el("dt", "", k), el("dd", cls || "", v === "" || v == null ? "–" : String(v)));
  const st = state.status || stripEnum(info.state, "SESSION_STATE_");
  add("id", info.id, "mono");
  if (info.agent) add("agent", info.agent);
  add("atespace", info.atespace);
  add("state", st, `st-${st}`);
  if (state.meta && state.meta.workdir) add("workdir", state.meta.workdir, "mono");
  add("created", info.create_time && new Date(info.create_time).toLocaleString());
  add("updated", info.update_time && new Date(info.update_time).toLocaleString());
}

function renderInputs() {
  const body = $("inputs");
  body.replaceChildren();
  if (state.turns.length === 0) {
    const tr = el("tr");
    const td = el("td", "dim", "No inputs yet");
    td.colSpan = 6;
    tr.appendChild(td);
    body.appendChild(tr);
    return;
  }
  for (const t of state.turns) {
    const tr = el("tr");
    tr.title = `${t.agent ? agentName(t.agent) + "\n\n" : ""}${t.input}${t.error ? "\n\nerror: " + t.error : ""}`;
    const u = t.usage;
    tr.append(
      el("td", "dim", String(t.n)),
      el("td", `st-${t.status}`, t.status),
      el("td", "num", dur(t.ttfe)),
      el("td", "num", dur(t.ttft)),
      el("td", "num", t.total === null ? "…" : dur(t.total)),
      el("td", "num", u ? `${Number(u.input_tokens || 0)}→${Number(u.output_tokens || 0)}` : "–"),
    );
    tr.addEventListener("click", () => {
      t.open = true;
      renderTurnMeta(t);
      t.meta.scrollIntoView({ block: "center", behavior: "smooth" });
    });
    body.appendChild(tr);
  }
}

function addListRow(e) {
  const list = state.list;
  const box = $("event-list");
  countType(e.type);
  if (e.type === "state" && stripEnum(e.payload.state, "SESSION_STATE_") === "running") {
    if (!e.payload.compaction) list.turn = (list.turn || 0) + 1;
    list.start = Date.parse(e.time);
    box.appendChild(el("div", "ev-turn", e.payload.compaction ? "Compaction" : ""));
  }
  if (list.last && GROUPABLE.has(e.type) && list.last.g.type === e.type) {
    const g = list.last.g;
    g.events.push(e);
    g.text += e.payload.text || "";
    const fresh = eventRow(g, list.last.start);
    list.last.row.replaceWith(fresh);
    list.last.row = fresh;
  } else {
    const g = { type: e.type, events: [e], text: eventText(e) };
    const start = list.start === undefined ? null : list.start;
    list.last = { g, row: eventRow(g, start), start };
    box.appendChild(list.last.row);
  }
  filterRow(list.last.row, list.last.g);
  if (box.scrollHeight - box.scrollTop - box.clientHeight < 80) box.scrollTop = box.scrollHeight;
}

function filterRow(row, g) {
  const q = $("filter-text").value.trim().toLowerCase();
  row.hidden = (state.typeFilter !== "" && state.typeFilter !== g.type) ||
    (q !== "" && !`${g.type} ${eventTool(g.events[0])} ${g.text}`.toLowerCase().includes(q));
}

function rebuildList() {
  state.list = { last: null };
  const box = $("event-list");
  const filtered = state.typeFilter !== "" || $("filter-text").value.trim() !== "";
  box.classList.toggle("filtered", filtered);
  box.replaceChildren();
  const rows = [];
  let start = null;
  let turn = 0;
  let last = null;
  for (const e of state.events) {
    if (e.type === "state" && stripEnum(e.payload.state, "SESSION_STATE_") === "running") {
      start = Date.parse(e.time);
      if (!e.payload.compaction) turn++;
      rows.push(el("div", "ev-turn", e.payload.compaction ? "Compaction" : ""));
      last = null;
    }
    if (last && GROUPABLE.has(e.type) && last.g.type === e.type) {
      last.g.events.push(e);
      last.g.text += e.payload.text || "";
    } else {
      last = { g: { type: e.type, events: [e], text: eventText(e) }, row: null, start };
      rows.push(last);
    }
  }
  for (const r of rows) {
    if (r instanceof Element) {
      box.appendChild(r);
      continue;
    }
    r.row = eventRow(r.g, r.start);
    filterRow(r.row, r.g);
    box.appendChild(r.row);
  }
  state.list = { last, turn, start: start === null ? undefined : start };
  box.scrollTop = box.scrollHeight;
}

function renderTypeFilter() {
  const sel = $("type-filter");
  sel.replaceChildren();
  const all = el("option", "", "All types");
  all.value = "";
  sel.appendChild(all);
  for (const type of EVENT_TYPES) {
    const o = el("option");
    o.value = type;
    sel.appendChild(o);
    labelType(type);
  }
  sel.value = state.typeFilter;
}

function labelType(type) {
  const o = $("type-filter").querySelector(`option[value="${type}"]`);
  if (!o) return;
  const n = state.typeCounts[type] || 0;
  o.textContent = n ? `${type} (${n})` : type;
}

function countType(type) {
  state.typeCounts[type] = (state.typeCounts[type] || 0) + 1;
  labelType(type);
}

let detailValue = null;
function showDetail(g) {
  setInspector(true);
  detailValue = groupValue(g);
  $("sel-label").textContent = groupLabel(g);
  $("event-json").replaceChildren(highlightJSON(detailValue));
  $("event-detail").hidden = false;
  $("event-detail").scrollIntoView({ block: "nearest", behavior: "smooth" });
}

function closeDetail() {
  detailValue = null;
  $("event-detail").hidden = true;
}

// ---- actions ----------------------------------------------------------------

function sendBody() {
  const body = {
    input: { text: $("input").value },
    permission_mode: $("permission-mode").value,
  };
  if (state.id) {
    body.session_id = state.id;
    if (state.info && $("agent").value && $("agent").value !== state.info.agent) body.agent = $("agent").value;
    return body;
  }
  if ($("agent").value) body.agent = $("agent").value;
  const id = $("session-id").value.trim();
  if (id) body.session_id = id;
  return body;
}

function grpcurl() {
  const { agent, ...protoBody } = sendBody();
  const q = (s) => `'${s.replace(/'/g, `'\\''`)}'`;
  const tls = location.protocol === "https:" ? "" : "-plaintext ";
  const hdr = agent ? `-H ${q(`x-agent: ${agent}`)} ` : "";
  const base = `grpcurl ${tls}${hdr}-import-path api/v1alpha1 -proto agent_service.proto`;
  if (state.id) {
    return `${base} -d ${q(JSON.stringify(protoBody))} ${q(location.host)} ax.v1alpha1.AgentService/Send`;
  }
  const createBody = protoBody.session_id ? { session_id: protoBody.session_id } : {};
  const sid = protoBody.session_id || "<session-uuid>";
  return `${base} -d ${q(JSON.stringify(createBody))} ${q(location.host)} ax.v1alpha1.AgentService/CreateSession && ${base} -d ${q(JSON.stringify({ ...protoBody, session_id: sid }))} ${q(location.host)} ax.v1alpha1.AgentService/Send`;
}

async function submit(ev) {
  ev.preventDefault();
  const input = $("input");
  if (state.status === "running") {
    if (input.value.trim()) {
      const body = sendBody();
      if ($("agent").value) body.agent = $("agent").value;
      queue(body);
      input.value = "";
      autoGrow();
      setSendButton();
    } else if (ev.submitter) {
      cancelInput();
    }
    return;
  }
  if (!input.value.trim()) return;
  showError(null);
  $("send").disabled = true;
  const body = sendBody();
  let createdId = null;
  try {
    if (!state.id) {
      const createReq = {};
      if (body.agent) createReq.agent = body.agent;
      if (body.session_id) createReq.session_id = body.session_id;
      const created = await api("POST", "/ui/api/sessions", createReq);
      createdId = created.id;
      body.session_id = created.id;
      delete body.agent;
    }
    const sess = await api("POST", "/ui/api/send", body);
    input.value = "";
    if (!state.id) {
      $("session-id").value = "";
      rememberSession({ id: sess.id, title: clip(body.input.text, 60) });
      await openSession(sess.id);
    } else {
      state.info = sess;
      renderInfo();
    }
  } catch (err) {
    if (createdId) api("DELETE", sessionPath(createdId)).catch(() => {});
    showError(err);
  } finally {
    autoGrow();
    setSendButton();
  }
}

// ---- queue: messages typed while the agent works ----------------------------

function queue(body) {
  const list = state.queues.get(state.id) || [];
  list.push(body);
  state.queues.set(state.id, list);
  renderQueue();
}

function renderQueue() {
  const box = $("queue");
  const list = state.queues.get(state.id) || [];
  box.hidden = list.length === 0;
  const rows = [];
  let prev = state.turnAgent || (state.info && state.info.agent) || "";
  list.forEach((body, i) => {
    const row = el("li");
    const text = el("span", "q-text", clip(body.input.text, 300));
    text.title = body.input.text;
    row.append(el("span", "q-n", String(i + 1)), text);
    const agent = body.agent || prev;
    if (agent && prev && agent !== prev) row.appendChild(el("span", "q-agent", agentName(agent)));
    if (agent) prev = agent;
    const edit = el("button", "q-btn");
    edit.type = "button";
    edit.title = "Edit";
    edit.setAttribute("aria-label", "Edit queued message");
    edit.appendChild($("edit-icon").content.cloneNode(true));
    edit.addEventListener("click", () => editQueued(body));
    const remove = el("button", "q-btn", "✕");
    remove.type = "button";
    remove.title = "Remove from the queue";
    remove.setAttribute("aria-label", remove.title);
    remove.addEventListener("click", () => {
      unqueue(body);
      renderQueue();
    });
    row.append(edit, remove);
    rows.push(row);
  });
  const head = el("li", "q-head", list.length === 1 ? "1 queued message" : `${list.length} queued messages`);
  box.replaceChildren(head, ...rows);
}

function unqueue(body) {
  const list = state.queues.get(state.id) || [];
  const at = list.indexOf(body);
  if (at >= 0) list.splice(at, 1);
}

function editQueued(body) {
  unqueue(body);
  renderQueue();
  const input = $("input");
  const draft = input.value.trim() ? input.value.replace(/\s+$/, "") + "\n\n" : "";
  input.value = draft + body.input.text;
  if (body.agent && state.agents[body.agent]) $("agent").value = body.agent;
  syncAgent();
  if (body.permission_mode) syncPermissionMode(body.permission_mode);
  autoGrow();
  setSendButton();
  input.focus();
  input.setSelectionRange(input.value.length, input.value.length);
}

async function sendQueued() {
  const id = state.id;
  const list = state.queues.get(id) || [];
  if (!id || state.status !== "idle" || state.flushing || list.length === 0) return;
  state.flushing = true;
  const body = list[0];
  try {
    const sess = await api("POST", "/ui/api/send", body);
    list.shift();
    if (state.id === id) {
      state.info = sess;
      renderInfo();
    }
  } catch (err) {
    if (err.status !== 409) {
      list.shift();
      showError(new Error(`Queued message not sent: ${err.message}`));
    }
  } finally {
    state.flushing = false;
    if (state.id === id) renderQueue();
  }
}

async function cancelInput() {
  try {
    await api("POST", `${sessionPath(state.id)}/cancel`, {});
  } catch (err) {
    showError(err);
  }
}

const deleteArmed = { id: null, timer: null };

function deleteButton(id) {
  const armed = deleteArmed.id === id;
  const b = el("button", `s-delete${armed ? " armed" : ""}`);
  b.type = "button";
  b.appendChild($("trash-icon").content.cloneNode(true));
  if (armed) b.appendChild(el("span", "label", "Delete?"));
  b.title = armed ? "Click again to delete" : "Delete session";
  b.setAttribute("aria-label", b.title);
  b.addEventListener("click", () => deleteSession(id));
  return b;
}

async function deleteSession(id) {
  if (deleteArmed.id !== id) {
    clearTimeout(deleteArmed.timer);
    deleteArmed.id = id;
    deleteArmed.timer = setTimeout(disarmDelete, 5000);
    renderSessions();
    return;
  }
  disarmDelete();
  try {
    await api("DELETE", sessionPath(id));
  } catch (err) {
    if (err.status !== 404) {
      showError(err);
      return;
    }
  }
  forgetSession(id);
  if (id === state.id) newSession(); else renderSessions();
}

function disarmDelete() {
  clearTimeout(deleteArmed.timer);
  deleteArmed.id = null;
  deleteArmed.timer = null;
  renderSessions();
}

// ---- command palette --------------------------------------------------------

const palette = { items: [], at: 0 };

function paletteCommands() {
  const cmds = [{ label: "New session", hint: "Ctrl N", run: newSession }];
  for (const a of Object.values(state.agents)) {
    if (a.available && a.name !== $("agent").value) {
      cmds.push({ label: `${state.id ? "Hand over to" : "Work with"} ${a.display_name}`, agent: a.name, run: () => setAgent(a.name) });
    }
  }
  for (const [mode, label] of [["PERMISSION_MODE_ASK", "ask me before acting"],
    ["PERMISSION_MODE_ACCEPT_EDITS", "accept edits without asking"], ["PERMISSION_MODE_BYPASS", "bypass every check"]]) {
    if (mode !== $("permission-mode").value) cmds.push({ label: `Permissions: ${label}`, run: () => pickMode(mode) });
  }
  if (state.status === "running") cmds.push({ label: "Stop the agent", run: cancelInput });
  if (state.id && state.status === "idle") cmds.push({ label: "Compact the conversation", run: compact });
  cmds.push({ label: $("inspector").hidden ? "Open the inspector" : "Close the inspector", run: () => setInspector($("inspector").hidden) });
  cmds.push({ label: "Copy this request as grpcurl", run: () => copy(grpcurl(), $("copy-curl")) });
  for (const s of knownSessions()) {
    if (s.id !== state.id) cmds.push({ label: s.title || s.id, hint: "session", agent: s.agent, session: true, run: () => openSession(s.id) });
  }
  return cmds;
}

function openPalette() {
  $("palette").hidden = false;
  $("palette-input").value = "";
  renderPalette();
  $("palette-input").focus();
}

function closePalette() {
  if ($("palette").hidden) return;
  $("palette").hidden = true;
  $("input").focus();
}

function renderPalette() {
  const q = $("palette-input").value.trim().toLowerCase();
  palette.items = paletteCommands().filter((c) => c.label.toLowerCase().includes(q));
  palette.at = Math.min(palette.at, Math.max(palette.items.length - 1, 0));
  if (q === "") palette.at = 0;
  const rows = palette.items.map((c, i) => {
    const b = el("button", i === palette.at ? "active" : "");
    b.type = "button";
    if (c.agent) b.dataset.agent = c.agent;
    b.append(el("span", "p-label", c.label));
    if (c.hint) b.appendChild(el("span", "p-hint", c.hint));
    b.addEventListener("click", () => runPalette(i));
    b.addEventListener("mousemove", () => {
      if (palette.at === i) return;
      palette.at = i;
      for (const [n, row] of [...$("palette-list").children].entries()) row.firstChild.classList.toggle("active", n === i);
    });
    const li = el("li");
    li.appendChild(b);
    return li;
  });
  $("palette-list").replaceChildren(...(rows.length ? rows : [el("li", "p-none", "Nothing matches")]));
  const active = $("palette-list").querySelector(".active");
  if (active) active.scrollIntoView({ block: "nearest" });
}

function runPalette(i) {
  const cmd = palette.items[i];
  closePalette();
  if (cmd) cmd.run();
}

// ---- wiring -----------------------------------------------------------------

document.addEventListener("DOMContentLoaded", () => {
  renderTypeFilter();
  const saved = localStorage.getItem(INSPECTOR_KEY);
  setInspector(saved ? saved === "1" : window.matchMedia("(min-width: 1101px)").matches, false);
  $("composer").addEventListener("submit", submit);
  $("new-session").addEventListener("click", newSession);
  $("permission-mode").addEventListener("change", (ev) => {
    if (!state.id) state.permissionChoice = ev.target.value;
    syncPermissionMode(ev.target.value);
  });
  $("options-toggle").addEventListener("click", () => { $("options").hidden = !$("options").hidden; });
  $("compact").addEventListener("click", compact);
  $("copy-curl").addEventListener("click", (ev) => copy(grpcurl(), ev.currentTarget));
  $("inspector-toggle").addEventListener("click", () => setInspector($("inspector").hidden));
  $("inspector-close").addEventListener("click", () => setInspector(false));
  for (const b of document.querySelectorAll(".starter")) {
    b.addEventListener("click", () => {
      $("input").value = b.textContent;
      autoGrow();
      setSendButton();
      $("input").focus();
    });
  }
  for (const b of $("mode-switch").querySelectorAll(".mode-btn")) {
    b.addEventListener("click", () => { pickMode(b.dataset.mode); $("input").focus(); });
  }
  $("palette-key").textContent = `${MOD} K`;
  $("palette-open").addEventListener("click", openPalette);
  $("palette").addEventListener("mousedown", (ev) => { if (ev.target === $("palette")) closePalette(); });
  $("palette-input").addEventListener("input", renderPalette);
  $("palette-input").addEventListener("keydown", (ev) => {
    const n = palette.items.length;
    if (ev.key === "ArrowDown" || ev.key === "ArrowUp") {
      ev.preventDefault();
      if (n) palette.at = (palette.at + (ev.key === "ArrowDown" ? 1 : n - 1)) % n;
      renderPalette();
    } else if (ev.key === "Enter") {
      ev.preventDefault();
      runPalette(palette.at);
    } else if (ev.key === "Escape") {
      ev.preventDefault();
      closePalette();
    }
  });
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && state.doneUnseen) {
      state.doneUnseen = false;
      updateTitle();
    }
  });
  document.addEventListener("keydown", (ev) => {
    if ((ev.metaKey || ev.ctrlKey) && !ev.altKey && !ev.shiftKey && ev.key.toLowerCase() === "k") {
      ev.preventDefault();
      if ($("palette").hidden) openPalette(); else closePalette();
      return;
    }
    if ((ev.metaKey || ev.ctrlKey) && ev.key === "Enter" && $("palette").hidden && state.pending.size && !$("input").value.trim()) {
      ev.preventDefault();
      allowPending();
      return;
    }
    if (ev.key === "Escape" && deleteArmed.id) disarmDelete();
    if (ev.ctrlKey && !ev.metaKey && !ev.altKey && !ev.shiftKey && ev.key.toLowerCase() === "n") {
      ev.preventDefault();
      newSession();
    }
  });
  $("refresh").addEventListener("click", refreshInfo);
  $("filter-text").addEventListener("input", rebuildList);
  $("type-filter").addEventListener("change", (ev) => { state.typeFilter = ev.target.value; rebuildList(); });
  $("detail-close").addEventListener("click", closeDetail);
  $("copy-event").addEventListener("click", (ev) => {
    if (detailValue) copy(JSON.stringify(detailValue, null, 2), ev.currentTarget);
  });

  const scroll = $("scroll");
  let atEnd = true;
  scroll.addEventListener("scroll", () => { atEnd = scroll.scrollHeight - scroll.scrollTop - scroll.clientHeight < 120; });
  new ResizeObserver(() => { if (atEnd) scroll.scrollTop = scroll.scrollHeight; }).observe(scroll);

  const input = $("input");
  input.addEventListener("input", () => { autoGrow(); setSendButton(); });
  let sendingAt = 0;
  input.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter" && !ev.shiftKey && !ev.isComposing) {
      ev.preventDefault();
      sendingAt = performance.now();
      $("composer").requestSubmit();
    }
  });
  input.addEventListener("beforeinput", (ev) => {
    const lineBreak = ev.inputType === "insertLineBreak" || ev.inputType === "insertParagraph" ||
      (ev.inputType === "insertText" && ev.data === "\n");
    if (lineBreak && performance.now() - sendingAt < 1000) ev.preventDefault();
  });

  const resumeId = sessionStorage.getItem(CURRENT_KEY);
  renderSessions();
  newSession();
  loadMeta().then(() => { if (resumeId) openSession(resumeId); });
});
