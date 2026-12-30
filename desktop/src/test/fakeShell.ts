// A shell for tests: a snapshot the test controls and Bee's control interface
// answered by the test. explanations.json is Bee's real catalog, saved from
// GET /v1/explanations (regenerate it from the mock Bee when the catalog
// changes: curl --unix-socket <dir>/control/bee.sock http://bee/v1/explanations).
import { vi } from "vitest";
import type { Earnings, StatsAnswer, Tokens } from "../lib/stats";
import { BeeError, type Account, type LogTail, type MenuAction, type Network, type Overview, type PlatformState, type Review, type Settings, type Shell, type SharingState, type Snapshot, type StatusId, type UpdateState } from "../lib/bee";
import { statusKinds } from "../lib/model";
import catalog from "./explanations.json";

export const claude: Account = {
  id: "acc_claude",
  platform: "claude",
  source: "local",
  email: "b.lee@gmail.com",
  plan: "max",
  fingerprint: "3f9a12c0" + "0".repeat(56),
  added_at: "2026-11-20T08:00:00Z",
};

export const codex: Account = {
  id: "acc_codex",
  platform: "openai",
  source: "import",
  email: "c.wu@outlook.com",
  plan: "plus",
  fingerprint: "81d0e7aa" + "0".repeat(56),
  added_at: "2026-11-22T08:00:00Z",
};

export const google: Account = {
  id: "acc_google",
  platform: "google",
  source: "oauth",
  email: "g.zhao@gmail.com",
  plan: "pro",
  fingerprint: "c41e9b72" + "0".repeat(56),
  added_at: "2026-11-24T08:00:00Z",
};

export function overview(change: Partial<Overview> = {}): Overview {
  return {
    version: "1.2.3",
    pid: 1,
    mode: "desktop",
    hive: "https://console.tokhive.ai",
    binding: "paired",
    device: { id: "dev_1", name: "Mac", owner_email: "a.chen@gmail.com" },
    connection: "connected",
    sources: [],
    accounts: [claude, codex],
    ...change,
  };
}

const hour = 3600 * 1000;

/** A platform in status `id`, as Bee gives it, decided by `reason`. */
export function platform(id: StatusId, reason?: string, change: Partial<PlatformState["capabilities"]> = {}, paused = id === "paused"): PlatformState {
  const reset = (h: number) => new Date(Date.now() + h * hour).toISOString();
  const { severity, admin } = statusKinds[id];
  return {
    status: { id, label: id, severity, admin, summary: "", reason },
    sharing: { state: legacySharing[id], reason },
    supply: { platform: "claude", paused, ready: id === "ready", reasons: reason ? [reason] : [] },
    capabilities: {
      status: id === "syncing" ? "unknown" : "ready",
      observed_at: new Date().toISOString(),
      windows:
        id === "syncing"
          ? []
          : [
              { seconds: 18000, used_percent: 42, reset_at: reset(2) },
              { seconds: 604800, used_percent: 18, reset_at: reset(50) },
            ],
      ...change,
    },
  };
}

/** The older conclusion a Bee gives beside each status. */
const legacySharing: Record<StatusId, SharingState> = {
  ready: "sharing",
  busy: "waiting",
  exhausted: "waiting",
  throttled: "waiting",
  syncing: "syncing",
  paused: "paused",
  offline: "offline",
  replacing: "waiting",
  expired: "action",
  rejected: "action",
  unconfirmed: "action",
  claimed: "action",
  unverified: "action",
  unsupported: "action",
  pending: "restricted",
  suspended: "restricted",
  blocked: "waiting",
  unsubmitted: "action",
};

export function snapshot(change: Partial<Snapshot> = {}): Snapshot {
  return {
    service: "running",
    overview: overview(),
    platforms: { claude: platform("ready"), openai: platform("ready") },
    tray: "good",
    summary: "",
    ...change,
  };
}

/** GET /v1/review: on, Claude Code ready, agy not found, nothing running. */
export function review(change: Partial<Review> = {}): Review {
  return {
    enabled: true,
    available: true,
    executors: [
      { executor: "claude", state: "ready", path: "/Users/a/.local/bin/claude", version: "2.1.3" },
      { executor: "agy", state: "missing", fix: "Install the Antigravity CLI." },
    ],
    running: [],
    concurrency: 2,
    ...change,
  };
}

/** Local bucket names, as Hive gives them: "2026-11-21T00:00". */
function bucketKey(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:00`;
}

/** Bee's answer for the earnings in range: amounts[i] for the i-th bucket, oldest first. */
export function earningsAnswer(range: Earnings["range"] = "7d", change: Partial<Earnings> = {}, amounts?: number[]): StatsAnswer<Earnings> {
  const now = new Date();
  const hourly = range === "today";
  const n = hourly ? now.getHours() + 1 : range === "7d" ? 7 : 30;
  const values = amounts ?? Array.from({ length: n }, (_, i) => [8.1, 8.05, 30.31, 3.12, 1.05, 0.92, 0.96][i % 7]);
  const series = Array.from({ length: n }, (_, i) => {
    const d = new Date(now);
    if (hourly) d.setHours(i, 0, 0, 0);
    else {
      d.setHours(0, 0, 0, 0);
      d.setDate(d.getDate() - (n - 1 - i));
    }
    return { at: bucketKey(d), amount: (values[i] ?? 0).toFixed(9) };
  });
  return {
    stats: {
      generated_at: now.toISOString(),
      currency: "USDT",
      total: "78.250000000",
      month: "73.120000000",
      range,
      bucket: hourly ? "hour" : "day",
      series,
      sources: [
        { platform: "openai", plan: "pro", supply: "subscription", label: "OpenAI Pro", amount: "35.000000000" },
        { platform: "claude", plan: "max", supply: "subscription", label: "Claude Max", amount: "15.000000000" },
        { platform: "claude", plan: "", supply: "api", label: "Claude API", amount: "2.500000000" },
      ],
      ...change,
    },
    fetched_at: "2026-11-30T06:32:00Z",
    stale: false,
  };
}

export function tokensAnswer(range: Tokens["range"] = "24h", change: Partial<Tokens> = {}): StatsAnswer<Tokens> {
  const now = new Date();
  const hourly = range === "24h";
  const n = hourly ? 24 : range === "7d" ? 7 : 30;
  const series = Array.from({ length: n }, (_, i) => {
    const d = new Date(now);
    if (hourly) d.setHours(d.getHours() - (n - 1 - i), 0, 0, 0);
    else {
      d.setHours(0, 0, 0, 0);
      d.setDate(d.getDate() - (n - 1 - i));
    }
    return { at: bucketKey(d), input: 1000 * (i + 1), output: 300, cache_creation: 50, cache_read: 9000 };
  });
  return {
    stats: {
      generated_at: now.toISOString(),
      range,
      bucket: hourly ? "hour" : "day",
      totals: { input: 800_000, output: 300_000, cache_creation: 50_000, cache_read: 9_000_000, requests: 420 },
      series,
      ...change,
    },
    fetched_at: "2026-11-30T06:32:00Z",
    stale: false,
  };
}

export const noProxy: Network = { connect_proxy: "", hive_via_proxy: true, active_proxy: "", source: "", editable: true, env_override: false, restart_required: false };

type Handler = (method: string, path: string, body: unknown) => unknown;

export type FakeShell = Shell & {
  push: (next: Snapshot) => void;
  requestQuit: () => void;
  /** The shell reports a change of the app's update. */
  pushUpdate: (state: UpdateState) => void;
  drop: (path: string) => void;
  /** The app menu asks for a page. */
  menu: (action: MenuAction) => void;
  /** What the log holds. */
  log: LogTail;
  calls: { method: string; path: string; body: unknown }[];
  answer: (handler: Handler) => void;
};

/** A request the fake answers with Bee's error. */
export function refuse(status: number, code: string): never {
  throw new BeeError(status, code, code);
}

export function fakeShell(first: Snapshot, settings: Partial<Settings> = {}): FakeShell {
  const states = new Set<(s: Snapshot) => void>();
  const quits = new Set<() => void>();
  const updates = new Set<(state: UpdateState) => void>();
  let update: UpdateState = { state: "idle" };
  const drops = new Set<(p: string) => void>();
  const menus = new Set<(action: MenuAction) => void>();
  let handler: Handler = () => ({});
  let current: Settings = { autostart: true, keep_in_tray: true, notify: true, language: "zh", theme: "system", prevent_sleep: false, sidebar_collapsed: false, review_claude_path: null, review_agy_path: null, resolved_language: "zh", tray_available: true, ...settings };
  const calls: FakeShell["calls"] = [];
  const shell: FakeShell = {
    calls,
    getState: vi.fn(async () => first),
    onState: (listener) => {
      states.add(listener);
      return () => states.delete(listener);
    },
    request: vi.fn(async (method: string, path: string, body?: unknown) => {
      calls.push({ method, path, body });
      if (method === "GET" && path === "/v1/explanations") return catalog;
      // A test that answers nothing about it sees a Bee with no proxy.
      const answered = handler(method, path, body);
      if (method === "GET" && path === "/v1/network" && typeof (answered as Partial<Network> | undefined)?.connect_proxy !== "string") return noProxy;
      // ...and a dashboard with figures.
      const stats = /^\/v1\/stats\/(earnings|tokens)\?range=([a-z0-9]+)/.exec(path);
      if (method === "GET" && stats && !(answered as Partial<StatsAnswer<unknown>> | undefined)?.stats) {
        return stats[1] === "earnings" ? earningsAnswer(stats[2] as Earnings["range"]) : tokensAnswer(stats[2] as Tokens["range"]);
      }
      return answered;
    }) as Shell["request"],
    getSettings: vi.fn(async () => current),
    setSettings: vi.fn(async (change) => {
      current = { ...current, ...change };
      if (change.language && change.language !== "system") current.resolved_language = change.language;
      return current;
    }),
    appInfo: vi.fn(async () => ({ version: "1.0.0", config: "/home/a/.config/tokhive/bee.json", logs: "/home/a/Library/Logs/ai.tokhive.bee" })),
    openLogs: vi.fn(async () => {}),
    log: { path: "/home/a/Library/Logs/ai.tokhive.bee/bee.log", lines: [], own: true },
    readLog: vi.fn(async () => shell.log),
    onMenu: (listener) => {
      menus.add(listener);
      return () => menus.delete(listener);
    },
    menu: (action) => menus.forEach((listener) => listener(action)),
    retryService: vi.fn(async () => {}),
    restartService: vi.fn(async () => true),
    exportDiagnostics: vi.fn(async () => "/tmp/bee-diagnostics.json"),
    updateStatus: vi.fn(async () => update),
    onUpdate: (listener) => {
      updates.add(listener);
      return () => updates.delete(listener);
    },
    checkUpdate: vi.fn(async () => update),
    installUpdate: vi.fn(async () => {}),
    quit: vi.fn(async () => {}),
    onQuitRequest: (listener) => {
      quits.add(listener);
      return () => quits.delete(listener);
    },
    openUrl: vi.fn(async () => {}),
    pickFile: vi.fn(async () => null),
    onFileDrop: (listener) => {
      drops.add(listener);
      return () => drops.delete(listener);
    },
    copy: vi.fn(async () => {}),
    push: (next) => states.forEach((listener) => listener(next)),
    requestQuit: () => quits.forEach((listener) => listener()),
    pushUpdate: (next) => {
      update = next;
      updates.forEach((listener) => listener(next));
    },
    drop: (path) => drops.forEach((listener) => listener(path)),
    answer: (next) => {
      handler = next;
    },
  };
  return shell;
}
