// The shared accounts page: whether Bee is connected and how many accounts
// share, then one row per account. Rows that need the person come first.
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { dotTone, PageHeader, useConnection } from "../app/chrome";
import { Button } from "../components/ui/button";
import { Callout } from "../components/ui/bits";
import { accountsOf, cardStatus, globalIssue, managesAccounts, needsPerson, PLATFORMS, summaryText, type CardStatus } from "../lib/model";
import { cn } from "../lib/utils";
import { AccountRow, ROW_GRID } from "./AccountRow";
import { HiveOrphans } from "./HiveOrphans";

export function Home() {
  const { snapshot, t, syncingSince } = useApp();
  const { go } = useNav();
  const connection = useConnection();
  if (!snapshot) return null;
  const overview = snapshot.overview;
  const blocked = globalIssue(snapshot) !== null;
  const manage = managesAccounts(overview);
  const accounts = accountsOf(overview);
  const key = (id: string, platform: string) => id || platform;
  const statuses = new Map<string, CardStatus | null>();
  for (const account of accounts) statuses.set(key(account.id, account.platform), cardStatus(account, snapshot, syncingSince[account.platform]));
  // One account per platform: once every platform has one, there is nothing to add.
  const full = PLATFORMS.every((p) => accounts.some((a) => a.platform === p));
  const addButton = (big: boolean) =>
    manage && (
      <Button
        variant="primary"
        size={big ? "big" : "default"}
        className={big ? "mt-1.5" : undefined}
        disabled={full}
        title={full ? t.home.full : undefined}
        onClick={() => go({ name: "add", step: "platform" })}
      >
        {big ? t.home.emptyAdd : t.home.add}
      </Button>
    );

  const states = [...statuses.values()].filter((s): s is CardStatus => s !== null).map((s) => s.state);
  const line = (
    <p className="m-0 mb-3 flex items-center gap-2 text-[12.5px] text-muted">
      <i className={cn("inline-block size-[7px] rounded-full", dotTone[connection.tone])} aria-hidden="true" />
      Bee {connection.label}
      {accounts.length > 0 && !blocked && ` · ${t.home.sharingCount(states.filter((s) => s === "sharing").length)}`}
    </p>
  );

  if (!accounts.length && overview) {
    return (
      <>
        <PageHeader title={t.nav.accounts} />
        <div className="min-h-0 flex-1 overflow-auto px-6 pb-6">
          {line}
          <HiveOrphans />
          <div className="flex flex-col items-center gap-2.5 rounded-xl border border-dashed border-line-strong bg-card px-5 py-12 text-center">
            <h2 className="m-0 text-lg font-semibold">{t.home.emptyTitle}</h2>
            <p className="m-0 text-muted">{t.home.emptyText}</p>
            {addButton(true)}
            {!manage && <Callout tone="info">{t.home.cliAccounts}</Callout>}
          </div>
        </div>
      </>
    );
  }

  // Those that need the person first, then in the platforms' order.
  const order = (platform: string) => PLATFORMS.indexOf(platform as (typeof PLATFORMS)[number]);
  const sorted = [...accounts].sort((a, b) => {
    const need = Number(needsPerson(statuses.get(key(b.id, b.platform)) ?? null)) - Number(needsPerson(statuses.get(key(a.id, a.platform)) ?? null));
    return need || order(a.platform) - order(b.platform);
  });
  const c = t.home.columns;
  return (
    <>
      <PageHeader title={t.nav.accounts}>{addButton(false)}</PageHeader>
      <div className="@container min-h-0 flex-1 overflow-auto px-6 pb-6">
        {line}
        <h2 className="sr-only">{blocked || !overview ? t.summary.blocked : summaryText(states, t)}</h2>
        {!manage && overview && <Callout tone="info" className="mb-3">{t.home.cliAccounts}</Callout>}
        <HiveOrphans />
        <div className={cn(ROW_GRID, "px-[15px] pb-1.5 text-[11.5px] font-medium text-faint")} aria-hidden="true">
          <span>{c.platform}</span>
          <span>{c.account}</span>
          <span className="hidden @min-[760px]:block">{c.plan}</span>
          <span>{c.quota}</span>
          <span>{c.status}</span>
          <span className="text-right">{c.actions}</span>
        </div>
        <div className={cn("flex flex-col gap-2", blocked && "pointer-events-none opacity-50 grayscale-[.4]")} inert={blocked}>
          {sorted.map((account) => (
            <AccountRow key={key(account.id, account.platform)} account={account} status={statuses.get(key(account.id, account.platform)) ?? null} />
          ))}
        </div>
        {manage && full && <p className="m-0 mt-2.5 text-xs text-muted">{t.home.fullHint}</p>}
      </div>
    </>
  );
}
