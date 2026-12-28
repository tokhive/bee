// Adding an official API key: for Google and Zhipu, which kind of key first;
// then the key itself, which Bee checks by reading the provider's model list
// (for Vertex AI, which lists none, by counting tokens on each Gemini model
// TokHive sells) before keeping it. The same page replaces a key the app added.
import * as React from "react";
import { useApp } from "../app/context";
import { useNav } from "../app/nav";
import { Button } from "../components/ui/button";
import { Callout } from "../components/ui/bits";
import { toBeeError, type ApiKey, type ApiKind } from "../lib/bee";
import { describeError } from "../lib/errors";
import { KEY_GROUPS, isPlanKind, keyKindOpen, type KeyGroup } from "../lib/model";
import { AddPanel, Option } from "./AddAccount";

/** A provider's kinds of key, Google's or Zhipu's: which one to add. */
export function KeyKindStep({ group, onBack, onPick }: { group: KeyGroup; onBack: () => void; onPick: (kind: ApiKind) => void }) {
  const { t, apiKeys } = useApp();
  const k = t.keys;
  const open = (kind: ApiKind) => keyKindOpen(apiKeys ?? [], kind);
  const options = KEY_GROUPS[group];
  const [kind, setKind] = React.useState<ApiKind | null>(options.find(open) ?? null);
  return (
    <AddPanel
      title={k.kindTitle[group]}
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
      <div role="radiogroup" aria-label={k.kindTitle[group]} className="flex flex-col gap-2">
        {options.map((option) => (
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
      {kind && isPlanKind(kind) && <Callout tone="warn">{k.planWarning[kind]}</Callout>}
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
  const fullName = isPlanKind(kind) ? `${names.name} ${names.plan}` : names.name;
  const [key, setKey] = React.useState("");
  const [name, setName] = React.useState("");
  // Vertex AI needs the key's project; a replacement keeps the one it had.
  const vertex = kind === "vertex_api" && !replacing;
  const [project, setProject] = React.useState("");
  const projectId = React.useId();
  const projectHintId = React.useId();
  const ready = Boolean(key.trim()) && (!vertex || Boolean(project.trim()));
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
        : await shell.request<ApiKey>("POST", "/v1/api-keys", { kind, key: key.trim(), ...(name.trim() ? { name: name.trim() } : {}), ...(vertex ? { project: project.trim() } : {}) });
      const label = k.label(added?.name || names.name, added?.last4);
      await reloadKeys();
      // The keys share the person's selection, which a new key does not change.
      const unselected = added?.unselected_models?.length ?? 0;
      toast(replacing ? k.replaced(label) : unselected ? k.addedUnselected(label, unselected) : k.added(label));
      go(onboarding ? { name: "done" } : { name: "accounts" });
    } catch (err) {
      const e = toBeeError(err);
      const text = (kind === "vertex_api" && e.code === "api_key_rejected" ? k.vertexRejected : k.errors[e.code]) ?? describeError(err, explain, t).text;
      setError({ text, network: e.code === "api_key_unreachable" });
    } finally {
      setBusy(false);
    }
  };

  const replacingLabel = replacing ? k.label(replacing.name || names.name, replacing.last4) : "";
  return (
    <AddPanel
      title={replacing ? k.replaceTitle : k.addTitle(fullName)}
      sub={replacing ? k.replaceSub(replacingLabel) : onboarding ? undefined : k.keyStep(steps)}
      footer={
        <>
          {onBack && (
            <Button variant="ghost" onClick={onBack} disabled={busy} className="mr-auto">
              {t.add.back}
            </Button>
          )}
          <Button busy={busy} disabled={!ready} onClick={submit}>
            {busy ? k.checking : replacing ? k.submitReplace : k.submit}
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (ready && !busy) submit();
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
        {vertex && (
          <div className="flex flex-col gap-1.5">
            <label htmlFor={projectId} className="text-[12.5px] font-medium">
              {k.project}
            </label>
            <input
              id={projectId}
              value={project}
              autoComplete="off"
              spellCheck={false}
              autoCapitalize="off"
              autoCorrect="off"
              placeholder="my-project-123456"
              aria-describedby={projectHintId}
              onChange={(e) => {
                setProject(e.target.value);
                setError(null);
              }}
              className="rounded-lg border border-line-strong bg-card px-2.5 py-1.5 font-mono text-[13px] text-fg"
            />
            <span id={projectHintId} className="text-xs text-muted">
              {k.projectHint}
            </span>
          </div>
        )}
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
      {/* A new Kimi key may be another membership's, with Extra Usage on. */}
      {isPlanKind(kind) && (!replacing || kind === "kimi_coding") && <p className="m-0 text-xs text-warn">{k.planNote[kind]}</p>}
      {kind === "deepseek_api" && !replacing && <Callout tone="warn">{k.deepseekWarning}</Callout>}
      <p className="m-0 text-xs text-muted">{kind === "vertex_api" ? k.vertexCheckNote : k.checkNote}</p>
    </AddPanel>
  );
}
