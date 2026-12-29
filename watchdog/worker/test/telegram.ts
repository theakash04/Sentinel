// A fake Telegram Bot API that records what is sent.
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";

export interface Sent {
  chat_id: number;
  text: string;
  disable_notification: boolean;
}

export type FakeTelegram = Awaited<ReturnType<typeof fakeTelegram>>;

const KINDS = [["is running", "started"], ["DEAD-MAN", "overdue"], ["Reminder", "reminder"], ["is back", "recovered"], ["itself was offline", "outage"]];

export async function fakeTelegram() {
  const sent: Sent[] = [];
  let down = false;
  const server = createServer(async (req, res) => {
    let body = "";
    for await (const part of req) body += part;
    if (!down) sent.push(JSON.parse(body));
    res.writeHead(down ? 502 : 200, { "content-type": "application/json" }).end(JSON.stringify({ ok: !down }));
  });
  await new Promise<void>((done) => server.listen(0, "127.0.0.1", done));
  /** What was sent since the last call. */
  const take = () => sent.splice(0);
  return {
    url: `http://127.0.0.1:${(server.address() as AddressInfo).port}`,
    setDown: (v: boolean) => void (down = v),
    take,
    /** The same, shortened to what the messages are about. */
    kinds: () => take().map(({ text }) => KINDS.find(([part]) => text.includes(part))?.[1] ?? "?" + text),
    close: () => new Promise((done) => server.close(done)),
  };
}
