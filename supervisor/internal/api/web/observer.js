// Every agent on this computer, and what is known about each.
import { h } from "./dom.js";
import * as f from "./format.js";
import { limits } from "./limits.js";
import { detection, notifications } from "./settings.js";
import { badge, empty, more, needsYou, status } from "./ui.js";

const doing = { busy: ["Busy", "work"], idle: ["Idle", "idle"], waiting: ["Waiting for you", "ask"], unknown: ["Not known", "idle"] };
const kinds = { background: "background service", ide: "editor extension" };
const place = { windows: "Windows", wsl: "WSL" };
const base = (p) => p.split(/[/\\]/).filter(Boolean).pop() ?? p;
const since = (iso) => f.span((Date.now() - Date.parse(iso)) / 1000);

// Agents that may need someone come first, background services last.
const rank = (a) => ({ waiting: 0, busy: 1, idle: 2 })[a.activity?.status] ?? (a.kind === "background" ? 4 : 3);

export function observer(state) {
  const { overview: o } = state, x = o.external, managed = o.sessions.filter((s) => s.live.kind === "active"), count = managed.length + x.agents.length, waiting = x.agents.filter((a) => a.activity?.status === "waiting");
  return [
    h("h1.sr", o.observer_only ? "Limits and agents" : "Observer"),
    waiting.length > 0 && needsYou(waiting.length === 1 ? `${f.providerName(waiting[0].provider)} is waiting for you` : `${waiting.length} agents are waiting for you`, waiting.map((a) => [a.workspace && base(a.workspace), a.activity.waiting_for].filter(Boolean).join(", ")).filter(Boolean).join("; ")),
    limits(state),
    h("section.agents", h("header.section-head", h("h2", "Running agents"), count > 0 && h("span.dim", count), h("span.grow"),
      h("div.watch", (o.setup.wsl || x.windows.state === "live") && watch("Windows", x.windows), watch(o.setup.wsl ? "WSL" : "Linux", x.wsl))),
      !x.enabled ? empty("Detection is turned off", "Start limctl without --discover=false to use it.") : count === 0 ? empty("No agents are running", "Start one in a terminal and it appears here within seconds.")
        : h("table.stack", h("thead", h("tr", ["State", "Agent", "Folder", "Where", "Running for", "Detail"].map((t) => h("th", { scope: "col" }, t)))),
          h("tbody", managed.map((m) => managedRow(m, o)), x.agents.toSorted((a, b) => rank(a) - rank(b)).map((a) => agentRow(a, o)))),
      more("levels", "Why some agents show more", h("dl.facts",
        !o.observer_only && [h("dt", "Managed"), h("dd", "Started from limctl. Messages, tokens, files, approvals and controls.")],
        h("dt", "Status"), h("dd", "Started elsewhere, and Claude Code says whether it is busy, idle or waiting for you."),
        h("dt", "Process"), h("dd", "Started elsewhere. Only that it is running, since when and from where. That does not show whether it is working."))),
      detection(o)),
    o.observer_only && notifications(state),
  ];
}

function watch(name, w) {
  const text = { live: `${name} watched${w.seen_at ? `, read ${f.ago(w.seen_at)}` : ""}`, starting: `${name} starting`, off: `${name} not watched. ${w.reason ?? ""}`, lost: `${name} not visible. ${w.reason ?? ""}` }[w.state];
  return h("span", { "data-key": name }, status([text, { live: "ok", lost: "warn" }[w.state] ?? "idle"]));
}

const row = (key, hot, cells) => h(`tr${hot ? ".hot" : ""}`, { "data-key": key }, cells.map(([label, ...c], i) => h(`td${["state", "agent", "folder", "where", "for", "detail"].map((n) => `.c-${n}`)[i]}`, { "data-label": label }, c)));

const who = (id, text) => h("div.who", badge(id), h("div", h("b", f.providerName(id)), h("small", text)));

const managedRow = (s, o) => row(s.id, f.status(s)[1] === "ask", [["State", status(f.status(s))], ["Agent", who(s.provider, s.provider_version ?? "")], ["Folder", h("span.cut", { title: s.workspace }, base(s.workspace))],
  ["Where", `${o.setup.wsl ? "WSL" : "Linux"}, limctl`], ["Running for", s.process_started_at ? since(s.process_started_at) : ""], ["Detail", h("a", { href: `#/sessions/${s.id}` }, "Managed")]]);

function agentRow(a, o) {
  const own = a.session_id && o.sessions.find((s) => s.id === a.session_id), relation = { managed: "From an earlier supervisor", partially_managed: "Same folder as a session here" }[a.management];
  return row(a.key, a.activity?.status === "waiting", [
    ["State", status(a.activity ? doing[a.activity.status] ?? doing.unknown : doing.unknown), a.activity?.waiting_for && h("small", a.activity.waiting_for)],
    ["Agent", who(a.provider, [a.version, kinds[a.kind], a.confidence === "low" && "matched by name only"].filter(Boolean).join(", "))],
    ["Folder", a.workspace ? h("span.cut", { title: a.workspace }, base(a.workspace)) : h("span.dim", "Not visible"), relation && h("small", relation, own && [": ", h("a", { href: `#/sessions/${own.id}` }, own.title || own.id)])],
    ["Where", h("span", { title: `Process ${a.pid}` }, `${a.host === "wsl" && !o.setup.wsl ? "Linux" : place[a.host]}${a.launched_from ? `, ${a.launched_from}` : ""}`)],
    ["Running for", h("span", { title: a.started_at ? new Date(a.started_at).toLocaleString() : null }, a.started_at ? since(a.started_at) : "Not visible")],
    ["Detail", h("span.dim", { title: "Seen only. limctl cannot control it." }, a.activity ? "Status" : "Process")]]);
}
