import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { check, claim, heartbeat, loadState, queue, settle, status, type Config, type Payload } from "../src/core.js";

const vectors = JSON.parse(readFileSync(new URL("../../testdata/state-vectors.json", import.meta.url), "utf8"));

interface Step {
  now: number;
  machine?: string;
  hb?: Payload;
  expect?: string[];
  send?: boolean | null;
  messages?: number;
}

describe("state scenarios (shared with Go)", () => {
  for (const sc of vectors.scenarios) {
    it(sc.name, () => {
      const cfg = sc.config as Config;
      let saved: string | null = sc.state === null ? null : typeof sc.state === "string" ? sc.state : JSON.stringify(sc.state);
      let last = 0;
      sc.steps.forEach((step: Step, i: number) => {
        const { state, alerts } = loadState(saved, cfg, step.now);
        last = step.now;
        if (step.messages !== undefined) {
          const due = claim(state, step.now);
          expect(due.length, `step ${i}: messages`).toBe(step.messages);
          if (typeof step.send === "boolean") for (const m of due) settle(state, m.id, step.send, step.now);
        } else {
          const mc = cfg.machines.find((m) => m.id === step.machine);
          if (step.hb && mc) alerts.push(...heartbeat(state, mc, step.hb, step.now));
          alerts.push(...check(state, cfg, step.now)); // every heartbeat also checks
          expect(alerts.map((a) => a.kind), `step ${i} (now=${step.now})`).toEqual(step.expect);
          queue(state, cfg, alerts, step.now);
        }
        saved = JSON.stringify(state);
      });
      const { state } = loadState(saved, cfg, last);
      expect((state.outbox ?? []).length, "outbox").toBe(sc.outbox);
      for (const m of cfg.machines) {
        if (sc.states[m.id]) expect(status(m, state.machines[m.id], last).state, m.id).toBe(sc.states[m.id]);
      }
    });
  }
});
