// Markdown for agent messages. parse() returns plain data, render() builds DOM nodes from it. There is
// no HTML path at all: tags in the source are text, images are never loaded, and links are limited to
// http and https.
import { h } from "./dom.js";

const MAX_DEPTH = 5;

/** Returns the normalized URL, or null if it must not become a link. */
export function safeUrl(raw) {
  try {
    const u = new URL(raw);
    return (u.protocol === "https:" || u.protocol === "http:") && !u.username && !u.password ? u.href : null;
  } catch { return null; }
}

const fence = /^ {0,3}(`{3,}|~{3,})\s*([\w+#.-]*)[^`]*$/;
const heading = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const bullet = /^( {0,8})([-*+]|\d{1,9}[.)])\s+(.*)$/;
const rule = /^ {0,3}([-*_])(?:\s*\1){2,}\s*$/;
const divider = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/;

const cells = (line) => line.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map((c) => c.trim());

export function parse(source, depth = 0) {
  const lines = source.replaceAll("\r\n", "\n").split("\n"), out = [];
  let para = [];
  const flush = () => { if (para.length) out.push({ type: "p", inline: inline(para.join("\n")) }); para = []; };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    let m;
    if ((m = fence.exec(line))) {
      flush();
      const body = [];
      while (++i < lines.length && !(lines[i].trim().startsWith(m[1]) && lines[i].trim().replaceAll(m[1][0], "") === "")) body.push(lines[i]);
      out.push({ type: "code", lang: m[2], text: body.join("\n") });
    } else if (!line.trim()) {
      flush();
    } else if ((m = heading.exec(line))) {
      flush();
      out.push({ type: "h", level: m[1].length, inline: inline(m[2]) });
    } else if (rule.test(line)) {
      flush();
      out.push({ type: "hr" });
    } else if (/^ {0,3}>/.test(line) && depth < MAX_DEPTH) {
      flush();
      const body = [];
      for (; i < lines.length && /^ {0,3}>/.test(lines[i]); i++) body.push(lines[i].replace(/^ {0,3}> ?/, ""));
      i--;
      out.push({ type: "quote", blocks: parse(body.join("\n"), depth + 1) });
    } else if ((m = bullet.exec(line)) && depth < MAX_DEPTH) {
      flush();
      const ordered = /\d/.test(m[2]), indent = m[1].length, items = [];
      for (; i < lines.length; i++) {
        const b = bullet.exec(lines[i]);
        if (b && b[1].length <= indent + 1) {
          if (/\d/.test(b[2]) !== ordered) break;
          items.push([b[3]]);
        } else if (items.length && (/^\s{2,}\S/.test(lines[i]) || (!lines[i].trim() && /^\s{2,}\S/.test(lines[i + 1] ?? "")))) {
          items.at(-1).push(lines[i].replace(/^ {1,4}/, ""));
        } else break;
      }
      i--;
      out.push({ type: "list", ordered, start: ordered ? parseInt(m[2], 10) : 1, items: items.map((x) => parse(x.join("\n"), depth + 1)) });
    } else if (line.includes("|") && divider.test(lines[i + 1] ?? "") && (lines[i + 1] ?? "").includes("-")) {
      flush();
      const head = cells(line), align = cells(lines[i + 1]).map((c) => (/^:.*:$/.test(c) ? "center" : c.endsWith(":") ? "end" : "start")), rows = [];
      for (i += 2; i < lines.length && lines[i].includes("|") && lines[i].trim(); i++) rows.push(cells(lines[i]));
      i--;
      out.push({ type: "table", head: head.map(inline), align, rows: rows.map((r) => head.map((_, k) => inline(r[k] ?? ""))) });
    } else para.push(line);
  }
  flush();
  return out;
}

export function inline(text, depth = 0) {
  const out = [], unclosed = new Set(); // marks with no closing partner ahead; never search for them again
  const lastLink = Math.min(text.lastIndexOf("]("), text.lastIndexOf(")")); // no link can start after this
  let plain = "";
  const push = (node) => { if (plain) out.push({ type: "text", text: plain }); plain = ""; if (node) out.push(node); };
  for (let i = 0; i < text.length;) {
    const c = text[i];
    if (c === "\\" && /[\\`*_{}[\]()#+\-.!|<>~]/.test(text[i + 1] ?? "")) { plain += text[i + 1]; i += 2; continue; }
    if (c === "`") {
      let n = 1;
      while (text[i + n] === "`") n++;
      const mark = "`".repeat(n), end = unclosed.has(mark) ? -1 : text.indexOf(mark, i + n);
      if (end < 0) unclosed.add(mark);
      if (end > 0) { push({ type: "code", text: text.slice(i + n, end).replace(/^ (.*) $/s, "$1") }); i = end + n; } else { plain += mark; i += n; }
      continue;
    }
    if (depth < MAX_DEPTH && i < lastLink && (c === "[" || (c === "!" && text[i + 1] === "["))) {
      const m = /^!?\[([^\]\n]{0,1000})\]\(\s*<?([^\s<>)]{1,2000})>?(?:\s+"[^"\n]{0,300}")?\s*\)/.exec(text.slice(i, i + 3500));
      if (m) {
        const url = safeUrl(m[2]);
        // Images are shown as links, because fetching one tells a stranger what was read and when.
        if (url) push({ type: "link", url, image: c === "!", inline: inline(m[1] || m[2], depth + 1) });
        else plain += `${m[1]} (${m[2]})`;
        i += m[0].length;
        continue;
      }
    }
    if (depth < MAX_DEPTH && (c === "*" || c === "_" || c === "~")) {
      const mark = text[i + 1] === c ? c + c : c === "~" ? null : c;
      const before = text[i - 1] ?? " ", after = text[i + (mark?.length ?? 1)] ?? " ";
      if (mark && !unclosed.has(mark) && !/\s/.test(after) && !(c === "_" && /\w/.test(before))) {
        let end = text.indexOf(mark, i + mark.length + 1);
        while (end > 0 && (/\s/.test(text[end - 1]) || (mark.length === 1 && text[end + 1] === c) || (c === "_" && /\w/.test(text[end + mark.length] ?? "")))) end = text.indexOf(mark, end + (mark.length === 1 && text[end + 1] === c ? 2 : 1));
        if (end > 0) {
          push({ type: mark === "~~" ? "del" : mark.length === 2 ? "strong" : "em", inline: inline(text.slice(i + mark.length, end), depth + 1) });
          i = end + mark.length;
          continue;
        }
        unclosed.add(mark);
      }
    }
    if (c === "h" && !/\w/.test(text[i - 1] ?? " ")) {
      const m = /^https?:\/\/[^\s<>"'`)\]]{1,2000}/.exec(text.slice(i, i + 2100)), url = m && safeUrl(m[0].replace(/[.,;:!?]+$/, ""));
      if (url) { const shown = m[0].replace(/[.,;:!?]+$/, ""); push({ type: "link", url, inline: [{ type: "text", text: shown }] }); i += shown.length; continue; }
    }
    plain += c;
    i++;
  }
  push();
  return out;
}

const drawInline = (nodes) => nodes.map((n) => {
  switch (n.type) {
    case "text": return n.text;
    case "code": return h("code", [n.text]);
    case "link": return h("a", { href: n.url, target: "_blank", rel: "noopener noreferrer nofollow", title: n.url }, n.image && "Image: ", drawInline(n.inline));
    default: return h(n.type, drawInline(n.inline));
  }
});

const draw = (b) => {
  switch (b.type) {
    case "h": return h(`h${Math.min(6, b.level + 2)}`, drawInline(b.inline));
    case "hr": return h("hr");
    case "code": return codeBlock(b.text, b.lang);
    case "quote": return h("blockquote", b.blocks.map(draw));
    case "list": return h(b.ordered ? "ol" : "ul", { start: b.ordered && b.start !== 1 ? b.start : null },
      b.items.map((it) => h("li", it.length === 1 && it[0].type === "p" ? drawInline(it[0].inline) : it.map(draw))));
    case "table": return h("div.table-wrap", { tabindex: 0 }, h("table", h("thead", h("tr", b.head.map((c, k) => h(`th.${b.align[k] ?? "start"}`, drawInline(c))))),
      h("tbody", b.rows.map((r) => h("tr", r.map((c, k) => h(`td.${b.align[k] ?? "start"}`, drawInline(c))))))));
    default: return h("p", drawInline(b.inline));
  }
};

export const codeBlock = (text, lang) => h("div.code", h("div.code-head", h("span", lang || "code"), h("button.small.quiet", { type: "button", "data-do": "copy" }, "Copy")), h("pre", { tabindex: 0 }, h("code", [text])));

export const render = (source) => h("div.md", parse(source).map(draw));
