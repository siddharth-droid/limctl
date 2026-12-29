import { room, start } from "./room.js";

const hero = document.querySelector(".hero"), el = room(), calm = matchMedia("(prefers-reduced-motion: reduce)").matches, all = (s) => [...document.querySelectorAll(s)];
if (hero) { hero.prepend(el); start(el); }

for (const b of all(".code button")) b.addEventListener("click", async () => {
  try { await navigator.clipboard.writeText(b.nextElementSibling.textContent); b.textContent = "Copied"; } catch { b.textContent = "Select it"; }
  setTimeout(() => { b.textContent = "Copy"; }, 1600);
});

// Sections rise once. Without this script, or with reduced motion, everything is simply there.
if (!calm) {
  const seen = new IntersectionObserver((list) => { for (const e of list) if (e.isIntersecting) { e.target.classList.add("in"); seen.unobserve(e.target); } }, { rootMargin: "0px 0px -10% 0px" });
  for (const x of all("main > section:not(.say) > .head, .show .frame, .why article, .two, .install li, .questions > div:last-child, .last > *")) { x.dataset.rise = ""; seen.observe(x); }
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
