import assert from "node:assert/strict";
import { test } from "node:test";
import { limitNews, Notices } from "../web/notify.js";

const ask = (id) => ({ id, session_id: `s-${id}`, provider: "codex", scope: { command: "SECRET command", cwd: "SECRET", reason: "SECRET" } });
const quota = { id: "quota:x", kind: "quota", provider: "claude-code", title: "SECRET", detail: "SECRET" };

test("each new request or warning is announced once, and nothing private is in it", () => {
  const n = new Notices();
  assert.deepEqual(n.next({ approvals: [ask("old")], attention: [] }).fresh, [], "what was there before is not news");
  const { fresh } = n.next({ approvals: [ask("old"), ask("new")], attention: [quota, { id: "loop:1", kind: "loop", provider: "codex", title: "x", detail: "x" }] });
  assert.deepEqual(fresh.map((f) => [f.key, f.href]), [["approval:new", "#/sessions/s-new"]]);
  assert.ok(!JSON.stringify(fresh).includes("SECRET"));
  assert.deepEqual(n.next({ approvals: [ask("new")], attention: [quota] }), { fresh: [], ended: ["approval:old"] });
});

const T = Date.parse("2027-01-01T00:00:00Z"), iso = (ms) => new Date(ms).toISOString();
const five = (used, resets, more = {}) => ({ provider: "claude-code", account: "a", bucket: "default", window: "five_hour", duration_seconds: 18000, used_percent: used, resets_at: resets === null ? null : iso(resets), reset_passed: false, ...more });
const titles = (news) => news.map((n) => n.title);

test("a limit is announced once per window, and its reset once", () => {
  const memory = {}, R = T + 36e5, look = (q, now) => titles(limitNews([q], 80, memory, now));
  assert.deepEqual(look(five(79, R), T), [], "below the level");
  assert.deepEqual(look(five(80, R), T + 1), ["Limit warning"]);
  assert.deepEqual(look(five(85, R + 5000), T + 2), [], "the same window, its reset time a little off");
  assert.deepEqual(look(five(85, R), T + 3), []);
  assert.deepEqual(look(five(85, R, { reset_passed: true }), R + 1), ["Limit reset"], "without a new reading");
  assert.deepEqual(look(five(85, R, { reset_passed: true }), R + 2), []);
  assert.deepEqual(look(five(3, R + 18e6), R + 3), [], "the new window is no second reset");
  assert.deepEqual(look(five(99, R + 18e6), R + 4), ["Limit warning"], "a new window counts again");
  assert.deepEqual(look(five(90, R + 36e6), R + 18e6 + 1), ["Limit reset", "Limit warning"], "straight from one full window to the next");
});

test("missing values are never an alert, and accounts and windows are kept apart", () => {
  const memory = {}, R = T + 36e5;
  assert.deepEqual(limitNews([five(95, R, { lower_percent: 2 })], 80, memory, T), [], "an uncertain value is no alert");
  assert.deepEqual(limitNews([five(null, R), five(95, null), five(95, T - 1)], 80, memory, T), []);
  const both = [five(95, R), { ...five(95, R), account: "b" }, { ...five(95, R + 1e8), window: "seven_day", duration_seconds: 604800 }];
  assert.equal(limitNews(both, 80, memory, T).length, 3);
  assert.equal(limitNews(both, 80, memory, T).length, 0);
  assert.ok(limitNews([five(90, R)], 90, {}, T)[0].body === "Claude Code's 5-hour limit has reached 90%.");
  assert.deepEqual(limitNews([five(60, R)], 80, memory, T), [], "a lower reading in the same window is no reset");
});
