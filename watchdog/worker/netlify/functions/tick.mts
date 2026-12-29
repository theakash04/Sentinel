import { app } from "../../src/hosts/netlify.js";

export default (): Promise<void> => app.check();

export const config = { schedule: "*/10 * * * *" };
