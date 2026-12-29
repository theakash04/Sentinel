import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { bytesH, ingest, newState, sign, status, tick, verify, type Payload } from "../src/core.js";

const vectors = JSON.parse(readFileSync(new URL("../../testdata/hb-vectors.json", import.meta.url), "utf8"));
const enc = new TextEncoder();

describe("protocol vectors (shared with Go)", () => {
  for (const v of vectors.signatures) {
    it(`sign ${v.body.slice(0, 40)}`, async () => {
      expect(await sign(v.body, v.secret)).toBe(v.sig);
    });
  }
  for (const v of vectors.verify) {
    it(`verify: ${v.name}`, async () => {
      const r = await verify(enc.encode(v.body), v.secret, v.sig, v.now, v.last_ts);
      expect(r.ok ? "ok" : r.error).toBe(v.expect);
    });
  }
});

describe("rule scenarios (shared with Go)", () => {
  for (const sc of vectors.scenarios) {
    it(sc.name, () => {
      const st = newState(sc.machine.id);
      let last = 0;
      sc.steps.forEach((step: { now: number; hb?: Payload; tick?: boolean; expect: string[] }, i: number) => {
        const alerts = step.tick ? tick(sc.machine, st, step.now) : ingest(sc.machine, st, step.hb!, step.now);
        expect(alerts.map((a) => a.kind), `step ${i}`).toEqual(step.expect);
        for (const a of alerts) expect(a.text.length).toBeGreaterThan(0);
        last = step.now;
      });
      expect(status(sc.machine, st, last).state).toBe(sc.final_state);
    });
  }
});

it("bytesH matches Go", () => {
  expect(bytesH(0)).toBe("0 B");
  expect(bytesH(1024)).toBe("1.0 KiB");
  expect(bytesH(41000000000)).toBe("38.2 GiB");
});
