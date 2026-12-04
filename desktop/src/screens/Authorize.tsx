// Signing an account in in the browser, which Bee runs itself: Bee gives the
// address, the browser comes back to Bee, and Bee adds the account (or takes
// the new sign-in for the account signed in again). When the browser cannot
// come back, the person pastes the address it ended on, or for Claude the code
// Anthropic's page shows.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { Button } from "../components/ui/button";
import { Callout } from "../components/ui/bits";
import { toBeeError, type Account, type Authorization, type PlatformId } from "../lib/bee";
import { describeError } from "../lib/errors";
import { maskEmail, planLabel } from "../lib/format";
import { AddPanel, GlobeIcon } from "./AddAccount";

const POLL_MS = 1500;

/** Codes that say the browser signed in to another account than the one signed in again. */
const OTHER_ACCOUNT = ["BEE-OAUTH-OTHER-ACCOUNT", "BEE-ANTIGRAVITY-OTHER-ACCOUNT"];

type Phase = "starting" | "pending" | "completed" | "failed" | "replacing";

type Props = {
  platform: PlatformId;
  again?: Account;
  onBack: () => void;
  /** Signing in again reached another account, and the person chose to share it instead. */
  onReplace: () => void;
};

export function Authorize({ platform, again, onBack, onReplace }: Props) {
  const { t, shell, toast, explain } = useApp();
  const { go, onboarding } = useNav();
  const [phase, setPhase] = React.useState<Phase>("starting");
  const [auth, setAuth] = React.useState<Authorization | null>(null);
  const [error, setError] = React.useState<{ text: string; code?: string } | null>(null);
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
        onBack();
      } else {
        setError({ text: reasonOf(status), code: status.problem?.code });
        setPhase("failed");
      }
    },
    [reasonOf, onBack],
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

  const start = React.useCallback(async () => {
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
      setError({ text: known.known ? known.both : describeError(err, explain, t).text, code: e.code });
      setPhase("failed");
    }
  }, [shell, base, again, explain, t]);

  // The step begins the sign-in: choosing it was the person's go-ahead.
  const begun = React.useRef(false);
  React.useEffect(() => {
    if (begun.current) return;
    begun.current = true;
    start();
  }, [start]);

  const cancel = async () => {
    const id = pending.current;
    pending.current = null;
    if (id) await shell.request("DELETE", `${base}/${id}`).catch(() => {});
    onBack();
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

  // The other account replaces the one being shared: remove it, then add the new one.
  const replace = async () => {
    if (!again) return;
    setPhase("replacing");
    try {
      await shell.request("DELETE", `/v1/accounts/${again.id}`);
      onReplace();
    } catch (err) {
      setError({ text: describeError(err, explain, t).text });
      setPhase("failed");
    }
  };

  const finish = () => (onboarding ? go({ name: "done" }) : go({ name: "accounts" }));
  const title = again ? a.againTitle(names.name) : a.title(names.name);

  if (phase === "completed") {
    return (
      <AddPanel
        center
        title={again ? a.doneAgain(names.name) : a.done(names.name)}
        footer={
          <Button size="big" onClick={finish} autoFocus>
            {onboarding ? a.next : a.finish}
          </Button>
        }
      >
        <span className="grid size-12 place-items-center rounded-full bg-good-bg text-good" aria-hidden="true">
          <svg width="22" height="22" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.4" strokeLinecap="round" strokeLinejoin="round">
            <path d="m5 12 5 5 9-10" />
          </svg>
        </span>
        <p className="m-0 text-muted">
          {[maskEmail(auth?.email), planLabel(auth?.plan)].filter(Boolean).join(" · ")}
          <br />
          {again ? a.doneAgainText : a.doneText}
        </p>
      </AddPanel>
    );
  }

  if (phase === "failed" || phase === "replacing") {
    const other = Boolean(again && error?.code && OTHER_ACCOUNT.includes(error.code));
    return (
      <AddPanel
        title={title}
        footer={
          <>
            <Button variant="ghost" onClick={onBack} className="mr-auto" disabled={phase === "replacing"}>
              {a.back}
            </Button>
            {other && (
              <Button variant="secondary" onClick={replace} busy={phase === "replacing"}>
                {phase === "replacing" ? a.replacing : a.replace}
              </Button>
            )}
            <Button onClick={start} autoFocus disabled={phase === "replacing"}>
              <GlobeIcon />
              {a.retry}
            </Button>
          </>
        }
      >
        <Callout tone="bad" role="alert">
          <b>{a.failed}</b>
          <br />
          {error?.text}
        </Callout>
        {other && <p className="m-0 text-[12.5px] text-muted">{a.replaceHint}</p>}
      </AddPanel>
    );
  }

  if (phase === "starting" || !auth) {
    return (
      <AddPanel center title={title}>
        <div role="status" className="flex flex-col items-center gap-2 py-6 text-muted">
          <span className="spinner !size-6 !border-[2.5px]" aria-hidden="true" />
          {a.starting}
        </div>
      </AddPanel>
    );
  }

  const left = Math.max(0, Math.round((new Date(auth.expires_at).getTime() - now) / 1000));
  const clock = `${Math.floor(left / 60)}:${String(left % 60).padStart(2, "0")}`;
  const forced = platform === "openai" ? a.manualForcedOpenAI : a.manualForced;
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
    <AddPanel
      center
      title={title}
      footer={
        <Button variant="secondary" onClick={cancel}>
          {a.cancel}
        </Button>
      }
    >
      <div className="flex flex-col items-center gap-1.5" role="status">
        <span className="spinner !size-6 !border-[2.5px]" aria-hidden="true" />
        <b className="mt-1.5">{auth.manual ? a.manualWaiting : a.waiting}</b>
        <span className="text-[13px] text-muted">{auth.manual ? a.expiresIn(clock) : a.waitingHint(clock)}</span>
        {again && <span className="text-[12.5px] text-muted">{a.againIntro(maskEmail(again.email))}</span>}
      </div>
      <div className="flex flex-wrap justify-center gap-2">
        <Button variant="secondary" size="sm" onClick={() => auth.url && shell.openUrl(auth.url).catch(() => {})}>
          {a.reopen}
        </Button>
        <Button variant="secondary" size="sm" onClick={copyLink}>
          {a.copyLink}
        </Button>
      </div>
      {auth.manual ? (
        <div className="w-full max-w-[460px] text-left text-[13px]">
          <p className="m-0 text-muted">{forced}</p>
          {pasteForm}
        </div>
      ) : (
        <details className="w-full max-w-[460px] text-left text-[13px]">
          <summary className="cursor-pointer text-muted">{a.manualTitle}</summary>
          {auth.code_url ? (
            <>
              <p className="m-0 mt-1.5 text-muted">{a.manualCode}</p>
              <Button variant="secondary" size="sm" className="mt-2" onClick={() => auth.code_url && shell.openUrl(auth.code_url).catch(() => {})}>
                {a.openCode}
              </Button>
            </>
          ) : (
            <p className="m-0 mt-1.5 text-muted">{a.manualHint}</p>
          )}
          {pasteForm}
        </details>
      )}
    </AddPanel>
  );
}
