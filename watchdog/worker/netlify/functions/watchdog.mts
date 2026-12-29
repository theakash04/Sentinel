import { app } from "../../src/hosts/netlify.js";

export default (req: Request): Promise<Response> => app.fetch(req);

export const config = { path: ["/", "/*"], preferStatic: true };
