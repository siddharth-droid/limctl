// The top of the page: limits on one line of time, as in the program, but an hour passes in five seconds. All made up.
const HOUR = 36e5, SPAN = 5, SPEED = 12 * 60; // milliseconds of the picture for each one of the visitor
const lanes = [
  { name: "Claude Code", place: "WSL", from: -3.4, idle: .7, ends: [.86, .58, .97, .41] },
  { name: "Codex", place: "Windows", from: -1.3, idle: 1.4, ends: [.37, .72, .29, .55] },
  { name: "Antigravity", place: "Windows", from: -4.5, idle: 1.1, ends: [.64, .33, .83, .48] },
  { name: "Claude Code", place: "Windows", from: -2.2, idle: .4, ends: [.93, .46, .69, .78] },
];
const ink = "#f3f1ee", amber = "#ffb84d", red = "#ff6a5c", DOT = 6, STEP = 8, ROWS = 5;
const tone = (u) => (u >= .95 ? red : u >= .8 ? amber : ink);

/** The window number n of a lane: when it starts, in hours, and how much of it is used in the end. */
export const part = (lane, n) => ({ start: lane.from + n * (SPAN + lane.idle), end: lane.ends[((n % 4) + 4) % 4] });
/** How much is used `h` hours after the picture began. Work comes in bursts, so it does not grow evenly. */
export function used(p, h) {
  const t = Math.min(1, Math.max(0, (h - p.start) / SPAN));
  return p.end * Math.min(1, t * 1.15 + .035 * Math.sin(t * 21) * (t < .85 ? 1 : 0));
}
/** What a lane says at this hour: its open window, or none between two of them. */
export function at(lane, h) {
  const n = Math.floor((h - lane.from) / (SPAN + lane.idle)), p = part(lane, n);
  return h < p.start + SPAN ? { used: used(p, h), left: p.start + SPAN - h } : { used: 0, left: null };
}

const el = (tag, cls, text) => Object.assign(document.createElement(tag), { className: cls, textContent: text ?? "" });
const clock = (ms) => new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });

export function timeline(box) {
  const canvas = box.querySelector("canvas"), x = canvas.getContext("2d"), said = box.querySelector(".said"), hours = box.querySelector(".hours"), began = Date.now(), calm = matchMedia("(prefers-reduced-motion: reduce)");
  const rows = lanes.map((l) => { const r = el("div", "lane"), n = el("div", "lane-name"), v = el("div", "lane-value"), b = el("b", ""), s = el("small", ""); n.append(el("strong", "", l.name), el("small", "", l.place)); v.append(b, s); r.append(n, v); box.querySelector(".lanes").append(r); return { b, s }; });
  let w = 0, h = 0, hour = 96, now = 0, laneH = 0, passed = 0, last = 0, second = -1, visible = true;
  const size = () => {
    const d = Math.min(2, devicePixelRatio || 1); w = canvas.clientWidth; h = canvas.clientHeight; canvas.width = w * d; canvas.height = h * d; x.setTransform(d, 0, 0, d, 0, 0);
    hour = w > 900 ? Math.max(96, w / 14) : 56; now = Math.round(w * (w > 900 ? .6 : .5) / STEP) * STEP; laneH = h / lanes.length; box.style.setProperty("--now", `${now}px`); second = -1; draw();
  };
  // One small tile for each colour, repeated: a bar is then one or two rectangles and not hundreds.
  const tiles = new Map(), tile = (color) => {
    if (!tiles.has(color)) { const t = document.createElement("canvas"); t.width = t.height = STEP * 2; const c = t.getContext("2d"); c.fillStyle = color; c.fillRect(0, 0, DOT * 2, DOT * 2); const p = x.createPattern(t, "repeat"); p.setTransform(new DOMMatrix([.5, 0, 0, .5, 0, 0])); tiles.set(color, p); }
    return tiles.get(color);
  };
  const dots = (from, to, top, color, alpha) => {
    const a = Math.max(0, Math.ceil(from / STEP)) * STEP, b = Math.min(w, Math.floor((to - DOT) / STEP) * STEP + STEP); // whole dots only
    x.fillStyle = tile(color); x.globalAlpha = alpha;
    for (const [l, r] of [[a, Math.min(b, now - STEP)], [Math.max(a, now + STEP), b]]) if (r > l) x.fillRect(l, top, r - l, ROWS * STEP); // room for the line
  };
  function draw() {
    x.clearRect(0, 0, w, h);
    lanes.forEach((lane, i) => {
      const top = Math.round((i * laneH + (laneH - ROWS * STEP) / 2 + (w > 900 ? 0 : 16)) / STEP) * STEP, first = Math.floor((passed - now / hour - lane.from) / (SPAN + lane.idle));
      for (let n = first; n < first + 6; n++) {
        const p = part(lane, n), a = now + (p.start - passed) * hour, b = a + SPAN * hour, open = passed >= p.start && passed < p.start + SPAN;
        if (a > w || b < 0) continue;
        const u = passed < p.start ? 0 : used(p, passed);
        dots(a, b, top, "#ffffff", open ? .17 : .09);
        if (u > 0) dots(a, a + u * SPAN * hour, top, open ? tone(u) : ink, open ? .96 : .26);
      }
    });
    x.globalAlpha = 1;
    const tick = Math.floor(passed * 60 / 4);
    if (tick !== second) { second = tick; words(); }
    for (const t of hours.children) { const off = (Number(t.dataset.at) - passed) * hour; t.style.transform = `translateX(${now + off}px) translateX(-50%)`; t.style.opacity = Math.min(1, Math.max(0, (Math.abs(off) - 56) / 24)); }
  }
  function words() {
    const all = lanes.map((l) => at(l, passed)), best = all.reduce((b, v, i) => (v.used < all[b].used ? i : b), 0);
    all.forEach((v, i) => { rows[i].b.textContent = `${Math.round(v.used * 100)}%`; rows[i].b.style.color = v.used >= .8 ? tone(v.used) : ""; rows[i].s.textContent = v.left === null ? "used, just reset" : `used, ${w > 900 ? "resets in " : ""}${Math.floor(v.left)}h ${String(Math.floor(v.left % 1 * 60)).padStart(2, "0")}m${w > 900 ? "" : " left"}`; });
    const twice = lanes.filter((l) => l.name === lanes[best].name).length > 1, text = `${lanes[best].name}${twice ? ` (${lanes[best].place})` : ""} has the most room`;
    if (said.textContent !== text) { said.textContent = text; if (!calm.matches) said.animate([{ opacity: 0, transform: "translateY(8px)" }, { opacity: 1, transform: "none" }], { duration: 500, easing: "cubic-bezier(.22, 1, .36, 1)" }); }
    const begin = new Date(began); const off = begin.getMinutes() / 60 + begin.getSeconds() / 3600, left = Math.floor(passed - now / hour) - 1, right = Math.ceil(passed + (w - now) / hour) + 1, every = w > 900 ? 2 : 3, want = [];
    for (let k = left; k <= right; k++) if ((begin.getHours() + k + 2400) % every === 0) want.push(k - off);
    const have = new Map([...hours.children].map((t) => [t.dataset.at, t])), keep = new Set(want.map(String));
    for (const [k, t] of have) if (!keep.has(k)) t.remove();
    for (const k of keep) if (!have.has(k)) { const t = el("span", "", clock(began + Number(k) * HOUR)); t.dataset.at = k; hours.append(t); }
  }
  new ResizeObserver(size).observe(canvas); size();
  new IntersectionObserver(([e]) => { visible = e.isIntersecting; }).observe(box);
  requestAnimationFrame(function frame(t) {
    requestAnimationFrame(frame);
    const step = Math.min(100, t - last); last = t;
    if (!visible || calm.matches) return;
    passed += step * SPEED / HOUR; draw();
  });
}
