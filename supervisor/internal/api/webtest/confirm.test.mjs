import assert from "node:assert/strict";
import { test } from "node:test";
import { READ_MS, Review } from "../web/confirm.js";

const T = Date.parse("2026-01-01T00:00:00Z");
const shown = (...a) => { const r = new Review(...a); r.end(); return r; };
const ask = (id, digest = `d-${id}`) => ({ id, digest, expires_at: new Date(T + 60_000).toISOString() });

test("rapid clicks approve nothing, and a deliberate one approves once", () => {
  const r = shown(ask("a"), "c", 0);
  for (let t = 0; t < READ_MS; t += 100) { r.press(t); assert.equal(r.take(t), false, `at ${t}`); }
  assert.equal(r.take(READ_MS), false, "a click without its own press");
  r.press(READ_MS);
  assert.equal(r.sent, false);
  assert.equal(r.take(READ_MS), true);
  assert.equal(r.sent, true);
  for (let i = 1; i < 5; i++) { r.press(READ_MS + i); assert.equal(r.take(READ_MS + i), false, "a second click"); }
});

test("a press begun too early does not count when released later", () => {
  const r = shown(ask("a"), "c", 0);
  r.press(READ_MS - 1);
  assert.equal(r.take(READ_MS + 500), false);
});

test("a held key never approves", () => {
  const r = shown(ask("a"), "c", 0);
  for (let t = 0; t < 5000; t += 30) { r.press(t, true); assert.equal(r.take(t), false); }
  r.press(5000);
  assert.equal(r.take(5000), true);
});

test("a mouse already resting on Approve must leave first", () => {
  const r = shown(ask("a"), "c", 0, true);
  r.press(9000);
  assert.equal(r.take(9000), false);
  r.left();
  r.press(9001);
  assert.equal(r.take(9001), true);
});

test("moving the button starts the wait again", () => {
  const r = shown(ask("a"), "c", 0);
  r.press(READ_MS); r.moved(READ_MS);
  assert.equal(r.take(READ_MS + 1), false);
  r.press(READ_MS + 1);
  assert.equal(r.take(READ_MS + 1), false);
});

test("a review never moves on to another request", () => {
  const a = ask("a"), r = shown(a, "c", 0);
  assert.equal(r.status([ask("b"), a], T), "open");
  assert.equal(r.status([ask("b")], T), "gone");
  assert.equal(r.status([ask("a", "other")], T), "gone", "same id, different content");
  assert.equal(r.status([a], T + 60_000), "expired", "even before the server has said so");
  a.id = "b";
  assert.equal(r.approval.id, "a");
  assert.throws(() => { r.approval.digest = "x"; });
});

test("after a refusal, the new confirmation needs a new read", () => {
  const r = shown(ask("a"), "c1", 0);
  r.press(2000); assert.equal(r.take(2000), true);
  r.retry("c2", 2100);
  assert.equal(r.confirm, "c2");
  r.press(2200); assert.equal(r.take(2200), false);
  r.press(2100 + READ_MS); assert.equal(r.take(2100 + READ_MS), true);
});

test("a request whose end was never on screen cannot be approved", () => {
  const r = new Review(ask("a"), "c", 0);
  for (let t = 0; t < 60_000; t += 1000) { r.press(t); assert.equal(r.take(t), false); }
  r.end(); r.press(60_000);
  assert.equal(r.take(60_000), true);
});
