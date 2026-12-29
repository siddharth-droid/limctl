import assert from "node:assert/strict";
import { test } from "node:test";
import { codexAdvice, readingProblem } from "../web/format.js";

const o = (codex, wsl, setup = {}, agents = []) => ({ providers: [{ id: "codex", ...codex }], setup: { wsl, windows_helper: wsl, codex: { windows: "missing", problems: {}, ...setup } }, external: { agents } });
const says = (x) => codexAdvice(x).lines.join("\n");
const running = [{ provider: "codex", host: "windows" }], yes = { available: true }, no = { available: false };

test("the page says where Codex is, what is missing, and what to do", () => {
  assert.match(says(o(yes, true)), /^In WSL: read with its own sign-in/);
  assert.doesNotMatch(says(o(yes, false, { windows: "" })), /Windows|WSL/);
  assert.match(says(o({ available: false, broken: true }, true)), /does not start/);
  assert.match(says(o(no, true)), /not found in WSL or on Windows/);
  assert.match(says(o(no, false, { windows: "" })), /not found in this Linux system\./);
  assert.match(says(o(no, true, { windows: "broken" })), /program is missing.*npm install/);
});

test("Codex on Windows is never called missing", () => {
  for (const x of [o(no, true, { windows: "found" }), o(no, true, { windows: "broken" }), o({ available: false, on_windows: true }, true), o(no, true, {}, running), o(no, true, { windows: "" }, running)]) {
    assert.match(says(x), /On Windows/);
    assert.doesNotMatch(says(x), /not found in/);
  }
});

test("before Codex on Windows is read, the page says what that changes", () => {
  for (const c of [yes, no]) {
    const a = codexAdvice(o(c, true, { windows: "found" }));
    assert.equal(a.readable, true);
    assert.match(a.notice, /starts a second Codex on Windows.*writes to its own folder.*log and databases.*skills.*sign-in/);
  }
  assert.equal(codexAdvice(o(yes, true)).notice, null);
  assert.equal(codexAdvice(o(no, true, { windows: "broken" })).readable, false);
  assert.equal(codexAdvice(o(no, true)).readable, false);
});

test("the page says what is known about the two accounts", () => {
  const both = { windows: "found" };
  assert.match(says(o(yes, true, both)), /may use the same account/);
  assert.match(says(o(yes, true, { ...both, both_read: true })), /did not name the same account/);
  assert.doesNotMatch(says(o(yes, true, { ...both, both_read: true, same_account: true })), /same account/);
});

test("each problem is shown with its place", () => {
  const t = says(o(yes, true, { windows: "found", problems: { windows: "Codex is not signed in on Windows" } }));
  assert.match(t, /In WSL: read with/);
  assert.match(t, /On Windows: Codex is not signed in on Windows\./);
});

test("readings that cannot be used are explained, never shown as a number", () => {
  assert.match(readingProblem({ problem: "newer" }, " --windows"), /newer version.*kept as they are.*clear --windows/);
  assert.match(readingProblem({ problem: "damaged" }, ""), /damaged.*sets them aside/);
  assert.match(readingProblem({ problem: "something new" }, ""), /cannot be opened/);
  assert.match(readingProblem({ damaged_at: "2026-01-01T00:00:00Z" }, ""), /kept that file and started anew/);
  assert.equal(readingProblem({}, ""), null);
});
