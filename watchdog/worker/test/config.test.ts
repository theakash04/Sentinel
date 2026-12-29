// The TypeScript side of watchdog/internal/config/config_test.go.
import { readFileSync } from "node:fs";
import { expect, it } from "vitest";
import { readSettings } from "../src/config.js";

const secret = "config-test-secret-123";
const token = (id: string) => "swd1_" + Buffer.from(JSON.stringify({ u: "https://wd.example.com", i: id, s: secret, n: 7200 })).toString("base64url");

it("has the same defaults as Go", () => {
  expect(readSettings({})).toEqual({
    machines: [], warnings: [], chats: [], digest: { weekday: 1, hour_utc: 8 },
    telegram: { token: "", api: "https://api.telegram.org" }, ui: null,
  });
});

it("reads every setting", () => {
  const c = readSettings({
    GRACE_S: 600, // a number under [vars] in wrangler.toml
    TELEGRAM_TOKEN: "T", TELEGRAM_CHAT_IDS: "1, -100200300", UI_PASSWORD: " a-long-enough-password\n",
    DIGEST_WEEKDAY: "5", DIGEST_HOUR_UTC: "0",
    MACHINE_WEB_1: `{"id":"web-1","secret":"${secret}","interval_s":3600,"grace_s":60,"note":"extra keys are fine"}`,
    MACHINE_DB: token("db"),
    MACHINES: token("pi") + "\n" + token("nas") + ",",
    SOMETHING_ELSE: { a: "binding" },
  });
  expect(c.warnings).toEqual([]);
  expect(c.machines).toEqual([
    { id: "db", secret, interval_s: 7200, grace_s: 600 },
    { id: "web-1", secret, interval_s: 3600, grace_s: 60 },
    { id: "pi", secret, interval_s: 7200, grace_s: 600 },
    { id: "nas", secret, interval_s: 7200, grace_s: 600 },
  ]);
  expect(c).toMatchObject({ chats: [1, -100200300], digest: { weekday: 5, hour_utc: 0 }, ui: { username: "admin", password: "a-long-enough-password" } });
  expect(readSettings({ DIGEST_WEEKDAY: "off" }).digest).toBeNull();
  expect(readSettings({ DIGEST_WEEKDAY: "Friday" }).digest?.weekday).toBe(5);
  expect(readSettings({ TELEGRAM_CHAT_IDS: "1" }).chats, "no token, nothing to send with").toEqual([]);
});

it("reads tokens made by Go", () => {
  const { tokens } = JSON.parse(readFileSync(new URL("../../testdata/hb-vectors.json", import.meta.url), "utf8"));
  expect(tokens.length).toBeGreaterThan(0);
  for (const t of tokens) {
    expect(readSettings({ MACHINE_X: t.token }).machines).toEqual([{ id: t.id, secret: t.secret, interval_s: t.interval_s, grace_s: 1800 }]);
  }
});

it("skips bad machines without revealing their secrets", () => {
  const c = readSettings({
    MACHINE_A: token("a"), MACHINE_B: token("a"), MACHINE_C: token("c").slice(0, 40), MACHINE_D: '{"id":"d","secret":"tooshort"}',
    MACHINE_E: `{"id":"e","secret":"${secret}","interval_s":"3600"}`, MACHINE_F: `"${secret}"`, MACHINE_G: "null",
    MACHINE_TYPE: "e2-micro", // someone else's variable
  });
  expect(c.machines.map((m) => m.id)).toEqual(["a"]);
  expect(c.warnings.map((w) => w.split(" ")[0])).toEqual(["MACHINE_B", "MACHINE_C", "MACHINE_D", "MACHINE_E", "MACHINE_F", "MACHINE_G", "MACHINE_TYPE"]);
  expect(c.warnings.join()).not.toMatch(/config-test|swd1_e|tooshort|e2-micro/);
});

it("refuses settings it can't work with", () => {
  for (const [name, value] of Object.entries({
    GRACE_S: "30m", TELEGRAM_CHAT_IDS: "1,@me", DIGEST_HOUR_UTC: "24", DIGEST_WEEKDAY: "someday", UI_PASSWORD: "short",
  })) {
    expect(() => readSettings({ [name]: value }), name).toThrow(name);
  }
});
