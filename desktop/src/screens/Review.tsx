// Agent mode PR review: the switch (Hive keeps it, for every Bee of the
// account), the CLIs Bee reviews with on this computer and the reviews in
// progress.
import * as React from "react";
import { useApp } from "../app/context";
import { PageHeader } from "../app/chrome";
import { Button } from "../components/ui/button";
import { Callout } from "../components/ui/bits";
import { Dialog, DialogClose, DialogContent, DialogFooter, DialogTitle } from "../components/ui/dialog";
import { Switch } from "../components/ui/switch";
import { toBeeError, type Review, type ReviewExecutor, type ReviewExecutorId, type SettingsChange } from "../lib/bee";
import { resetTime } from "../lib/format";
import { accountsOf } from "../lib/model";
import { cn } from "../lib/utils";

/** How often the page asks Bee again while it is open. */
export const REVIEW_POLL_MS = 10000;

const stateTone: Record<ReviewExecutor["state"], string> = {
  ready: "bg-good",
  missing: "bg-faint",
  blocked: "bg-bad",
  not_ready: "bg-warn",
  unchecked: "bg-faint",
};

const settingKey: Record<ReviewExecutorId, "review_claude_path" | "review_agy_path"> = {
  claude: "review_claude_path",
  agy: "review_agy_path",
};

function Section({ title, meta, children }: { title: string; meta?: React.ReactNode; children: React.ReactNode }) {
  return (
    <section aria-label={title} className="max-w-[720px]">
      <h2 className="m-0 mb-2 flex items-baseline gap-2 text-xs font-semibold tracking-[.02em] text-muted">
        {title}
        {meta && <span className="font-medium tabular-nums">{meta}</span>}
      </h2>
      <div className="rounded-xl border border-line bg-card">{children}</div>
    </section>
  );
}

export function ReviewPage() {
  const { t, snapshot, settings, shell, updateSettings, toast } = useApp();
  const r = t.review;
  const paired = snapshot?.overview?.binding === "paired";
  const [review, setReview] = React.useState<Review | null | undefined>(snapshot?.review);
  const [confirming, setConfirming] = React.useState(false);
  const [busy, setBusy] = React.useState(false);

  React.useEffect(() => setReview(snapshot?.review), [snapshot?.review]);

  const read = React.useCallback(
    () =>
      shell
        .request<Review>("GET", "/v1/review")
        .then(setReview)
        .catch(() => {}),
    [shell],
  );

  React.useEffect(() => {
    if (!paired) return;
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") read();
    }, REVIEW_POLL_MS);
    return () => window.clearInterval(timer);
  }, [paired, read]);

  const on = review?.enabled === true;
  const anyTool = Boolean(review?.executors.some((e) => e.state !== "missing"));
  const canSwitch = paired && Boolean(review?.available) && (on || anyTool);

  const turn = async (enabled: boolean) => {
    setBusy(true);
    try {
      await shell.request("PUT", "/v1/review", { enabled });
      await read();
      toast(enabled ? r.turnedOn : r.turnedOff);
    } catch (err) {
      const code = toBeeError(err).code;
      toast(code === "not_paired" ? r.notPaired : code === "review_unconfirmed" ? r.unconfirmed : r.saveFailed);
    } finally {
      setBusy(false);
      setConfirming(false);
    }
  };

  const external = snapshot?.service === "external";
  const choose = async (executor: ReviewExecutorId, path: string) => {
    const change: SettingsChange = { [settingKey[executor]]: path };
    try {
      await updateSettings(change);
      toast(r.picked);
    } catch {
      toast(r.saveFailed);
    }
  };
  const pick = async (executor: ReviewExecutorId) => {
    const path = await shell.pickFile(r.pickTitle(r.names[executor]));
    if (path) await choose(executor, path);
  };

  // The machine's own Claude sign-in is shared, and Claude Code reviews with it too.
  const sharedQuota = Boolean(
    review?.executors.some((e) => e.executor === "claude" && e.state === "ready") &&
      accountsOf(snapshot?.overview ?? null).some((a) => a.platform === "claude" && a.source === "local"),
  );

  const notice = (() => {
    if (!paired) return <Callout tone="info">{r.notPaired}</Callout>;
    if (review === undefined || review === null) return <Callout tone="warn">{r.oldBee}</Callout>;
    if (review.problem && review.problem.code !== "not_paired")
      return (
        <Callout tone="warn">
          {r.unavailable} {review.problem.message}
        </Callout>
      );
    if (!review.available) return <Callout tone="warn">{r.unavailable}</Callout>;
    if (review.enabled === undefined) return <Callout tone="warn">{r.unknown}</Callout>;
    if (!on && !anyTool) return <Callout tone="info">{r.needTool}</Callout>;
    return null;
  })();

  return (
    <>
      <PageHeader title={r.title} meta={review ? (on ? r.on : r.off) : undefined}>
        <label htmlFor="review-switch" className="cursor-pointer text-[13px] text-fg2">
          {r.switchLabel}
        </label>
        <Switch
          id="review-switch"
          checked={on}
          disabled={busy || !canSwitch}
          onCheckedChange={(checked) => (checked ? setConfirming(true) : turn(false))}
        />
      </PageHeader>
      <div className="flex min-h-0 flex-1 flex-col gap-5 overflow-auto px-6 pb-6">
        <p className="m-0 max-w-[720px] text-[13px] text-muted">{r.intro}</p>
        {notice}
        {sharedQuota && <Callout tone="info">{r.sharedQuota}</Callout>}
        {review && review.executors.length > 0 && (
          <Section title={r.tools}>
            {review.executors.map((executor) => (
              <ExecutorRow
                key={executor.executor}
                executor={executor}
                manual={Boolean(settings?.[settingKey[executor.executor]])}
                external={external}
                onPick={() => pick(executor.executor)}
                onAuto={() => choose(executor.executor, "")}
              />
            ))}
          </Section>
        )}
        {review && review.executors.length > 0 && external && <p className="m-0 -mt-3 max-w-[720px] text-xs text-muted">{r.external}</p>}
        {review?.available && (
          <Section title={r.running} meta={r.runningCount(review.running.length, review.concurrency)}>
            {review.paused_until && (
              <div className="border-b border-line px-4 py-3">
                <Callout tone="warn">{r.paused(resetTime(review.paused_until, t))}</Callout>
              </div>
            )}
            {review.running.length === 0 ? (
              <div className="px-4 py-3 text-[13px] text-muted">{r.none}</div>
            ) : (
              <ul className="m-0 list-none p-0">
                {review.running.map((task) => (
                  <li key={task.id} className="flex items-center gap-4 border-b border-line px-4 py-3 last:border-b-0">
                    <div className="min-w-0">
                      <div className="truncate font-medium">
                        {task.repository}
                        <span className="text-muted">#{task.pull_request}</span>
                      </div>
                      <div className="mt-px text-xs text-muted">
                        {[r.names[task.executor], task.model, r.started(resetTime(task.started_at, t))].filter(Boolean).join(" · ")}
                      </div>
                    </div>
                    {task.cost_usd && <span className="ml-auto flex-none text-xs text-fg2 tabular-nums">{r.cost(task.cost_usd)}</span>}
                  </li>
                ))}
              </ul>
            )}
          </Section>
        )}
      </div>
      <Dialog open={confirming} onOpenChange={(open) => !busy && setConfirming(open)}>
        <DialogContent>
          <DialogTitle>{r.confirmTitle}</DialogTitle>
          <ul className="m-0 flex list-disc flex-col gap-1.5 pl-5 text-[13.5px]">
            {r.confirmPoints.map((point) => (
              <li key={point}>{point}</li>
            ))}
          </ul>
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="secondary" disabled={busy}>
                {r.cancel}
              </Button>
            </DialogClose>
            <Button busy={busy} onClick={() => turn(true)}>
              {r.confirm}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  );
}

function ExecutorRow({
  executor,
  manual,
  external,
  onPick,
  onAuto,
}: {
  executor: ReviewExecutor;
  manual: boolean;
  external: boolean;
  onPick: () => void;
  onAuto: () => void;
}) {
  const { t } = useApp();
  const r = t.review;
  const name = r.names[executor.executor];
  const detail = [executor.version && `${r.version} ${executor.version}`, manual && r.manual].filter(Boolean).join(" · ");
  return (
    <div className="flex flex-col gap-2 border-b border-line px-4 py-3 last:border-b-0" aria-label={name}>
      <div className="flex items-center gap-4">
        <div className="min-w-0">
          <div className="flex items-center gap-2 font-medium">
            {name}
            <span className="flex items-center gap-1.5 text-xs font-normal text-fg2">
              <i className={cn("inline-block size-[7px] flex-none rounded-full", stateTone[executor.state])} aria-hidden="true" />
              {r.states[executor.state]}
            </span>
          </div>
          {executor.path && (
            <div className="mt-px truncate font-mono text-xs text-muted" title={executor.path}>
              {executor.path}
            </div>
          )}
          {detail && <div className="mt-px text-xs text-muted">{detail}</div>}
        </div>
        <div className="ml-auto flex flex-none items-center gap-2">
          {manual && (
            <Button variant="ghost" size="sm" disabled={external} onClick={onAuto}>
              {r.auto}
            </Button>
          )}
          <Button variant="secondary" size="sm" disabled={external} onClick={onPick} title={external ? r.external : undefined}>
            {r.pick}
          </Button>
        </div>
      </div>
      {(executor.reason || executor.fix) && (
        <Callout tone={executor.state === "blocked" ? "bad" : executor.state === "missing" ? "info" : "warn"}>
          {executor.reason && <div>{executor.reason}</div>}
          {executor.fix && (
            <div className={cn(executor.reason && "mt-1")}>
              {executor.reason && <span className="font-medium">{r.fix}: </span>}
              {executor.fix}
            </div>
          )}
        </Callout>
      )}
      {executor.warnings && executor.warnings.length > 0 && (
        <div className="text-xs text-muted">
          {r.warnings}
          <ul className="m-0 mt-0.5 pl-4">
            {executor.warnings.map((w) => (
              <li key={w}>{w}</li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}
