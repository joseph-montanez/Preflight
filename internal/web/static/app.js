/* preflight web SPA: hash routing (#/, #/jobs, #/job/:id), dashboard
 * lists, job manager with SSE streaming + auto-reconnect. Vanilla JS,
 * no dependencies. The session cookie is HttpOnly; the CSRF token lives
 * in sessionStorage after login. */
(function () {
"use strict";

var app = document.getElementById("app");
var indicator = document.getElementById("job-indicator");

function csrf() { return sessionStorage.getItem("pf_csrf") || ""; }

function api(path, opts) {
  opts = opts || {};
  opts.headers = opts.headers || {};
  if (csrf()) opts.headers["X-CSRF-Token"] = csrf();
  return fetch(path, opts).then(function (res) {
    if (res.status === 401) { location.replace("/login"); throw new Error("login required"); }
    return res.json().then(function (body) {
      if (!res.ok) throw new Error((body && (body.error || body.status)) || ("http " + res.status));
      return body;
    });
  });
}

function esc(s) {
  return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) {
    return {"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"}[c];
  });
}

/* Theme: OS auto by default, toggle overrides via localStorage. */
function applyTheme() {
  var t = localStorage.getItem("pf_theme");
  if (t) document.documentElement.setAttribute("data-theme", t);
  else document.documentElement.removeAttribute("data-theme");
}
document.getElementById("theme-toggle").addEventListener("click", function () {
  var cur = document.documentElement.getAttribute("data-theme");
  if (!cur) {
    cur = (window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches) ? "dark" : "light";
  }
  localStorage.setItem("pf_theme", cur === "dark" ? "light" : "dark");
  applyTheme();
});
applyTheme();

document.getElementById("logout").addEventListener("click", function () {
  api("/api/logout", {method: "POST"}).catch(function () {}).then(function () {
    sessionStorage.removeItem("pf_csrf");
    location.replace("/login");
  });
});

/* Shared notification helper: fires an OS browser Notification only when
 * the user granted permission (prompted from jobs/sync/run pages), and
 * always leaves the in-app indicator as the fallback. */
function notifyUser(title, body) {
  refreshIndicator();
  try {
    if ("Notification" in window && Notification.permission === "granted") new Notification(title, {body: body});
  } catch (e) {}
}

/* Persistent global job indicator on every page. Remembers the last seen
 * status per job and fires notifyUser once when a known job turns
 * terminal (done/error/canceled). */
var indicatorTimer = null;
var lastJobStates = {};
function refreshIndicator() {
  api("/api/jobs").then(function (body) {
    var jobs = body.jobs || [];
    var active = null;
    for (var i = 0; i < jobs.length; i++) {
      if (jobs[i].status === "running" || jobs[i].status === "queued") { active = jobs[i]; break; }
    }
    if (active) {
      indicator.hidden = false;
      indicator.innerHTML = "";
      var a = document.createElement("a");
      a.href = "#/job/" + encodeURIComponent(active.id);
      a.textContent = "job " + active.id + ": " + active.status;
      indicator.appendChild(a);
    } else if (jobs.length) {
      indicator.hidden = false;
      indicator.textContent = "last job " + jobs[0].id + ": " + jobs[0].status;
    } else {
      indicator.hidden = true;
      indicator.textContent = "";
    }
    var seen = {};
    jobs.forEach(function (j) {
      seen[j.id] = true;
      var prev = lastJobStates[j.id];
      lastJobStates[j.id] = j.status;
      if (prev && prev !== j.status &&
          (j.status === "done" || j.status === "error" || j.status === "canceled")) {
        try {
          if ("Notification" in window && Notification.permission === "granted") {
            new Notification("job " + j.status, {body: (j.label || j.kind || "job") + " (" + j.id + ")"});
          }
        } catch (e) {}
      }
    });
    Object.keys(lastJobStates).forEach(function (id) { if (!seen[id]) delete lastJobStates[id]; });
  }).catch(function () {});
}
indicatorTimer = setInterval(refreshIndicator, 5000);
refreshIndicator();

/* ---- dashboard ---- */
function renderDashboard() {
  app.innerHTML = "<p>loading…</p>";
  Promise.all([api("/api/projects"), api("/api/accounts"), api("/api/tasks")]).then(function (r) {
    var html = "<h2>projects</h2>";
    if (!r[0].items.length) html += "<p class='muted'>none configured</p>";
    else {
      html += "<div class='cards'>" + r[0].items.map(function (p) {
        return "<div class='card'><h3>" + esc(p.name) + "</h3><div class='muted'>" + esc(p.id) + "</div>" +
          "<div>" + esc(p.remote_summary) + "</div><div class='muted'>account: " + esc(p.account_name || p.account_id) + "</div></div>";
      }).join("") + "</div>";
    }
    html += "<h2>accounts</h2>";
    if (!r[1].items.length) html += "<p class='muted'>none configured</p>";
    else {
      html += "<table><tr><th>name</th><th>protocol</th><th>host</th></tr>" + r[1].items.map(function (a) {
        return "<tr><td>" + esc(a.name) + "</td><td>" + esc(a.protocol) + "</td><td>" + esc(a.host) + ":" + esc(a.port) + "</td></tr>";
      }).join("") + "</table>";
    }
    html += "<h2>tasks</h2>";
    if (!r[2].items.length) html += "<p class='muted'>none configured</p>";
    else {
      html += "<table><tr><th>name</th><th>steps</th></tr>" + r[2].items.map(function (t) {
        return "<tr><td>" + esc(t.name) + "</td><td>" + esc(t.step_count) + "</td></tr>";
      }).join("") + "</table>";
    }
    app.innerHTML = html;
  }).catch(function (e) { app.innerHTML = "<p class='error'>" + esc(e.message) + "</p>"; });
}

/* ---- jobs list + echo launcher ---- */
function renderJobs() {
  stopStream();
  app.innerHTML = "<p>loading…</p>";
  api("/api/jobs").then(function (body) {
    var jobs = body.jobs || [];
    var html = "<h2>jobs</h2>";
    html += "<div class='plan-actions'><button id='jobs-notify' type='button'>enable notifications</button>" +
      "<span class='muted'>notifies on job done/error/canceled</span></div>";
    html += "<form id='echo-form'><input id='echo-msg' placeholder='echo message' value='hello'>" +
      "<button type='submit'>start echo job</button></form><p id='jobs-error' class='error'></p>";
    if (!jobs.length) html += "<p class='muted'>no jobs this session</p>";
    else {
      html += "<table><tr><th>id</th><th>kind</th><th>label</th><th>status</th></tr>" + jobs.map(function (j) {
        return "<tr><td><a href='#/job/" + encodeURIComponent(j.id) + "'>" + esc(j.id) + "</a></td>" +
          "<td>" + esc(j.kind) + "</td><td>" + esc(j.label) + "</td><td>" + esc(j.status) + "</td></tr>";
      }).join("") + "</table>";
    }
    app.innerHTML = html;
    document.getElementById("jobs-notify").addEventListener("click", function () {
      try { if ("Notification" in window && Notification.permission === "default") Notification.requestPermission(); } catch (e) {}
    });
    document.getElementById("echo-form").addEventListener("submit", function (ev) {
      ev.preventDefault();
      var msg = document.getElementById("echo-msg").value;
      api("/api/jobs", {method: "POST", headers: {"Content-Type": "application/json"},
        body: JSON.stringify({kind: "echo", message: msg})}).then(function (job) {
        location.hash = "#/job/" + job.id;
      }).catch(function (e) { document.getElementById("jobs-error").textContent = e.message; });
    });
  }).catch(function (e) { app.innerHTML = "<p class='error'>" + esc(e.message) + "</p>"; });
}

/* ---- job detail with SSE stream + auto-reconnect from last seq ---- */
var streamSrc = null;
var streamJobId = null;
var streamLastSeq = 0;
function stopStream() {
  if (streamSrc) { try { streamSrc.close(); } catch (e) {} streamSrc = null; }
  streamJobId = null;
}
function appendLog(ev) {
  var log = document.getElementById("job-log");
  if (!log) return;
  streamLastSeq = ev.seq;
  log.textContent += "[" + ev.stage + "] " + ev.message + "\n";
  log.scrollTop = log.scrollHeight;
  var st = document.getElementById("job-status");
  if (st) st.textContent = "streaming… event " + ev.seq;
}
function connectStream(jobId) {
  stopStream();
  streamJobId = jobId;
  var url = "/api/jobs/" + encodeURIComponent(jobId) + "/events?since=" + streamLastSeq;
  var src = new EventSource(url);
  streamSrc = src;
  src.addEventListener("job", function (ev) {
    try { appendLog(JSON.parse(ev.data)); } catch (e) {}
  });
  src.addEventListener("done", function (ev) {
    try {
      var body = JSON.parse(ev.data);
      var st = document.getElementById("job-status");
      if (st) st.textContent = "status: " + body.status;
    } catch (e) {}
    stopStream();
    refreshIndicator();
  });
  src.onerror = function () {
    // Auto-reconnect using the last seen seq; EventSource retries on
    // its own, this only covers a dead socket after the backoff.
    if (streamSrc !== src) return;
    src.close();
    if (streamJobId === jobId) {
      setTimeout(function () { if (streamJobId === jobId) connectStream(jobId); }, 2000);
    }
  };
}
function renderJobDetail(jobId) {
  stopStream();
  streamLastSeq = 0;
  app.innerHTML = "<p>loading…</p>";
  api("/api/jobs/" + encodeURIComponent(jobId)).then(function (job) {
    var html = "<h2>job " + esc(job.id) + " <span id='job-status' class='status-running'>" + esc(job.status) + "</span></h2>" +
      "<p class='muted'>" + esc(job.kind) + " — " + esc(job.label) + "</p>" +
      "<p><button id='cancel-btn' type='button'>cancel</button> <span id='job-err' class='error'></span></p>" +
      "<div id='job-log' class='log'></div>";
    app.innerHTML = html;
    var log = document.getElementById("job-log");
    (job.events || []).forEach(function (ev) {
      streamLastSeq = ev.seq;
      log.textContent += "[" + ev.stage + "] " + ev.message + "\n";
    });
    log.scrollTop = log.scrollHeight;
    document.getElementById("cancel-btn").addEventListener("click", function () {
      api("/api/jobs/" + encodeURIComponent(jobId) + "/cancel", {method: "POST"}).then(function (j) {
        document.getElementById("job-status").textContent = "status: " + j.status;
        refreshIndicator();
      }).catch(function (e) { document.getElementById("job-err").textContent = e.message; });
    });
    if (job.status === "running" || job.status === "queued") connectStream(jobId);
    else document.getElementById("job-status").textContent = "status: " + job.status;
  }).catch(function (e) { app.innerHTML = "<p class='error'>" + esc(e.message) + "</p>"; });
}

/* ---- sync page (Phase 2): scope browser -> scan -> plan review -> execute ---- */
var SY = { projects: [], project: "", path: "", entries: [], changed: {}, marks: {},
  job: null, lastSeq: 0, src: null,
  total: 0, page: 1, perPage: 50, pendingOnly: true, filter: "", rows: [], sel: 0,
  diffKey: null, diff: null, summary: null, stale: null };

function syncStop() {
  if (SY.src) { try { SY.src.close(); } catch (e) {} SY.src = null; }
}

function syncErr(e) {
  var el = document.getElementById("sync-err");
  if (el) el.textContent = e.message;
}

function renderSync() {
  stopStream();
  app.innerHTML = "<h2>sync</h2><div id='sync-err' class='error'></div>" +
    "<div class='panel'><h3>project + scope</h3>" +
    "<div class='plan-actions'><select id='sync-project'></select>" +
    "<button id='sync-git' type='button'>mark git changes</button>" +
    "<button id='sync-notify' type='button'>enable notifications</button></div>" +
    "<div class='crumb' id='sync-crumb'></div><ul class='tree' id='sync-tree'></ul>" +
    "<div class='plan-actions'><input id='sync-search' type='text' placeholder='search: name | %ext:go | %type:file | %contents:x'>" +
    "<button id='sync-search-go' type='button'>search</button></div><ul class='tree' id='sync-results'></ul></div>" +
    "<div class='panel'><h3>scan</h3><div class='plan-actions'>" +
    "workers <input id='sync-workers' type='number' min='1' max='64' value='4' style='width:4rem'>" +
    "compare <input id='sync-compare' type='number' min='1' max='64' value='4' style='width:4rem'>" +
    "<button id='sync-start' type='button'>start scan</button>" +
    "<button id='sync-cancel' type='button'>cancel</button> <span id='sync-status' class='muted'></span></div>" +
    "<div id='sync-log' class='log'></div></div>" +
    "<div class='panel'><h3>plan</h3><div class='plan-actions'>" +
    "<label><input id='sync-pending' type='checkbox'" + (SY.pendingOnly ? " checked" : "") + "> pending only</label>" +
    "<input id='sync-filter' type='text' placeholder='filter (f)' value='" + esc(SY.filter) + "'>" +
    "<button id='sync-skipall' type='button'>skip all</button>" +
    "<button id='sync-summary' type='button'>summary + execute (Enter)</button></div>" +
    "<div class='kbd-hint muted'>j/k move &middot; u upload &middot; d download &middot; x delete &middot; s skip &middot; Space cycle &middot; f filter &middot; i ignore &middot; Enter summary</div>" +
    "<table class='plan-table' id='plan-table' tabindex='0'><thead><tr><th>action</th><th>path</th><th>summary</th></tr></thead><tbody id='plan-rows'></tbody></table>" +
    "<div class='pager' id='sync-pager'></div><div id='sync-diff'></div><div id='sync-sumbox'></div></div>" +
    "<div id='sync-modal-root'></div>";
  document.getElementById("sync-notify").addEventListener("click", function () {
    try { if ("Notification" in window && Notification.permission === "default") Notification.requestPermission(); } catch (e) {}
  });
  document.getElementById("sync-git").addEventListener("click", syncMarkGit);
  document.getElementById("sync-search-go").addEventListener("click", syncSearch);
  document.getElementById("sync-search").addEventListener("keydown", function (ev) { if (ev.key === "Enter") syncSearch(); });
  document.getElementById("sync-start").addEventListener("click", syncStartScan);
  document.getElementById("sync-cancel").addEventListener("click", syncCancelJob);
  document.getElementById("sync-pending").addEventListener("change", function (ev) {
    SY.pendingOnly = ev.target.checked; SY.page = 1; loadPlan();
  });
  document.getElementById("sync-filter").addEventListener("change", function (ev) {
    SY.filter = ev.target.value; SY.page = 1; loadPlan();
  });
  document.getElementById("sync-skipall").addEventListener("click", syncSkipAll);
  document.getElementById("sync-summary").addEventListener("click", syncSummary);
  api("/api/projects").then(function (body) {
    SY.projects = body.items || [];
    var sel = document.getElementById("sync-project");
    sel.innerHTML = SY.projects.map(function (p) {
      return "<option value='" + esc(p.id) + "'>" + esc(p.name) + "</option>";
    }).join("");
    if (!SY.project && SY.projects.length) SY.project = SY.projects[0].id;
    sel.value = SY.project;
    sel.addEventListener("change", function () {
      SY.project = sel.value; SY.path = ""; SY.marks = {}; SY.page = 1;
      SY.job = null; SY.lastSeq = 0; syncStop(); loadTree();
    });
    loadTree();
    if (SY.job) syncReattach();
    else if (SY.project) loadPlanQuiet();
  }).catch(syncErr);
}

function syncCrumb() {
  var el = document.getElementById("sync-crumb");
  if (!el) return;
  var parts = SY.path ? SY.path.split("/") : [];
  var html = "<a href='#' data-p=''>root</a>";
  var acc = "";
  parts.forEach(function (p) {
    acc = acc ? acc + "/" + p : p;
    html += " / <a href='#' data-p='" + esc(acc) + "'>" + esc(p) + "</a>";
  });
  el.innerHTML = html;
  el.querySelectorAll("a").forEach(function (a) {
    a.addEventListener("click", function (ev) { ev.preventDefault(); SY.path = a.getAttribute("data-p"); loadTree(); });
  });
}

function loadTree() {
  if (!SY.project) return;
  api("/api/projects/" + encodeURIComponent(SY.project) + "/tree?path=" + encodeURIComponent(SY.path)).then(function (body) {
    SY.entries = body.entries || [];
    SY.changed = {};
    (body.changed || []).forEach(function (p) { SY.changed[p] = true; });
    syncCrumb();
    renderTree();
  }).catch(syncErr);
}

function syncChangedUnder(rel) {
  for (var p in SY.changed) {
    if (p === rel || p.indexOf(rel + "/") === 0) return true;
  }
  return false;
}

function renderTree() {
  var ul = document.getElementById("sync-tree");
  if (!ul) return;
  ul.innerHTML = SY.entries.map(function (e) {
    var checked = SY.marks[e.rel] ? " checked" : "";
    var dot = syncChangedUnder(e.rel) ? " <span class='changed-dot' title='git changed'>*</span>" : "";
    var name = e.is_dir
      ? "<a href='#' data-d='" + esc(e.rel) + "'>" + esc(e.name) + "/</a>"
      : "<span class='rel'>" + esc(e.name) + "</span>";
    var map = e.mapping ? " <span class='map'>" + esc(e.mapping) + "</span>" : "";
    return "<li class='" + (e.excluded ? "excluded" : "") + "'><input type='checkbox' data-rel='" + esc(e.rel) + "'" + checked + ">" +
      name + dot + map + "</li>";
  }).join("");
  ul.querySelectorAll("input[type=checkbox]").forEach(function (cb) {
    cb.addEventListener("change", function () {
      var rel = cb.getAttribute("data-rel");
      if (cb.checked) SY.marks[rel] = true; else delete SY.marks[rel];
    });
  });
  ul.querySelectorAll("a[data-d]").forEach(function (a) {
    a.addEventListener("click", function (ev) { ev.preventDefault(); SY.path = a.getAttribute("data-d"); loadTree(); });
  });
}

function syncMarkGit() {
  if (!SY.project) return;
  api("/api/projects/" + encodeURIComponent(SY.project) + "/git-changes").then(function (body) {
    (body.changes || []).forEach(function (p) { SY.marks[p] = true; });
    renderTree();
    syncLog("marked " + (body.changes || []).length + " git-changed paths");
  }).catch(syncErr);
}

function syncSearch() {
  if (!SY.project) return;
  var q = document.getElementById("sync-search").value;
  api("/api/projects/" + encodeURIComponent(SY.project) + "/search", {method: "POST",
    headers: {"Content-Type": "application/json"}, body: JSON.stringify({query: q, scope: SY.path})}).then(function (body) {
    var ul = document.getElementById("sync-results");
    var html = (body.results || []).map(function (r) {
      var inMarks = SY.marks[r.path] ? " checked" : "";
      return "<li><input type='checkbox' data-rel='" + esc(r.path) + "'" + inMarks + ">" +
        "<span class='rel'>" + esc(r.path) + (r.dir ? "/" : "") + "</span></li>";
    }).join("") + (body.truncated ? "<li class='muted'>truncated at 500</li>" : "");
    ul.innerHTML = html || "<li class='muted'>no matches</li>";
    ul.querySelectorAll("input[type=checkbox]").forEach(function (cb) {
      cb.addEventListener("change", function () {
        var rel = cb.getAttribute("data-rel");
        if (cb.checked) SY.marks[rel] = true; else delete SY.marks[rel];
        renderTree();
      });
    });
  }).catch(syncErr);
}

function syncLog(msg) {
  var log = document.getElementById("sync-log");
  if (log) { log.textContent += msg + "\n"; log.scrollTop = log.scrollHeight; }
}

function syncStatus(msg) {
  var el = document.getElementById("sync-status");
  if (el) el.textContent = msg;
}

function syncStartScan() {
  if (!SY.project) return;
  var scopes = Object.keys(SY.marks);
  var workers = parseInt(document.getElementById("sync-workers").value, 10) || 0;
  var compare = parseInt(document.getElementById("sync-compare").value, 10) || 0;
  document.getElementById("sync-log").textContent = "";
  api("/api/jobs", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify({kind: "sync-scan", project_id: SY.project, scopes: scopes, workers: workers, compare: compare})}).then(function (job) {
    SY.job = job; SY.lastSeq = 0; SY.stale = null;
    document.getElementById("sync-sumbox").innerHTML = "";
    connectSyncStream(job.id);
    syncStatus("scan running");
  }).catch(syncErr);
}

function syncCancelJob() {
  if (!SY.job) return;
  api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/cancel", {method: "POST"}).then(function (job) {
    SY.job = job; syncStatus("status: " + job.status); refreshIndicator();
  }).catch(syncErr);
}

function syncJobEventUrl(id) {
  return "/api/jobs/" + encodeURIComponent(id) + "/events?since=" + SY.lastSeq;
}

function connectSyncStream(id) {
  syncStop();
  var src = new EventSource(syncJobEventUrl(id));
  SY.src = src;
  src.addEventListener("job", function (ev) {
    var parsed;
    try { parsed = JSON.parse(ev.data); } catch (e) { return; }
    SY.lastSeq = parsed.seq;
    syncOnEvent(parsed);
  });
  src.addEventListener("done", function (ev) {
    try {
      var body = JSON.parse(ev.data);
      syncStatus("status: " + body.status);
      syncLog("job " + body.status);
      syncNotify("sync " + body.status, "job " + id);
    } catch (e) {}
    syncStop();
    refreshIndicator();
  });
  src.onerror = function () {
    if (SY.src !== src) return;
    src.close();
    setTimeout(function () { if (SY.job && SY.job.id === id) connectSyncStream(id); }, 2000);
  };
}

function syncReattach() {
  // Navigation away + back: replay history, reopen a pending modal, resume the stream.
  api("/api/jobs/" + encodeURIComponent(SY.job.id)).then(function (job) {
    SY.job = job;
    var log = document.getElementById("sync-log");
    if (log) {
      log.textContent = "";
      (job.events || []).forEach(function (ev) {
        SY.lastSeq = Math.max(SY.lastSeq, ev.seq);
        if (ev.stage === "input-request") return;
        log.textContent += "[" + ev.stage + "] " + ev.message + "\n";
      });
      log.scrollTop = log.scrollHeight;
    }
    var pending = null;
    (job.events || []).forEach(function (ev) { if (ev.stage === "input-request") pending = ev; });
    if (job.status === "needs_input" && pending) {
      try { syncOpenModal(JSON.parse(pending.message)); } catch (e) {}
    }
    if (job.status === "running" || job.status === "needs_input") connectSyncStream(job.id);
    else syncStatus("status: " + job.status);
    loadPlanQuiet();
  }).catch(syncErr);
}

function syncOnEvent(ev) {
  var msg = {};
  try { msg = JSON.parse(ev.message); } catch (e) { msg = {raw: ev.message}; }
  switch (ev.stage) {
    case "input-request":
      syncLog("[input] " + (msg.kind || "") + " " + (msg.label || ""));
      syncOpenModal(msg);
      break;
    case "plan-ready":
      syncLog("[plan] " + (msg.items || 0) + " items");
      SY.page = 1; loadPlan(); syncSummaryQuiet();
      break;
    case "file-done":
      syncLog("[file] " + (msg.path || "") + " " + (msg.action || "") + (msg.error ? " ERROR " + msg.error : ""));
      break;
    case "deploy-done":
      syncLog("[done] " + (msg.done || 0) + "/" + (msg.total || 0) + " failed=" + (msg.failed || 0));
      syncSummary();
      break;
    case "transfer-progress":
      syncStatus((msg.path || "") + " " + (msg.done || 0) + "/" + (msg.total || 0));
      break;
    default:
      syncLog("[" + ev.stage + "] " + ev.message);
  }
  if (ev.stage === "plan-ready" || ev.stage === "deploy-done") refreshIndicator();
}

function syncOpenModal(req) {
  var root = document.getElementById("sync-modal-root");
  if (!root) return;
  var body = "";
  if (req.kind === "hostkey") {
    var verb = req.result === "changed" ? "CHANGED (possible man-in-the-middle)" : "unknown";
    body = "<div class='modal'><h3>host key " + esc(verb) + "</h3>" +
      "<div>" + esc(req.account || "") + " @ " + esc(req.label || "") + "</div>" +
      "<div class='fingerprint'>SHA256: " + esc(req.fingerprint || "") + "</div>" +
      "<div class='row'><button id='m-once' type='button'>trust once</button>" +
      "<button id='m-persist' type='button'>trust + save</button>" +
      "<button id='m-reject' type='button'>reject</button></div></div>";
  } else {
    body = "<div class='modal'><h3>secret needed</h3><div>" + esc(req.account || "") + ": " + esc(req.label || "") + "</div>" +
      "<input id='m-value' type='password' autocomplete='off'>" +
      "<label><input id='m-save' type='checkbox'> save to secrets file</label>" +
      "<div class='row'><button id='m-ok' type='button'>submit</button></div></div>";
  }
  root.innerHTML = "<div class='modal-overlay'>" + body + "</div>";
  var send = function (value, save) {
    api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/input", {method: "POST",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({input_id: req.input_id, value: value, save: !!save})}).then(function () {
      root.innerHTML = "";
    }).catch(syncErr);
  };
  if (req.kind === "hostkey") {
    document.getElementById("m-once").addEventListener("click", function () { send("once", false); });
    document.getElementById("m-persist").addEventListener("click", function () { send("persist", false); });
    document.getElementById("m-reject").addEventListener("click", function () { send("reject", false); });
  } else {
    document.getElementById("m-ok").addEventListener("click", function () {
      send(document.getElementById("m-value").value, document.getElementById("m-save").checked);
    });
  }
}

function syncNotify(title, body) {
  notifyUser(title, body);
}

function planQuery() {
  return "?pending_only=" + (SY.pendingOnly ? "1" : "0") + "&q=" + encodeURIComponent(SY.filter) +
    "&page=" + SY.page + "&per_page=" + SY.perPage;
}

function loadPlanQuiet() {
  if (!SY.job) return;
  loadPlan(true);
}

function loadPlan(quiet) {
  if (!SY.job) return;
  api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/plan" + planQuery()).then(function (body) {
    SY.rows = body.items || [];
    SY.total = body.total || 0;
    if (SY.sel >= SY.rows.length) SY.sel = Math.max(0, SY.rows.length - 1);
    renderPlan();
  }).catch(function (e) { if (!quiet) syncErr(e); });
}

function renderPlan() {
  var tb = document.getElementById("plan-rows");
  if (!tb) return;
  tb.innerHTML = SY.rows.map(function (r, i) {
    var opts = ["upload", "download", "skip", "delete-local", "delete-remote"].map(function (a) {
      return "<option value='" + a + "'" + (r.action === a ? " selected" : "") + ">" + a + "</option>";
    }).join("");
    return "<tr data-i='" + i + "' class='" + (i === SY.sel ? "selected" : "") + "'>" +
      "<td><select data-key='" + esc(r.key) + "'>" + opts + "</select></td>" +
      "<td>" + esc(r.key) + " <button type='button' data-edit='" + esc(r.key) + "' title='edit local file (text files up to 1 MiB)'>&#9998;</button></td>" +
      "<td class='muted'>" + esc(r.diff_summary || "") + "</td></tr>";
  }).join("") || "<tr><td colspan='3' class='muted'>no rows</td></tr>";
  tb.querySelectorAll("tr[data-i]").forEach(function (tr) {
    tr.addEventListener("click", function () { SY.sel = parseInt(tr.getAttribute("data-i"), 10); renderPlan(); loadDiff(false); });
  });
  tb.querySelectorAll("select[data-key]").forEach(function (sel) {
    sel.addEventListener("change", function () { syncSetAction(sel.getAttribute("data-key"), sel.value); });
  });
  tb.querySelectorAll("button[data-edit]").forEach(function (b) {
    b.addEventListener("click", function (ev) {
      ev.stopPropagation();
      openLocalEditor(SY.project, b.getAttribute("data-edit"), "#/sync");
    });
  });
  var pages = Math.max(1, Math.ceil(SY.total / SY.perPage));
  document.getElementById("sync-pager").innerHTML = "page " + SY.page + " of " + pages + " (" + SY.total + " rows) " +
    "<button id='pg-prev' type='button'>prev</button><button id='pg-next' type='button'>next</button>";
  document.getElementById("pg-prev").addEventListener("click", function () {
    if (SY.page > 1) { SY.page--; SY.sel = 0; loadPlan(); }
  });
  document.getElementById("pg-next").addEventListener("click", function () {
    if (SY.page < pages) { SY.page++; SY.sel = 0; loadPlan(); }
  });
  if (SY.rows.length) loadDiff(false);
  else document.getElementById("sync-diff").innerHTML = "";
}

function syncSetAction(key, action) {
  api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/plan", {method: "PATCH",
    headers: {"Content-Type": "application/json"}, body: JSON.stringify({key: key, action: action})}).then(function (body) {
    SY.rows.forEach(function (r) { if (r.key === key && body.item) r.action = body.item.action; });
    renderPlan();
  }).catch(syncErr);
}

function syncSkipAll() {
  if (!SY.job) return;
  api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/plan/skip-all", {method: "POST"}).then(function () {
    loadPlan();
  }).catch(syncErr);
}

function syncIgnore(key) {
  api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/plan/ignore", {method: "POST",
    headers: {"Content-Type": "application/json"}, body: JSON.stringify({key: key})}).then(function () {
    loadPlan(); loadTree();
  }).catch(syncErr);
}

function cycleAction(a) {
  if (a === "upload") return "download";
  if (a === "download") return "delete-remote";
  if (a === "delete-remote") return "skip";
  return "upload";
}

document.addEventListener("keydown", function (ev) {
  var tbl = document.getElementById("plan-rows");
  if (!tbl || (location.hash || "#/") !== "#/sync" && location.hash.indexOf("#/sync") !== 0) return;
  var t = ev.target;
  if (t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT")) return;
  if (!SY.rows.length) return;
  var row = SY.rows[SY.sel];
  var handled = true;
  switch (ev.key) {
    case "j": SY.sel = Math.min(SY.rows.length - 1, SY.sel + 1); renderPlan(); break;
    case "k": SY.sel = Math.max(0, SY.sel - 1); renderPlan(); break;
    case "u": syncSetAction(row.key, "upload"); break;
    case "d": syncSetAction(row.key, "download"); break;
    case "x":
      syncSetAction(row.key, row.action === "delete-remote" ? "delete-local" : "delete-remote");
      break;
    case "s": syncSetAction(row.key, "skip"); break;
    case " ": syncSetAction(row.key, cycleAction(row.action)); break;
    case "f": { var f = document.getElementById("sync-filter"); if (f) f.focus(); break; }
    case "i": syncIgnore(row.key); break;
    case "Enter": syncSummary(); { var b = document.getElementById("sync-sumbox"); if (b) b.scrollIntoView(); } break;
    default: handled = false;
  }
  if (handled) ev.preventDefault();
});

function loadDiff(force) {
  var box = document.getElementById("sync-diff");
  if (!box || !SY.job || !SY.rows.length) return;
  var row = SY.rows[SY.sel];
  if (!row) return;
  var url = "/api/jobs/" + encodeURIComponent(SY.job.id) + "/plan/" + encodeURIComponent(row.key) + "/diff";
  if (force) url += "?force=1";
  api(url).then(function (body) {
    SY.diffKey = row.key;
    SY.diff = body;
    renderDiff();
  }).catch(syncErr);
}

function renderDiff() {
  var box = document.getElementById("sync-diff");
  if (!box || !SY.diff) return;
  var d = SY.diff;
  var html = "<h4>diff: " + esc(SY.diffKey || "") + "</h4>";
  html += "<div class='muted'>" + esc(d.summary || "") + "</div>";
  if (d.too_large) {
    html += "<p>diff too large to show. <button id='diff-force' type='button'>load full diff</button></p>";
  }
  (d.sections || []).forEach(function (s) {
    html += "<div class='diff-sec'><div>section " + s.index + " (local " + s.local_start_line + "+" + s.local_line_count +
      " / remote " + s.remote_start_line + "+" + s.remote_line_count + ") " +
      "<button type='button' data-pull='" + s.index + "'>pull section</button></div>";
    (s.remote_lines || []).forEach(function (l) { html += "<div class='rm'>- " + esc(l) + "</div>"; });
    (s.local_lines || []).forEach(function (l) { html += "<div class='add'>+ " + esc(l) + "</div>"; });
    html += "</div>";
  });
  box.innerHTML = html;
  var fb = document.getElementById("diff-force");
  if (fb) fb.addEventListener("click", function () { loadDiff(true); });
  box.querySelectorAll("button[data-pull]").forEach(function (b) {
    b.addEventListener("click", function () {
      api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/plan/" + encodeURIComponent(SY.diffKey) + "/pull",
        {method: "POST", headers: {"Content-Type": "application/json"},
          body: JSON.stringify({section: parseInt(b.getAttribute("data-pull"), 10)})}).then(function (body) {
        syncLog("[pull] " + body.summary);
        loadDiff(true); loadPlan();
      }).catch(syncErr);
    });
  });
}

function syncSummaryQuiet() {
  if (!SY.job) return;
  api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/summary").then(function (body) {
    SY.summary = body;
  }).catch(function () {});
}

function syncSummary() {
  if (!SY.job) return;
  api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/summary").then(function (body) {
    SY.summary = body;
    renderSummary();
  }).catch(syncErr);
}

function renderSummary() {
  var box = document.getElementById("sync-sumbox");
  if (!box || !SY.summary) return;
  var s = SY.summary;
  var counts = Object.keys(s.counts || {}).map(function (k) { return k + "=" + s.counts[k]; }).join(" ");
  var html = "<h4>summary</h4><div>" + esc(counts) + " · " + (s.bytes || 0) + " bytes</div>";
  if ((s.deletes || []).length) {
    html += "<div class='error'>deletes: " + s.deletes.map(esc).join(", ") + "</div>";
  } else {
    html += "<div class='muted'>no deletes</div>";
  }
  if ((s.failed || []).length) {
    html += "<div class='error'>failed: " + s.failed.map(function (f) { return esc(f.key) + " (" + esc(f.error) + ")"; }).join(", ") + "</div>" +
      "<div><button id='sync-retry' type='button'>retry failed</button></div>";
  }
  if (SY.stale && SY.stale.length) {
    html += "<div class='error'>stale: " + SY.stale.map(function (x) { return esc(x.key) + " (" + esc(x.reason) + ")"; }).join(", ") + "</div>" +
      "<div><label><input id='sync-force' type='checkbox'> execute anyway (force)</label></div>";
  }
  html += "<div class='row plan-actions'><button id='sync-exec' type='button'>execute</button>" +
    "<button id='sync-rescan' type='button'>rescan</button></div><div id='sync-exec-err' class='error'></div>";
  box.innerHTML = html;
  var rb = document.getElementById("sync-retry");
  if (rb) rb.addEventListener("click", syncRetry);
  document.getElementById("sync-exec").addEventListener("click", syncExecute);
  document.getElementById("sync-rescan").addEventListener("click", syncStartScan);
}

function syncExecute() {
  if (!SY.job) return;
  var force = document.getElementById("sync-force");
  var url = "/api/jobs/" + encodeURIComponent(SY.job.id) + "/execute" + (force && force.checked ? "?force=1" : "");
  api(url, {method: "POST"}).then(function (job) {
    SY.job = job; SY.stale = null;
    connectSyncStream(job.id);
    syncStatus("executing");
  }).catch(function (e) {
    // A stale plan arrives as 409 with the rows; surface rescan-or-force inline.
    if (e.message && e.message.indexOf("stale") >= 0) {
      api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/summary").then(function () {
        SY.stale = [{key: "(see job log)", reason: e.message}];
        renderSummaryStale(e.message);
      });
      return;
    }
    var el = document.getElementById("sync-exec-err");
    if (el) el.textContent = e.message; else syncErr(e);
  });
}

function renderSummaryStale(msg) {
  var box = document.getElementById("sync-sumbox");
  if (!box) return;
  box.innerHTML = "<h4>summary</h4><div class='error'>" + esc(msg) + "</div>" +
    "<div class='row plan-actions'><button id='sync-exec2' type='button'>execute with force</button>" +
    "<button id='sync-rescan2' type='button'>rescan</button></div>";
  document.getElementById("sync-exec2").addEventListener("click", function () {
    api("/api/jobs/" + encodeURIComponent(SY.job.id) + "/execute?force=1", {method: "POST"}).then(function (job) {
      SY.job = job; SY.stale = null; connectSyncStream(job.id); syncStatus("executing");
    }).catch(syncErr);
  });
  document.getElementById("sync-rescan2").addEventListener("click", syncStartScan);
}

function syncRetry() {
  if (!SY.job) return;
  api("/api/jobs", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify({kind: "sync-retry", from_job: SY.job.id})}).then(function (job) {
    SY.job = job; SY.lastSeq = 0;
    connectSyncStream(job.id);
    syncStatus("retry running");
  }).catch(syncErr);
}

/* ---- Phase 3: download page ----
 * Remote tree with mapping labels and whole-server navigation, mark
 * checkboxes, a local destination picker when unmapped marks exist,
 * then a download-scan whose plan/review/execute reuses the shared
 * sync surface (handoff below). */
var DL = {projects: [], project: "", path: "", entries: [], filter: "",
  marks: {}, destPath: "", destEntries: [], destBase: ""};

function handToReview(job, project) {
  SY.job = job; SY.project = project; SY.lastSeq = 0; SY.page = 1;
  SY.filter = ""; SY.stale = null; SY.marks = {}; SY.path = "";
  location.hash = "#/sync";
}

function dlErr(e) {
  var el = document.getElementById("dl-err");
  if (el) el.textContent = e.message;
}

function renderDownload() {
  syncStop(); stopStream();
  app.innerHTML = "<h2>download</h2><div id='dl-err' class='error'></div>" +
    "<div class='panel'><h3>project + remote source</h3>" +
    "<div class='plan-actions'><select id='dl-project'></select>" +
    "<input id='dl-filter' type='text' placeholder='filter names' value='" + esc(DL.filter) + "'></div>" +
    "<div class='crumb' id='dl-crumb'></div><ul class='tree' id='dl-tree'></ul></div>" +
    "<div class='panel' id='dl-dest-panel' hidden><h3>local destination (unmapped marks)</h3>" +
    "<div class='crumb' id='dl-dest-crumb'></div><ul class='tree' id='dl-dest-tree'></ul>" +
    "<div class='plan-actions'><button id='dl-dest-use' type='button'>use this folder</button>" +
    "<span id='dl-dest-cur' class='muted'></span></div></div>" +
    "<div class='panel'><h3>start</h3><div class='plan-actions'>" +
    "<button id='dl-start' type='button'>start download scan</button>" +
    "<span id='dl-status' class='muted'></span></div>" +
    "<div class='muted'>review, diff, summary and execute continue on the shared sync page.</div></div>";
  document.getElementById("dl-filter").addEventListener("change", function (ev) {
    DL.filter = ev.target.value; dlRenderTree();
  });
  document.getElementById("dl-dest-use").addEventListener("click", function () {
    DL.destBase = DL.destPath; dlRenderDest();
  });
  document.getElementById("dl-start").addEventListener("click", dlStart);
  api("/api/projects").then(function (body) {
    DL.projects = body.items || [];
    var sel = document.getElementById("dl-project");
    sel.innerHTML = DL.projects.map(function (p) {
      return "<option value='" + esc(p.id) + "'>" + esc(p.name) + "</option>";
    }).join("");
    if (!DL.project && DL.projects.length) DL.project = DL.projects[0].id;
    sel.value = DL.project;
    sel.addEventListener("change", function () {
      DL.project = sel.value; DL.path = ""; DL.marks = {};
      DL.destPath = ""; DL.destBase = ""; dlLoadTree();
    });
    dlLoadTree();
  }).catch(dlErr);
}

function dlCrumb() {
  var el = document.getElementById("dl-crumb");
  if (!el) return;
  var html = "<a href='#' data-p='__roots__'>roots</a>";
  if (DL.path !== "") {
    html += " / <a href='#' data-p='/'>/</a>";
    var acc = "";
    DL.path.split("/").forEach(function (part) {
      if (!part) return;
      acc += "/" + part;
      html += " / <a href='#' data-p='" + esc(acc) + "'>" + esc(part) + "</a>";
    });
  }
  el.innerHTML = html;
  el.querySelectorAll("a").forEach(function (a) {
    a.addEventListener("click", function (ev) {
      ev.preventDefault();
      var p = a.getAttribute("data-p");
      DL.path = (p === "__roots__") ? "" : p;
      dlLoadTree();
    });
  });
}

function dlLoadTree() {
  if (!DL.project) return;
  api("/api/projects/" + encodeURIComponent(DL.project) + "/remote-tree?path=" + encodeURIComponent(DL.path)).then(function (body) {
    DL.entries = body.entries || [];
    DL.path = body.path || "";
    dlCrumb();
    dlRenderTree();
    dlRefreshDest();
  }).catch(dlErr);
}

function dlVisible() {
  var f = DL.filter.toLowerCase();
  if (!f) return DL.entries;
  return DL.entries.filter(function (e) {
    return (e.name || "").toLowerCase().indexOf(f) >= 0;
  });
}

function dlRenderTree() {
  var ul = document.getElementById("dl-tree");
  if (!ul) return;
  dlCrumb();
  ul.innerHTML = dlVisible().map(function (e) {
    var checked = DL.marks[e.abs] !== undefined ? " checked" : "";
    var name = e.is_dir
      ? "<a href='#' data-d='" + esc(e.abs) + "'>" + esc(e.name) + "/</a>"
      : "<span class='rel'>" + esc(e.name) + "</span>";
    var edit = e.is_dir ? "" : " <button type='button' data-editabs='" + esc(e.abs) +
      "' title='edit remote file (text files up to 1 MiB)'>&#9998;</button>";
    var map = (e.mapped_local != null) ? " <span class='map'>" + esc(e.mapped_local) + "</span>" : " <span class='muted'>(unmapped)</span>";
    return "<li><input type='checkbox' data-abs='" + esc(e.abs) + "'" + checked + ">" + name + edit + map + "</li>";
  }).join("") || "<li class='muted'>empty</li>";
  ul.querySelectorAll("input[type=checkbox]").forEach(function (cb) {
    cb.addEventListener("change", function () {
      var abs = cb.getAttribute("data-abs");
      if (cb.checked) {
        var found = null;
        DL.entries.forEach(function (e) { if (e.abs === abs) found = e; });
        DL.marks[abs] = found ? (found.mapped_local != null ? found.mapped_local : null) : null;
      } else delete DL.marks[abs];
      dlRefreshDest();
    });
  });
  ul.querySelectorAll("a[data-d]").forEach(function (a) {
    a.addEventListener("click", function (ev) { ev.preventDefault(); DL.path = a.getAttribute("data-d"); dlLoadTree(); });
  });
  ul.querySelectorAll("button[data-editabs]").forEach(function (b) {
    b.addEventListener("click", function () { openRemoteEditor(DL.project, b.getAttribute("data-editabs"), "#/download"); });
  });
}

function dlUnmapped() {
  return Object.keys(DL.marks).filter(function (abs) { return DL.marks[abs] == null; });
}

function dlRefreshDest() {
  var panel = document.getElementById("dl-dest-panel");
  if (!panel) return;
  if (!dlUnmapped().length) { panel.hidden = true; return; }
  panel.hidden = false;
  if (!DL.destPath) dlLoadDest("");
  else dlRenderDest();
}

function dlLoadDest(dir) {
  api("/api/local-fs-tree?path=" + encodeURIComponent(dir)).then(function (body) {
    DL.destPath = body.path || "";
    if (!DL.destBase) DL.destBase = DL.destPath;
    DL.destEntries = body.entries || [];
    dlRenderDest();
  }).catch(dlErr);
}

function dlRenderDest() {
  var ul = document.getElementById("dl-dest-tree");
  var cur = document.getElementById("dl-dest-cur");
  var crumb = document.getElementById("dl-dest-crumb");
  if (!ul || !cur) return;
  var up = DL.destPath.split("/").slice(0, -1).join("/") || "/";
  crumb.innerHTML = "<a href='#' id='dl-dest-up'>up: " + esc(up) + "</a>";
  document.getElementById("dl-dest-up").addEventListener("click", function (ev) {
    ev.preventDefault(); dlLoadDest(up);
  });
  ul.innerHTML = "<li class='muted'>" + esc(DL.destPath) + "/</li>" + DL.destEntries.map(function (e) {
    if (!e.is_dir) return "<li><span class='rel'>" + esc(e.name) + "</span></li>";
    return "<li><a href='#' data-d='" + esc(e.abs) + "'>" + esc(e.name) + "/</a></li>";
  }).join("");
  ul.querySelectorAll("a[data-d]").forEach(function (a) {
    a.addEventListener("click", function (ev) { ev.preventDefault(); dlLoadDest(a.getAttribute("data-d")); });
  });
  cur.textContent = "destination: " + (DL.destBase || DL.destPath);
}

function dlStart() {
  var marked = Object.keys(DL.marks);
  if (!DL.project || !marked.length) { dlErr(new Error("mark at least one remote path first")); return; }
  var unmapped = dlUnmapped();
  if (unmapped.length && !DL.destBase) { dlErr(new Error("pick a local destination for the unmapped marks")); return; }
  var payload = {kind: "download-scan", project_id: DL.project, remote_paths: marked};
  if (unmapped.length) payload.dest_base = DL.destBase;
  document.getElementById("dl-status").textContent = "starting…";
  api("/api/jobs", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify(payload)}).then(function (job) {
    DL.marks = {};
    handToReview(job, DL.project);
  }).catch(dlErr);
}

/* ---- Phase 3: upload page ----
 * Local tree with mapping remote-target labels, excluded dimming and
 * the skip-excluded toggle, mark checkboxes, a remote destination
 * picker when unmapped marks exist, then an upload-scan handed to the
 * shared sync review surface. */
var UL = {projects: [], project: "", path: "", entries: [], filter: "",
  marks: {}, skip: false, destPath: "/", destEntries: [], remoteBase: ""};

function ulErr(e) {
  var el = document.getElementById("ul-err");
  if (el) el.textContent = e.message;
}

function renderUpload() {
  syncStop(); stopStream();
  app.innerHTML = "<h2>upload</h2><div id='ul-err' class='error'></div>" +
    "<div class='panel'><h3>project + local source</h3>" +
    "<div class='plan-actions'><select id='ul-project'></select>" +
    "<input id='ul-filter' type='text' placeholder='filter names' value='" + esc(UL.filter) + "'>" +
    "<label><input id='ul-skip' type='checkbox'" + (UL.skip ? " checked" : "") + "> skip excluded</label></div>" +
    "<div class='crumb' id='ul-crumb'></div><ul class='tree' id='ul-tree'></ul></div>" +
    "<div class='panel' id='ul-dest-panel' hidden><h3>remote destination (unmapped marks)</h3>" +
    "<div class='crumb' id='ul-dest-crumb'></div><ul class='tree' id='ul-dest-tree'></ul>" +
    "<div class='plan-actions'><button id='ul-dest-use' type='button'>use this folder</button>" +
    "<span id='ul-dest-cur' class='muted'></span></div></div>" +
    "<div class='panel'><h3>start</h3><div class='plan-actions'>" +
    "<button id='ul-start' type='button'>start upload scan</button>" +
    "<span id='ul-status' class='muted'></span></div>" +
    "<div class='muted'>review, diff, summary and execute continue on the shared sync page.</div></div>";
  document.getElementById("ul-filter").addEventListener("change", function (ev) {
    UL.filter = ev.target.value; ulRenderTree();
  });
  document.getElementById("ul-skip").addEventListener("change", function (ev) {
    UL.skip = ev.target.checked; ulLoadTree();
  });
  document.getElementById("ul-dest-use").addEventListener("click", function () {
    UL.remoteBase = UL.destPath; ulRenderDest();
  });
  document.getElementById("ul-start").addEventListener("click", ulStart);
  api("/api/projects").then(function (body) {
    UL.projects = body.items || [];
    var sel = document.getElementById("ul-project");
    sel.innerHTML = UL.projects.map(function (p) {
      return "<option value='" + esc(p.id) + "'>" + esc(p.name) + "</option>";
    }).join("");
    if (!UL.project && UL.projects.length) UL.project = UL.projects[0].id;
    sel.value = UL.project;
    sel.addEventListener("change", function () {
      UL.project = sel.value; UL.path = ""; UL.marks = {};
      UL.destPath = "/"; UL.remoteBase = ""; ulLoadTree();
    });
    ulLoadTree();
  }).catch(ulErr);
}

function ulCrumb() {
  var el = document.getElementById("ul-crumb");
  if (!el) return;
  var html = "<a href='#' data-p=''>root</a>";
  var acc = "";
  (UL.path ? UL.path.split("/") : []).forEach(function (part) {
    acc = acc ? acc + "/" + part : part;
    html += " / <a href='#' data-p='" + esc(acc) + "'>" + esc(part) + "</a>";
  });
  el.innerHTML = html;
  el.querySelectorAll("a").forEach(function (a) {
    a.addEventListener("click", function (ev) { ev.preventDefault(); UL.path = a.getAttribute("data-p"); ulLoadTree(); });
  });
}

function ulLoadTree() {
  if (!UL.project) return;
  var q = "?path=" + encodeURIComponent(UL.path) + (UL.skip ? "&skip_excluded=1" : "");
  api("/api/projects/" + encodeURIComponent(UL.project) + "/local-tree" + q).then(function (body) {
    UL.entries = body.entries || [];
    UL.path = body.path || "";
    ulCrumb();
    ulRenderTree();
    ulRefreshDest();
  }).catch(ulErr);
}

function ulRenderTree() {
  var ul = document.getElementById("ul-tree");
  if (!ul) return;
  ulCrumb();
  var f = UL.filter.toLowerCase();
  ul.innerHTML = UL.entries.filter(function (e) {
    return !f || (e.name || "").toLowerCase().indexOf(f) >= 0;
  }).map(function (e) {
    var checked = UL.marks[e.rel] !== undefined ? " checked" : "";
    var name = e.is_dir
      ? "<a href='#' data-d='" + esc(e.rel) + "'>" + esc(e.name) + "/</a>"
      : "<span class='rel'>" + esc(e.name) + "</span>";
    var edit = e.is_dir ? "" : " <button type='button' data-editrel='" + esc(e.rel) +
      "' title='edit local file (text files up to 1 MiB)'>&#9998;</button>";
    var map = (e.mapped_remote != null) ? " <span class='map'>" + esc(e.mapped_remote) + "</span>" : " <span class='muted'>(unmapped)</span>";
    var dim = e.excluded ? " <span class='muted'>(excluded)</span>" : "";
    return "<li class='" + (e.excluded ? "excluded" : "") + "'><input type='checkbox' data-rel='" + esc(e.rel) + "'" + checked + ">" +
      name + edit + map + dim + "</li>";
  }).join("") || "<li class='muted'>empty</li>";
  ul.querySelectorAll("input[type=checkbox]").forEach(function (cb) {
    cb.addEventListener("change", function () {
      var rel = cb.getAttribute("data-rel");
      if (cb.checked) {
        var found = null;
        UL.entries.forEach(function (e) { if (e.rel === rel) found = e; });
        UL.marks[rel] = found ? (found.mapped_remote != null ? found.mapped_remote : null) : null;
      } else delete UL.marks[rel];
      ulRefreshDest();
    });
  });
  ul.querySelectorAll("a[data-d]").forEach(function (a) {
    a.addEventListener("click", function (ev) { ev.preventDefault(); UL.path = a.getAttribute("data-d"); ulLoadTree(); });
  });
  ul.querySelectorAll("button[data-editrel]").forEach(function (b) {
    b.addEventListener("click", function () { openLocalEditor(UL.project, b.getAttribute("data-editrel"), "#/upload"); });
  });
}

function ulUnmapped() {
  return Object.keys(UL.marks).filter(function (rel) { return UL.marks[rel] == null; });
}

function ulRefreshDest() {
  var panel = document.getElementById("ul-dest-panel");
  if (!panel) return;
  if (!ulUnmapped().length) { panel.hidden = true; return; }
  panel.hidden = false;
  ulLoadDest(UL.destPath || "/");
}

function ulLoadDest(dir) {
  if (!UL.project) return;
  api("/api/projects/" + encodeURIComponent(UL.project) + "/remote-dest-tree?path=" + encodeURIComponent(dir)).then(function (body) {
    UL.destPath = body.path || "/";
    if (!UL.remoteBase) UL.remoteBase = UL.destPath;
    UL.destEntries = body.entries || [];
    ulRenderDest();
  }).catch(ulErr);
}

function ulRenderDest() {
  var ul = document.getElementById("ul-dest-tree");
  var cur = document.getElementById("ul-dest-cur");
  var crumb = document.getElementById("ul-dest-crumb");
  if (!ul || !cur) return;
  var up = UL.destPath === "/" ? "/" : UL.destPath.split("/").slice(0, -1).join("/") || "/";
  crumb.innerHTML = "<a href='#' id='ul-dest-up'>up: " + esc(up) + "</a>";
  document.getElementById("ul-dest-up").addEventListener("click", function (ev) {
    ev.preventDefault(); ulLoadDest(up);
  });
  ul.innerHTML = "<li class='muted'>" + esc(UL.destPath) + "</li>" + UL.destEntries.map(function (e) {
    if (!e.is_dir) return "<li><span class='rel'>" + esc(e.name) + "</span></li>";
    return "<li><a href='#' data-d='" + esc(e.abs) + "'>" + esc(e.name) + "/</a></li>";
  }).join("");
  ul.querySelectorAll("a[data-d]").forEach(function (a) {
    a.addEventListener("click", function (ev) { ev.preventDefault(); ulLoadDest(a.getAttribute("data-d")); });
  });
  cur.textContent = "destination: " + (UL.remoteBase || UL.destPath);
}

function ulStart() {
  var marked = Object.keys(UL.marks);
  if (!UL.project || !marked.length) { ulErr(new Error("mark at least one local path first")); return; }
  var unmapped = ulUnmapped();
  if (unmapped.length && !UL.remoteBase) { ulErr(new Error("pick a remote destination for the unmapped marks")); return; }
  var payload = {kind: "upload-scan", project_id: UL.project, local_paths: marked, skip_excluded: UL.skip};
  if (unmapped.length) payload.remote_base = UL.remoteBase;
  document.getElementById("ul-status").textContent = "starting…";
  api("/api/jobs", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify(payload)}).then(function (job) {
    UL.marks = {};
    handToReview(job, UL.project);
  }).catch(ulErr);
}

/* ---- manage page (Phase 4): accounts/projects/tasks + web settings ---- */
var MG = {tab: "accounts", accounts: [], projects: [], tasks: [],
  mtime: {"accounts": "", "projects": "", "tasks": ""},
  edit: null, isNew: false, msg: "", web: null, webMtime: "", webMsg: ""};

function mgErr(e) {
  var el = document.getElementById("mg-err");
  if (el) el.textContent = (e && e.message) || e;
}

function mgPost(path, body) {
  return api(path, {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify(body || {})});
}

function mgPut(path, body) {
  return api(path, {method: "PUT", headers: {"Content-Type": "application/json"},
    body: JSON.stringify(body || {})});
}

function mgDel(path) {
  return api(path, {method: "DELETE"});
}

function renderManage() {
  stopStream();
  app.innerHTML = "<h2>manage</h2><div id='mg-err' class='error'></div>" +
    "<div class='plan-actions'>" +
    "<button id='mg-tab-a' type='button'>accounts</button>" +
    "<button id='mg-tab-p' type='button'>projects</button>" +
    "<button id='mg-tab-t' type='button'>tasks</button>" +
    "<button id='mg-tab-w' type='button'>web settings</button>" +
    "</div><div id='mg-body'></div>";
  document.getElementById("mg-tab-a").addEventListener("click", function () { MG.tab = "accounts"; mgLoad(); });
  document.getElementById("mg-tab-p").addEventListener("click", function () { MG.tab = "projects"; mgLoad(); });
  document.getElementById("mg-tab-t").addEventListener("click", function () { MG.tab = "tasks"; mgLoad(); });
  document.getElementById("mg-tab-w").addEventListener("click", function () { MG.tab = "web"; mgLoad(); });
  mgLoad();
}

function mgLoad() {
  mgErr("");
  var jobs = [];
  jobs.push(api("/api/manage/accounts").then(function (b) {
    MG.accounts = b.items || []; MG.mtime.accounts = b.mtime || "";
  }));
  jobs.push(api("/api/manage/projects").then(function (b) {
    MG.projects = b.items || []; MG.mtime.projects = b.mtime || "";
  }));
  jobs.push(api("/api/manage/tasks").then(function (b) {
    MG.tasks = b.items || []; MG.mtime.tasks = b.mtime || "";
  }));
  jobs.push(api("/api/manage/web-config").then(function (b) {
    MG.web = b.web || {}; MG.web.effective = b.effective || {}; MG.webMtime = b.mtime || "";
  }));
  Promise.all(jobs).then(mgRenderBody).catch(mgErr);
}

function mgRenderBody() {
  var el = document.getElementById("mg-body");
  if (!el) return;
  if (MG.tab === "web") { mgRenderWeb(el); return; }
  var rows = MG[MG.tab] || [];
  var html = "<p class='muted'>" + esc(rows.length) + " " + esc(MG.tab) +
    " <button id='mg-new' type='button'>new</button> <span id='mg-msg' class='muted'>" + esc(MG.msg) + "</span></p>";
  html += "<table class='plan-table'><thead><tr><th>id</th><th>summary</th><th></th></tr></thead><tbody>";
  rows.forEach(function (it, i) {
    html += "<tr><td>" + esc(it.id) + "</td><td>" + esc(mgSummary(MG.tab, it)) + "</td>" +
      "<td><button type='button' data-e='" + i + "'>edit</button> " +
      "<button type='button' data-d='" + i + "'>delete</button></td></tr>";
  });
  html += "</tbody></table><div id='mg-form'></div>";
  el.innerHTML = html;
  document.getElementById("mg-new").addEventListener("click", function () {
    MG.edit = mgTemplate(MG.tab); MG.isNew = true; mgRenderForm();
  });
  el.querySelectorAll("button[data-e]").forEach(function (b) {
    b.addEventListener("click", function () {
      MG.edit = JSON.parse(JSON.stringify(rows[+b.getAttribute("data-e")]));
      MG.isNew = false; mgRenderForm();
    });
  });
  el.querySelectorAll("button[data-d]").forEach(function (b) {
    b.addEventListener("click", function () { mgDelete(rows[+b.getAttribute("data-d")]); });
  });
}

function mgSummary(kind, it) {
  if (kind === "accounts") {
    var refs = (it.referenced_by || []).join(", ");
    return (it.name || "") + " [" + it.protocol + "] " + it.host + ":" + it.port +
      (it.has_password ? " pw" : "") + (it.has_passphrase ? " pp" : "") +
      (refs ? " used by " + refs : "");
  }
  if (kind === "projects") return (it.name || "") + " -> " + (it.account_id || "") + " " + (it.local_root || "");
  var n = (it.steps || []).length;
  return (it.name || "") + " (" + n + " step" + (n === 1 ? "" : "s") + ")";
}

function mgTemplate(kind) {
  if (kind === "accounts") return {id: "", name: "", protocol: "sftp", host: "", port: 0,
    auth: {type: "key", username: "", key_path: ""}};
  if (kind === "projects") return {id: "", name: "", account_id: "", local_root: "",
    remote_root: "", path_mappings: [], default_diff_mode: "text",
    text_diff_options: {}, exclusions: [], git_status: false};
  return {id: "", name: "", on_error: "stop", steps: []};
}

function mgRenderForm() {
  var host = document.getElementById("mg-form");
  if (!host || !MG.edit) return;
  var it = MG.edit, html = "<div class='panel'><h3>" + (MG.isNew ? "new " : "edit ") + esc(MG.tab) + "</h3>";
  if (MG.tab === "accounts") html += mgAccountFields(it);
  else if (MG.tab === "projects") html += mgProjectFields(it);
  else html += mgTaskFields(it);
  html += "<div class='plan-actions'><button id='mg-save' type='button'>save</button>" +
    "<button id='mg-cancel' type='button'>cancel</button> <span id='mg-ferr' class='error'></span></div></div>";
  host.innerHTML = html;
  if (MG.tab === "accounts") mgWireAccount(it);
  else if (MG.tab === "projects") mgWireProject(it);
  else mgWireTask(it);
  document.getElementById("mg-save").addEventListener("click", mgSave);
  document.getElementById("mg-cancel").addEventListener("click", function () { MG.edit = null; mgRenderBody(); });
}

function mgAccountFields(it) {
  var a = it.auth || {};
  return "<label>id <input id='mg-id' value='" + esc(it.id) + "'" + (MG.isNew ? "" : " disabled") + "></label> " +
    "<label>name <input id='mg-name' value='" + esc(it.name) + "'></label><br>" +
    "<label>protocol <select id='mg-proto'>" + ["sftp", "ftp", "ftps"].map(function (p) {
      return "<option" + (it.protocol === p ? " selected" : "") + ">" + p + "</option>";
    }).join("") + "</select></label> " +
    "<label>host <input id='mg-host' value='" + esc(it.host) + "'></label> " +
    "<label>port <input id='mg-port' type='number' value='" + esc(it.port || "") + "' placeholder='default'></label> " +
    "<label>tls <select id='mg-tls'>" + ["", "explicit", "implicit"].map(function (p) {
      return "<option value='" + p + "'" + ((it.tls_mode || "") === p ? " selected" : "") + ">" + (p || "none") + "</option>";
    }).join("") + "</select></label><br>" +
    "<label>auth <select id='mg-autht'>" + ["key", "agent", "password"].map(function (p) {
      return "<option" + (a.type === p ? " selected" : "") + ">" + p + "</option>";
    }).join("") + "</select></label> " +
    "<label>username <input id='mg-user' value='" + esc(a.username) + "'></label><br>" +
    "<label>key path <input id='mg-key' list='mg-dl-key' value='" + esc(a.key_path) + "'></label> " +
    "<label>passphrase prompt <input id='mg-pp' type='checkbox'" + (a.passphrase_prompt ? " checked" : "") + "></label> " +
    "<label>password env <input id='mg-penv' list='mg-dl-env' value='" + esc(a.password_env) + "'></label><br>" +
    "<label>keepalive <input id='mg-ka' type='number' value='" + esc(it.keepalive_interval == null ? "" : it.keepalive_interval) + "' placeholder='default'></label>" +
    "<datalist id='mg-dl-key'></datalist><datalist id='mg-dl-env'></datalist>" +
    "<div class='panel'><h4>secrets " + (it.has_password ? "[password set]" : "") + (it.has_passphrase ? " [passphrase set]" : "") + "</h4>" +
    "<label>password <input id='mg-secpw' type='password' autocomplete='off'></label> " +
    "<label>passphrase <input id='mg-secpp' type='password' autocomplete='off'></label><br>" +
    "<button id='mg-secset' type='button'>set secrets</button> " +
    "<button id='mg-secclear' type='button'>clear secrets</button> " +
    "<button id='mg-revealpw' type='button' title='reveal password'>show pw</button> " +
    "<button id='mg-revealpp' type='button' title='reveal passphrase'>show pp</button> " +
    "<span id='mg-reveal' class='muted'></span></div>" +
    "<div class='panel'><h4>connection test (unsaved values, nothing stored)</h4>" +
    "<button id='mg-test' type='button'>test</button> <span id='mg-testout' class='muted'></span>" +
    "<span id='mg-testextra'></span></div>";
}

function mgWireAccount(it) {
  function complete(inputId, listId, url) {
    var inp = document.getElementById(inputId);
    if (!inp) return;
    inp.addEventListener("input", function () {
      api(url + encodeURIComponent(inp.value)).then(function (b) {
        document.getElementById(listId).innerHTML = (b.items || []).map(function (c) {
          return "<option value='" + esc(c) + "'>";
        }).join("");
      }).catch(function () {});
    });
  }
  complete("mg-key", "mg-dl-key", "/api/manage/complete/local-dirs?prefix=");
  complete("mg-penv", "mg-dl-env", "/api/manage/complete/env?prefix=");
  var setBtn = document.getElementById("mg-secset");
  if (setBtn && !MG.isNew) setBtn.addEventListener("click", mgSecretSet);
  else if (setBtn) setBtn.disabled = true;
  var clrBtn = document.getElementById("mg-secclear");
  if (clrBtn && !MG.isNew) clrBtn.addEventListener("click", mgSecretClear);
  else if (clrBtn) clrBtn.disabled = true;
  [["mg-revealpw", true, false], ["mg-revealpp", false, true]].forEach(function (cfg) {
    var b = document.getElementById(cfg[0]);
    if (b && !MG.isNew) b.addEventListener("click", function () { mgReveal(cfg[1], cfg[2]); });
    else if (b) b.disabled = true;
  });
  var t = document.getElementById("mg-test");
  if (t) t.addEventListener("click", function () { mgTest(null, null); });
}

function mgCollectAccount() {
  var ka = document.getElementById("mg-ka").value;
  return {id: document.getElementById("mg-id").value, name: document.getElementById("mg-name").value,
    protocol: document.getElementById("mg-proto").value, host: document.getElementById("mg-host").value,
    port: +(document.getElementById("mg-port").value || 0),
    tls_mode: document.getElementById("mg-tls").value,
    keepalive_interval: ka === "" ? null : +ka,
    auth: {type: document.getElementById("mg-autht").value,
      username: document.getElementById("mg-user").value,
      key_path: document.getElementById("mg-key").value,
      passphrase_prompt: document.getElementById("mg-pp").checked,
      password_env: document.getElementById("mg-penv").value}};
}

function mgSecretSet() {
  var body = {};
  var pw = document.getElementById("mg-secpw").value, pp = document.getElementById("mg-secpp").value;
  if (pw !== "") body.password = pw;
  if (pp !== "") body.passphrase = pp;
  mgPost("/api/manage/accounts/" + encodeURIComponent(MG.edit.id) + "/secrets", body).then(function (b) {
    MG.edit.has_password = b.has_password; MG.edit.has_passphrase = b.has_passphrase;
    document.getElementById("mg-ferr").textContent = "secrets saved";
  }).catch(mgFormErr);
}

function mgSecretClear() {
  mgPost("/api/manage/accounts/" + encodeURIComponent(MG.edit.id) + "/secrets",
    {password: "", passphrase: ""}).then(function (b) {
    MG.edit.has_password = false; MG.edit.has_passphrase = false;
    document.getElementById("mg-ferr").textContent = "secrets cleared";
  }).catch(mgFormErr);
}

function mgReveal(wantPw, wantPp) {
  mgPost("/api/manage/accounts/" + encodeURIComponent(MG.edit.id) + "/reveal",
    {password: wantPw, passphrase: wantPp}).then(function (b) {
    var out = document.getElementById("mg-reveal");
    var v = wantPw ? b.password : b.passphrase;
    out.textContent = v ? ("revealed: " + v + " (hides in 10s)") : "(no value stored)";
    setTimeout(function () { out.textContent = ""; }, 10000);
  }).catch(mgFormErr);
}

function mgTest(inputId, inputValue) {
  var payload = {account: mgCollectAccount(),
    password: document.getElementById("mg-secpw").value,
    passphrase: document.getElementById("mg-secpp").value};
  if (inputId) { payload.input_id = inputId; payload.input_value = inputValue || ""; }
  api("/api/manage/accounts/test", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify(payload)}).then(function (b) {
    document.getElementById("mg-testout").textContent = b.message || JSON.stringify(b);
    document.getElementById("mg-testextra").innerHTML = "";
  }).catch(function (e) {
    // A 409 carries the needs_input round-trip: ask for the secret once.
    var extra = document.getElementById("mg-testextra");
    document.getElementById("mg-testout").textContent = e.message;
    extra.innerHTML = "";
    mgLastNeedsInput(e.message);
  });
}

function mgLastNeedsInput(msg) {
  // The test endpoint answers 409 with needs_input {input_id, label};
  // api() surfaces only the error string, so re-run to fetch details.
  var payload = {account: mgCollectAccount(),
    password: document.getElementById("mg-secpw").value,
    passphrase: document.getElementById("mg-secpp").value};
  fetch("/api/manage/accounts/test", {method: "POST",
    headers: {"Content-Type": "application/json", "X-CSRF-Token": csrf()},
    body: JSON.stringify(payload)}).then(function (res) {
    return res.json().then(function (body) { return {status: res.status, body: body}; });
  }).then(function (r) {
    var need = r.body && r.body.needs_input;
    if (r.status !== 409 || !need) return;
    var extra = document.getElementById("mg-testextra");
    extra.innerHTML = "<label>" + esc(need.label || "secret") +
      " <input id='mg-testsecret' type='password'></label> " +
      "<button id='mg-testretry' type='button'>retry</button>";
    document.getElementById("mg-testout").textContent = "secret required: " + (need.label || "");
    document.getElementById("mg-testretry").addEventListener("click", function () {
      mgTest(need.input_id, document.getElementById("mg-testsecret").value);
    });
  }).catch(function () {});
}

function mgProjectFields(it) {
  var maps = (it.path_mappings || []).map(function (m) {
    return (m.local_path || ".") + " => " + (m.remote_path || "");
  }).join("\n");
  var accOpts = MG.accounts.map(function (a) {
    return "<option value='" + esc(a.id) + "'" + (it.account_id === a.id ? " selected" : "") + ">" + esc(a.id) + "</option>";
  }).join("");
  return "<label>id <input id='mg-id' value='" + esc(it.id) + "'" + (MG.isNew ? "" : " disabled") + "></label> " +
    "<label>name <input id='mg-name' value='" + esc(it.name) + "'></label><br>" +
    "<label>account <select id='mg-acc'>" + accOpts + "</select></label> " +
    "<label>local root <input id='mg-lroot' list='mg-dl-lroot' value='" + esc(it.local_root) + "'></label> " +
    "<label>default remote <input id='mg-rroot' list='mg-dl-rroot' value='" + esc(it.remote_root || "") + "'></label>" +
    "<datalist id='mg-dl-lroot'></datalist><datalist id='mg-dl-rroot'></datalist><br>" +
    "<label>diff mode <select id='mg-diff'>" + ["text", "binary", "size", "modtime"].map(function (p) {
      return "<option" + (it.default_diff_mode === p ? " selected" : "") + ">" + p + "</option>";
    }).join("") + "</select></label> " +
    "<label><input id='mg-ews' type='checkbox'" + (it.text_diff_options && it.text_diff_options.ignore_whitespace ? " checked" : "") + "> ignore ws</label> " +
    "<label><input id='mg-ebl' type='checkbox'" + (it.text_diff_options && it.text_diff_options.ignore_blank_lines ? " checked" : "") + "> ignore blanks</label> " +
    "<label><input id='mg-esc' type='checkbox'" + (it.text_diff_options && it.text_diff_options.strip_comments ? " checked" : "") + "> strip comments</label> " +
    "<label><input id='mg-git' type='checkbox'" + (it.git_status ? " checked" : "") + "> git status</label><br>" +
    "<label>exclusions (comma/newline separated)<br><textarea id='mg-excl' rows='2' cols='60'>" +
    esc((it.exclusions || []).join(", ")) + "</textarea></label><br>" +
    "<label>path mappings (one `local =&gt; remote` per line; `.` = root)<br><textarea id='mg-maps' rows='4' cols='60'>" +
    esc(maps) + "</textarea></label>";
}

function mgWireProject() {
  var lroot = document.getElementById("mg-lroot");
  if (lroot) lroot.addEventListener("input", function () {
    api("/api/manage/complete/local-dirs?prefix=" + encodeURIComponent(lroot.value)).then(function (b) {
      document.getElementById("mg-dl-lroot").innerHTML = (b.items || []).map(function (c) {
        return "<option value='" + esc(c) + "'>";
      }).join("");
    }).catch(function () {});
  });
  var rroot = document.getElementById("mg-rroot");
  if (rroot) rroot.addEventListener("input", function () {
    var acc = document.getElementById("mg-acc").value;
    api("/api/manage/complete/remote-dirs?account_id=" + encodeURIComponent(acc) +
      "&prefix=" + encodeURIComponent(rroot.value)).then(function (b) {
      document.getElementById("mg-dl-rroot").innerHTML = (b.items || []).map(function (c) {
        return "<option value='" + esc(c) + "'>";
      }).join("");
    }).catch(function () {});
  });
}

function mgCollectProject() {
  var maps = document.getElementById("mg-maps").value.split("\n").map(function (ln) {
    var parts = ln.split("=>");
    if (parts.length !== 2) return null;
    var local = parts[0].trim();
    if (local === ".") local = "";
    return {local_path: local, remote_path: parts[1].trim()};
  }).filter(function (m) { return m && m.remote_path; });
  return {id: document.getElementById("mg-id").value, name: document.getElementById("mg-name").value,
    account_id: document.getElementById("mg-acc").value,
    local_root: document.getElementById("mg-lroot").value,
    remote_root: document.getElementById("mg-rroot").value,
    path_mappings: maps, default_diff_mode: document.getElementById("mg-diff").value,
    text_diff_options: {ignore_whitespace: document.getElementById("mg-ews").checked,
      ignore_blank_lines: document.getElementById("mg-ebl").checked,
      strip_comments: document.getElementById("mg-esc").checked},
    exclusions: document.getElementById("mg-excl").value.split(/[,\n]/).map(function (s) { return s.trim(); }).filter(Boolean),
    git_status: document.getElementById("mg-git").checked};
}

function mgTaskFields(it) {
  return "<label>id <input id='mg-id' value='" + esc(it.id) + "'" + (MG.isNew ? "" : " disabled") + "></label> " +
    "<label>name <input id='mg-name' value='" + esc(it.name) + "'></label> " +
    "<label>on error <select id='mg-onerr'>" + ["stop", "continue"].map(function (p) {
      return "<option" + ((it.on_error || "stop") === p ? " selected" : "") + ">" + p + "</option>";
    }).join("") + "</select></label><br>" +
    "<label>steps (JSON array: {account_id, run} or {account_id, upload, remote})<br>" +
    "<textarea id='mg-steps' rows='8' cols='60'>" + esc(JSON.stringify(it.steps || [], null, 1)) + "</textarea></label>";
}

function mgWireTask() {}

function mgCollectTask() {
  var steps;
  try {
    steps = JSON.parse(document.getElementById("mg-steps").value || "[]");
  } catch (e) {
    throw new Error("steps must be a JSON array: " + e.message);
  }
  return {id: document.getElementById("mg-id").value, name: document.getElementById("mg-name").value,
    on_error: document.getElementById("mg-onerr").value, steps: steps};
}

function mgFormErr(e) {
  var el = document.getElementById("mg-ferr");
  if (el) el.textContent = (e && e.message) || e;
}

function mgSave() {
  mgErr("");
  var kind = MG.tab, rec;
  try {
    if (kind === "accounts") rec = mgCollectAccount();
    else if (kind === "projects") rec = mgCollectProject();
    else rec = mgCollectTask();
  } catch (e) { mgFormErr(e); return; }
  var base = MG.mtime[kind];
  var one = kind === "accounts" ? "account" : kind === "projects" ? "project" : "task";
  var payload = {base_mtime: base};
  payload[one] = rec;
  var done = function (b) {
    MG.msg = "saved; server mtime " + (b.mtime || "");
    MG.edit = null; mgLoad();
  };
  if (MG.isNew) mgPost("/api/manage/" + kind, payload).then(done).catch(mgFormErr);
  else mgPut("/api/manage/" + kind + "/" + encodeURIComponent(rec.id), payload).then(done).catch(mgFormErr);
}

function mgDelete(it) {
  var refs = it.referenced_by || [];
  var msg = "delete " + MG.tab + " " + it.id + "?";
  var force = false;
  if (refs.length) {
    msg = it.id + " is still referenced by " + refs.join(", ") + ". Delete anyway?";
    force = window.confirm(msg + " (OK = force delete)");
    if (!force) return;
  } else if (!window.confirm(msg)) return;
  var kind = MG.tab;
  var url = "/api/manage/" + kind + "/" + encodeURIComponent(it.id) + "?base_mtime=" + encodeURIComponent(MG.mtime[kind]);
  if (force) url += "&force=true";
  mgDel(url).then(function () { MG.msg = "deleted " + it.id; mgLoad(); }).catch(mgErr);
}

function mgRenderWeb(el) {
  var w = MG.web || {}, eff = w.effective || {};
  el.innerHTML = "<div class='panel'><h3>web settings</h3><p class='muted'>" +
    "effective addr " + esc(eff.addr || "") + ", browse timeout " + esc(eff.browse_timeout_secs || "") +
    "s, workers " + esc(eff.workers || "") + ", compare " + esc(eff.compare || "") + "</p>" +
    "<label>addr <input id='mgw-addr' value='" + esc(w.addr || "") + "' placeholder=':8443'></label> " +
    "<label>tls cert <input id='mgw-cert' value='" + esc(w.tls_cert_file || "") + "'></label> " +
    "<label>tls key <input id='mgw-key' value='" + esc(w.tls_key_file || "") + "'></label><br>" +
    "<label>browse timeout <input id='mgw-browse' type='number' value='" + esc(w.browse_timeout_secs || "") + "'></label> " +
    "<label>workers <input id='mgw-workers' type='number' value='" + esc(w.workers || "") + "'></label> " +
    "<label>compare <input id='mgw-compare' type='number' value='" + esc(w.compare || "") + "'></label> " +
    "<label><input id='mgw-plain' type='checkbox'" + (w.allow_plain_http ? " checked" : "") + "> allow plain http</label><br>" +
    "<div class='plan-actions'><button id='mgw-save' type='button'>save</button> " +
    "<span id='mgw-msg' class='muted'>" + esc(MG.webMsg) + "</span></div></div>";
  document.getElementById("mgw-save").addEventListener("click", function () {
    var body = {web: {addr: document.getElementById("mgw-addr").value,
      tls_cert_file: document.getElementById("mgw-cert").value,
      tls_key_file: document.getElementById("mgw-key").value,
      browse_timeout_secs: +(document.getElementById("mgw-browse").value || 0),
      workers: +(document.getElementById("mgw-workers").value || 0),
      compare: +(document.getElementById("mgw-compare").value || 0),
      allow_plain_http: document.getElementById("mgw-plain").checked},
      base_mtime: MG.webMtime};
    mgPut("/api/manage/web-config", body).then(function (b) {
      MG.webMtime = b.mtime || "";
      MG.webMsg = "saved; requires restart before it takes effect (listeners never hot-reload)";
      mgLoad();
    }).catch(function (e) {
      document.getElementById("mgw-msg").textContent = e.message;
    });
  });
}


/* ---- run page (Phase 5): task picker -> confirm -> live output ----
 * The picker lists id, name, step count and accounts involved; launch
 * shows the step + account confirmation (the execute guardrail, always
 * on: no separate summary dialog). Output streams per-step headers plus
 * live chunks with an auto-scroll toggle, a per-step status list, cancel
 * and retry-from-failed buttons, and SSE resume after a tab close. The
 * global job indicator + Notification plumbing is shared. */
var RN = {tasks: [], accounts: {}, task: null, job: null, lastSeq: 0, src: null,
  auto: true, steps: []};

function runStop() {
  if (RN.src) { try { RN.src.close(); } catch (e) {} RN.src = null; }
}

function runErr(e) {
  var el = document.getElementById("run-err");
  if (el) el.textContent = (e && e.message) || e;
}

function runNotify(title, body) {
  notifyUser(title, body);
}

function renderRun() {
  stopStream(); syncStop();
  app.innerHTML = "<h2>run</h2><div id='run-err' class='error'></div>" +
    "<div class='panel'><h3>task</h3><div class='plan-actions'><select id='run-task'></select>" +
    "<button id='run-notify' type='button'>enable notifications</button></div>" +
    "<div id='run-confirm' class='muted'>loading tasks…</div></div>" +
    "<div class='panel'><h3>job</h3><div class='plan-actions'>" +
    "<span id='run-status' class='muted'>no job</span>" +
    "<button id='run-cancel' type='button' hidden>cancel</button>" +
    "<button id='run-retry' type='button' hidden>retry from failed</button>" +
    "<label><input id='run-auto' type='checkbox'" + (RN.auto ? " checked" : "") + "> auto-scroll</label></div>" +
    "<ul class='steps' id='run-steps'></ul>" +
    "<div id='run-log' class='log'></div></div>" +
    "<div id='run-modal-root'></div>";
  document.getElementById("run-notify").addEventListener("click", function () {
    try { if ("Notification" in window && Notification.permission === "default") Notification.requestPermission(); } catch (e) {}
  });
  document.getElementById("run-cancel").addEventListener("click", runCancel);
  document.getElementById("run-retry").addEventListener("click", runRetry);
  document.getElementById("run-auto").addEventListener("change", function (ev) {
    RN.auto = ev.target.checked;
  });
  renderRunSteps();
  Promise.all([api("/api/manage/tasks"), api("/api/accounts")]).then(function (r) {
    RN.tasks = r[0].items || [];
    (r[1].items || []).forEach(function (a) { RN.accounts[a.id] = a.name || a.id; });
    var sel = document.getElementById("run-task");
    if (!sel) return;
    sel.innerHTML = RN.tasks.map(function (t) {
      var accts = runTaskAccounts(t);
      return "<option value='" + esc(t.id) + "'>" + esc(t.id) + " — " + esc(t.name) +
        " (" + (t.steps || []).length + " steps; " + esc(accts.join(", ") || "no accounts") + ")</option>";
    }).join("") || "<option value=''>no tasks configured</option>";
    if (!RN.task && RN.tasks.length) RN.task = RN.tasks[0].id;
    sel.value = RN.task || "";
    sel.addEventListener("change", function () { RN.task = sel.value; renderRunConfirm(); });
    renderRunConfirm();
    if (RN.job) runReattach();
  }).catch(runErr);
}

function runTaskAccounts(t) {
  var seen = {}, out = [];
  (t.steps || []).forEach(function (s) {
    if (!seen[s.account_id]) { seen[s.account_id] = true; out.push(RN.accounts[s.account_id] || s.account_id); }
  });
  return out;
}

function runFindTask(id) {
  for (var i = 0; i < RN.tasks.length; i++) if (RN.tasks[i].id === id) return RN.tasks[i];
  return null;
}

function renderRunConfirm() {
  var box = document.getElementById("run-confirm");
  if (!box) return;
  var t = runFindTask(RN.task);
  if (!t) { box.textContent = "pick a task to launch"; return; }
  box.innerHTML = "<div><strong>" + esc(t.name) + "</strong> (" + (t.steps || []).length +
    " steps, on error: " + esc(t.on_error || "stop") + "; accounts: " +
    esc(runTaskAccounts(t).join(", ") || "none") + ")</div><ol>" +
    (t.steps || []).map(function (s) {
      var what = s.run ? ("$ " + s.run) : ("upload " + (s.upload || "") + " -> " + (s.remote || ""));
      return "<li><span class='muted'>" + esc(s.account_id) + "</span> " + esc(what) + "</li>";
    }).join("") + "</ol>" +
    "<button id='run-launch' type='button'>launch task</button>";
  document.getElementById("run-launch").addEventListener("click", runLaunch);
}

function runLaunch() {
  if (!RN.task) return;
  runErr("");
  api("/api/jobs", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify({kind: "task-run", task_id: RN.task})}).then(function (job) {
    RN.job = job; RN.lastSeq = 0; RN.steps = [];
    renderRunSteps();
    document.getElementById("run-log").textContent = "";
    connectRunStream(job.id);
    runStatus("running");
    toggleRunButtons();
  }).catch(runErr);
}

function runStatus(s) {
  var el = document.getElementById("run-status");
  if (el) el.textContent = s;
}

function toggleRunButtons() {
  var cancel = document.getElementById("run-cancel");
  var retry = document.getElementById("run-retry");
  if (!cancel || !retry || !RN.job) return;
  var st = RN.job.status;
  cancel.hidden = !(st === "running" || st === "needs_input");
  retry.hidden = !(st === "error");
}

function runCancel() {
  if (!RN.job) return;
  api("/api/jobs/" + encodeURIComponent(RN.job.id) + "/cancel", {method: "POST"}).then(function (job) {
    RN.job = job; runStatus("status: " + job.status); toggleRunButtons(); refreshIndicator();
  }).catch(runErr);
}

function runRetry() {
  if (!RN.job) return;
  api("/api/jobs", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify({kind: "task-retry", from_job: RN.job.id})}).then(function (job) {
    RN.job = job; RN.lastSeq = 0; RN.steps = [];
    renderRunSteps();
    document.getElementById("run-log").textContent = "";
    connectRunStream(job.id);
    runStatus("retry running");
    toggleRunButtons();
  }).catch(runErr);
}

function runLogAppend(text) {
  var log = document.getElementById("run-log");
  if (!log) return;
  log.textContent += text;
  if (RN.auto) log.scrollTop = log.scrollHeight;
  // Live per-step status from the runner's result lines (the final
  // steps event / job view is authoritative).
  var m, re = /([✓✗]) step (\d+) (ok|failed)/g, changed = false;
  while ((m = re.exec(text)) !== null) {
    var idx = parseInt(m[2], 10) - 1;
    if (RN.steps[idx]) {
      var want = m[1] === "✓" ? "ok" : "failed";
      if (RN.steps[idx].status !== want) { RN.steps[idx].status = want; changed = true; }
    }
  }
  if (changed) renderRunSteps();
}

function runApplyOutcomes(list) {
  RN.steps = (list || []).map(function (o) {
    return {index: o.index, account: o.account, command: o.command, display: o.display,
      status: o.error ? "failed" : (o.skipped ? "skipped" : "ok"), error: o.error || ""};
  });
  renderRunSteps();
}

function runOnEvent(ev) {
  var msg = {};
  try { msg = JSON.parse(ev.message); } catch (e) { msg = {raw: ev.message}; }
  switch (ev.stage) {
    case "start":
      runStatus("running (" + (msg.steps || 0) + " steps)");
      break;
    case "step":
      RN.steps[msg.index] = {index: msg.index, account: msg.account,
        command: msg.command, display: msg.display, status: "running"};
      renderRunSteps();
      break;
    case "output":
      if (msg.text) runLogAppend(msg.text);
      break;
    case "steps":
      if (msg.steps) runApplyOutcomes(msg.steps);
      break;
    case "input-request":
      runLogAppend("[input] " + (msg.kind || "") + " " + (msg.label || "") + "\n");
      runOpenModal(msg);
      break;
    default:
      runLogAppend("[" + ev.stage + "] " + ev.message + "\n");
  }
}

function connectRunStream(id) {
  runStop();
  var src = new EventSource("/api/jobs/" + encodeURIComponent(id) + "/events?since=" + RN.lastSeq);
  RN.src = src;
  src.addEventListener("job", function (ev) {
    var parsed;
    try { parsed = JSON.parse(ev.data); } catch (e) { return; }
    RN.lastSeq = parsed.seq;
    runOnEvent(parsed);
  });
  src.addEventListener("done", function (ev) {
    try {
      var body = JSON.parse(ev.data);
      api("/api/jobs/" + encodeURIComponent(id)).then(function (job) {
        RN.job = job;
        if (job.steps) runApplyOutcomes(job.steps);
        runStatus("status: " + job.status);
        toggleRunButtons();
        runNotify("task " + job.status, "job " + job.id + ": " + (body.status || ""));
      }).catch(runErr);
    } catch (e) {}
    runStop();
    refreshIndicator();
  });
  src.onerror = function () {
    if (RN.src !== src) return;
    src.close();
    setTimeout(function () { if (RN.job && RN.job.id === id) connectRunStream(id); }, 2000);
  };
}

function runReattach() {
  // Tab closed and reopened (or navigated away and back): replay the
  // history, reopen a pending modal, resume the stream.
  api("/api/jobs/" + encodeURIComponent(RN.job.id)).then(function (job) {
    RN.job = job;
    var log = document.getElementById("run-log");
    RN.lastSeq = 0; RN.steps = [];
    if (log) log.textContent = "";
    (job.events || []).forEach(function (ev) {
      RN.lastSeq = Math.max(RN.lastSeq, ev.seq);
      if (ev.stage === "input-request") return;
      runOnEvent(ev);
    });
    // The stored step outcomes are authoritative only once terminal;
    // mid-run they only carry headers.
    if (job.steps && job.status !== "running" && job.status !== "needs_input") runApplyOutcomes(job.steps);
    var pending = null;
    (job.events || []).forEach(function (ev) { if (ev.stage === "input-request") pending = ev; });
    if (job.status === "needs_input" && pending) {
      try { runOpenModal(JSON.parse(pending.message)); } catch (e) {}
    }
    runStatus(job.status === "running" || job.status === "needs_input" ? job.status : "status: " + job.status);
    toggleRunButtons();
    if (job.status === "running" || job.status === "needs_input") connectRunStream(job.id);
  }).catch(runErr);
}

function runOpenModal(req) {
  var root = document.getElementById("run-modal-root");
  if (!root) return;
  var body = "";
  if (req.kind === "hostkey") {
    var verb = req.result === "changed" ? "CHANGED (possible man-in-the-middle)" : "unknown";
    body = "<div class='modal'><h3>host key " + esc(verb) + "</h3>" +
      "<div>" + esc(req.account || "") + " @ " + esc(req.label || "") + "</div>" +
      "<div class='fingerprint'>SHA256: " + esc(req.fingerprint || "") + "</div>" +
      "<div class='row'><button id='rm-once' type='button'>trust once</button>" +
      "<button id='rm-persist' type='button'>trust + save</button>" +
      "<button id='rm-reject' type='button'>reject</button></div></div>";
  } else {
    body = "<div class='modal'><h3>secret needed</h3><div>" + esc(req.account || "") + ": " + esc(req.label || "") + "</div>" +
      "<input id='rm-value' type='password' autocomplete='off'>" +
      "<label><input id='rm-save' type='checkbox'> save to secrets file</label>" +
      "<div class='row'><button id='rm-ok' type='button'>submit</button></div></div>";
  }
  root.innerHTML = "<div class='modal-overlay'>" + body + "</div>";
  var send = function (value, save) {
    api("/api/jobs/" + encodeURIComponent(RN.job.id) + "/input", {method: "POST",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({input_id: req.input_id, value: value, save: !!save})}).then(function () {
      root.innerHTML = "";
    }).catch(runErr);
  };
  if (req.kind === "hostkey") {
    document.getElementById("rm-once").addEventListener("click", function () { send("once", false); });
    document.getElementById("rm-persist").addEventListener("click", function () { send("persist", false); });
    document.getElementById("rm-reject").addEventListener("click", function () { send("reject", false); });
  } else {
    document.getElementById("rm-ok").addEventListener("click", function () {
      send(document.getElementById("rm-value").value, document.getElementById("rm-save").checked);
    });
  }
}

/* ---- file editor (Phase 6): explicit-save local + remote editing ----
 * Opened from sync plan rows, upload/download trees and remote listings
 * via the pencil action. Text files up to 1 MiB only: oversize/binary
 * files report why editing is disabled instead of opening. One PUT per
 * Save click (never autosaved); a 409 carries the current size/mtime and
 * offers Reload vs Force save. */
var ED = {kind: null, project: "", path: "", content: "",
  baseMtime: "", baseSize: 0, baseHash: "", dirty: false, back: "#/"};

function openLocalEditor(project, path, back) {
  ED.kind = "local"; ED.project = project || ""; ED.path = path;
  ED.back = back || location.hash || "#/";
  location.hash = "#/edit";
}

function openRemoteEditor(project, abs, back) {
  ED.kind = "remote"; ED.project = project || ""; ED.path = abs;
  ED.back = back || location.hash || "#/";
  location.hash = "#/edit";
}

function edFetchUrl() {
  if (ED.kind === "remote") {
    return "/api/projects/" + encodeURIComponent(ED.project) + "/remote-file?path=" + encodeURIComponent(ED.path);
  }
  return "/api/files/local?path=" + encodeURIComponent(ED.path) +
    (ED.project ? "&project_id=" + encodeURIComponent(ED.project) : "");
}

function edToast(msg) {
  var el = document.getElementById("ed-toast");
  if (el) el.textContent = msg || "";
}

/* Disabled reason (binary/oversize): the editor explains instead of
 * opening, and the pencil title already points here. */
function edDisabled(reason) {
  var el = document.getElementById("ed-disabled");
  if (el) el.innerHTML = "<p class='error'>" + esc(reason) + "</p>";
  var w = document.querySelector(".ed-wrap");
  if (w) w.hidden = true;
  var s = document.getElementById("ed-save");
  if (s) s.disabled = true;
}

function edSetDirty(d) {
  ED.dirty = d;
  var el = document.getElementById("ed-dirty");
  if (el) {
    el.textContent = d ? "\u25cf unsaved changes" : "saved";
    el.className = d ? "ed-dirty" : "muted";
  }
}

/* Hand-rolled line numbers: the gutter mirrors the textarea line count
 * and follows its scroll. */
function edGutter() {
  var ta = document.getElementById("ed-text");
  var g = document.getElementById("ed-gutter");
  if (!ta || !g) return;
  var n = ta.value.split("\n").length;
  var html = "";
  for (var i = 1; i <= n; i++) html += "<div>" + i + "</div>";
  g.innerHTML = html;
  edGutterSync();
}

function edGutterSync() {
  var ta = document.getElementById("ed-text");
  var g = document.getElementById("ed-gutter");
  if (ta && g) g.scrollTop = ta.scrollTop;
}

function renderEditor() {
  syncStop(); runStop(); stopStream();
  if (!ED.kind) {
    app.innerHTML = "<h2>edit</h2><p class='muted'>nothing to edit yet — open a file with the &#9998; action.</p>";
    return;
  }
  app.innerHTML = "<h2>edit</h2><div class='muted' id='ed-meta'>loading…</div>" +
    "<div id='ed-toast' class='error' aria-live='polite'></div><div id='ed-disabled'></div>" +
    "<div class='ed-wrap'><div class='ed-gutter' id='ed-gutter' aria-hidden='true'></div>" +
    "<textarea id='ed-text' class='ed-text' spellcheck='false'></textarea></div>" +
    "<div class='plan-actions'><button id='ed-save' type='button'>save</button>" +
    "<button id='ed-reload' type='button'>reload</button>" +
    "<button id='ed-back' type='button'>back</button> <span id='ed-dirty' class='muted'></span></div>" +
    "<div id='ed-conflict'></div>";
  document.getElementById("ed-back").addEventListener("click", function () { location.hash = ED.back || "#/"; });
  document.getElementById("ed-reload").addEventListener("click", renderEditor);
  document.getElementById("ed-save").addEventListener("click", function () { edSave(false); });
  api(edFetchUrl()).then(function (body) {
    ED.baseMtime = body.mtime || "";
    ED.baseSize = body.size || 0;
    ED.baseHash = body.hash || "";
    ED.content = body.content == null ? "" : body.content;
    var meta = document.getElementById("ed-meta");
    if (meta) {
      meta.textContent = body.path + " · " + body.size + " bytes" +
        (body.mtime ? " · " + body.mtime : "") + (ED.kind === "remote" ? " (remote)" : " (local)");
    }
    var ta = document.getElementById("ed-text");
    if (!ta) return;
    ta.value = ED.content;
    edSetDirty(false);
    edGutter();
    ta.addEventListener("input", function () { edSetDirty(ta.value !== ED.content); edGutter(); });
    ta.addEventListener("scroll", edGutterSync);
  }).catch(function (e) {
    var msg = (e && e.message) || "load failed";
    if (/too large|413/.test(msg)) edDisabled("Editing disabled: " + msg + " (text files up to 1 MiB).");
    else if (/binary|415/.test(msg)) edDisabled("Editing disabled: " + msg + ".");
    else edToast(msg);
  });
}

function edSave(force) {
  var ta = document.getElementById("ed-text");
  if (!ta) return;
  edToast("");
  var url, payload;
  if (ED.kind === "remote") {
    url = "/api/projects/" + encodeURIComponent(ED.project) + "/remote-file";
    payload = {path: ED.path, content: ta.value,
      base_hash: ED.baseHash, base_mtime: ED.baseMtime, force: !!force};
  } else {
    url = "/api/files/local";
    payload = {path: ED.path, project_id: ED.project, content: ta.value,
      base_mtime: ED.baseMtime, base_size: ED.baseSize, force: !!force};
  }
  fetch(url, {method: "PUT", headers: {"Content-Type": "application/json", "X-CSRF-Token": csrf()},
    body: JSON.stringify(payload)}).then(function (res) {
    return res.json().then(function (body) { return {status: res.status, body: body}; });
  }).then(function (r) {
    if (r.status === 401) { location.replace("/login"); throw new Error("login required"); }
    if (r.status === 409) { edConflict(r.body); return; }
    if (r.status !== 200) throw new Error((r.body && r.body.error) || ("http " + r.status));
    ED.content = ta.value;
    ED.baseMtime = r.body.mtime || ED.baseMtime;
    if (r.body.size != null) ED.baseSize = r.body.size;
    if (r.body.hash) ED.baseHash = r.body.hash;
    edSetDirty(false);
    var box = document.getElementById("ed-conflict");
    if (box) box.innerHTML = "";
    edToast("saved");
    notifyUser("file saved", ED.path);
  }).catch(function (e) { edToast((e && e.message) || "save failed"); });
}

function edConflict(body) {
  var box = document.getElementById("ed-conflict");
  if (!box) return;
  var detail = (body && (body.size != null || body.mtime))
    ? " (current size " + (body.size != null ? body.size : "?") +
      ", mtime " + (body.mtime || "?") + ")"
    : "";
  box.innerHTML = "<div class='panel'><h3>conflict</h3>" +
    "<div class='error'>changed since you opened it" + esc(detail) + "</div>" +
    "<div class='plan-actions'><button id='ed-c-reload' type='button'>reload</button>" +
    "<button id='ed-c-force' type='button'>force save</button></div></div>";
  document.getElementById("ed-c-reload").addEventListener("click", renderEditor);
  document.getElementById("ed-c-force").addEventListener("click", function () { edSave(true); });
}

/* ---- hash routing ---- */
function route() {
  var h = location.hash || "#/";
  if (h === "#/" || h === "#") { syncStop(); runStop(); renderDashboard(); }
  else if (h === "#/jobs") { syncStop(); runStop(); renderJobs(); }
  else if (h === "#/manage" || h.indexOf("#/manage") === 0) { syncStop(); runStop(); renderManage(); }
  else if (h === "#/edit" || h.indexOf("#/edit") === 0) { runStop(); renderEditor(); }
  else if (h === "#/sync" || h.indexOf("#/sync") === 0) { runStop(); renderSync(); }
  else if (h === "#/download" || h.indexOf("#/download") === 0) { runStop(); renderDownload(); }
  else if (h === "#/upload" || h.indexOf("#/upload") === 0) { runStop(); renderUpload(); }
  else if (h === "#/run" || h.indexOf("#/run") === 0) { renderRun(); }
  else if (h.indexOf("#/job/") === 0) { syncStop(); runStop(); renderJobDetail(decodeURIComponent(h.slice(6))); }
  else { syncStop(); runStop(); renderDashboard(); }
}
window.addEventListener("hashchange", route);
route();
})();
