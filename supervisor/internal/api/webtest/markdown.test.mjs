// Run by TestDashboardModules when node is available: node --test
import assert from "node:assert/strict";
import { test } from "node:test";
import { inline, parse, safeUrl } from "../web/markdown.js";

const walk = (n, f) => { if (Array.isArray(n)) n.forEach((x) => walk(x, f)); else if (n && typeof n === "object") { f(n); Object.values(n).forEach((x) => walk(x, f)); } };
const links = (md) => { const out = []; walk(parse(md), (n) => n.type === "link" && out.push(n.url)); return out; };
const words = (md) => { let s = ""; walk(parse(md), (n) => { if (n.type === "text" || (n.type === "code" && "text" in n)) s += n.text; }); return s; };

test("only http and https become links", () => {
  for (const bad of ["javascript:alert(1)", "JaVaScRiPt:alert(1)", "java\tscript:alert(1)", " javascript:alert(1)", "data:text/html,x", "vbscript:x", "file:///etc/passwd", "blob:x", "//evil.example", "/api/v1/overview", "#/x", "https://user:pw@evil.example", "mailto:a@b.c"]) {
    assert.equal(safeUrl(bad), null, bad);
    assert.deepEqual(links(`[x](${bad})`), [], bad);
    assert.deepEqual(links(`![x](${bad})`), [], bad);
  }
  assert.deepEqual(links("[x](https://a.example/b?c=1) and https://d.example/e."), ["https://a.example/b?c=1", "https://d.example/e"]);
});

test("HTML stays text", () => {
  for (const s of ["<script>alert(1)</script>", '<img src=x onerror="alert(1)">', "<svg/onload=alert(1)>", "&lt;b&gt;", "<a href='javascript:x'>y</a>"]) {
    assert.equal(words(s), s);
    walk(parse(s), (n) => assert.ok(["p", "text"].includes(n.type)));
  }
});

test("node types are limited to what render() draws", () => {
  const allowed = new Set(["p", "h", "hr", "code", "quote", "list", "table", "text", "link", "strong", "em", "del"]);
  walk(parse("# a\n> q\n- x\n  - y\n1. z\n\n|a|b|\n|-|-:|\n|1|2|\n\n```js\nx\n```\n***\n~~d~~ **b** *i* `c`"), (n) => n.type && assert.ok(allowed.has(n.type), n.type));
});

test("structure", () => {
  assert.deepEqual(parse("a\nb\n\n```js\nx < y\n\nz\n```\nend").map((b) => b.type), ["p", "code", "p"]);
  assert.equal(parse("```\nnever closed").at(0).text, "never closed");
  assert.deepEqual(inline("**bold** `co*de*` snake_case_name 2*3*4").filter((n) => n.type !== "text").map((n) => n.type), ["strong", "code", "em"]);
  const list = parse("1. one\n2. two\n   - nested\n3. three")[0];
  assert.equal(list.items.length, 3);
  assert.equal(list.items[1][1].type, "list");
  const table = parse("| a | b |\n|:--|--:|\n| 1 |")[0];
  assert.deepEqual([table.align, table.rows[0].length], [["start", "end"], 2]);
});

test("every prefix of a message parses, as when streaming", () => {
  const s = "## T\n- a **b** [c](https://d.example) `e`\n\n| x | y |\n|--|--|\n| 1 | 2 |\n\n```js\ncode\n```\n> quote _em_ ~~x~~";
  for (let i = 0; i <= s.length; i++) parse(s.slice(0, i));
});

// The limit is generous so that a busy machine passes. Quadratic parsing took 53 seconds.
test("hostile input finishes quickly", () => {
  for (const s of ["*".repeat(50_000), "_a".repeat(30_000), "[".repeat(50_000), "`".repeat(50_000), "> ".repeat(20_000), "- ".repeat(20_000), "|".repeat(50_000) + "\n" + "|-".repeat(25_000), "**a ".repeat(20_000), "[a](".repeat(20_000), "~~~".repeat(9_000), "#".repeat(50_000)]) {
    const t = performance.now();
    parse(s);
    assert.ok(performance.now() - t < 6000, `${s.slice(0, 8)}… took ${Math.round(performance.now() - t)}ms`);
  }
});
