// The API token is exchanged once for an HttpOnly session cookie. Clear any
// copy an earlier build wrote to storage, and never keep it in JS state.
localStorage.removeItem("mayfly.token");

const state = {
  auth: null,
  name: localStorage.getItem("mayfly.name") || "web",
  config: null,
  sessions: [],
  current: null,
  session: null,
  ws: null,
  reconnectTimer: null,
  draft: null,
  artifact: null,
  // toolCalls maps a call id to the inspector row its call opened, so a
  // result attaches to the call instead of starting a second row.
  toolCalls: new Map(),
  pane: "thread",
  // artifactPath is the workspace file the Artifacts tab shows, so a reload of
  // the list can keep the reader on the same file.
  artifactPath: null,
};

const $ = (id) => document.getElementById(id);

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = text;
  return node;
}

function toast(message) {
  const box = $("toast");
  box.textContent = message;
  box.hidden = false;
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => { box.hidden = true; }, 7000);
}

function errorMessage(data, status) {
  const err = data && data.error;
  if (typeof err === "string" && err) return err;
  if (err && err.message) return err.message;
  return "HTTP " + status;
}

function cookieValue(name) {
  const prefix = name + "=";
  for (const part of document.cookie.split(";")) {
    const value = part.trim();
    if (value.startsWith(prefix)) return decodeURIComponent(value.slice(prefix.length));
  }
  return "";
}

function mutates(method) {
  return method !== "GET" && method !== "HEAD";
}

async function api(path, options = {}) {
  const method = (options.method || "GET").toUpperCase();
  const headers = Object.assign({}, options.headers || {});
  if (mutates(method)) headers["X-Mayfly-CSRF"] = cookieValue("mayfly_csrf");
  if (options.body && typeof options.body !== "string") {
    headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(options.body);
  }
  const res = await fetch(path, Object.assign({}, options, { method, headers, credentials: "same-origin" }));
  if (res.status === 204) return null;
  const text = await res.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch { data = { error: text }; }
  }
  if (!res.ok) {
    if (res.status === 401) requireSignIn();
    throw new Error(errorMessage(data, res.status));
  }
  return data;
}

function setConn(text, live) {
  const node = $("conn");
  node.textContent = text;
  node.className = "conn" + (live ? " live" : "");
}

function openAuth() {
  $("token-input").value = "";
  $("name-input").value = state.name;
  if (!$("auth-dialog").open) $("auth-dialog").showModal();
}

// requireSignIn drops every authenticated view and shows the token form. The
// caller may still be inside a failed request.
function requireSignIn() {
  state.auth = null;
  state.config = null;
  state.sessions = [];
  state.current = null;
  state.session = null;
  state.artifact = null;
  state.toolCalls = new Map();
  closeSocket();
  $("signout").hidden = true;
  $("sessions").textContent = "";
  $("session").hidden = true;
  $("empty").hidden = false;
  $("events").textContent = "";
  $("transcript").textContent = "";
  $("artifact-list").textContent = "";
  $("artifact-preview").textContent = "";
  state.artifactPath = null;
  showPane("thread");
  if (location.hash) history.replaceState(null, "", location.pathname);
  openAuth();
}

// terminalStatus reports whether a session can no longer accept a message.
function terminalStatus(status) {
  return ["completed", "failed", "expired"].includes(status);
}

const panes = ["thread", "transcript", "artifacts"];

// showPane switches between the live thread, the stored transcript, and the
// post-session Artifact Browser.
function showPane(name) {
  state.pane = name;
  for (const pane of panes) {
    const current = pane === name;
    $(pane + "-pane").hidden = !current;
    $(pane === "artifacts" ? "tab-artifacts" : "tab-" + pane).classList.toggle("active", current);
    $(pane === "artifacts" ? "tab-artifacts" : "tab-" + pane).setAttribute("aria-selected", current ? "true" : "false");
  }
}

async function signOut() {
  try {
    await api("/api/v1/auth/session", { method: "DELETE" });
  } catch {
    // A 401 already returned to the token form.
  }
  requireSignIn();
}

async function loadConfig() {
  state.config = await api("/api/v1/config");
  const select = $("create-model");
  select.textContent = "";
  const models = Array.from(new Set(state.config.allowed_models || [state.config.default_model]));
  for (const model of models) {
    const option = el("option", null, model);
    option.value = model;
    if (model === state.config.default_model) option.selected = true;
    select.appendChild(option);
  }
  $("create-ttl").value = formatSeconds(state.config.default_ttl_seconds || 1800);
  fillAgentSelect(state.config.agents || []);
  fillChecks($("create-skills"), state.config.skills || []);
  fillChecks($("create-mcp"), state.config.mcp_servers || []);
}

function fillAgentSelect(agents) {
  const select = $("create-agent");
  select.textContent = "";
  if (!agents.length) {
    const option = el("option", null, "default");
    option.value = "default";
    select.appendChild(option);
    return;
  }
  for (const agent of agents) {
    const option = el("option", null, agent.name + (agent.builtin ? " (built-in)" : ""));
    option.value = agent.name;
    if (agent.default) option.selected = true;
    select.appendChild(option);
  }
}

function fillChecks(container, names) {
  container.textContent = "";
  if (!names.length) {
    container.appendChild(el("span", "hint", "None configured"));
    return;
  }
  for (const name of names) {
    const label = el("label");
    const input = document.createElement("input");
    input.type = "checkbox";
    input.value = name;
    label.appendChild(input);
    label.appendChild(document.createTextNode(name));
    container.appendChild(label);
  }
}

function formatSeconds(seconds) {
  if (seconds % 3600 === 0) return (seconds / 3600) + "h";
  if (seconds % 60 === 0) return (seconds / 60) + "m";
  return seconds + "s";
}

function checkedValues(container) {
  return Array.from(container.querySelectorAll("input:checked")).map((input) => input.value);
}

async function loadSessions() {
  const sessions = [];
  let cursor = "";
  do {
    const query = cursor ? "?cursor=" + encodeURIComponent(cursor) : "";
    const data = await api("/api/v1/sessions" + query);
    sessions.push(...(data.items || []));
    cursor = data.next_cursor || "";
  } while (cursor);
  state.sessions = sessions;
  renderSessions();
  if (state.current) {
    const found = state.sessions.find((s) => s.id === state.current);
    if (found) updateHeader(found);
  }
}

function renderSessions() {
  const box = $("sessions");
  box.textContent = "";
  if (!state.sessions.length) {
    box.appendChild(el("p", "hint", "No sessions yet."));
    return;
  }
  for (const sess of state.sessions) {
    const item = el("div", "session-item" + (sess.id === state.current ? " active" : ""));
    item.appendChild(el("div", "title", sess.title || sess.id));
    const sub = el("div", "sub");
    sub.appendChild(el("span", null, sess.status));
    sub.appendChild(el("span", null, new Date(sess.created_at).toLocaleTimeString()));
    item.appendChild(sub);
    item.addEventListener("click", () => openSession(sess.id));
    box.appendChild(item);
  }
}

function updateHeader(sess) {
  state.session = sess;
  state.artifact = sess.artifact || state.artifact;
  $("session-title").textContent = sess.title || "Session " + sess.id;
  const badge = $("session-status");
  badge.textContent = sess.status;
  badge.className = "badge " + sess.status;
  $("session-id").textContent = sess.id;
  $("session-agent").textContent = sess.agent || "default";
  $("session-harness").textContent = sess.harness || "mayfly";
  $("download").hidden = !state.artifact;
  const terminal = terminalStatus(sess.status);
  $("close").disabled = terminal;
  $("composer").querySelector("textarea").disabled = terminal;
}

async function openSession(id) {
  if (state.current === id && state.ws && state.ws.readyState === WebSocket.OPEN) return;
  state.current = id;
  state.artifact = null;
  $("empty").hidden = true;
  $("session").hidden = false;
  $("events").textContent = "";
  $("transcript").textContent = "";
  $("artifact-list").textContent = "";
  $("artifact-preview").textContent = "";
  state.artifactPath = null;
  state.draft = null;
  state.toolCalls = new Map();
  showPane("thread");
  if (location.hash !== "#/sessions/" + id) {
    history.replaceState(null, "", "#/sessions/" + id);
  }
  renderSessions();
  const sess = state.sessions.find((s) => s.id === id);
  if (sess) updateHeader(sess);
  else {
    const data = await api("/api/v1/sessions/" + encodeURIComponent(id));
    updateHeader(data.session);
  }
  connect(id);
}

function closeSocket() {
  if (state.reconnectTimer) {
    clearTimeout(state.reconnectTimer);
    state.reconnectTimer = null;
  }
  if (state.ws) {
    const ws = state.ws;
    state.ws = null;
    ws.onclose = null;
    ws.close();
  }
}

async function connect(id) {
  closeSocket();
  state.draft = null;
  state.toolCalls = new Map();
  $("events").textContent = "";
  setConn("connecting…", false);
  let ticket;
  try {
    ticket = await api("/api/v1/sessions/" + encodeURIComponent(id) + "/attach-ticket", {
      method: "POST",
      body: { actor: state.name },
    });
  } catch (err) {
    toast(err.message);
    return;
  }
  const ws = new WebSocket(ticket.ws_url);
  state.ws = ws;
  ws.onopen = () => setConn("live", true);
  ws.onmessage = (msg) => {
    let payload;
    try { payload = JSON.parse(msg.data); } catch { return; }
    handlePayload(payload);
  };
  ws.onerror = () => setConn("error", false);
  ws.onclose = () => {
    if (state.ws !== ws) return;
    state.ws = null;
    setConn("disconnected", false);
    const sess = state.session;
    if (!(sess && terminalStatus(sess.status)) && state.current === id) {
      state.reconnectTimer = setTimeout(() => connect(id), 2500);
    }
  };
}

function handlePayload(payload) {
  if (payload.type === "hello") {
    updateHeader(payload.session);
    return;
  }
  if (payload.type === "error") {
    toast(payload.message);
    return;
  }
  if (payload.type !== "event") return;
  const ev = payload.event;
  const events = $("events");
  const stick = events.scrollHeight - events.scrollTop - events.clientHeight < 140;

  switch (ev.type) {
    case "user_message":
      addEvent("user", ev.actor, ev.text);
      break;
    case "assistant_delta": {
      if (!state.draft) {
        state.draft = addEvent("assistant", "agent", "", true);
      }
      state.draft.textNode.textContent += ev.text || "";
      break;
    }
    case "assistant_message": {
      if (state.draft) {
        state.draft.textNode.textContent = ev.text || "";
        state.draft = null;
      } else if (ev.text) {
        addEvent("assistant", "agent", ev.text);
      }
      break;
    }
    case "tool_call":
      addToolCall(ev);
      break;
    case "tool_result":
      addToolResult(ev);
      break;
    case "status": {
      addEvent("status", "status", ev.text || (ev.data && ev.data.status) || "");
      if (ev.data && ev.data.status && state.session) {
        const next = Object.assign({}, state.session, { status: ev.data.status });
        updateHeader(next);
        if (terminalStatus(ev.data.status)) {
          closeSocket();
          loadSessions().catch(() => {});
          if (state.pane === "transcript") loadTranscript();
          if (state.pane === "artifacts") loadArtifacts();
        }
      }
      break;
    }
    case "artifact": {
      addEvent("artifact", "artifact", ev.text || "Artifact exported.", false);
      if (ev.data) {
        state.artifact = ev.data;
        $("download").hidden = false;
      }
      break;
    }
    case "error":
      addEvent("error", ev.actor || "error", ev.text || "error");
      break;
    case "system":
      addEvent("system", "system", ev.text || "");
      break;
    default:
      if (ev.text) addEvent("system", ev.type, ev.text);
  }

  if (stick) events.scrollTop = events.scrollHeight;
}

// addToolCall opens one inspector row. The row holds the arguments now and
// gains the output when the matching result arrives.
function addToolCall(ev) {
  const data = ev.data || {};
  const name = data.tool || "unknown";
  const box = el("div", "event tool");
  box.appendChild(el("div", "who", "tool · " + name));
  if (data.arguments) {
    const details = el("details");
    details.appendChild(el("summary", null, "arguments"));
    details.appendChild(el("pre", "args", prettyJSON(data.arguments)));
    box.appendChild(details);
  }
  const output = el("div", "output pending", "waiting for output…");
  box.appendChild(output);
  $("events").appendChild(box);
  if (data.call_id) state.toolCalls.set(data.call_id, { box, output, name, error: false });
}

// addToolResult attaches output to its call. A result with no matching call,
// as after the retained-events window, keeps its own row rather than vanishing.
function addToolResult(ev) {
  const data = ev.data || {};
  const text = ev.text || "";
  const entry = data.call_id ? state.toolCalls.get(data.call_id) : null;
  if (entry) {
    entry.output.className = "output" + (data.error ? " error" : "");
    entry.output.textContent = text || "(no output)";
    if (data.error) {
      entry.box.classList.add("failed");
    } else {
      entry.box.classList.remove("failed");
    }
    return;
  }
  const box = el("div", "event tool");
  box.appendChild(el("div", "who", "tool result · " + (data.tool || "unknown") + (data.error ? " · error" : "")));
  const details = el("details");
  details.appendChild(el("summary", null, "output"));
  details.appendChild(el("pre", null, text));
  box.appendChild(details);
  $("events").appendChild(box);
}

function addEvent(kind, who, text, returnRefs) {
  const box = el("div", "event " + kind);
  if (who) box.appendChild(el("div", "who", who));
  const body = el("div");
  body.textContent = text || "";
  box.appendChild(body);
  $("events").appendChild(box);
  if (returnRefs) return { box, textNode: body };
  return box;
}

function prettyJSON(value) {
  if (value === undefined || value === null) return "";
  try {
    return JSON.stringify(typeof value === "string" ? JSON.parse(value) : value, null, 2);
  } catch {
    return String(value);
  }
}

async function sendMessage(text) {
  if (!state.ws || state.ws.readyState !== WebSocket.OPEN) {
    toast("Not connected.");
    return;
  }
  text = text.trim();
  if (!text) return;
  state.ws.send(JSON.stringify({ type: "user_message", text }));
}

// loadTranscript reads the stored bundle through the transcript route. It is
// the reading view for a finalized session, and it is the same order the CLI
// `mayfly transcript` prints.
async function loadTranscript() {
  if (!state.current) return;
  const id = state.current;
  const box = $("transcript");
  box.textContent = "";
  box.appendChild(el("p", "empty-note", "Loading transcript…"));
  let data;
  try {
    data = await api("/api/v1/sessions/" + encodeURIComponent(id) + "/transcript");
  } catch (err) {
    if (state.current !== id) return;
    box.textContent = "";
    box.appendChild(el("p", "empty-note", "Transcript is not available yet: " + err.message));
    return;
  }
  if (state.current !== id) return;
  box.textContent = "";
  const head = el("div", "transcript-head");
  const bits = [];
  if (data.session.agent) bits.push("agent " + data.session.agent);
  if (data.session.model) bits.push("model " + data.session.model);
  bits.push("messages " + data.conversation.length);
  head.textContent = bits.join("  ·  ");
  box.appendChild(head);
  if (data.session.system_prompt) {
    const system = el("details", "turn");
    system.appendChild(el("summary", "who", "agent prompt"));
    system.appendChild(el("pre", null, data.session.system_prompt));
    box.appendChild(system);
  }
  if (!data.conversation.length) {
    box.appendChild(el("p", "empty-note", "The model ran no messages."));
    return;
  }
  data.conversation.forEach((m, i) => {
    const turn = el("div", "turn " + (m.role || "unknown"));
    turn.appendChild(el("div", "who", "#" + (i + 1) + " " + (m.role || "unknown") + (m.images ? " · " + m.images + " image(s)" : "")));
    if (m.content) {
      turn.appendChild(el("div", null, m.content));
    }
    for (const call of m.tool_calls || []) {
      const details = el("details");
      details.appendChild(el("summary", null, "call " + (call.name || "unknown")));
      if (call.arguments) details.appendChild(el("pre", null, prettyJSON(call.arguments)));
      turn.appendChild(details);
    }
    box.appendChild(turn);
  });
}

// formatBytes renders a file size for the file list.
function formatBytes(bytes) {
  if (!Number.isFinite(bytes) || bytes < 0) return "";
  if (bytes < 1024) return bytes + " B";
  if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + " KiB";
  return (bytes / (1024 * 1024)).toFixed(1) + " MiB";
}

// preferredFile picks the file the Artifacts tab opens first: the usual
// post-session write-ups, then any Markdown, then any text file. A binary file
// is never auto-selected.
function preferredFile(files) {
  const rank = (name) => {
    const base = name.split("/").pop();
    if (["postmortem.md", "review.md", "investigation.md"].includes(base)) return 0;
    if (base.endsWith(".md")) return 1;
    if (/\.(txt|log|json|jsonl|ya?ml|toml|csv|sh|py|go|js|ts|html|css)$/.test(base)) return 2;
    return 9;
  };
  const ranked = files.slice().sort((a, b) => rank(a.path) - rank(b.path) || a.path.localeCompare(b.path));
  return ranked.length && rank(ranked[0].path) < 9 ? ranked[0].path : null;
}

// loadArtifacts lists the workspace files of the current session and opens the
// best preview. The stale-session guard (`const id = state.current`) stops a
// reply for a session the reader left from painting the new one.
async function loadArtifacts() {
  if (!state.current) return;
  const id = state.current;
  const list = $("artifact-list");
  const preview = $("artifact-preview");
  list.textContent = "";
  list.appendChild(el("p", "empty-note", "Loading files…"));
  let data;
  try {
    data = await api("/api/v1/sessions/" + encodeURIComponent(id) + "/artifact/files");
  } catch (err) {
    if (state.current !== id) return;
    list.textContent = "";
    list.appendChild(el("p", "empty-note", "Files are not available yet: " + err.message));
    preview.textContent = "";
    preview.appendChild(el("p", "empty-note", "The session bundle appears after it ends."));
    return;
  }
  if (state.current !== id) return;
  const files = data.files || [];
  list.textContent = "";
  if (!files.length) {
    list.appendChild(el("p", "empty-note", "The workspace is empty."));
    preview.textContent = "";
    preview.appendChild(el("p", "empty-note", "This session stored no workspace files."));
    return;
  }
  for (const file of files) {
    const row = el("button", "artifact-item", null);
    row.type = "button";
    row.appendChild(el("span", "artifact-name", file.path));
    row.appendChild(el("span", "artifact-size", formatBytes(file.size)));
    if (file.path === state.artifactPath) row.classList.add("active");
    row.addEventListener("click", () => selectArtifact(id, file.path));
    list.appendChild(row);
  }
  const keep = state.artifactPath && files.some((f) => f.path === state.artifactPath);
  const target = keep ? state.artifactPath : preferredFile(files);
  if (target) {
    await selectArtifact(id, target);
  } else if (!state.artifactPath) {
    preview.textContent = "";
    preview.appendChild(el("p", "empty-note", "Select a file to preview it."));
  }
}

// selectArtifact loads one workspace file and renders it as text. Content is
// always assigned with textContent, so a bundle that carries markup cannot run.
async function selectArtifact(id, path) {
  state.artifactPath = path;
  for (const row of $("artifact-list").querySelectorAll(".artifact-item")) {
    row.classList.toggle("active", row.querySelector(".artifact-name").textContent === path);
  }
  const preview = $("artifact-preview");
  preview.textContent = "";
  preview.appendChild(el("p", "empty-note", "Loading " + path + "…"));
  let file;
  try {
    file = await api("/api/v1/sessions/" + encodeURIComponent(id) +
      "/artifact/file?path=" + encodeURIComponent(path));
  } catch (err) {
    if (state.current !== id) return;
    preview.textContent = "";
    preview.appendChild(el("p", "empty-note", "Cannot read " + path + ": " + err.message));
    return;
  }
  if (state.current !== id) return;
  preview.textContent = "";
  const head = el("div", "artifact-head");
  head.appendChild(el("span", "artifact-title", file.path));
  head.appendChild(el("span", "artifact-size", formatBytes(file.size)));
  preview.appendChild(head);
  if (file.binary) {
    preview.appendChild(el("p", "empty-note", "This file is binary, so it is not shown. Use the Artifact button to download the bundle and read it locally."));
    return;
  }
  if (file.truncated) {
    preview.appendChild(el("p", "empty-note", "This preview stops at 2 MiB. Use the Artifact button to download the whole file."));
  }
  preview.appendChild(el("pre", "artifact-text", file.content || ""));
}

async function downloadArtifact() {
  if (!state.current) return;
  const res = await fetch("/api/v1/sessions/" + encodeURIComponent(state.current) + "/artifact", {
    credentials: "same-origin",
  });
  if (!res.ok) {
    toast("Artifact is not available yet.");
    return;
  }
  const blob = await res.blob();
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = "mayfly-" + state.current + ".tar.gz";
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  setTimeout(() => URL.revokeObjectURL(url), 10000);
}

function bindUI() {
  $("settings").addEventListener("click", openAuth);
  $("tab-thread").addEventListener("click", () => showPane("thread"));
  $("tab-transcript").addEventListener("click", () => {
    showPane("transcript");
    loadTranscript();
  });
  $("tab-artifacts").addEventListener("click", () => {
    showPane("artifacts");
    loadArtifacts();
  });
  $("refresh").addEventListener("click", () => { loadSessions().catch((e) => toast(e.message)); });

  $("auth-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const token = $("token-input").value.trim();
    const name = $("name-input").value.trim() || "web";
    state.name = name;
    localStorage.setItem("mayfly.name", name);
    $("token-input").value = "";
    if (!token) {
      if (state.auth) {
        $("auth-dialog").close();
        return;
      }
      toast("Enter an admin token.");
      return;
    }
    const button = $("auth-form").querySelector("button.primary");
    button.disabled = true;
    try {
      state.auth = await api("/api/v1/auth/session", { method: "POST", body: { token } });
      $("signout").hidden = false;
      $("auth-dialog").close();
      await initData();
    } catch (err) {
      toast(err.message);
    } finally {
      button.disabled = false;
    }
  });
  $("auth-cancel").addEventListener("click", () => $("auth-dialog").close());
  $("signout").addEventListener("click", signOut);

  $("new-session").addEventListener("click", () => {
    if (!state.config) {
      loadConfig().then(() => $("create-dialog").showModal()).catch((e) => toast(e.message));
      return;
    }
    $("create-dialog").showModal();
  });
  $("create-cancel").addEventListener("click", () => $("create-dialog").close());

  $("create-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const button = $("create-form").querySelector("button.primary");
    button.disabled = true;
    try {
      const data = await api("/api/v1/sessions", {
        method: "POST",
        body: {
          prompt: $("create-prompt").value,
          title: $("create-title").value,
          ttl: $("create-ttl").value,
          model: $("create-model").value,
          agent: $("create-agent").value,
          skills: checkedValues($("create-skills")),
          mcp_servers: checkedValues($("create-mcp")),
        },
      });
      $("create-dialog").close();
      $("create-prompt").value = "";
      $("create-title").value = "";
      await loadSessions();
      openSession(data.session.id);
    } catch (err) {
      toast(err.message);
    } finally {
      button.disabled = false;
    }
  });

  $("composer").addEventListener("submit", (event) => {
    event.preventDefault();
    const input = $("message");
    const text = input.value;
    input.value = "";
    sendMessage(text).catch((e) => toast(e.message));
  });
  $("message").addEventListener("keydown", (event) => {
    if (event.key === "Enter" && !event.shiftKey) {
      event.preventDefault();
      $("composer").requestSubmit();
    }
  });

  $("close").addEventListener("click", async () => {
    if (!state.current) return;
    $("close").disabled = true;
    try {
      await api("/api/v1/sessions/" + encodeURIComponent(state.current) + "/close", {
        method: "POST",
        body: { reason: "closed" },
      });
      $("close").disabled = true;
    } catch (err) {
      $("close").disabled = false;
      toast(err.message);
    }
  });

  $("download").addEventListener("click", downloadArtifact);

  window.addEventListener("hashchange", () => {
    const id = (location.hash.match(/^#\/sessions\/([a-zA-Z0-9]+)$/) || [])[1];
    if (id && id !== state.current) openSession(id);
  });
}

async function initData() {
  if (!state.auth) {
    requireSignIn();
    return;
  }
  try {
    if (!state.config) await loadConfig();
    await loadSessions();
    const id = (location.hash.match(/^#\/sessions\/([a-zA-Z0-9]+)$/) || [])[1];
    if (id) openSession(id);
  } catch (err) {
    toast(err.message);
  }
}

// restoreSession reads the cookie session. A 401 is the normal first visit, so
// it does not raise an error.
async function restoreSession() {
  try {
    const res = await fetch("/api/v1/auth/session", { credentials: "same-origin" });
    if (!res.ok) return null;
    return await res.json();
  } catch {
    return null;
  }
}

async function start() {
  state.auth = await restoreSession();
  if (!state.auth) {
    requireSignIn();
    return;
  }
  $("signout").hidden = false;
  await initData();
}

bindUI();
start();
setInterval(() => { if (state.current) loadSessions().catch(() => {}); }, 15000);
