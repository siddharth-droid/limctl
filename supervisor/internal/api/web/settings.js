// Settings of this browser and of the supervisor. An observer shows the two that concern it on its only page.
import { h } from "./dom.js";
import { command, more, status } from "./ui.js";

const row = (key, title, text, control, ...below) => h("div.setting", { "data-key": key }, h("div.setting-line", h("div.grow", h("b", { id: `set-${key}` }, title), text && h("p", text)), control), below);
const toggle = (key, action, on, off) => h("input.switch", { type: "checkbox", role: "switch", "data-do": action, checked: on, disabled: off, "aria-labelledby": `set-${key}` });

/** Reading Claude Code's own status of sessions started elsewhere. */
export function detection(o) {
  const x = o.external;
  return row("claude-status", "Read status and folder from Claude Code", "Shows whether its sessions are busy, idle or waiting for you.", toggle("claude-status", "claude-status", x.claude_status),
    x.claude_status && !x.claude_asked && x.agents.some((a) => a.provider === "claude-code") && h("p.dim", { role: "status" }, "Asking Claude Code. The first answer can take half a minute on a busy computer."),
    x.claude_status && x.claude_error && h("p.error", x.claude_error),
    more("claude-status-more", "Learn more", h("p", "Runs ", h("code", "claude agents --json"), " every 15 to 60 seconds, less often when the computer is busy. It changes no settings and starts no model. Session names are discarded, because Claude derives them from prompts. Codex and Antigravity offer nothing comparable for sessions already running.")));
}

export function notifications({ overview: o, notify, tested, level }) {
  const off = notify === "unsupported" || notify === "blocked";
  return h("section.settings", { "data-key": "notifications" }, h("h2", "Notifications"),
    row("notify", "Notify me in this browser", { on: "On, while this page is open but not in front.", off: "Off. They come while this page is open but not in front.", blocked: "Blocked in the browser's site settings.", unsupported: "This browser does not offer them." }[notify], toggle("notify", "notify", notify === "on", off),
      notify === "on" && h("div.row", h("button.small", { type: "button", "data-do": "notify-test" }, "Send a test")),
      notify === "on" && tested && h("p.dim", { role: "status" }, "Nothing appeared? Your system may be hiding them. On Windows, open Settings, System, Notifications, and check that notifications are on, your browser is on, and Do not disturb is off.")),
    row("level", "Warn when a limit reaches", "And again when that limit has reset.", h("select", { "data-do-change": "notify-level", "aria-labelledby": "set-level" }, [50, 60, 70, 80, 90, 95].map((n) => h("option", { value: n, selected: n === level }, `${n}% used`))),
      more("notify-more", "Learn more", h("p", `Each limit is announced once per window. ${o.observer_only ? "" : "Approval requests are announced too. "}Notifications show no prompts, commands or folders. When the page is closed, nothing is sent.`))));
}

const themes = [["auto", "Automatic"], ["light", "Light"], ["dark", "Dark"]];

export function settings(state) {
  const { overview: o } = state;
  return [
    h("h1", "Settings"),
    h("section.settings", { "data-key": "look" }, h("h2", "Appearance"),
      row("theme", "Theme", null, h("div.segments", { role: "group", "aria-labelledby": "set-theme" }, themes.map(([id, name]) => h("button", { type: "button", "data-do": "set-theme", "data-arg": id, "aria-pressed": String(state.theme === id) }, name)))),
      row("keys", "Keyboard shortcuts", null, h("button.small", { type: "button", "data-do": "help" }, "Show", h("kbd", "?")))),
    notifications(state),
    h("section.settings", { "data-key": "talk" }, h("h2", "Conversations"),
      row("save", "Save new conversations on this computer", "They stay in one local file, with recognisable secrets removed. Anything else is stored as written.", toggle("save", "save-default", o.preferences.save_conversations),
        !o.preferences.save_conversations && h("p.dim", "Off: conversations are kept in memory only, and disappear when the supervisor stops."))),
    h("section.settings", { "data-key": "detect" }, h("h2", "Agents started elsewhere"), detection(o)),
    h("section.settings", { "data-key": "browser" }, h("h2", "This browser"), row("out", "Sign out", h("span", "Get a new code with ", h("code", `limctl login${o.demo ? " --demo" : ""}`), "."), h("button.small", { type: "button", "data-do": "sign-out" }, "Sign out"))),
    h("p.version", `limctl ${o.version}`),
  ];
}
