import assert from "node:assert/strict";
import { test } from "node:test";

class Node { constructor(name) { this.name = name; this.attrs = {}; this.kids = []; } setAttribute(k, v) { this.attrs[k] = String(v); } append(...c) { this.kids.push(...c); } }
const make = (t) => new Node(t);
Object.assign(globalThis, { Node, document: { createElement: make, createElementNS: (_, t) => make(t) } });
const { room, trails } = await import("../web/room.js");
const { signIn } = await import("../web/views.js");
const words = (n) => (n instanceof Node ? n.kids.map(words).join(" ") : String(n));

test("the cards are hidden from screen readers, and the browser does not explain the form in its own way", () => {
  assert.equal(room().attrs["aria-hidden"], "true");
  const all = (n) => (n instanceof Node ? [n, ...n.kids.flatMap(all)] : []);
  assert.ok("novalidate" in all(signIn()).find((n) => n.name === "form").attrs);
});

test("a wrong code is explained in text, next to a field that says so", () => {
  const all = (n) => (n instanceof Node ? [n, ...n.kids.flatMap(all)] : []), page = all(signIn("This code is wrong"));
  const field = page.find((n) => n.attrs.id === "code"), said = page.find((n) => n.attrs.id === "code-error");
  assert.equal(field.attrs["aria-invalid"], "true");
  assert.equal(field.attrs["aria-describedby"], "code-error");
  assert.equal(said.attrs.role, "alert");
  assert.match(words(said), /wrong/);
});

test("a dotted line has three rows and stays between its ends", () => {
  const [dots] = trails([[[0, 0], [140, 0]]]);
  assert.equal(dots.length, 30);
  assert.ok(dots.every(([x, y]) => x >= 0 && x < 140 && Math.abs(y) <= 13));
});
