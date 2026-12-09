// What the window shows, derived from the shell's snapshot.
import type { Account, Overview, PlatformId, PlatformState, QuotaWindow, Severity, StatusId, Snapshot } from "./bee";
import type { Messages } from "./i18n";

/** Platforms in the order the window lists them. */
export const PLATFORMS: PlatformId[] = ["openai", "claude", "google"];

export function isPlatform(name: string | undefined): name is PlatformId {
  return PLATFORMS.includes(name as PlatformId);
}

/** Platforms whose accounts Bee only ever signs in to itself, in the browser. */
export const BROWSER_SIGN_IN: PlatformId[] = ["google"];

/** How long "syncing" may last before the person is asked to look. */
export const STUCK_SYNCING_MS = 10 * 60 * 1000;

/** A problem that hides every account's conclusion behind one banner. */
export type GlobalIssue = "starting" | "down" | "occupied" | "replaced" | "invalid" | "reconnect";

export function globalIssue(snapshot: Snapshot): GlobalIssue | null {
  const overview = snapshot.overview;
  // An older Bee that serves no control interface holds the configuration, so
  // the app's own cannot start: say that, not just that nothing runs.
  if (snapshot.service === "stopped" && snapshot.occupied) return "occupied";
  if (snapshot.service === "stopped" || (!overview && snapshot.service !== "starting")) return "down";
  if (!overview) return "starting";
  if (overview.binding === "replaced") return "replaced";
  if (overview.binding === "invalid") return "invalid";
  if (overview.binding === "paired" && overview.connection !== "connected") return "reconnect";
  return null;
}

/** A Bee started from the command line or a system service, not by this app. */
export function runFromCommandLine(snapshot: Snapshot): boolean {
  return snapshot.service === "external" && snapshot.overview?.mode === "cli";
}

/** Whether accounts can be added and removed here: only a desktop-mode Bee manages them. */
export function managesAccounts(overview: Overview | null): boolean {
  return overview?.mode === "desktop";
}

/**
 * The accounts to show. A desktop-mode Bee lists them; one run from the
 * command line only names its sources, which then stand in for accounts.
 */
export function accountsOf(overview: Overview | null): Account[] {
  if (!overview) return [];
  if (overview.accounts) return overview.accounts;
  return overview.sources
    .filter((s): s is { name: string; platform: PlatformId } => isPlatform(s.platform))
    .map((s) => ({ id: "", platform: s.platform, source: "local" as const }));
}

/** Where docs.tokhive.ai explains each status; a status's ID is its anchor. */
export const ACCOUNT_STATUS_DOCS = "https://docs.tokhive.ai/provider/account-status";

/** Each status's severity, and whether the marketplace administrator resolves it, as Bee's SupplyStatusOf gives them. */
export const statusKinds: Record<StatusId, { severity: Severity; admin?: boolean }> = {
  ready: { severity: "ok" },
  busy: { severity: "ok" },
  exhausted: { severity: "warning" },
  throttled: { severity: "warning" },
  syncing: { severity: "info" },
  paused: { severity: "info" },
  offline: { severity: "error" },
  replacing: { severity: "info" },
  expired: { severity: "error" },
  rejected: { severity: "error" },
  unconfirmed: { severity: "error" },
  claimed: { severity: "error" },
  unverified: { severity: "error" },
  unsupported: { severity: "error" },
  pending: { severity: "warning", admin: true },
  suspended: { severity: "error", admin: true },
  blocked: { severity: "warning" },
};

/** An account's one status, or null while a global issue hides it. */
export type CardStatus = {
  id: StatusId;
  severity: Severity;
  admin: boolean;
  /** The reason Hive gave that decided it. */
  reason?: string;
  /** Where Google asked the owner to act, for an unverified account. */
  url?: string;
  /** When an exhausted quota resets. */
  until?: string;
  /** Syncing for longer than it should. */
  stuck?: boolean;
};

/** A platform's status: Bee's own, or one read from the coarser conclusion an older Bee gives. */
export function statusOf(platform: PlatformState | undefined): CardStatus {
  if (!platform) return { id: "syncing", severity: "info", admin: false };
  const given = platform.status;
  if (given && given.id in statusKinds) {
    return { id: given.id, severity: given.severity, admin: Boolean(given.admin), reason: given.reason, url: given.url, until: given.until };
  }
  const { state, reason } = platform.sharing;
  const id = legacyStatus(state, reason ?? "");
  return { id, severity: statusKinds[id].severity, admin: Boolean(statusKinds[id].admin), reason };
}

const legacyWaiting: Record<string, StatusId> = {
  quota_exhausted: "exhausted",
  rate_limited: "throttled",
  concurrency_full: "busy",
  device_draining: "replacing",
  market_not_open: "pending",
};

function legacyStatus(state: string, reason: string): StatusId {
  switch (state) {
    case "sharing":
      return "ready";
    case "syncing":
    case "paused":
    case "offline":
      return state;
    case "restricted":
      return reason === "banned" ? "suspended" : "pending";
    case "waiting":
      return legacyWaiting[reason] ?? "blocked";
    case "action":
      if (reason.endsWith("_authorization_rejected")) return "rejected";
      if (reason.endsWith("_confirmation_required")) return "unconfirmed";
      if (reason.endsWith("_account_in_use")) return "claimed";
      if (reason === "model_unavailable") return "unsupported";
      return "expired";
  }
  return "blocked";
}

export function cardStatus(account: Account, snapshot: Snapshot, syncingSince?: number, now = Date.now()): CardStatus | null {
  if (globalIssue(snapshot)) return null;
  // Not read from Hive yet: a new account is syncing.
  const status = statusOf(snapshot.platforms[account.platform]);
  if (status.id === "syncing" && syncingSince !== undefined && now - syncingSince > STUCK_SYNCING_MS) {
    return { ...status, stuck: true };
  }
  return status;
}

/** Whether an account in this status takes work. */
export function taking(id: StatusId | undefined): boolean {
  return id === "ready" || id === "busy";
}

export function summaryText(statuses: CardStatus[], t: Messages): string {
  const n = statuses.length;
  if (!n) return t.summary.none;
  const need = statuses.filter(needsPerson).length;
  if (need) return t.summary.need(need);
  const count = (...want: StatusId[]) => statuses.filter((s) => want.includes(s.id)).length;
  if (count("paused") === n) return t.summary.allPaused;
  const on = count("ready", "busy");
  if (on === n) return n === 1 ? t.summary.oneSharing : t.summary.allSharing(n);
  const parts: string[] = [];
  if (on) parts.push(t.summary.parts.sharing(on));
  if (count("syncing")) parts.push(t.summary.parts.syncing(count("syncing")));
  const waiting = n - on - count("syncing", "paused");
  if (waiting) parts.push(t.summary.parts.waiting(waiting));
  if (count("paused")) parts.push(t.summary.parts.paused(count("paused")));
  return parts.join(t.summary.join);
}

/** Whether an account needs the person: it is listed first and opened. */
export function needsPerson(status: CardStatus | null): boolean {
  return Boolean(status && (status.stuck || status.severity === "error"));
}

/** The quota window closest to running out. */
export function tightest(windows: QuotaWindow[] | null | undefined): QuotaWindow | null {
  let best: QuotaWindow | null = null;
  for (const window of windows ?? []) {
    if (window.used_percent === null) continue;
    if (!best || window.used_percent > (best.used_percent ?? -1)) best = window;
  }
  return best;
}

export type Tone = "good" | "warn" | "bad" | "idle";

export const severityTone: Record<Severity, Tone> = {
  ok: "good",
  info: "idle",
  warning: "warn",
  error: "bad",
};
