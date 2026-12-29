// Runs the Netlify functions on Netlify's own local Blobs server.
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { BlobsServer } from "@netlify/blobs/server";
import { vi } from "vitest";
import { contract } from "./contract.js";

contract(async (env) => {
  const dir = mkdtempSync(join(tmpdir(), "sentinel-netlify-"));
  const blobs = new BlobsServer({ directory: dir, token: "blobs-token" });
  const { port } = await blobs.start();
  const edgeURL = `http://127.0.0.1:${port}`;
  const context = { edgeURL, uncachedEdgeURL: edgeURL, token: "blobs-token", siteID: "site", deployID: "deploy" };
  for (const [k, v] of Object.entries(env)) vi.stubEnv(k, v);
  vi.stubEnv("NETLIFY_BLOBS_CONTEXT", btoa(JSON.stringify(context))); // Netlify sets this for a function

  // This server checks a condition and writes in two steps. The real one does it
  // in one, so give it one write at a time.
  const { fetch } = globalThis;
  let writing: Promise<unknown> = Promise.resolve();
  vi.stubGlobal("fetch", (url: string, init?: RequestInit) => {
    if (init?.method?.toUpperCase() !== "PUT") return fetch(url, init);
    const res = writing.then(() => fetch(url, init));
    writing = res.catch(() => {});
    return res;
  });

  type Functions = [typeof import("../../netlify/functions/watchdog.mts"), typeof import("../../netlify/functions/tick.mts")];
  let functions: Functions;
  async function restart() {
    vi.resetModules();
    functions = await Promise.all([import("../../netlify/functions/watchdog.mts"), import("../../netlify/functions/tick.mts")]);
  }
  await restart();
  return {
    request: (path, init) => functions[0].default(new Request("https://wd.test" + path, init)),
    schedule: () => functions[1].default(),
    restart,
    async stop() {
      await blobs.stop();
      vi.unstubAllEnvs();
      vi.unstubAllGlobals();
      rmSync(dir, { recursive: true });
    },
  };
});
