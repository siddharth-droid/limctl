import { morph } from "./dom.js";
import * as views from "./views.js";
import { Conversation } from "./conversation.js";
import { providerName } from "./format.js";
import { Review } from "./confirm.js";
import * as notify from "./notify.js";
import { enter } from "./enter.js";
import { fonts } from "./fonts.js";
import { start as startRoom } from "./room.js";

// The token lives in this origin's storage, which includes the port. A cookie would be sent to every
// other local server too.
const KEY = "agctl-token";
let token = localStorage.getItem(KEY);

const state = {
  route: { page: "overview" }, overview: null, detail: null, detailError: null, connected: false,
  at: null, tried: false, stuck: false, readErrors: {}, sendError: null,
  history: null, reading: new Set(), notify: notify.state(), level: notify.level(),
  talk: null, files: null, filesError: null, diffs: {}, side: false,
  panel: localStorage.getItem("agctl-panel") || null, theme: localStorage.getItem("agctl-theme") || "auto",
};

const applyTheme = () => { document.documentElement.dataset.theme = state.theme; };
applyTheme();
const root = document.getElementById("app");
const dialog = document.getElementById("new-session");
const reviewDialog = document.getElementById("review");
const $ = (sel) => document.querySelector(sel);
let entering = false; // signed in, and nothing drawn yet

class ApiError extends Error {
  constructor(status, message) { super(message); this.status = status; }
}

async function api(path, body) {
  const headers = { Authorization: `Bearer ${token}` };
  if (body) headers["Content-Type"] = "application/json";
  const res = await fetch(`/api/v1${path}`, { method: body ? "POST" : "GET", headers, body: body && JSON.stringify(body) });
  const out = await res.json().catch(() => ({}));
  if (res.status === 401 && path !== "/login") signedOut();
  if (!res.ok) throw new ApiError(res.status, out.error?.message ?? `Request failed (${res.status})`);
  return out;
}

/** Says beside the field why a code was not taken. The old message goes first, so that the new one is read out. */
function refuse(message) {
  morph(root.firstElementChild, views.signIn());
  requestAnimationFrame(() => { if ($(".gate form")) morph(root.firstElementChild, views.signIn(message)); });
  $("#code").focus();
}

function signedOut(message) {
  token = null;
  localStorage.removeItem(KEY);
  stream?.abort();
  state.overview = state.detail = null;
  openTalk(null);
  dialog.close();
  reviewDialog.close();
  entering = false;
  if (message && $(".gate form")) { // still on the page: keep it
    $("#code").value = "";
    refuse(message);
  } else {
    root.replaceChildren(views.signIn(message));
    $(".room").dataset.on = "";
    startRoom($(".room"));
  }
  $("#code").focus();
}

// ---- Rendering

function parseRoute() {
  const [page = "overview", id] = location.hash.replace(/^#\/?/, "").split("/");
  if (state.overview?.observer_only) return { page: "overview" };
  return { page: ["overview", "observer", "sessions", "attention", "runtime", "settings"].includes(page) ? page : "overview", id };
}

/** After signing in, the first page comes into focus and its bars grow. This happens once, never for later pages. */
function render() {
  if (!token) return;
  if (entering && !state.overview && !(state.tried && !state.connected)) return; // the sign-in page stays until there is something to show
  if (entering) {
    entering = false;
    const html = document.documentElement;
    html.dataset.intro = "";
    setTimeout(() => { delete html.dataset.intro; }, 1800);
    enter(root, paint);
    return;
  }
  paint();
}

function paint() {
  const next = state.overview ? views.shell(state, views[state.route.page](state)) : state.tried && !state.connected ? views.offline() : views.loading();
  const waiting = state.overview ? state.overview.approvals.length : 0;
  document.title = waiting ? `(${waiting}) agctl` : "agctl";
  if (root.firstElementChild) morph(root.firstElementChild, next);
  else root.append(next);
  const room = $(".room:not([data-on])");
  if (room) { room.dataset.on = ""; startRoom(room); }
  // The conversation element is owned by its module: put the real one where the view left its place.
  const el = state.talk?.el, place = root.querySelector('[data-keep="conversation"]');
  if (el && place && place !== el) place.replaceWith(el);
  state.talk?.settle();
  syncReview();
}

let loading = false, again = false;
async function refresh() {
  if (!token) return;
  if (loading) { again = true; return; }
  loading = true;
  try {
    if (state.overview?.observer_only) state.route = parseRoute();
    const id = state.route.page === "sessions" ? state.route.id : null;
    const [overview, detail, history] = await Promise.all([
      api("/overview"),
      id ? api(`/sessions/${encodeURIComponent(id)}`).catch((e) => e) : null,
      state.route.page === "observer" || state.route.page === "overview" ? api("/quotas/history").catch(() => state.history) : state.history,
    ]);
    if (!token) return;
    Object.assign(state, { overview, history, at: Date.now(), stuck: false });
    notify.look(overview);
    if (id === (state.route.id ?? null)) {
      state.detailError = detail instanceof Error ? detail.message : null;
      state.detail = detail instanceof Error ? null : detail;
      if (state.detail) openTalk(state.detail.session);
      if (state.detail && state.panel === "files") loadFiles();
    }
    render();
  } catch (e) {
    if (e.status !== 401) { console.warn("refresh failed", e.message); state.stuck = true; render(); }
  } finally {
    loading = false;
    if (again) { again = false; soon(); }
  }
}

let timer = null;
const soon = () => { timer ??= setTimeout(() => { timer = null; refresh(); }, 150); };

// ---- The open session

/** Opens the conversation of one session and drops the previous one, content included. */
function openTalk(s) {
  if (state.talk && state.talk.id === s?.id) return;
  state.talk?.close();
  Object.assign(state, { talk: null, files: null, filesError: null, diffs: {}, sendError: null });
  if (!s) return;
  state.talk = new Conversation(s.id, {
    agent: providerName(s.provider), root: s.workspace, onState: render,
    open: async (path, signal) => {
      const res = await fetch(`/api/v1${path}`, { headers: { Authorization: `Bearer ${token}` }, signal });
      return res.ok ? res : null;
    },
  });
}

let filesBusy = false;
async function loadFiles() {
  const id = state.route.id;
  if (!id || filesBusy) return;
  filesBusy = true;
  try {
    const files = await api(`/sessions/${encodeURIComponent(id)}/files`);
    if (id !== state.route.id) return;
    // Diffs on screen are refreshed only when their file changed.
    const key = (f) => f && `${f.action}:${f.added}:${f.removed}`, old = new Map(state.files?.files.map((f) => [f.path, key(f)]));
    state.files = files; state.filesError = null;
    const now = new Map(files.files.map((f) => [f.path, key(f)]));
    for (const p of Object.keys(state.diffs)) if (!now.has(p)) delete state.diffs[p]; else if (now.get(p) !== old.get(p)) loadDiff(p);
  } catch (e) {
    if (id === state.route.id) state.filesError = e.message;
  } finally { filesBusy = false; }
  render();
}

async function loadDiff(path) {
  const id = state.route.id;
  const out = await api(`/sessions/${encodeURIComponent(id)}/files/diff?path=${encodeURIComponent(path)}`).catch((e) => ({ error: e.message }));
  if (id !== state.route.id) return;
  state.diffs[path] = out;
  render();
}

function setPanel(name) {
  state.panel = state.panel === name ? null : name;
  localStorage.setItem("agctl-panel", state.panel ?? "");
  render();
  if (state.panel === "files") loadFiles();
}

// ---- Live updates

let stream = null;
async function connect() {
  let delay = 500;
  while (token) {
    stream = new AbortController();
    try {
      const res = await fetch("/api/v1/events", { headers: { Authorization: `Bearer ${token}` }, signal: stream.signal });
      if (res.status === 401) return signedOut("Your sign-in has expired.");
      if (!res.ok) throw new Error(res.statusText);
      state.connected = true;
      delay = 500;
      refresh();
      const reader = res.body.getReader();
      // Any message other than a heartbeat means something changed; the content comes from refresh().
      const text = new TextDecoder();
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        if (/^event: (event|changed)$/m.test(text.decode(value, { stream: true }))) soon();
      }
    } catch { /* reconnect below */ }
    state.connected = false;
    state.tried = true;
    render();
    await new Promise((r) => setTimeout(r, delay));
    delay = Math.min(delay * 2, 8000);
  }
}

// ---- Actions

function toast(message) {
  const el = $("#toast");
  el.textContent = message;
  el.hidden = false;
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => { el.hidden = true; }, 6000);
}

/** Asks before something that cannot be undone. Starts on Cancel, so that Enter alone does nothing. */
function sure(title, text, yes) {
  const box = $("#sure"), go = $("#sure-yes");
  $("#sure-title").textContent = title;
  $("#sure-text").textContent = text;
  go.textContent = yes;
  box.returnValue = "";
  box.showModal();
  $("#sure-no").focus();
  return new Promise((done) => box.addEventListener("close", () => done(box.returnValue === "yes"), { once: true }));
}

const accessNotes = {
  "claude-code": ["Reads and searches the workspace. Cannot run commands.", "Also edits files without asking. Cannot run commands.",
    "Also runs commands, each only after you approve it. They run in agctl's sandbox: this workspace, no network.", "Also runs commands, each only after you approve it. They run directly on this computer with your full permissions."],
  codex: ["Runs commands without asking, in Codex's own sandbox: they cannot write or use the network. Asks before changing files.",
    "Not available for Codex. It would run commands without asking, and they could leave files, such as a nested .git, .claude or .mcp.json, that other programs on this computer then act on.",
    "Claude Code only.", "Not available for Codex, for the same reason as Edit files."],
};

function openDialog() {
  const box = $("#ns-providers");
  box.replaceChildren(box.querySelector("legend"), ...state.overview.providers.map((p, i, all) => {
    const label = document.createElement("label"), input = document.createElement("input"), text = document.createElement("span"), name = document.createElement("b"), note = document.createElement("small");
    Object.assign(input, { type: "radio", name: "provider", value: p.id, disabled: !p.available, checked: p === all.find((x) => x.available) });
    name.textContent = p.name;
    note.textContent = p.available ? `Version ${p.version}` : p.problem;
    text.append(name, note);
    label.append(input, text);
    return label;
  }));
  $("#ns-workspaces").replaceChildren(...[...new Set(state.overview.sessions.map((s) => s.workspace))].map((w) => new Option(w)));
  $("#new-session .form-error").hidden = true;
  describeAccess();
  dialog.showModal();
  box.querySelector("input:checked")?.focus();
}

function describeAccess() {
  const form = $("#new-session-form"), id = form.elements.provider?.value, box = state.overview.sandbox;
  ["ro", "rw", "iso", "all"].forEach((k, i) => { $(`#ns-${k}`).textContent = accessNotes[id]?.[i] ?? ""; });
  const claude = id === "claude-code";
  for (const mode of ["workspace_write", "isolated_commands", "unrestricted_commands"]) {
    const radio = form.querySelector(`[value="${mode}"]`);
    radio.disabled = !claude || (mode === "isolated_commands" && !box.available);
    if (radio.disabled && radio.checked) form.querySelector('[value="read_only"]').checked = true; // never a stronger mode
  }
  if (claude && !box.available) $("#ns-iso").textContent = `Not available: ${box.problem}`;
  $("#ns-reads").replaceChildren(...(id === "codex" ? views.codexReads() : []));
  $("#ns-reads").hidden = id !== "codex";
}

const pendingApproval = (id) => {
  const a = state.overview.approvals.find((x) => x.id === id);
  if (!a) throw new Error("This request is no longer pending");
  return a;
};

// ---- Reviewing one approval request. See confirm.js for the rules.

let review = null, mouse = null, reviewTimer = null;
addEventListener("pointermove", (e) => { mouse = e.pointerType === "mouse" ? { x: e.clientX, y: e.clientY } : null; }, { capture: true, passive: true });
const approveButton = () => reviewDialog.querySelector("[data-approve]");
const over = (r) => !!mouse && mouse.x >= r.left && mouse.x <= r.right && mouse.y >= r.top && mouse.y <= r.bottom;

async function openReview(id) {
  const a = pendingApproval(id), { confirm } = await api(`/approvals/${id}/review`, { digest: a.digest });
  if (reviewDialog.open || !state.overview) return;
  reviewDialog.replaceChildren(...views.reviewBody(a, state.overview));
  reviewDialog.showModal();
  reviewDialog.querySelector("h2").focus(); // never a button: Enter may still be held down
  review = new Review(a, confirm, performance.now(), over(approveButton().getBoundingClientRect()));
  reviewDialog.querySelector(".review-body").addEventListener("scroll", atEnd, { passive: true });
  atEnd();
}

/** A long request can only be approved after its last line has been on screen. */
function atEnd() {
  const b = reviewDialog.querySelector(".review-body");
  if (review && b && b.scrollTop + b.clientHeight >= b.scrollHeight - 4) review.end();
  syncReview();
}

/** Enables Approve when it may be used, and takes it away for good when the request has ended. */
function syncReview() {
  clearTimeout(reviewTimer);
  if (!review || !state.overview) return;
  if (review.sent) { approveButton().disabled = true; return; }
  const status = review.status(state.overview.approvals, Date.now());
  if (status !== "open") {
    review = null;
    views.endReview(reviewDialog, status);
    return;
  }
  const now = performance.now(), left = new Date(review.approval.expires_at).getTime() - Date.now();
  approveButton().disabled = !review.ready(now);
  reviewDialog.querySelector("[data-more]").hidden = review.read;
  views.reviewExpiry(reviewDialog, review.approval);
  reviewTimer = setTimeout(syncReview, Math.min(1000, left, review.wait(now) || 1000) + 10);
}

async function approveReviewed() {
  const r = review;
  if (!r?.take(performance.now())) return;
  const { id, digest } = r.approval;
  syncReview();
  try {
    await api(`/approvals/${id}`, { digest, decision: "approve_once", confirm: r.confirm });
    if (review === r) { review = null; reviewDialog.close(); }
    soon();
  } catch (err) {
    if (review !== r) return;
    views.reviewError(reviewDialog, err.message);
    // Still pending: get a new confirmation for the same request, never for another one.
    const again = await api(`/approvals/${id}/review`, { digest }).catch(() => null);
    if (review !== r) return;
    r.retry(again?.confirm ?? r.confirm, performance.now());
    syncReview();
    soon();
  }
}

reviewDialog.addEventListener("close", () => { review = null; clearTimeout(reviewTimer); reviewDialog.replaceChildren(); });
reviewDialog.addEventListener("pointerdown", (e) => { if (e.target.closest("[data-approve]")) review?.press(performance.now()); });
reviewDialog.addEventListener("pointermove", (e) => { const b = approveButton(); if (b && !over(b.getBoundingClientRect())) review?.left(); });
reviewDialog.addEventListener("keydown", (e) => {
  if (!e.target.closest("[data-approve]") || (e.key !== "Enter" && e.key !== " ")) return;
  if (!review?.press(performance.now(), e.repeat)) e.preventDefault();
});
reviewDialog.addEventListener("click", (e) => { if (e.target.closest("[data-approve]")) approveReviewed(); });
addEventListener("resize", () => { review?.moved(performance.now()); if (review) atEnd(); });

const actions = {
  "new-session": openDialog,
  "close-dialog": () => dialog.close(),
  review: openReview,
  "close-review": () => reviewDialog.close(),
  decline: async (id) => {
    // From the review, decline what it shows, even if the page has moved on.
    const a = review?.approval.id === id ? review.approval : pendingApproval(id);
    await api(`/approvals/${id}`, { digest: a.digest, decision: "decline" });
    if (review?.approval.id === id) reviewDialog.close();
  },
  copy: async (_, el) => { await navigator.clipboard.writeText(el.closest(".code").querySelector("pre").textContent); el.textContent = "Copied"; setTimeout(() => { el.textContent = "Copy"; }, 1500); },
  save: (id) => api(`/sessions/${id}/conversation/saving`, { save: true }),
  "copy-text": async (text, el) => { await navigator.clipboard.writeText(text); el.textContent = "Copied"; setTimeout(() => { el.textContent = "Copy"; }, 1500); },
  "sure-no": () => $("#sure").close(""),
  "sure-yes": () => $("#sure").close("yes"),
  forget: async (id) => (await sure("Delete the saved copy?", "The conversation stays in memory until the supervisor stops.", "Delete copy") ? api(`/sessions/${id}/conversation/saving`, { save: false }) : null),
  "save-default": (_, el) => api("/preferences", { save_conversations: el.checked }),
  "claude-status": (_, el) => api("/preferences", { observe_claude_status: el.checked }),
  "read-quota": async (id) => {
    state.reading.add(id);
    delete state.readErrors[id];
    render();
    try { await api(`/quotas/${id}/read`, {}); } catch (e) { state.readErrors[id] = e.message; } finally { state.reading.delete(id); render(); }
  },
  "clear-claude": async () => (await sure("Clear Claude readings?", "If you switched accounts, first close the Claude Code sessions that still use the old one, or they will bring its numbers back.\n\nNew numbers come with the next answer. This deletes agctl's own readings only. No setting of Claude Code changes.", "Clear readings") ? api("/claude-readings/clear", {}) : null),
  "notify-test": () => { notify.test(); state.tested = true; render(); },
  notify: async () => { await notify.toggle(); state.notify = notify.state(); render(); },
  panel: setPanel,
  "reload-files": loadFiles,
  "toggle-side": () => { state.side = !state.side; render(); },
  theme: () => actions["set-theme"]({ auto: "light", light: "dark", dark: "auto" }[state.theme] ?? "auto"),
  "set-theme": (theme) => {
    state.theme = theme;
    localStorage.setItem("agctl-theme", state.theme);
    applyTheme();
    render();
  },
  help: () => $("#help").showModal(),
  "close-help": () => $("#help").close(),
  dismiss: (id) => api("/attention/dismiss", { id }),
  interrupt: (id) => api(`/sessions/${id}/interrupt`, {}),
  stop: async (id) => {
    const s = state.overview.sessions.find((x) => x.id === id);
    if (s?.live.turn_active && !await sure(`Stop ${providerName(s.provider)}?`, "It is still working. Stopping now may leave its changes half done.", "Stop")) return;
    return api(`/sessions/${id}/stop`, {});
  },
  "sign-out": async () => { await api("/logout", {}); signedOut(); },
};

document.addEventListener("click", async (e) => {
  const el = e.target.closest("[data-do]");
  if (!el) return;
  el.disabled = true;
  try {
    await actions[el.dataset.do](el.dataset.arg, el);
    soon();
  } catch (err) {
    toast(err.message);
  } finally {
    el.disabled = false;
  }
});

document.addEventListener("change", (e) => {
  if (e.target.dataset?.doChange === "notify-level") { state.level = notify.setLevel(Number(e.target.value)); render(); }
});

const forms = {
  login: async (form) => {
    const typed = form.elements.code.value.length; // said here, so that a slip does not use up one of the five tries
    if (typed < 10) { refuse(typed ? "The code has 10 characters. Some are missing." : "Enter the code from your terminal first."); return; }
    try {
      const out = await api("/login", { code: form.elements.code.value });
      token = out.token;
      localStorage.setItem(KEY, token);
      entering = true;
      state.tried = false;
      connect();
    } catch (e) { signedOut(e.message); }
  },
  continue: async (form) => {
    state.sendError = null;
    try {
      await api(`/sessions/${form.dataset.arg}/continue`, { prompt: form.elements.prompt.value, ...(form.dataset.access && { access: form.dataset.access }) });
      form.reset();
    } catch (e) { state.sendError = e.message; } // the text stays in the box
    render();
  },
};

document.addEventListener("submit", async (e) => {
  e.preventDefault();
  const button = e.target.querySelector("button.primary");
  button.disabled = true;
  try {
    if (e.target.id === "new-session-form") {
      const v = Object.fromEntries(new FormData(e.target));
      const error = e.target.querySelector(".form-error");
      try {
        const { id } = await api("/sessions", { ...v, workspace: v.workspace.trim() });
        e.target.reset();
        dialog.close();
        location.hash = `#/sessions/${id}`;
      } catch (err) {
        error.textContent = err.message;
        error.hidden = false;
      }
    } else if (e.target.dataset.form) {
      await forms[e.target.dataset.form](e.target);
    }
    soon();
  } catch (err) {
    toast(err.message);
  } finally {
    button.disabled = false;
  }
});

// A code is ten letters and digits. Pasting a whole one is enough to sign in.
document.addEventListener("input", (e) => {
  if (e.target.id !== "code") return;
  if (e.target.value && $("#code-error")) morph(root.firstElementChild, views.signIn()); // it was about the code before
  const plain = e.target.value.toUpperCase().replace(/[^A-Z0-9]/g, "").slice(0, 10);
  if (e.target.value !== plain) { // the caret stays where it was, counted in the characters that are kept
    const at = e.target.value.slice(0, e.target.selectionStart).replace(/[^A-Za-z0-9]/g, "").length;
    e.target.value = plain;
    e.target.setSelectionRange(at, at);
  }
  if (e.inputType === "insertFromPaste" && plain.length === 10) e.target.form.requestSubmit();
});

dialog.addEventListener("change", describeAccess);
addEventListener("hashchange", () => {
  state.route = parseRoute();
  state.detail = null;
  state.side = false;
  openTalk(null);
  render();
  root.querySelector("main")?.focus({ preventScroll: true });
  refresh();
});

// "toggle" does not bubble, so catch it on the way down.
document.addEventListener("toggle", (e) => {
  const path = e.target.dataset?.diff;
  if (path && e.target.open && !state.diffs[path]) loadDiff(path);
}, true);

function step(by) {
  const links = [...document.querySelectorAll(".side a")], at = links.findIndex((a) => a.getAttribute("aria-current") === "true");
  const next = links[at < 0 ? (by > 0 ? 0 : links.length - 1) : at + by];
  if (next) location.hash = next.getAttribute("href");
}

document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && state.side) { state.side = false; render(); return; }
  if ((e.ctrlKey || e.metaKey) && e.key === "Enter" && e.target.form) { e.preventDefault(); e.target.form.requestSubmit(); return; }
  if (!state.overview || state.overview.observer_only || document.querySelector("dialog[open]")) return;
  const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName);
  const alt = e.altKey && !e.ctrlKey && !e.metaKey && { ArrowDown: () => step(1), ArrowUp: () => step(-1), KeyN: openDialog, KeyF: () => state.route.id && setPanel("files"), KeyD: () => state.route.id && setPanel("details"), KeyA: () => { location.hash = "#/attention"; } }[e.code];
  if (alt) { e.preventDefault(); alt(); return; }
  if (typing || e.altKey || e.ctrlKey || e.metaKey) return;
  if (e.key === "/" && $("#prompt")) { e.preventDefault(); $("#prompt").focus(); }
  else if (e.key === "?") $("#help").showModal();
});
setInterval(render, 5000); // countdowns and "ago" labels
// A scan that finds nothing new is not announced, so ask how fresh the last one is.
setInterval(() => { if (["observer", "overview"].includes(state.route.page) && (!document.hidden || state.notify === "on")) refresh(); }, 10_000);

await fonts();
state.route = parseRoute();
if (token) { render(); connect(); }
else signedOut();
