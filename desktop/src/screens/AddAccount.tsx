// Adding an AI account, in two steps: choose the provider, then how; or an
// official API key (see AddKey.tsx). Outside
// the setup it is a dialog over the page it opened from; in the setup the same
// steps fill the window. The ways are a browser sign-in Bee keeps itself, the
// official client's sign-in on this computer, and, folded away, a credential
// file to import.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav, type AddStep, type Screen } from "../app/nav";
import { Button } from "../components/ui/button";
import { Callout, PlatformMark } from "../components/ui/bits";
import { Dialog, DialogClose, DialogContent, DialogTitle } from "../components/ui/dialog";
import { toBeeError, type Account, type ApiKey, type ApiKind, type Detection, type PlatformId } from "../lib/bee";
import { describeError } from "../lib/errors";
import { localize, maskEmail, planLabel } from "../lib/format";
import { accountsOf, KEY_GROUPS, keyKindOpen, PLATFORMS, type KeyGroup } from "../lib/model";
import { cn, isMac } from "../lib/utils";
import { Authorize } from "./Authorize";
import { KeyKindStep, KeyStep } from "./AddKey";
import { Flow, FlowTitle, StepLabel } from "./Onboarding";

/** Detection problems that mean "not signed in here". */
const NOT_SIGNED_IN = ["BEE-SETUP-CODEX-NOT-FOUND", "BEE-CLAUDE-SOURCE", "BEE-CODEX-SOURCE"];

const basename = (path: string) => path.split(/[\\/]/).pop() ?? path;

type Method = "browser" | "local" | "import";

/** The add-account dialog, open while the screen is "add" outside the setup. */
export function AddDialog({ screen, onClose }: { screen: Extract<Screen, { name: "add" }> | null; onClose: () => void }) {
  const { t } = useApp();
  return (
    <Dialog open={Boolean(screen)} onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        className="w-[540px] gap-0 p-0"
        // A click beside the dialog must not end a sign-in the browser is on.
        onInteractOutside={(e) => e.preventDefault()}
      >
        <DialogClose asChild>
          <button
            type="button"
            aria-label={t.add.close}
            className="absolute top-3.5 right-3.5 grid size-7 cursor-pointer place-items-center rounded-md border-0 bg-transparent text-muted hover:bg-sunken hover:text-fg"
          >
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" aria-hidden="true">
              <path d="M6 6l12 12M18 6 6 18" />
            </svg>
          </button>
        </DialogClose>
        {screen && (
          <AddAccount
            key={screen.again?.id ?? screen.replacing?.id ?? screen.replacingKey?.id ?? "add"}
            initialStep={screen.step}
            platform={screen.platform}
            replacing={screen.replacing}
            again={screen.again}
            kind={screen.kind}
            replacingKey={screen.replacingKey}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

/**
 * One step of adding an account: a dialog's content, or a page of the setup.
 * The footer holds the step's buttons; center is for a step that only waits or
 * reports.
 */
export function AddPanel({ title, sub, children, footer, center }: { title: string; sub?: React.ReactNode; children?: React.ReactNode; footer?: React.ReactNode; center?: boolean }) {
  const { t } = useApp();
  const { onboarding } = useNav();
  if (onboarding) {
    return (
      <Flow center={center}>
        <StepLabel>{t.step(2)}</StepLabel>
        <FlowTitle>{title}</FlowTitle>
        {sub && <p className="m-0 max-w-[62ch] text-muted">{sub}</p>}
        <div className={cn("flex w-full max-w-[640px] flex-col gap-3", center && "items-center")}>{children}</div>
        {footer && <div className={cn("flex w-full max-w-[640px] gap-2.5 pt-2", center ? "justify-center" : "mt-auto justify-end")}>{footer}</div>}
      </Flow>
    );
  }
  return (
    <div className={cn("flex max-h-[min(640px,calc(100vh-48px))] flex-col gap-4 overflow-auto px-[22px] pt-5 pb-[18px]", center && "items-center text-center")}>
      <div className={cn("pr-8", center && "px-8")}>
        <DialogTitle>{title}</DialogTitle>
        {sub && <div className="mt-0.5 text-[12.5px] text-muted">{sub}</div>}
      </div>
      {children}
      {footer && <div className={cn("flex gap-2", center ? "justify-center" : "justify-end")}>{footer}</div>}
    </div>
  );
}

type Props = { initialStep: AddStep; platform?: PlatformId; replacing?: Account; again?: Account; kind?: ApiKind; replacingKey?: ApiKey };

export function AddAccount({ initialStep, platform: initialPlatform, replacing: initialReplacing, again, kind: initialKind, replacingKey }: Props) {
  const { t, snapshot, shell, explain, language, toast, apiKeys } = useApp();
  const { go, onboarding, behind } = useNav();
  const [step, setStep] = React.useState<AddStep>(initialPlatform || initialKind ? initialStep : "platform");
  const [keyKind, setKeyKind] = React.useState<ApiKind | undefined>(initialKind);
  // The provider whose kinds of key are asked for first, Google or Zhipu.
  const groupOf = (kind?: ApiKind) => (Object.keys(KEY_GROUPS) as KeyGroup[]).find((g) => (KEY_GROUPS[g] as readonly ApiKind[]).includes(kind as ApiKind));
  const [keyGroup, setKeyGroup] = React.useState<KeyGroup | undefined>(groupOf(initialKind));
  const [platform, setPlatform] = React.useState<PlatformId | undefined>(initialPlatform);
  // Chosen by the person; until then the best way the detection allows.
  const [chosen, setChosen] = React.useState<Method | null>(initialStep === "import" ? "import" : null);
  const [detection, setDetection] = React.useState<Detection | "loading" | null>(null);
  const [file, setFile] = React.useState<string | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [submitting, setSubmitting] = React.useState(false);
  const [replacing, setReplacing] = React.useState<Account | undefined>(initialReplacing);
  const accounts = accountsOf(snapshot?.overview ?? null);
  const names = platform ? t.platforms[platform] : null;
  const google = platform === "google";

  const detect = React.useCallback(async () => {
    if (!platform || platform === "google") return;
    setDetection("loading");
    try {
      setDetection(await shell.request<Detection>("GET", `/v1/platforms/${platform}/login`));
    } catch (err) {
      const e = toBeeError(err);
      setDetection({ platform, available: false, problem: { code: e.code, message: e.message } });
    }
  }, [shell, platform]);

  React.useEffect(() => {
    if ((step === "method" || step === "import") && detection === null) detect();
  }, [step, detection, detect]);

  // A file dropped on the window while choosing how.
  React.useEffect(() => {
    if ((step !== "method" && step !== "import") || google) return;
    return shell.onFileDrop((path) => {
      setFile(path);
      setChosen("import");
      setError(null);
    });
  }, [shell, step, google]);

  const leave = () => go(onboarding ? { name: "done" } : behind);
  const later = onboarding && (
    <Button variant="ghost" onClick={() => go({ name: "done" })}>
      {t.add.later}
    </Button>
  );

  if (step === "kind" && keyGroup) return <KeyKindStep group={keyGroup} onBack={() => setStep("platform")} onPick={(kind) => (setKeyKind(kind), setStep("key"))} />;
  if (step === "key" && keyKind) {
    const grouped = groupOf(keyKind) !== undefined;
    const steps = grouped ? 3 : 2;
    const back = replacingKey ? undefined : () => setStep(grouped ? "kind" : "platform");
    return <KeyStep kind={keyKind} steps={steps} replacing={replacingKey} onBack={back} />;
  }

  if (step === "platform" || !platform || !names) {
    const keys = apiKeys ?? [];
    const single = (kind: ApiKind) => () => (setKeyKind(kind), setKeyGroup(undefined), setStep("key"));
    const grouped = (group: KeyGroup) => () => (setKeyGroup(group), setStep("kind"));
    const groupOpen = (group: KeyGroup) => KEY_GROUPS[group].some((kind) => keyKindOpen(keys, kind));
    const keyCards = [
      { id: "openai", mark: "openai_api" as const, card: t.keys.cards.openai, open: keyKindOpen(keys, "openai_api"), pick: single("openai_api") },
      { id: "claude", mark: "claude_api" as const, card: t.keys.cards.claude, open: keyKindOpen(keys, "claude_api"), pick: single("claude_api") },
      { id: "google", mark: "gemini_api" as const, card: t.keys.cards.google, open: groupOpen("google"), pick: grouped("google") },
      { id: "zhipu", mark: "zhipu_api" as const, card: t.keys.cards.zhipu, open: groupOpen("zhipu"), pick: grouped("zhipu") },
      { id: "kimi", mark: "kimi_api" as const, card: t.keys.cards.kimi, open: groupOpen("kimi"), pick: grouped("kimi") },
      { id: "deepseek", mark: "deepseek_api" as const, card: t.keys.cards.deepseek, open: keyKindOpen(keys, "deepseek_api"), pick: single("deepseek_api") },
    ];
    return (
      <AddPanel
        title={onboarding ? t.add.first : t.add.title}
        sub={onboarding ? t.add.pickFirst : apiKeys ? t.add.pickPlatformOrKey : t.add.pickPlatform}
        footer={
          onboarding ? (
            later
          ) : (
            <Button variant="secondary" onClick={leave}>
              {t.add.cancel}
            </Button>
          )
        }
      >
        {apiKeys && <h3 className="m-0 -mb-1.5 text-xs font-medium text-faint">{t.keys.groups.subscription}</h3>}
        <div className="grid grid-cols-3 gap-2.5">
          {PLATFORMS.map((p) => {
            const taken = accounts.some((a) => a.platform === p);
            return (
              <button
                key={p}
                type="button"
                aria-disabled={taken}
                className={cn(
                  "flex cursor-pointer flex-col items-start gap-2 rounded-xl border border-line-strong bg-card px-3 py-3.5 text-left hover:border-fg2",
                  taken && "cursor-not-allowed opacity-55 hover:border-line-strong",
                )}
                onClick={() => {
                  if (taken) return;
                  setPlatform(p);
                  setChosen(null);
                  setFile(null);
                  setError(null);
                  setDetection(null);
                  setStep("method");
                }}
              >
                <PlatformMark platform={p} />
                <span className="font-semibold">{t.platforms[p].group}</span>
                <span className="text-xs text-muted">{taken ? t.add.added : t.platforms[p].plans}</span>
              </button>
            );
          })}
        </div>
        {apiKeys && (
          <>
            <h3 className="m-0 -mb-1.5 text-xs font-medium text-faint">{t.keys.groups.api}</h3>
            <div className="grid grid-cols-3 gap-2.5">
              {keyCards.map((c) => (
                <button
                  key={c.id}
                  type="button"
                  aria-disabled={!c.open}
                  className={cn(
                    "flex cursor-pointer flex-col items-start gap-2 rounded-xl border border-line-strong bg-card px-3 py-3.5 text-left hover:border-fg2",
                    !c.open && "cursor-not-allowed opacity-55 hover:border-line-strong",
                  )}
                  onClick={() => {
                    if (!c.open) return;
                    setError(null);
                    c.pick();
                  }}
                >
                  <PlatformMark platform={c.mark} />
                  <span className="font-semibold">{c.card.name}</span>
                  <span className="text-xs text-muted">{c.open ? c.card.sub : c.card.full}</span>
                </button>
              ))}
            </div>
          </>
        )}
      </AddPanel>
    );
  }

  if (step === "authorize") {
    return (
      <Authorize
        platform={platform}
        again={again}
        onBack={again ? leave : () => setStep("method")}
        onReplace={() => {
          // The other account replaces the one being shared: a new account now.
          go({ name: "add", step: "authorize", platform });
        }}
      />
    );
  }

  // How to add it.
  const found = detection && detection !== "loading" && detection.available ? detection : null;
  const problem = detection && detection !== "loading" && !detection.available ? detection.problem : undefined;
  const method: Method = google ? "browser" : (chosen ?? (found ? "local" : "browser"));
  const options: Method[] = google ? ["browser"] : found ? ["local", "browser"] : ["browser", "local"];

  let localDetail: React.ReactNode;
  if (detection === null || detection === "loading") {
    localDetail = (
      <span className="text-[12.5px] text-muted">
        <span className="spinner mr-1.5" aria-hidden="true" />
        {t.add.detecting}
      </span>
    );
  } else if (found) {
    localDetail = (
      <span className="mt-1 flex items-center gap-1.5 text-[12.5px] text-fg2">
        <PlatformMark platform={platform} size={20} />
        {t.add.found(maskEmail(found.email), planLabel(found.plan))}
      </span>
    );
  } else {
    const known = problem && !NOT_SIGNED_IN.includes(problem.code) ? explain(problem.code) : null;
    const reason = problem?.reason ? localize(problem.reason, language) : "";
    localDetail = (
      <span className="mt-1 block text-[12.5px] text-muted">
        {known ? known.both : reason ? t.add.unusable(names.cli, reason) : t.add.notFound(names.cli, names.login)}{" "}
        <button
          type="button"
          className="cursor-pointer border-0 bg-transparent p-0 text-[12.5px] text-fg underline underline-offset-2"
          onClick={(e) => {
            e.stopPropagation();
            detect();
          }}
        >
          {t.add.redetect}
        </button>
      </span>
    );
  }

  const choose = async () => {
    const picked = await shell.pickFile(t.add.chooseTitle(names.file));
    if (picked) {
      setFile(picked);
      setChosen("import");
      setError(null);
    }
  };

  const submit = async () => {
    if (method === "browser") {
      setStep("authorize");
      return;
    }
    setSubmitting(true);
    setError(null);
    try {
      if (replacing) {
        await shell.request("DELETE", `/v1/accounts/${replacing.id}`);
        setReplacing(undefined);
      }
      await shell.request("POST", "/v1/accounts", method === "import" ? { platform, source: "import", file } : { platform, source: "local" });
      if (onboarding) go({ name: "done" });
      else {
        toast(t.add.addedToast(names.name));
        go({ name: "accounts" });
      }
    } catch (err) {
      const e = toBeeError(err);
      const known = explain(e.code);
      const text = known.known ? known.both : describeError(err, explain, t).text;
      setError(method === "import" && file ? `${basename(file)} · ${text}` : text);
    } finally {
      setSubmitting(false);
    }
  };

  const ready = method === "browser" || (method === "local" && Boolean(found)) || (method === "import" && Boolean(file));
  const label = submitting ? t.add.submitting : method === "browser" ? t.add.submitBrowser : method === "import" ? t.add.submitImport : t.add.submitLocal;
  return (
    <AddPanel
      title={t.add.platformTitle(names.name)}
      // The setup counts its own steps.
      sub={onboarding ? undefined : t.add.pickMethod}
      footer={
        <>
          {later}
          {!replacing && !again && (
            <Button variant="ghost" onClick={() => setStep("platform")} disabled={submitting} className="mr-auto">
              {t.add.back}
            </Button>
          )}
          <Button onClick={submit} busy={submitting} disabled={!ready} autoFocus>
            {method === "browser" && <GlobeIcon />}
            {label}
          </Button>
        </>
      }
    >
      <div role="radiogroup" aria-label={t.add.platformTitle(names.name)} className="flex flex-col gap-2">
        {options.map((option) =>
          option === "browser" ? (
            <Option key="browser" checked={method === "browser"} onSelect={() => setChosen("browser")} label={t.add.browser} tag={google ? undefined : t.add.recommended}>
              <span className="block text-[12.5px] text-muted">{google ? t.add.googleHint : t.add.browserHint(names.cli)}</span>
            </Option>
          ) : (
            <Option key="local" checked={method === "local"} disabled={!found} onSelect={() => setChosen("local")} label={t.add.local} tag={found ? t.add.detected : undefined}>
              <span className="block text-[12.5px] text-muted">{t.add.localHint(names.cli)}</span>
              {localDetail}
            </Option>
          ),
        )}
      </div>
      {isMac && platform === "claude" && method === "local" && <Callout tone="info">{t.add.keychain}</Callout>}
      {!google && (
        <details className="group rounded-xl border border-line px-3.5 py-2.5 text-[13px]" open={initialStep === "import" || method === "import" || undefined}>
          <summary className="cursor-pointer text-muted select-none group-open:mb-2">{t.add.other}</summary>
          <Callout tone="warn">{t.add.mayDrop(names.cli)}</Callout>
          <div className="mt-2.5 flex flex-wrap items-center gap-2">
            <Button variant="secondary" size="sm" onClick={choose}>
              {file ? t.add.change : t.add.choose(names.file)}
            </Button>
            {file ? (
              <button
                type="button"
                role="radio"
                aria-checked={method === "import"}
                onClick={() => setChosen("import")}
                className={cn("cursor-pointer rounded-md border border-line bg-transparent px-2 py-0.5 font-mono text-xs text-fg", method === "import" && "border-fg")}
              >
                {t.add.importChosen(basename(file))}
              </button>
            ) : (
              <span className="text-xs text-muted">{t.add.drop}</span>
            )}
          </div>
          <ul className="mt-2 mb-0 list-disc pl-[18px] text-xs text-muted">
            <li className="list-none -ml-[18px] text-fg2">{t.add.where}</li>
            {(platform === "claude" ? t.add.whereClaude : t.add.whereCodex).map((line) => (
              <li key={line}>{line}</li>
            ))}
          </ul>
        </details>
      )}
      {error && (
        <Callout tone="bad" role="alert">
          {error}
        </Callout>
      )}
    </AddPanel>
  );
}

export function GlobeIcon() {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" className="mr-1.5">
      <circle cx="12" cy="12" r="9" />
      <path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18" />
    </svg>
  );
}

export function Option({
  checked,
  disabled,
  onSelect,
  label,
  tag,
  children,
}: {
  checked: boolean;
  disabled?: boolean;
  onSelect: () => void;
  label: string;
  tag?: string;
  children: React.ReactNode;
}) {
  return (
    <div
      role="radio"
      aria-checked={checked}
      aria-disabled={disabled || undefined}
      aria-label={label}
      tabIndex={disabled ? -1 : 0}
      onClick={() => !disabled && onSelect()}
      onKeyDown={(e) => {
        if (!disabled && (e.key === " " || e.key === "Enter")) {
          e.preventDefault();
          onSelect();
        }
      }}
      className={cn(
        "flex cursor-pointer gap-3 rounded-xl border border-line-strong bg-card px-3.5 py-3 text-left outline-none focus-visible:ring-2 focus-visible:ring-focus",
        checked && "border-selected shadow-[0_0_0_1px_var(--selected)]",
        disabled && "cursor-default",
      )}
    >
      <span
        aria-hidden="true"
        className={cn(
          "mt-0.5 grid size-4 flex-none place-content-center rounded-full border-[1.5px] border-line-strong",
          checked && "border-selected before:size-2 before:rounded-full before:bg-selected before:content-['']",
        )}
      />
      <span className="min-w-0 flex-1">
        <b className={cn("flex items-center gap-2 font-semibold", disabled && "text-muted")}>
          {label}
          {tag && <span className="rounded-full bg-good-bg px-1.5 py-px text-[11px] font-medium text-good">{tag}</span>}
        </b>
        {children}
      </span>
    </div>
  );
}
