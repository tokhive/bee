// What the window knows about Bee: the shell's snapshot (pushed as
// "bee://state") and the answers of Bee's local control interface.

export type ServiceState = "starting" | "running" | "external" | "stopped";

export type Problem = { code: string; message: string; reason?: Localized };

export type PairingStatus = "" | "pending" | "completed" | "expired" | "cancelled" | "failed";

export type Pairing = {
  status: PairingStatus;
  user_code?: string;
  verification_url?: string;
  expires_at?: string;
  waiting_for_old_device?: boolean;
  problem?: Problem;
};

export type PlatformId = "openai" | "claude" | "google";

/** What to do with an account when the device switches TokHive account. */
export type Handover = "carry" | "remove";

/** An account Hive registered for this TokHive account that this computer has no sign-in for. */
export type HiveAccount = { platform: PlatformId; account_fingerprint: string; status: string };

export type Account = {
  id: string;
  platform: PlatformId;
  /** The official client's sign-in here, an imported file, or Bee's own browser sign-in. */
  source: "local" | "import" | "oauth";
  email?: string;
  plan?: string;
  fingerprint?: string;
  added_at?: string;
};

export type Overview = {
  version: string;
  pid: number;
  mode: "cli" | "desktop";
  hive: string;
  binding: "unpaired" | "paired" | "replaced" | "invalid";
  device: { id: string; name: string; owner_email: string } | null;
  pairing?: Pairing;
  connection: "connecting" | "connected" | "disconnected";
  problem?: Problem;
  sources: { name: string; platform?: string }[];
  accounts?: Account[];
};

/** The older, coarser conclusion; a Bee that predates SupplyStatus gives only this. */
export type SharingState = "sharing" | "syncing" | "paused" | "waiting" | "action" | "restricted" | "offline";

/**
 * A platform's one status, as `bee status`, Hive's device page and
 * docs.tokhive.ai/provider/account-status name it.
 */
export type StatusId =
  | "ready"
  | "busy"
  | "exhausted"
  | "throttled"
  | "syncing"
  | "paused"
  | "offline"
  | "replacing"
  | "expired"
  | "rejected"
  | "unconfirmed"
  | "claimed"
  | "unverified"
  | "unsupported"
  | "pending"
  | "suspended"
  | "blocked"
  /** Not one of the docs' statuses: this Bee could not hand Hive the credential. */
  | "unsubmitted";

export type Severity = "ok" | "info" | "warning" | "error";

/** Bee's beewire.SupplyStatus. Summary and Steps are English only, for `bee status`. */
export type SupplyStatus = {
  id: StatusId;
  label: string;
  severity: Severity;
  summary: string;
  steps?: string[];
  admin?: boolean;
  /** The reason the status was chosen for. */
  reason?: string;
  /** Where the upstream asked the owner to act, for an unverified account. */
  url?: string;
  /** When an exhausted quota resets. */
  until?: string;
};

/** What the upstream asked of the account's owner while refusing its requests. */
export type SupplyNotice = { reason: string; url?: string; at: string };

/** The Provider that holds an account another one tried to register; Hive masks the email. */
export type AccountHolder = { email: string; since?: string; bee_online: boolean; bee_last_seen_at?: string };

export type QuotaWindow = {
  scope?: string;
  seconds: number;
  used_percent: number | null;
  reset_at?: string;
};

export type PlatformState = {
  /** Absent from a Bee that predates it. */
  status?: SupplyStatus;
  sharing: { state: SharingState; reason?: string };
  supply: { platform: string; paused: boolean; ready: boolean; reasons: string[]; notice?: SupplyNotice; holder?: AccountHolder };
  capabilities: {
    status: string;
    plan?: string;
    observed_at?: string;
    windows: QuotaWindow[] | null;
  };
  /** What kept Bee from handing Hive the credential, when the status is "unsubmitted". */
  submission_problem?: Problem;
};

/** The proxy for Bee's connections to the official services, and optionally to Hive. */
export type Network = {
  /** What Bee uses after its next start. */
  connect_proxy: string;
  /** Whether Bee's connections to Hive also go through connect_proxy after its next start. Absent from a Bee that predates the choice. */
  hive_via_proxy?: boolean;
  /** What it uses now. */
  active_proxy: string;
  /** "desktop" (changeable here), "egress" (set in Bee's own configuration) or "". */
  source: "" | "desktop" | "egress";
  editable: boolean;
  /** The Bee process has HTTPS_PROXY, which wins over connect_proxy. */
  env_override: boolean;
  restart_required: boolean;
};

export type NetworkCheck = {
  ok: boolean;
  target: string;
  problem?: { code: string; message: string };
  /** The way to Hive through the proxy, when that was asked for and could be tried. */
  hive?: { ok: boolean; target: string; problem?: { code: string; message: string } };
};

export type Snapshot = {
  service: ServiceState;
  overview: Overview | null;
  platforms: Record<string, PlatformState>;
  tray: "good" | "attention" | "paused" | "off";
  summary: string;
  /** Set while no Bee answers but another process holds the device configuration. */
  occupied?: { pid: number | null } | null;
  /** GET /v1/review; absent from a Bee that predates PR review in the app. */
  review?: Review | null;
};

/** A CLI Bee runs PR reviews with. */
export type ReviewExecutorId = "claude" | "agy";

export type ReviewExecutor = {
  executor: ReviewExecutorId;
  /** missing: not found; blocked: a third-party API setting refused it; not_ready: agy not signed in or no sandbox; unchecked: agy is checked once reviews are on. */
  state: "ready" | "missing" | "blocked" | "not_ready" | "unchecked";
  path?: string;
  version?: string;
  reason?: string;
  fix?: string;
  /** Third-party settings reviews ignore. */
  warnings?: string[];
};

export type ReviewTask = {
  id: string;
  executor: ReviewExecutorId;
  repository: string;
  pull_request: number;
  model: string;
  started_at: string;
  /** The buyer's cost so far, in US dollars. */
  cost_usd?: string;
};

/** Agent mode PR review tasks, as GET /v1/review answers. */
export type Review = {
  /** The switch in Hive, for every Bee of the account; absent when Hive could not be asked. */
  enabled?: boolean;
  problem?: Problem;
  /** False for a Bee that cannot take review tasks at all. */
  available: boolean;
  executors: ReviewExecutor[];
  running: ReviewTask[];
  concurrency: number;
  /** While Claude's usage limit holds new tasks back. */
  paused_until?: string;
};

/** The official API keys the app adds: OpenAI's, Claude's, Google's two (Gemini API and Vertex AI), Zhipu's two, Kimi's two and DeepSeek's. */
export type ApiKind = "openai_api" | "claude_api" | "gemini_api" | "vertex_api" | "zhipu_api" | "zhipu_coding" | "kimi_coding" | "kimi_api" | "deepseek_api";

/** What Hive says of one official key, Bee's beewire.OfficialAPISupply. */
export type OfficialSupply = {
  platform: string;
  /** Empty while Hive holds no key with this fingerprint for the Provider. */
  key_fingerprint: string;
  ready: boolean;
  reasons: string[];
  /** Selected models the key reaches that TokHive sells. */
  models: string[];
  /** Models the key reaches that TokHive does not sell. */
  unsold_models: string[];
  /** Models the upstream refused the key. */
  denied_models: string[];
  max_concurrent: number;
  /** When an upstream rate limit on the key ends. */
  blocked_until?: string;
};

/** An official API key, as GET /v1/api-keys lists it. The key itself never leaves Bee. */
export type ApiKey = {
  id: string;
  kind: ApiKind;
  name?: string;
  last4?: string;
  key_fingerprint?: string;
  /** desktop: added here, so it can be changed here; egress: written into Bee's configuration by hand. */
  managed: "desktop" | "egress";
  added_at?: string;
  /** The models selected for the key; the OpenAI API keys share theirs. */
  models: string[];
  /** A Vertex AI key's Google Cloud project. */
  project?: string;
  /** Absent while Hive cannot be asked. */
  supply?: OfficialSupply;
  /** Why Bee cannot read the key's file. */
  problem?: Problem;
  /** What kept Bee from handing Hive the key the last time it tried. */
  submission_problem?: Problem;
  /** What Zhipu, Kimi or DeepSeek last said the key has left; absent until Bee could ask. */
  usage?: KeyUsage;
  /** The models the key's listing showed when the app added or replaced it; none for a key written by hand. */
  listed_models?: string[];
  /** In the answer to adding an OpenAI API key: the models it reaches that the shared selection leaves out. */
  unselected_models?: string[];
};

/** What a Zhipu, Kimi or DeepSeek key has left: a Coding Plan's windows, a pay-as-you-go account's balance. */
export type KeyUsage = {
  observed_at: string;
  /** The Coding Plan's tier, as Zhipu names it: lite, pro, max. */
  plan?: string;
  windows?: QuotaWindow[];
  /** The account's available balance in yuan, two places. */
  balance?: string;
  /** The balance in dollars, for a DeepSeek account that holds some; it may hold yuan as well. */
  balance_usd?: string;
  /** A Kimi membership's Extra Usage setting; absent when Kimi does not say. */
  extra_usage?: ExtraUsage;
};

/** Whether a Kimi membership goes on past its quota at the expense of the member's balance. */
export type ExtraUsage = {
  enabled: boolean;
  /** The most it may take in a month, two places; absent without a cap. */
  monthly_limit?: string;
  /** What it took this month; absent when Kimi does not say. */
  monthly_used?: string;
  /** The currency of both, as CNY. */
  currency?: string;
};

/** What a key's model listing showed: POST /v1/api-keys/check. */
export type ApiKeyCheck = { kind: ApiKind; models: string[]; last4: string };

export type Detection = {
  platform: PlatformId;
  available: boolean;
  email?: string;
  plan?: string;
  fingerprint?: string;
  problem?: Problem;
};

/** A browser sign-in Bee runs for an account. */
export type Authorization = {
  id: string;
  platform: PlatformId;
  status: "pending" | "completed" | "failed" | "expired" | "cancelled";
  url?: string;
  expires_at: string;
  /** The browser cannot come back by itself: the address it ends on is pasted here. */
  manual: boolean;
  /** The same sign-in ending on a page that shows a code to paste (Claude). */
  code_url?: string;
  account_id?: string;
  email?: string;
  plan?: string;
  fingerprint?: string;
  problem?: Problem;
};

export type Localized = { en: string; zh: string };

export type Explanation = {
  code: string;
  category: string;
  action?: string;
  title: Localized;
  cause: Localized;
  fix: Localized;
  fix_import?: Localized;
  /** For an account Bee signed in to in the browser. */
  fix_oauth?: Localized;
  /** For an official API key, which has no sign-in. */
  cause_key?: Localized;
  fix_key?: Localized;
};

export type Language = "zh" | "en";

export type Settings = {
  autostart: boolean;
  keep_in_tray: boolean;
  notify: boolean;
  language: "system" | "zh" | "en";
  /** The colour mode: follow the system, or always light or dark. */
  theme: Theme;
  /** Keep the computer from sleeping while an account is sharing. */
  prevent_sleep: boolean;
  /** The sidebar shows icons only. */
  sidebar_collapsed: boolean;
  /** The Claude Code and Antigravity CLI chosen for PR reviews; null lets Bee look for them. */
  review_claude_path?: string | null;
  review_agy_path?: string | null;
  resolved_language: Language;
  tray_available: boolean;
};

export type Theme = "system" | "light" | "dark";

export type SettingsChange = Partial<Pick<Settings, "autostart" | "keep_in_tray" | "notify" | "language" | "theme" | "prevent_sleep" | "sidebar_collapsed">> & {
  /** A path, or an empty string to let Bee look again. */
  review_claude_path?: string;
  review_agy_path?: string;
};

/** The end of the log of the Bee the app started. */
export type LogTail = {
  /** Where the log is kept. */
  path: string;
  /** Its last lines, oldest first; empty when there is no log yet. */
  lines: string[];
  /** False when the Bee was started elsewhere and writes its log there. */
  own: boolean;
};

/** What the app menu or the tray menu asks of the window. */
export type MenuAction = "dashboard" | "accounts" | "review" | "logs" | "settings" | "refresh" | "add";

export type AppInfo = { version: string; config: string; logs: string };

/** The app's own update, as the shell reports it. */
export type UpdateState =
  | { state: "idle" }
  /** This build has no update key (a development build). */
  | { state: "unconfigured" }
  | { state: "checking" }
  | { state: "up_to_date" }
  | { state: "available"; version: string; notes: string | null }
  | { state: "downloading"; version: string; downloaded: number; total: number | null }
  | { state: "restarting"; version: string }
  | { state: "failed"; stage: "check" | "download" | "install"; message: string; version: string | null };

/** A failed request: Bee unreachable (status 0) or an error Bee answered with. */
export class BeeError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message || code);
    this.status = status;
    this.code = code;
  }
}

export function toBeeError(err: unknown): BeeError {
  if (err instanceof BeeError) return err;
  if (err && typeof err === "object" && "code" in err) {
    const e = err as { status?: number; code: string; message?: string };
    return new BeeError(e.status ?? 0, e.code, e.message ?? "");
  }
  return new BeeError(0, "error", String(err));
}

/** Everything the window asks of the shell. Tests pass a fake. */
export interface Shell {
  getState(): Promise<Snapshot>;
  onState(listener: (snapshot: Snapshot) => void): () => void;
  /** Bee's control interface; only /v1/ paths. Throws BeeError. */
  request<T>(method: string, path: string, body?: unknown): Promise<T>;
  getSettings(): Promise<Settings>;
  setSettings(change: SettingsChange): Promise<Settings>;
  appInfo(): Promise<AppInfo>;
  /** Shows the folder that holds Bee's log in the system's file manager. */
  openLogs(): Promise<void>;
  /** The last lines of Bee's log. */
  readLog(lines: number): Promise<LogTail>;
  /** The app menu's page and refresh items. */
  onMenu(listener: (action: MenuAction) => void): () => void;
  /** Asks the shell to start the background service again now. */
  retryService(): Promise<void>;
  /** Restarts the Bee the app started, for a setting that applies at start; false when the Bee is not the app's own. */
  restartService(): Promise<boolean>;
  /** Saves Bee's diagnostic report where the person chooses; null if cancelled. */
  exportDiagnostics(): Promise<string | null>;
  updateStatus(): Promise<UpdateState>;
  onUpdate(listener: (state: UpdateState) => void): () => void;
  /** Asks the update endpoint now. */
  checkUpdate(): Promise<UpdateState>;
  /** Installs the update the last check found and restarts the app. */
  installUpdate(): Promise<void>;
  /** Quits the app, stopping the app's own Bee. */
  quit(): Promise<void>;
  /** The shell asks the window to confirm quitting (the tray's Quit). */
  onQuitRequest(listener: () => void): () => void;
  openUrl(url: string): Promise<void>;
  pickFile(title: string): Promise<string | null>;
  onFileDrop(listener: (path: string) => void): () => void;
  copy(text: string): Promise<void>;
}
