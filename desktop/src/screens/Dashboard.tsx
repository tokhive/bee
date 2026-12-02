// The first page: who this computer is linked to, whether Bee is connected,
// how many accounts share, and what the TokHive account earned and served.
// Earnings and tokens are the whole account's, every Bee of it together.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { PageHeader, dotTone, useAccountCounts, useConnection } from "../app/chrome";
import { BarChart, LineChart, TipRow, type LineSeries } from "../components/charts";
import { Segmented } from "../components/ui/segmented";
import type { BeeError, Language } from "../lib/bee";
import { maskEmail, planLabel } from "../lib/format";
import type { Messages } from "../lib/i18n";
import { managesAccounts } from "../lib/model";
import {
  bucketFull,
  bucketLabel,
  bucketParts,
  clock,
  hitRate,
  money,
  moneyShort,
  percent,
  tokens as tokenCount,
  useStats,
  type EarningSource,
  type Earnings,
  type EarningsRange,
  type StatsState,
  type TokenCounts,
  type Tokens,
  type TokensRange,
} from "../lib/stats";
import { cn } from "../lib/utils";

/** The production console, whose address the account card leaves out. */
const PRODUCTION_HOST = "console.tokhive.ai";

function StatCard({ label, value, hint, onClick }: { label: string; value: React.ReactNode; hint: React.ReactNode; onClick?: () => void }) {
  const body = (
    <>
      <div className="text-xs text-muted">{label}</div>
      <div className="mt-1.5 flex min-w-0 items-center gap-[7px] truncate text-[15px] font-semibold">{value}</div>
      <div className="mt-0.5 truncate text-xs text-muted">{hint}</div>
    </>
  );
  const box = "min-w-0 rounded-xl border border-line bg-card p-4 text-left";
  return onClick ? (
    <button type="button" onClick={onClick} className={cn(box, "cursor-pointer text-fg hover:border-line-strong")}>
      {body}
    </button>
  ) : (
    <div className={box}>{body}</div>
  );
}

function Card({ label, className, children }: { label: string; className?: string; children: React.ReactNode }) {
  return (
    <section aria-label={label} className={cn("min-w-0 rounded-xl border border-line bg-card p-4", className)}>
      {children}
    </section>
  );
}

/** A large amount, its currency set small beside it. */
function Amount({ value, currency, language }: { value: string | number; currency: string; language: Language }) {
  const text = money(value, currency, language);
  const unit = ` ${currency}`;
  if (!text.endsWith(unit)) return <>{text}</>;
  return (
    <>
      {text.slice(0, -unit.length)}
      <span className="ml-1 text-[0.45em] font-medium tracking-normal text-muted">{currency}</span>
    </>
  );
}

function hostOf(hive: string | undefined): string {
  if (!hive) return "";
  try {
    return new URL(hive).host;
  } catch {
    return hive;
  }
}

const platformNames: Record<string, string> = { openai: "OpenAI", claude: "Claude", google: "Google" };

/** A source's name in the window's language: OpenAI Pro, Claude API, Google reseller. */
function sourceName(source: EarningSource, d: Messages["dashboard"]): string {
  const name = platformNames[source.platform] ?? source.platform;
  if (source.supply === "api") return d.sourceApi(name);
  if (source.supply === "reseller") return d.sourceReseller(name);
  return source.plan ? `${name} ${planLabel(source.plan)}` : name;
}

/**
 * What a section shows instead of figures it does not have: a placeholder and
 * why, never zeros, so no one reads "no earnings". A Hive without the
 * statistics gets the web link instead.
 */
function Missing({ state, onWeb }: { state: StatsState<unknown>; onWeb?: () => void }) {
  const { t, explain } = useApp();
  const d = t.dashboard;
  if (state.loading) {
    return (
      <div className="flex h-[180px] items-center justify-center text-[13px] text-muted">
        <span className="spinner mr-1.5" aria-hidden="true" />
        {d.loading}
      </div>
    );
  }
  const unsupported = state.error?.code === "BEE-STATS-UNSUPPORTED";
  return (
    <div className="flex h-[180px] flex-col items-center justify-center gap-2 px-6 text-center text-[13px] text-muted">
      <div className="font-semibold text-fg2">{unsupported ? d.earnings : d.noData}</div>
      <div>{unsupported ? d.unsupported : reasonOf(state.error, explain)}</div>
      {onWeb && (
        <button type="button" className="cursor-pointer border-0 bg-transparent p-0 font-medium text-accent hover:underline" onClick={onWeb}>
          {d.earningsOpen} ↗
        </button>
      )}
    </div>
  );
}

function reasonOf(error: BeeError | null, explain: ReturnType<typeof useApp>["explain"]): string {
  if (!error) return "";
  const e = explain(error.code);
  return e.known ? e.title : error.message || e.title;
}

function EarningsSection({ state, range, setRange, language, onWeb }: { state: StatsState<Earnings>; range: EarningsRange; setRange: (r: EarningsRange) => void; language: Language; onWeb: () => void }) {
  const { t } = useApp();
  const d = t.dashboard;
  const earnings = state.answer?.stats ?? null;
  const currency = earnings?.currency ?? "USDT";
  const rangeName = d.earningRanges[range];
  const series = earnings?.series ?? [];
  const rangeTotal = series.reduce((sum, b) => sum + Number(b.amount || 0), 0);
  const sources = earnings?.sources ?? [];
  const topSource = Math.max(0, ...sources.map((s) => Number(s.amount)));
  const unsupported = !earnings && state.error?.code === "BEE-STATS-UNSUPPORTED";
  // A Hive without the figures: only the way to the web.
  if (unsupported) {
    return (
      <Card label={d.earnings} className="mt-3">
        <h2 className="m-0 text-[13.5px] font-semibold">{d.earnings}</h2>
        <Missing state={state} onWeb={onWeb} />
      </Card>
    );
  }
  return (
    <div className="mt-3 grid grid-cols-[260px_minmax(0,1fr)] gap-3">
      <Card label={d.earnings} className="flex flex-col">
        <div className="text-xs text-muted">{d.lifetime}</div>
        <div className="mt-1.5 text-[34px] leading-[1.1] font-semibold tracking-[-.02em] tabular-nums" data-testid="earnings-total">
          {earnings ? <Amount value={earnings.total} currency={currency} language={language} /> : "—"}
        </div>
        <div className="mt-4 text-xs text-muted">{d.month}</div>
        <div className="mt-1 text-[22px] font-semibold tracking-[-.01em] tabular-nums" data-testid="earnings-month">
          {earnings ? <Amount value={earnings.month} currency={currency} language={language} /> : "—"}
        </div>
        <div className="mt-4 text-xs text-muted">{rangeName}</div>
        <div className="mt-0.5 font-semibold tabular-nums">{earnings ? money(rangeTotal, currency, language) : "—"}</div>
        <div className="mt-auto flex items-center justify-between gap-2 border-t border-line pt-3.5 text-xs text-muted">
          <span>{d.accountWide}</span>
          <button type="button" className="cursor-pointer border-0 bg-transparent p-0 font-medium text-accent hover:underline" onClick={onWeb}>
            {d.details} ↗
          </button>
        </div>
      </Card>
      <Card label={d.trend}>
        <div className="flex items-center gap-2.5">
          <h2 className="m-0 text-[13.5px] font-semibold">{d.trend}</h2>
          <div className="ml-auto">
            <Segmented<EarningsRange> label={d.trend} value={range} options={(["today", "7d", "30d"] as const).map((k) => [k, d.earningRanges[k]])} onChange={setRange} />
          </div>
        </div>
        {earnings ? (
          <>
            <div className="mt-2">
              <BarChart
                data={series.map((b) => ({ at: b.at, value: Number(b.amount) }))}
                label={d.earningsChart(rangeName, money(rangeTotal, currency, language))}
                axis={(v) => moneyShort(v, language)}
                valueLabel={(v) => moneyShort(v, language)}
                tickLabel={(at) => bucketLabel(at, earnings.bucket)}
                tickPlace={earnings.bucket === "hour" ? (i) => bucketParts(series[i]?.at ?? "").hour : undefined}
                tooltip={(bar) => (
                  <>
                    <div className="mb-1 text-muted">{bucketFull(bar.at, earnings.bucket, language)}</div>
                    <TipRow swatch="var(--earn)" label={d.seriesEarnings} value={money(bar.value, currency, language)} />
                  </>
                )}
              />
            </div>
            <div className="mt-3.5 border-t border-line pt-3">
              <div className="text-xs text-muted">{d.sources(rangeName)}</div>
              {sources.length === 0 ? (
                <div className="mt-2 text-xs text-muted">{d.noEarnings}</div>
              ) : (
                <ul className="m-0 list-none p-0">
                  {sources.map((s) => (
                    <li key={`${s.supply}:${s.platform}:${s.plan}`} className="mt-2.5">
                      <div className="flex justify-between gap-3 text-[12.5px]">
                        <span>{sourceName(s, d)}</span>
                        <b className="font-semibold tabular-nums">{money(s.amount, currency, language)}</b>
                      </div>
                      <div className="mt-[5px] h-1.5 overflow-hidden rounded-[3px] bg-sunken" aria-hidden="true">
                        <div className="h-full rounded-[3px] bg-earn" style={{ width: `${topSource > 0 ? (Number(s.amount) / topSource) * 100 : 0}%` }} />
                      </div>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </>
        ) : (
          <Missing state={state} />
        )}
      </Card>
    </div>
  );
}

type TokenKey = keyof TokenCounts;
const TOKEN_KEYS: TokenKey[] = ["input", "output", "cache_creation", "cache_read"];
const TOKEN_COLORS: Record<TokenKey, string> = { input: "var(--s1)", output: "var(--s2)", cache_creation: "var(--s3)", cache_read: "var(--s4)" };

function Mini({ label, value, full, color }: { label: string; value: string; full?: string; color?: string }) {
  return (
    <div className="min-w-0 rounded-lg bg-sunken px-2.5 py-2">
      <div className="flex items-center gap-1.5 truncate text-[11.5px] text-muted">
        {color && <i className="inline-block size-[7px] flex-none rounded-full" style={{ background: color }} aria-hidden="true" />}
        {label}
      </div>
      <div className="mt-0.5 text-[15px] font-semibold tabular-nums" title={full}>
        {value}
      </div>
    </div>
  );
}

function TokensSection({ state, range, setRange, language, onWeb }: { state: StatsState<Tokens>; range: TokensRange; setRange: (r: TokensRange) => void; language: Language; onWeb: () => void }) {
  const { t } = useApp();
  const d = t.dashboard;
  const [hidden, setHidden] = React.useState<Set<TokenKey>>(new Set());
  const data = state.answer?.stats ?? null;
  const locale = language === "zh" ? "zh-CN" : "en-US";
  const full = (n: number) => n.toLocaleString(locale);
  const series: LineSeries<TokenKey>[] = TOKEN_KEYS.map((key) => ({ key, label: d.tokenKinds[key], color: TOKEN_COLORS[key], fill: key === "cache_read" }));
  const unsupported = !data && state.error?.code === "BEE-STATS-UNSUPPORTED";
  const toggle = (key: TokenKey) =>
    setHidden((current) => {
      const next = new Set(current);
      if (next.has(key)) next.delete(key);
      else if (next.size < TOKEN_KEYS.length - 1) next.add(key);
      return next;
    });
  return (
    <Card label={d.tokens} className="mt-3">
      <div className="flex items-center gap-2.5">
        <h2 className="m-0 text-[13.5px] font-semibold">{d.tokens}</h2>
        <span className="text-xs text-muted">{d.accountWide}</span>
        <div className={cn("ml-auto", unsupported && "hidden")}>
          <Segmented<TokensRange> label={d.tokens} value={range} options={(["24h", "7d", "30d"] as const).map((k) => [k, d.tokenRanges[k]])} onChange={setRange} />
        </div>
      </div>
      {data ? (
        <>
          <div className="mt-3.5 mb-2.5 grid grid-cols-6 gap-2">
            {(() => {
              const tt = data.totals;
              const all = tt.input + tt.output + tt.cache_creation + tt.cache_read;
              return (
                <>
                  <Mini label={d.tokenTotal} value={tokenCount(all)} full={full(all)} />
                  {TOKEN_KEYS.map((key) => (
                    <Mini key={key} label={d.tokenKinds[key]} value={tokenCount(tt[key])} full={full(tt[key])} color={TOKEN_COLORS[key]} />
                  ))}
                  <Mini label={d.hitRate} value={percent(hitRate(tt))} />
                </>
              );
            })()}
          </div>
          <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
            {series.map((s) => (
              <button
                key={s.key}
                type="button"
                aria-pressed={!hidden.has(s.key)}
                onClick={() => toggle(s.key)}
                className={cn(
                  "inline-flex h-6 cursor-pointer items-center gap-1.5 rounded-full border border-line bg-transparent px-2.5 text-xs text-fg2",
                  hidden.has(s.key) && "text-faint line-through",
                )}
              >
                <i className={cn("inline-block h-[3px] w-3 rounded-sm", hidden.has(s.key) && "opacity-30")} style={{ background: s.color }} aria-hidden="true" />
                {s.label}
              </button>
            ))}
            <span className="ml-1 text-xs text-muted">{d.legendHint}</span>
          </div>
          <LineChart<TokenKey, Tokens["series"][number]>
            data={data.series}
            series={series}
            hidden={hidden}
            label={d.tokensChart(d.tokenRanges[range])}
            axis={(v) => tokenCount(v)}
            tickLabel={(p) => (data.bucket === "hour" && bucketParts(p.at).hour === 0 ? bucketLabel(p.at, "day") : bucketLabel(p.at, data.bucket))}
            tickPlace={data.bucket === "hour" ? (i) => bucketParts(data.series[i]?.at ?? "").hour : undefined}
            tooltip={(p) => (
              <>
                <div className="mb-1 text-muted">{bucketFull(p.at, data.bucket, language)}</div>
                {series.map((s) => (
                  <TipRow key={s.key} swatch={s.color} line label={s.label} value={full(p[s.key])} dim={hidden.has(s.key)} />
                ))}
                <div className="mt-1 border-t border-line pt-1">
                  <TipRow label={d.hitRate} value={percent(hitRate(p))} />
                </div>
              </>
            )}
          />
        </>
      ) : (
        <Missing state={state} onWeb={unsupported ? onWeb : undefined} />
      )}
    </Card>
  );
}

/**
 * Spins while `busy`, and once started finishes the turn it is on, so a quick
 * answer still shows one whole turn instead of a twitch. `icon` goes on the
 * element that turns.
 */
function useSpin(busy: boolean): { on: boolean; icon: React.RefObject<HTMLSpanElement | null> } {
  const [on, setOn] = React.useState(busy);
  const icon = React.useRef<HTMLSpanElement>(null);
  const still = React.useRef(busy);
  still.current = busy;
  React.useEffect(() => {
    if (busy) setOn(true);
    // With reduced motion nothing turns, so there is no turn to wait for.
    else if (window.matchMedia?.("(prefers-reduced-motion: reduce)").matches) setOn(false);
  }, [busy]);
  React.useEffect(() => {
    const el = icon.current;
    if (!el) return;
    // Listened to directly: React picks a prefixed name where AnimationEvent is missing.
    const turned = () => !still.current && setOn(false);
    el.addEventListener("animationiteration", turned);
    return () => el.removeEventListener("animationiteration", turned);
  }, []);
  return { on, icon };
}

const RefreshIcon = (
  <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="M20 11a8 8 0 1 0-2.3 5.7M20 4v7h-7" />
  </svg>
);

export function Dashboard() {
  const { snapshot, t, shell, language } = useApp();
  const { go } = useNav();
  const connection = useConnection();
  const counts = useAccountCounts();
  const overview = snapshot?.overview ?? null;
  const owner = maskEmail(overview?.device?.owner_email);
  const host = hostOf(overview?.hive);
  const d = t.dashboard;
  const [earningsRange, setEarningsRange] = React.useState<EarningsRange>("7d");
  const [tokensRange, setTokensRange] = React.useState<TokensRange>("24h");
  const [refresh, setRefresh] = React.useState(0);
  const paired = overview?.binding === "paired";
  const earnings = useStats<Earnings>(shell, "earnings", earningsRange, refresh, paired);
  const tokens = useStats<Tokens>(shell, "tokens", tokensRange, refresh, paired);

  // ⌘R asks again without reloading the page.
  React.useEffect(() => shell.onMenu((action) => action === "refresh" && setRefresh((n) => n + 1)), [shell]);

  const onWeb = () => overview?.hive && shell.openUrl(`${overview.hive.replace(/\/$/, "")}/earnings`);
  const answers = [earnings.answer, tokens.answer].filter((a) => a !== null);
  const stale = answers.find((a) => a.stale);
  const oldest = answers.map((a) => a.fetched_at).sort()[0];
  const spinning = useSpin(earnings.fetching || tokens.fetching);

  return (
    <>
      <PageHeader title={t.nav.dashboard}>
        {stale ? (
          <span className="inline-flex items-center gap-1.5 rounded-full bg-warn-bg px-2 py-0.5 text-xs text-warn" role="status">
            {d.stale(clock(stale.fetched_at))}
          </span>
        ) : (
          oldest && <span className="text-xs text-muted">{d.updated(clock(oldest))}</span>
        )}
        <button
          type="button"
          onClick={() => setRefresh((n) => n + 1)}
          title={`${d.refresh} ⌘R`}
          aria-label={d.refresh}
          aria-busy={spinning.on}
          className="inline-flex size-[30px] cursor-pointer items-center justify-center rounded-[7px] border border-line-strong bg-btn2 text-fg2 hover:bg-hover"
        >
          <span ref={spinning.icon} className={cn("inline-flex", spinning.on && "motion-safe:animate-spin")}>
            {RefreshIcon}
          </span>
        </button>
      </PageHeader>
      <div className="min-h-0 flex-1 overflow-auto px-6 pb-6">
        <div className="grid grid-cols-3 gap-3">
          <StatCard label={d.account} value={owner || "—"} hint={host && host !== PRODUCTION_HOST ? host : d.accountBound} onClick={() => go({ name: "settings" })} />
          <StatCard
            label={d.connection}
            value={
              <>
                <i className={cn("inline-block size-[7px] flex-none rounded-full", dotTone[connection.tone])} aria-hidden="true" />
                {connection.label}
              </>
            }
            hint={connection.hint}
          />
          <StatCard
            label={d.accounts}
            value={counts.all ? d.sharing(counts.on) : d.noAccounts}
            hint={
              counts.all ? (
                <>
                  {d.total(counts.all)}
                  {counts.need > 0 && <span className="text-bad"> · {d.needs(counts.need)}</span>}
                </>
              ) : (
                d.addAccount
              )
            }
            onClick={() => go(counts.all || !managesAccounts(overview) ? { name: "accounts" } : { name: "add", step: "platform" })}
          />
        </div>
        <EarningsSection state={earnings} range={earningsRange} setRange={setEarningsRange} language={language} onWeb={onWeb} />
        <TokensSection state={tokens} range={tokensRange} setRange={setTokensRange} language={language} onWeb={onWeb} />
      </div>
    </>
  );
}
