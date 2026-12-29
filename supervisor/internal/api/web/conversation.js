// One session's conversation, kept in sync with the server's stream. Content is held only for the
// session on screen and dropped when another is opened.
import { h, morph } from "./dom.js";
import { diffCount, diffView } from "./diff.js";
import { time as clock } from "./format.js";
import { render as markdown } from "./markdown.js";
import { icon, pathView, status as tag } from "./ui.js";

const toolState = { waiting: ["Waiting for you", "ask"], running: ["Running", "work"], requested: ["Requested", "work"], succeeded: ["Done", "ok"], failed: ["Failed", "bad"], denied: ["Declined", "warn"], unknown: ["Unknown", "warn"], cancelled: ["Unknown", "warn"] };
export const fileState = { proposed: ["Proposed", "work"], applied: ["Applied", "ok"], declined: ["Declined", "warn"], failed: ["Failed", "bad"], unknown: ["Unknown", "warn"] };

/** `/bin/bash -lc 'cmd'` reads better as `cmd`, when that is certain to be the same thing. */
export const shownCommand = (s) => /^\/bin\/(?:ba)?sh -lc '([^'\\]*)'$/.exec(s)?.[1] ?? /^\/bin\/(?:ba)?sh -lc ([\w./-]+)$/.exec(s)?.[1] ?? s;

const short = (path, root) => (root && path.startsWith(`${root}/`) ? path.slice(root.length + 1) : path);
const verb = { read: "Read", create: "Create", modify: "Edit", delete: "Delete" };

const noteText = {
  runs_later: "Files were changed that run code, or steer agents, when you use them. Look at them before you build, commit, open tasks or start an agent here:",
  conflict: "Not applied, because these changed in the project while the command ran. Your version was kept:",
  failed: "Not applied, because of an error:",
  not_kept: "Not kept, because programs on this computer act on these files by themselves:",
};

const pictures = { Command: "term", Bash: "term", Read: "file", Grep: "search", Glob: "search" };

function toolCard(item, root, agent) {
  const t = item.tool, changed = (t.files ?? []).filter((f) => f.action !== "read"), text = shownCommand(t.input ?? ""), line = short(text, root).split("\n")[0];
  const name = changed.length ? verb[changed[0].action] : t.name, done = t.status === "succeeded";
  return h("details.tool", { open: changed.length > 0 },
    h("summary", icon(changed.length ? "edit" : pictures[t.name] ?? "tool"), h("b", name),
      changed.length === 1 ? pathView(short(changed[0].path, root)) : changed.length ? h("span", `${changed.length} files`) : t.files?.length === 1 ? pathView(short(t.files[0].path, root)) : h("code.cut", { title: line }, line),
      h("span.grow"), changed.length > 0 && diffCount(changed.map((f) => f.diff).join("\n")), t.exit_code !== undefined && t.exit_code !== 0 && h("small", `exit ${t.exit_code}`), t.notes?.length > 0 && tag(["Check files", "warn"]),
      // A finished step stays quiet. Anything else says so in words and colour.
      done ? h("small.done", icon("check"), "Done") : tag(toolState[t.status] ?? [t.status, "warn"])),
    h("div.tool-body",
      (t.notes ?? []).map((n) => h("p.note", `${noteText[n.kind] ?? n.kind} `, n.paths.slice(0, 100).map((p, i) => [i > 0 && ", ", h("code", p)]), n.paths.length > 100 && ` and ${n.paths.length - 100} more`)),
      changed.length === 0 && (text.includes("\n") || text.length > 80) && h("pre", { tabindex: 0 }, text),
      changed.map((f) => h("div.file", (changed.length > 1 || f.move_path || f.state !== "applied") && h("p", h("code", short(f.path, root)), f.move_path && [" moved to ", h("code", short(f.move_path, root))], " ", tag(fileState[f.state])), f.diff && diffView(f.diff))),
      t.output ? [t.output_clipped && h("p.dim", "Long output: the middle was left out."), h("pre.output", { tabindex: 0 }, t.output)] : changed.length === 0 && h("p.dim", t.status === "running" ? "No output yet." : "No output."),
      t.status === "unknown" && h("p.dim", `${agent} never reported how this ended.`)));
}

function content(item, root, agent) {
  switch (item.kind) {
    case "user": return [h("h3", "You"), h("div.plain", item.text)];
    case "tool": return toolCard(item, root, agent);
    case "notice": return h("div.problem", { role: "status" }, h("h3", "Problem"), h("div.plain", item.text));
    default: return [h("h3", agent), markdown(item.text ?? ""), item.clipped && h("p.dim", "This message was too long to keep in full."), item.status === "interrupted" && h("p.cut-off", tag(["Interrupted before it finished", "warn"]))];
  }
}

const kindOf = { user: "user", tool: "step", notice: "notice" };
const draw = (item, root, agent) => h(`article.entry.${kindOf[item.kind] ?? "agent"}${item.status === "streaming" ? ".streaming" : ""}`, { "data-key": item.id },
  h("time", { datetime: item.at }, item.at && clock(item.at)), h("div.entry-body", content(item, root, agent)));

export class Conversation {
  constructor(id, { agent, root, open, onState }) {
    Object.assign(this, { id, agent, root, open, onState, items: new Map(), nodes: new Map(), dirty: new Set(), info: { saved: false, trimmed: false, loaded: false }, abort: new AbortController() });
    this.el = h("div.messages", { "data-keep": "conversation", "data-key": `conversation-${id}`, role: "log", "aria-label": "Conversation", tabindex: 0 });
    this.pinned = true;
    this.el.addEventListener("scroll", () => { this.pinned = this.el.scrollHeight - this.el.scrollTop - this.el.clientHeight < 60; });
    this.run();
  }

  close() { this.closed = true; this.abort.abort(); this.items.clear(); this.nodes.clear(); this.el.replaceChildren(); }

  async run() {
    for (let delay = 500; !this.closed; delay = Math.min(delay * 2, 8000)) {
      try {
        const res = await this.open(`/sessions/${encodeURIComponent(this.id)}/conversation/stream`, this.abort.signal);
        if (res) { await this.read(res); delay = 500; }
      } catch { /* reconnect below */ }
      if (!this.closed) await new Promise((r) => setTimeout(r, delay));
    }
  }

  async read(res) {
    const reader = res.body.getReader(), decoder = new TextDecoder();
    for (let buffer = ""; ;) {
      const { done, value } = await reader.read();
      if (done || this.closed) return;
      buffer += decoder.decode(value, { stream: true });
      const parts = buffer.split("\n\n");
      buffer = parts.pop();
      for (const p of parts) if (p.startsWith("event: conversation\n")) this.apply(JSON.parse(p.slice(p.indexOf("data: ") + 6)));
    }
  }

  apply(u) {
    if (u.reset) { this.items.clear(); this.nodes.forEach((n) => n.remove()); this.nodes.clear(); }
    for (const id of u.gone ?? []) { this.items.delete(id); this.nodes.get(id)?.remove(); this.nodes.delete(id); }
    for (const p of u.patches) {
      if (p.item) this.items.set(p.id, p.item);
      else {
        const it = this.items.get(p.id);
        if (!it) continue;
        it.text = (it.text ?? "") + (p.text ?? "");
        if (p.output) it.tool.output = (it.tool.output ?? "") + p.output;
      }
      this.dirty.add(p.id);
    }
    this.info = { saved: u.saved, trimmed: u.trimmed, loaded: true };
    if (!this.frame) this.frame = requestAnimationFrame(() => { this.frame = null; this.flush(); });
  }

  flush() {
    if (this.closed) return;
    for (const id of this.dirty) {
      const item = this.items.get(id);
      if (!item) continue;
      const next = draw(item, this.root, this.agent), old = this.nodes.get(id);
      if (old) morph(old, next); else { this.nodes.set(id, next); this.el.append(next); }
    }
    this.dirty.clear();
    this.onState();
    this.settle();
  }

  /** Keeps the newest message in view, unless the user scrolled up to read. */
  settle() { if (this.pinned) this.el.scrollTop = this.el.scrollHeight; }

  /** Files this agent reported, newest state per path. */
  files() {
    const out = new Map();
    for (const it of this.items.values()) {
      for (const f of it.tool?.files ?? []) {
        const e = out.get(f.path) ?? { path: f.path, read: false, changes: [] };
        if (f.action === "read") e.read ||= f.state === "applied"; else e.changes.push(f);
        out.set(f.path, e);
      }
    }
    return [...out.values()];
  }
}
