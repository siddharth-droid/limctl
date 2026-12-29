// Made-up data for looking at the dashboard in every state, without a supervisor and without real accounts.
// Shapes follow internal/api/views.go. Times are relative to the moment a page asks.
const MIN = 6e4, H = 60 * MIN, DAY = 24 * H;
const at = (ms) => new Date(Date.now() + ms).toISOString();
const home = "/home/dev/code";

export const quota = (provider, window, used, resets, more = {}) => ({
  provider, account: `prof_${provider}`, bucket: "default", plan: null, window, duration_seconds: { five_hour: 18000, seven_day: 604800, primary: 18000, secondary: 604800 }[window] ?? null,
  used_percent: used, resets_at: resets === null ? null : at(resets), provider_status: null, observed_at: at(-2 * MIN), source: "claude_status_line_wsl", stale: false, reset_passed: false, ...more,
});

const claude = (w, u, r, more) => quota("claude-code", w, u, r, more);
const codex = (w, u, r, more) => quota("codex", w, u, r, { source: "codex_rpc_read", plan: "plus", observed_at: at(-6 * MIN), ...more });
const agy = (w, u, r, bucket, more) => quota("antigravity", w, u, r, { source: "agy_usage", bucket, observed_at: at(-48 * MIN), stale: true, ...more });

const goodQuotas = () => [
  claude("five_hour", 82, 71 * MIN), claude("seven_day", 46, 3 * DAY + 5 * H),
  codex("primary", 18, 3 * H + 24 * MIN), codex("secondary", 31, 5 * DAY + 2 * H),
  agy("five_hour", 12, 2 * H + 10 * MIN, "Gemini models"), agy("seven_day", 57, 4 * DAY, "Gemini models"),
];
const hardQuotas = () => [
  claude("five_hour", 74, 2 * H, { lower_percent: 21 }), claude("seven_day", 96.4, 6 * H, { observed_at: at(-3 * H), stale: true }),
  claude("five_hour", 63, -20 * MIN, { account: "prof_win", source: "claude_status_line_windows", reset_passed: true, stale: true, observed_at: at(-5 * H) }), claude("seven_day", null, null, { account: "prof_win", source: "claude_status_line_windows" }),
  codex("primary", 100, 38 * MIN), codex("secondary", 88, 2 * DAY),
  codex("primary", 3, 4 * H + 50 * MIN, { account: "prof_codex_win", source: "codex_rpc_read_windows", plan: "pro" }), codex("secondary", 0, 6 * DAY + 23 * H, { account: "prof_codex_win", source: "codex_rpc_read_windows", plan: "pro" }),
];

/** Readings of the last week, so that the trend can be seen. */
export function history(quotas) {
  const out = [];
  for (const q of quotas) if (q.used_percent !== null) for (let i = 40; i >= 0; i--) {
    const cycle = q.duration_seconds === 18000 ? 5 : 41, phase = (40 - i) % cycle;
    out.push({ provider: q.provider, account: q.account, bucket: q.bucket, window: q.window, at: at(-i * 4 * H), used_percent: i === 0 ? q.used_percent : Math.min(100, Math.round((q.used_percent * (phase + 1)) / cycle + ((i * 7) % 5))) });
  }
  return out;
}

const live = (kind, more = {}) => ({ kind, pid: kind === "active" ? 41822 : undefined, turn_active: false, continue: { allowed: true }, interrupt: { allowed: false }, stop: { allowed: kind === "active" }, ...more });
const session = (id, provider, title, repo, state, l, more = {}) => ({
  id, provider, provider_version: provider === "codex" ? "0.179.0" : "2.1.357", model: provider === "codex" ? "gpt-6-codex" : "claude-opus-5-6", title, workspace: `${home}/${repo}`, branch: "main", state, outcome: "pending", runs: 1, exit_code: null,
  created_at: at(-40 * MIN), updated_at: at(-1 * MIN), process_started_at: at(-38 * MIN), live: l, control: null,
  isolation: { requested_runtime: "native-agent-sandbox", actual_runtime: "native-agent-sandbox", configured: provider === "codex" ? "read_only" : "isolated_commands", provider_reported: provider === "codex" ? { type: "readOnly", networkAccess: false } : { permission_mode: "default", sandbox_enabled: false }, verified: null },
  usage: { scope: "model", models: "", total: null, input: 1840, cached_input: 212400, cache_write: 18100, output: 9420, reasoning: null, context_window: 200000, cost_usd: provider === "codex" ? null : 0.4182, cost_basis: "list_equivalent", observed_at: at(-1 * MIN) }, ...more,
});
const busy = { turn_active: true, continue: { allowed: false, reason: "a turn is running" }, stop: { allowed: true } };

const goodSessions = () => [
  session("s_invoice", "claude-code", "Fix invoice dates that ignore the customer's timezone", "billing-api", "awaiting_approval", live("active", busy)),
  session("s_picker", "codex", "Correct the date picker", "storefront", "awaiting_approval", live("active", { ...busy, interrupt: { allowed: true } }), { updated_at: at(-3 * MIN) }),
  session("s_e2e", "codex", "Run the end-to-end suite", "storefront", "running", live("active", { ...busy, interrupt: { allowed: true } }), { updated_at: at(-20e3) }),
  session("s_search", "claude-code", "Explain how search ranking works", "storefront", "awaiting_input", live("active"), { outcome: "completed", updated_at: at(-9 * MIN) }),
  session("s_loop", "codex", "Fix the failing date test", "billing-api", "awaiting_input", live("resumable"), { outcome: "completed", updated_at: at(-2 * H) }),
  session("s_build", "codex", "Upgrade the build toolchain", "billing-api", "failed", live("resumable"), { outcome: "uncertain", exit_code: 1, updated_at: at(-5 * H) }),
  session("s_readme", "claude-code", "Rewrite the README for new contributors", "storefront", "completed", live("resumable"), { outcome: "completed", exit_code: 0, updated_at: at(-26 * H) }),
];
const long = "Migrate every remaining customer-facing report to the new pagination helper, keep the old query parameters working, and write down which exports still depend on them";
const hardSessions = () => [
  ...goodSessions(),
  session("s_long", "claude-code", long, "a-very-long-repository-name-that-someone-really-uses-for-their-internal-platform-services", "running", live("active", busy), { branch: "feature/reports/pagination-helper-with-backwards-compatible-parameters" }),
  session("s_detached", "claude-code", "Survived a restart", "storefront", "detached", live("detached", { pid: 9120, continue: { allowed: false, reason: "its process is not controlled from here" }, stop: { allowed: false } })),
  session("s_old", "codex", "Started in a mode that no longer exists", "billing-api", "completed", live("resumable", { continue: { allowed: false, reason: "Codex can only be used in Read only" }, continue_read_only: true }), { isolation: { requested_runtime: "", actual_runtime: "native-agent-sandbox", configured: "workspace_write", provider_reported: null, verified: null }, usage: { scope: "", total: null, input: null, output: null } }),
  session("s_unknown", "codex", "", "storefront", "unknown", live("resumable")),
  session("s_stop", "codex", "Stopped half way", "storefront", "cancelled", live("resumable"), { control: { requested: "stop_process", confirmed: "process_exited" } }),
];

export const invoiceDiff = `@@ -12,9 +12,12 @@ import { formatMoney } from "./money.js";
 
 export function invoiceRow(invoice, customer) {
-  const day = new Date(invoice.issued_at).toLocaleDateString();
+  // The API stores UTC. Show the day the customer had when it was issued.
+  const day = new Date(invoice.issued_at).toLocaleDateString(customer.locale, {
+    timeZone: customer.timezone ?? "UTC",
+  });
   return { day, number: invoice.number, total: formatMoney(invoice.total) };
 }
`;
const longCommand = Array.from({ length: 46 }, (_, i) => `node scripts/export-report.mjs --month 2026-${String((i % 12) + 1).padStart(2, "0")} --customer cus_${1000 + i} --out reports/${i}.csv`).join(" &&\n");
const sandbox = { isolation: "sandbox", runtime: "linux-bwrap-offline", network: "none", toolchains: ["/opt/node-22"], seconds: 600, memory_mb: 4096, processes: 512 };
const ask = (id, session_id, provider, minutes, scope) => ({ id, session_id, provider, digest: `digest-${id}`, requested_at: at(-MIN), expires_at: at(minutes * MIN), scope });
const goodApprovals = () => [
  ask("a_cmd", "s_invoice", "claude-code", 27, { action_type: "command", command: "npm test -- invoices.test.js && git diff --stat", cwd: `${home}/billing-api`, reason: "Check that the new timezone handling passes the invoice tests", ...sandbox }),
  ask("a_patch", "s_picker", "codex", 12, { action_type: "file_change", isolation: "unknown", changes: [{ path: `${home}/storefront/src/date.js`, kind: "update", diff: "@@ -1 +1,2 @@\n-export const day = d => d.getDay()\n+// The API stores UTC.\n+export const day = d => d.getUTCDay()\n" }] }),
];
const hardApprovals = () => [
  ...goodApprovals(),
  ask("a_long", "s_long", "claude-code", 4, { action_type: "command", command: longCommand, cwd: `${home}/a-very-long-repository-name-that-someone-really-uses-for-their-internal-platform-services`, reason: "Export every report once", ...sandbox, memory_mb: 0, processes: 0 }),
  ask("a_free", "s_long", "claude-code", 9, { action_type: "command", command: "rm -rf node_modules && npm ci", cwd: `${home}/storefront`, isolation: "none" }),
  ask("a_hook", "s_picker", "codex", 9, { action_type: "file_change", isolation: "unknown", changes: [{ path: `${home}/storefront/package.json`, kind: "update", runs_later: true, diff: "@@ -4,2 +4,3 @@\n   \"scripts\": {\n+    \"postinstall\": \"node setup.js\",\n     \"test\": \"vitest\"\n" }, { path: `${home}/storefront/setup.js`, kind: "add", runs_later: true, diff: "console.log(\"<img src=x onerror=alert(1)>\")\n" }] }),
];

const attention = (hard) => [
  { id: "loop:1", kind: "loop", session_id: "s_loop", provider: "codex", title: "Same command failed 5 times with no file changes", detail: "/bin/bash -lc 'npm test -- date.test.js'", at: at(-2 * H) },
  { id: "failed:1", kind: "failed", session_id: "s_build", provider: "codex", title: "Agent process failed mid-task", detail: "Work in progress may be partly applied. Check the workspace before continuing.", at: at(-5 * H) },
  { id: "quota:1", kind: "quota", provider: "claude-code", title: "82% of a quota window used", detail: "five_hour", at: at(-2 * MIN) },
  ...(hard ? [
    { id: "files:1", kind: "files", session_id: "s_long", provider: "claude-code", title: "Changed files that run code", detail: "package.json, .vscode/tasks.json", at: at(-3 * MIN) },
    { id: "uncertain:1", kind: "uncertain", session_id: "s_unknown", provider: "codex", title: "Outcome unknown", detail: "The process was gone when checked.", at: at(-3 * DAY) },
    { id: "detached:1", kind: "detached", session_id: "s_detached", provider: "claude-code", title: "Still running, not controlled from here", detail: "Process 9120", at: at(-8 * H) }] : []),
];

const agent = (key, host, pid, provider, started, more = {}) => ({ key, host, pid, provider, kind: "cli", confidence: "high", started_at: started === null ? undefined : at(started), first_seen: at(started ?? 0), last_seen: at(-4e3), management: "observed", activity: null, ...more });
const doing = (status, waiting_for) => ({ status, waiting_for, at: at(-20e3), source: "claude agents" });
const goodAgents = () => [
  agent("w1", "windows", 18244, "claude-code", -52 * MIN, { version: "2.1.357", launched_from: "Windows Terminal", workspace: "C:\\code\\design-tokens", activity: doing("waiting", "permission to edit a file") }),
  agent("l1", "wsl", 30112, "claude-code", -3 * H, { version: "2.1.357", launched_from: "tmux", workspace: `${home}/billing-api`, activity: doing("busy") }),
  agent("l2", "wsl", 30671, "codex", -18 * MIN, { version: "0.179.0", launched_from: "bash", workspace: `${home}/storefront` }),
  agent("w2", "windows", 9120, "antigravity", -26 * H, { launched_from: "Explorer" }),
  agent("w3", "windows", 7712, "codex", -4 * H, { kind: "ide", launched_from: "VS Code" }),
];
const hardAgents = () => [
  ...goodAgents(), agent("w4", "windows", 991, "claude-code", null, { confidence: "low" }),
  agent("l3", "wsl", 412, "claude-code", -9 * DAY, { version: "2.1.357", kind: "background", workspace: `${home}/a-very-long-repository-name-that-someone-really-uses-for-their-internal-platform-services`, activity: doing("idle") }),
  agent("l4", "wsl", 413, "claude-code", -2 * DAY, { workspace: `${home}/storefront`, management: "partially_managed", session_id: "s_search", activity: doing("unknown") }),
];

const setup = (more = {}) => ({ wsl: true, windows_helper: true, claude_limits: { windows: { on: true, reading: false }, wsl: { on: true, reading: true } }, codex: { windows: "found", problems: {}, both_read: true, same_account: true }, ...more });
const external = (agents, more = {}) => ({ enabled: true, agents, wsl: { state: "live", seen_at: at(-4e3) }, windows: { state: "live", seen_at: at(-6e3) }, claude_status: true, claude_asked: true, ...more });

/** The scenarios, by name. `base` holds the provider and runtime lists. */
export function overview(name, base) {
  const observer = name.startsWith("observer"), empty = name.endsWith("empty"), hard = name.endsWith("hard");
  const o = {
    observer_only: observer, setup: setup(), version: "0.4.1-demo", now: at(0), demo: !observer, sessions: goodSessions(), quotas: goodQuotas(), attention: attention(hard), approvals: goodApprovals(),
    providers: base.providers, runtimes: base.runtimes, external: external(goodAgents()), sandbox: { available: true, runtime: "linux-bwrap-offline", toolchains: ["/opt/node-22"] }, preferences: { save_conversations: false },
  };
  if (hard) Object.assign(o, {
    sessions: hardSessions(), quotas: hardQuotas(), approvals: hardApprovals(),
    external: external(hardAgents(), { windows: { state: "lost", reason: "The Windows helper stopped answering. Trying again." }, claude_error: "claude agents did not answer" }),
    setup: setup({ claude_limits: { windows: { on: true, reading: true, problem: "newer" }, wsl: { on: true, reading: true, jumped_at: at(-3 * H) } }, codex: { windows: "found", problems: { windows: "Codex is not signed in on Windows" }, both_read: true, same_account: false } }),
    sandbox: { available: false, problem: "bubblewrap is not installed" },
  });
  if (empty) Object.assign(o, {
    sessions: [], quotas: [], attention: [], approvals: [], external: external([], { claude_status: false, claude_asked: false, windows: { state: "off", reason: "The Windows helper is missing." } }),
    setup: setup({ windows_helper: false, claude_limits: { windows: { on: false, reading: false }, wsl: { on: false, reading: false } }, codex: { windows: "", problems: {}, both_read: false, same_account: false } }),
  });
  if (observer) Object.assign(o, { sessions: [], approvals: [], attention: o.attention.filter((a) => a.kind === "quota") });
  return o;
}

const file = (path, action, state, diff, more = {}) => ({ path, action, state, diff, ...more });
const root = `${home}/billing-api`;
export const conversation = (id) => ({
  s_invoice: [
    { kind: "user", text: "Find where invoice dates ignore the customer's timezone, and fix it" },
    { kind: "assistant", text: "I'll look at how the invoice rows are built first." },
    { kind: "tool", tool: { name: "Grep", input: "toLocaleDateString", output: "src/invoices.js:14\nsrc/export.js:52", status: "succeeded" } },
    { kind: "tool", tool: { name: "Read", input: `${root}/src/invoices.js`, status: "succeeded", files: [file(`${root}/src/invoices.js`, "read", "applied")] } },
    { kind: "assistant", text: "`invoiceRow()` formats the date in the **server's** timezone, so an invoice issued at 23:30 in New York shows the next day.\n\n| Case | Before | After |\n|:--|:--|:--|\n| 23:30 in New York | 2 March | 1 March |\n| Noon in Berlin | 2 March | 2 March |\n\nI'll use the customer's timezone and fall back to UTC." },
    { kind: "tool", tool: { name: "Edit", input: `${root}/src/invoices.js`, status: "succeeded", files: [file(`${root}/src/invoices.js`, "modify", "applied", invoiceDiff)] } },
    { kind: "assistant", text: "Now I'll run the invoice tests." },
    { kind: "tool", tool: { name: "Command", input: "npm test -- invoices.test.js && git diff --stat", status: "waiting" } },
  ],
  s_long: [
    { kind: "user", text: long }, { kind: "assistant", text: "<img src=x onerror=alert(1)> is text here, [a link](https://example.com) stays a link, and ```\ncode\n``` works.\n\n> Quote\n\n1. One\n2. Two\n\n```js\nconst veryLongLine = \"" + "x".repeat(220) + "\"\n```" },
    { kind: "tool", tool: { name: "Command", input: "npm test", status: "failed", exit_code: 1, output: Array.from({ length: 60 }, (_, i) => `not ok ${i} report ${i}`).join("\n"), output_clipped: true } },
    { kind: "tool", tool: { name: "Command", input: "node build.js", status: "succeeded", output: "built", notes: [{ kind: "runs_later", paths: ["package.json"] }, { kind: "conflict", paths: ["src/a.js", "src/b.js"] }] } },
    { kind: "tool", tool: { name: "Command", input: "sleep 100", status: "unknown" } }, { kind: "notice", text: "The agent process ended unexpectedly." },
    { kind: "assistant", text: "Half an ans", status: "interrupted" }, { kind: "assistant", text: "Still writing this", status: "streaming" },
  ],
})[id] ?? [{ kind: "user", text: "Have a look at this project" }, { kind: "assistant", text: "Done. Nothing needs to change." }];

export const files = (id) => ({ base: "4f1c2ab99e01", baseline: id !== "s_long", more: false, files: id === "s_readme" ? [] : [
  { path: "src/invoices.js", action: "modify", origin: "this_session", added: 5, removed: 1, binary: false, sessions: [] },
  { path: "src/export.js", action: "modify", origin: "other_session", added: 2, removed: 2, binary: false, sessions: ["s_loop"] },
  { path: "docs/logo.png", action: "create", origin: "unattributed", added: 0, removed: 0, binary: true },
  { path: "notes.txt", action: "create", origin: "before", added: 3, removed: 0, binary: false },
] });

export function detail(s) {
  const ev = (seq, type, ms, payload = {}) => ({ seq, session_id: s.id, type, channel: "supervisor", provenance: "observed", at: at(ms), payload });
  const tool = (id, summary, status, ms, more = {}) => ({ id, turn_id: "t1", name: "Command", category: "shell", summary, status, status_provenance: "reported", exit_code: status === "failed" ? 1 : 0, duration_ms: 2140, started_at: at(ms), ...more });
  return {
    session: s, turns: [{ id: "t1", index: 1, state: "running", outcome: s.outcome, started_at: at(-30 * MIN), duration_ms: s.live.turn_active ? null : 184000 }],
    tools: [tool("x1", "grep toLocaleDateString", "succeeded", -29 * MIN), tool("x2", "npm test -- invoices.test.js", s.state === "awaiting_approval" ? "requested" : "failed", -24 * MIN, { approval_wait_ms: 42000 }), ...(s.id === "s_stop" ? [tool("x3", "npm run e2e", "unknown", -20 * MIN, { status_provenance: "inferred", status_reason: "turn_interrupted", exit_code: null, duration_ms: null })] : [])],
    events: [ev(1, "session.started", -31 * MIN), ev(2, "turn.started", -30 * MIN), ev(3, "approval.requested", -24 * MIN, { action_type: "command" }),
      ...(s.id === "s_stop" ? [ev(4, "control.requested", -19 * MIN, { action: "interrupt_turn" }), ev(5, "control.confirmed", -19 * MIN, { action: "interrupt_turn", outcome: "turn_interrupted" }), ev(6, "control.requested", -18 * MIN, { action: "stop_process" }), ev(7, "control.confirmed", -18 * MIN, { action: "stop_process", outcome: "process_exited" }), ev(8, "process.cleanup", -18 * MIN, { still_running: [], ended_leftovers: 2 })] : [])],
    events_truncated: false, running_commands: [],
  };
}
