import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { overview } from "./mock/data.mjs";

// Just enough DOM to look at what limits.js draws.
class Node { constructor(name) { this.name = name; this.attrs = {}; this.kids = []; } setAttribute(k, v) { this.attrs[k] = String(v); } append(...c) { this.kids.push(...c); } }
const make = (t) => new Node(t);
Object.assign(globalThis, { Node, document: { createElement: make, createElementNS: (_, t) => make(t) } });
const { answer, gauges, limits } = await import("../web/limits.js");

const base = JSON.parse(readFileSync(new URL("./mock/base.json", import.meta.url)));
const page = (name, quotas) => ({ ...overview(name, base), ...(quotas && { quotas }) });
const q = (provider, used, more = {}) => ({ provider, account: "a", bucket: "default", plan: null, window: "five_hour", duration_seconds: 18000, used_percent: used, resets_at: new Date(Date.now() + 72e5).toISOString(), observed_at: new Date().toISOString(), source: "codex_rpc_read", stale: false, reset_passed: false, ...more });
const all = (n, is) => (n instanceof Node ? [...(is(n) ? [n] : []), ...n.kids.flatMap((k) => all(k, is))] : []);
const has = (cls) => (n) => (n.attrs.class ?? "").split(" ").includes(cls);
const words = (n) => (n instanceof Node ? n.kids.map(words).join(" ") : String(n));
const draw = (quotas) => limits({ overview: page("observer", quotas), history: [], reading: new Set(), readErrors: {} });

test("the headline names the agent with the most room", () => {
  assert.equal(answer(page("observer")).title, "Codex has the most room");
  assert.match(answer(page("observer")).text[0], /^Claude Code has used 82% of its 5-hour limit, which resets (at|on) /);
  assert.equal(answer(page("x", [q("codex", 99), q("claude-code", 85)])).title, "Every current limit is running low");
  assert.equal(answer(page("x", [q("codex", 99)])).title, "Codex is nearly used up");
  assert.equal(answer(page("x", [])).title, "No limits read yet");
});

test("old, uncertain, missing and past readings are never called room", () => {
  for (const bad of [{ stale: true }, { lower_percent: 1 }, { used_percent: null }, { reset_passed: true }]) {
    const said = answer(page("x", [q("codex", 5, bad)]));
    assert.equal(said.title, "No current reading", JSON.stringify(bad));
    const two = answer(page("x", [q("codex", 5, bad), q("claude-code", 60)]));
    assert.equal(two.title, "Claude Code has room");
    assert.match(two.text.join(" "), /No current reading for Codex/);
  }
  // One unknown window is enough: the other one says nothing about it.
  assert.equal(answer(page("x", [q("codex", 5), q("codex", null, { window: "seven_day", duration_seconds: 604800 })])).title, "No current reading");
});

test("a value that is not known is drawn without a number and without a fill", () => {
  for (const [bad, text] of [[{ used_percent: null }, /not reported/], [{ reset_passed: true, resets_at: new Date(Date.now() - 6e5).toISOString() }, /reset since/]]) {
    const [row] = all(draw([q("codex", 40, bad)]), has("limit"));
    assert.equal(all(row, has("fill")).length, 0);
    assert.doesNotMatch(words(row), /\d ?%/);
    assert.match(words(row), text);
    assert.equal(all(row, has("vague")).length, 1);
  }
  const none = gauges(page("x", [q("codex", 40, { reset_passed: true })]));
  assert.equal(none, false);
});

test("an uncertain value shows both numbers, and the part between them differently", () => {
  const [row] = all(draw([q("claude-code", 74, { lower_percent: 21, source: "claude_status_line_wsl" })]), has("limit"));
  assert.match(words(row), /21 or 74 ?%.*used, uncertain/);
  assert.equal(all(row, has("stripes")).length, 1);
  assert.equal(all(row, has("warn")).length, 0);
});

test("every number says that it is used, and how old it is", () => {
  for (const name of ["observer", "observer-hard"]) for (const row of all(limits({ overview: page(name), history: [], reading: new Set(), readErrors: {} }), has("limit"))) {
    const text = words(row);
    if (/\d ?%/.test(text)) assert.match(text, /used/);
    assert.match(text, /[Rr]ead .*(ago|just now)/);
  }
  assert.match(words(draw([q("codex", 40, { stale: true })])), /Stale, read/);
});

test("what reading Codex on Windows changes is in view before it is read, and the short button waits", () => {
  const o = page("observer", []);
  o.setup.codex = { windows: "found", problems: {}, both_read: false, same_account: false };
  const el = limits({ overview: o, history: [], reading: new Set(), readErrors: {} });
  assert.ok(all(el, has("note")).some((n) => /starts a second Codex on Windows/.test(words(n))));
  o.quotas = [q("codex", 10)];
  const [row] = all(limits({ overview: o, history: [], reading: new Set(), readErrors: {} }), has("limit"));
  assert.equal(all(row, (n) => n.attrs["data-do"] === "read-quota").length, 0);
});

test("problems and failed readings are not folded away", () => {
  const el = limits({ overview: page("observer-hard"), history: [], reading: new Set(), readErrors: { codex: "Codex did not answer" } });
  const folded = all(el, has("more-body")).map(words).join(" "), text = words(el);
  for (const must of [/stored by a newer version/, /not signed in on Windows/, /other reset times/, /Codex did not answer/]) { assert.match(text, must); assert.doesNotMatch(folded, must); }
});
