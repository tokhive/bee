// One official API key as a row of the shared accounts list, in the same
// columns as an account: its provider, its name and last four characters,
// pay-as-you-go or Coding Plan, what its vendor says it has left (a Coding Plan's
// quota, a pay-as-you-go account's balance), its status in TokHive and what
// can be done. Opening it shows why, every quota window, the models it shares
// and its details. A key written into Bee's configuration by hand is only
// shown: the app changes nothing it did not add.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { Button } from "../components/ui/button";
import { Callout, PlatformMark } from "../components/ui/bits";
import { Dialog, DialogClose, DialogContent, DialogFooter, DialogTitle } from "../components/ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "../components/ui/dropdown-menu";
import { Term } from "../components/ui/term";
import type { ApiKey, ExtraUsage, KeyUsage } from "../lib/bee";
import { describeError } from "../lib/errors";
import { monthDay, planLabel, resetTime, shortFingerprint, staleMinutes, windowName } from "../lib/format";
import { isPlanKind, keyNeedsPerson, keyQuotaSpent, severityTone, tightest, type KeyStatus, type PlanKind } from "../lib/model";
import { cn } from "../lib/utils";
import { ROW_GRID, WindowItem, WindowSummary } from "./AccountRow";
import { Unsubmitted } from "./Unsubmitted";

const dotTones = { good: "bg-good", warn: "bg-warn", bad: "bg-bad", idle: "border-[1.5px] border-current" };
const textTones = { good: "text-good", warn: "text-warn", bad: "text-bad", idle: "text-muted" };

/** The key's name in the list: its own, or its provider's, with its last four characters. */
export function useKeyLabel(): (key: ApiKey) => string {
  const { t } = useApp();
  return (key) => t.keys.label(key.name || t.keys.kinds[key.kind].name, key.last4);
}

function KeyPill({ status }: { status: KeyStatus }) {
  const { t } = useApp();
  const tone = severityTone[status.severity];
  return (
    <span className={cn("inline-flex items-center gap-1.5 text-[12.5px] font-semibold whitespace-nowrap", textTones[tone])}>
      {status.id === "syncing" ? (
        <span className="spinner !size-2.5 !border-[1.5px]" aria-hidden="true" />
      ) : (
        <i className={cn("inline-block size-[7px] flex-none rounded-full", dotTones[tone])} aria-hidden="true" />
      )}
      {t.keys.status[status.id]}
    </span>
  );
}

/** An amount as its currency writes it: ¥200.00. */
function money(amount: string, currency = ""): string {
  const sign = { CNY: "¥", USD: "$" }[currency];
  return sign ? sign + amount : `${amount} ${currency}`.trim();
}

/** A pay-as-you-go account's balances: yuan, dollars, or both; undefined when none was read. */
function balances(usage?: KeyUsage): string | undefined {
  const held = [usage?.balance && money(usage.balance, "CNY"), usage?.balance_usd && money(usage.balance_usd, "USD")].filter(Boolean);
  return held.length ? held.join(" + ") : undefined;
}

/** What a plan's key asks of the person. Kimi's says how Extra Usage is set, when a recent reading tells. */
function PlanNote({ kind, extra }: { kind: PlanKind; extra?: ExtraUsage }) {
  const { t } = useApp();
  const k = t.keys;
  let note: string = k.planNote[kind];
  let calm = false;
  if (extra && !extra.enabled) [note, calm] = [k.extraUsage.off, true];
  else if (extra?.monthly_limit) [note, calm] = [k.extraUsage.capped(money(extra.monthly_limit, extra.currency), extra.monthly_used && money(extra.monthly_used, extra.currency)), true];
  else if (extra) note = k.extraUsage.uncapped;
  return <p className={cn("m-0 text-xs", calm ? "text-muted" : "text-warn")}>{note}</p>;
}

function Chips({ models, tone }: { models: string[]; tone?: "warn" | "muted" }) {
  return (
    <div className="flex flex-wrap gap-1.5">
      {models.map((m) => (
        <span
          key={m}
          className={cn(
            "rounded-md border px-1.5 py-px font-mono text-[11.5px]",
            tone === "warn" ? "border-[color-mix(in_srgb,var(--warn)_40%,var(--line))] text-warn" : tone === "muted" ? "border-line text-muted" : "border-line-strong text-fg2",
          )}
        >
          {m}
        </span>
      ))}
    </div>
  );
}

export function ApiKeyRow({ apiKey: key, status }: { apiKey: ApiKey; status: KeyStatus | null }) {
  const { t, shell, snapshot, explain, toast, reloadKeys } = useApp();
  const { go } = useNav();
  const k = t.keys;
  const label = useKeyLabel()(key);
  const kind = k.kinds[key.kind];
  const own = key.managed === "desktop";
  const fp = shortFingerprint(key.key_fingerprint);
  const attention = keyNeedsPerson(status) || Boolean(key.problem);
  const [open, setOpen] = React.useState(attention);
  React.useEffect(() => {
    if (attention) setOpen(true);
  }, [attention]);
  const [busy, setBusy] = React.useState<string | null>(null);
  const [opError, setOpError] = React.useState<{ text: string; retry: () => void } | null>(null);
  const [dialog, setDialog] = React.useState<"rename" | "remove" | "models" | null>(null);
  const detailId = React.useId();
  const supply = key.supply;
  const registered = Boolean(supply?.key_fingerprint);
  const id = status?.id;

  const setPaused = async (paused: boolean) => {
    setBusy(paused ? t.card.pausing : t.card.resuming);
    setOpError(null);
    try {
      await shell.request("PUT", `/v1/api-keys/${key.id}/supply`, { paused });
      await reloadKeys();
      toast(paused ? t.card.paused : t.card.resumed);
    } catch (err) {
      const { text, known, code } = describeError(err, explain, t);
      const why = k.errors[code] ?? (known ? text : `${text}${t.card.unchanged}`);
      setOpError({ text: t.card.failed(paused ? t.card.pauseFailed : t.card.resumeFailed, why), retry: () => setPaused(paused) });
      setOpen(true);
    } finally {
      setBusy(null);
    }
  };

  // After the Provider tops up, Hive takes the key back from this Bee, as the
  // console's Retry does.
  const reenable = async () => {
    setBusy(k.reenabling);
    setOpError(null);
    try {
      await shell.request("POST", `/v1/api-keys/${key.id}/resume`);
      await reloadKeys();
      toast(k.reenabled);
    } catch (err) {
      const { text, known, code } = describeError(err, explain, t);
      const why = k.errors[code] ?? (known ? text : `${text}${t.card.unchanged}`);
      setOpError({ text: t.card.failed(k.reenableFailed, why), retry: reenable });
      setOpen(true);
    } finally {
      setBusy(null);
    }
  };

  const copyNumber = async () => {
    await shell.copy(fp);
    toast(k.copied(fp));
  };

  let main: React.ReactNode = null;
  if (busy) {
    main = (
      <Button variant="secondary" size="sm" busy>
        {busy}
      </Button>
    );
  } else if (id === "paused") {
    main = (
      <Button size="sm" onClick={() => setPaused(false)}>
        {t.card.resume}
      </Button>
    );
  } else if (status && registered && !keyNeedsPerson(status)) {
    main = (
      <Button variant="secondary" size="sm" onClick={() => setPaused(true)}>
        {t.card.pause}
      </Button>
    );
  } else if (id === "credit" && registered) {
    main = (
      <Button size="sm" onClick={reenable}>
        {k.reenable}
      </Button>
    );
  } else if ((id === "invalid" || id === "unreadable") && own) {
    main = (
      <Button size="sm" onClick={() => go({ name: "add", step: "key", kind: key.kind, replacingKey: key })}>
        {k.menu.replace}
      </Button>
    );
  }

  // The quota column: a plan's window closest to running out, a
  // pay-as-you-go account's balance, and otherwise no quota window,
  // which the plan column already explains. Hive's word that the quota ran
  // out wins over a reading that may be minutes old.
  const usage = key.usage;
  // An old reading is not shown as what is left now; the details date it.
  const stale = staleMinutes(usage?.observed_at);
  const tight = tightest(usage?.windows);
  const balance = balances(usage);
  const broke = balance !== undefined && Number(usage?.balance ?? 0) <= 0 && Number(usage?.balance_usd ?? 0) <= 0;
  const resets = resetTime(status?.until, t);
  // Hive may say either beside a reason that comes first in the status.
  const spent = status !== null && keyQuotaSpent(key, status.reasons);
  // Hive lacks a reading Bee could not hand over: Bee's own still tells.
  const unknown = id !== "unsubmitted" && status?.reasons.includes("quota_unknown");
  let quota: React.ReactNode;
  if (isPlanKind(key.kind) && spent) quota = <span className="text-[12.5px] text-warn">{resets ? k.quotaOut(resets) : k.quotaSpent}</span>;
  else if (isPlanKind(key.kind) && stale !== null) quota = <span className="text-[12.5px] text-faint">{t.quota.updated(stale)}</span>;
  else if (isPlanKind(key.kind) && tight && !unknown) quota = <WindowSummary window={tight} name={windowName(tight, t)} />;
  else if (isPlanKind(key.kind)) quota = <span className="text-[12.5px] text-faint">{k.noQuota}</span>;
  else if (balance !== undefined) quota = <span className={cn("text-[12.5px] tabular-nums", broke ? "text-warn" : "text-fg2")}>{k.balance(balance)}</span>;
  else quota = <span className="text-[12.5px] text-faint">{k.payg}</span>;

  // A key written by hand is mended in egress.json, as the note says.
  const fix = id && !(id === "unreadable" && !own) ? k.fix[id] : undefined;
  const toggle = () => setOpen((was) => !was);
  const hive = snapshot?.overview?.hive?.replace(/\/$/, "");
  return (
    <article className={cn("rounded-xl border border-line bg-card", attention && "border-[color-mix(in_srgb,var(--bad)_45%,var(--line))]")} aria-label={label}>
      <div
        className={cn(ROW_GRID, "cursor-pointer px-3.5 py-3")}
        onClick={(e) => {
          if (!(e.target as HTMLElement).closest("button, a, [role=menuitem]")) toggle();
        }}
      >
        <div className="flex min-w-0 items-center gap-2.5 font-semibold">
          <PlatformMark platform={key.kind} />
          <span className="truncate">{kind.name}</span>
        </div>
        <div className="min-w-0">
          <div className="truncate font-medium">{label}</div>
          <div className="flex min-w-0 gap-1.5 text-xs text-muted">
            <span className="truncate">{own ? k.apiKey : k.egress}</span>
            <span className="@min-[760px]:hidden">· {kind.plan}</span>
          </div>
        </div>
        <div className="hidden @min-[760px]:block">
          <span className="inline-block max-w-full truncate rounded-md border border-line-strong px-[7px] py-px align-middle text-xs whitespace-nowrap text-fg2" title={kind.plan}>{kind.plan}</span>
        </div>
        <div className="min-w-0 truncate">{quota}</div>
        <div>{status && <KeyPill status={status} />}</div>
        <div className="flex items-center justify-end gap-1">
          {main}
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label={t.card.more}
                className="h-7 w-[28px] cursor-pointer rounded-md border border-transparent bg-transparent text-base leading-none text-muted hover:border-line hover:bg-sunken data-[state=open]:border-line data-[state=open]:bg-sunken"
              >
                ⋯
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent>
              {own && <DropdownMenuItem onSelect={() => setDialog("rename")}>{k.menu.rename}</DropdownMenuItem>}
              {own && <DropdownMenuItem onSelect={() => go({ name: "add", step: "key", kind: key.kind, replacingKey: key })}>{k.menu.replace}</DropdownMenuItem>}
              {fp && <DropdownMenuItem onSelect={copyNumber}>{k.menu.copy}</DropdownMenuItem>}
              {own && (
                <DropdownMenuItem destructive onSelect={() => setDialog("remove")}>
                  {k.menu.remove}
                </DropdownMenuItem>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
          <button
            type="button"
            aria-expanded={open}
            aria-controls={detailId}
            aria-label={open ? t.card.collapse : t.card.expand}
            onClick={toggle}
            className="grid h-7 w-6 cursor-pointer place-items-center rounded-md border-0 bg-transparent text-muted hover:bg-sunken"
          >
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" className={cn("transition-transform", open && "rotate-180")}>
              <path d="m6 9 6 6 6-6" />
            </svg>
          </button>
        </div>
      </div>
      {open && (
        <div id={detailId} className="grid gap-x-6 gap-y-4 border-t border-line px-3.5 pt-3.5 pb-4 @min-[760px]:grid-cols-[minmax(0,1fr)_260px] @min-[760px]:pl-[54px]">
          <div className="flex min-w-0 flex-col gap-2.5">
            {opError && (
              <div role="alert" className="flex items-center gap-2 rounded-md bg-bad-bg px-2.5 py-1.5 text-[12.5px] text-bad">
                <span aria-hidden="true">⛔</span>
                <span className="min-w-0 flex-1">{opError.text}</span>
                <Button variant="secondary" className="ml-auto" onClick={opError.retry}>
                  {t.card.retry}
                </Button>
              </div>
            )}
            {key.problem && (
              <Callout tone="bad">
                {k.unreadable}
                {key.problem.message}
              </Callout>
            )}
            {status?.id === "unsubmitted" && <Unsubmitted problem={key.submission_problem} source="key" />}
            {status && status.id !== "unsubmitted" && (
              <div className={cn("text-[13px]", id === "ready" || id === "syncing" || id === "paused" ? "text-muted" : undefined)}>
                {k.reason[status.id]}
                {(id === "throttled" || id === "exhausted") && status.until && ` ${k.until(resetTime(status.until, t))}`}
                {fix && (
                  <div className="mt-0.5 text-muted">
                    {t.card.how}
                    {fix}
                  </div>
                )}
                {id === "blocked" && status.reasons.length > 0 && <pre className="mt-1.5 mb-0 rounded-md bg-sunken p-2 font-mono text-[11.5px] whitespace-pre-wrap">{status.reasons.join("\n")}</pre>}
              </div>
            )}
            {isPlanKind(key.kind) && !unknown && usage?.windows?.length ? (
              <div>
                <div className="mb-1.5 text-[11.5px] text-faint">
                  {t.quota.head}
                  {usage.plan && ` · ${k.tier(planLabel(usage.plan))}`}
                  {stale !== null && ` · ${t.quota.updated(stale)}`}
                </div>
                <div className="flex flex-col gap-2.5" role="list" aria-label={t.quota.label}>
                  {usage.windows.map((window, i) => (
                    <WindowItem key={i} window={window} name={windowName(window, t)} />
                  ))}
                </div>
              </div>
            ) : null}
            {isPlanKind(key.kind) && <PlanNote kind={key.kind} extra={stale === null ? usage?.extra_usage : undefined} />}
            {!own && <p className="m-0 text-xs text-muted">{k.egressNote}</p>}
            <div className="flex flex-col gap-2">
              <div className="flex items-center justify-between gap-2">
                <span className="text-[11.5px] text-faint">{k.models.head}</span>
                {own && (
                  <button type="button" className="cursor-pointer border-0 bg-transparent p-0 text-xs text-fg underline underline-offset-2" onClick={() => setDialog("models")}>
                    {k.models.select}
                  </button>
                )}
              </div>
              {/* What Hive sells of the key's models; until Hive says, what Bee selected. */}
              {supply && registered ? (
                supply.models.length ? (
                  <Chips models={supply.models} />
                ) : (
                  <span className="text-xs text-muted">{k.models.none}</span>
                )
              ) : (
                <Chips models={key.models} tone="muted" />
              )}
              {supply && supply.denied_models.length > 0 && (
                <div className="flex flex-col gap-1">
                  <span className="text-[11.5px] text-warn">
                    {k.models.denied} · {k.models.deniedNote}
                  </span>
                  <Chips models={supply.denied_models} tone="warn" />
                </div>
              )}
              {supply && supply.unsold_models.length > 0 && (
                <details className="text-xs text-muted">
                  <summary className="cursor-pointer">{k.models.unsold(supply.unsold_models.length)}</summary>
                  <div className="mt-1.5">
                    <Chips models={supply.unsold_models} tone="muted" />
                  </div>
                </details>
              )}
            </div>
          </div>
          <div className="min-w-0">
            <dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs text-muted">
              {fp && (
                <>
                  <dt>
                    <Term help={t.terms.numberHelp}>{k.number}</Term>
                  </dt>
                  <dd className="m-0 font-mono text-[11.5px] text-fg2">{fp}</dd>
                </>
              )}
              {key.added_at && (
                <>
                  <dt>{k.addedAt}</dt>
                  <dd className="m-0 text-fg2">{monthDay(key.added_at)}</dd>
                </>
              )}
              <dt>{k.source}</dt>
              <dd className="m-0 text-fg2">{own ? k.apiKey : k.egress}</dd>
              {key.project && (
                <>
                  <dt>{k.projectHead}</dt>
                  <dd className="m-0 font-mono text-[11.5px] break-all text-fg2">{key.project}</dd>
                </>
              )}
              {balance !== undefined && (
                <>
                  <dt>{k.balanceHead}</dt>
                  <dd className={cn("m-0 tabular-nums", broke ? "text-warn" : "text-fg2")}>
                    {balance}
                    {stale !== null && <span className="text-muted"> · {t.quota.updated(stale)}</span>}
                  </dd>
                </>
              )}
            </dl>
            {hive && (
              <button type="button" className="mt-3 cursor-pointer border-0 bg-transparent p-0 text-xs text-muted underline" onClick={() => shell.openUrl(`${hive}/devices`).catch(() => {})}>
                {k.concurrency}
              </button>
            )}
          </div>
        </div>
      )}
      {own && dialog === "rename" && <RenameDialog apiKey={key} onClose={() => setDialog(null)} />}
      {own && dialog === "remove" && <RemoveKeyDialog apiKey={key} label={label} onClose={() => setDialog(null)} />}
      {own && dialog === "models" && <ModelsDialog apiKey={key} onClose={() => setDialog(null)} />}
    </article>
  );
}

function ErrorLine({ text }: { text: string }) {
  return (
    <div role="alert" className="flex items-center gap-2 rounded-md bg-bad-bg px-2.5 py-1.5 text-[12.5px] text-bad">
      <span aria-hidden="true">⛔</span>
      {text}
    </div>
  );
}

function RenameDialog({ apiKey: key, onClose }: { apiKey: ApiKey; onClose: () => void }) {
  const { t, shell, toast, explain, reloadKeys } = useApp();
  const k = t.keys;
  const [name, setName] = React.useState(key.name ?? "");
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const inputId = React.useId();
  const save = async () => {
    setBusy(true);
    setError(null);
    try {
      await shell.request("PATCH", `/v1/api-keys/${key.id}`, { name: name.trim() });
      await reloadKeys();
      toast(k.rename.done);
      onClose();
    } catch (err) {
      setError(t.card.failed(k.rename.failed, describeError(err, explain, t).text));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog open onOpenChange={(next) => !next && !busy && onClose()}>
      <DialogContent>
        <DialogTitle>{k.rename.title}</DialogTitle>
        <form
          className="flex flex-col gap-1.5"
          onSubmit={(e) => {
            e.preventDefault();
            if (!busy) save();
          }}
        >
          <label htmlFor={inputId} className="text-[12.5px] text-muted">
            {k.rename.label}
          </label>
          <input
            id={inputId}
            value={name}
            maxLength={40}
            autoFocus
            placeholder={k.namePlaceholder(k.kinds[key.kind].name)}
            onChange={(e) => setName(e.target.value)}
            className="rounded-lg border border-line-strong bg-card px-2.5 py-1.5 text-[13px] text-fg"
          />
        </form>
        {error && <ErrorLine text={error} />}
        <DialogFooter>
          <DialogClose asChild>
            <Button variant="secondary" disabled={busy}>
              {k.rename.cancel}
            </Button>
          </DialogClose>
          <Button busy={busy} onClick={save}>
            {k.rename.save}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function RemoveKeyDialog({ apiKey: key, label, onClose }: { apiKey: ApiKey; label: string; onClose: () => void }) {
  const { t, shell, toast, explain, reloadKeys } = useApp();
  const k = t.keys;
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const remove = async () => {
    setBusy(true);
    setError(null);
    try {
      await shell.request("DELETE", `/v1/api-keys/${key.id}`);
      await reloadKeys();
      toast(k.remove.done(label));
      onClose();
    } catch (err) {
      const { text, known } = describeError(err, explain, t);
      setError(t.card.failed(k.remove.failed, known ? text : `${text}${t.remove.unchanged}`));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog open onOpenChange={(next) => !next && !busy && onClose()}>
      <DialogContent>
        <DialogTitle>{k.remove.title(label)}</DialogTitle>
        <p className="m-0 text-[13.5px]">{k.remove.text}</p>
        {error && <ErrorLine text={error} />}
        <DialogFooter>
          <DialogClose asChild>
            <Button variant="secondary" disabled={busy}>
              {k.remove.cancel}
            </Button>
          </DialogClose>
          <Button variant="danger" busy={busy} onClick={remove}>
            {busy ? k.remove.busy : error ? t.remove.retry : k.remove.confirm}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/**
 * The models a kind's keys share: those selected, those each key of the kind
 * reached when it was checked, and those Hive named. Any other comes back by
 * its ID.
 */
function ModelsDialog({ apiKey: key, onClose }: { apiKey: ApiKey; onClose: () => void }) {
  const { t, shell, toast, explain, reloadKeys, apiKeys } = useApp();
  const m = t.keys.modelsDialog;
  const known = React.useMemo(() => {
    const kin = (apiKeys ?? []).filter((k) => k.kind === key.kind);
    const all = [...key.models, ...kin.flatMap((k) => k.listed_models ?? []), ...(key.supply?.unsold_models ?? []), ...(key.supply?.denied_models ?? [])];
    return [...new Set(all)];
  }, [key, apiKeys]);
  const [options, setOptions] = React.useState(known);
  const [chosen, setChosen] = React.useState(() => new Set(key.models));
  const [extra, setExtra] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const extraId = React.useId();
  const addExtra = () => {
    const id = extra.trim();
    if (!id) return;
    if (!options.includes(id)) setOptions((was) => [...was, id]);
    setChosen((was) => new Set(was).add(id));
    setExtra("");
  };
  const save = async () => {
    const models = options.filter((o) => chosen.has(o));
    if (!models.length) return setError(m.atLeastOne);
    setBusy(true);
    setError(null);
    try {
      await shell.request("PUT", "/v1/api-keys/models", { kind: key.kind, models });
      await reloadKeys();
      toast(m.saved);
      onClose();
    } catch (err) {
      setError(t.card.failed(m.failed, describeError(err, explain, t).text));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog open onOpenChange={(next) => !next && !busy && onClose()}>
      <DialogContent className="w-[460px]">
        <DialogTitle>{m.title}</DialogTitle>
        {key.kind === "openai_api" && <p className="m-0 text-xs text-muted">{m.shared}</p>}
        <div className="flex max-h-[300px] flex-col gap-1 overflow-auto rounded-lg border border-line p-2">
          {options.map((o) => (
            <label key={o} className="flex cursor-pointer items-center gap-2 rounded px-1 py-0.5 font-mono text-[12.5px] hover:bg-sunken">
              <input
                type="checkbox"
                checked={chosen.has(o)}
                onChange={(e) =>
                  setChosen((was) => {
                    const next = new Set(was);
                    if (e.target.checked) next.add(o);
                    else next.delete(o);
                    return next;
                  })
                }
              />
              {o}
            </label>
          ))}
        </div>
        <form
          className="flex items-center gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            addExtra();
          }}
        >
          <label htmlFor={extraId} className="sr-only">
            {m.add}
          </label>
          <input
            id={extraId}
            value={extra}
            placeholder={m.add}
            spellCheck={false}
            onChange={(e) => setExtra(e.target.value)}
            className="min-w-0 flex-1 rounded-lg border border-line-strong bg-card px-2.5 py-1 font-mono text-[12.5px] text-fg"
          />
          <Button variant="secondary" type="submit" disabled={!extra.trim()}>
            {m.addButton}
          </Button>
        </form>
        {error && <ErrorLine text={error} />}
        <DialogFooter>
          <DialogClose asChild>
            <Button variant="secondary" disabled={busy}>
              {m.cancel}
            </Button>
          </DialogClose>
          <Button busy={busy} onClick={save}>
            {m.save}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
