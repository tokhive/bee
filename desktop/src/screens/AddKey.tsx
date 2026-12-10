// Adding an official API key: for Zhipu, which kind of key first; then the
// key itself, which Bee checks by reading the provider's model list before
// keeping it. The same page replaces a key the app added.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { Button } from "../components/ui/button";
import { Callout } from "../components/ui/bits";
import { toBeeError, type ApiKey, type ApiKind } from "../lib/bee";
import { describeError } from "../lib/errors";
import { keyKindOpen } from "../lib/model";
import { AddPanel, Option } from "./AddAccount";

/** Zhipu's two kinds of key: which one to add. */
export function KeyKindStep({ onBack, onPick }: { onBack: () => void; onPick: (kind: ApiKind) => void }) {
  const { t, apiKeys } = useApp();
  const k = t.keys;
  const open = (kind: ApiKind) => keyKindOpen(apiKeys ?? [], kind);
  const [kind, setKind] = React.useState<ApiKind | null>(open("zhipu_api") ? "zhipu_api" : open("zhipu_coding") ? "zhipu_coding" : null);
  return (
    <AddPanel
      title={k.kindTitle}
      sub={k.kindStep}
      footer={
        <>
          <Button variant="ghost" onClick={onBack} className="mr-auto">
            {t.add.back}
          </Button>
          <Button disabled={!kind} onClick={() => kind && onPick(kind)} autoFocus>
            {k.next}
          </Button>
        </>
      }
    >
      <div role="radiogroup" aria-label={k.kindTitle} className="flex flex-col gap-2">
        {(["zhipu_api", "zhipu_coding"] as const).map((option) => (
          <Option
            key={option}
            checked={kind === option}
            disabled={!open(option)}
            onSelect={() => setKind(option)}
            label={k.kindOptions[option].label}
            tag={open(option) ? undefined : k.taken}
          >
            <span className="block text-[12.5px] text-muted">{k.kindOptions[option].hint}</span>
          </Option>
        ))}
      </div>
      {kind === "zhipu_coding" && <Callout tone="warn">{k.codingWarning}</Callout>}
    </AddPanel>
  );
}

/**
 * The key: pasted, optionally named, then checked and kept. steps is how many
 * steps adding this kind of key takes, for the step label; replacing is a
 * key the app added that the new one replaces.
 */
export function KeyStep({ kind, steps, replacing, onBack }: { kind: ApiKind; steps: number; replacing?: ApiKey; onBack?: () => void }) {
  const { t, shell, explain, toast, reloadKeys } = useApp();
  const { go, onboarding, finishOnboarding } = useNav();
  const k = t.keys;
  // Settings is outside first-run setup, which ends on the way there.
  const openSettings = () => {
    if (onboarding) finishOnboarding();
    go({ name: "settings" });
  };
  const names = k.kinds[kind];
  const [key, setKey] = React.useState("");
  const [name, setName] = React.useState("");
  const [shown, setShown] = React.useState(false);
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState<{ text: string; network: boolean } | null>(null);
  const keyId = React.useId();
  const nameId = React.useId();
  const hintId = React.useId();

  const submit = async () => {
    setBusy(true);
    setError(null);
    try {
      const added = replacing
        ? await shell.request<ApiKey>("PATCH", `/v1/api-keys/${replacing.id}`, { key: key.trim() })
        : await shell.request<ApiKey>("POST", "/v1/api-keys", { kind, key: key.trim(), ...(name.trim() ? { name: name.trim() } : {}) });
      const label = k.label(added?.name || names.name, added?.last4);
      await reloadKeys();
      // The keys share the person's selection, which a new key does not change.
      const unselected = added?.unselected_models?.length ?? 0;
      toast(replacing ? k.replaced(label) : unselected ? k.addedUnselected(label, unselected) : k.added(label));
      go(onboarding ? { name: "done" } : { name: "accounts" });
    } catch (err) {
      const e = toBeeError(err);
      const text = k.errors[e.code] ?? describeError(err, explain, t).text;
      setError({ text, network: e.code === "api_key_unreachable" });
    } finally {
      setBusy(false);
    }
  };

  const replacingLabel = replacing ? k.label(replacing.name || names.name, replacing.last4) : "";
  return (
    <AddPanel
      title={replacing ? k.replaceTitle : k.addTitle(kind === "zhipu_coding" ? `${names.name} Coding Plan` : names.name)}
      sub={replacing ? k.replaceSub(replacingLabel) : onboarding ? undefined : k.keyStep(steps)}
      footer={
        <>
          {onBack && (
            <Button variant="ghost" onClick={onBack} disabled={busy} className="mr-auto">
              {t.add.back}
            </Button>
          )}
          <Button busy={busy} disabled={!key.trim()} onClick={submit}>
            {busy ? k.checking : replacing ? k.submitReplace : k.submit}
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (key.trim() && !busy) submit();
        }}
      >
        <div className="flex flex-col gap-1.5">
          <label htmlFor={keyId} className="text-[12.5px] font-medium">
            {k.key}
          </label>
          <div className="flex gap-2">
            <input
              id={keyId}
              type={shown ? "text" : "password"}
              value={key}
              autoFocus
              autoComplete="off"
              spellCheck={false}
              autoCapitalize="off"
              autoCorrect="off"
              aria-describedby={hintId}
              aria-invalid={error ? true : undefined}
              onChange={(e) => {
                setKey(e.target.value);
                setError(null);
              }}
              className="min-w-0 flex-1 rounded-lg border border-line-strong bg-card px-2.5 py-1.5 font-mono text-[13px] text-fg"
            />
            <Button variant="secondary" onClick={() => setShown((was) => !was)} aria-pressed={shown}>
              {shown ? k.hide : k.show}
            </Button>
          </div>
          <span id={hintId} className="text-xs text-muted">
            {names.where}
          </span>
        </div>
        {!replacing && (
          <div className="flex flex-col gap-1.5">
            <label htmlFor={nameId} className="text-[12.5px] font-medium">
              {k.name}
            </label>
            <input
              id={nameId}
              value={name}
              maxLength={40}
              placeholder={k.namePlaceholder(names.name)}
              onChange={(e) => setName(e.target.value)}
              className="rounded-lg border border-line-strong bg-card px-2.5 py-1.5 text-[13px] text-fg"
            />
          </div>
        )}
      </form>
      {error && (
        <Callout tone="bad" role="alert">
          {error.text}
          {error.network && (
            <>
              {" "}
              <button type="button" className="cursor-pointer border-0 bg-transparent p-0 text-[13px] text-inherit underline" onClick={openSettings}>
                {k.networkLink}
              </button>
            </>
          )}
        </Callout>
      )}
      {kind === "zhipu_coding" && !replacing && <p className="m-0 text-xs text-warn">{k.codingNote}</p>}
      <p className="m-0 text-xs text-muted">{k.checkNote}</p>
    </AddPanel>
  );
}
