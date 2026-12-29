// What the watchdog has to do on every host. The test files next to this one run
// it on the platform's own local runtime or storage.
import { setTimeout as sleep } from "node:timers/promises";
import { afterAll, beforeAll, expect, it } from "vitest";
import { sign } from "../../src/core.js";
import { fakeTelegram, type FakeTelegram } from "../telegram.js";

export interface Host {
  request(path: string, init?: RequestInit): Promise<Response>;
  /** What the platform's scheduler does. */
  schedule(): Promise<void>;
  /** A new process on the same storage. */
  restart(): Promise<void>;
  stop(): Promise<void>;
}

const SECRET = "host-test-secret-123";
const PASSWORD = "host-test-password-123";
const FLEET = ["m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8"];

export function contract(start: (env: Record<string, string>) => Promise<Host>): void {
  let tg: FakeTelegram;
  let host: Host;

  beforeAll(async () => {
    tg = await fakeTelegram();
    const env: Record<string, string> = {
      TELEGRAM_API: tg.url, TELEGRAM_TOKEN: "T", TELEGRAM_CHAT_IDS: "42", DIGEST_WEEKDAY: "off", UI_PASSWORD: PASSWORD,
      MACHINE_QUICK: JSON.stringify({ id: "quick", secret: SECRET, interval_s: 1, grace_s: 1 }),
      MACHINES: FLEET.map((id) => "swd1_" + Buffer.from(JSON.stringify({ u: "https://x", i: id, s: SECRET, n: 3600 })).toString("base64url")).join(","),
    };
    host = await start(env);
  }, 60_000);
  afterAll(async () => {
    await host?.stop();
    await tg.close();
  });

  const started = Math.floor(Date.now() / 1000);
  async function beat(id: string, { ts = started, error = "", secret = SECRET } = {}): Promise<number> {
    const body = JSON.stringify({ ts, status: "ok", snapshot_count: 1, error });
    const res = await host.request(`/hb/${id}`, { method: "POST", body, headers: { "x-sentinel-sig": await sign(body, secret) } });
    await res.text();
    return res.status;
  }
  const states = async () => {
    const { machines } = (await (await host.request("/status")).json()) as { machines: { id: string; state: string }[] };
    return Object.fromEntries(machines.map((m) => [m.id, m.state]));
  };
  const fleetOK = Object.fromEntries(FLEET.map((id) => [id, "ok"]));

  it("takes heartbeats at the same time and announces itself once", async () => {
    expect(await Promise.all(FLEET.map((id) => beat(id)))).toEqual(FLEET.map(() => 200));
    expect(await states()).toEqual({ ...fleetOK, quick: "unknown" });
    expect(tg.kinds()).toEqual(["started"]);
  });

  it("refuses bad heartbeats", async () => {
    expect(await beat("m1")).toBe(409);
    expect(await beat("m1", { ts: started + 1, secret: "someone-elses-secret" })).toBe(401);
    expect(await beat("m1", { ts: started + 1, error: "x".repeat(20_000) })).toBe(400);
    expect(await beat("ghost")).toBe(401);
  });

  it("keeps its state when the process is replaced", async () => {
    await host.restart();
    expect(await states()).toEqual({ ...fleetOK, quick: "unknown" });
    expect(await beat("m1")).toBe(409);
    expect(await beat("m1", { ts: started + 1 })).toBe(200);
  }, 30_000);

  it("reports a silent machine when the scheduler calls", async () => {
    expect(await beat("quick")).toBe(200);
    await sleep(4100); // 2 x interval + grace
    await host.schedule();
    expect(tg.kinds()).toEqual(["overdue"]);
    expect((await host.request("/status")).status).toBe(503);
    await host.schedule();
    expect(tg.kinds()).toEqual([]);
  }, 30_000);

  it("answers on every path", async () => {
    const auth = { authorization: "Basic " + btoa("admin:" + PASSWORD) };
    for (const [path, status, content, headers] of [
      ["/healthz", 200, /^ok$/m],
      ["/nothing/here", 404, /^not found$/m],
      ["/tick", 200, /^{"ok":true}$/],
      ["/", 401, /<form id="login"/],
      ["/", 200, /<title>Sentinel watchdog</, auth],
      ["/api/dashboard", 401, /^unauthorized$/m],
      ["/api/dashboard", 200, /"id":"m8"/, auth],
    ] as [string, number, RegExp, Record<string, string>?][]) {
      const res = await host.request(path, { headers });
      expect(res.status, path).toBe(status);
      expect(await res.text(), path).toMatch(content);
      expect(res.headers.has("www-authenticate"), path).toBe(path === "/" && status === 401);
    }
    expect((await host.request("/status", { method: "HEAD" })).status).toBe(503);
  });
}
