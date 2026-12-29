// Runs the Worker in Cloudflare's own runtime (wrangler dev).
import { spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { contract } from "./contract.js";

async function freePort(): Promise<number> {
  const s = createServer().listen(0, "127.0.0.1");
  await once(s, "listening");
  const { port } = s.address() as AddressInfo;
  s.close();
  await once(s, "close");
  return port;
}

contract(async (env) => {
  const dir = mkdtempSync(join(tmpdir(), "sentinel-worker-"));
  writeFileSync(join(dir, "env"), Object.entries(env).map(([k, v]) => `${k}='${v}'\n`).join(""));
  const port = await freePort();
  const url = `http://127.0.0.1:${port}`;
  let wrangler: ChildProcess;
  let log = "";

  async function up() {
    wrangler = spawn("node_modules/.bin/wrangler", [
      "dev", "--ip", "127.0.0.1", "--port", String(port), "--inspector-port", String(await freePort()),
      "--env-file", join(dir, "env"), "--persist-to", join(dir, "state"), "--test-scheduled",
    ], { env: { ...process.env, WRANGLER_SEND_METRICS: "false" }, stdio: ["ignore", "pipe", "pipe"] });
    for (const out of [wrangler.stdout!, wrangler.stderr!]) out.on("data", (d) => void (log += d));
    for (let i = 0; i < 300; i++) {
      if (wrangler.exitCode !== null) break;
      const res = await fetch(url + "/healthz").catch(() => null);
      if (res?.ok) return;
      await sleep(100);
    }
    throw new Error("wrangler dev did not start:\n" + log);
  }
  async function down() {
    if (wrangler.exitCode === null && wrangler.kill()) await once(wrangler, "exit");
  }

  await up();
  return {
    request: (path, init) => fetch(url + path, init),
    async schedule() {
      const res = await fetch(url + "/__scheduled?cron=*");
      if (!res.ok) throw new Error(`cron: HTTP ${res.status}\n${log}`);
    },
    restart: () => down().then(up),
    async stop() {
      await down();
      rmSync(dir, { recursive: true });
    },
  };
});
