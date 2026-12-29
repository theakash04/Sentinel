// The watchdog without its host: it applies heartbeats, runs the checks, delivers
// the alerts and answers HTTP requests. It mirrors the Go packages service and
// server (watchdog/internal). Everything it knows is in the store, and everything
// it does is finished when a call returns, so it doesn't matter whether the host
// keeps the process or stops it after every request.
//
//   POST /hb/:machine    signed heartbeat from an agent
//   GET  /status         JSON; 503 if any machine is overdue or failing
//   GET  /tick, POST     run the checks now
//   GET  /healthz        liveness
//   GET  /               read-only dashboard, if UI_PASSWORD is set
//   GET  /api/dashboard  its data

import { ConfigError, fromBase64, readSettings, type Env, type Settings } from "./config.js";
import {
  MAX_BODY_BYTES, check, claim, heartbeat, loadState, queue, settle, status, verify, view,
  type Alert, type MachineConfig, type MachineState, type Message, type State,
} from "./core.js";
import type { Store } from "./store.js";
import { UI_CSP, UI_HTML } from "./ui_html.js";

const CHECK_EVERY_S = 60; // anyone may trigger a check, but not more often
const SEND_BUDGET_MS = 8000; // for all messages of one call; agents wait 15 s for an answer
const MAX_ATTEMPTS = 8; // when other instances keep saving first

export interface App {
  /** Answers a request. path is for hosts that change the URL on the way. */
  fetch(req: Request, path?: string): Promise<Response>;
  /** Runs every dead-man timer and the digest, and sends the alerts that are waiting. */
  check(): Promise<void>;
}

type Change = (s: State, now: number) => Alert[];

/** Why a heartbeat was refused. */
class Rejected extends Error {}

export function createApp(env: Env, store: Store, clock: () => number = () => Date.now() / 1000): App {
  const now = () => Math.floor(clock());
  let settings: Settings | undefined;
  let lastCheck = 0;

  // Read on first use, so that a mistake can be reported in the response.
  function config(): Settings {
    if (!settings) {
      settings = readSettings(env);
      for (const w of settings.warnings) console.error("config:", w);
    }
    return settings;
  }

  // Changes the state, checks every machine, and sends what is due.
  async function run(change: Change = () => []): Promise<void> {
    const cfg = config();
    lastCheck = now();
    let alerts: Alert[] = [];
    let due: Message[] = [];
    await update((s, t) => {
      alerts = [...change(s, t), ...check(s, cfg, t)];
      queue(s, cfg, alerts, t);
      due = claim(s, t);
    });
    for (const a of alerts) console.warn("alert:", a.kind, a.machine);
    await deliver(due);
  }

  // Loads the state, applies change and saves the result. If another instance
  // saved in the meantime, it starts over with the newer state.
  async function update(change: (s: State, now: number) => void): Promise<void> {
    const cfg = config();
    for (let attempt = 1; ; attempt++) {
      const saved = await store.load();
      const t = now();
      const { state, alerts } = loadState(saved?.data, cfg, t);
      const before = JSON.stringify(state);
      queue(state, cfg, alerts, t);
      change(state, t);
      const after = JSON.stringify(state);
      if (after === before || (await store.save(after, saved?.version ?? null))) return;
      if (attempt === MAX_ATTEMPTS) throw new Error("other instances keep changing the state");
      await new Promise((done) => setTimeout(done, Math.random() * (25 << attempt)));
    }
  }

  // Sends claimed messages and records the outcome. It runs before the response
  // goes out, because most hosts stop the process right after.
  async function deliver(msgs: Message[]): Promise<void> {
    if (msgs.length === 0) return;
    const signal = AbortSignal.timeout(SEND_BUDGET_MS);
    const delivered = new Map<number, boolean>();
    for (const m of msgs) {
      if (signal.aborted) break; // the rest is tried again when its claim expires
      const problem = await sendTelegram(config().telegram, m, signal);
      if (problem) console.error("telegram delivery failed, will retry:", problem);
      delivered.set(m.id, !problem);
    }
    try {
      await update((s, t) => delivered.forEach((ok, id) => settle(s, id, ok, t)));
    } catch (e) {
      console.error("could not record sent alerts; they may arrive twice:", e);
    }
  }

  async function overview<T>(row: (m: MachineConfig, st: MachineState | undefined, now: number) => T) {
    const cfg = config();
    const saved = await store.load();
    const t = now();
    const { state } = loadState(saved?.data, cfg, t);
    const bad = cfg.machines.some((m) => ["overdue", "failing"].includes(status(m, state.machines[m.id], t).state));
    return { ok: !bad, now: t, machines: cfg.machines.map((m) => row(m, state.machines[m.id], t)) };
  }

  async function receive(req: Request, id: string): Promise<Response> {
    const mc = config().machines.find((m) => m.id === id);
    if (!mc) throw new Rejected("bad_signature"); // don't reveal which ids exist
    // everything but the replay check first: strangers never reach the storage
    const res = await verify(await readBody(req), mc.secret, req.headers.get("x-sentinel-sig") ?? "", now(), 0);
    if (!res.ok) throw new Rejected(res.error);
    await run((s, t) => {
      if (res.payload.ts <= (s.machines[id]?.last_ts ?? 0)) throw new Rejected("replay");
      return heartbeat(s, mc, res.payload, t);
    });
    console.log("heartbeat:", id, res.payload.status);
    return json({ ok: true });
  }

  // An uptime monitor on /status or /tick is enough to keep the checks running.
  async function checkIfDue(): Promise<void> {
    if (now() - lastCheck >= CHECK_EVERY_S) await run();
  }

  async function page(req: Request): Promise<Response> {
    const { ui } = config();
    if (!ui) return text("Sentinel watchdog. POST /hb/:machine, GET /status");
    const headers = { ...UI_HEADERS, "content-type": "text/html; charset=utf-8" };
    if (await authorized(req, ui)) return new Response(UI_HTML, { headers });
    // This makes the browser ask for the password. If it doesn't, because the
    // user cancelled, the page asks. It holds no data itself.
    return new Response(UI_HTML, {
      status: 401, headers: { ...headers, "www-authenticate": 'Basic realm="Sentinel watchdog", charset="UTF-8"' },
    });
  }

  async function dashboard(req: Request): Promise<Response> {
    const { ui } = config();
    if (!ui) return text("not found", 404);
    if (!(await authorized(req, ui))) return text("unauthorized", 401, UI_HEADERS); // no challenge: the page has a form
    return json(await overview(view), 200, UI_HEADERS);
  }

  async function route(req: Request, path: string): Promise<Response> {
    config(); // with a broken configuration nothing works, and every answer says so
    const read = req.method === "GET" || req.method === "HEAD";
    if (req.method === "POST" && path.startsWith("/hb/")) return receive(req, path.slice(4));
    if (path === "/tick" && (read || req.method === "POST")) { // schedulers differ in what they can send
      await checkIfDue();
      return json({ ok: true });
    }
    if (read) {
      switch (path) {
        case "/status": {
          await checkIfDue();
          const s = await overview(status);
          return json(s, s.ok ? 200 : 503);
        }
        case "/healthz": return text("ok");
        case "/": return page(req);
        case "/api/dashboard": return dashboard(req);
      }
    }
    return text("not found", 404);
  }

  return {
    check: () => run(),
    async fetch(req, path = new URL(req.url).pathname) {
      let res: Response;
      try {
        res = await route(req, path);
      } catch (e) {
        if (e instanceof Rejected) {
          console.warn("heartbeat rejected:", e.message);
          res = text(e.message, e.message === "bad_signature" ? 401 : e.message === "replay" ? 409 : 400);
        } else if (e instanceof ConfigError) {
          console.error("config:", e.message);
          res = text("configuration error: " + e.message, 500);
        } else {
          console.error("storage:", e);
          res = text("storage error", 500); // the agent tries again
        }
      }
      return req.method === "HEAD" ? new Response(null, res) : res;
    },
  };
}

// Sends one message. Returns what went wrong; never the URL, it contains the token.
async function sendTelegram(tg: Settings["telegram"], m: Message, signal: AbortSignal): Promise<string> {
  try {
    const r = await fetch(`${tg.api}/bot${tg.token}/sendMessage`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        chat_id: m.chat, text: m.text.slice(0, 4000), disable_notification: m.silent === true, disable_web_page_preview: true,
      }),
      signal,
    });
    const reply = (await r.json()) as { ok?: boolean; description?: string };
    return r.ok && reply.ok ? "" : `HTTP ${r.status} ${reply.description ?? ""}`;
  } catch {
    return signal.aborted ? "no answer in time" : "no usable answer";
  }
}

// Reads one byte more than the rules accept, whatever the sender claims.
async function readBody(req: Request): Promise<Uint8Array<ArrayBuffer>> {
  const buf = new Uint8Array(MAX_BODY_BYTES + 1);
  let n = 0;
  const reader = req.body?.getReader();
  while (reader && n < buf.length) {
    const { done, value } = await reader.read();
    if (done) break;
    const part = value.subarray(0, buf.length - n);
    buf.set(part, n);
    n += part.length;
  }
  if (n === buf.length) await reader?.cancel();
  return buf.slice(0, n);
}

const text = (body: string, status = 200, headers: Record<string, string> = {}): Response =>
  new Response(body + "\n", { status, headers: { "content-type": "text/plain; charset=utf-8", ...headers } });

const json = (body: unknown, status = 200, headers: Record<string, string> = {}): Response =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json", "cache-control": "no-store", ...headers } });

const UI_HEADERS: Record<string, string> = {
  "content-security-policy": UI_CSP,
  "x-frame-options": "DENY",
  "x-content-type-options": "nosniff",
  "referrer-policy": "no-referrer",
  "cache-control": "no-store",
};

const sha256 = async (s: string): Promise<Uint8Array> =>
  new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(s)));

// Checks HTTP Basic credentials in constant time (compares SHA-256 digests).
async function authorized(req: Request, ui: NonNullable<Settings["ui"]>): Promise<boolean> {
  const h = req.headers.get("authorization") ?? "";
  if (!h.toLowerCase().startsWith("basic ")) return false;
  let sent = "";
  try {
    sent = fromBase64(h.slice(6).trim());
  } catch { /* not base64: wrong like any other password */ }
  const [a, b] = await Promise.all([sha256(sent), sha256(`${ui.username}:${ui.password}`)]);
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a[i] ^ b[i];
  if (diff !== 0) console.warn("dashboard login failed");
  return diff === 0;
}
