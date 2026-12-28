// Everything the screens share: the shell, Bee's snapshot, the app's settings,
// the words to use and Bee's explanations of reason codes.
import * as React from "react";
import { toBeeError, type Account, type ApiKey, type AppInfo, type Explanation, type Language, type Settings, type SettingsChange, type Shell, type Snapshot } from "../lib/bee";
import { localize } from "../lib/format";
import { messages, type Messages } from "../lib/i18n";
import { accountsOf, statusOf } from "../lib/model";

/** Bee's explanation in the window's language; `both` is the cause and the fix as one passage. */
export type Explained = { known: boolean; title: string; cause: string; fix: string; both: string; category: string; action?: string };

/** What the explanation is about: an account by where its sign-in came from, or an official API key. */
type ExplainedFor = Account["source"] | "key";

type AppValue = {
  shell: Shell;
  snapshot: Snapshot | null;
  settings: Settings | null;
  info: AppInfo | null;
  language: Language;
  t: Messages;
  explain: (code: string | undefined, source?: ExplainedFor) => Explained;
  updateSettings: (change: SettingsChange) => Promise<void>;
  toast: (text: string) => void;
  toastText: string | null;
  /** When each platform was first seen syncing, for the "taking long" hint. */
  syncingSince: Record<string, number>;
  /** When the connection to TokHive was last seen dropping. */
  disconnectedSince: number | null;
  /**
   * Whether Bee's explanations have been read (or could not be), so a card
   * never shows a general sentence for a moment before its real words.
   */
  explanationsReady: boolean;
  /**
   * The official API keys, from GET /v1/api-keys; null while a desktop-mode
   * Bee has not listed them, or for a Bee that cannot add them.
   */
  apiKeys: ApiKey[] | null;
  /** Lists the keys again now, after a change. */
  reloadKeys: () => Promise<void>;
};

const AppContext = React.createContext<AppValue | null>(null);

export function useApp(): AppValue {
  const value = React.useContext(AppContext);
  if (!value) throw new Error("useApp outside AppProvider");
  return value;
}

/** What each listed key has left, to tell whether two listings agree on it. */
const usagesOf = (keys: ApiKey[]) => keys.map((key) => [`${key.id} ${key.key_fingerprint}`, JSON.stringify(key.usage ?? null)] as const);

export function AppProvider({ shell, children }: { shell: Shell; children: React.ReactNode }) {
  const [snapshot, setSnapshot] = React.useState<Snapshot | null>(null);
  const [settings, setSettings] = React.useState<Settings | null>(null);
  const [info, setInfo] = React.useState<AppInfo | null>(null);
  const [catalog, setCatalog] = React.useState<Record<string, Explanation>>({});
  const [explanationsReady, setExplanationsReady] = React.useState(false);
  const [toastText, setToastText] = React.useState<string | null>(null);
  const [syncingSince, setSyncingSince] = React.useState<Record<string, number>>({});
  const [disconnectedSince, setDisconnectedSince] = React.useState<number | null>(null);
  const toastTimer = React.useRef<number | undefined>(undefined);
  const [apiKeys, setApiKeys] = React.useState<ApiKey[] | null>(null);

  React.useEffect(() => {
    let live = true;
    const stop = shell.onState((next) => live && setSnapshot(next));
    shell.getState().then((first) => live && setSnapshot((current) => current ?? first));
    shell.getSettings().then((s) => live && setSettings(s));
    shell.appInfo().then((i) => live && setInfo(i)).catch(() => {});
    return () => {
      live = false;
      stop();
    };
  }, [shell]);

  const reachable = Boolean(snapshot?.overview);
  const catalogEmpty = Object.keys(catalog).length === 0;
  React.useEffect(() => {
    if (!reachable || !catalogEmpty) return;
    shell
      .request<{ explanations: Explanation[] }>("GET", "/v1/explanations")
      .then((answer) => {
        const byCode: Record<string, Explanation> = {};
        for (const entry of answer.explanations ?? []) byCode[entry.code] = entry;
        setCatalog(byCode);
      })
      .catch(() => {})
      .finally(() => setExplanationsReady(true));
    // Do not hold the window back for long if Bee is slow to answer.
    const giveUp = window.setTimeout(() => setExplanationsReady(true), 3000);
    return () => window.clearTimeout(giveUp);
  }, [shell, reachable, catalogEmpty]);

  // Track how long accounts sync and how long TokHive has been unreachable.
  React.useEffect(() => {
    if (!snapshot) return;
    const now = Date.now();
    setSyncingSince((previous) => {
      const next: Record<string, number> = {};
      for (const account of accountsOf(snapshot.overview)) {
        if (statusOf(snapshot.platforms[account.platform]).id === "syncing") next[account.platform] = previous[account.platform] ?? now;
      }
      return next;
    });
    const overview = snapshot.overview;
    const dropped = overview?.binding === "paired" && overview.connection !== "connected";
    setDisconnectedSince((since) => (dropped ? (since ?? now) : null));
  }, [snapshot]);

  // The keys are not in the shell's snapshot: the window asks Bee for them
  // whenever the snapshot changes, which a read does not cause, and every
  // 15 seconds besides, since what Hive says of a key comes with no event.
  const desktop = snapshot?.overview?.mode === "desktop";
  // A listing can wait seconds for a vendor's quota while a later one answers
  // at once, so each has a turn and none replaces the list of a later one.
  // The order they were asked in does not say which quota is the newer, nor
  // whether a missing one was withdrawn: when listings that ran together
  // disagree on one, Bee is asked once more after the last of them.
  const keysAsked = React.useRef(0);
  const keysShown = React.useRef(0);
  const listing = React.useRef({ running: 0, usages: new Map<string, string>(), disagree: false });
  const [keysUnsettled, setKeysUnsettled] = React.useState(0);
  const reloadKeys = React.useCallback(async () => {
    const turn = ++keysAsked.current;
    const show = (keys: ApiKey[] | null) => {
      if (turn < keysShown.current) return;
      keysShown.current = turn;
      setApiKeys(keys);
    };
    if (!desktop) return show(null);
    const together = listing.current;
    together.running++;
    try {
      const answer = await shell.request<{ keys?: ApiKey[] } | undefined>("GET", "/v1/api-keys");
      const keys = Array.isArray(answer?.keys) ? answer.keys : null;
      for (const [key, usage] of usagesOf(keys ?? [])) {
        if ((together.usages.get(key) ?? usage) !== usage) together.disagree = true;
        together.usages.set(key, usage);
      }
      show(keys);
    } catch (err) {
      // A Bee from before API keys in the app answers 404.
      if (toBeeError(err).status === 404) show(null);
    } finally {
      if (--together.running === 0) {
        if (together.disagree) setKeysUnsettled((count) => count + 1);
        listing.current = { running: 0, usages: new Map(), disagree: false };
      }
    }
  }, [shell, desktop]);
  React.useEffect(() => {
    reloadKeys();
  }, [reloadKeys, snapshot, keysUnsettled]);
  React.useEffect(() => {
    if (!desktop) return;
    const timer = window.setInterval(reloadKeys, 15000);
    return () => window.clearInterval(timer);
  }, [desktop, reloadKeys]);

  const language: Language = settings?.resolved_language ?? (navigator.language.toLowerCase().startsWith("zh") ? "zh" : "en");
  const t = messages[language];

  React.useEffect(() => {
    document.documentElement.lang = language === "zh" ? "zh-CN" : "en";
  }, [language]);

  const explain = React.useCallback(
    (code: string | undefined, source?: ExplainedFor): Explained => {
      const entry = code ? catalog[code] : undefined;
      if (!entry) return { known: false, title: t.errors.generic, cause: t.errors.generic, fix: t.errors.tryAgain, both: t.errors.tryAgain, category: "error" };
      const cause = localize((source === "key" && entry.cause_key) || entry.cause, language);
      let special: Explanation["fix"] | undefined;
      if (source === "import") special = entry.fix_import;
      else if (source === "oauth") special = entry.fix_oauth;
      else if (source === "key") special = entry.fix_key;
      const fix = localize(special ?? entry.fix, language);
      return {
        known: true,
        title: localize(entry.title, language),
        cause,
        fix,
        // Chinese sentences run on; English ones need a space between.
        both: language === "zh" ? `${cause}${fix}` : `${cause} ${fix}`,
        category: entry.category,
        action: entry.action,
      };
    },
    [catalog, language, t],
  );

  const toast = React.useCallback((text: string) => {
    setToastText(text);
    window.clearTimeout(toastTimer.current);
    toastTimer.current = window.setTimeout(() => setToastText(null), 2400);
  }, []);

  const updateSettings = React.useCallback(
    async (change: SettingsChange) => {
      setSettings(await shell.setSettings(change));
    },
    [shell],
  );

  const value: AppValue = { shell, snapshot, settings, info, language, t, explain, updateSettings, toast, toastText, syncingSince, disconnectedSince, explanationsReady, apiKeys, reloadKeys };
  return <AppContext.Provider value={value}>{children}</AppContext.Provider>;
}
