// Accounts Hive registered for this TokHive account that this computer has
// no sign-in for, for example one removed here while the computer belonged
// to another TokHive account. Each can be added here again or released.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { Button } from "../components/ui/button";
import type { HiveAccount } from "../lib/bee";
import { describeError } from "../lib/errors";
import { shortFingerprint } from "../lib/format";
import { accountsOf, managesAccounts } from "../lib/model";

export function HiveOrphans() {
  const { snapshot, shell, t, toast, explain } = useApp();
  const { go } = useNav();
  const overview = snapshot?.overview ?? null;
  const paired = managesAccounts(overview) && overview?.binding === "paired";
  // Asked again whenever the accounts here or the TokHive account change.
  const key = `${overview?.device?.id ?? ""}|${accountsOf(overview)
    .map((a) => a.platform)
    .sort()
    .join(",")}`;
  const [found, setFound] = React.useState<HiveAccount[]>([]);
  const [busy, setBusy] = React.useState<string | null>(null);
  const [error, setError] = React.useState<{ platform: string; text: string } | null>(null);

  React.useEffect(() => {
    if (!paired) {
      setFound([]);
      return;
    }
    let live = true;
    shell.request<{ accounts: HiveAccount[] }>("GET", "/v1/hive-accounts").then(
      (answer) => live && setFound(answer?.accounts ?? []),
      () => {},
    );
    return () => {
      live = false;
    };
  }, [paired, key, shell]);

  if (!found.length) return null;
  const release = async (account: HiveAccount) => {
    const name = t.platforms[account.platform].name;
    setBusy(account.platform);
    setError(null);
    try {
      await shell.request("DELETE", `/v1/hive-accounts/${account.platform}`);
      setFound((list) => list.filter((a) => a.platform !== account.platform));
      toast(t.home.orphan.released(name));
    } catch (err) {
      setError({ platform: account.platform, text: t.card.failed(t.home.orphan.failed, describeError(err, explain, t).text) });
    } finally {
      setBusy(null);
    }
  };
  return (
    <ul className="m-0 mb-3 flex list-none flex-col gap-2 p-0">
      {found.map((account) => {
        const name = t.platforms[account.platform].name;
        return (
          <li key={account.platform} className="flex flex-col gap-2 rounded-xl border border-line bg-warn-bg px-[15px] py-3">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="min-w-0">
                <div className="font-semibold">{t.home.orphan.account(name, shortFingerprint(account.account_fingerprint))}</div>
                <div className="text-[12.5px] text-fg2">{t.home.orphan.text}</div>
              </div>
              <div className="flex gap-2">
                <Button variant="secondary" disabled={busy !== null} onClick={() => go({ name: "add", step: "method", platform: account.platform })}>
                  {t.home.orphan.add}
                </Button>
                <Button variant="secondary" busy={busy === account.platform} disabled={busy !== null} onClick={() => release(account)}>
                  {busy === account.platform ? t.home.orphan.releasing : t.home.orphan.release}
                </Button>
              </div>
            </div>
            {error?.platform === account.platform && (
              <div role="alert" className="text-[12.5px] text-bad">
                {error.text}
              </div>
            )}
          </li>
        );
      })}
    </ul>
  );
}
