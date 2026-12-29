export const providerName = (id) => ({ "claude-code": "Claude Code", codex: "Codex", antigravity: "Antigravity" })[id] ?? id;

export function ago(iso) {
  const s = Math.max(0, (Date.now() - Date.parse(iso)) / 1000);
  if (s < 10) return "just now";
  if (s < 60) return `${Math.floor(s)}s ago`;
  return `${span(s)} ago`;
}

export function span(s) {
  const m = Math.floor(s / 60);
  if (m < 1) return `${Math.max(0, Math.floor(s))}s`;
  if (m < 60) return `${m}m`;
  if (m < 48 * 60) return `${Math.floor(m / 60)}h ${m % 60}m`;
  return `${Math.floor(m / 1440)}d ${Math.floor((m % 1440) / 60)}h`;
}

export const until = (iso) => span((Date.parse(iso) - Date.now()) / 1000);
export const clock = (iso) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
export const time = (at) => new Date(at).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
export const day = (at) => new Date(at).toLocaleDateString([], { weekday: "short", day: "numeric", month: "short" });
/** When something happens: the time if that is within a day, or else the date. */
export const moment = (at) => (Math.abs(Date.parse(at) - Date.now()) < 864e5 ? `at ${time(at)}` : `on ${day(at)}`);
export const dateTime = (iso) => new Date(iso).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

export function tokens(n) {
  if (n === null || n === undefined) return "–";
  if (n < 10_000) return n.toLocaleString();
  return n < 1e6 ? `${(n / 1e3).toFixed(1)}k` : `${(n / 1e6).toFixed(2)}M`;
}

export function duration(ms) {
  if (ms === null || ms === undefined) return "";
  return ms < 1000 ? `${ms}ms` : ms < 60_000 ? `${(ms / 1000).toFixed(1)}s` : span(ms / 1000);
}

export const windowName = (q) =>
  q.duration_seconds === 18000 ? "5-hour" : q.duration_seconds === 604800 ? "Weekly" : q.window.replaceAll("_", " ");

/** One phrase and tone for a session, combining its state, its outcome and its real process. */
export function status(s) {
  const by = {
    starting: ["Starting", "work"],
    running: ["Working", "work"],
    awaiting_approval: ["Needs approval", "ask"],
    interrupted: ["Interrupted", "warn"],
    completed: ["Done", "ok"],
    failed: ["Failed", "bad"],
    cancelled: ["Stopped", "warn"],
    detached: ["Detached", "warn"],
    unknown: ["Outcome unknown", "warn"],
  };
  if (s.state === "awaiting_input") {
    if (s.outcome === "failed") return ["Turn failed", "bad"];
    return s.live.kind === "active" ? ["Ready for a prompt", "ok"] : ["Done", "ok"];
  }
  return by[s.state] ?? [s.state, "idle"];
}

export function processLine(s) {
  switch (s.live.kind) {
    case "active":
      return `Process ${s.live.pid} running`;
    case "detached":
      return `Process ${s.live.pid} running, not controlled from here`;
    case "resumable":
      return "No process. Can be resumed";
    default:
      return "No process. Record only";
  }
}

export const access = (a) => ({ read_only: "Read only", workspace_write: "Edit files", isolated_commands: "Isolated commands", unrestricted_commands: "Unrestricted commands" })[a] ?? "Not recorded";

/** Codex and Claude report their sandbox in different shapes. */
export function reported(r) {
  if (!r) return "Nothing reported";
  if ("sandbox_enabled" in r) return r.sandbox_enabled ? "Sandbox on" : "Sandbox off";
  const kind = { readOnly: "Read-only sandbox", workspaceWrite: "Workspace-write sandbox", dangerFullAccess: "No sandbox" }[r.type] ?? r.type;
  return `${kind}, network ${r.networkAccess ? "on" : "off"}`;
}

/** Why the readings of Claude Code's limits cannot be shown, or that they began anew. */
export function readingProblem(l, flag) {
  if (l.problem === "newer") return `the readings were stored by a newer version of limctl. They are kept as they are, but this version cannot read or add to them. Install the newer version again, or start anew with limctl claude-limits clear${flag}.`;
  if (l.problem === "damaged") return "the stored readings are damaged. With the next answer limctl sets them aside and starts anew.";
  if (l.problem) return "the stored readings cannot be opened at the moment. The numbers shown may be old.";
  return l.damaged_at ? `on ${dateTime(l.damaged_at)} the stored readings were damaged. limctl kept that file and started anew.` : null;
}

/** Where Codex is, and what a person can expect and do about its limits. `notice` must be read before the first
    reading. `urgent` are the lines that report a problem, which must stay in view. */
export function codexAdvice(o) {
  const p = o.providers.find((x) => x.id === "codex"), here = o.setup.wsl ? "WSL" : "this Linux system";
  const { windows, problems = {}, same_account: same, both_read: both } = o.setup.codex ?? {}, lines = [], urgent = [], problem = (l) => { lines.push(l); urgent.push(l); };
  const running = (o.external?.agents ?? []).some((a) => a.provider === "codex" && a.host === "windows");
  const onWindows = windows === "found" || windows === "broken" || p?.on_windows || running;
  const readable = p?.available || windows === "found";
  if (p?.available && problems.wsl) problem(`In ${here}: ${problems.wsl}.`);
  else if (p?.available) lines.push(`In ${here}: read with its own sign-in. No model runs.`);
  else if (p?.broken) problem(`In ${here}: Codex is installed, but does not start. Run codex --version in the terminal to see why, then start limctl again.`);
  if (windows === "found" && problems.windows) problem(`On Windows: ${problems.windows}.`);
  else if (windows === "found") lines.push("On Windows: read with its own sign-in, which the VS Code extension shares. No model runs.");
  else if (windows === "broken") problem("On Windows: npm has Codex installed, but its program is missing. Install it again with npm install -g @openai/codex.");
  else if (onWindows) problem(o.setup.windows_helper ? `On Windows: Codex ${running ? "is running" : "is installed"}, but limctl ${windows === "missing" ? "did not find its program" : "has not found its program yet"}. Codex itself shows its limits with /status.`
    : "On Windows: Codex is there, but reading its limits needs the Windows helper, limctl-winobserve.exe, next to limctl.");
  if (!onWindows && !p?.available && !p?.broken) lines.push(`Codex was not found in ${here}${windows === "missing" ? " or on Windows" : ""}. If you use it, install it, sign in with codex login, and start limctl again.`);
  if (p?.available && windows === "found" && !same && !problems.wsl && !problems.windows) lines.push(both ? "At the last reading the two did not name the same account, so they are shown apart." : "The two may use the same account. They are shown as one only when a reading of both says so.");
  if (readable) lines.push("Accounts of organisations, such as Business and Enterprise, are not supported in this alpha.");
  const notice = windows === "found" ? "Read now starts a second Codex on Windows for a few seconds, and then ends it. That Codex writes to its own folder, usually .codex in your Windows user folder: its log and databases, its built-in skills, and its sign-in if that needs renewing. limctl changes nothing there itself." : null;
  return { lines, urgent, notice, readable: Boolean(readable) };
}
