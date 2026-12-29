// From the sign-in page into the program, once: the room goes out of focus, and the page comes into focus part by part.
const curve = "cubic-bezier(.23, 1, .32, 1)", away = 420, first = 140, step = 55, each = 480;
const parts = ".top, .side, .page > :not(.limits, .sr), .limits > :not(.chart), .band, .session > *";

/** Calls `paint`, which must put the new page into `root` at once. The page can be used from then on: what moves lies above it and takes no clicks. */
export function enter(root, paint) {
  const gate = root.querySelector(".gate");
  if (!gate || matchMedia("(prefers-reduced-motion: reduce)").matches) { paint(); return; }
  const veil = document.createElement("div");
  veil.className = "leaving";
  veil.inert = true;
  root.replaceChildren();
  paint();
  if (!root.querySelector(".shell")) return; // limctl stopped in this moment: there is nothing to arrive at
  veil.append(gate);
  document.body.append(veil);
  veil.animate([{ opacity: 1, filter: "blur(0)", transform: "none" }, { opacity: 0, filter: "blur(16px)", transform: "scale(1.04)" }], { duration: away, easing: "ease-in-out", fill: "forwards" })
    .finished.catch(() => {}).then(() => veil.remove());
  [...root.querySelectorAll(parts)].filter((el) => el.getBoundingClientRect().top < innerHeight).slice(0, 12).forEach((el, i) => {
    // The bar at the top only fades: on a phone the menu at the bottom belongs to it, and a filter would pull it up.
    const from = el.matches(".top") ? { opacity: 0 } : { opacity: 0, filter: "blur(12px)", transform: "translateY(12px)" };
    el.animate([from, el.matches(".top") ? { opacity: 1 } : { opacity: 1, filter: "blur(0)", transform: "none" }], { duration: each, delay: first + i * step, easing: curve, fill: "backwards" });
  });
}
