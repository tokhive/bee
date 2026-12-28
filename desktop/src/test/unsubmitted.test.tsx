import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { App } from "../app/App";
import type { Account, ApiKey, PlatformState, Problem } from "../lib/bee";
import { codex, fakeShell, overview, platform, snapshot } from "./fakeShell";

const untrusted: Problem = { code: "submission_untrusted_tee", message: 'untrusted TEE release: attested image "snp-app:7b6e22d0" is not one this release trusts' };
const print = "c0d1".padEnd(64, "0");

const kimi: ApiKey = {
  id: "acc_kimi",
  kind: "kimi_coding",
  last4: "k1Mi",
  key_fingerprint: print,
  managed: "desktop",
  models: ["k3"],
  supply: { platform: "kimi_coding", key_fingerprint: print, ready: false, reasons: ["quota_unknown", "offline"], models: ["k3"], unsold_models: [], denied_models: [], max_concurrent: 4 },
  usage: { observed_at: new Date().toISOString(), plan: "plus", windows: [{ seconds: 18000, used_percent: 41, reset_at: new Date(Date.now() + 3600e3).toISOString() }] },
  submission_problem: untrusted,
};

/** The shared accounts page with one OpenAI account Bee could not submit, for problem, and keys. */
async function show(problem: Problem, keys: ApiKey[] = [], account: Account = { ...codex, source: "oauth" }) {
  const openai: PlatformState = { ...platform("unsubmitted", problem.code), submission_problem: problem };
  openai.sharing.reason = "codex_source_unavailable";
  openai.supply.reasons = ["codex_source_unavailable", "authorization_unavailable"];
  const shell = fakeShell(snapshot({ overview: overview({ accounts: [account] }), platforms: { openai } }));
  shell.answer((method, path) => (method === "GET" && path === "/v1/api-keys" ? { keys } : undefined));
  render(<App shell={shell} />);
  await userEvent.click(await screen.findByRole("button", { name: "共享账号" }));
  return shell;
}

async function openRow(name: RegExp | string) {
  const row = await screen.findByRole("article", { name });
  await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
  return row;
}

describe("a credential Bee could not submit", () => {
  it("says the sign-in is not the cause, and offers an update and a report instead of signing in again", async () => {
    const shell = await show(untrusted);
    const row = await openRow(/OpenAI/);
    expect(within(row).getByText("无法提交凭证")).toHaveClass("text-warn");
    expect(within(row).getByText(/这个版本的 Bee 还不信任 TokHive 当前的安全环境，所以没有提交凭证。这和你的登录无关。/)).toBeInTheDocument();
    expect(within(row).getByText(/Bee 会自动重试，不用重新登录。如果一直这样，请更新 Bee；连接测试环境时，请使用对应的测试版。/)).toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: "重新授权" })).not.toBeInTheDocument();
    expect(within(row).queryByText("登录失效")).not.toBeInTheDocument();
    // docs.tokhive.ai has no such status to link to.
    expect(within(row).queryByRole("button", { name: "查看状态说明" })).not.toBeInTheDocument();
    expect(within(row).getByText(/snp-app:7b6e22d0/)).toHaveTextContent("submission_untrusted_tee");

    await userEvent.click(within(row).getByRole("button", { name: "导出诊断报告" }));
    expect(shell.exportDiagnostics).toHaveBeenCalled();
    vi.mocked(shell.checkUpdate).mockResolvedValueOnce({ state: "up_to_date" });
    await userEvent.click(within(row).getByRole("button", { name: "检查更新" }));
    expect(await screen.findByText("已是最新版本。")).toBeInTheDocument();
    vi.mocked(shell.checkUpdate).mockRejectedValueOnce(new Error("offline"));
    await userEvent.click(within(row).getByRole("button", { name: "检查更新" }));
    expect(await screen.findByText("检查更新失败，请检查网络后重试。")).toBeInTheDocument();
    // The app's own check is running: Settings would have nothing to show.
    vi.mocked(shell.checkUpdate).mockResolvedValueOnce({ state: "idle" });
    await userEvent.click(within(row).getByRole("button", { name: "检查更新" }));
    expect(await screen.findByText("Bee 正在后台检查更新，请稍后再试。")).toBeInTheDocument();
    expect(row).toBeInTheDocument();
    // A new version is installed from Settings.
    vi.mocked(shell.checkUpdate).mockResolvedValueOnce({ state: "available", version: "1.1.0", notes: null });
    await userEvent.click(within(row).getByRole("button", { name: "检查更新" }));
    await waitFor(() => expect(screen.queryByRole("article", { name: /OpenAI/ })).not.toBeInTheDocument());
  });

  it("names another cause without vouching for the sign-in", async () => {
    await show({ code: "submission_unreachable", message: "dial tcp: connection refused" });
    const row = await openRow(/OpenAI/);
    expect(within(row).getByText("无法提交凭证")).toBeInTheDocument();
    expect(within(row).getByText(/Bee 暂时连不上 TokHive，无法确认凭证是否已提交。/)).toBeInTheDocument();
    expect(within(row).queryByText(/和你的登录无关/)).not.toBeInTheDocument();
    expect(within(row).getByText(/connection refused/)).toBeInTheDocument();
  });

  it("says so of an API key, and shows the quota Bee read", async () => {
    await show(untrusted, [kimi]);
    const row = await openRow("Kimi Code ·k1Mi");
    expect(within(row).getByText("无法提交凭证")).toHaveClass("text-warn");
    expect(within(row).getByText(/这和你的 Key 无关。/)).toBeInTheDocument();
    expect(within(row).getByText(/不用更换 Key。/)).toBeInTheDocument();
    expect(within(row).getAllByText(/已用 41%/).length).toBeGreaterThan(0);
    expect(within(row).queryByText("还没读到额度")).not.toBeInTheDocument();
    expect(within(row).getByRole("button", { name: "检查更新" })).toBeInTheDocument();
  });

  it("keeps what TokHive knows of a key for itself", async () => {
    const said = (id: string, reasons: string[]): ApiKey => ({ ...kimi, id, last4: id, supply: { ...kimi.supply!, reasons, ready: reasons.length === 0 } });
    await show(untrusted, [said("a1a1", ["manually_paused"]), said("b2b2", ["api_key_invalid"]), said("c3c3", []), said("d4d4", ["rate_limited"])]);
    expect(within(await screen.findByRole("article", { name: "Kimi Code ·a1a1" })).getByText("已暂停")).toBeInTheDocument();
    expect(within(screen.getByRole("article", { name: "Kimi Code ·b2b2" })).getByText("Key 无效")).toBeInTheDocument();
    expect(within(screen.getByRole("article", { name: "Kimi Code ·c3c3" })).getByText("可接单")).toBeInTheDocument();
    expect(within(screen.getByRole("article", { name: "Kimi Code ·d4d4" })).getByText("被限流")).toBeInTheDocument();
  });

  it("says so of a key TokHive holds no copy of behind a limit, or could not be asked about", async () => {
    const limited: ApiKey = { ...kimi, id: "a1a1", last4: "a1a1", supply: { ...kimi.supply!, reasons: ["rate_limited", "offline"] } };
    await show(untrusted, [limited, { ...kimi, id: "b2b2", last4: "b2b2", supply: undefined }]);
    for (const last4 of ["a1a1", "b2b2"]) {
      const row = await openRow(`Kimi Code ·${last4}`);
      expect(within(row).getByText("无法提交凭证")).toBeInTheDocument();
      expect(within(row).getByText(/这和你的 Key 无关。/)).toBeInTheDocument();
    }
  });

  it("still says a Zhipu key's quota ran out, over what Bee read before", async () => {
    const until = new Date(Date.now() + 2 * 3600e3).toISOString();
    const supply = { ...kimi.supply!, platform: "zhipu_coding" as const, reasons: ["rate_limited", "offline"], blocked_until: until };
    await show(untrusted, [{ ...kimi, kind: "zhipu_coding", supply }]);
    const row = await screen.findByRole("article", { name: /·k1Mi/ });
    expect(within(row).getByText("无法提交凭证")).toBeInTheDocument();
    expect(within(row).getByText(/重置$/)).toBeInTheDocument();
    expect(within(row).queryByText(/41%/)).not.toBeInTheDocument();
  });

  describe("listings of the keys that run together", () => {
    const ready: ApiKey = { ...kimi, supply: { ...kimi.supply!, ready: true, reasons: [] }, submission_problem: undefined };
    const older: ApiKey = { ...ready, usage: { ...ready.usage!, windows: [{ ...ready.usage!.windows![0], used_percent: 23 }] } };
    const unread: ApiKey = { ...ready, usage: undefined };

    /** Two listings asked one after the other, each answered by hand, and what Bee says from then on. */
    async function together(settled: ApiKey) {
      const shell = await show(untrusted, [kimi]);
      const row = await screen.findByRole("article", { name: "Kimi Code ·k1Mi" });
      const answer: ((key: ApiKey) => Promise<void>)[] = [];
      const waiting = [0, 1].map((at) => new Promise((resolve) => (answer[at] = (key) => act(async () => resolve({ keys: [key] })))));
      let asked = 0;
      shell.answer((method, path) => (method === "GET" && path === "/v1/api-keys" ? (waiting[asked++] ?? { keys: [settled] }) : undefined));
      const next = snapshot({ overview: overview({ accounts: [codex] }), platforms: { openai: platform("ready") } });
      act(() => shell.push(next));
      await waitFor(() => expect(asked).toBe(1));
      act(() => shell.push({ ...next }));
      await waitFor(() => expect(asked).toBe(2));
      return { row, first: answer[0], second: answer[1], asked: () => asked };
    }

    it("do not let the one that answers late bring the failure back", async () => {
      const { row, first, second, asked } = await together(ready);
      await second(unread);
      expect(within(row).getByText("可接单")).toBeInTheDocument();
      expect(within(row).queryByText(/41%/)).not.toBeInTheDocument();
      // It waited for the quota the shown list lacks.
      await first(kimi);
      expect(await within(row).findByText(/41%/)).toBeInTheDocument();
      expect(within(row).getByText("可接单")).toBeInTheDocument();
      expect(asked()).toBe(3);
    });

    it("drop a quota the late one found withdrawn", async () => {
      const { row, first, second, asked } = await together(unread);
      await second(ready);
      expect(within(row).getByText(/41%/)).toBeInTheDocument();
      await first(unread);
      await waitFor(() => expect(within(row).queryByText(/41%/)).not.toBeInTheDocument());
      expect(asked()).toBe(3);
    });

    it("do not leave an older quota over a fresh one", async () => {
      const { row, first, second, asked } = await together(ready);
      await first(ready);
      await second(older);
      expect(await within(row).findByText(/41%/)).toBeInTheDocument();
      expect(within(row).queryByText(/23%/)).not.toBeInTheDocument();
      expect(asked()).toBe(3);
    });

    it("are not followed by another when they agree", async () => {
      const { row, first, second, asked } = await together(older);
      await second(ready);
      await first(kimi);
      expect(within(row).getByText(/41%/)).toBeInTheDocument();
      expect(within(row).getByText("可接单")).toBeInTheDocument();
      expect(asked()).toBe(2);
    });
  });
});
