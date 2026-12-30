// One account as a row of the shared accounts list: who it is, its plan, the
// quota closest to running out, whether it shares, and what can be done.
// Opening the row shows why, every quota window and the account's details.
// A failed operation leaves the row as it was and says why.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { useDiagnostics } from "../app/useDiagnostics";
import { Button } from "../components/ui/button";
import { Kbd, PlatformMark } from "../components/ui/bits";
import { Dialog, DialogClose, DialogContent, DialogFooter, DialogTitle } from "../components/ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "../components/ui/dropdown-menu";
import { Term } from "../components/ui/term";
import type { Account, Detection, PlatformState, QuotaWindow } from "../lib/bee";
import { describeError } from "../lib/errors";
import { maskEmail, monthDay, pastTime, planLabel, resetTime, shortFingerprint, staleMinutes, windowName } from "../lib/format";
import type { Messages, NoticeKind } from "../lib/i18n";
import { ACCOUNT_STATUS_DOCS, BROWSER_SIGN_IN, managesAccounts, needsPerson, severityTone, statusOf, tightest, type CardStatus } from "../lib/model";
import { cn } from "../lib/utils";
import { Unsubmitted } from "./Unsubmitted";

/** The columns of the list, shared by its header and every row. */
export const ROW_GRID =
  "grid grid-cols-[112px_minmax(0,1.3fr)_minmax(104px,1fr)_100px_150px] items-center gap-3 @min-[760px]:grid-cols-[124px_minmax(0,1.3fr)_76px_minmax(120px,1fr)_108px_156px]";

const dotTones = { good: "bg-good", warn: "bg-warn", bad: "bg-bad", idle: "border-[1.5px] border-current" };
const textTones = { good: "text-good", warn: "text-warn", bad: "text-bad", idle: "text-muted" };

function StatusPill({ status }: { status: CardStatus }) {
  const { t } = useApp();
  const tone = severityTone[status.severity];
  return (
    <span className={cn("inline-flex items-center gap-1.5 text-[12.5px] font-semibold whitespace-nowrap", textTones[tone])}>
      {status.id === "syncing" ? (
        <span className="spinner !size-2.5 !border-[1.5px]" aria-hidden="true" />
      ) : (
        <i className={cn("inline-block size-[7px] flex-none rounded-full", dotTones[tone])} aria-hidden="true" />
      )}
      {t.status[status.id]}
    </span>
  );
}

function Bar({ used, label }: { used: number | null; label: string }) {
  const full = used !== null && used >= 100;
  return (
    <div className="h-[5px] overflow-hidden rounded-[3px] bg-bar-track" role="progressbar" aria-label={label} aria-valuemin={0} aria-valuemax={100} aria-valuenow={used ?? undefined}>
      {used !== null && <b className={cn("block h-full rounded-[3px]", full ? "bg-bad" : used >= 85 ? "bg-warn" : "bg-bar")} style={{ width: `${Math.min(100, used)}%` }} />}
    </div>
  );
}

/** The window closest to running out, for the row itself. */
function QuotaSummary({ platform, account, syncing }: { platform?: PlatformState; account: Account; syncing: boolean }) {
  const { t } = useApp();
  const window = syncing ? null : tightest(platform?.capabilities.windows);
  if (!window) return <span className="text-[12.5px] text-faint">{t.quota.noData}</span>;
  return <WindowSummary window={window} name={windowName(window, t, account.platform)} />;
}

/** One window in a row's quota column: how much is used, and when it resets. */
export function WindowSummary({ window, name }: { window: QuotaWindow; name: string }) {
  const { t } = useApp();
  const resets = resetTime(window.reset_at, t);
  return (
    <div className="min-w-0">
      <div className="truncate text-xs text-fg2" title={t.card.quotaUsed(name, window.used_percent ?? 0)}>
        {t.card.quotaUsed(name, window.used_percent ?? 0)}
      </div>
      <div className="mt-1">
        <Bar used={window.used_percent} label={name} />
      </div>
      {resets && <div className="mt-[3px] truncate text-xs text-muted tabular-nums">{t.quota.resets(resets)}</div>}
    </div>
  );
}

/** How long a row may show no quota before it suggests a proxy. */
const NO_QUOTA_BEFORE_PROXY_HINT_MS = 60_000;

/** Every quota window; a Google account's in a Gemini and a Claude group. */
export function Quota({ platform, account, syncing }: { platform?: PlatformState; account: Account; syncing: boolean }) {
  const { t } = useApp();
  const { go } = useNav();
  const windows = platform?.capabilities.windows ?? [];
  const none = syncing || !windows.length;
  // Bee cannot say it is the network that keeps the quota from being read, so
  // a row still without one after a minute offers the proxy setting, unless
  // something else already needs the person (a sign-in, a pause, a limit).
  const [late, setLate] = React.useState(false);
  React.useEffect(() => {
    if (!none) return setLate(false);
    const timer = setTimeout(() => setLate(true), NO_QUOTA_BEFORE_PROXY_HINT_MS);
    return () => clearTimeout(timer);
  }, [none]);
  const status = statusOf(platform);
  if (none) {
    return (
      <div className="text-[12.5px] text-muted">
        {t.quota.none}
        {late && !needsPerson(status) && status.id !== "paused" && status.id !== "unsubmitted" && !status.admin && (
          <p className="m-0 mt-1">
            {t.quota.proxyHint}{" "}
            <button type="button" className="cursor-pointer underline" onClick={() => go({ name: "settings" })}>
              {t.quota.proxyLink}
            </button>
          </p>
        )}
      </div>
    );
  }
  const stale = staleMinutes(platform?.capabilities.observed_at);
  const groups: [string, QuotaWindow[]][] =
    account.platform === "google"
      ? [
          [t.card.quotaGroups.gemini, windows.filter((w) => w.scope !== "claude")],
          [t.card.quotaGroups.claude, windows.filter((w) => w.scope === "claude")],
        ]
      : [["", windows]];
  return (
    <div>
      <div className="mb-1.5 text-[11.5px] text-faint">
        {t.quota.head}
        {stale !== null && ` · ${t.quota.updated(stale)}`}
      </div>
      <div className="flex flex-col gap-2.5" role="list" aria-label={t.quota.label}>
        {groups
          .filter(([, list]) => list.length)
          .map(([group, list]) => (
            <React.Fragment key={group || "all"}>
              {group && <div className="-mb-1 text-[11.5px] font-semibold text-muted">{group}</div>}
              {list.map((window, i) => (
                // Inside a group the group already names the models.
                <WindowItem key={i} window={window} name={group ? windowName({ ...window, scope: undefined }, t) : windowName(window, t, account.platform)} />
              ))}
            </React.Fragment>
          ))}
      </div>
    </div>
  );
}

/** One window of an opened row's quota list. */
export function WindowItem({ window, name }: { window: QuotaWindow; name: string }) {
  const { t } = useApp();
  const used = window.used_percent;
  const resets = resetTime(window.reset_at, t);
  return (
    <div role="listitem">
      <div className="mb-1 flex justify-between gap-3 text-xs">
        <span className="text-fg2">{used === null ? name : t.card.quotaUsed(name, used)}</span>
        <span className="text-muted tabular-nums">{used === null ? t.quota.noData : resets && t.quota.resets(resets)}</span>
      </div>
      <Bar used={used} label={name} />
    </div>
  );
}

type OpError = { text: string; retry: () => void };

function sourceLabel(account: Account, t: Messages): string {
  if (account.platform === "google" || account.source === "oauth") return t.card.oauth;
  return account.source === "import" ? t.card.import : t.card.local;
}

export function AccountRow({ account, status }: { account: Account; status: CardStatus | null }) {
  const { t, shell, snapshot, explain, toast } = useApp();
  const { go } = useNav();
  const exportReport = useDiagnostics();
  const [busy, setBusy] = React.useState<string | null>(null);
  const [opError, setOpError] = React.useState<OpError | null>(null);
  const [waitPaused, setWaitPaused] = React.useState<boolean | null>(null);
  const [removing, setRemoving] = React.useState(false);
  const [switchedTo, setSwitchedTo] = React.useState<string | null>(null);
  const names = t.platforms[account.platform];
  const platform = snapshot?.platforms[account.platform];
  const imported = account.source === "import";
  // Bee keeps this account's sign-in itself, from the browser.
  const browser = account.source === "oauth" || BROWSER_SIGN_IN.includes(account.platform);
  const manage = managesAccounts(snapshot?.overview ?? null) && Boolean(account.id);
  const fp = shortFingerprint(account.fingerprint);
  const plan = planLabel(account.plan || platform?.capabilities.plan);
  const why = explain(status?.reason, browser ? "oauth" : account.source);
  const notice = platform?.supply.notice;
  const attention = needsPerson(status);
  const detailId = React.useId();

  // A row that needs the person opens by itself, also when it comes to need it.
  const [open, setOpen] = React.useState(attention);
  React.useEffect(() => {
    if (attention) setOpen(true);
  }, [attention]);

  // After a pause or resume, keep the button busy until the row shows it.
  const confirmedPaused = platform?.supply.paused;
  React.useEffect(() => {
    if (waitPaused === null) return;
    if (confirmedPaused === waitPaused) {
      setBusy(null);
      setWaitPaused(null);
      return;
    }
    const timer = window.setTimeout(() => {
      setBusy(null);
      setWaitPaused(null);
    }, 4000);
    return () => window.clearTimeout(timer);
  }, [waitPaused, confirmedPaused]);

  // A client that switched accounts: say which account it switched to.
  const switching = status?.id === "unconfirmed" && account.source === "local";
  React.useEffect(() => {
    if (!switching) return;
    let live = true;
    shell
      .request<Detection>("GET", `/v1/platforms/${account.platform}/login`)
      .then((found) => {
        if (live && found.available && found.email && found.fingerprint !== account.fingerprint) setSwitchedTo(maskEmail(found.email));
      })
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [switching, shell, account.platform, account.fingerprint]);

  const fail = (what: string, err: unknown, retry: () => void) => {
    const { text, known } = describeError(err, explain, t);
    setOpError({ text: t.card.failed(what, known ? text : `${text}${t.card.unchanged}`), retry });
    setOpen(true);
  };

  const setPaused = async (paused: boolean) => {
    setBusy(paused ? t.card.pausing : t.card.resuming);
    setOpError(null);
    try {
      await shell.request("PUT", `/v1/platforms/${account.platform}/supply`, { paused });
      setWaitPaused(paused);
      toast(paused ? t.card.paused : t.card.resumed);
    } catch (err) {
      setBusy(null);
      fail(paused ? t.card.pauseFailed : t.card.resumeFailed, err, () => setPaused(paused));
    }
  };

  const recheck = async () => {
    setBusy(t.card.checking);
    setOpError(null);
    try {
      const found = await shell.request<Detection>("GET", `/v1/platforms/${account.platform}/login`);
      if (found.available) toast(t.card.recheckOk);
      else setOpError({ text: t.card.stillMissing, retry: recheck });
    } catch (err) {
      fail(t.card.stillMissing, err, recheck);
    } finally {
      setBusy(null);
    }
  };

  const confirmSwitch = async () => {
    setBusy(t.card.switching);
    setOpError(null);
    try {
      await shell.request("POST", `/v1/accounts/${account.id}/confirm`);
      toast(t.card.switched);
    } catch (err) {
      fail(t.card.switchFailed, err, confirmSwitch);
    } finally {
      setBusy(null);
    }
  };

  const copyNumber = async () => {
    await shell.copy(fp);
    toast(t.card.numberCopied(fp));
  };

  const reauthorize = () => go({ name: "add", step: "authorize", platform: account.platform, again: account });

  // The row's one action: pause or resume, or the fix for a sign-in to renew.
  let main: React.ReactNode = null;
  if (busy) {
    main = (
      <Button variant="secondary" size="sm" busy>
        {busy}
      </Button>
    );
  } else if (status?.id === "paused") {
    main = (
      <Button size="sm" onClick={() => setPaused(false)}>
        {t.card.resume}
      </Button>
    );
  } else if (status && !needsPerson(status)) {
    main = (
      <Button variant="secondary" size="sm" onClick={() => setPaused(true)}>
        {t.card.pause}
      </Button>
    );
  } else if (status && why.action === "relogin" && (browser || imported) && manage) {
    main = (
      <Button size="sm" onClick={reauthorize}>
        {t.card.reauthorize}
      </Button>
    );
  }

  const removeButton = manage && (
    <Button variant="secondary" onClick={() => setRemoving(true)}>
      {t.card.removeThis}
    </Button>
  );

  // Why the account is where it is, and what fixes it.
  let reason: React.ReactNode = null;
  const id = status?.id;
  if (status?.stuck) {
    reason = (
      <div className="text-[13px]">
        {t.card.stuck}
        <div className="mt-2 flex flex-wrap gap-2">
          {manage && <Button onClick={reauthorize}>{t.card.reauthorize}</Button>}
          <Button variant="secondary" onClick={exportReport}>
            {t.card.exportDiagnostics}
          </Button>
        </div>
      </div>
    );
  } else if (id === "ready") {
    reason = <div className="text-[13px] text-muted">{t.card.sharingNow}</div>;
  } else if (id === "syncing") {
    reason = <div className="text-[13px] text-muted">{explain(status?.reason ?? "capabilities_unknown").both}</div>;
  } else if (id === "paused") {
    reason = <div className="text-[13px] text-muted">{why.cause}</div>;
  } else if (id === "busy" || id === "replacing") {
    reason = <div className="text-[13px] text-muted">{why.both}</div>;
  } else if (id === "exhausted") {
    const out = (platform?.capabilities.windows ?? []).filter((w) => (w.used_percent ?? 0) >= 100);
    const last = out.sort((a, b) => (a.reset_at ?? "").localeCompare(b.reset_at ?? "")).at(-1);
    reason = <div className="text-[13px]">{last ? t.card.quotaOut(windowName(last, t, account.platform), resetTime(last.reset_at, t)) : why.both}</div>;
  } else if (id === "throttled" || id === "offline") {
    reason = (
      <div className="text-[13px]">
        {why.cause}
        <div className="mt-0.5 text-muted">{why.fix}</div>
      </div>
    );
  } else if (id === "unsubmitted") {
    reason = <Unsubmitted problem={platform?.submission_problem} source={browser ? "oauth" : account.source} />;
  } else if (id === "blocked") {
    // A reason newer than this Bee: say what it knows, and to update.
    reason = (
      <div className="text-[13px]">
        {why.known && why.cause}
        <div className={cn(why.known && "mt-0.5 text-muted")}>{t.card.blocked}</div>
      </div>
    );
  } else if (id === "pending" || id === "suspended") {
    reason = (
      <div className="text-[13px]">
        {why.cause}
        <div className="mt-0.5 text-muted">
          {t.card.how}
          {why.fix}
        </div>
        {fp && (
          <div className="mt-2 flex flex-wrap items-center gap-2">
            <span>
              {t.card.contactNumber} <span className="font-mono text-xs">{fp}</span>
            </span>
            <Button variant="secondary" onClick={copyNumber}>
              {t.card.copyFp}
            </Button>
          </div>
        )}
      </div>
    );
  } else if (id === "unverified") {
    // Only Hive sees what Google asked, so the words are the app's own.
    const kind = noticeKind(notice?.reason);
    const url = status?.url || notice?.url;
    reason = (
      <div className="text-[13px]">
        {kind === "other" ? t.card.unverified.other(notice?.reason ?? "") : t.card.unverified[kind]}
        <div className="mt-0.5 text-muted">
          {t.card.how}
          {t.card.withSignedOut(t.card.unverifiedFix[kind][url ? 0 : 1])}
        </div>
        <div className="mt-2 flex flex-wrap gap-2">
          {url && <Button onClick={() => shell.openUrl(url).catch(() => {})}>{t.card.unverifiedLink[kind]}</Button>}
          {manage && (
            <Button variant="secondary" onClick={reauthorize}>
              {t.card.reauthorize}
            </Button>
          )}
        </div>
      </div>
    );
  } else if (status) {
    // Expired, Rejected, Unconfirmed, Claimed or Unsupported: the person fixes it.
    let buttons: React.ReactNode = null;
    let cause: React.ReactNode = why.cause;
    let fix: React.ReactNode = why.fix && <FixText text={why.fix} command={names.login} />;
    if (why.action === "relogin") {
      if (browser) {
        // Bee signs this account in itself: the app does it, not a terminal.
        fix = t.card.reauthorizeFix(names.name);
        buttons = manage && <Button onClick={reauthorize}>{t.card.reauthorize}</Button>;
      } else if (imported) {
        // The browser gives Bee a sign-in of its own; a new file is the other way.
        buttons = manage && (
          <>
            <Button onClick={reauthorize}>{t.card.reauthorize}</Button>
            <Button variant="secondary" onClick={() => go({ name: "add", step: "import", platform: account.platform, replacing: account })}>
              {t.card.reimport}
            </Button>
          </>
        );
      } else {
        buttons = (
          <>
            <Button onClick={recheck} disabled={Boolean(busy)}>
              {t.card.recheck}
            </Button>
            {manage && (
              <Button variant="secondary" onClick={reauthorize}>
                {t.card.toBrowser}
              </Button>
            )}
          </>
        );
        if (manage) {
          fix = (
            <>
              {fix} {t.card.toBrowserHint(names.cli)}
            </>
          );
        }
      }
    } else if (why.action === "confirm_switch") {
      if (switchedTo) {
        cause = t.card.switchedTo(names.cli, switchedTo, maskEmail(account.email) || t.card.local);
        fix = null;
      }
      buttons = (
        <>
          {manage && (
            <Button onClick={confirmSwitch} disabled={Boolean(busy)}>
              {t.card.useNew}
            </Button>
          )}
          {removeButton}
        </>
      );
    } else if (why.action === "remove_account") {
      buttons = removeButton;
    }
    // Who holds an account another Provider registered, so the person can
    // tell whether it is another TokHive account of theirs.
    const holder = id === "claimed" ? platform?.supply.holder : undefined;
    reason = (
      <div className="text-[13px]">
        {cause}
        {holder && (
          <div className="mt-0.5">
            {t.card.holder(
              holder.email,
              pastTime(holder.since),
              holder.bee_online ? t.card.holderBee.online : holder.bee_last_seen_at ? t.card.holderBee.lastSeen(pastTime(holder.bee_last_seen_at)) : t.card.holderBee.none,
            )}
          </div>
        )}
        {fix && (
          <div className="mt-0.5 text-muted">
            {t.card.how}
            {fix}
          </div>
        )}
        {buttons && <div className="mt-2 flex flex-wrap gap-2">{buttons}</div>}
      </div>
    );
  }

  const reasons = platform?.supply.reasons ?? [];
  // Google's notice behind another status: only Hive sees it, so say it here too.
  let noticeBehind: string | null = null;
  if (notice && id !== "unverified") {
    const kind = noticeKind(notice.reason);
    noticeBehind = kind === "other" ? t.card.noticeBehind.other(notice.reason) : t.card.noticeBehind[kind];
  }
  const toggle = () => setOpen((was) => !was);
  return (
    <article
      className={cn("rounded-xl border border-line bg-card", attention && "border-[color-mix(in_srgb,var(--bad)_45%,var(--line))]")}
      aria-label={`${names.name} ${maskEmail(account.email)}`.trim()}
    >
      {/* The whole row opens the details; its buttons keep their own clicks. */}
      <div
        className={cn(ROW_GRID, "cursor-pointer px-3.5 py-3")}
        onClick={(e) => {
          if (!(e.target as HTMLElement).closest("button, a, [role=menuitem]")) toggle();
        }}
      >
        <div className="flex min-w-0 items-center gap-2.5 font-semibold">
          <PlatformMark platform={account.platform} />
          <span className="truncate">{names.name}</span>
        </div>
        <div className="min-w-0">
          <div className="truncate font-medium">{account.email ? maskEmail(account.email) : "—"}</div>
          <div className="flex min-w-0 gap-1.5 text-xs text-muted">
            <span className="truncate">{account.id ? sourceLabel(account, t) : names.cli}</span>
            {plan && <span className="@min-[760px]:hidden">· {plan}</span>}
          </div>
        </div>
        <div className="hidden @min-[760px]:block">{plan && <span className="inline-block rounded-md border border-line-strong px-[7px] py-px text-xs whitespace-nowrap text-fg2">{plan}</span>}</div>
        <div className="min-w-0">{status && <QuotaSummary platform={platform} account={account} syncing={status.id === "syncing"} />}</div>
        <div>{status && <StatusPill status={status} />}</div>
        <div className="flex items-center justify-end gap-1">
          {main}
          {(fp || manage) && (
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
                {manage && <DropdownMenuItem onSelect={reauthorize}>{browser || imported ? t.card.reauthorize : t.card.toBrowser}</DropdownMenuItem>}
                {fp && <DropdownMenuItem onSelect={copyNumber}>{t.card.copyNumber}</DropdownMenuItem>}
                {manage && (
                  <DropdownMenuItem destructive onSelect={() => setRemoving(true)}>
                    {t.card.remove}
                  </DropdownMenuItem>
                )}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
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
            {reason}
            {noticeBehind && <div className="text-[13px] text-warn">{noticeBehind}</div>}
            {/* The docs explain what Hive says; this status is Bee's own. */}
            {status && id !== "ready" && id !== "unsubmitted" && (
              <button
                type="button"
                className="cursor-pointer self-start border-0 bg-transparent p-0 text-xs text-muted underline"
                onClick={() => shell.openUrl(`${ACCOUNT_STATUS_DOCS}#${status.id}`).catch(() => {})}
              >
                {t.card.docs}
              </button>
            )}
            {account.platform === "google" && <p className="m-0 text-xs text-muted">{t.card.googleNote}</p>}
            {attention && reasons.length > 0 && (
              <details className="text-xs text-muted">
                <summary className="cursor-pointer">{t.card.details}</summary>
                <pre className="mt-1.5 mb-0 rounded-md bg-sunken p-2 font-mono text-[11.5px] whitespace-pre-wrap">{reasons.join("\n")}</pre>
              </details>
            )}
          </div>
          <div className="min-w-0">
            {status && !status.admin && <Quota platform={platform} account={account} syncing={status.id === "syncing"} />}
            {(fp || account.added_at) && (
              <dl className="m-0 mt-3 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs text-muted">
                {fp && (
                  <>
                    <dt>
                      <Term help={t.terms.numberHelp}>{t.card.number}</Term>
                    </dt>
                    <dd className="m-0 font-mono text-[11.5px] text-fg2">{fp}</dd>
                  </>
                )}
                {account.added_at && (
                  <>
                    <dt>{t.card.addedAt}</dt>
                    <dd className="m-0 text-fg2">{monthDay(account.added_at)}</dd>
                  </>
                )}
              </dl>
            )}
          </div>
        </div>
      )}
      {manage && <RemoveDialog account={account} open={removing} onOpenChange={setRemoving} />}
    </article>
  );
}

function noticeKind(reason: string | undefined): NoticeKind {
  return reason === "validation_required" || reason === "terms_of_service" ? reason : "other";
}

/** A fix that names the command to run shows the command as code. */
function FixText({ text, command }: { text: string; command: string }) {
  const at = text.indexOf(command);
  if (at < 0) return <>{text}</>;
  return (
    <>
      {text.slice(0, at)}
      <Kbd>{command}</Kbd>
      {text.slice(at + command.length)}
    </>
  );
}

function RemoveDialog({ account, open, onOpenChange }: { account: Account; open: boolean; onOpenChange: (open: boolean) => void }) {
  const { t, shell, toast, explain } = useApp();
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const names = t.platforms[account.platform];
  React.useEffect(() => {
    if (open) setError(null);
  }, [open]);
  const remove = async () => {
    setBusy(true);
    setError(null);
    try {
      await shell.request("DELETE", `/v1/accounts/${account.id}`);
      onOpenChange(false);
      toast(t.remove.done(names.name));
    } catch (err) {
      const { text, known } = describeError(err, explain, t);
      setError(t.card.failed(t.remove.failed, known ? text : `${text}${t.remove.unchanged}`));
    } finally {
      setBusy(false);
    }
  };
  const what =
    account.source === "import" ? t.remove.import : account.platform === "google" ? t.remove.oauth : account.source === "oauth" ? t.remove.oauthOwn : t.remove.local(names.cli);
  return (
    <Dialog open={open} onOpenChange={(next) => !busy && onOpenChange(next)}>
      <DialogContent>
        <DialogTitle>{t.remove.title(names.name)}</DialogTitle>
        <p className="m-0 text-[13.5px]">{account.email ? t.remove.what(maskEmail(account.email)) : t.remove.whatNoEmail}</p>
        <p className="m-0 text-[13.5px]">{what}</p>
        <p className="m-0 text-xs text-muted">{t.remove.released}</p>
        {error && (
          <div role="alert" className="flex items-center gap-2 rounded-md bg-bad-bg px-2.5 py-1.5 text-[12.5px] text-bad">
            <span aria-hidden="true">⛔</span>
            {error}
          </div>
        )}
        <DialogFooter>
          <DialogClose asChild>
            <Button variant="secondary" disabled={busy}>
              {t.remove.cancel}
            </Button>
          </DialogClose>
          <Button variant="danger" busy={busy} onClick={remove}>
            {busy ? t.remove.busy : error ? t.remove.retry : t.remove.confirm}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
