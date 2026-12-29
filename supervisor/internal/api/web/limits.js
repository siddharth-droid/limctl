// Account limits of every provider, on one time axis: how much is used, when it resets, how old the reading is.
import { h } from "./dom.js";
import * as f from "./format.js";
import { badge, command, icon, iconButton, more, skeleton } from "./ui.js";

export const providerIds = ["claude-code", "codex", "antigravity"];
const sources = {
  codex_rpc_read: "asked Codex", codex_rpc_read_windows: "asked Codex", codex_rpc_push: "sent by Codex", codex_rpc: "sent by Codex", agy_usage: "asked agy usage", claude_rate_limit_event: "from a session here",
  claude_status_line_wsl: "from its status line", claude_status_line_windows: "from its status line",
};
const wslName = (o) => (o.setup.wsl ? "WSL" : "this computer");
function placeOf(q, o) {
  if (q.provider === "codex") return !o.setup.wsl ? null : o.setup.codex.same_account ? "WSL and Windows, one account" : q.source === "codex_rpc_read_windows" ? "Windows" : "WSL";
  if (q.provider === "antigravity") return q.bucket;
  return { claude_status_line_wsl: wslName(o), claude_status_line_windows: "Windows", claude_rate_limit_event: "Sessions started here" }[q.source] ?? null;
}

const known = (q) => q.used_percent !== null && !q.reset_passed;
const unsure = (q) => known(q) && q.lower_percent != null;
/** A number that can be relied on now. */
const current = (q) => known(q) && !q.stale && !unsure(q);
export const tone = (q) => (!known(q) || unsure(q) ? "" : q.used_percent >= 95 ? "bad" : q.used_percent >= 80 ? "warn" : "");
const passed = (q) => (q.resets_at && q.duration_seconds ? 100 - ((Date.parse(q.resets_at) - Date.now()) / 1000 / q.duration_seconds) * 100 : null);
const key = (q) => `${q.provider}|${q.account}|${q.bucket}`;
const order = (a, b) => providerIds.indexOf(a.provider) - providerIds.indexOf(b.provider) || a.account.localeCompare(b.account) || a.bucket.localeCompare(b.bucket);

/** What the numbers say, in words. Old, uncertain and missing readings never count as room. */
export function answer(o) {
  const groups = Object.values(Object.groupBy(o.quotas.toSorted(order), key));
  const name = (g) => f.providerName(g[0].provider) + (groups.filter((x) => x[0].provider === g[0].provider).length > 1 && placeOf(g[0], o) ? ` (${placeOf(g[0], o)})` : "");
  const tight = (g) => Math.max(...g.map((q) => q.used_percent)), sure = groups.filter((g) => g.every(current)).sort((a, b) => tight(a) - tight(b));
  const text = [], low = groups.flatMap((g) => g.filter((q) => current(q) && q.used_percent >= 80).map((q) => ({ q, name: name(g) }))).sort((a, b) => b.q.used_percent - a.q.used_percent);
  if (!groups.length) return { title: "No limits read yet", text: ["Below is how to get them."] };
  for (const { q, name: n } of low.slice(0, 2)) text.push(`${n} has used ${q.used_percent >= 100 ? "all" : `${Math.round(q.used_percent)}%`} of its ${f.windowName(q).toLowerCase()} limit${q.resets_at ? `, which resets ${f.moment(q.resets_at)}` : ""}.`);
  const old = groups.filter((g) => !g.every(current)).map(name);
  if (sure.length && old.length) text.push(`No current reading for ${old.join(" and ")}.`);
  if (!sure.length) return { title: "No current reading", text: [...text, "The numbers below are old, uncertain or missing."] };
  const best = sure[0];
  if (tight(best) < 80) return { title: `${name(best)} has ${sure.length > 1 ? "the most room" : "room"}`, text };
  return { title: tight(best) < 95 ? `${sure.length > 1 ? "Every current limit" : name(best)} is running low` : `${sure.length > 1 ? "Every current limit" : name(best)} is nearly used up`, text };
}

/** The window as a box from its start to its reset, on an axis that is two windows long. The middle is now, the fill
    is what has been used. A dashed box has no known place in time, stripes are between two possible values. */
function rail(q, label) {
  const p = passed(q), left = p === null ? 25 : 50 - p / 2, end = left + 50, w = (n) => `${Math.min(100, Math.max(0, n)) / 2}%`, t = tone(q), box = { y: 20, height: 28 };
  return h(`svg.rail${q.stale ? ".old" : ""}`, { width: "100%", height: 72, role: "img", "aria-label": label },
    [10, 30, 70, 90].map((x) => h("line.grid", { x1: `${x}%`, x2: `${x}%`, y1: 0, y2: 72 })),
    end > 0 && h(`rect.window${known(q) && p !== null ? "" : ".vague"}`, { ...box, x: `${left}%`, width: "50%" }),
    known(q) && q.used_percent > 0 && h(`rect.fill${t ? "." + t : ""}`, { ...box, x: `${left}%`, width: w(unsure(q) ? q.lower_percent : q.used_percent) }),
    unsure(q) && h("line.stripes", { x1: `${left + q.lower_percent / 2}%`, x2: `${left + Math.min(100, q.used_percent) / 2}%`, y1: 34, y2: 34 }),
    // Lines in the colour of the card cut the bars into dots, five rows high.
    end > 0 && known(q) && [h("line.cols", { x1: `${left}%`, x2: `${end}%`, y1: 34, y2: 34 }), [25, 31, 37, 43].map((y) => h("line.rows", { x1: `${left}%`, x2: `${end}%`, y1: y, y2: y }))],
    h("line.gap", { x1: "50%", x2: "50%", y1: 0, y2: 72 }), h("line.now", { x1: "50%", x2: "50%", y1: 0, y2: 72 }),
    // The time of the reset stands under the end of the box, or beside the line when it would cross it.
    p !== null && end > 8 && h("text.end", end >= 50 && end < 66 ? { x: "50%", dx: 8, y: 64 } : { x: `${end}%`, y: 64, "text-anchor": "end" }, q.duration_seconds <= 172800 ? f.time(q.resets_at) : f.day(q.resets_at)));
}

function limitRow(q, o, reading) {
  const p = passed(q), ahead = current(q) && p !== null && q.used_percent > p + 10, place = placeOf(q, o), t = tone(q), readable = canRead(q.provider, o) && !needsNotice(q.provider, o);
  const said = unsure(q) ? `Uncertain: ${Math.round(q.lower_percent)}% or ${Math.round(q.used_percent)}% used` : known(q) ? `${Math.round(q.used_percent)}% used` : q.reset_passed ? "Reset since the last reading" : "Not reported";
  return h("li.limit", { "data-key": `${key(q)}|${q.window}` },
    h("div.who", badge(q.provider), h("div", h("b", f.providerName(q.provider)), place && h("small", place))),
    h(`div.used${t ? "." + t : ""}`, known(q) ? [h("b", unsure(q) ? `${Math.round(q.lower_percent)} or ${Math.round(q.used_percent)}` : Math.round(q.used_percent), h("span", "%")), h("small", unsure(q) ? "used, uncertain" : "used")] : [h("b.none", { "aria-hidden": "true" }, "–"), h("small", q.reset_passed ? "reset since" : "not reported")]),
    rail(q, `${f.providerName(q.provider)}${place ? `, ${place}` : ""}, ${f.windowName(q)} limit: ${said}${p === null || q.reset_passed ? "" : `, ${Math.round(p)}% of the time has passed`}`),
    h("div.reset", q.reset_passed ? [h("small", "Reset"), h("b", f.ago(q.resets_at))] : q.resets_at ? [h("small", "Resets in"), h("b", f.until(q.resets_at))] : h("small", "No reset time")),
    h("div.fresh", h("div", h(q.stale ? "small.stale" : "small", `${q.stale ? "Stale, read" : "Read"} ${f.ago(q.observed_at)}`),
      ahead && h("small.fast", "Used faster than time passes"), q.reset_passed && h("small", canRead(q.provider, o) ? "Read again for the new number" : "No reading since")),
    readable && iconButton("refresh", `Read ${f.providerName(q.provider)} now`, { "data-do": "read-quota", "data-arg": q.provider, disabled: reading.has(q.provider), "data-busy": reading.has(q.provider) })),
    unsure(q) && h("p.note", "A session reported a lower number, and limctl cannot tell which one is newer. The next answer in that session settles it."));
}

function band(seconds, list, o, reading) {
  const at = (part) => Date.now() + part * seconds * 1000, label = (part) => (seconds <= 172800 ? f.time(at(part)) : new Date(at(part)).toLocaleDateString([], { weekday: "short" }));
  return h("section.band", { "data-key": String(seconds) },
    h("div.axis", h("h3", `${f.windowName(list[0])} limits`), seconds > 0 && h("svg.ticks", { width: "100%", height: 32, "aria-hidden": "true" },
      [-0.8, -0.4, 0.4, 0.8].map((x) => h("text", { x: `${50 + x * 50}%`, y: 21, "text-anchor": "middle" }, label(x))), h("svg", { x: "50%", y: 4, overflow: "visible" }, h("rect.flag", { x: -27, y: 0, width: 54, height: 24, rx: 6 }), h("text.now", { x: 0, y: 17, "text-anchor": "middle" }, seconds <= 172800 ? "Now" : "Today")))),
    h("ul", list.map((q) => limitRow(q, o, reading))));
}

const canRead = (id, o) => (id === "codex" ? f.codexAdvice(o).readable : id === "antigravity" && o.setup.windows_helper);
/** Reading Codex on Windows changes files there, so its first reading is offered only next to the note that says so. */
const needsNotice = (id, o) => id === "codex" && !!f.codexAdvice(o).notice && !o.setup.codex.same_account && !o.quotas.some((q) => q.source === "codex_rpc_read_windows");

/** Where the numbers of one provider come from, what is wrong, and what can be done. */
function source(id, o, reading, error) {
  const list = o.quotas.filter((q) => q.provider === id), has = list.length > 0, busy = reading.has(id), plan = list.find((q) => q.plan)?.plan, read = canRead(id, o);
  const lines = [], warn = [], show = [], newest = list.toSorted((a, b) => b.observed_at.localeCompare(a.observed_at))[0];
  let state = has ? `Read ${f.ago(newest.observed_at)}, ${sources[newest.source] ?? newest.source}` : "No reading yet";
  if (id === "claude-code") {
    const on = o.setup.claude_limits, sides = [["wsl", `Claude Code in ${wslName(o)}`, ""], ...(o.setup.wsl && (o.setup.windows_helper && o.external.windows.state === "live" || on.windows.on || on.windows.jumped_at || f.readingProblem(on.windows, "")) ? [["windows", "Claude Code on Windows", " --windows"]] : [])];
    for (const [k, name, flag] of sides) {
      if (on[k].jumped_at) warn.push(`${name}: on ${f.dateTime(on[k].jumped_at)} a session reported other reset times while a limit was still running. The provider may have reset a limit early, or two accounts are in use. Shown are the latest numbers that limctl can be sure of. If you switched accounts, close the sessions of the old one, then clear the readings.`);
      const why = f.readingProblem(on[k], flag);
      if (why) warn.push(`${name}: ${why}`);
      if (!on[k].on) (has ? lines : show).push(h("p", `${name}: off. Turn it on with `, command(`limctl claude-limits on${flag}`), " It shows the one setting it changes and asks first."));
      else if (!on[k].reading && !on[k].problem) (has ? lines : show).push(h("p", `${name}: on. The numbers come with the next answer in a terminal session.`));
    }
    if (new Set(list.map((q) => q.account)).size > 1) show.push(h("p", "Shown apart, because Claude Code does not say whether these are the same account."));
    lines.push(h("p", "Claude Code tells its status line these numbers in terminal sessions with a Pro or Max plan. It does not say which account they belong to, or when they were measured. The time shown is when limctl received a number."));
  } else if (id === "codex") {
    const a = f.codexAdvice(o);
    warn.push(...a.urgent);
    if (a.notice) (needsNotice(id, o) ? warn : lines).push(needsNotice(id, o) ? a.notice : h("p", a.notice));
    lines.push(...a.lines.filter((l) => !a.urgent.includes(l)).map((l) => h("p", l)));
    if (has || read) show.push(h("p", "limctl shows the percentage used; Codex's /status shows the percentage left."));
    if (!read && !has) state = warn.length ? "Cannot be read here" : "Not found here";
  } else {
    if (o.setup.windows_helper) lines.push(h("p", "Reading runs agy usage on Windows. No model runs, and it takes about ten seconds."));
    else { state = "Cannot be read here"; show.push(h("p", o.setup.wsl ? "Needs the Windows helper, limctl-winobserve.exe, next to limctl." : "Only Antigravity on Windows can be read, from WSL.")); }
  }
  // Quiet when there is nothing to do or to know: it has a number, or it is not used here while another one is.
  const calm = (has || !read && id !== "claude-code" && o.quotas.length > 0) && !busy && !error && warn.length === 0;
  return { calm, el: h("li.source", { "data-key": id }, h("div.source-line", h("b", f.providerName(id), plan && h("span.plan", plan)), h("span.grow", { role: busy ? "status" : null }, busy ? "Reading. This can take ten seconds." : state),
    id === "claude-code" && has && h("button.small", { type: "button", "data-do": "clear-claude" }, "Clear readings"), read && h("button.small", { type: "button", "data-do": "read-quota", "data-arg": id, disabled: busy, "data-busy": busy }, icon("refresh"), "Read now")),
    error && h("p.error", { role: "alert" }, error), warn.map((w) => h("p.note", w)), show, lines.length > 0 && more(`more-${id}`, "Learn more", lines)) };
}

export function limits({ overview: o, history, reading, readErrors }) {
  const bands = Object.entries(Object.groupBy(o.quotas.toSorted(order), (q) => q.duration_seconds ?? 0)).sort(([a], [b]) => (Number(a) || 1e12) - (Number(b) || 1e12)), said = answer(o), from = providerIds.map((id) => source(id, o, reading, readErrors[id])), calm = from.filter((x) => x.calm), open = from.filter((x) => !x.calm);
  const trends = o.quotas.toSorted(order).map((q) => trend(q, o, history)).filter(Boolean);
  return h("section.limits", { "aria-label": "Account limits" },
    h("header.answer", h("h2", said.title), said.text.length > 0 && h("p", said.text.join(" "))),
    bands.length > 0 && h("div.chart", bands.map(([s, list]) => band(Number(s), list, o, reading))),
    bands.length > 0 && h("p.key", { "aria-hidden": "true" }, h("i.k-fill"), h("span", "used"), h("i.k-box"), h("span", "the whole limit, from its start to its reset"), h("i.k-now"), h("span", "now")),
    open.length > 0 && h("div.sources", { "data-key": "sources-open" }, h("h3", o.quotas.length ? "Not complete" : "Where to get the numbers"), h("ul", open.map((x) => x.el))),
    calm.length > 0 && more("sources", "Where the numbers come from", h("ul.sources", calm.map((x) => x.el))),
    trends.length > 0 && more("trends", "Last 7 days", h("div.trends", trends)));
}

/** Earlier readings of one window over the last week. A drop is a reset. */
function trend(q, o, history) {
  const points = (history ?? []).filter((p) => p.provider === q.provider && p.account === q.account && p.bucket === q.bucket && p.window === q.window);
  if (points.length < 3 || Date.now() - Date.parse(points[0].at) < 864e5) return null; // under a day it is only a speck
  const from = Date.now() - 7 * 864e5, W = 300, H = 48, x = (p) => Math.max(0, ((Date.parse(p.at) - from) / 7 / 864e5) * W).toFixed(1), y = (p) => (H - 1 - (Math.min(100, p.used_percent) / 100) * (H - 2)).toFixed(1);
  const top = Math.round(Math.max(...points.map((p) => p.used_percent))), place = placeOf(q, o);
  return h("figure.trend", { "data-key": `${key(q)}|${q.window}` }, h("figcaption", h("b", f.providerName(q.provider)), h("span", `${f.windowName(q)}${place ? `, ${place}` : ""}`), h("span.grow"), h("span", `highest ${top}% used`)),
    h("svg", { viewBox: `0 0 ${W} ${H}`, width: "100%", height: H, preserveAspectRatio: "none", role: "img", "aria-label": `Last 7 days, ${points.length} readings, highest ${top}% used` },
      h("line.floor", { x1: 0, x2: W, y1: H - 1, y2: H - 1 }), h("path.line", { d: points.map((p, i) => `${i ? "L" : "M"}${x(p)} ${y(p)}`).join("") })));
}

/** The tightest known window of each provider, small enough to stay in view everywhere. */
export function gauges(o) {
  const list = providerIds.map((id) => o.quotas.filter((q) => q.provider === id && known(q)).sort((a, b) => b.used_percent - a.used_percent)[0]).filter(Boolean);
  return list.length > 0 && h("div.gauges", h("span", { "aria-hidden": "true" }, "Used"), list.map((q) => {
    const t = tone(q), text = `${f.providerName(q.provider)}: ${unsure(q) ? "uncertain, up to " : ""}${Math.round(q.used_percent)}% of the ${f.windowName(q).toLowerCase()} limit used${q.stale ? `, read ${f.ago(q.observed_at)}` : ""}`;
    return h(`a${t ? "." + t : ""}${q.stale ? ".old" : ""}`, { href: "#/overview", "data-key": q.provider, "data-tip": text, "aria-label": text }, h("span", { "claude-code": "Claude" }[q.provider] ?? f.providerName(q.provider)), h("b", `${Math.round(q.used_percent)}%${unsure(q) ? "?" : ""}`), q.stale && h("small", "old"));
  }));
}

export const limitsLoading = () => h("section.limits", skeleton(6, "Loading limits"));
