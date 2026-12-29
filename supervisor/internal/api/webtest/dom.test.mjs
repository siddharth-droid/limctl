// Run by TestDashboardModules when node is available: node --test
import assert from "node:assert/strict";
import { test } from "node:test";

// Just enough DOM for dom.js. Moving or removing a node is recorded, because a real browser drops focus
// and typed text then.
class Node {
  static TEXT_NODE = 3;
  childNodes = []; parent = null; moved = 0;
  get firstChild() { return this.childNodes[0] ?? null; }
  get nextSibling() { return this.parent?.childNodes[this.parent.childNodes.indexOf(this) + 1] ?? null; }
  remove() { if (this.parent) { this.parent.childNodes.splice(this.parent.childNodes.indexOf(this), 1); this.parent = null; this.moved++; } }
  insertBefore(n, at) { n.remove(); this.childNodes.splice(at ? this.childNodes.indexOf(at) : this.childNodes.length, 0, n); n.parent = this; }
  append(...ns) { for (const n of ns) this.insertBefore(typeof n === "string" ? new Text(n) : n, null); }
  replaceWith(n) { const p = this.parent, at = this.nextSibling; this.remove(); p.insertBefore(n, at); }
}
class Text extends Node { nodeType = 3; nodeName = "#text"; constructor(d) { super(); this.data = d; } }
class Element extends Node {
  nodeType = 1; attrs = new Map();
  constructor(t) { super(); this.nodeName = t.toUpperCase(); }
  get attributes() { return [...this.attrs].map(([name, value]) => ({ name, value })); }
  get dataset() { return { key: this.attrs.get("data-key"), keep: this.attrs.get("data-keep") }; }
  setAttribute(k, v) { this.attrs.set(k, String(v)); } getAttribute(k) { return this.attrs.get(k) ?? null; } hasAttribute(k) { return this.attrs.has(k); } removeAttribute(k) { this.attrs.delete(k); }
}
Object.assign(globalThis, { Node, document: { createElement: (t) => new Element(t), createElementNS: (_, t) => new Element(t) } });
const { h, morph } = await import("../web/dom.js");

const show = (n) => (n.nodeType === 3 ? n.data : `<${n.nodeName}${n.dataset.key ? "#" + n.dataset.key : ""}>${n.childNodes.map(show).join("")}</>`);
const page = ({ note, cards = [], trail }) => h("section", h("header", "title"), note && h("p.keep", note), h("div", { "data-key": "talk", "data-keep": "x" }),
  h("div", cards.map((c) => h("article", { "data-key": c }, c)), trail && h("ul", h("li", trail)), h("form", { "data-key": "s1" }, h("textarea"), h("button", "Send"))));

test("the composer survives anything appearing or disappearing around it", () => {
  const live = page({}), root = h("main", live), form = live.childNodes.at(-1).childNodes.at(-1), text = form.childNodes[0];
  text.value = "half a message";
  for (const next of [{ note: "Kept in memory" }, { note: "Kept in memory", cards: ["a"] }, { cards: ["b", "a"], trail: "stopping" }, { note: "Saved", cards: ["b"] }, {}]) {
    morph(root.childNodes[0], page(next));
    assert.equal(show(root.childNodes[0]), show(page(next)));
    assert.equal(root.childNodes[0].childNodes.at(-1).childNodes.at(-1).childNodes[0], text, JSON.stringify(next));
  }
  assert.deepEqual([text.value, form.moved, text.moved], ["half a message", 0, 0]);
});

test("another session gets a fresh composer", () => {
  const a = h("div", h("form", { "data-key": "s1" }, h("textarea")));
  a.childNodes[0].childNodes[0].value = "for s1";
  morph(a, h("div", h("form", { "data-key": "s2" }, h("textarea"))));
  assert.equal(a.childNodes[0].childNodes[0].value, undefined);
});

test("random changes always end up matching", () => {
  let seed = 7;
  const r = (n) => (seed = (seed * 16807) % 2147483647) % n;
  const make = (d) => h(["div", "p", "ul"][r(3)], r(2) ? { "data-key": r(4) } : null, d > 0 && Array.from({ length: r(5) }, (_, i) => (r(4) ? make(d - 1) : `t${r(9)}`)));
  for (let i = 0; i < 3000; i++) {
    const a = h("main", make(3)), b = make(3), want = show(b);
    morph(a.childNodes[0], b);
    assert.equal(show(a.childNodes[0]), want);
  }
});
