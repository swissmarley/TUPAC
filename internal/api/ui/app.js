// TUPAC dashboard. No dependencies, no build step: served from tupacd under a strict CSP.
// Authentication: an HttpOnly session cookie plus the X-Tupac-UI header on every request
// (cross-site pages cannot send that header, so cookies alone never authorize anything).

const $ = (sel) => document.querySelector(sel);
const state = {
  me: null, info: null, nodes: [], sandboxes: [], ks: null, isAdmin: false,
  selected: null, tab: "overview", lastSeq: 0, filter: "", stateFilter: "",
};

// ---------- helpers ----------
function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

class APIError extends Error {
  constructor(status, problem) {
    super(problem?.detail || problem?.title || `HTTP ${status}`);
    this.status = status;
    this.problem = problem;
  }
}

async function api(method, path, body) {
  const opts = { method, credentials: "same-origin", headers: { "X-Tupac-UI": "1" } };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const r = await fetch(path, opts);
  if (r.status === 204) return null;
  const text = await r.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = text; }
  if (!r.ok) {
    if (r.status === 401 && path !== "/v1/ui/login") showLogin();
    throw new APIError(r.status, typeof data === "object" ? data : { title: text });
  }
  return data;
}

const enc = encodeURIComponent;
const GiB = 1024 ** 3;
function bytes(n) {
  if (!n) return "0";
  const u = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return `${n.toFixed(n >= 10 || i === 0 ? 0 : 1)} ${u[i]}`;
}
function ago(t) {
  if (!t) return "–";
  const s = Math.max(0, (Date.now() - new Date(t).getTime()) / 1000);
  if (s < 60) return `${Math.floor(s)}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 172800) return `${Math.floor(s / 3600)}h`;
  return `${Math.floor(s / 86400)}d`;
}
function badge(s) { return h("span", { class: `badge s-${s}` }, s); }
let toastTimer;
function toast(msg, bad = false) {
  const t = $("#toast");
  t.textContent = msg;
  t.className = bad ? "toast bad" : "toast";
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => (t.hidden = true), bad ? 6000 : 2500);
}
function bar(used, total) {
  const pct = total ? Math.min(100, (100 * used) / total) : 0;
  const cls = pct > 90 ? "bar bad" : pct > 75 ? "bar warn" : "bar";
  const fill = h("span");
  fill.style.width = `${pct}%`;
  return h("div", { class: cls, role: "meter", "aria-valuenow": Math.round(pct), "aria-valuemin": 0, "aria-valuemax": 100 }, fill);
}

// ---------- auth ----------
function showLogin() {
  $("#main").hidden = true;
  $("#login").hidden = false;
  $("#drawer").hidden = true;
  $("#panic").hidden = true;
  $("#logout").hidden = true;
  stopEvents();
}

async function boot() {
  const m = location.hash.match(/[#&]t=([^&]+)/);
  if (m) {
    history.replaceState(null, "", location.pathname); // never leave the token in history
    try {
      state.me = await api("POST", "/v1/ui/login", { token: decodeURIComponent(m[1]) });
    } catch (e) {
      $("#login-error").textContent = e.message;
      $("#login-error").hidden = false;
      showLogin();
      return;
    }
  } else {
    try {
      state.me = await api("GET", "/v1/ui/whoami");
    } catch {
      showLogin();
      return;
    }
  }
  await start();
}

$("#login-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  try {
    state.me = await api("POST", "/v1/ui/login", { apiKey: $("#apikey").value.trim() });
    $("#apikey").value = "";
    $("#login-error").hidden = true;
    await start();
  } catch (e) {
    $("#login-error").textContent = e.message;
    $("#login-error").hidden = false;
  }
});

$("#logout").addEventListener("click", async () => {
  await api("POST", "/v1/ui/logout").catch(() => {});
  state.me = null;
  showLogin();
});

const can = (scope) => !!state.me && (state.me.scopes.includes(scope) || state.me.scopes.includes("admin"));

async function start() {
  $("#login").hidden = true;
  $("#main").hidden = false;
  $("#logout").hidden = false;
  $("#whoami").textContent = state.me.name;
  state.isAdmin = can("admin");
  $("#panic").hidden = !state.isAdmin;
  $("#new-sandbox").hidden = !can("sandbox:write");
  try {
    state.info = await api("GET", "/v1/info");
    $("#node-info").textContent = `v${state.info.version}`;
  } catch {}
  await refresh();
  startEvents();
  clearInterval(state.timer);
  state.timer = setInterval(refresh, 5000);
}

// ---------- data ----------
async function refresh() {
  const jobs = [
    api("GET", "/v1/sandboxes?limit=1000").then((l) => (state.sandboxes = l.items || [])),
    can("node:read")
      ? api("GET", "/v1/nodes").then((l) => (state.nodes = l.items || []))
      : Promise.resolve(),
    state.isAdmin ? api("GET", "/v1/admin/kill-switch").then((k) => (state.ks = k)) : Promise.resolve(),
  ];
  const res = await Promise.allSettled(jobs);
  const failed = res.find((r) => r.status === "rejected");
  $("#conn").className = failed ? "conn down" : "conn live";
  renderNodes();
  renderSandboxes();
  renderKillSwitch();
  if (state.selected && state.tab === "overview") renderDrawer();
}

// ---------- nodes ----------
function renderNodes() {
  const box = $("#nodes");
  box.replaceChildren();
  if (!can("node:read")) {
    box.append(h("p", { class: "muted" }, "Your key has no node:read scope."));
    return;
  }
  let slotsUsed = 0, slotsTotal = 0;
  for (const n of state.nodes) {
    const c = n.capacity || {};
    const s = c.macosSlots || { total: 0, used: 0, foreign: 0, queued: 0 };
    slotsUsed += (s.used || 0) + (s.foreign || 0);
    slotsTotal += s.total || 0;
    const slots = h("div", { class: "slots", title: `${s.used} TUPAC, ${s.foreign} other, ${s.queued} queued` });
    for (let i = 0; i < s.total; i++) {
      slots.append(h("span", { class: i < s.used ? "slot used" : i < s.used + s.foreign ? "slot foreign" : "slot" }));
    }
    box.append(
      h("article", { class: "card" },
        h("div", { class: "node-head" },
          h("span", { class: "node-name" }, n.name, n.local ? h("span", { class: "muted" }, " · this Mac") : null),
          badge(n.frozen && n.state === "ready" ? "draining" : n.state)),
        h("div", { class: "metric" }, h("span", { class: "label" }, "macOS VMs"), slots, h("span", {}, `${(s.used || 0) + (s.foreign || 0)}/${s.total}`)),
        h("div", { class: "metric" }, h("span", { class: "label" }, "Memory"), bar(c.usedMemoryBytes || 0, c.memoryBudget || 0),
          h("span", {}, `${bytes(c.usedMemoryBytes || 0)} / ${bytes(c.memoryBudget || 0)}`)),
        h("div", { class: "metric" }, h("span", { class: "label" }, "vCPU"), bar(c.usedVCPUs || 0, (c.cpus || 0) * 2),
          h("span", {}, `${c.usedVCPUs || 0} on ${c.cpus || 0} cores`)),
        h("div", { class: "metric" }, h("span", { class: "label" }, "Disk free"), h("span", {}, bytes(c.diskAvailBytes || 0)),
          h("span", { class: "muted" }, c.memoryPressure ? `pressure ${c.memoryPressure}` : "")),
        h("div", { class: "metric" }, h("span", { class: "label" }, "Sandboxes"), h("span", {}, n.sandboxes),
          h("span", { class: "muted" }, n.local ? "" : `seen ${ago(n.lastSeen)} ago`)),
      ),
    );
  }
  $("#cluster-summary").textContent = state.nodes.length > 1
    ? `${state.nodes.length} nodes · macOS ${slotsUsed}/${slotsTotal} slots`
    : `macOS ${slotsUsed}/${slotsTotal} slots`;
  const sel = $("#node-select");
  const cur = sel.value;
  sel.replaceChildren(h("option", { value: "" }, "auto"), ...state.nodes.filter((n) => n.state === "ready").map((n) => h("option", { value: n.id }, n.name)));
  sel.value = cur;
}

// ---------- sandboxes ----------
function matches(sb) {
  const f = state.filter.toLowerCase();
  if (state.stateFilter && sb.state !== state.stateFilter) return false;
  if (!f) return true;
  const hay = [sb.id, sb.name, sb.image, ...Object.entries(sb.labels || {}).map(([k, v]) => `${k}=${v}`)].join(" ").toLowerCase();
  return hay.includes(f);
}
const nodeName = (id) => (state.nodes.find((n) => n.id === id) || {}).name || id || "–";

function actionsFor(sb) {
  if (!can("sandbox:write")) return [];
  const act = (label, fn, cls = "act") => h("button", { class: cls, onclick: (e) => { e.stopPropagation(); fn(); } }, label);
  const out = [];
  if (sb.state === "running") out.push(act("Sleep", () => lifecycle(sb, "sleep")), act("Stop", () => lifecycle(sb, "stop")));
  if (sb.state === "sleeping" || sb.state === "stopped") out.push(act("Start", () => lifecycle(sb, "start")));
  if (sb.state !== "destroying" && sb.state !== "unknown") out.push(act("Delete", () => destroy(sb), "act danger"));
  return out;
}

async function lifecycle(sb, action) {
  try {
    await api("POST", `/v1/sandboxes/${enc(sb.id)}/${action}`);
    toast(`${sb.name || sb.id}: ${action} requested`);
    refresh();
  } catch (e) { toast(e.message, true); }
}

async function destroy(sb) {
  if (!confirm(`Delete ${sb.name || sb.id}? Its disk is moved to the trash.`)) return;
  try {
    await api("DELETE", `/v1/sandboxes/${enc(sb.id)}`);
    toast(`${sb.name || sb.id} deleted`);
    if (state.selected === sb.id) closeDrawer();
    refresh();
  } catch (e) { toast(e.message, true); }
}

function renderSandboxes() {
  const body = $("#sandboxes tbody");
  const list = state.sandboxes.filter(matches);
  body.replaceChildren(
    ...list.map((sb) =>
      h("tr", { onclick: () => openDrawer(sb.id), tabindex: 0, onkeydown: (e) => e.key === "Enter" && openDrawer(sb.id) },
        h("td", {}, h("div", { class: "sb-name" }, sb.name || sb.image), h("div", { class: "sb-id" }, sb.id)),
        h("td", { title: sb.stateReason || "" }, badge(sb.state), sb.queuePosition ? h("span", { class: "muted" }, ` #${sb.queuePosition}`) : null),
        h("td", {}, sb.os === "macos" ? "macOS" : "Linux"),
        h("td", {}, nodeName(sb.nodeId)),
        h("td", {}, `${sb.resources.cpu} vCPU · ${bytes((sb.resources.memoryMiB || 0) * 1048576)}`),
        h("td", {}, sb.network?.profile || "–", sb.network?.egress ? h("span", { class: "muted", title: "custom egress rules" }, " +rules") : null),
        h("td", { title: sb.createdAt }, ago(sb.createdAt)),
        h("td", { class: "right" }, h("span", { class: "acts" }, actionsFor(sb))),
      ),
    ),
  );
  $("#empty").hidden = list.length > 0;
}

$("#filter").addEventListener("input", (e) => { state.filter = e.target.value; renderSandboxes(); });
$("#state-filter").addEventListener("change", (e) => { state.stateFilter = e.target.value; renderSandboxes(); });

// ---------- drawer ----------
function openDrawer(id) {
  state.selected = id;
  state.tab = "overview";
  for (const b of document.querySelectorAll("#d-tabs button")) b.classList.toggle("active", b.dataset.tab === "overview");
  $("#drawer").hidden = false;
  renderDrawer();
}
function closeDrawer() { state.selected = null; $("#drawer").hidden = true; }
$("#d-close").addEventListener("click", closeDrawer);
document.addEventListener("keydown", (e) => { if (e.key === "Escape" && !$("#drawer").hidden) closeDrawer(); });
for (const b of document.querySelectorAll("#d-tabs button")) {
  b.addEventListener("click", () => {
    state.tab = b.dataset.tab;
    for (const x of document.querySelectorAll("#d-tabs button")) x.classList.toggle("active", x === b);
    renderDrawer();
  });
}

const kv = (pairs) => h("dl", { class: "kv" }, pairs.flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v ?? "–")]));

async function renderDrawer() {
  const id = state.selected;
  const sb = state.sandboxes.find((s) => s.id === id);
  if (!sb) { closeDrawer(); return; }
  $("#d-title").textContent = sb.name || sb.image;
  $("#d-sub").textContent = sb.id;
  const body = $("#d-body");
  const tab = state.tab;
  const set = (...els) => { if (state.selected === id && state.tab === tab) body.replaceChildren(...els); };
  if (tab === "overview") {
    const els = [kv([
      ["State", h("span", {}, badge(sb.state), sb.stateReason ? h("span", { class: "muted" }, ` ${sb.stateReason}`) : null)],
      ["Image", sb.image], ["OS", sb.os], ["Node", nodeName(sb.nodeId)],
      ["Resources", `${sb.resources.cpu} vCPU, ${bytes((sb.resources.memoryMiB || 0) * 1048576)}, ${sb.resources.diskGiB} GiB disk`],
      ["Network", sb.network?.profile], ["Guest IP", sb.guestIP],
      ["Labels", Object.entries(sb.labels || {}).map(([k, v]) => `${k}=${v}`).join(", ") || "–"],
      ["Env vars", (sb.envKeys || []).join(", ") || "–"],
      ["Created", new Date(sb.createdAt).toLocaleString()],
      ["Expires", sb.expiresAt ? new Date(sb.expiresAt).toLocaleString() : "never"],
      ["Last activity", sb.lastActivityAt ? `${ago(sb.lastActivityAt)} ago` : "–"],
    ])];
    set(...els);
    if (sb.state === "running") {
      try {
        const st = await api("GET", `/v1/sandboxes/${enc(id)}/stats`);
        els.push(h("h3", {}, "Guest"), kv([
          ["Load", `${st.load1.toFixed(2)} ${st.load5.toFixed(2)} ${st.load15.toFixed(2)}`],
          ["Memory", h("div", {}, bar(st.memTotalBytes - st.memAvailableBytes, st.memTotalBytes), `${bytes(st.memTotalBytes - st.memAvailableBytes)} / ${bytes(st.memTotalBytes)}`)],
          ["Disk", h("div", {}, bar(st.diskTotalBytes - st.diskFreeBytes, st.diskTotalBytes), `${bytes(st.diskTotalBytes - st.diskFreeBytes)} / ${bytes(st.diskTotalBytes)}`)],
          ["Processes", st.processes], ["Uptime", `${Math.floor(st.uptimeSec / 60)} min`],
        ]));
        set(...els);
      } catch {}
    }
  } else if (tab === "previews") {
    set(h("p", { class: "muted" }, "Loading…"));
    try {
      const [pv, ports] = await Promise.all([
        api("GET", `/v1/sandboxes/${enc(id)}/previews`),
        sb.state === "running" ? api("GET", `/v1/sandboxes/${enc(id)}/ports`).catch(() => ({ items: [] })) : { items: [] },
      ]);
      const open = async (p) => {
        if (p.access === "public") { window.open(p.url, "_blank", "noopener"); return; }
        try {
          const l = await api("POST", `/v1/sandboxes/${enc(id)}/previews/${enc(p.id)}/link`);
          window.open(l.url, "_blank", "noopener");
        } catch (e) { toast(e.message, true); }
      };
      const list = h("ul", { class: "list" }, (pv.items || []).map((p) =>
        h("li", {}, h("span", {}, h("a", { href: p.url, onclick: (e) => { e.preventDefault(); open(p); } }, p.url), " ", h("span", { class: "badge" }, p.access)),
          can("preview:write") ? h("button", { class: "act danger", onclick: async () => {
            try { await api("DELETE", `/v1/sandboxes/${enc(id)}/previews/${enc(p.id)}`); renderDrawer(); } catch (e) { toast(e.message, true); }
          } }, "Remove") : null)));
      const port = h("input", { type: "number", min: 1, max: 65535, placeholder: "port", class: "w-port" });
      const access = h("select", {}, h("option", {}, "private"), h("option", {}, "tailnet"), state.isAdmin ? h("option", {}, "public") : null);
      const form = can("preview:write") ? h("form", { class: "inline-form", onsubmit: async (e) => {
        e.preventDefault();
        try {
          await api("POST", `/v1/sandboxes/${enc(id)}/previews`, { port: Number(port.value), access: access.value });
          renderDrawer();
        } catch (err) { toast(err.message, true); }
      } }, port, access, h("button", { class: "btn primary small" }, "Add preview")) : null;
      const listening = (ports.items || []).filter((p) => p.port < 32768);
      set(form, (pv.items || []).length ? list : h("p", { class: "muted" }, "No previews."),
        listening.length ? h("h3", {}, "Listening ports") : null,
        listening.length ? h("ul", { class: "list" }, listening.map((p) => h("li", {}, h("span", { class: "mono" }, `${p.address}:${p.port}`),
          h("span", { class: "muted" }, p.process || ""), p.reachable ? "" : h("span", { class: "muted" }, "loopback only")))) : null);
    } catch (e) { set(h("p", { class: "error" }, e.message)); }
  } else if (tab === "network") {
    const eg = sb.network?.egress || {};
    const allow = h("input", { value: (eg.allow || []).join(", "), placeholder: "e.g. pypi.org, *.github.com, 10.1.0.0/16:5432" });
    const deny = h("input", { value: (eg.deny || []).join(", "), placeholder: "e.g. 203.0.113.0/24" });
    const log = h("input", { type: "checkbox", checked: eg.logConnections || null });
    const split = (s) => s.split(",").map((x) => x.trim()).filter(Boolean);
    set(kv([["Profile", sb.network?.profile]]),
      h("form", { class: "form flush", onsubmit: async (e) => {
        e.preventDefault();
        try {
          await api("PATCH", `/v1/sandboxes/${enc(id)}`, { network: { egress: { allow: split(allow.value), deny: split(deny.value), logConnections: log.checked } } });
          toast("Egress rules applied");
          refresh();
        } catch (err) { toast(err.message, true); }
      } },
      h("label", {}, "Allow only (empty = profile default)", allow),
      h("label", {}, "Deny", deny),
      h("label", { class: "check" }, log, "Log every outbound connection (net.flow events)"),
      can("sandbox:write") ? h("div", { class: "actions" }, h("button", { class: "btn primary" }, "Apply live")) : null));
  } else if (tab === "exec") {
    const out = h("pre", { class: "out" }, "");
    const cmd = h("input", { placeholder: "uname -a", autocomplete: "off" });
    set(can("sandbox:exec") ? h("form", { class: "inline-form", onsubmit: async (e) => {
      e.preventDefault();
      const c = cmd.value.trim();
      if (!c) return;
      out.textContent += `$ ${c}\n`;
      try {
        const r = await api("POST", `/v1/sandboxes/${enc(id)}/exec`, { command: c, timeout: "60s" });
        out.textContent += (r.stdout || "") + (r.stderr || "") + (r.exitCode ? `[exit ${r.exitCode}]\n` : "");
      } catch (err) { out.textContent += `error: ${err.message}\n`; }
      out.scrollTop = out.scrollHeight;
      cmd.select();
    } }, cmd, h("button", { class: "btn primary small" }, "Run")) : h("p", { class: "muted" }, "Requires the sandbox:exec scope."), out,
    h("p", { class: "muted" }, "For an interactive shell: ", h("code", {}, `tupac sandbox ssh ${sb.name || sb.id}`)));
  } else if (tab === "logs") {
    set(h("p", { class: "muted" }, "Loading…"));
    try {
      const r = await fetch(`/v1/sandboxes/${enc(id)}/logs?tail=300`, { credentials: "same-origin", headers: { "X-Tupac-UI": "1" } });
      const text = r.ok ? await r.text() : `HTTP ${r.status}`;
      set(h("div", { class: "inline-form" }, h("button", { class: "btn small", onclick: renderDrawer }, "Refresh")), h("pre", { class: "out" }, text || "(empty)"));
    } catch (e) { set(h("p", { class: "error" }, e.message)); }
  }
}

// ---------- create ----------
$("#new-sandbox").addEventListener("click", async () => {
  $("#create-error").hidden = true;
  try {
    const imgs = await api("GET", "/v1/images");
    $("#images").replaceChildren(...imgs.map((i) => h("option", { value: i.ref }, `${i.os} · ${bytes(i.sizeBytes)}`)));
  } catch {}
  $("#create-dialog").showModal();
});

$("#create-form").addEventListener("submit", async (ev) => {
  if (ev.submitter?.value !== "ok") return;
  ev.preventDefault();
  const f = new FormData(ev.target);
  const req = { image: f.get("image").trim(), network: {}, resources: {}, lifecycle: {}, scheduling: {} };
  if (f.get("name")) req.name = f.get("name").trim();
  if (f.get("profile")) req.network.profile = f.get("profile");
  if (f.get("cpu")) req.resources.cpu = Number(f.get("cpu"));
  if (f.get("memory")) req.resources.memoryMiB = Number(f.get("memory"));
  if (f.get("ttl")) req.lifecycle.ttl = f.get("ttl").trim();
  if (f.get("node")) req.scheduling.node = f.get("node");
  if (f.get("queue")) req.scheduling.onCapacity = "queue";
  const ports = String(f.get("previews") || "").split(",").map((s) => Number(s.trim())).filter((n) => n > 0);
  if (ports.length) req.previews = ports.map((port) => ({ port }));
  const btn = $("#create-submit");
  btn.disabled = true;
  btn.textContent = "Creating…";
  try {
    const sb = await api("POST", "/v1/sandboxes", req);
    $("#create-dialog").close();
    ev.target.reset();
    toast(sb.state === "queued" ? `${sb.id} queued (#${sb.queuePosition})` : `${sb.id} ${sb.state}`);
    refresh();
  } catch (e) {
    $("#create-error").textContent = e.status === 429 ? `${e.message} — tick “Queue” to wait for a slot.` : e.message;
    $("#create-error").hidden = false;
  } finally {
    btn.disabled = false;
    btn.textContent = "Create";
  }
});

// ---------- kill switch ----------
function renderKillSwitch() {
  const b = $("#ks-banner");
  const ks = state.ks;
  if (!ks || !ks.engaged) { b.hidden = true; $("#panic").hidden = !state.isAdmin; return; }
  $("#panic").hidden = true;
  b.replaceChildren(
    h("span", {}, `Kill switch engaged (${ks.mode}) ${ks.engagedAt ? ago(ks.engagedAt) + " ago" : ""} — egress cut, admissions frozen, ${(ks.affected || []).length} VM(s) affected.`),
    state.isAdmin ? h("button", { class: "btn", onclick: async () => {
      if (!confirm("Release the kill switch? Egress and admissions resume; frozen VMs continue.")) return;
      try { await api("DELETE", "/v1/admin/kill-switch"); toast("Kill switch released"); refresh(); } catch (e) { toast(e.message, true); }
    } }, "Release") : null);
  b.hidden = false;
}
$("#panic").addEventListener("click", () => $("#ks-dialog").showModal());
$("#ks-form").addEventListener("submit", async (ev) => {
  if (ev.submitter?.value !== "ok") return;
  const mode = new FormData(ev.target).get("mode");
  try {
    await api("POST", "/v1/admin/kill-switch", { mode });
    toast(`Kill switch engaged (${mode})`, true);
  } catch (e) { toast(e.message, true); }
  refresh();
});

// ---------- events (SSE over fetch, so the CSRF header is sent) ----------
let evAbort = null;
function stopEvents() { if (evAbort) evAbort.abort(); evAbort = null; }
async function startEvents() {
  stopEvents();
  const ctl = new AbortController();
  evAbort = ctl;
  let backoff = 1000;
  while (!ctl.signal.aborted) {
    try {
      const q = state.lastSeq ? `since=${state.lastSeq}` : "tail=50";
      const r = await fetch(`/v1/events?${q}`, { credentials: "same-origin", headers: { "X-Tupac-UI": "1", Accept: "text/event-stream" }, signal: ctl.signal });
      if (r.status === 401) { showLogin(); return; }
      if (!r.ok || !r.body) throw new Error(`HTTP ${r.status}`);
      $("#conn").className = "conn live";
      backoff = 1000;
      const reader = r.body.pipeThrough(new TextDecoderStream()).getReader();
      let buf = "";
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += value;
        let i;
        while ((i = buf.indexOf("\n\n")) >= 0) {
          const chunk = buf.slice(0, i);
          buf = buf.slice(i + 2);
          const data = chunk.split("\n").filter((l) => l.startsWith("data:")).map((l) => l.slice(5).trim()).join("\n");
          if (data) { try { onEvent(JSON.parse(data)); } catch {} }
        }
      }
    } catch (e) {
      if (ctl.signal.aborted) return;
      $("#conn").className = "conn down";
    }
    await new Promise((res) => setTimeout(res, backoff));
    backoff = Math.min(backoff * 2, 30000);
  }
}

let refreshSoon;
function onEvent(e) {
  if (e.seq) state.lastSeq = Math.max(state.lastSeq, e.seq);
  if (e.type.startsWith("audit.")) return;
  const list = $("#events");
  const cls = /error|down|failed|denied|killswitch\.engaged/.test(e.type) ? "ty bad" : /running|joined|up$|released/.test(e.type) ? "ty ok" : "ty";
  let detail = e.subject || "";
  if (e.type === "net.flow" && e.payload) detail = `${e.subject} ${e.payload.allowed ? "→" : "✕"} ${e.payload.proto} ${e.payload.dst} ${(e.payload.names || []).join(",")} ${e.payload.reason || ""}`;
  if (e.actor && e.actor.startsWith("node:")) detail += ` (${nodeName(e.actor.slice(5))})`;
  list.prepend(h("li", {}, h("span", { class: "t" }, new Date(e.time).toLocaleTimeString()), h("span", { class: cls }, e.type), h("span", { class: "s" }, detail)));
  while (list.children.length > 200) list.lastChild.remove();
  if (/^(sandbox|node|killswitch|preview)\./.test(e.type)) {
    clearTimeout(refreshSoon);
    refreshSoon = setTimeout(refresh, 300);
  }
}
$("#clear-events").addEventListener("click", () => $("#events").replaceChildren());

boot();
