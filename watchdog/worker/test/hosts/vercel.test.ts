// Runs the compiled Vercel function in plain Node, on a real Redis behind
// Upstash's HTTP interface. Set TEST_REDIS to host:port of a Redis; the test uses
// the key "sentinel-watchdog" there and deletes it.
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { connect, type AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe } from "vitest";
import { contract } from "./contract.js";

const REDIS = process.env.TEST_REDIS ?? "";

// What Vercel does around the function: vercel.json rewrites /(.*) to /api?route=/$1.
const SERVER = `
  import { createServer } from "node:http";
  import { Readable } from "node:stream";
  const { default: handler } = await import(process.argv[1]);
  createServer(async (req, res) => {
    const init = { method: req.method, headers: req.headers };
    if (req.method === "POST") Object.assign(init, { body: Readable.toWeb(req), duplex: "half" });
    const r = await handler.fetch(new Request("https://wd.test/api?route=" + req.url, init));
    res.writeHead(r.status, Object.fromEntries(r.headers)).end(Buffer.from(await r.arrayBuffer()));
  }).listen(0, "127.0.0.1", function () { console.log("port", this.address().port); });
`;

// Runs one command over Redis' own protocol.
function redis(command: string[]): Promise<unknown> {
  return new Promise((resolve, reject) => {
    const [host, port] = REDIS.split(":");
    const parts: Buffer[] = [];
    const socket = connect(Number(port), host);
    socket.on("error", reject).on("data", (d: Buffer) => void parts.push(d)).on("close", () => {
      try { resolve(parse(Buffer.concat(parts))[0]); } catch (e) { reject(e); }
    });
    for (const c of [command, ["QUIT"]]) {
      socket.write(`*${c.length}\r\n` + c.map((s) => `$${Buffer.byteLength(s)}\r\n${s}\r\n`).join(""));
    }
  });
}

// Returns the value at a position in Redis' answer, and where it ends.
function parse(buf: Buffer, at = 0): [unknown, number] {
  const eol = buf.indexOf("\r\n", at);
  const head = buf.toString("utf8", at + 1, eol);
  const next = eol + 2;
  switch (String.fromCharCode(buf[at])) {
    case "+": return [head, next];
    case ":": return [Number(head), next];
    case "$": return Number(head) < 0 ? [null, next] : [buf.toString("utf8", next, next + Number(head)), next + Number(head) + 2];
    case "*": {
      const out: unknown[] = [];
      let pos = next;
      for (let i = 0; i < Number(head); i++) {
        const [value, end] = parse(buf, pos);
        out.push(value);
        pos = end;
      }
      return [out, pos];
    }
  }
  throw new Error(head);
}

describe.skipIf(!REDIS)("on Redis", () => contract(async (env) => {
  await redis(["DEL", "sentinel-watchdog"]);
  const upstash = createServer(async (req, res) => {
    let body = "";
    for await (const part of req) body += part;
    const answer = (status: number, reply: unknown) => res.writeHead(status, { "content-type": "application/json" }).end(JSON.stringify(reply));
    if (req.headers.authorization !== "Bearer redis-token") return answer(401, { error: "WRONGPASS" });
    await redis(JSON.parse(body)).then((result) => answer(200, { result }), (e) => answer(400, { error: e.message }));
  });
  await new Promise<void>((done) => upstash.listen(0, "127.0.0.1", done));

  // Vercel compiles file by file, without a bundler: Node must find every import.
  const dir = mkdtempSync(join(tmpdir(), "sentinel-vercel-"));
  writeFileSync(join(dir, "package.json"), '{"type":"module"}');
  execFileSync("node_modules/.bin/tsc", ["--noEmit", "false", "--rootDir", ".", "--outDir", dir]);

  let node: ChildProcess;
  let url = "";
  async function up() {
    node = spawn(process.execPath, ["--input-type=module", "-e", SERVER, join(dir, "api/index.js")], {
      env: { ...env, KV_REST_API_URL: `http://127.0.0.1:${(upstash.address() as AddressInfo).port}`, KV_REST_API_TOKEN: "redis-token" },
      stdio: ["ignore", "pipe", "inherit"],
    });
    const port = await new Promise<string>((resolve, reject) => {
      let out = "";
      node.stdout!.on("data", (d) => {
        out += d;
        const found = /^port (\d+)$/m.exec(out);
        if (found) resolve(found[1]);
      });
      node.once("exit", () => reject(new Error("the function did not start")));
    });
    url = `http://127.0.0.1:${port}`;
  }
  async function down() {
    if (node.exitCode === null && node.kill()) await once(node, "exit");
  }

  await up();
  const restart = () => down().then(up);
  return {
    restart,
    request: (path, init) => fetch(url + path, init),
    async schedule() { // once a day: always a new process
      await restart();
      await (await fetch(url + "/tick")).text();
    },
    async stop() {
      await down();
      await redis(["DEL", "sentinel-watchdog"]);
      upstash.close();
      rmSync(dir, { recursive: true });
    },
  };
}));
