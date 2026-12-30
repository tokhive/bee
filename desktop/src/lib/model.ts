// What the window shows, derived from the shell's snapshot.
import type { Account, ApiKey, ApiKind, Overview, PlatformId, PlatformState, QuotaWindow, Severity, StatusId, Snapshot } from "./bee";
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
  unsubmitted: { severity: "warning" },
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
      if (reason.endsWith("_account_in_use") || reason.endsWith("_account_released")) return "claimed";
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

/** The official keys in the order the window lists them. */
export const API_KINDS: ApiKind[] = ["openai_api", "claude_api", "gemini_api", "vertex_api", "zhipu_api", "zhipu_coding", "kimi_coding", "kimi_api", "deepseek_api"];

/** The providers that offer more than one kind of key, asked for which first. */
export const KEY_GROUPS = { google: ["gemini_api", "vertex_api"], zhipu: ["zhipu_api", "zhipu_coding"], kimi: ["kimi_coding", "kimi_api"] } as const satisfies Record<string, readonly ApiKind[]>;

export type KeyGroup = keyof typeof KEY_GROUPS;

/** The kinds that draw on a plan's quota windows rather than a balance. */
export type PlanKind = "zhipu_coding" | "kimi_coding";

export const isPlanKind = (kind: ApiKind): kind is PlanKind => kind === "zhipu_coding" || kind === "kimi_coding";

/** How many OpenAI API keys one Provider may supply. */
export const MAX_OPENAI_KEYS = 16;

/** Whether another key of kind can be added. */
export function keyKindOpen(keys: ApiKey[], kind: ApiKind): boolean {
  const n = keys.filter((k) => k.kind === kind).length;
  return kind === "openai_api" ? n < MAX_OPENAI_KEYS : n === 0;
}

/** A key's one status, from the reasons Hive gives for it. */
export type KeyStatusId = "ready" | "syncing" | "paused" | "throttled" | "exhausted" | "offline" | "invalid" | "credit" | "nomodels" | "noplan" | "noquota" | "banned" | "blocked" | "unreadable" | "unsubmitted";

/** The statuses whose reason the window words itself; Bee explains why a key was not submitted. */
export type ExplainedKeyStatus = Exclude<KeyStatusId, "unsubmitted">;

export type KeyStatus = { id: KeyStatusId; severity: Severity; until?: string; reasons: string[] };

const keySeverity: Record<KeyStatusId, Severity> = {
  ready: "ok",
  syncing: "info",
  paused: "info",
  throttled: "warning",
  exhausted: "warning",
  offline: "error",
  invalid: "error",
  credit: "error",
  nomodels: "error",
  noplan: "warning",
  noquota: "info",
  banned: "error",
  blocked: "warning",
  unreadable: "error",
  unsubmitted: "warning",
};

/**
 * Whether Hive says a key's quota ran out, whatever its status puts first. A
 * Zhipu Coding Plan key held back is one whose window ran out; Hive says so of
 * a Kimi one by itself.
 */
export function keyQuotaSpent(key: ApiKey, reasons: string[]): boolean {
  return reasons.includes("quota_exhausted") || (key.kind === "zhipu_coding" && reasons.includes("rate_limited"));
}

/** A key's status, or null while a global issue hides it or Hive could not be asked. */
export function keyStatus(key: ApiKey, snapshot: Snapshot | null): KeyStatus | null {
  if (!snapshot || globalIssue(snapshot)) return null;
  // A key whose file Bee cannot read takes no work, whatever Hive last
  // said of it; the tray (key_status in state.rs) says the same.
  if (key.problem) return { id: "unreadable", severity: keySeverity.unreadable, reasons: [] };
  // Without Hive's word, what Bee last met is all there is to say.
  if (!key.supply) return key.submission_problem ? { id: "unsubmitted", severity: keySeverity.unsubmitted, reasons: [] } : null;
  const { reasons, key_fingerprint, ready, blocked_until } = key.supply;
  const has = (reason: string) => reasons.includes(reason);
  let id: KeyStatusId;
  if (has("banned")) id = "banned";
  else if (has("api_key_invalid")) id = "invalid";
  else if (has("api_key_out_of_credit")) id = "credit";
  else if (has("manually_paused")) id = "paused";
  else if (!key_fingerprint || has("api_key_not_registered") || has("api_key_unverified")) id = "syncing";
  else if (has("api_key_no_models")) id = "nomodels";
  else if (has("plan_not_configured")) id = "noplan";
  else if (has("quota_exhausted")) id = "exhausted";
  else if (has("quota_unknown")) id = "noquota";
  else if (has("rate_limited")) id = keyQuotaSpent(key, reasons) ? "exhausted" : "throttled";
  else if (has("offline")) id = "offline";
  else if (ready) id = "ready";
  else id = "blocked";
  // Hive waits for a key, or a reading of it, that Bee could not hand over. A
  // limit that ends by itself does not hide that Hive holds no key (offline);
  // a key Hive calls ready is held, whatever a later attempt met.
  const waits = id === "syncing" || id === "noquota" || id === "offline";
  const limited = id === "throttled" || id === "exhausted";
  if (key.submission_problem && (waits || (limited && has("offline")))) id = "unsubmitted";
  return { id, severity: keySeverity[id], until: blocked_until, reasons };
}

/** Whether a key in this status needs the person: listed first and opened. */
export function keyNeedsPerson(status: KeyStatus | null): boolean {
  return status?.severity === "error";
}
