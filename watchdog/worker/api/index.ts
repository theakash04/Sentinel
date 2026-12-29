// Vercel's entry point. vercel.json sends every request here and passes the
// original path along.
import { app } from "../src/hosts/vercel.js";

export default {
  fetch(req: Request): Promise<Response> {
    return app.fetch(req, new URL(req.url).searchParams.get("route") ?? "/");
  },
};
