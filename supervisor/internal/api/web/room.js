// What stands beside the sign-in form: limctl's own cards in a dark room, one of them in focus at a time.
// Everything on them is made up, because nothing is known before signing in.
import { h } from "./dom.js";
import { icon } from "./ui.js";

const FOCUS = 5; // seconds until the next card
const order = [1, 3, 0, 2], camera = [[0, .05], [0, 0], [.03, -.09], [-.25, -.03]]; // which card comes next, and where the camera goes for it
const two = (n) => String(n).padStart(2, "0");
const spinner = () => h("i.dots", Array.from({ length: 8 }, () => h("u")));
const meter = (name, used) => h("div.meter", h("span", name), h("b", `${used}%`), h("canvas.pixels", { width: 270, height: 22, "data-used": used }));
const card = (n, mark, name, place, side, ...body) => h(`div.card.card-${n}`, h("header", h("span.tile", mark), h("div", h("strong", name), h("small", place)), side && h("p", h("b", "Up to date"), side !== true && h("small", side))), body);
const pill = (n, text) => h(`code.pill.pill-${n}`, h("i", "$ "), text);

export const room = () => h("div.room", { "data-key": "room", "data-keep": "room", "aria-hidden": "true" }, h("div.world", h("canvas.ground", { width: 900, height: 900 }),
  card(0, "{}", "Codex", "Windows", true, h("div.meters", meter("5-hour limit", 31), meter("Weekly limit", 52)), h("p.job", spinner(), "Fix the flaky upload test", h("time", { "data-from": 1096 }))),
  card(1, ">_", "Claude Code", "Ubuntu, terminal", "read just now", h("div.meters", meter("5-hour limit", 64), meter("Weekly limit", 86)), h("p.job", spinner(), "Refactor the session store", h("time", { "data-from": 2569 })), h("p.job", icon("check"), "Run every test", h("time", "6m 32s"))),
  h("div.card.card-2", h("span", "Weekly limit resets in"), h("strong", { "data-left": 8073 }), h("canvas.wave", { width: 640, height: 128 })),
  card(3, "!", "Needs your approval", "Claude Code", false, h("code.request", h("i", "$ "), "npm run db:migrate"), h("p.choices", h("span", "Decline"), h("span", "Allow once"))),
  pill(0, "limctl observe"), pill(1, "limctl login")));

/** Dotted lines on the floor, as places along each line with the row they are in. */
export function trails(paths) {
  return paths.map((path) => path.slice(1).flatMap(([c, d], i) => {
    const [a, b] = path[i], long = Math.hypot(c - a, d - b), x = (c - a) / long, y = (d - b) / long;
    return Array.from({ length: Math.floor(long / 14) }, (_, j) => [-1, 0, 1].map((s) => [a + x * j * 14 - y * s * 13, b + y * j * 14 + x * s * 13, s])).flat();
  }));
}
const lines = trails([[[-470, -620], [-470, 560], [-160, 560]], [[330, -700], [330, -60], [520, -60], [520, 620], [-40, 620]], [[-470, -330], [330, -330]]]);

function floor(x, t) {
  x.setTransform(1, 0, 0, 1, 0, 0); x.clearRect(0, 0, 900, 900); x.setTransform(.5, 0, 0, .5, 450, 450);
  x.fillStyle = "#fff"; x.globalAlpha = .16;
  for (let i = -18; i <= 18; i++) for (let j = -18; j <= 18; j++) x.fillRect(i * 48 - 2, j * 48 - 2, 4, 4);
  lines.forEach((dots, k) => dots.forEach(([a, b, s], i) => {
    const behind = (((Math.floor(i / 3) - t * (17 + k * 4)) % 26) + 26) % 26, glow = Math.max(0, 1 - behind / 15);
    x.globalAlpha = s ? .1 + .45 * glow * glow : .18 + .82 * glow;
    x.fillStyle = glow > .25 ? (k === 2 ? "#ff8a5c" : "#7be0c3") : "#fff";
    x.fillRect(a - 4, b - 4, 8, 8);
  }));
}

function bar(x, used, i, t) {
  x.clearRect(0, 0, 270, 22);
  for (let c = 0; c < 45; c++) for (let r = 0; r < 4; r++) {
    const on = c < used / 100 * 45, near = Math.max(0, 1 - Math.abs(c - ((t * 22 + i * 11) % 61)) / 5);
    x.fillStyle = !on ? "#fff" : used >= 80 ? "#ffb84d" : "#f3f1ee"; x.globalAlpha = on ? .62 + .38 * near : .13;
    x.fillRect(c * 6, r * 6, 4, 4);
  }
}

const threshold = [0, 8, 2, 10, 12, 4, 14, 6, 3, 11, 1, 9, 15, 7, 13, 5].map((v) => (v + .5) / 16);
function wave(x, t) {
  x.clearRect(0, 0, 640, 128); x.fillStyle = "#fff3e8";
  for (let r = 0; r < 21; r++) for (let c = 0; c < 107; c++) {
    const u = c / 107, high = .34 + .2 * Math.sin(u * 5 + t * .5) + .13 * Math.sin(u * 13 - t * .8);
    if (((r / 21 - (1 - high)) * 2.1 + .12) * (1 - u * .35) > threshold[(r % 4) * 4 + c % 4]) x.fillRect(c * 6, r * 6, 4, 4);
  }
}

/** Starts the room. It stands still with "reduce motion" and in a hidden tab, and ends when it leaves the page. */
export function start(el) {
  const all = (s) => [...el.querySelectorAll(s)], world = el.querySelector(".world"), cards = all(".card"), set = (k, v) => world.style.setProperty(k, v);
  const ground = el.querySelector(".ground").getContext("2d"), sea = el.querySelector(".wave").getContext("2d"), bars = all(".pixels").map((c) => [c.getContext("2d"), Number(c.dataset.used)]), jobs = all("[data-from]"), left = el.querySelector("[data-left]");
  let second = -1, mx = 0, my = 0, rx = 0, ry = 0, cx = 0, cy = 0, last = 0, time = 0;
  const focus = (n) => cards.forEach((c, i) => c.toggleAttribute("data-sharp", i === n));
  const draw = (t) => {
    floor(ground, t); wave(sea, t); bars.forEach(([x, used], i) => bar(x, used, i, t));
    const s = Math.floor(t);
    if (s === second) return;
    second = s;
    for (const j of jobs) { const v = Number(j.dataset.from) + s; j.textContent = `${Math.floor(v / 60)}m ${two(v % 60)}s`; }
    const v = Math.max(0, Number(left.dataset.left) - s); left.textContent = `${Math.floor(v / 3600)}h ${two(Math.floor(v % 3600 / 60))}m ${two(v % 60)}s`;
  };
  const size = new ResizeObserver(() => { const wide = innerWidth > 900; set("--size", Math.min(el.clientWidth / 820, el.clientHeight / (wide ? 900 : 620)) * (wide ? .79 : .74)); });
  size.observe(el);
  focus(order[0]); draw(0);
  const still = matchMedia("(prefers-reduced-motion: reduce)"), stop = new AbortController();
  addEventListener("pointermove", (e) => { mx = (e.clientX / innerWidth - .5) * 6; my = (e.clientY / innerHeight - .5) * -4; }, { signal: stop.signal });
  requestAnimationFrame(function frame(now) {
    if (!el.isConnected) { size.disconnect(); stop.abort(); return; }
    requestAnimationFrame(frame); // the browser calls this only while the tab is in view
    if (still.matches || now - last < 31) return;
    time += Math.min(.1, (now - last) / 1000); last = now;
    const n = order[Math.floor(time / FOCUS) % 4];
    draw(time); focus(n);
    rx += (mx + Math.sin(time * .45) * 1.6 - rx) * .06; ry += (my + Math.cos(time * .37) * 1.1 - ry) * .06;
    cx += (camera[n][0] * el.clientWidth - cx) * .035; cy += (camera[n][1] * el.clientHeight - cy) * .035;
    set("--turn", `${rx}deg`); set("--tilt", `${ry}deg`); set("--x", `${cx}px`); set("--y", `${cy}px`);
  });
}
