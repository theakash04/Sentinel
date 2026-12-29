// The watchdog on Cloudflare Workers. One Durable Object keeps the state and
// answers every request, so there is only ever one instance.

import { DurableObject } from "cloudflare:workers";
import { createApp, type App } from "../app.js";
import type { Store } from "../store.js";

interface Env {
  WATCHDOG: DurableObjectNamespace<Watchdog>;
  [setting: string]: unknown;
}

export class Watchdog extends DurableObject<Env> {
  private readonly app: App;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.app = createApp(env, durableStore(ctx.storage.kv));
  }

  fetch(req: Request): Promise<Response> {
    return this.app.fetch(req);
  }

  check(): Promise<void> {
    return this.app.check();
  }
}

// Reading and writing doesn't wait here, so nothing can happen in between.
function durableStore(kv: SyncKvStorage): Store {
  const load = () => kv.get<{ data: string; version: string }>("state") ?? null;
  return {
    load: async () => load(),
    save: async (data, version) => {
      if ((load()?.version ?? null) !== version) return false;
      kv.put("state", { data, version: String(Number(version ?? 0) + 1) });
      return true;
    },
  };
}

const watchdog = (env: Env) => env.WATCHDOG.getByName("main");

export default {
  fetch: (req, env) => watchdog(env).fetch(req),
  scheduled: (_event, env) => watchdog(env).check(),
} satisfies ExportedHandler<Env>;
