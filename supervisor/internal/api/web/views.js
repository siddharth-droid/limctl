import { h } from "./dom.js";
import * as f from "./format.js";
import { diffView } from "./diff.js";
import { gauges, limits, limitsLoading } from "./limits.js";
import { observer } from "./observer.js";
import { room } from "./room.js";
import { settings } from "./settings.js";
import { fileState, shownCommand } from "./conversation.js";
import { command, empty, icon, iconButton, more, needsYou, pathView, skeleton, status } from "./ui.js";
export { observer, settings };

export const time = (iso) => h("time", { datetime: iso, title: new Date(iso).toLocaleString() }, f.ago(iso));
const base = (p) => p.split("/").filter(Boolean).pop() ?? p;
const total = (u) => u.total ?? (u.input === null && u.output === null ? null : (u.input ?? 0) + (u.cached_input ?? 0) + (u.cache_write ?? 0) + (u.output ?? 0));

// ---- Frame

const themeButton = (theme) => iconButton({ light: "light", dark: "dark" }[theme] ?? "auto", `Theme: ${{ light: "light", dark: "dark" }[theme] ?? "automatic"}`, { "data-do": "theme" });

/** Shown while the connection is down. What is on the page stays, with the time it is from. */
const lost = (state) => (!state.connected || state.stuck) && h("p.lost", { role: "status", "data-key": "lost" }, status([`Connection lost. This page shows ${state.at ? f.time(state.at) : "an earlier moment"}. Reconnecting`, "bad"]));

/** An observer has one page: no sessions, no approvals, and nothing that could start an agent. */
const observerShell = (state, body) => h("div.shell.solo",
  h("header.top", h("a.mark", { href: "#/overview" }, "agctl"), h("span.mode", { "data-tip": "Cannot start, control or approve anything", tabindex: 0 }, icon("eye"), "Observer only"), h("span.grow"), themeButton(state.theme),
    iconButton("out", "Sign out", { "data-do": "sign-out" })),
  h("main", { "data-key": "observer", tabindex: -1 }, lost(state), h("div.page", body, h("p.version", `agctl ${state.overview.version}`))));

/** These pages show every limit in full, so the small numbers in the top bar would only repeat them. */
const showsLimits = (page) => page === "overview" || page === "observer";

const pages = [["overview", "Overview", "grid"], ["observer", "Observer", "eye"], ["attention", "Inbox", "inbox"], ["runtime", "Providers", "box"], ["settings", "Settings", "sliders"]];

export function shell(state, body) {
  if (state.overview.observer_only) return observerShell(state, body);
  const o = state.overview, page = state.route.page, waiting = o.approvals.length + o.attention.length;
  return h("div.shell", { "data-side": state.side ? "open" : null },
    h("header.top", iconButton("menu", "Sessions", { "data-do": "toggle-side", "data-key": "menu", "aria-expanded": String(!!state.side) }), h("a.mark", { href: "#/overview" }, "agctl"),
      h("nav.tabs", { "aria-label": "Pages" }, pages.map(([id, label, picture]) => h("a", { href: `#/${id}`, "aria-current": page === id ? "page" : null, "data-key": id }, icon(picture), h("span", label), id === "attention" && waiting > 0 && h(`span.count${o.approvals.length ? ".ask" : ""}`, waiting)))),
      h("span.grow"), o.demo && h("span.mode", { "data-tip": "No real agent or account is used", tabindex: 0 }, "Demo"), !showsLimits(page) && gauges(o), themeButton(state.theme), iconButton("help", "Keyboard shortcuts", { "data-do": "help" })),
    h("aside.side", { "aria-label": "Sessions" }, h("button.primary", { type: "button", "data-do": "new-session" }, icon("plus"), "New session", h("kbd", "Alt N")), sidebar(o, state.route.id)),
    page === "sessions" ? h("main.session", { "data-key": page + (state.route.id ?? ""), tabindex: -1 }, lost(state), body)
      : h("main", { "data-key": page, tabindex: -1 }, lost(state), h(`div.page.${page}`, body)));
}

function sidebar(o, current) {
  const asks = new Set(o.approvals.map((a) => a.session_id)), live = (s) => s.live.kind === "active" || s.live.kind === "detached";
  const groups = [["Waiting for you", (s) => asks.has(s.id)], ["Active", (s) => !asks.has(s.id) && live(s)], ["Earlier", (s) => !asks.has(s.id) && !live(s)]];
  if (!o.sessions.length) return h("p.dim", "Your sessions appear here.");
  return groups.map(([name, match]) => {
    const list = o.sessions.filter(match);
    return list.length > 0 && h("section", { "data-key": name }, h("h2", name), h("ul", list.map((s) => h("li", { "data-key": s.id },
      h("a", { href: `#/sessions/${s.id}`, "aria-current": s.id === current ? "true" : null, title: s.title || s.id }, h("b.cut", s.title || s.id), h("span.under", status(f.status(s)), h("span.cut", base(s.workspace))))))));
  });
}

// ---- Overview

export function overview(state) {
  if (state.overview.observer_only) return observer(state);
  const { overview: o } = state, running = o.sessions.filter((s) => s.live.kind === "active" || s.live.kind === "detached");
  return [
    h("h1.sr", "Overview"),
    o.approvals.length > 0 && needsYou(o.approvals.length === 1 ? "1 approval is waiting for you" : `${o.approvals.length} approvals are waiting for you`, `${o.approvals.length === 1 ? "It" : "The first"} expires in ${f.until(o.approvals.map((a) => a.expires_at).sort()[0])}`, h("a.button", { href: "#/attention" }, "Open inbox")),
    limits(state),
    h("section", { "data-key": "active" }, h("header.section-head", h("h2", "Active sessions"), running.length > 0 && h("span.dim", running.length)),
      running.length ? sessionTable(running) : empty("No active sessions", "An agent works in a project folder, with the access you choose.", h("button", { type: "button", "data-do": "new-session" }, icon("plus"), "New session"))),
  ];
}

const sessionTable = (list) => h("table.stack.sessions", h("thead", h("tr", ["Task", "Status", "Agent", "Folder", "Tokens", "Updated"].map((t) => h(`th${t === "Tokens" || t === "Updated" ? ".right" : ""}`, { scope: "col" }, t)))),
  h("tbody", list.map((s) => h("tr", { "data-key": s.id },
    h("td.c-task", h("a.cut", { href: `#/sessions/${s.id}`, title: s.title || s.id }, s.title || s.id)), h("td.c-state", status(f.status(s))), h("td.c-agent", f.providerName(s.provider)),
    h("td.c-folder", { title: s.workspace }, h("span.cut", base(s.workspace)), s.branch && h("small.cut", s.branch)), h("td.right.c-tokens", f.tokens(total(s.usage))), h("td.right.dim.c-updated", time(s.updated_at))))));

// ---- Inbox

const attentionTone = { files: ["Files", "warn"], loop: ["Loop", "warn"], uncertain: ["Check work", "warn"], failed: ["Failed", "bad"], detached: ["Detached", "warn"], quota: ["Limit", "warn"] };

function attentionLine(a, o, full) {
  const s = o.sessions.find((x) => x.id === a.session_id), about = s ? s.title || s.id : f.providerName(a.provider), detail = a.kind === "quota" ? `${a.detail.replaceAll("_", " ")} limit` : a.detail;
  return h("li", { "data-key": a.id }, status(attentionTone[a.kind] ?? [a.kind, "warn"]),
    h("div.grow", h("p", s ? h("a", { href: `#/sessions/${s.id}` }, about) : h("b", about)), h("p.dim", a.title), full && (a.kind === "loop" ? h("code", shownCommand(detail)) : h("p.dim", detail))),
    h("small", time(a.at)), full && h("button.small.quiet", { type: "button", "data-do": "dismiss", "data-arg": a.id }, "Dismiss"));
}

export const attention = ({ overview: o }) => [
  h("h1", "Inbox"),
  o.approvals.length > 0 && h("section", { "data-key": "asks" }, h("h2", "Waiting for your decision"), o.approvals.map((a) => approvalCard(a, o, false))),
  o.attention.length > 0 && h("section", { "data-key": "look" }, h("h2", "Worth a look"), h("ul.lines.full", o.attention.map((a) => attentionLine(a, o, true)))),
  o.approvals.length + o.attention.length === 0 && empty("Nothing needs you", "Approval requests, stuck loops, failures and limit warnings appear here."),
];

// ---- Approvals

const question = (a) => (!a.scope.command ? "Apply these file changes?" : a.scope.isolation === "sandbox" ? "Run this in the sandbox?" : "Run this without isolation?");

/** Says how long a command is, so that a folded one cannot pass for a short one. */
function size(text) {
  const lines = text.split("\n").length;
  return (lines > 4 || text.length > 300) && h("p.dim", `The whole command has ${lines} line${lines > 1 ? "s" : ""} and ${text.length.toLocaleString()} characters.`);
}

const notIsolated = () => h("p.danger", h("b", "Not isolated."), " It runs with your full user permissions: it can read your files and logins, use the network, and change anything you can.");
const later = () => h("p.note", "This file runs code, or steers agents, when you use it. Look closely.");

/** A request in short. It can be declined here; approving needs the review, which shows all of it. */
export function approvalCard(a, o, inSession) {
  const c = a.scope, s = o.sessions.find((x) => x.id === a.session_id);
  return h("article.approval", { "data-key": a.id, "aria-label": question(a) },
    h("header", h("h3", question(a)), h("span.grow"), h("small", `Expires in ${f.until(a.expires_at)}`)),
    c.command && [h("pre.preview", c.command), size(c.command)],
    c.changes && h("ul.changes", c.changes.map((x) => h("li", h("b", { add: "Create", delete: "Delete", update: "Edit" }[x.kind] ?? x.kind), pathView(x.path)))),
    c.changes?.some((x) => x.runs_later) && h("p.note", "Some of these files run code, or steer agents, when you use them."),
    c.isolation === "none" && notIsolated(),
    h("footer", h("small.grow.cut", !inSession && s ? h("a", { href: `#/sessions/${s.id}` }, s.title || s.id) : c.reason && `“${c.reason}”`),
      h("button", { type: "button", "data-do": "decline", "data-arg": a.id }, "Decline"), h("button.primary", { type: "button", "data-do": "review", "data-arg": a.id }, "Review")));
}

/** Everything a person needs to judge a request. */
function requested(a, o) {
  const s = o.sessions.find((x) => x.id === a.session_id), c = a.scope;
  return [
    c.command && [h("pre.command", { tabindex: 0 }, c.command), size(c.command)],
    c.isolation === "none" && notIsolated(),
    c.changes?.map((x) => h("div.change", h("p", h("b", { add: "Create", delete: "Delete", update: "Edit" }[x.kind] ?? x.kind), " ", h("code", x.path), x.move_path && [" and move to ", h("code", x.move_path)]), x.runs_later && later(),
      x.diff && diffView(x.kind === "add" ? wholeFile(x.diff, "+") : x.kind === "delete" ? wholeFile(x.diff, "-") : x.diff))),
    h("dl.facts", c.reason && [h("dt", "Agent says"), h("dd", `“${c.reason}”`)], c.cwd && [h("dt", "Folder"), h("dd", h("code", c.cwd))],
      h("dt", "Session"), h("dd", s ? h("a", { href: `#/sessions/${s.id}` }, s.title || s.id) : a.session_id, h("span.dim", `, ${f.providerName(a.provider)}`))),
    c.isolation === "sandbox" && [
      h("div.reach",
        h("section", h("h3", "Can use"), h("ul", h("li", icon("check"), h("div", h("b", "Everything in the folder"), h("small", "Read, change and delete, including secrets kept there. ", h("code", ".git"), " is read-only."))),
          h("li", icon("check"), h("div", h("b", "The system's programs"), h("small", c.toolchains?.length > 0 ? ["Read only. Also ", c.toolchains.map((t, i) => [i > 0 && ", ", h("code", t)]), "."] : "Read only."))))),
        h("section", h("h3", "Cannot reach"), h("ul", ["The network", "Other files in your home folder", "Logins", "Windows drives", "Other programs"].map((t) => h("li", icon("x"), t))))),
      h("dl.facts", h("dt", "Sends"), h("dd", "What it prints, to Claude."),
        h("dt", "Ends"), h("dd", `After ${c.seconds >= 60 ? `${Math.round(c.seconds / 60)} min` : `${c.seconds}s`} at the latest, with everything it started. ${c.memory_mb ? `At most ${c.memory_mb / 1024} GB of memory and ${c.processes} processes.` : "Memory and processes are not limited here."}`),
        h("dt", "Not kept"), h("dd", "Changes to ", h("code", ".git"), ", ", h("code", ".claude"), ", ", h("code", ".mcp.json"), ", ", h("code", ".codex"), " and similar, which programs act on by themselves."),
        h("dt", "Sandbox"), h("dd", h("code", c.runtime)))],
    h("p.means", !c.command ? "Approving writes exactly these changes, once. Nothing else is allowed by it."
      : c.isolation === "sandbox" ? "Approving runs this once. It may do anything within these limits, whatever its text suggests."
      : c.isolation === "none" ? "Approving runs this once. What it does may go beyond what its text suggests."
      : "Assume it runs outside the agent's sandbox with your full user permissions, and may do more than its text suggests. Codex usually asks for exactly that, and its request does not say otherwise. Applies once."),
  ];
}

/** The content of the review dialog. Built once: what it shows cannot change while it is open. */
export const reviewBody = (a, o) => [
  h("header", h("h2", { id: "review-title", tabindex: -1 }, question(a)), h("small", { "data-expiry": true })),
  h("div.review-body", { tabindex: 0, "aria-label": "The whole request" }, requested(a, o)),
  h("p.hint", { "data-more": true, role: "status", hidden: true }, "There is more below. Scroll to the end to approve."),
  h("p.form-error.error", { role: "alert", hidden: true }),
  h("footer", h("button.quiet", { type: "button", "data-do": "close-review" }, "Back"), h("span.grow"), h("button", { type: "button", "data-do": "decline", "data-arg": a.id }, "Decline"), h("button.primary", { type: "button", "data-approve": true, disabled: true }, "Approve once")),
];

export const reviewExpiry = (box, a) => { box.querySelector("[data-expiry]").textContent = `Expires in ${f.until(a.expires_at)}`; };

export function reviewError(box, message) {
  const p = box.querySelector(".form-error");
  p.textContent = message;
  p.hidden = false;
}

/** The request ended while its review was open. Only Back stays, where it was. */
export function endReview(box, status) {
  if (!box.open) return;
  for (const b of box.querySelectorAll('[data-approve], [data-do="decline"]')) b.remove();
  box.querySelector("[data-expiry]").textContent = "";
  reviewError(box, status === "expired" ? "This request expired. Nothing was approved here." : "This request is no longer waiting: it was answered elsewhere or withdrawn.");
}

const wholeFile = (text, sign) => text.replace(/\n$/, "").split("\n").map((l) => sign + l).join("\n");

// ---- One session

export function sessions(state) {
  const { overview: o, route, detail, detailError, talk } = state;
  if (!route.id) return h("div.page", empty("Choose a session", "Pick one from the list, or start a new one.", h("button", { type: "button", "data-do": "new-session" }, icon("plus"), "New session")));
  if (detailError) return h("div.page", empty("This session could not be loaded", detailError, h("a", { href: "#/overview" }, "Back to the overview")));
  if (detail?.session.id !== route.id || !talk) return h("div.page", skeleton(5, "Loading the session"));
  const s = detail.session, asks = o.approvals.filter((a) => a.session_id === s.id), panel = (name, label, n) => h("button", { type: "button", "data-key": name, "data-do": "panel", "data-arg": name, "aria-pressed": String(state.panel === name) }, label);
  return h("div.workspace", { "data-panel": state.panel ?? null },
    h("section.talk",
      h("header.session-head", h("div.grow", h("h1", { title: s.title || s.id }, s.title || s.id),
        h("p", status(f.status(s)), h("span", [f.providerName(s.provider), s.model].filter(Boolean).join(", ")), h("span.cut", `${base(s.workspace)}${s.branch ? ` on ${s.branch}` : ""}`), h("span", f.access(s.isolation.configured)))),
        h("div.row", panel("files", "Files"), panel("details", "Details"), controls(s))),
      history(s, talk),
      h("div.messages", { "data-keep": "conversation", "data-key": talk.el.dataset.key }), // app.js puts the live element here
      h("div.dock", asks.map((a) => approvalCard(a, o, true)), trail(detail), composer(s, state.sendError))),
    state.panel === "files" && h("aside.panel", { "data-key": "files", "aria-label": "Files" }, back("files"), filesPanel(state)),
    state.panel === "details" && h("aside.panel", { "data-key": "details", "aria-label": "Details" }, back("details"), details(detail)));
}

const back = (panel) => h("button.only-stacked.quiet", { type: "button", "data-do": "panel", "data-arg": panel }, icon("back"), "Conversation");

function history(s, talk) {
  const i = talk.info;
  if (!i.loaded) return null;
  const gone = talk.items.size === 0 && !i.saved;
  return h("p.keep", gone ? "This conversation was not saved, so its messages are gone. The timeline is under Details." : i.saved ? "Saved on this computer." : "Kept in memory only, until the supervisor stops.", i.trimmed && " The oldest messages were dropped to limit memory.",
    (!gone || i.saved) && h("button.link", { type: "button", "data-do": i.saved ? "forget" : "save", "data-arg": s.id }, i.saved ? "Delete saved copy" : "Save it"));
}

function controls(s) {
  const l = s.live, pending = s.control && !s.control.confirmed;
  return [
    l.interrupt.allowed && h("button", { type: "button", "data-key": "interrupt", "data-do": "interrupt", "data-arg": s.id, disabled: pending, "data-tip": "Ends the current turn. A running command may continue." }, "Interrupt turn"),
    l.stop.allowed && h("button.stop", { type: "button", "data-key": "stop", "data-do": "stop", "data-arg": s.id, "data-tip": "Ends the agent and everything it started" }, icon("stop"), l.turn_active ? "Stop" : "End process")];
}

/** What is known, step by step, after someone asked to interrupt or stop. Each line is a separate fact. */
function trail({ session: s, events, tools, running_commands: running }) {
  const from = events.findLastIndex((e) => e.type === "control.requested");
  if (from < 0 || events.slice(from).some((e) => e.type === "turn.started" || e.type === "session.resumed")) return null;
  const first = events.findLastIndex((e, i) => i <= from && e.type === "turn.started");
  const seen = events.slice(first + 1), has = (t, k, v) => seen.find((e) => e.type === t && (!k || e.payload[k] === v));
  const agent = f.providerName(s.provider), steps = [], step = (tone, text) => steps.push(h("li", status([text, tone])));
  if (has("control.requested", "action", "interrupt_turn")) {
    const c = has("control.confirmed", "action", "interrupt_turn");
    if (!c && !has("control.confirmed", "action", "stop_process")) step("work", has("control.acknowledged") ? `${agent} received the interrupt. Waiting for the turn to end.` : "Interrupt requested. Not confirmed yet.");
    else if (c) step("ok", c.payload.outcome === "turn_interrupted" ? `${agent} confirmed that the turn ended.` : "The turn had already ended on its own.");
  }
  const stopped = has("control.confirmed", "action", "stop_process"), cleaned = has("process.cleanup");
  if (tools.some((t) => t.status_provenance === "inferred" && Date.parse(t.started_at) >= Date.parse(events[first]?.at ?? 0))) step("warn", "One or more commands never reported a result. They may have taken effect.");
  if (running.length) step("warn", `Still running: ${running.join(", ")}. Ending the process stops it.`);
  if (has("control.requested", "action", "stop_process")) step(stopped ? "ok" : "work", stopped ? "The agent's process has exited." : "Stop requested. Waiting for the process to exit.");
  if (cleaned) {
    const left = cleaned.payload.still_running, ended = cleaned.payload.ended_leftovers;
    if (left.length) step("bad", `Could not end: ${left.join(", ")}.`);
    else step("ok", ended ? `Checked: ended ${ended} leftover command${ended > 1 ? "s" : ""}; none of the processes seen are still running.` : "Checked: none of the processes it was seen starting are still running.");
  }
  return h("ul.trail", { role: "status", "aria-label": "Interrupt and stop progress" }, steps);
}

/** What a person must know before Codex starts. */
export const codexReads = () => [h("b", "Codex can read files outside this project without asking."), " Its commands run without your approval and can read any file you can, such as those in your home folder. What they read or print may be sent to OpenAI."];

function composer(s, error) {
  const l = s.live;
  if (l.continue_read_only) {
    return h("form.composer", { "data-form": "continue", "data-access": "read_only", "data-arg": s.id, "data-key": `${s.id}-read-only` },
      h("p", h("b", `This session was started as ${f.access(s.isolation.configured)}, and cannot go on like that. `), `${l.continue.reason}.`), h("p.danger", codexReads()),
      h("label.sr", { for: "prompt" }, "Message"), h("textarea", { id: "prompt", name: "prompt", rows: 2, required: true, placeholder: "Continue this session in Read only" }), error && h("p.error", { role: "alert" }, error),
      h("div.row", h("small.grow", "Resumes in a new process that cannot write. The session stays in Read only."), h("button.primary", "Continue in Read only")));
  }
  if (!l.continue.allowed && l.kind !== "active") return h("p.dim", `Cannot continue: ${l.continue.reason}.`);
  const busy = !l.continue.allowed, resume = l.kind === "resumable";
  return h("form.composer", { "data-form": "continue", "data-arg": s.id, "data-key": s.id }, h("label.sr", { for: "prompt" }, "Message"),
    h("textarea", { id: "prompt", name: "prompt", rows: 2, required: true, placeholder: busy ? `${f.providerName(s.provider)} is working. You can write your next message now.` : resume ? "Continue this session" : "Next message" }), error && h("p.error", { role: "alert" }, error),
    h("div.row", h("small.grow", resume ? "Resumes in a new process. Unfinished work is not repeated." : "Ctrl+Enter sends"), h("button.primary", { disabled: busy }, resume ? "Resume" : "Send")));
}

const origins = {
  before: ["Before this session", "Already changed when the session started, and not touched since."],
  this_session: ["Reported by this agent", "Other edits may be mixed in."],
  other_session: ["Reported by another session", "This agent did not report changing it."],
  several: ["Reported by several sessions", "More than one agent changed it."],
  unattributed: ["Not reported by any agent", "Changed by you, a command, or another program."],
};
const actionName = { create: "Created", modify: "Modified", delete: "Deleted" };

function filesPanel({ overview: o, detail, talk, files, filesError, diffs }) {
  const root = detail.session.workspace, short = (p) => (p.startsWith(`${root}/`) ? p.slice(root.length + 1) : p), mine = talk.files(), changed = mine.filter((x) => x.changes.length), read = mine.filter((x) => x.read && !x.changes.length), title = (id) => o.sessions.find((s) => s.id === id)?.title || id;
  return [
    h("h2", "Reported by this agent"),
    changed.length === 0 && h("p.dim", talk.items.size ? "No file changes in this conversation." : "Details are kept with the conversation, which is not available."),
    changed.map((x) => { const last = x.changes.at(-1); return h("details.file-row", { "data-key": `r${x.path}` },
      h("summary", icon("chevron"), pathView(short(x.path)), h("span.grow"), h("small", { create: "create", modify: "edit", delete: "delete" }[last.action]), status(fileState[last.state])),
      x.changes.map((c, i) => [x.changes.length > 1 && h("p.dim", `Change ${i + 1}: `, status(fileState[c.state])), c.move_path && h("p.dim", "Moved to ", h("code", short(c.move_path))), diffView(c.diff)])); }),
    read.length > 0 && h("details.file-row", { "data-key": "reads" }, h("summary", icon("chevron"), `Read ${read.length} file${read.length > 1 ? "s" : ""}`), h("ul", read.map((x) => h("li", h("code", short(x.path)))))),
    h("header.section-head", h("h2", "In the workspace now"), h("span.grow"), h("button.small", { type: "button", "data-do": "reload-files" }, icon("refresh"), "Refresh")),
    h("p.dim", h("code", root), files && ` compared with ${files.base ? `commit ${files.base.slice(0, 8)}` : "an empty repository"}`, files && !files.baseline && ". Changes made before the session cannot be told apart."),
    filesError ? h("p.error", { role: "alert" }, filesError) : !files ? skeleton(3, "Loading files") : files.files.length === 0 ? h("p.dim", "No changes.")
      : files.files.map((x) => { const [name, note] = origins[x.origin], d = diffs[x.path]; return h("details.file-row", { "data-key": `w${x.path}`, "data-diff": x.path },
        h("summary", icon("chevron"), pathView(x.path), h("span.grow"), h("small", actionName[x.action]), h("span.count-lines", x.binary ? "binary" : [x.added > 0 && h("ins", `+${x.added}`), x.removed > 0 && h("del", `−${x.removed}`)]), h("small.origin", name)),
        h("p.dim", note, x.sessions?.length > 0 && [" Also reported by: ", x.sessions.map((id, i) => [i > 0 && ", ", h("a", { href: `#/sessions/${id}` }, title(id))]), "."]),
        x.binary ? h("p.dim", "Not a text file.") : d === undefined ? skeleton(2, "Loading the diff") : d.error ? h("p.error", d.error) : [diffView(d.diff), d.clipped && h("p.dim", "The diff is too long to show in full.")]); }),
    files?.more && h("p.dim", "Only the first 500 files are listed."),
  ];
}

function details({ session: s, turns, tools, events, events_truncated }) {
  const u = s.usage, cost = u.cost_usd === null || u.cost_usd === undefined ? (s.provider === "codex" ? "Not reported by Codex" : "Reported when a run finishes") : `$${u.cost_usd.toFixed(4)} at API list prices, not a charge`;
  return [
    h("h2", "Session"),
    h("dl.facts",
      h("dt", "Agent"), h("dd", f.providerName(s.provider), " ", s.provider_version, s.model && h("span.dim", `, ${s.model}`)),
      h("dt", "Process"), h("dd", f.processLine(s), s.runs > 1 && h("span.dim", `, run ${s.runs}`), s.live.kind !== "active" && s.exit_code !== null && h("span.dim", `, exit code ${s.exit_code}`)),
      h("dt", "Workspace"), h("dd", h("code", s.workspace), s.branch && h("span.dim", ` on ${s.branch}`)),
      h("dt", "Tokens"), h("dd", u.scope ? [`${f.tokens(total(u))} total`, h("span.dim", `, ${f.tokens(u.output)} output, ${f.tokens(u.cached_input)} cached`), u.scope === "message" && h("span.dim", " (partial until the run finishes)")] : "None reported yet"),
      h("dt", "Cost estimate"), h("dd", u.scope ? cost : "None yet"), h("dt", "Isolation"), h("dd", isolation(s))),
    h("h2", "Timeline"), timeline(turns, tools, events),
    more("log", `Event log (${events.length}${events_truncated ? " newest" : ""})`, h("div.table-wrap", { tabindex: 0 }, h("table.log", h("tbody", events.toReversed().map((e) => h("tr", { "data-key": e.seq }, h("td.right", e.seq), h("td.dim", f.clock(e.at)), h("td", h("code", e.type)), h("td.dim", e.provenance))))))),
  ];
}

const isolation = (s) => h("ul.claims",
  h("li", h("span.dim", "Requested "), f.access(s.isolation.configured)),
  h("li", h("span.dim", "Agent reports "), f.reported(s.isolation.provider_reported)),
  h("li", h("span.dim", "Verified by supervisor "), s.isolation.verified ? "Yes" : "Nothing"));

const toolTone = { succeeded: ["Succeeded", "ok"], failed: ["Failed", "bad"], denied: ["Declined", "warn"], cancelled: ["Cancelled", "warn"], unknown: ["Unknown", "warn"], running: ["Running", "work"], requested: ["Requested", "work"] };

const notes = {
  "session.resumed": () => "Resumed in a new process",
  "session.recovered": (p) => (p.to_state === "detached" ? "Supervisor restarted; the process was still running" : "The process was gone when checked; outcome unknown"),
  "control.requested": (p) => ({ interrupt_turn: "You asked to interrupt the turn", stop_process: "You asked to stop the process" })[p.action],
  "control.acknowledged": () => "Codex received the interrupt request",
  "control.confirmed": (p) => ({ turn_interrupted: "Codex confirmed the turn ended", turn_ended_without_interruption: "The turn ended before the interrupt took effect", process_exited: "Process exited" })[p.outcome],
  "process.cleanup": (p) => (p.still_running.length ? `Still running after exit: ${p.still_running.join(", ")}` : p.ended_leftovers ? `Ended ${p.ended_leftovers} leftover command${p.ended_leftovers > 1 ? "s" : ""}` : "Checked: nothing it started was still running"),
  "approval.requested": (p) => `Asked for approval (${p.action_type.replaceAll("_", " ")})`,
  "approval.decided": (p) => (p.decision === "allow" ? "You approved it once" : p.decided_by === "human" ? "You declined it" : `Declined automatically: ${p.reason.replaceAll("_", " ")}`),
  "reliability.loop_detected": (p) => `Same command failed ${p.repeat_count} times with no file changes`,
  "error.raised": (p) => p.message,
};

function timeline(turns, tools, events) {
  const items = [
    ...turns.map((t) => ({ at: t.started_at, rank: 0, el: () => turnRow(t) })),
    ...tools.map((t) => ({ at: t.started_at, rank: 1, el: () => toolRow(t) })),
    ...events.filter((e) => notes[e.type]).map((e) => ({ at: e.at, rank: 2, el: () => h("li.note", { "data-key": `e${e.seq}` }, h("span.at", f.clock(e.at)), h("span.grow", notes[e.type](e.payload) ?? e.type)) })),
  ].sort((a, b) => Date.parse(a.at) - Date.parse(b.at) || a.rank - b.rank);
  return items.length ? h("ol.timeline", items.map((i) => i.el())) : empty("Nothing has happened yet");
}

const turnRow = (t) => h("li.turn", { "data-key": t.id }, h("span.at", f.clock(t.started_at)), h("b.grow", `Turn ${t.index}`),
  h("span.dim", [{ pending: "in progress" }[t.outcome] ?? t.outcome, f.duration(t.duration_ms)].filter(Boolean).join(", ")));

function toolRow(t) {
  const guessed = t.status_provenance === "inferred";
  return h("li.tool", { "data-key": t.id }, h("span.at", f.clock(t.started_at)),
    h("div.grow", h("code", shownCommand(t.summary || t.name)), t.category !== "shell" && t.name !== t.summary && h("span.dim", ` ${t.name}`),
      guessed && h("p.dim", t.status_reason === "turn_interrupted"
        ? "The turn ended without a result for this. The command may still be running until the process stops, and may have taken effect."
        : `Inferred: ${t.status_reason.replaceAll("_", " ")}. The agent never reported a result, so it may have taken effect.`)),
    h("span.dim", [t.exit_code !== null && t.exit_code !== 0 && `exit ${t.exit_code}`, f.duration(t.duration_ms), t.approval_wait_ms >= 1000 && `waited ${f.duration(t.approval_wait_ms)} for you`, t.combined_ms != null && `${f.duration(t.combined_ms)} including the wait for approval`].filter(Boolean).join(", ")),
    status(guessed ? toolTone.unknown : toolTone[t.status] ?? [t.status, "idle"]));
}

// ---- Providers

const guarantees = {
  write_confined: "writes stay in the workspace", read_confined: "other files unreadable", git_host_exec_safe: "cannot plant git hooks",
  sibling_refs_safe: "other branches protected", network_none: "no network", env_and_fds_scrubbed: "environment hidden",
  process_contained: "other processes hidden", git_read_only: ".git read-only", git_config_hidden: "git remotes and hooks hidden",
  no_named_sockets: "no Unix sockets", kernel_keyring_blocked: "no kernel keys", wsl_interop_hidden: "Windows programs unreachable",
};
const guarantee = (g) => guarantees[g] ?? g.replaceAll("_", " ");

const yes = (on, words = ["Yes", "No"]) => status(on ? [words[0], "ok"] : [words[1], "idle"]);

export function runtime({ overview: o }) {
  return [
    h("h1", "Providers"),
    h("section.providers", { "data-key": "providers" }, o.providers.map((p) => { const no = p.features.filter((x) => !x.supported).length; return h("article", { "data-key": p.id },
      h("header.section-head", h("h2", p.name), status(p.available ? ["Available", "ok"] : ["Not available", "bad"])),
      h("p", p.available ? `Version ${p.version || "unknown"}` : p.problem, p.available && h("span.dim", p.version === p.tested_version ? ", the tested version" : `, tested with ${p.tested_version}`)),
      h("table.features", h("tbody", p.features.map((x) => h("tr", h("td", h("p", x.name), h("small", x.evidence)), h("td.right", yes(x.supported)))))), no > 0 && h("small", `${p.features.length - no} of ${p.features.length} supported`)); })),
    h("section", { "data-key": "sandbox" }, h("header.section-head", h("h2", "Sandbox"), status(o.sandbox.available ? ["Commands can be isolated", "ok"] : ["Commands cannot be isolated", "bad"])),
      !o.sandbox.available && h("p.note", `${o.sandbox.problem}. Until this is solved, isolated commands do not run.`), o.sandbox.available && o.sandbox.limits && h("p.note", "Memory and processes are not limited."),
      h("p.dim", "Nothing falls back to a weaker one. If the command sandbox cannot start, the command does not run.", o.sandbox.available && (o.sandbox.toolchains.length ? [" Toolchains: ", o.sandbox.toolchains.join(", "), "."] : " No extra toolchains.")),
      more("runtimes", "Isolation runtimes", h("div.table-wrap", { tabindex: 0 }, h("table.wide", h("thead", h("tr", ["Runtime", "Runs live agents", "Verified guarantees", "Notes"].map((t) => h("th", { scope: "col" }, t)))),
        h("tbody", o.runtimes.map((r) => h("tr", h("td", h("code", r.id)), h("td", yes(r.hosts_live_agents)), h("td", r.enforces.length ? r.enforces.map(guarantee).join(", ") : "None"), h("td.dim", r.note))))))),
      more("by-session", "Isolation by session", o.sessions.length ? h("div.table-wrap", { tabindex: 0 }, h("table.wide", h("thead", h("tr", ["Session", "Requested runtime", "Actual runtime", "Configured", "Agent reports", "Verified"].map((t) => h("th", { scope: "col" }, t)))),
        h("tbody", o.sessions.slice(0, 12).map((s) => h("tr", { "data-key": s.id }, h("td", h("a", { href: `#/sessions/${s.id}` }, s.title || s.id)), h("td", h("code", s.isolation.requested_runtime || "–")), h("td", h("code", s.isolation.actual_runtime)),
          h("td", f.access(s.isolation.configured)), h("td", f.reported(s.isolation.provider_reported)), h("td", s.isolation.verified ? "Yes" : "Nothing")))))) : h("p.dim", "No sessions yet."))),
  ];
}

// ---- Before there is data

const gate = (...side) => h("main.gate", room(), h("div.gate-side", h("p.mark", "agctl"), h("div.gate-form", side)));

export const signIn = (error) => gate(h("h1", "Know your limits."), h("p.lead", "How much each coding agent has left, when it resets, and what needs you."),
  h("form", { "data-form": "login", novalidate: true }, h("div.step-command", h("code", h("i", "$ "), "agctl login"), h("button", { type: "button", "data-do": "copy-text", "data-arg": "agctl login" }, "Copy")),
    h("label.sr", { for: "code" }, "Code"), h("div.cells", h("input", { id: "code", name: "code", required: true, maxlength: 20, autocomplete: "one-time-code", spellcheck: "false", autocapitalize: "characters", "aria-describedby": error ? "code-error" : null, "aria-invalid": error ? "true" : null })),
    h("button.primary", "Sign in", icon("arrow")), error && h("p.error", { role: "alert", id: "code-error" }, error)),
  h("p.hint-line", "Run the command in your terminal and enter the code it gives you. For a demo, add ", h("code", "--demo"), "."));

export const offline = () => gate(h("div", { "data-key": "offline" }, h("h1", "agctl is not running."), h("p.lead", "Start it again in the terminal, the same way as before. This page reconnects by itself."), status(["Trying to reconnect", "work"])));

export const loading = () => h("div.shell.solo", h("header.top", h("span.mark", "agctl")), h("main", { "aria-busy": "true" }, h("div.page", limitsLoading())));
