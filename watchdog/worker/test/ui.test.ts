import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { createApp, type App } from "../src/app.js";
import { ingest, newState, sign, view, type Payload } from "../src/core.js";
import type { Saved, Store } from "../src/store.js";

const vec = JSON.parse(readFileSync(new URL("../../testdata/view-vector.json", import.meta.url), "utf8"));

describe("dashboard view (shared with Go)", () => {
  it("matches testdata/view-vector.json", () => {
    const st = newState(vec.machine.id);
    for (const h of vec.heartbeats) ingest(vec.machine, st, h.hb as Payload, h.now);
    const got = [view(vec.machine, undefined, vec.now), view(vec.machine, st, vec.now)];
    expect(JSON.parse(JSON.stringify(got))).toEqual(vec.expect);
  });
});

const SECRET = "worker-ui-secret-1234";
const PASS = "correct-horse-battery-stäple";
const NOW = 1_800_000_000;

function app(env: Record<string, string> = {}): App {
  let saved: Saved | null = null;
  const store: Store = { load: async () => saved, save: async (data) => { saved = { data, version: "1" }; return true; } };
  return createApp({ MACHINE_M1: JSON.stringify({ id: "m1", secret: SECRET, interval_s: 3600 }), DIGEST_WEEKDAY: "off", ...env }, store, () => NOW);
}
const basic = (u: string, p: string) => ({ authorization: "Basic " + Buffer.from(`${u}:${p}`).toString("base64") });
const get = (a: App, path: string, headers: Record<string, string> = {}) => a.fetch(new Request("https://wd.test" + path, { headers }));

describe("dashboard", () => {
  it("is off without UI_PASSWORD", async () => {
    const r = await get(app(), "/");
    expect(r.status).toBe(200);
    expect(await r.text()).not.toContain("<html");
    expect((await get(app(), "/api/dashboard", basic("admin", PASS))).status).toBe(404);
  });

  it("requires the right credentials", async () => {
    const a = app({ UI_PASSWORD: PASS });
    const body = JSON.stringify({ ts: NOW, status: "ok", bytes_added: 10, snapshot_count: 2, repo_size: 99, error: "<b>x</b>" });
    const hb = await a.fetch(new Request("https://wd.test/hb/m1", { method: "POST", body, headers: { "x-sentinel-sig": await sign(body, SECRET) } }));
    expect(hb.status).toBe(200);

    for (const path of ["/", "/api/dashboard"]) {
      for (const h of [{}, basic("admin", "wrong"), basic("root", PASS), basic("admin", PASS + "x"), { authorization: "Basic !!!" }]) {
        const r = await get(a, path, h);
        expect(r.status, `${path} ${JSON.stringify(h)}`).toBe(401);
        // The page makes the browser ask, or asks itself with its form. Its
        // requests must not open a second prompt.
        const text = await r.text();
        expect(/^Basic /.test(r.headers.get("www-authenticate") ?? "")).toBe(path === "/");
        expect(text.includes('<form id="login"')).toBe(path === "/");
        expect(r.headers.get("content-security-policy")).toContain("form-action 'none'");
        expect(text).not.toContain("m1");
      }
    }

    const page = await get(a, "/", basic("admin", PASS));
    expect(page.status).toBe(200);
    expect(page.headers.get("content-security-policy")).toContain("frame-ancestors 'none'");
    expect(await page.text()).toContain("<title>Sentinel watchdog</title>");

    const api = await get(a, "/api/dashboard", basic("admin", PASS));
    expect(api.status).toBe(200);
    const text = await api.text();
    expect(text).not.toContain(SECRET);
    const d = JSON.parse(text);
    expect(d.ok).toBe(true);
    expect(d.machines[0]).toMatchObject({ id: "m1", state: "ok", history: [{ status: "ok", bytes_added: 10 }] });

    const custom = app({ UI_PASSWORD: PASS, UI_USERNAME: "sky" });
    expect((await get(custom, "/", basic("sky", PASS))).status).toBe(200);
    expect((await get(custom, "/", basic("admin", PASS))).status).toBe(401);
    expect((await get(a, "/status")).status).toBe(200); // stays public
  });
});
