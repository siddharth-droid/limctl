// Unified diff display. Line numbers come from the hunk headers; colour is never the only signal.
import { h } from "./dom.js";

const MAX_LINES = 2000;

export function diffView(text) {
  if (!text) return h("p.dim", "No text to compare.");
  const lines = text.replace(/\n$/, "").split("\n"), rows = [];
  let a = null, b = null;
  for (const line of lines.slice(0, MAX_LINES)) {
    const hunk = /^@@ -(\d+)(?:,\d+)? \+(\d+)/.exec(line);
    if (hunk) { [a, b] = [Number(hunk[1]), Number(hunk[2])]; rows.push(h("tr.hunk", h("td", { colspan: 4 }, line))); continue; }
    if (line.startsWith("@@")) { a = b = null; continue; } // position not known yet
    if (line.startsWith("\\")) { rows.push(h("tr.hunk", h("td", { colspan: 4 }, line.slice(2)))); continue; }
    const kind = line[0] === "+" ? "add" : line[0] === "-" ? "del" : "same";
    rows.push(h(`tr.${kind}`,
      h("td.n", kind === "add" || a === null ? "" : a++), h("td.n", kind === "del" || b === null ? "" : b++),
      h("td.s", { "aria-label": { add: "added", del: "removed", same: null }[kind] }, kind === "same" ? "" : line[0]), h("td.t", line.slice(1))));
  }
  if (lines.length > MAX_LINES) rows.push(h("tr.hunk", h("td", { colspan: 4 }, `${lines.length - MAX_LINES} more lines not shown`)));
  return h("div.diff", { tabindex: 0 }, h("table", h("tbody", rows)));
}

export function diffCount(text) {
  let add = 0, del = 0;
  for (const l of (text ?? "").split("\n")) if (l[0] === "+") add++; else if (l[0] === "-") del++;
  return h("span.count-lines", add > 0 && h("ins", `+${add}`), del > 0 && h("del", `−${del}`));
}
