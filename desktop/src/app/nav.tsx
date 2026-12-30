import * as React from "react";
import type { Account, ApiKey, ApiKind, Handover, PlatformId } from "../lib/bee";

export type BindMode = "onboarding" | "switch" | "rebind";
/** "import" is the method step with the file import open; "kind" picks Zhipu's kind of key and "key" takes the key. */
export type AddStep = "platform" | "method" | "import" | "authorize" | "kind" | "key";

export type Screen =
  | { name: "welcome" }
  | { name: "bind"; mode: BindMode }
  /** accounts says, for a switch, what to do with each account on this computer. */
  | { name: "wait"; mode: BindMode; hive?: string; accounts?: Record<string, Handover> }
  | { name: "done" }
  | { name: "dashboard" }
  | { name: "accounts" }
  | { name: "review" }
  | { name: "logs" }
  | { name: "settings" }
  /** replacing is removed once the new account is added; again is signed in again in the browser. */
  | { name: "add"; step: AddStep; platform?: PlatformId; replacing?: Account; again?: Account; kind?: ApiKind; replacingKey?: ApiKey };

/** The pages the sidebar lists, in order. */
export const PAGES = ["dashboard", "accounts", "review", "logs", "settings"] as const;
export type Page = (typeof PAGES)[number];

/** behind is the page the add-account dialog opened over. */
export type Nav = { screen: Screen; behind: Screen; go: (screen: Screen) => void; onboarding: boolean; finishOnboarding: () => void };

export const NavContext = React.createContext<Nav | null>(null);

export function useNav(): Nav {
  const nav = React.useContext(NavContext);
  if (!nav) throw new Error("useNav outside App");
  return nav;
}
