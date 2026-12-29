// Serves a copy of the dashboard with made-up data, one state per port:
//   node server.mjs [WEB_FOLDER] [FIRST_PORT]
// It is for looking at the page only. Nothing it answers comes from an agent, an account or this computer.
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
import { extname, join, normalize } from "node:path";
import { fileURLToPath } from "node:url";
import * as data from "./data.mjs";

const here = fileURLToPath(new URL(".", import.meta.url)), web = process.argv[2] ?? join(here, "../../web"), first = Number(process.argv[3] ?? 7740);
const base = JSON.parse(await readFile(join(here, "base.json"), "utf8"));
export const scenarios = ["managed", "managed-hard", "managed-empty", "observer", "observer-hard", "observer-empty", "loading", "disconnected"];
const types = { ".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml", ".json": "application/json" };
const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"; // the same as the real one

const serve = (name) => async (req, res) => {
  const url = new URL(req.url, "http://localhost"), path = url.pathname.replace(/^\/api\/v1/, "");
  res.setHeader("Content-Security-Policy", csp); res.setHeader("Cache-Control", "no-store"); res.setHeader("X-Content-Type-Options", "nosniff");
  const json = (v, code = 200) => { res.writeHead(code, { "Content-Type": "application/json" }); res.end(JSON.stringify(v)); };
  const fail = (code, message) => json({ error: { code: "mock", message } }, code);
  if (!url.pathname.startsWith("/api/")) {
    const file = normalize(url.pathname === "/" ? "/index.html" : url.pathname);
    const from = file.replaceAll("\\", "/").startsWith("/mock/") ? join(here, "..") : web; // design mockups import the same data
    try { const b = await readFile(join(from, file)); res.writeHead(200, { "Content-Type": types[extname(file)] ?? "text/plain" }); res.end(b); } catch { res.writeHead(404); res.end("not found"); }
    return;
  }
  let body = ""; for await (const c of req) body += c; body = body ? JSON.parse(body) : {};
  if (path === "/login") return /^DEMO/i.test(body.code) ? json({ token: "mock", expires_at: "" }) : fail(401, "This code is wrong, used or expired");
  if (name === "loading") { if (path === "/events") { res.writeHead(200, { "Content-Type": "text/event-stream" }); res.write(": hello\n\n"); } return; } // never answers
  if (name === "disconnected") return req.socket.destroy();
  const o = data.overview(name, base), id = path.split("/")[2], s = o.sessions.find((x) => x.id === id), a = o.approvals.find((x) => x.id === id);
  const stream = (text) => { res.writeHead(200, { "Content-Type": "text/event-stream" }); res.write(text); const t = setInterval(() => res.write(": beat\n\n"), 15e3); req.on("close", () => clearInterval(t)); };
  if (path === "/overview") return json(o);
  if (path === "/quotas/history") return json(data.history(o.quotas));
  if (path === "/events") return stream("event: changed\ndata: {}\n\n");
  if (path.startsWith("/approvals/")) return !a ? fail(409, "This request is no longer pending") : path.endsWith("/review") ? json({ confirm: "mock" }) : json({ status: "done" });
  if (path.startsWith("/sessions/") && !s) return fail(404, "no such session");
  if (path.endsWith("/conversation/stream")) return stream(`event: conversation\ndata: ${JSON.stringify({ reset: true, trimmed: name.endsWith("hard"), saved: false, patches: data.conversation(id).map((item, i) => ({ id: `${id}:${i}`, item: { id: `${id}:${i}`, status: "complete", ...item } })) })}\n\n`);
  if (path.endsWith("/files/diff")) return json({ diff: data.invoiceDiff, clipped: false });
  if (path.endsWith("/files")) return json(data.files(id));
  if (req.method === "GET" && s) return json(data.detail(s));
  return json({ status: "done", id: "s_invoice" }); // every action is accepted and changes nothing
};

scenarios.forEach((name, i) => createServer(serve(name)).listen(first + i, "127.0.0.1", () => console.log(`${name.padEnd(16)} http://localhost:${first + i}/`)));
