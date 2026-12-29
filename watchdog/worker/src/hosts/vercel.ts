// The watchdog on Vercel. The state is in a Redis database that is reached over
// HTTP: Upstash, from Vercel's marketplace. The function itself is api/index.ts.

import { createApp } from "../app.js";
import { ConfigError } from "../config.js";
import type { Store } from "../store.js";

declare const process: { env: Record<string, string | undefined> };

const KEY = "sentinel-watchdog";

// Redis runs a script without anything in between.
const SAVE = `
if (redis.call("HGET", KEYS[1], "version") or "") ~= ARGV[1] then return 0 end
redis.call("HSET", KEYS[1], "version", ARGV[2], "data", ARGV[3])
return 1`;

async function redis<T>(...command: string[]): Promise<T> {
  // Vercel's marketplace sets the first pair, Upstash itself calls them the second.
  const url = process.env.KV_REST_API_URL || process.env.UPSTASH_REDIS_REST_URL;
  const token = process.env.KV_REST_API_TOKEN || process.env.UPSTASH_REDIS_REST_TOKEN;
  if (!url || !token) throw new ConfigError("connect an Upstash Redis database to this project (KV_REST_API_URL and KV_REST_API_TOKEN are missing)");
  const r = await fetch(url, {
    method: "POST",
    headers: { authorization: `Bearer ${token}` },
    body: JSON.stringify(command),
    signal: AbortSignal.timeout(10_000),
  });
  const reply = (await r.json()) as { result: T; error?: string };
  if (!r.ok || reply.error) throw new Error(`Redis answered HTTP ${r.status}: ${reply.error}`);
  return reply.result;
}

const store: Store = {
  async load() {
    const [version, data] = await redis<(string | null)[]>("HMGET", KEY, "version", "data");
    return version && data ? { data, version } : null;
  },
  async save(data, version) {
    const next = String(Number(version ?? 0) + 1);
    return (await redis<number>("EVAL", SAVE, "1", KEY, version ?? "", next, data)) === 1;
  },
};

export const app = createApp(process.env, store);
