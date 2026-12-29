// Text must be readable on every surface it is used on, in both themes (WCAG 2.2, AA).
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

const css = readFileSync(new URL("../web/style.css", import.meta.url), "utf8"), tokens = {};
for (const [, name, light, dark] of css.matchAll(/--([\w-]+): light-dark\((#\w{6}), (#\w{6})\)/g)) tokens[name] = [light, dark];
const lum = (hex) => [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255).map((c) => (c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4)).reduce((s, c, i) => s + c * [0.2126, 0.7152, 0.0722][i], 0);
const ratio = (a, b) => { const [x, y] = [lum(a), lum(b)].sort((p, q) => q - p); return (x + 0.05) / (y + 0.05); };

const text = { "on-accent": ["accent"], "on-night": ["night"], "night-mid": ["night"], ink: ["frame", "box", "bg", "raised", "sunk", "warn-tint", "bad-tint", "add", "del"], mid: ["frame", "bg", "raised", "sunk", "warn-tint", "bad-tint"], dim: ["frame", "bg", "raised", "sunk", "warn-tint", "add", "del"], blue: ["frame", "bg", "sunk"], ok: ["frame", "bg", "raised", "sunk"], warn: ["frame", "bg", "sunk", "raised", "warn-tint"], bad: ["frame", "bg", "raised", "sunk", "bad-tint"], bg: ["ink", "bad"] };
const shapes = { fill: ["bg", "box"], "warn-fill": ["bg"], "bad-fill": ["bg", "box"], edge: ["bg", "raised"], ink: ["bg", "box"], blue: ["bg", "raised"] };

test("text and shapes have enough contrast in both themes", () => {
  const low = [];
  for (const [set, min] of [[text, 4.5], [shapes, 3]]) for (const [fg, on] of Object.entries(set)) for (const bg of on) ["light", "dark"].forEach((theme, i) => {
    assert.ok(tokens[fg] && tokens[bg], `${fg} on ${bg}`);
    const r = ratio(tokens[fg][i], tokens[bg][i]);
    if (r < min) low.push(`${fg} on ${bg}, ${theme}: ${r.toFixed(2)}, needs ${min}`);
  });
  assert.deepEqual(low, []);
});

test("colours are set in one place", () => {
  const rest = css.slice(css.indexOf(":root[data-theme=light]"));
  assert.deepEqual(rest.match(/#[0-9a-f]{3,8}\b(?=[;, )])|rgba?\(/gi) ?? [], []);
});
