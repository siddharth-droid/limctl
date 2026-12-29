// The small parts every page is made of.
import { h } from "./dom.js";

// Drawn for limctl on a 16 by 16 grid, one stroke width. Icons are never the only label.
const shapes = {
  check: "M3 8.5l3 3 7-7", arrow: "M1.5 8h13M10 3.5L14.5 8 10 12.5", x: "M4 4l8 8M12 4l-8 8", plus: "M8 3v10M3 8h10", chevron: "M6 3.5L10.5 8 6 12.5", back: "M10 3.5L5.5 8 10 12.5", menu: "M2.5 4.5h11M2.5 8h11M2.5 11.5h11", help: "M5.8 6a2.2 2.2 0 114 1.3c-.9.9-1.8 1.2-1.8 2.4M8 12.2v.3",
  grid: "M2.5 2.5h4.5v4.5H2.5zM9 2.5h4.5v4.5H9zM2.5 9h4.5v4.5H2.5zM9 9h4.5v4.5H9z", eye: "M1.5 8S4 3.7 8 3.7 14.5 8 14.5 8 12 12.3 8 12.3 1.5 8 1.5 8M8 6.2a1.8 1.8 0 100 3.6 1.8 1.8 0 000-3.6", inbox: "M2 9l2-6h8l2 6v4H2zM2 9h3.5l1 1.8h3L10.5 9H14", box: "M8 1.8l5.5 3v6.4L8 14.2l-5.5-3V4.8zM2.5 4.8L8 7.8l5.5-3M8 7.8v6.4",
  sliders: "M2.5 5h6M11.5 5h2M2.5 11h2M7.5 11h6M10 3.2v3.6M6 9.2v3.6", refresh: "M13 8a5 5 0 11-1.5-3.6M13 2.2v3h-3", file: "M4 1.8h5L12.2 5v9.2H4zM9 1.8V5h3.2", edit: "M3 13l.6-2.7L10.8 3 13 5.2l-7.3 7.2z", term: "M2 3h12v10H2zM4.5 6l2 2-2 2M8.5 10.2h3", search: "M7 2.5a4.5 4.5 0 100 9 4.5 4.5 0 000-9M10.3 10.3L14 14", tool: "M8 5.8a2.2 2.2 0 100 4.4 2.2 2.2 0 000-4.4M8 1.8v1.8M8 12.4v1.8M1.8 8h1.8M12.4 8h1.8", stop: "M4 4h8v8H4z",
  auto: "M8 2.5a5.5 5.5 0 100 11 5.5 5.5 0 000-11M8 2.5v11M8 5l4.6.2M8 8h5.4M8 11l4.4-.2", light: "M8 5.2a2.8 2.8 0 100 5.6 2.8 2.8 0 000-5.6M8 1.5v1.2M8 13.3v1.2M1.5 8h1.2M13.3 8h1.2M3.4 3.4l.9.9M11.7 11.7l.9.9M3.4 12.6l.9-.9M11.7 4.3l.9-.9", dark: "M13 9.6A5.5 5.5 0 016.4 3a5.5 5.5 0 106.6 6.6z", out: "M9.5 3H3v10h6.5M7 8h7M11.5 5.5L14 8l-2.5 2.5",
};
export const icon = (name) => h("svg.icon", { viewBox: "0 0 16 16", width: 16, height: 16, "aria-hidden": "true" }, h("path", { d: shapes[name] }));

/** A state, always as a word. The mark in front has its own shape per tone, so colour is never the only sign. */
export const status = ([text, tone]) => h(`span.status.${tone}`, h("i", { "aria-hidden": "true" }), h("span", text));

/** A button that shows only an icon. Its name is read out, and shown on hover and focus. */
export const iconButton = (name, label, props) => h("button.icon-button", { type: "button", "aria-label": label, "data-tip": label, ...props }, icon(name));

/** Explanations wait here. Warnings and the age of data do not belong in it. */
export const more = (key, label, ...body) => h("details.more", { "data-key": key }, h("summary", icon("chevron"), label), h("div.more-body", body));

/** A path whose folder is cut before its name is. */
export function pathView(path) {
  const at = Math.max(path.lastIndexOf("/"), path.lastIndexOf("\\")) + 1;
  return h("code.path", { title: path }, at > 0 && h("span.dir", h("bdi", path.slice(0, at))), h("span.name", path.slice(at)));
}

export const command = (text) => h("span.copy-line", h("code", text), h("button.small", { type: "button", "data-do": "copy-text", "data-arg": text }, "Copy"));

/** The one line that says someone is needed. It stands above everything else on a page. */
export const needsYou = (text, detail, link) => h("p.needs", status([text, "ask"]), h("span.grow", detail), link);

/** Two letters for each provider, so that a row can be found without reading. Not their logos. */
export const badge = (id) => h("span.badge", { "aria-hidden": "true" }, { "claude-code": "Cl", codex: "Cx", antigravity: "Ag" }[id] ?? "?");

export const empty = (title, text, action) => h("div.empty", h("b", title), text && h("p", text), action);

/** Grey shapes of what is coming. It appears after a moment, so that a quick answer shows nothing. */
export const skeleton = (rows, label) => h("div.skeleton", { role: "status" }, h("span.sr", label), Array.from({ length: rows }, () => h("i", { "aria-hidden": "true" })));
