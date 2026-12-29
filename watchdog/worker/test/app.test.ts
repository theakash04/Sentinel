// The TypeScript side of watchdog/internal/{service,server}/*_test.go.
import { afterAll, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { createApp, type App } from "../src/app.js";
import { sign, type Payload } from "../src/core.js";
import type { Saved, Store } from "../src/store.js";
import { fakeTelegram, type FakeTelegram } from "./telegram.js";

const SECRET = "app-test-secret-123";
const MIN = 60;

// A store shared by several instances.
class Memory implements Store {
  saved: Saved | null = null;
  loads = 0;
  delay = 0; // milliseconds before the answer, to provoke conflicts

  async load() {
    this.loads++;
    const s = this.saved;
    if (this.delay) await new Promise((done) => setTimeout(done, this.delay));
    return s;
  }

  async save(data: string, version: string | null) {
    if ((this.saved?.version ?? null) !== version) return false;
    this.saved = { data, version: String(Number(version ?? 0) + 1) };
    return true;
  }
}

let tg: FakeTelegram;
let store: Memory;
let env: Record<string, string>;
let now: number;

beforeAll(async () => void (tg = await fakeTelegram()));
afterAll(() => tg.close());
beforeEach(() => {
  tg.take();
  tg.setDown(false);
  store = new Memory();
  now = 1_800_000_000;
  env = { TELEGRAM_API: tg.url, TELEGRAM_TOKEN: "T", TELEGRAM_CHAT_IDS: "42", DIGEST_WEEKDAY: "off" };
  machines("a");
});

function machines(...ids: string[]) {
  for (const id of ids) env["MACHINE_" + id.toUpperCase()] = JSON.stringify({ id, secret: SECRET, interval_s: 15 * MIN, grace_s: 10 * MIN });
}

/** A new process on the same storage. */
const instance = (s: Store = store): App => createApp(env, s, () => now);

async function beat(app: App, id: string, p: Partial<Payload> = {}, secret = SECRET): Promise<number> {
  const body = JSON.stringify({ ts: now, status: "ok", interval_s: 15 * MIN, snapshot_count: 1, ...p });
  const res = await app.fetch(new Request(`https://wd.test/hb/${id}`, { method: "POST", body, headers: { "x-sentinel-sig": await sign(body, secret) } }));
  return res.status;
}

const get = (app: App, path: string, init: RequestInit = {}) => app.fetch(new Request("https://wd.test" + path, init));

it("answers heartbeats like the Go watchdog", async () => {
  const app = instance();
  expect(await beat(app, "a", {}, "someone-elses-secret")).toBe(401);
  expect(await beat(app, "nobody")).toBe(401);
  expect(await beat(app, "a", { status: "odd" as "ok" })).toBe(400);
  expect(await beat(app, "a", { ts: now + 3600 })).toBe(400);
  expect(await beat(app, "a", { error: "x".repeat(16 * 1024) })).toBe(400);
  expect(store.loads, "none of these may reach the storage").toBe(0);
  expect(await beat(app, "a")).toBe(200);
  expect(await beat(app, "a")).toBe(409);
});

it("doesn't read endless bodies", async () => {
  let sent = 0;
  const body = new ReadableStream({ pull: (c) => { sent += 1024; c.enqueue(new Uint8Array(1024)); } });
  const res = await instance().fetch(new Request("https://wd.test/hb/a", { method: "POST", body, duplex: "half" } as RequestInit));
  expect(res.status).toBe(400);
  expect(sent).toBeLessThan(20 * 1024);
});

it("works on a host that stops the process after every request", async () => {
  await instance().check();
  expect(tg.kinds()).toEqual(["started"]);
  expect(await beat(instance(), "a")).toBe(200);
  for (let i = 0; i < 8; i++) { // 40 minutes: exactly 2 x interval + grace
    now += 5 * MIN;
    await instance().check();
  }
  expect(tg.kinds()).toEqual([]);

  tg.setDown(true); // Telegram is down when the alert is due
  now += 5 * MIN;
  await instance().check();
  now += 5 * MIN;
  await instance().check();
  tg.setDown(false);
  now += 5 * MIN;
  await instance().check();
  expect(tg.kinds(), "late, but not lost").toEqual(["overdue"]);
  now += 5 * MIN;
  await instance().check();
  expect(tg.kinds(), "not repeated").toEqual([]);
  expect(await beat(instance(), "a")).toBe(200);
  expect(tg.kinds()).toEqual(["recovered"]);
});

it("sends an alert again if it crashed before recording it", async () => {
  let saves = 0;
  await instance({
    load: () => store.load(),
    save: async (data, version) => {
      if (++saves > 1) throw new Error("process was killed");
      return store.save(data, version);
    },
  }).check();
  expect(tg.kinds()).toEqual(["started"]);
  now += 30;
  await instance().check();
  expect(tg.kinds(), "nobody else may send it for a minute").toEqual([]);
  now += 31;
  await instance().check();
  expect(tg.kinds()).toEqual(["started"]);
});

it("shares its state between instances: nothing is lost, nothing is sent twice", async () => {
  const ids = ["a", "b", "c", "d", "e", "f"];
  machines(...ids);
  store.delay = 1;
  const apps = [instance(), instance(), instance()];
  expect(await Promise.all(ids.map((id, i) => beat(apps[i % 3], id)))).toEqual(ids.map(() => 200));
  const saved = JSON.parse(store.saved!.data).machines;
  for (const id of ids) expect(saved[id].last_seen, id).toBe(now);
  expect(tg.kinds()).toEqual(["started"]);
  for (let i = 0; i < 9; i++) {
    now += 5 * MIN;
    await Promise.all(apps.map((app) => app.check()));
  }
  expect(tg.kinds()).toEqual(ids.map(() => "overdue"));
});

describe("requests", () => {
  it("run the check, but at most once a minute", async () => {
    const app = instance();
    expect((await get(app, "/tick")).status).toBe(200);
    const loads = store.loads;
    for (const method of ["GET", "POST", "HEAD"]) expect((await get(app, "/tick", { method })).status).toBe(200);
    expect(store.loads).toBe(loads);
    now += MIN;
    await get(app, "/tick", { method: "POST" });
    expect(store.loads).toBeGreaterThan(loads);
  });

  it("report overdue machines with a 503", async () => {
    await beat(instance(), "a");
    let res = await get(instance(), "/status");
    expect(res.status).toBe(200);
    expect(await res.json()).toEqual({ ok: true, now, machines: [{ id: "a", state: "ok", last_seen: now, last_status: "ok" }] });
    for (let i = 0; i < 2; i++) { // only an uptime monitor visits
      now += 25 * MIN;
      res = await get(instance(), "/status", { method: "HEAD" });
    }
    expect(res.status).toBe(503);
    expect(await res.text(), "HEAD has no body").toBe("");
    expect(tg.kinds()).toEqual(["started", "overdue"]);
  });

  it("don't reveal storage problems", async () => {
    const broken = instance({ load: () => Promise.reject(new Error("token abc is invalid")), save: async () => false });
    for (const path of ["/tick", "/status"]) {
      const res = await get(broken, path);
      expect(res.status).toBe(500);
      expect(await res.text()).toBe("storage error\n");
    }
    expect((await get(broken, "/healthz")).status).toBe(200);
    expect((await get(broken, "/nothing")).status).toBe(404);
  });

  it("explain a broken configuration, without the value", async () => {
    env.TELEGRAM_CHAT_IDS = "@me";
    const res = await get(instance(), "/healthz");
    expect(res.status).toBe(500);
    expect(await res.text()).toMatch(/^configuration error: TELEGRAM_CHAT_IDS must be [^@]*$/);
    await expect(instance().check()).rejects.toThrow("TELEGRAM_CHAT_IDS");
  });
});
