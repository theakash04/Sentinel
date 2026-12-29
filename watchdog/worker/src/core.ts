// Watchdog decision logic — a line-for-line port of watchdog/internal/core
// (Go). Both are tested against the vectors in watchdog/testdata; if you change
// a rule here, change it there too.

export const HISTORY_MAX = 500;
export const HISTORY_MAX_AGE = 8 * 24 * 3600;
export const SPIKE_MIN_HISTORY = 3;
export const SPIKE_WINDOW = 20;
export const SPIKE_FACTOR = 5;
export const SPIKE_FLOOR_BYTES = 1 << 30;
export const SNAP_DROP_MIN_PREV = 5;
export const SNAP_DROP_RATIO = 0.8;
export const REPO_SHRINK_MIN_BYTES = 100 * 1024 * 1024;
export const REPO_SHRINK_RATIO = 0.7;
export const DEFAULT_GRACE_S = 1800;
export const ESCALATION = [3600, 4 * 3600, 12 * 3600, 24 * 3600];
export const MAX_SKEW_S = 600;
export const MAX_BODY_BYTES = 16 * 1024;
export const OUTAGE_S = 1800; // a longer gap between checks means the watchdog itself was offline
export const SAVE_CHECK_S = 600; // how often last_check is saved when nothing else changes
export const DIGEST_MACHINES = 10; // machines per digest message (Telegram allows 4096 characters)
export const OUTBOX_MAX_AGE_S = 24 * 3600; // an alert that old is no longer news
export const OUTBOX_MAX = 500;
export const CLAIM_S = 60; // how long a message being sent is hidden from other instances
export const CLAIM_MAX = 20; // messages sent in one go
export const RETRY_MAX_S = 3600;

export type Status = "ok" | "nochange" | "failed" | "paused" | "running";

export interface Payload {
  ts: number;
  status: Status;
  bytes_added?: number;
  snapshot_id?: string;
  snapshot_count?: number;
  repo_size?: number;
  duration_s?: number;
  interval_s?: number;
  paused_until?: number;
  drill_ok?: boolean;
  check_ok?: boolean;
  error?: string;
  version?: string;
}

export interface Alert {
  machine: string;
  kind: string;
  critical: boolean;
  text: string;
}

export interface Entry {
  seen: number;
  status: Status;
  bytes_added: number;
  snapshot_count: number;
  repo_size: number;
}

export interface MachineConfig {
  id: string;
  secret: string;
  interval_s?: number;
  grace_s?: number;
}

export interface MachineState {
  id: string;
  last_ts: number;
  last_seen: number;
  last?: Payload;
  history: Entry[];
  paused_until: number;
  overdue: boolean;
  overdue_since: number;
  alerts_sent: number;
  next_alert_at: number;
  consecutive_failures: number;
  last_drill_ok?: boolean;
  last_check_ok?: boolean;
  running_since?: number; // a long backup is in progress
  since?: number; // first seen in the config, if it never reported
  not_before?: number; // earliest deadline, after the watchdog was offline
}

export function newState(id: string): MachineState {
  return {
    id, last_ts: 0, last_seen: 0, history: [], paused_until: 0, overdue: false,
    overdue_since: 0, alerts_sent: 0, next_alert_at: 0, consecutive_failures: 0,
  };
}

// ---- protocol ---------------------------------------------------------------

const enc = new TextEncoder();

export async function sign(body: Uint8Array<ArrayBuffer> | string, secret: string): Promise<string> {
  const key = await crypto.subtle.importKey("raw", enc.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const data = typeof body === "string" ? enc.encode(body) : body;
  const mac = new Uint8Array(await crypto.subtle.sign("HMAC", key, data));
  return [...mac].map((b) => b.toString(16).padStart(2, "0")).join("");
}

function hexToBytes(hex: string): Uint8Array<ArrayBuffer> | null {
  if (!/^[0-9a-fA-F]{64}$/.test(hex)) return null;
  const out = new Uint8Array(32);
  for (let i = 0; i < 32; i++) out[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  return out;
}

export async function verifySig(body: Uint8Array<ArrayBuffer>, secret: string, sig: string): Promise<boolean> {
  const want = hexToBytes(sig);
  if (!want) return false;
  const key = await crypto.subtle.importKey("raw", enc.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["verify"]);
  return crypto.subtle.verify("HMAC", key, want, body); // constant-time
}

export type VerifyResult =
  | { ok: true; payload: Payload }
  | { ok: false; error: "bad_signature" | "bad_payload" | "skew" | "replay" };

const STATUSES = new Set(["ok", "nochange", "failed", "paused", "running"]);

export async function verify(body: Uint8Array<ArrayBuffer>, secret: string, sig: string, now: number, lastTS: number): Promise<VerifyResult> {
  if (body.byteLength > MAX_BODY_BYTES) return { ok: false, error: "bad_payload" };
  if (!(await verifySig(body, secret, sig))) return { ok: false, error: "bad_signature" };
  let p: Payload;
  try {
    p = JSON.parse(new TextDecoder().decode(body));
  } catch {
    return { ok: false, error: "bad_payload" };
  }
  if (typeof p !== "object" || p === null || typeof p.ts !== "number" || !STATUSES.has(p.status)) {
    return { ok: false, error: "bad_payload" };
  }
  if (Math.abs(now - p.ts) > MAX_SKEW_S) return { ok: false, error: "skew" };
  if (p.ts <= lastTS) return { ok: false, error: "replay" };
  return { ok: true, payload: p };
}

export function validMachineId(id: string): boolean {
  return /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$/.test(id);
}

// ---- rules ------------------------------------------------------------------

export function ingest(cfg: MachineConfig, st: MachineState, p: Payload, now: number): Alert[] {
  const alerts: Alert[] = [];
  const id = cfg.id;
  const add = (kind: string, critical: boolean, text: string) => alerts.push({ machine: id, kind, critical, text });
  const bytesAdded = p.bytes_added ?? 0;
  const snapCount = p.snapshot_count ?? 0;
  const repoSize = p.repo_size ?? 0;

  if (st.overdue) add("recovered", false, `🟢 ${id} is back — heartbeat received after ${human(now - st.last_seen)} of silence.`);
  st.overdue = false; st.overdue_since = 0; st.alerts_sent = 0; st.next_alert_at = 0;
  delete st.since; delete st.not_before;

  if (p.status === "running") {
    // Proof of life, not a result: it moves the deadline, but leaves the
    // history, the failure count and a pause alone.
    st.last_ts = p.ts;
    st.last_seen = now;
    st.running_since = now - (p.duration_s ?? 0);
    if (!st.last) st.last = { ...p };
    else if (p.interval_s && p.interval_s > 0) st.last.interval_s = p.interval_s;
    return alerts;
  }
  delete st.running_since;

  const prev = lastHealthy(st.history);

  if (p.status === "paused") {
    const pu = p.paused_until ?? 0;
    if (pu > now && pu !== st.paused_until) {
      add("paused", false, `⏸ ${id} paused backups for ${human(pu - now)}. Dead-man alerts are suspended until then.`);
    }
    st.paused_until = pu;
  } else if (p.status === "failed") {
    st.paused_until = 0;
    st.consecutive_failures++;
    const n = st.consecutive_failures;
    if (n === 2 || (n > 2 && n % 6 === 0)) {
      const msg = p.error ? `\nLast error: ${truncate(p.error, 300)}` : "";
      add("failures", true, `🔴 ${id}: ${n} backup runs in a row have FAILED.${msg}`);
    }
  } else {
    st.paused_until = 0;
    st.consecutive_failures = 0;
    if (p.status === "ok" && okEntries(st.history) >= SPIKE_MIN_HISTORY) {
      const median = medianBytes(st.history);
      const threshold = Math.max(SPIKE_FACTOR * median, SPIKE_FLOOR_BYTES);
      if (bytesAdded > threshold) {
        add("spike", true, `⚠️ ${id}: unusual data growth — ${bytesH(bytesAdded)} added this run (typical ${bytesH(median)}). Mass file changes can be a ransomware signature; check the server.`);
      }
    }
    if (prev) {
      if (prev.snapshot_count >= SNAP_DROP_MIN_PREV && snapCount < prev.snapshot_count * SNAP_DROP_RATIO) {
        add("snapshots_drop", true, `🚨 ${id}: snapshot count dropped from ${prev.snapshot_count} to ${snapCount}. Someone may be deleting backups — check the server and Drive trash.`);
      }
      if (prev.repo_size >= REPO_SHRINK_MIN_BYTES && repoSize < prev.repo_size * REPO_SHRINK_RATIO) {
        add("repo_shrink", true, `🚨 ${id}: repository shrank from ${bytesH(prev.repo_size)} to ${bytesH(repoSize)}. Possible tampering — Drive keeps deleted files in trash for 30 days.`);
      }
    }
  }

  if (typeof p.drill_ok === "boolean") {
    if (!p.drill_ok && (st.last_drill_ok === undefined || st.last_drill_ok)) add("drill_failed", true, `🧪 ${id}: the latest restore drill FAILED.`);
    st.last_drill_ok = p.drill_ok;
  }
  if (typeof p.check_ok === "boolean") {
    if (!p.check_ok && (st.last_check_ok === undefined || st.last_check_ok)) add("check_failed", true, `🔍 ${id}: the latest repository integrity check FAILED.`);
    st.last_check_ok = p.check_ok;
  }

  st.last_ts = p.ts;
  st.last_seen = now;
  st.last = { ...p };
  st.history.push({ seen: now, status: p.status, bytes_added: bytesAdded, snapshot_count: snapCount, repo_size: repoSize });
  st.history = trimHistory(st.history, now);
  return alerts;
}

export function interval(cfg: MachineConfig, st?: MachineState): number {
  if (st?.last?.interval_s && st.last.interval_s > 0) return st.last.interval_s;
  if (cfg.interval_s && cfg.interval_s > 0) return cfg.interval_s;
  return 4 * 3600;
}

function grace(cfg: MachineConfig): number {
  return cfg.grace_s && cfg.grace_s > 0 ? cfg.grace_s : DEFAULT_GRACE_S;
}

export function deadline(cfg: MachineConfig, st?: MachineState): number {
  if (!st || st.last_seen === 0) return 0;
  const iv = interval(cfg, st);
  let d = Math.max(st.last_seen + 2 * iv + grace(cfg), st.not_before ?? 0);
  if (st.paused_until > 0) d = Math.max(d, st.paused_until + iv + grace(cfg));
  return d;
}

export function tick(cfg: MachineConfig, st: MachineState | undefined, now: number): Alert[] {
  if (!st) return [];
  if (st.last_seen === 0) return tickNeverSeen(cfg, st, now);
  if (st.paused_until > now) return [];
  const dl = deadline(cfg, st);
  if (now <= dl) return [];
  const silent = human(now - st.last_seen);
  if (!st.overdue) {
    st.overdue = true; st.overdue_since = dl; st.alerts_sent = 1;
    st.next_alert_at = now + ESCALATION[0];
    return [{
      machine: cfg.id, kind: "overdue", critical: true,
      text: `🔴 DEAD-MAN ALERT: ${cfg.id} has not reported for ${silent} (expected every ${human(interval(cfg, st))}).\nThe server may be down, the agent stopped, or backups are stuck. Check it now.`,
    }];
  }
  if (now >= st.next_alert_at) {
    const i = Math.min(st.alerts_sent, ESCALATION.length - 1);
    st.alerts_sent++;
    st.next_alert_at = now + ESCALATION[i];
    return [{ machine: cfg.id, kind: "reminder", critical: true, text: `🔴 Reminder #${st.alerts_sent - 1}: ${cfg.id} still silent — no heartbeat for ${silent}.` }];
  }
  return [];
}

// Mentions once that a registered machine isn't protected.
function tickNeverSeen(cfg: MachineConfig, st: MachineState, now: number): Alert[] {
  st.since ??= now;
  if (st.alerts_sent > 0 || now <= Math.max(st.since + 2 * interval(cfg, st) + grace(cfg), st.not_before ?? 0)) return [];
  st.alerts_sent = 1;
  return [{
    machine: cfg.id, kind: "never_reported", critical: true,
    text: `🟠 ${cfg.id} was registered ${human(now - st.since)} ago but has never reported, so nothing is watching it yet.\nOn that machine, run: sudo sentinel watchdog test`,
  }];
}

export interface MachineStatus {
  id: string;
  state: "ok" | "overdue" | "paused" | "failing" | "unknown";
  last_seen: number;
  last_status?: string;
}

export function status(cfg: MachineConfig, st: MachineState | undefined, now: number): MachineStatus {
  if (!st || st.last_seen === 0) return { id: cfg.id, state: "unknown", last_seen: 0 };
  let state: MachineStatus["state"] = "ok";
  if (st.paused_until > now) state = "paused";
  else if (st.overdue || now > deadline(cfg, st)) state = "overdue";
  else if (st.consecutive_failures >= 2) state = "failing";
  return { id: cfg.id, state, last_seen: st.last_seen, last_status: st.last?.status };
}

export function digest(cfg: MachineConfig, st: MachineState | undefined, now: number): string {
  if (!st || st.last_seen === 0) return `📊 ${cfg.id} — no heartbeat ever received. Is the agent configured with this watchdog?`;
  const since = now - 7 * 24 * 3600;
  let runs = 0, changed = 0, failed = 0, bytes = 0;
  for (const e of st.history) {
    if (e.seen < since || e.status === "paused") continue;
    runs++;
    if (e.status === "ok") changed++;
    if (e.status === "failed") failed++;
    bytes += e.bytes_added;
  }
  let s = `📊 ${cfg.id} — weekly digest\n${runs} runs, ${changed} with changes, ${failed} failed · ${bytesH(bytes)} uploaded`;
  const prev = lastHealthy(st.history);
  if (prev) s += ` · repo ${bytesH(prev.repo_size)}, ${prev.snapshot_count} snapshots`;
  s += "\n";
  if (st.last_drill_ok !== undefined) s += `Restore drill: ${st.last_drill_ok ? "passed ✅" : "FAILED ❌"}\n`;
  if (st.last_check_ok !== undefined) s += `Integrity check: ${st.last_check_ok ? "passed ✅" : "FAILED ❌"}\n`;
  s += `Status: ${status(cfg, st, now).state} · last heartbeat ${human(now - st.last_seen)} ago`;
  return s;
}

// Whether this week's digest still has to be sent: from its scheduled hour (UTC)
// on, and up to a day late if nothing ran at that hour.
export function digestDue(now: number, lastSent: number, weekday: number, hourUTC: number): boolean {
  const day = 24 * 3600;
  const today = (Math.floor(now / day) + 4) % 7; // 1970-01-01 was a Thursday
  let scheduled = now - (now % day) - ((today - weekday + 7) % 7) * day + hourUTC * 3600;
  if (scheduled > now) scheduled -= 7 * day;
  return lastSent < scheduled && now - scheduled < day;
}

// ---- the whole state (mirrors state.go) -------------------------------------

export interface Message {
  id: number;
  chat: number;
  text: string;
  silent?: boolean;
  queued: number;
  attempts?: number; // failed ones
  next_try: number;
}

// Everything the watchdog remembers. It is one JSON document so that any
// storage with a conditional write can keep it consistent.
export interface State {
  machines: Record<string, MachineState>;
  digest_last_sent: number;
  last_check?: number;
  outage_notice_at?: number;
  outbox?: Message[];
  seq?: number; // id of the newest message
}

export interface Config {
  machines: MachineConfig[];
  chats: number[];
  digest?: { weekday: number; hour_utc: number } | null; // absent = no digest
}

// Decodes a saved state. If there is none (or it is unreadable) this returns a
// new one and the alert that says so. That matters on hosts whose disk isn't
// permanent: a watchdog that forgets can't notice silence.
export function loadState(data: string | null | undefined, c: Config, now: number): { state: State; alerts: Alert[] } {
  let damaged = false;
  if (data) {
    try {
      const s = JSON.parse(data) as State;
      if (typeof s !== "object" || s === null) throw new Error("not an object");
      s.machines ??= {};
      for (const m of Object.values(s.machines)) m.history ??= []; // Go writes null
      return { state: s, alerts: [] };
    } catch {
      damaged = true;
    }
  }
  const watching = c.machines.length > 0 ? c.machines.map((m) => m.id).join(", ") : "no machines yet";
  const why = damaged
    ? "The saved state was damaged, so it starts over: past runs and open alerts are forgotten."
    : "There was no saved state, which is normal the first time. If you see this message again, the storage isn't permanent and silent machines can go unnoticed.";
  return {
    state: { machines: {}, digest_last_sent: now }, // the digest starts with the next scheduled one
    alerts: [{ machine: "", kind: "started", critical: damaged, text: `🛡 The watchdog is running. Watching: ${watching}.\n${why}` }],
  };
}

function machineState(s: State, id: string): MachineState {
  return (s.machines[id] ??= newState(id));
}

// Runs every dead-man timer and the weekly digest. It only reports what is new,
// so it can be called at any time and as often as you like.
export function check(s: State, c: Config, now: number): Alert[] {
  const alerts: Alert[] = [];
  const last = s.last_check ?? 0;
  const gap = now - last;
  if (last > 0 && gap > OUTAGE_S) {
    // Heartbeats sent meanwhile are lost, so silence proves nothing. Give every
    // machine the time for its next backup.
    for (const mc of c.machines) {
      const st = machineState(s, mc.id);
      if (!st.overdue) st.not_before = now + interval(mc, st) + grace(mc);
    }
    if (now - (s.outage_notice_at ?? 0) >= 24 * 3600) {
      s.outage_notice_at = now;
      alerts.push({
        machine: "", kind: "outage", critical: true,
        text: `🟠 The watchdog itself was offline for ${human(gap)}, so it may have missed heartbeats. Every machine gets a fresh deadline.\nIf this keeps happening, its host puts it to sleep: let a scheduler or uptime monitor open /tick every few minutes.`,
      });
    }
  }
  for (const mc of c.machines) alerts.push(...tick(mc, machineState(s, mc.id), now));
  if (c.digest && c.machines.length > 0 && digestDue(now, s.digest_last_sent, c.digest.weekday, c.digest.hour_utc)) {
    s.digest_last_sent = now;
    for (let i = 0; i < c.machines.length; i += DIGEST_MACHINES) {
      const parts = c.machines.slice(i, i + DIGEST_MACHINES).map((mc) => digest(mc, machineState(s, mc.id), now));
      alerts.push({ machine: "", kind: "digest", critical: false, text: parts.join("\n\n") });
    }
  }
  if (alerts.length > 0 || now - last >= SAVE_CHECK_S) s.last_check = now;
  return alerts;
}

// Applies an authenticated heartbeat.
export function heartbeat(s: State, mc: MachineConfig, p: Payload, now: number): Alert[] {
  return ingest(mc, machineState(s, mc.id), p, now);
}

// Puts alerts into the outbox, one message per chat.
export function queue(s: State, c: Config, alerts: Alert[], now: number): void {
  const out = s.outbox ?? [];
  for (const a of alerts) {
    const text = a.kind === "digest" ? a.text : "[watchdog] " + a.text;
    for (const chat of c.chats) {
      s.seq = (s.seq ?? 0) + 1;
      out.push({ id: s.seq, chat, text, silent: !a.critical, queued: now, next_try: now });
    }
  }
  s.outbox = out.slice(-OUTBOX_MAX);
}

// Returns the messages to send now and hides them for CLAIM_S, so that no other
// instance sends them too. If this one dies before settle, they come back: a
// crash can repeat an alert, but not lose it.
export function claim(s: State, now: number): Message[] {
  const due: Message[] = [];
  s.outbox = (s.outbox ?? []).filter((m) => now - m.queued <= OUTBOX_MAX_AGE_S);
  for (const m of s.outbox) {
    if (m.next_try <= now && due.length < CLAIM_MAX) {
      m.next_try = now + CLAIM_S;
      due.push({ ...m });
    }
  }
  return due;
}

// Records whether a claimed message was delivered. A failed one is tried again
// after 1, 2, 4 … 60 minutes.
export function settle(s: State, id: number, delivered: boolean, now: number): void {
  const m = s.outbox?.find((x) => x.id === id);
  if (!m) return;
  if (delivered) {
    s.outbox = s.outbox!.filter((x) => x !== m);
    return;
  }
  const attempts = m.attempts ?? 0;
  m.next_try = now + Math.min(60 * 2 ** Math.min(attempts, 6), RETRY_MAX_S);
  m.attempts = attempts + 1;
}

// ---- helpers ----------------------------------------------------------------

function okEntries(h: Entry[]): number {
  return h.filter((e) => e.status === "ok" || e.status === "nochange").length;
}

function lastHealthy(h: Entry[]): Entry | undefined {
  for (let i = h.length - 1; i >= 0; i--) if (h[i].status === "ok" || h[i].status === "nochange") return h[i];
  return undefined;
}

function medianBytes(h: Entry[]): number {
  const v: number[] = [];
  for (let i = h.length - 1; i >= 0 && v.length < SPIKE_WINDOW; i--) if (h[i].status === "ok") v.push(h[i].bytes_added);
  if (v.length === 0) return 0;
  v.sort((a, b) => a - b);
  const n = v.length;
  return n % 2 === 1 ? v[(n - 1) / 2] : Math.floor((v[n / 2 - 1] + v[n / 2]) / 2);
}

function trimHistory(h: Entry[], now: number): Entry[] {
  let cut = 0;
  while (cut < h.length && now - h[cut].seen > HISTORY_MAX_AGE) cut++;
  h = h.slice(cut);
  if (h.length > HISTORY_MAX) h = h.slice(h.length - HISTORY_MAX);
  return h;
}

export function human(s: number): string {
  s = Math.max(0, Math.floor(s));
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 48 * 3600) {
    const m = Math.floor((s % 3600) / 60);
    return m > 0 ? `${Math.floor(s / 3600)}h${String(m).padStart(2, "0")}m` : `${Math.floor(s / 3600)}h`;
  }
  return `${Math.floor(s / 86400)}d${Math.floor((s % 86400) / 3600)}h`;
}

export function bytesH(n: number): string {
  if (n < 1024) return `${n} B`;
  let v = n / 1024, i = 0;
  while (v >= 1024 && i < 5) { v /= 1024; i++; }
  return `${v.toFixed(1)} ${"KMGTPE"[i]}iB`;
}

function truncate(s: string, n: number): string {
  return s.length <= n ? s : s.slice(0, n) + "…";
}

// ---- dashboard view ---------------------------------------------------------

export interface MachineView extends MachineStatus {
  interval_s: number;
  deadline: number;
  paused_until: number;
  overdue_since: number;
  consecutive_failures: number;
  running_since?: number;
  last_drill_ok?: boolean;
  last_check_ok?: boolean;
  last?: Payload;
  history: Entry[];
}

// view mirrors Go's core.View (checked against testdata/view-vector.json).
export function view(cfg: MachineConfig, st: MachineState | undefined, now: number): MachineView {
  const v: MachineView = {
    ...status(cfg, st, now), interval_s: interval(cfg, st), deadline: deadline(cfg, st),
    paused_until: 0, overdue_since: 0, consecutive_failures: 0, history: [],
  };
  if (!st) return v;
  v.paused_until = st.paused_until;
  v.overdue_since = st.overdue_since;
  v.consecutive_failures = st.consecutive_failures;
  if (st.running_since) v.running_since = st.running_since;
  if (st.last_drill_ok !== undefined) v.last_drill_ok = st.last_drill_ok;
  if (st.last_check_ok !== undefined) v.last_check_ok = st.last_check_ok;
  if (st.last) v.last = st.last;
  v.history = st.history ?? [];
  return v;
}
