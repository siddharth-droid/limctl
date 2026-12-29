// Tiny rendering layer. Text is always inserted as text nodes, never parsed as HTML, because most of
// it originates from agents.

const SVG = "http://www.w3.org/2000/svg";
const svgTags = new Set(["svg", "rect", "line", "path", "text"]);

/** h("p.note", {title: "x"}, "text", child, [more]) */
export function h(spec, props, ...children) {
  const [tag, ...classes] = spec.split(".");
  const el = svgTags.has(tag) ? document.createElementNS(SVG, tag) : document.createElement(tag);
  if (classes.length) el.setAttribute("class", classes.join(" "));
  if (props !== null && (typeof props !== "object" || props instanceof Node || Array.isArray(props))) {
    children.unshift(props);
    props = null;
  }
  for (const [k, v] of Object.entries(props ?? {})) {
    if (v !== null && v !== undefined && v !== false) el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat(Infinity)) {
    if (c !== null && c !== undefined && c !== false && c !== "") el.append(c instanceof Node ? c : String(c));
  }
  return el;
}

const alike = (a, b) => a.nodeType === b.nodeType && a.nodeName === b.nodeName && a.dataset?.key === b.dataset?.key;

/** Updates `from` in place to match `to`, keeping focus, scroll position and typed text. */
export function morph(from, to) {
  if (!alike(from, to)) {
    from.replaceWith(to);
    return;
  }
  if (from.dataset?.keep) return; // looked after by its own module
  if (from.nodeType === Node.TEXT_NODE) {
    if (from.data !== to.data) from.data = to.data;
    return;
  }
  for (const { name } of [...from.attributes]) {
    if (!to.hasAttribute(name) && !(name === "open" && from.nodeName === "DETAILS")) from.removeAttribute(name);
  }
  for (const { name, value } of [...to.attributes]) {
    if (from.getAttribute(name) !== value) from.setAttribute(name, value);
  }
  if (from.type === "checkbox") from.checked = to.hasAttribute("checked");

  // Pair children by key, or by kind and order when they have none, so that inserting or removing one
  // leaves its neighbours alone. Pairing by position alone would rebuild everything after it, and
  // lose what the user is typing there.
  const left = [...from.childNodes], next = [...to.childNodes];
  const pairs = next.map((n) => {
    const i = left.findIndex((o) => alike(o, n));
    return i < 0 ? null : left.splice(i, 1)[0];
  });
  left.forEach((o) => o.remove()); // first, so that surviving nodes need not move and lose focus
  let at = from.firstChild;
  next.forEach((n, i) => {
    const old = pairs[i];
    if (!old) { from.insertBefore(n, at); return; }
    if (old === at) at = at.nextSibling; else from.insertBefore(old, at);
    morph(old, n);
  });
}
