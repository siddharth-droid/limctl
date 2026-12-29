// Decides what is worth a browser notification. The text never holds prompts, commands, paths or titles:
// it can appear on a lock screen. A notification only opens the page; nothing can be approved from it.
import { providerName, windowName } from "./format.js";

const sameWindow = (a, b) => Math.abs(a - b) <= 6e4; // providers move a reset time by a few seconds

/** Follows limits against a level. `memory` maps a limit to the reset time of the window it was announced for;
    it outlives the page, so that a reload or a second tab repeats nothing. */
export function limitNews(quotas, level, memory, now = Date.now()) {
  const news = [];
  for (const q of quotas) {
    const key = `${q.provider}:${q.account}:${q.bucket}:${q.window}`, resets = Date.parse(q.resets_at ?? ""), told = memory[key];
    const name = `${providerName(q.provider)}'s ${windowName(q).toLowerCase()} limit`;
    const over = q.used_percent !== null && q.lower_percent == null && q.used_percent >= level && !q.reset_passed && !(resets <= now);
    if (told !== undefined && !(over && (Number.isNaN(resets) || sameWindow(told, resets)))) {
      if (now >= told || !Number.isNaN(resets) && resets > told + 6e4) { // that window is over
        delete memory[key];
        news.push({ key: `reset:${key}:${told}`, title: "Limit reset", body: `${name} has reset.`, href: "#/overview" });
      }
    }
    if (over && !Number.isNaN(resets) && memory[key] === undefined) {
      memory[key] = resets;
      news.push({ key: `limit:${key}:${resets}`, title: "Limit warning", body: `${name} has reached ${level}%.`, href: "#/overview" });
    }
  }
  return news;
}

export class Notices {
  #known = null; // keys already handled; null until the first look, which only sets the baseline

  /** New approval requests since the last call, and the keys that ended. */
  next(o) {
    const now = new Map();
    for (const a of o.approvals) now.set(`approval:${a.id}`, { title: "Approval needed", body: `${providerName(a.provider)} is waiting for your decision.`, href: `#/sessions/${a.session_id}` });
    const before = this.#known;
    this.#known = new Set(now.keys());
    if (!before) return { fresh: [], ended: [] };
    return { fresh: [...now].filter(([k]) => !before.has(k)).map(([key, n]) => ({ key, ...n })), ended: [...before].filter((k) => !now.has(k)) };
  }
}

const LEVEL = "limctl-notify-level", TOLD = "limctl-notify-told", DEFAULT = 80;
export const level = () => { const n = Number(globalThis.localStorage?.getItem(LEVEL)); return n >= 1 && n <= 100 ? n : DEFAULT; };
export function setLevel(n) {
  localStorage.setItem(LEVEL, String(n));
  localStorage.removeItem(TOLD); // another level is a new question
  settled = false;
  return level();
}
const memory = () => { try { return JSON.parse(localStorage.getItem(TOLD)) ?? {}; } catch { return {}; } };
let settled = false; // whether what was already over the level when notifications began has been noted

const KEY = "limctl-notify", shown = new Map(), notices = new Notices();
const supported = () => "Notification" in globalThis;

export const state = () => (!supported() ? "unsupported" : Notification.permission === "denied" ? "blocked" : localStorage.getItem(KEY) === "on" && Notification.permission === "granted" ? "on" : "off");

export async function toggle() {
  if (state() === "on") { localStorage.removeItem(KEY); localStorage.removeItem(TOLD); return; }
  settled = false;
  if (supported() && await Notification.requestPermission() === "granted") localStorage.setItem(KEY, "on");
}

/** The browser cannot tell whether the system hides its notifications, so let the person see for themselves. */
export function test() {
  if (state() !== "on") return;
  const note = new Notification("limctl test", { body: "Notifications work.", tag: `test:${Date.now()}` });
  note.onclick = () => { focus(); note.close(); };
}

export function look(overview) {
  const { fresh, ended } = notices.next(overview);
  for (const k of ended) { shown.get(k)?.close(); shown.delete(k); }
  if (state() !== "on") return;
  const first = !settled && localStorage.getItem(TOLD) === null, told = memory();
  const limits = limitNews(overview.quotas, level(), told);
  localStorage.setItem(TOLD, JSON.stringify(told));
  settled = true;
  if (document.hasFocus()) return; // someone looking at the page can see it already
  for (const n of first ? fresh : [...fresh, ...limits]) {
    const note = new Notification(n.title, { body: n.body, tag: n.key }); // the tag keeps several tabs from repeating it
    note.onclick = () => { focus(); location.hash = n.href; note.close(); };
    shown.set(n.key, note);
  }
}
