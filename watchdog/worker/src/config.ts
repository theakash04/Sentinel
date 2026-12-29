// The watchdog's settings, from environment variables. Names and rules are those
// of watchdog/internal/config (Go): the same variables work on every host.

import { DEFAULT_GRACE_S, validMachineId, type Config, type MachineConfig } from "./core.js";

export type Env = Record<string, unknown>;

export interface Settings extends Config {
  telegram: { token: string; api: string };
  ui: { username: string; password: string } | null; // null = no dashboard
  /** Machine variables that were skipped. One typo must not stop the watchdog for every other machine. */
  warnings: string[];
}

/** A setting the watchdog can't run with. Visitors see the message, so it never contains a value. */
export class ConfigError extends Error {}

export const UI_MIN_PASSWORD = 16;
const MIN_SECRET = 16;
const WEEKDAYS = ["sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"];

export function readSettings(env: Env): Settings {
  const get = (name: string): string => {
    const v = env[name];
    return typeof v === "string" || typeof v === "number" ? String(v).trim() : "";
  };
  const whole = (name: string, fallback: number, min: number, max: number, what: string): number => {
    const v = get(name);
    if (v === "") return fallback;
    if (!/^\d+$/.test(v) || Number(v) < min || Number(v) > max) throw new ConfigError(`${name} must be ${what}`);
    return Number(v);
  };

  const chats = list(get("TELEGRAM_CHAT_IDS")).map((id) => {
    if (!/^-?\d+$/.test(id)) throw new ConfigError("TELEGRAM_CHAT_IDS must be one or more chat ids (numbers), separated by commas");
    return Number(id);
  });
  const token = get("TELEGRAM_TOKEN");

  const day = get("DIGEST_WEEKDAY").toLowerCase() || "monday";
  const weekday = /^[0-6]$/.test(day) ? Number(day) : WEEKDAYS.indexOf(day);
  if (weekday < 0 && day !== "off") throw new ConfigError("DIGEST_WEEKDAY must be a day (monday, or 1), or off");
  const hour = whole("DIGEST_HOUR_UTC", 8, 0, 23, "0 to 23");

  const password = get("UI_PASSWORD");
  if (password !== "" && password.length < UI_MIN_PASSWORD) {
    throw new ConfigError(`UI_PASSWORD must have at least ${UI_MIN_PASSWORD} characters`);
  }

  const grace = whole("GRACE_S", DEFAULT_GRACE_S, 1, Number.MAX_SAFE_INTEGER, "a number of seconds");
  return {
    ...readMachines(env, get, grace),
    chats: token === "" ? [] : chats,
    digest: day === "off" ? null : { weekday, hour_utc: hour },
    telegram: { token, api: get("TELEGRAM_API") || "https://api.telegram.org" },
    ui: password === "" ? null : { username: get("UI_USERNAME") || "admin", password },
  };
}

// Machines come from MACHINES (a list of registration tokens) and every
// MACHINE_<name> (a token or JSON).
function readMachines(env: Env, get: (name: string) => string, grace: number): { machines: MachineConfig[]; warnings: string[] } {
  const machines: MachineConfig[] = [];
  const warnings: string[] = [];
  const found = Object.keys(env).filter((k) => k.startsWith("MACHINE_")).sort().map((name) => ({ name, value: get(name) }));
  for (const value of list(get("MACHINES"))) found.push({ name: "MACHINES", value });
  const from = new Map<string, string>();
  for (const { name, value } of found) {
    if (value === "") continue;
    const m = parseMachine(value);
    const other = typeof m === "string" ? undefined : from.get(m.id);
    if (typeof m === "string") warnings.push(`${name} ignored: ${m}`);
    else if (other) warnings.push(`${name} ignored: ${other} is already for machine "${m.id}"`);
    else {
      from.set(m.id, name);
      machines.push({ ...m, grace_s: m.grace_s || grace });
    }
  }
  return { machines, warnings };
}

// Reads a registration token (swd1_…, see internal/hb/token.go) or the JSON form
// {"id":"web-1","secret":"…","interval_s":14400,"grace_s":1800}. Returns what is
// wrong with it as text.
function parseMachine(s: string): MachineConfig | string {
  const isToken = s.startsWith("swd1_");
  let m: MachineConfig;
  try {
    const v = JSON.parse(isToken ? fromBase64(s.slice(5)) : s);
    m = isToken ? { id: v.i, secret: v.s, interval_s: v.n } : { id: v.id, secret: v.secret, interval_s: v.interval_s, grace_s: v.grace_s };
  } catch { // its message would show a part of the secret
    return isToken
      ? "the registration token is damaged (copy the whole line)"
      : 'expected a registration token (swd1_…) or JSON like {"id":"web-1","secret":"…","interval_s":14400}';
  }
  if (typeof m.id !== "string" || !validMachineId(m.id)) return "machine id invalid";
  if (typeof m.secret !== "string" || m.secret.length < MIN_SECRET) return `the secret must have at least ${MIN_SECRET} characters`;
  for (const n of [m.interval_s ?? 0, m.grace_s ?? 0]) {
    if (!Number.isInteger(n)) return "interval_s and grace_s must be numbers of seconds";
  }
  return m;
}

const list = (s: string): string[] => s.split(/[\s,]+/).filter(Boolean);

/** Decodes standard or URL-safe base64 that contains UTF-8. */
export function fromBase64(s: string): string {
  const bytes = atob(s.replaceAll("-", "+").replaceAll("_", "/"));
  return new TextDecoder().decode(Uint8Array.from(bytes, (c) => c.charCodeAt(0)));
}
