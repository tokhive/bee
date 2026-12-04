// The dashboard's figures: what the TokHive account earned and how many
// tokens its accounts served, as Bee passes them on from Hive
// (GET /v1/stats/earnings and /v1/stats/tokens).
import * as React from "react";
import { BeeError, toBeeError, type Language, type PlatformId, type Shell } from "./bee";

export type EarningsRange = "today" | "7d" | "30d";
export type TokensRange = "24h" | "7d" | "30d";

export type EarningSource = {
  platform: PlatformId | string;
  plan: string;
  /** A subscription account, an official API key, or an API reseller. */
  supply: "subscription" | "api" | "reseller";
  label: string;
  amount: string;
};

export type Earnings = {
  generated_at: string;
  currency: string;
  total: string;
  month: string;
  range: EarningsRange;
  bucket: "hour" | "day";
  /** Every bucket of the range, oldest first; `at` is the local start, "2026-11-21T00:00". */
  series: { at: string; amount: string }[];
  sources: EarningSource[];
};

export type TokenCounts = { input: number; output: number; cache_creation: number; cache_read: number };

export type Tokens = {
  generated_at: string;
  range: TokensRange;
  bucket: "hour" | "day";
  totals: TokenCounts & { requests: number };
  series: (TokenCounts & { at: string })[];
};

/** Bee's answer: Hive's figures, when Bee fetched them, and whether Bee could not update them since. */
export type StatsAnswer<T> = { stats: T; fetched_at: string; stale: boolean; problem?: { code: string; message: string } };

export type StatsState<T> = {
  answer: StatsAnswer<T> | null;
  /** Why the last request failed, when there are no figures to show. */
  error: BeeError | null;
  loading: boolean;
  /** A request is on its way, whether or not figures are already shown. */
  fetching: boolean;
};

/** How often an open dashboard asks again. */
export const STATS_INTERVAL = 60_000;

function timeZone(): string | undefined {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || undefined;
  } catch {
    return undefined;
  }
}

/**
 * Keeps one statistic for one range: asks when the range is chosen, every
 * minute while the window shows, and again when `refresh` changes. Figures
 * already shown stay while a new answer is on its way, and stay when it fails.
 */
export function useStats<T>(shell: Shell, kind: "earnings" | "tokens", range: string, refresh: number, enabled: boolean): StatsState<T> {
  const [state, setState] = React.useState<StatsState<T>>({ answer: null, error: null, loading: enabled, fetching: false });
  const kept = React.useRef(new Map<string, StatsAnswer<T>>());

  React.useEffect(() => {
    if (!enabled) return;
    let live = true;
    const zone = timeZone();
    const path = `/v1/stats/${kind}?range=${range}${zone ? `&tz=${encodeURIComponent(zone)}` : ""}`;
    const shown = kept.current.get(range) ?? null;
    setState({ answer: shown, error: null, loading: !shown, fetching: false });
    const load = () => {
      if (document.visibilityState === "hidden") return;
      setState((s) => ({ ...s, fetching: true }));
      shell
        .request<StatsAnswer<T>>("GET", path)
        .then((answer) => {
          if (!answer || typeof answer !== "object" || !answer.stats || typeof answer.stats !== "object") throw new BeeError(0, "error", "Bee answered without statistics");
          if (!live) return;
          kept.current.set(range, answer);
          setState({ answer, error: null, loading: false, fetching: false });
        })
        .catch((err) => {
          if (!live) return;
          const error = toBeeError(err);
          const last = kept.current.get(range) ?? null;
          // Bee itself keeps the last figures; if it cannot be asked, the
          // window shows its own, marked stale.
          setState({ answer: last && { ...last, stale: true, problem: { code: error.code, message: error.message } }, error: last ? null : error, loading: false, fetching: false });
        });
    };
    load();
    const timer = window.setInterval(load, STATS_INTERVAL);
    const onVisible = () => document.visibilityState === "visible" && load();
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      live = false;
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [shell, kind, range, refresh, enabled]);

  return state;
}

/** "2026-11-21T14:00" → its parts, read as written (the bucket is already local). */
export function bucketParts(at: string): { month: number; day: number; hour: number } {
  const [date = "", time = ""] = at.split("T");
  const [, month, day] = date.split("-").map(Number);
  const [hour] = time.split(":").map(Number);
  return { month: month || 0, day: day || 0, hour: hour || 0 };
}

const pad = (n: number) => String(n).padStart(2, "0");

/** The axis label: 14:00 for an hour, 11/21 for a day. */
export function bucketLabel(at: string, bucket: "hour" | "day"): string {
  const p = bucketParts(at);
  return bucket === "hour" ? `${pad(p.hour)}:00` : `${p.month}/${p.day}`;
}

const monthsEn = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/** The tooltip's date: 11月21日 or Nov 21, with the hour span for an hour. */
export function bucketFull(at: string, bucket: "hour" | "day", language: Language): string {
  const p = bucketParts(at);
  const date = language === "zh" ? `${p.month}月${p.day}日` : `${monthsEn[p.month - 1] ?? ""} ${p.day}`;
  if (bucket === "day") return date;
  return `${date} ${pad(p.hour)}:00–${pad((p.hour + 1) % 24)}:00`;
}

/** An amount as people read money: two decimals, "< 0.01" for a sliver, in Hive's currency. */
export function money(amount: string | number, currency: string, language: Language): string {
  const n = typeof amount === "number" ? amount : Number(amount);
  const value = Number.isFinite(n) ? n : 0;
  const locale = language === "zh" ? "zh-CN" : "en-US";
  const text = value > 0 && value < 0.01 ? "< 0.01" : value.toLocaleString(locale, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  if (currency === "USD") return value > 0 && value < 0.01 ? "< $0.01" : `$${text}`;
  return `${text} ${currency}`;
}

/** The number alone, for an axis or a bar's label. */
export function moneyShort(value: number, language: Language): string {
  const locale = language === "zh" ? "zh-CN" : "en-US";
  if (value > 0 && value < 0.01) return "< 0.01";
  return value.toLocaleString(locale, { minimumFractionDigits: value >= 100 ? 0 : 2, maximumFractionDigits: value >= 100 ? 0 : 2 });
}

/** 1234 → 1.2K, 3_400_000 → 3.4M; below 1000 as is. */
export function tokens(n: number): string {
  const abs = Math.abs(n);
  const short = (v: number, unit: string) => `${v >= 100 ? Math.round(v) : Number(v.toFixed(1))}${unit}`;
  if (abs >= 1e9) return short(n / 1e9, "B");
  if (abs >= 1e6) return short(n / 1e6, "M");
  if (abs >= 1e3) return short(n / 1e3, "K");
  return String(Math.round(n));
}

/** Cache reads as a share of all input; null when there was no input. */
export function hitRate(c: TokenCounts): number | null {
  const input = c.input + c.cache_creation + c.cache_read;
  return input > 0 ? c.cache_read / input : null;
}

export function percent(rate: number | null): string {
  return rate === null ? "—" : `${(rate * 100).toFixed(1)}%`;
}

/** HH:MM of an instant, in this computer's time. */
export function clock(iso: string | undefined): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** A round number at or above max, for an axis's top. */
export function niceMax(max: number): number {
  if (!(max > 0)) return 1;
  const exp = Math.pow(10, Math.floor(Math.log10(max)));
  for (const step of [1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10]) {
    if (step * exp >= max) return step * exp;
  }
  return 10 * exp;
}
