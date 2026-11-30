// Signing an account in in the browser, which Bee runs itself: Bee gives the
// address, the browser comes back to Bee, and Bee adds the account (or takes
// the new sign-in for the account signed in again). When the browser cannot
// come back, the person pastes the address it ended on.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { Button } from "../components/ui/button";
import { Callout, PlatformMark } from "../components/ui/bits";
import { toBeeError, type Account, type Authorization, type PlatformId } from "../lib/bee";
import { describeError } from "../lib/errors";
import { maskEmail, planLabel } from "../lib/format";
import { BackButton, Flow, FlowTitle, StepLabel } from "./Onboarding";

const POLL_MS = 1500;

type Phase = "idle" | "starting" | "pending" | "completed" | "failed";

export function Authorize({ platform, again, onBack }: { platform: PlatformId; again?: Account; onBack: () => void }) {
  const { t, shell, toast, explain } = useApp();
  const { go, onboarding } = useNav();
  const [phase, setPhase] = React.useState<Phase>("idle");
  const [auth, setAuth] = React.useState<Authorization | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [pasted, setPasted] = React.useState("");
  const [pasteError, setPasteError] = React.useState<string | null>(null);
  const [pasting, setPasting] = React.useState(false);
  const [now, setNow] = React.useState(() => Date.now());
  const names = t.platforms[platform];
  const a = t.authorize;
  const base = `/v1/platforms/${platform}/authorize`;

  // Leaving while the browser is still awaited ends the sign-in, so Bee stops listening.
  const pending = React.useRef<string | null>(null);
  React.useEffect(
    () => () => {
      if (pending.current) shell.request("DELETE", `${base}/${pending.current}`).catch(() => {});
    },
    [shell, base],
  );

  const reasonOf = React.useCallback(
    (status: Authorization) => {
      if (status.status === "expired") return a.expired;
      const code = status.problem?.code;
      const known = code ? explain(code) : null;
      return known?.known ? known.both : status.problem?.message || a.failed;
    },
    [a, explain],
  );

  const settle = React.useCallback(
    (status: Authorization) => {
      setAuth(status);
      if (status.status === "pending") return;
      pending.current = null;
      if (status.status === "completed") {
        setPhase("completed");
      } else if (status.status === "cancelled") {
        setPhase("idle");
      } else {
        setError(reasonOf(status));
        setPhase("failed");
      }
    },
    [reasonOf],
  );

  // Ask how it goes while the browser is awaited, and keep the clock moving.
  React.useEffect(() => {
    if (phase !== "pending" || !auth) return;
    const id = auth.id;
    const timer = window.setInterval(() => {
      setNow(Date.now());
      shell
        .request<Authorization>("GET", `${base}/${id}`)
        .then((status) => pending.current === id && settle(status))
        .catch(() => {});
    }, POLL_MS);
    return () => window.clearInterval(timer);
  }, [phase, auth, shell, base, settle]);

  const start = async () => {
    setPhase("starting");
    setError(null);
    setPasteError(null);
    setPasted("");
    try {
      const started = await shell.request<Authorization>("POST", base, again ? { account_id: again.id } : {});
      pending.current = started.id;
      setAuth(started);
      setNow(Date.now());
      setPhase("pending");
      if (started.url) shell.openUrl(started.url).catch(() => {});
    } catch (err) {
      const e = toBeeError(err);
      const known = explain(e.code);
      setError(known.known ? known.both : describeError(err, explain, t).text);
      setPhase("failed");
    }
  };

  const cancel = async () => {
    const id = pending.current;
    pending.current = null;
    if (id) await shell.request("DELETE", `${base}/${id}`).catch(() => {});
    setPhase("idle");
    setAuth(null);
  };

  const submitPaste = async (e: React.FormEvent) => {
    e.preventDefault();
    const id = pending.current;
    if (!id || !pasted.trim()) return;
    setPasting(true);
    setPasteError(null);
    try {
      settle(await shell.request<Authorization>("POST", `${base}/${id}/code`, { code: pasted.trim() }));
    } catch (err) {
      const e = toBeeError(err);
      const known = explain(e.code);
      setPasteError(known.known ? known.both : describeError(err, explain, t).text);
    } finally {
      setPasting(false);
    }
  };

  const copyLink = async () => {
    if (!auth?.url) return;
    await shell.copy(auth.url);
    toast(a.linkCopied);
  };

  const finish = () => (onboarding ? go({ name: "done" }) : go({ name: "accounts" }));
  const title = again ? a.againTitle(names.name) : a.title(names.name);

  if (phase === "completed") {
    return (
      <Flow center>
        <span className="grid size-12 place-items-center rounded-full bg-good-bg text-good" aria-hidden="true">
          <svg width="22" height="22" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.4" strokeLinecap="round" strokeLinejoin="round">
            <path d="m5 12 5 5 9-10" />
          </svg>
        </span>
        <FlowTitle>{again ? a.doneAgain(names.name) : a.done(names.name)}</FlowTitle>
        <p className="m-0 text-muted">
          {[maskEmail(auth?.email), planLabel(auth?.plan)].filter(Boolean).join(" · ")}
          <br />
          {again ? a.doneAgainText : a.doneText}
        </p>
        <Button size="big" onClick={finish} autoFocus>
          {onboarding ? a.next : a.finish}
        </Button>
      </Flow>
    );
  }

  if (phase === "pending" && auth) {
    const left = Math.max(0, Math.round((new Date(auth.expires_at).getTime() - now) / 1000));
    const clock = `${Math.floor(left / 60)}:${String(left % 60).padStart(2, "0")}`;
    const pasteForm = (
      <>
        <form className="mt-2 flex gap-2" onSubmit={submitPaste}>
          <input
            aria-label={a.paste}
            placeholder={a.paste}
            value={pasted}
            onChange={(e) => setPasted(e.target.value)}
            autoFocus={auth.manual}
            className="h-8 min-w-0 flex-1 rounded-[7px] border border-line-strong bg-card px-2.5 font-mono text-xs text-fg outline-none focus:border-focus"
          />
          <Button type="submit" variant="secondary" busy={pasting} disabled={!pasted.trim()}>
            {a.submit}
          </Button>
        </form>
        {pasteError && (
          <p role="alert" className="m-0 mt-1.5 text-[12.5px] text-bad">
            {pasteError}
          </p>
        )}
      </>
    );
    return (
      <Flow center>
        {onboarding && <StepLabel>{t.step(2)}</StepLabel>}
        <FlowTitle>{title}</FlowTitle>
        <div className="flex flex-col items-center gap-1.5" role="status">
          <span className="spinner !size-6 !border-[2.5px]" aria-hidden="true" />
          <b className="mt-1.5">{auth.manual ? a.manualWaiting : a.waiting}</b>
          <span className="text-[13px] text-muted">{auth.manual ? a.expiresIn(clock) : a.waitingHint(clock)}</span>
        </div>
        <div className="flex flex-wrap justify-center gap-2">
          <Button variant="secondary" onClick={() => auth.url && shell.openUrl(auth.url).catch(() => {})}>
            {a.reopen}
          </Button>
          <Button variant="secondary" onClick={copyLink}>
            {a.copyLink}
          </Button>
        </div>
        {auth.manual ? (
          <div className="w-full max-w-[460px] text-left text-[13px]">
            <p className="m-0 text-muted">{a.manualForced}</p>
            {pasteForm}
          </div>
        ) : (
          <details className="w-full max-w-[460px] text-left text-[13px]">
            <summary className="cursor-pointer text-muted">{a.manualTitle}</summary>
            <p className="m-0 mt-1.5 text-muted">{a.manualHint}</p>
            {pasteForm}
          </details>
        )}
        <Button variant="ghost" onClick={cancel}>
          {a.cancel}
        </Button>
      </Flow>
    );
  }

  return (
    <Flow>
      <BackButton onClick={onBack}>{t.add.back}</BackButton>
      {onboarding && <StepLabel>{t.step(2)}</StepLabel>}
      <FlowTitle>{title}</FlowTitle>
      <div className="flex max-w-[640px] items-center gap-3 rounded-[10px] border border-line bg-card px-4 py-3.5">
        <PlatformMark platform={platform} />
        <div className="min-w-0">
          <div className="font-semibold">{names.name}</div>
          <div className="text-[12.5px] text-muted">{again?.email ? maskEmail(again.email) : names.plans}</div>
        </div>
      </div>
      <p className="m-0 max-w-[62ch]">{again ? a.againIntro(maskEmail(again.email)) : a.intro}</p>
      {phase === "failed" && error && (
        <Callout tone="bad" role="alert" className="max-w-[640px]">
          <b>{a.failed}</b>
          <br />
          {error}
        </Callout>
      )}
      <div className="mt-auto flex w-full max-w-[640px] justify-end gap-2.5 pt-2">
        {onboarding && (
          <Button variant="ghost" onClick={() => go({ name: "done" })}>
            {t.add.later}
          </Button>
        )}
        <Button onClick={start} busy={phase === "starting"} autoFocus>
          {phase === "starting" ? a.starting : phase === "failed" ? a.retry : a.start}
        </Button>
      </div>
    </Flow>
  );
}
