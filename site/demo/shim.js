// The program's own page, without the program: every request is answered here, from made-up data. Nothing leaves this tab.
import * as data from "./data.mjs";

const scene = new URLSearchParams(location.search).get("scene") ?? "observer", base = await (await fetch("base.json")).json(), real = window.fetch.bind(window), gone = new Set();
for (const [k, v] of [["limctl-token", "demo"], ["limctl-theme", "dark"]]) try { localStorage.setItem(k, v); } catch { /* it still works, after a sign-in */ }
const json = (v, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
const stream = (text, signal) => new Response(new ReadableStream({ start(c) { c.enqueue(new TextEncoder().encode(text)); signal?.addEventListener("abort", () => { try { c.close(); } catch { /* closed already */ } }); } }), { headers: { "Content-Type": "text/event-stream" } });
const now = () => { const o = data.overview(scene, base); o.demo = false; o.approvals = o.approvals.filter((a) => !gone.has(a.id)); o.attention = o.attention.filter((a) => !gone.has(a.id)); for (const s of o.sessions) if (s.state === "awaiting_approval" && !o.approvals.some((a) => a.session_id === s.id)) s.state = "running"; return o; };

window.fetch = async (url, init = {}) => {
  const path = String(url);
  if (!path.startsWith("/api/v1")) return real(url, init);
  await new Promise((r) => setTimeout(r, 120));
  const p = path.slice(7), id = p.split("/")[2], o = now(), s = o.sessions.find((x) => x.id === id), post = init.method === "POST";
  if (p === "/login") return json({ token: "demo", expires_at: "" });
  if (p === "/overview") return json(o);
  if (p === "/quotas/history") return json(data.history(o.quotas));
  if (p.startsWith("/events")) return stream("event: changed\ndata: {}\n\n", init.signal);
  if (p.startsWith("/quotas/") && post) { await new Promise((r) => setTimeout(r, 1400)); return json({ status: "done" }); }
  if (p.startsWith("/approvals/")) { if (p.endsWith("/review")) return json({ confirm: "demo" }); gone.add(id); return json({ status: "done" }); }
  if (p === "/attention/dismiss") { gone.add(JSON.parse(init.body).id); return json({ status: "done" }); }
  if (p.startsWith("/sessions/") && !s) return json({ error: { code: "demo", message: "no such session" } }, 404);
  if (p.endsWith("/conversation/stream")) return stream(`event: conversation\ndata: ${JSON.stringify({ reset: true, trimmed: false, saved: false, patches: data.conversation(id).map((item, i) => ({ id: `${id}:${i}`, item: { id: `${id}:${i}`, status: "complete", ...item } })) })}\n\n`, init.signal);
  if (p.includes("/files/diff")) return json({ diff: data.invoiceDiff, clipped: false });
  if (p.endsWith("/files")) return json(data.files(id));
  if (!post && s) return json(data.detail(s));
  return json({ status: "done", id: "s_invoice" });
};
await import("./app.js");
if (scene === "observer-hard") { const look = setInterval(() => { const row = document.querySelector(".chart"); if (row) { clearInterval(look); document.querySelector("main").scrollTo(0, row.offsetTop - 24); } }, 100); }
