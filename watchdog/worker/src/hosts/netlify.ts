// The watchdog on Netlify. The state is in Netlify Blobs. The functions
// themselves are in netlify/functions.

import { getStore } from "@netlify/blobs";
import { createApp } from "../app.js";
import type { Store } from "../store.js";

declare const process: { env: Record<string, string | undefined> };

// The access token in here belongs to one invocation, so don't keep the result.
const blobs = () => getStore({ name: "sentinel-watchdog", consistency: "strong" });

const store: Store = {
  async load() {
    const b = await blobs().getWithMetadata("state");
    if (!b) return null;
    if (!b.etag) throw new Error("Netlify Blobs returned no etag");
    return { data: b.data, version: b.etag };
  },
  async save(data, version) {
    const { modified } = await blobs().set("state", data, version ? { onlyIfMatch: version } : { onlyIfNew: true });
    return modified;
  },
};

export const app = createApp(process.env, store);
