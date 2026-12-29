import { timeline } from "./timeline.js";

const calm = matchMedia("(prefers-reduced-motion: reduce)").matches, all = (s) => [...document.querySelectorAll(s)];
timeline(document.querySelector(".time"));

// The name says what it is short for: once at the start, and again when pointed at.
document.fonts.ready.then(() => { for (const i of all(".mark i")) i.style.setProperty("--w", `${i.scrollWidth}px`); });
const mark = document.querySelector(".bar .mark"); setTimeout(() => mark.classList.remove("open"), calm ? 0 : 2600);

for (const b of all(".code button")) b.addEventListener("click", async () => {
  try { await navigator.clipboard.writeText(b.nextElementSibling.textContent); b.textContent = "Copied"; } catch { b.textContent = "Select it"; }
  setTimeout(() => { b.textContent = "Copy"; }, 1600);
});

// Three things to look at in the running program. Arrow keys move between them, as in any row of tabs.
const tabs = all(".tabs button"), app = document.getElementById("app"), frame = app.querySelector("iframe");
const show = (t) => { for (const x of tabs) { const on = x === t; x.setAttribute("aria-selected", String(on)); x.tabIndex = on ? 0 : -1; } app.setAttribute("aria-labelledby", t.id); const to = `demo/index.html?scene=${t.dataset.scene}`; if (!frame.src.endsWith(to)) frame.src = to; };
tabs.forEach((t, i) => { t.addEventListener("click", () => show(t)); t.addEventListener("keydown", (e) => { const n = { ArrowRight: 1, ArrowLeft: -1 }[e.key]; if (n) { const x = tabs[(i + n + 3) % 3]; x.focus(); show(x); } }); });

// Sections rise once. Without this script, or with reduced motion, everything is simply there.
if (!calm) {
  const seen = new IntersectionObserver((list) => { for (const e of list) if (e.isIntersecting) { e.target.classList.add("in"); seen.unobserve(e.target); } }, { rootMargin: "0px 0px -10% 0px" });
  for (const x of all("main > section:not(.say) > .head, .try .tabs, .try .frame, .two, .ways > div, .questions > div:last-child, .last > *")) { x.dataset.rise = ""; seen.observe(x); }
}

// The sentence lights up word by word as it passes the middle of the window.
const say = document.querySelector(".say p"), words = say.textContent.split(/\s+/).map((w) => Object.assign(document.createElement("span"), { textContent: w }));
say.replaceChildren(...words.flatMap((w) => [w, " "]));
let due = false;
const light = () => { due = false; const r = say.getBoundingClientRect(), p = (innerHeight * .85 - r.top) / (r.height + innerHeight * .3); words.forEach((w, i) => w.classList.toggle("on", calm || p * words.length > i)); };
addEventListener("scroll", () => { if (!due) { due = true; requestAnimationFrame(light); } }, { passive: true });
light();

const links = new Map(all(".links a").map((a) => [a.hash.slice(1), a]));
const here = new IntersectionObserver((list) => { for (const e of list) links.get(e.target.id)?.toggleAttribute("aria-current", e.isIntersecting); }, { rootMargin: "-45% 0px -45% 0px" });
for (const id of links.keys()) here.observe(document.getElementById(id));
