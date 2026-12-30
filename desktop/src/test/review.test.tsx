import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../app/App";
import type { Review, Settings, Snapshot } from "../lib/bee";
import { codex, fakeShell, overview, refuse, review, snapshot } from "./fakeShell";

function show(first: Snapshot, settings: Partial<Settings> = {}) {
  const shell = fakeShell(first, settings);
  render(<App shell={shell} />);
  return shell;
}

async function open() {
  const nav = await screen.findByRole("navigation", { name: "页面" });
  await userEvent.click(within(nav).getByRole("button", { name: "PR 审查" }));
  return screen.findByRole("heading", { name: "PR 审查" });
}

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe("the PR review page", () => {
  it("asks before turning reviews on, then tells Bee", async () => {
    let current: Review = review({ enabled: false });
    const shell = show(snapshot({ review: current }));
    shell.answer((method, path, body) => {
      if (path !== "/v1/review") return {};
      if (method === "PUT") current = review({ enabled: (body as { enabled: boolean }).enabled });
      return current;
    });
    await open();
    const toggle = screen.getByRole("switch", { name: "接 PR 审查任务" });
    expect(toggle).not.toBeChecked();
    await userEvent.click(toggle);
    const dialog = await screen.findByRole("dialog", { name: "开启 PR 审查？" });
    expect(within(dialog).getByText(/买家仓库的完整代码/)).toBeInTheDocument();
    expect(within(dialog).getByText(/所有电脑上的 Bee/)).toBeInTheDocument();
    expect(shell.calls.some((c) => c.method === "PUT")).toBe(false);
    await userEvent.click(within(dialog).getByRole("button", { name: "开启" }));
    expect(shell.calls).toContainEqual({ method: "PUT", path: "/v1/review", body: { enabled: true } });
    await waitFor(() => expect(screen.getByRole("switch", { name: "接 PR 审查任务" })).toBeChecked());
    expect(await screen.findByText("已开启 PR 审查")).toBeInTheDocument();
  });

  it("turns reviews off without asking", async () => {
    const shell = show(snapshot({ review: review() }));
    shell.answer((method, path) => (path === "/v1/review" ? review({ enabled: method === "PUT" ? false : true }) : {}));
    await open();
    await userEvent.click(screen.getByRole("switch", { name: "接 PR 审查任务" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(shell.calls).toContainEqual({ method: "PUT", path: "/v1/review", body: { enabled: false } });
  });

  it("says when TokHive does not confirm the change", async () => {
    const shell = show(snapshot({ review: review() }));
    shell.answer((method, path) => (method === "PUT" && path === "/v1/review" ? refuse(502, "review_unconfirmed") : {}));
    await open();
    await userEvent.click(screen.getByRole("switch", { name: "接 PR 审查任务" }));
    expect(await screen.findByText("TokHive 没有确认这次修改，请稍后再试")).toBeInTheDocument();
  });

  it("shows each review tool, why one cannot be used and how to fix it", async () => {
    show(
      snapshot({
        review: review({
          executors: [
            { executor: "claude", state: "blocked", path: "/opt/homebrew/bin/claude", version: "2.1.3", reason: "ANTHROPIC_BASE_URL points at another API.", fix: "Remove it from ~/.claude/settings.json." },
            { executor: "agy", state: "missing", fix: "Install the Antigravity CLI." },
          ],
        }),
      }),
    );
    await open();
    const claude = screen.getByLabelText("Claude Code");
    expect(within(claude).getByText("被设置拒绝")).toBeInTheDocument();
    expect(within(claude).getByText("/opt/homebrew/bin/claude")).toBeInTheDocument();
    expect(within(claude).getByText(/ANTHROPIC_BASE_URL/)).toBeInTheDocument();
    expect(within(claude).getByText(/Remove it from/)).toBeInTheDocument();
    expect(within(screen.getByLabelText("Antigravity CLI")).getByText("没有找到")).toBeInTheDocument();
    // The sidebar points at it while reviews are on.
    const nav = screen.getByRole("navigation", { name: "页面" });
    expect(within(nav).getByRole("button", { name: "PR 审查" })).toHaveAccessibleDescription("PR 审查的执行工具需要处理");
  });

  it("keeps a path the person chooses and can go back to looking for it", async () => {
    const shell = show(snapshot({ review: review() }));
    vi.mocked(shell.pickFile).mockResolvedValue("/Users/a/bin/agy");
    await open();
    const agy = screen.getByLabelText("Antigravity CLI");
    await userEvent.click(within(agy).getByRole("button", { name: "选择路径…" }));
    expect(shell.setSettings).toHaveBeenCalledWith({ review_agy_path: "/Users/a/bin/agy" });
    await userEvent.click(await within(screen.getByLabelText("Antigravity CLI")).findByRole("button", { name: "恢复自动查找" }));
    expect(shell.setSettings).toHaveBeenCalledWith({ review_agy_path: "" });
  });

  it("cannot choose a path for a Bee run from the command line", async () => {
    show(snapshot({ service: "external", review: review() }));
    await open();
    expect(within(screen.getByLabelText("Claude Code")).getByRole("button", { name: "选择路径…" })).toBeDisabled();
    expect(screen.getByText(/BEE_CLAUDE_BIN/)).toBeInTheDocument();
  });

  it("lists the reviews in progress and a usage-limit pause", async () => {
    const started = new Date();
    started.setHours(9, 5, 0, 0);
    show(
      snapshot({
        review: review({
          running: [{ id: "t1", executor: "claude", repository: "acme/web", pull_request: 42, model: "claude-sonnet-5-5", started_at: started.toISOString(), cost_usd: "0.84" }],
          paused_until: new Date(Date.now() + 3600 * 1000).toISOString(),
        }),
      }),
    );
    await open();
    const running = screen.getByRole("region", { name: "进行中" });
    expect(within(running).getByText("1/2")).toBeInTheDocument();
    expect(within(running).getByText("acme/web")).toBeInTheDocument();
    expect(within(running).getByText("#42")).toBeInTheDocument();
    expect(within(running).getByText(/claude-sonnet-5-5 · 09:05 开始/)).toBeInTheDocument();
    expect(within(running).getByText("已产生 $0.84")).toBeInTheDocument();
    expect(within(running).getByText(/Claude 的用量接近或已到上限，.* 前不接新的 Claude 审查任务/)).toBeInTheDocument();
    const nav = screen.getByRole("navigation", { name: "页面" });
    expect(within(nav).getByRole("button", { name: "PR 审查" })).toHaveAccessibleDescription("1 个审查进行中");
  });

  it("says the machine's Claude sign-in is shared and reviewed with", async () => {
    show(snapshot({ review: review() }));
    await open();
    expect(screen.getByText(/审查和共享会消耗同一份额度/)).toBeInTheDocument();
  });

  it("does not mention a shared quota when the Claude account is not this machine's", async () => {
    show(snapshot({ overview: overview({ accounts: [codex] }), review: review() }));
    await open();
    expect(screen.queryByText(/审查和共享会消耗同一份额度/)).toBeNull();
  });

  it("asks an old Bee to update, and needs a tool before turning on", async () => {
    const { unmount } = render(<App shell={fakeShell(snapshot({ review: null }))} />);
    await open();
    expect(screen.getByText(/不支持 PR 审查/)).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "接 PR 审查任务" })).toBeDisabled();
    unmount();

    show(snapshot({ review: review({ enabled: false, executors: [{ executor: "claude", state: "missing" }, { executor: "agy", state: "missing" }] }) }));
    await open();
    expect(screen.getByText(/先安装 Claude Code 或 Antigravity CLI/)).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "接 PR 审查任务" })).toBeDisabled();
  });

  it("asks Bee again while the page is open", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const shell = show(snapshot({ review: review() }));
    shell.answer((_method, path) => (path === "/v1/review" ? review({ running: [{ id: "t2", executor: "agy", repository: "acme/api", pull_request: 7, model: "gemini-3-pro", started_at: new Date().toISOString() }] }) : {}));
    await open();
    await act(async () => {
      vi.advanceTimersByTime(10000);
    });
    expect(await screen.findByText("acme/api")).toBeInTheDocument();
  });
});

describe("quitting with reviews in progress", () => {
  it("says they go back to TokHive", async () => {
    const shell = show(snapshot({ review: review({ running: [{ id: "t1", executor: "claude", repository: "acme/web", pull_request: 42, model: "m", started_at: new Date().toISOString() }] }) }));
    await screen.findByRole("heading", { name: "仪表盘" });
    act(() => shell.requestQuit());
    const dialog = await screen.findByRole("dialog", { name: "退出后将停止共享" });
    expect(within(dialog).getByText(/还有 1 个 PR 审查在进行/)).toBeInTheDocument();
  });
});
