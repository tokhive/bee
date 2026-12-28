// Why Bee could not hand TokHive an account's or a key's credential, for the
// opened row of either. The sign-in or key itself is not the problem, so this
// offers an update and a report rather than signing in again.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { useDiagnostics } from "../app/useDiagnostics";
import { Button } from "../components/ui/button";
import type { Account, Problem } from "../lib/bee";

export function Unsubmitted({ problem, source }: { problem?: Problem; source: Account["source"] | "key" }) {
  const { t, shell, explain, toast } = useApp();
  const { go } = useNav();
  const exportReport = useDiagnostics();
  const [checking, setChecking] = React.useState(false);
  const why = explain(problem?.code, source);

  // Settings shows a new version and installs it; any other answer is one line.
  const checkUpdate = async () => {
    setChecking(true);
    const found = await shell.checkUpdate().catch(() => null);
    setChecking(false);
    if (found?.state === "up_to_date") toast(t.update.upToDate);
    else if (found?.state === "unconfigured") toast(t.update.unconfigured);
    // The check that runs by itself holds the updater and reports nothing yet.
    else if (found?.state === "idle") toast(t.update.busy);
    else if (!found || found.state === "failed") toast(t.update.checkFailed);
    else go({ name: "settings" });
  };

  return (
    <div className="text-[13px]">
      {why.cause}
      <div className="mt-0.5 text-muted">
        {t.card.how}
        {why.fix}
      </div>
      <div className="mt-2 flex flex-wrap gap-2">
        <Button onClick={checkUpdate} busy={checking} disabled={checking}>
          {checking ? t.update.checking : t.update.check}
        </Button>
        <Button variant="secondary" onClick={exportReport}>
          {t.card.exportDiagnostics}
        </Button>
      </div>
      {problem && (
        <details className="mt-2.5 text-xs text-muted">
          <summary className="cursor-pointer">{t.card.details}</summary>
          <pre className="mt-1.5 mb-0 rounded-md bg-sunken p-2 font-mono text-[11.5px] break-words whitespace-pre-wrap">{`${problem.code}\n${problem.message}`}</pre>
        </details>
      )}
    </div>
  );
}
