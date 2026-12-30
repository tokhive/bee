import { render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { App } from "../app/App";
import { claude, fakeShell, type FakeShell, overview, platform, refuse, snapshot } from "./fakeShell";
import type { Settings, Snapshot } from "../lib/bee";

/**
 * Opens the shared accounts page. `prepare` answers Bee before the page asks;
 * `open: false` stays on the first page, for a window that shows no pages yet.
 */
async function show(first: Snapshot, settings: Partial<Settings> = {}, { prepare, open = true }: { prepare?: (shell: FakeShell) => void; open?: boolean } = {}) {
  const shell = fakeShell(first, settings);
  prepare?.(shell);
  render(<App shell={shell} />);
  if (!open) return shell;
  const page = settings.language === "en" ? "Shared accounts" : "共享账号";
  await userEvent.click(await screen.findByRole("button", { name: page }));
  return shell;
}

const card = (name: RegExp) => screen.getByRole("article", { name });

/** Finds an account's row and opens its details, as a click on the row does. */
async function opened(name: RegExp) {
  const row = await screen.findByRole("article", { name });
  const toggle = within(row).getByRole("button", { name: /展开详情|收起详情|Show details|Hide details/ });
  if (toggle.getAttribute("aria-expanded") !== "true") await userEvent.click(toggle);
  return row;
}

describe("account conclusions", () => {
  it("lists both accounts as rows, sharing, without credentials", async () => {
    await show(snapshot());
    expect(await screen.findByRole("heading", { name: "2 个账号都在共享" })).toBeInTheDocument();
    expect(screen.getByText(/Bee 已连接 · 2 个在共享/)).toBeInTheDocument();
    const c = card(/Claude/);
    expect(within(c).getByText("可接单")).toBeInTheDocument();
    expect(within(c).getByText("b.lee@gmail.com")).toBeInTheDocument();
    expect(within(c).getByText("本机登录")).toBeInTheDocument();
    expect(within(card(/OpenAI/)).getByText("导入文件")).toBeInTheDocument();
    expect(within(c).getAllByText("Max").length).toBeGreaterThan(0);
    expect(within(c).getByRole("button", { name: "暂停共享" })).toBeInTheDocument();
    // The row shows the window closest to running out; its details show them all.
    expect(within(c).getByText("5 小时 · 已用 42%")).toBeInTheDocument();
    expect(within(c).getByRole("progressbar", { name: "5 小时" })).toHaveAttribute("aria-valuenow", "42");
    expect(within(c).queryByText("额度 · 到点自动重置")).not.toBeInTheDocument();
    await opened(/Claude/);
    expect(within(c).getByText("额度 · 到点自动重置")).toBeInTheDocument();
    expect(within(c).getByRole("progressbar", { name: "每周" })).toHaveAttribute("aria-valuenow", "18");
    expect(within(c).getByText("3f9a12c0")).toBeInTheDocument();
    expect(within(c).getByText("这个账号可以接收 TokHive 的请求。额度用完时会自动暂停接单，重置后恢复。")).toBeInTheDocument();
    // A click anywhere on the row but its buttons closes it again.
    await userEvent.click(within(c).getByText("b.lee@gmail.com"));
    expect(within(c).queryByText("3f9a12c0")).not.toBeInTheDocument();
  });

  it("puts an account that needs the person first, opened", async () => {
    await show(snapshot({ platforms: { claude: platform("ready"), openai: platform("rejected", "codex_authorization_rejected") } }));
    const rows = await screen.findAllByRole("article");
    expect(rows[0]).toHaveAccessibleName(/OpenAI/);
    expect(within(rows[0]).getByRole("button", { name: "收起详情" })).toHaveAttribute("aria-expanded", "true");
    expect(within(rows[1]).getByRole("button", { name: "展开详情" })).toHaveAttribute("aria-expanded", "false");
  });

  it("syncing: says what it waits for and shows no quota yet", async () => {
    await show(snapshot({ overview: overview({ accounts: [claude] }), platforms: { claude: platform("syncing", "capabilities_unknown") } }));
    const c = await opened(/Claude/);
    expect(within(c).getByText("正在同步")).toBeInTheDocument();
    expect(within(c).getByText(/通常需要 1 到 3 分钟/)).toBeInTheDocument();
    expect(within(c).getByText("额度 · 暂无数据")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "1 个正在同步" })).toBeInTheDocument();
  });

  it("an account not read from Hive yet counts as syncing", async () => {
    await show(snapshot({ platforms: { openai: platform("ready") } }));
    const c = await screen.findByRole("article", { name: /Claude/ });
    expect(within(c).getByText("正在同步")).toBeInTheDocument();
  });

  it("paused: offers to start sharing", async () => {
    await show(snapshot({ platforms: { claude: platform("paused", "manually_paused"), openai: platform("paused", "manually_paused") } }));
    expect(await screen.findByRole("heading", { name: "所有共享已暂停" })).toBeInTheDocument();
    const c = await opened(/Claude/);
    expect(within(c).getByText("已暂停")).toBeInTheDocument();
    expect(within(c).getByText("你暂停了共享，这个账号不会接新的请求。")).toBeInTheDocument();
    expect(within(c).getByRole("button", { name: "开始共享" })).toBeInTheDocument();
  });

  it("quota used up: marks the window and says when it resets", async () => {
    const windows = [
      { seconds: 18000, used_percent: 10, reset_at: new Date(Date.now() + 3600e3).toISOString() },
      { seconds: 604800, used_percent: 100, reset_at: new Date(Date.now() + 3 * 86400e3).toISOString() },
    ];
    await show(snapshot({ platforms: { claude: platform("ready"), openai: platform("exhausted", "quota_exhausted", { windows }) } }));
    const c = await opened(/OpenAI/);
    expect(within(c).getByText("额度用完")).toBeInTheDocument();
    expect(within(c).getByText(/^本周额度已用完，周. \d\d:\d\d 重置后自动恢复共享。$/)).toBeInTheDocument();
    // The row names the window that ran out; the bar of a full window is red.
    expect(within(c).getAllByText("每周 · 已用 100%")).toHaveLength(2);
    for (const bar of within(c).getAllByRole("progressbar", { name: "每周" })) expect(bar.firstElementChild).toHaveClass("bg-bad");
    expect(screen.getByRole("heading", { name: "1 个共享中，1 个暂时不能接单" })).toBeInTheDocument();
  });

  it("waiting for other reasons: Bee's cause and that it recovers", async () => {
    await show(snapshot({ platforms: { claude: platform("throttled", "rate_limited"), openai: platform("offline", "offline") } }));
    expect(await within(await opened(/Claude/)).findByText("平台正在限制这个账号的使用频率。")).toBeInTheDocument();
    expect(within(await opened(/OpenAI/)).getByText("TokHive 现在连不上这台电脑。")).toBeInTheDocument();
  });

  it("missing quota windows say there is no data", async () => {
    await show(snapshot({ platforms: { claude: platform("ready", undefined, { windows: [] }), openai: platform("ready", undefined, { windows: [{ seconds: 18000, used_percent: null }] }) } }));
    expect(await within(await opened(/Claude/)).findByText("额度 · 暂无数据")).toBeInTheDocument();
    const openai = await opened(/OpenAI/);
    // Neither the row nor the window has a figure to show.
    expect(within(openai).getAllByText("暂无数据")).toHaveLength(2);
  });

  it("old quota data says when it was read", async () => {
    await show(snapshot({ platforms: { claude: platform("ready", undefined, { observed_at: new Date(Date.now() - 40 * 60e3).toISOString() }), openai: platform("ready") } }));
    expect(await within(await opened(/Claude/)).findByText(/更新于 40 分钟前/)).toBeInTheDocument();
  });

  it("sign-in expired here: how to sign in again, and check again", async () => {
    const shell = await show(snapshot({ platforms: { claude: platform("rejected", "claude_authorization_rejected"), openai: platform("ready") } }));
    const c = await screen.findByRole("article", { name: /Claude/ });
    expect(within(c).getByText("授权被拒")).toBeInTheDocument();
    expect(within(c).getByText("Claude 拒绝了这个账号的授权，通常是登录已失效。")).toBeInTheDocument();
    expect(within(c).getByText("claude")).toBeInTheDocument();
    shell.answer(() => ({ platform: "claude", available: false, problem: { code: "BEE-CLAUDE-SOURCE", message: "" } }));
    await userEvent.click(within(c).getByRole("button", { name: "我已重新登录，重新检测" }));
    expect(await within(c).findByRole("alert")).toHaveTextContent("仍然无法读取登录，请确认已在官方客户端重新登录。");
    expect(screen.getByRole("heading", { name: "1 个账号需要你处理" })).toBeInTheDocument();
  });

  it("imported sign-in expired: import the file again", async () => {
    await show(snapshot({ platforms: { claude: platform("ready"), openai: platform("rejected", "codex_authorization_rejected") } }));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(c).getByText(/在导出文件的那台电脑上重新登录/)).toBeInTheDocument();
    // Signing in in the browser gives Bee a sign-in of its own; a new file is the other way.
    expect(within(c).getAllByRole("button", { name: "重新授权" })[0]).toBeInTheDocument();
    await userEvent.click(within(c).getByRole("button", { name: "重新导入凭证文件" }));
    expect(await screen.findByRole("heading", { name: "添加 OpenAI 账号" })).toBeInTheDocument();
    expect(screen.getByText("其他方式：从文件导入").closest("details")).toHaveAttribute("open");
  });

  it("client switched accounts: names the new one and confirms the switch", async () => {
    const shell = await show(snapshot({ platforms: { claude: platform("unconfirmed", "claude_confirmation_required"), openai: platform("ready") } }), {}, {
      prepare: (shell) =>
        shell.answer((method, path) => {
          if (path === "/v1/platforms/claude/login") return { platform: "claude", available: true, email: "d.kim@gmail.com", fingerprint: "5b20" };
          if (method === "POST" && path === "/v1/accounts/acc_claude/confirm") return {};
        }),
    });
    const c = await screen.findByRole("article", { name: /Claude/ });
    expect(await within(c).findByText("检测到 Claude Code 现在登录的是 d.kim@gmail.com，和之前共享的 b.lee@gmail.com 不同。")).toBeInTheDocument();
    await userEvent.click(within(c).getByRole("button", { name: "改用新账号" }));
    await waitFor(() => expect(shell.calls.some((c) => c.path === "/v1/accounts/acc_claude/confirm")).toBe(true));
    expect(await screen.findByText("已改用新账号")).toBeInTheDocument();
  });

  it("account used by someone else: offers to remove it", async () => {
    await show(snapshot({ platforms: { claude: platform("ready"), openai: platform("claimed", "codex_account_in_use") } }));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(c).getByText("这个 ChatGPT 账号已被另一个 TokHive 账号使用。")).toBeInTheDocument();
    await userEvent.click(within(c).getByRole("button", { name: "删除这个账号" }));
    expect(await screen.findByRole("dialog", { name: "删除 OpenAI 账号？" })).toBeInTheDocument();
  });

  it("account used by someone else: names who holds it", async () => {
    const claimed = platform("claimed", "codex_account_in_use");
    claimed.supply.holder = { email: "w***@g***.com", since: "2026-12-01T08:00:00Z", bee_online: false, bee_last_seen_at: "2026-12-20T10:30:00Z" };
    await show(snapshot({ platforms: { claude: platform("ready"), openai: claimed } }));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(c).getByText(/^占用方：TokHive 账号 w\*\*\*@g\*\*\*\.com，12\/1 \d\d:\d\d 起；对方的 Bee 最后在线于 12\/20 \d\d:\d\d。$/)).toBeInTheDocument();
    expect(within(c).getByText(/TokHive 控制台“设备”页释放/)).toBeInTheDocument();
  });

  it("account released by an administrator: says so, not that someone holds it", async () => {
    await show(snapshot({ platforms: { claude: platform("ready"), openai: platform("claimed", "codex_account_released") } }));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(c).getByText("TokHive 管理员已将这个 ChatGPT 账号从你名下释放，你不能再共享它。")).toBeInTheDocument();
    expect(within(c).queryByText(/占用方/)).not.toBeInTheDocument();
    expect(within(c).getByRole("button", { name: "删除这个账号" })).toBeInTheDocument();
  });

  it("restricted: contact support with the account number", async () => {
    const shell = await show(snapshot({ platforms: { claude: platform("ready"), openai: platform("suspended", "banned") } }));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(c).getByText("已停用")).toBeInTheDocument();
    expect(within(c).getByText("TokHive 暂停了这个账号的共享。")).toBeInTheDocument();
    expect(within(c).queryByRole("button", { name: "暂停共享" })).not.toBeInTheDocument();
    await userEvent.click(within(c).getByRole("button", { name: "复制编号" }));
    expect(shell.copy).toHaveBeenCalledWith("81d0e7aa");
    expect(within(c).getByText("技术详情")).toBeInTheDocument();
  });

  it("plan not supported: Unsupported, and signing in again is not offered", async () => {
    await show(snapshot({ platforms: { claude: platform("ready"), openai: platform("unsupported", "model_unavailable") } }));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(c).getByText("套餐不支持")).toBeInTheDocument();
    expect(within(c).getByText("TokHive 提供的模型在这个账号的套餐下都用不了。")).toBeInTheDocument();
    expect(within(c).queryByRole("button", { name: /重新授权|重新检测/ })).not.toBeInTheDocument();
  });

  it("busy takes work: it counts as sharing and can be paused", async () => {
    await show(snapshot({ platforms: { claude: platform("busy", "concurrency_full"), openai: platform("ready") } }));
    const c = await screen.findByRole("article", { name: /Claude/ });
    expect(within(c).getByText("满负荷")).toBeInTheDocument();
    expect(within(c).getByRole("button", { name: "暂停共享" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "2 个账号都在共享" })).toBeInTheDocument();
  });

  it("a reason this Bee doesn't know: Blocked, update Bee", async () => {
    await show(snapshot({ platforms: { claude: platform("blocked", "something_new"), openai: platform("ready") } }));
    const c = await opened(/Claude/);
    expect(within(c).getByText("无法接单")).toBeInTheDocument();
    expect(within(c).getByText("这个版本的 Bee 还不认识 TokHive 给的原因，请更新 Bee。")).toBeInTheDocument();
  });

  it("an older Bee without a status: read from its sharing conclusion", async () => {
    const old = platform("rejected", "codex_authorization_rejected");
    delete old.status;
    await show(snapshot({ platforms: { claude: platform("ready"), openai: old } }));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(c).getByText("授权被拒")).toBeInTheDocument();
  });

  it("syncing for over ten minutes asks the person to look", async () => {
    const shell = await show(snapshot({ overview: overview({ accounts: [claude] }), platforms: { claude: platform("syncing", "capabilities_unknown") } }));
    await screen.findByRole("article", { name: /Claude/ });
    const realNow = Date.now;
    Date.now = () => realNow() + 11 * 60e3;
    try {
      shell.push(snapshot({ overview: overview({ accounts: [claude] }), platforms: { claude: platform("syncing", "capabilities_unknown") } }));
      const c = await screen.findByRole("article", { name: /Claude/ });
      expect(await within(c).findByText(/同步已超过 10 分钟/)).toBeInTheDocument();
      expect(within(c).getByText("正在同步")).toBeInTheDocument();
      await userEvent.click(within(c).getByRole("button", { name: "导出诊断报告" }));
      expect(shell.exportDiagnostics).toHaveBeenCalled();
    } finally {
      Date.now = realNow;
    }
  });

  it("the account number term explains itself on focus", async () => {
    await show(snapshot());
    const c = await opened(/Claude/);
    const term = within(c).getByRole("button", { name: "账号编号" });
    term.focus();
    expect(await screen.findByRole("tooltip")).toHaveTextContent("用于联系客服时核对账号，不是密码，可以放心提供。");
  });

  it("no accounts: an empty state with a big add button", async () => {
    await show(snapshot({ overview: overview({ accounts: undefined }), platforms: {} }));
    expect(await screen.findByRole("heading", { name: "还没有添加 AI 账号" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "+ 添加 AI 账号" }));
    expect(await screen.findByRole("heading", { name: "添加账号" })).toBeInTheDocument();
  });
});

describe("pause, resume, remove", () => {
  async function pauseClaude() {
    const c = await screen.findByRole("article", { name: /Claude/ });
    await userEvent.click(within(c).getByRole("button", { name: "暂停共享" }));
    return c;
  }

  it("pausing waits for Bee and then shows the paused card", async () => {
    const shell = await show(snapshot());
    shell.answer(() => ({ paused: true }));
    const c = await pauseClaude();
    expect(shell.calls).toContainEqual({ method: "PUT", path: "/v1/platforms/claude/supply", body: { paused: true } });
    expect(within(c).getByRole("button", { name: /正在暂停/ })).toHaveAttribute("aria-busy", "true");
    expect(await screen.findByText("已暂停共享。正在处理的请求会正常完成。")).toBeInTheDocument();
    shell.push(snapshot({ platforms: { claude: platform("paused", "manually_paused"), openai: platform("ready") } }));
    expect(await within(c).findByRole("button", { name: "开始共享" })).toBeInTheDocument();
  });

  it("a pause Hive did not confirm leaves the card as it was and can be retried", async () => {
    const shell = await show(snapshot());
    shell.answer(() => refuse(502, "supply_unconfirmed"));
    const c = await pauseClaude();
    expect(await within(c).findByRole("alert")).toHaveTextContent("暂停失败：TokHive 没有确认这次操作，共享状态保持不变。");
    expect(within(c).getByText("可接单")).toBeInTheDocument();
    expect(within(c).getByRole("button", { name: "暂停共享" })).toBeInTheDocument();
    shell.answer(() => ({ paused: true }));
    await userEvent.click(within(c).getByRole("button", { name: "重试" }));
    await waitFor(() => expect(within(c).queryByRole("alert")).not.toBeInTheDocument());
    expect(shell.calls.filter((call) => call.method === "PUT")).toHaveLength(2);
  });

  it("a resume that cannot reach the background service says so", async () => {
    const shell = await show(snapshot({ platforms: { claude: platform("paused", "manually_paused"), openai: platform("ready") } }));
    shell.answer(() => refuse(0, "unreachable"));
    const c = await screen.findByRole("article", { name: /Claude/ });
    await userEvent.click(within(c).getByRole("button", { name: "开始共享" }));
    expect(await within(c).findByRole("alert")).toHaveTextContent("恢复失败：无法连接后台服务，状态未改变。");
    expect(within(c).getByText("已暂停")).toBeInTheDocument();
  });

  it("removing asks first, then removes", async () => {
    const shell = await show(snapshot());
    shell.answer(() => ({ removed: "acc_claude" }));
    const c = await screen.findByRole("article", { name: /Claude/ });
    await userEvent.click(within(c).getByRole("button", { name: "更多操作" }));
    await userEvent.click(await screen.findByRole("menuitem", { name: "删除账号" }));
    const dialog = await screen.findByRole("dialog", { name: "删除 Claude 账号？" });
    expect(within(dialog).getByText("删除后，这台电脑将不再共享 b.lee@gmail.com。")).toBeInTheDocument();
    expect(within(dialog).getByText("不会退出你在 Claude Code 里的登录。")).toBeInTheDocument();
    expect(within(dialog).getByText("TokHive 也会移除这个账号，之后你或其他人都可以重新添加。")).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: "删除" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(shell.calls).toContainEqual({ method: "DELETE", path: "/v1/accounts/acc_claude", body: undefined });
    expect(await screen.findByText("已删除 Claude 账号")).toBeInTheDocument();
  });

  it("removing an imported account says its copy goes too; a failure keeps it", async () => {
    const shell = await show(snapshot());
    shell.answer(() => refuse(502, "pause_unconfirmed"));
    const c = await screen.findByRole("article", { name: /OpenAI/ });
    await userEvent.click(within(c).getByRole("button", { name: "更多操作" }));
    await userEvent.click(await screen.findByRole("menuitem", { name: "删除账号" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("应用保存的凭证副本也会被删除。")).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: "删除" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("删除失败：TokHive 没有确认暂停，所以什么都没变。");
    expect(within(dialog).getByRole("button", { name: "重试" })).toBeInTheDocument();
    await userEvent.keyboard("{Escape}");
    expect(card(/OpenAI/)).toBeInTheDocument();
  });

  it("a switch Hive did not confirm keeps the card and says why", async () => {
    const shell = await show(snapshot({ platforms: { claude: platform("unconfirmed", "claude_confirmation_required"), openai: platform("ready") } }));
    shell.answer((method) => (method === "POST" ? refuse(502, "confirmation_unconfirmed") : { available: false }));
    const c = await screen.findByRole("article", { name: /Claude/ });
    await userEvent.click(within(c).getByRole("button", { name: "改用新账号" }));
    expect(await within(c).findByRole("alert")).toHaveTextContent("切换失败：TokHive 没有确认换号。");
  });

  it("the menu works from the keyboard", async () => {
    await show(snapshot());
    const c = await screen.findByRole("article", { name: /Claude/ });
    within(c).getByRole("button", { name: "更多操作" }).focus();
    await userEvent.keyboard("{Enter}");
    expect(await screen.findByRole("menu")).toBeInTheDocument();
    // Sign in in the browser instead, copy the number, remove.
    await userEvent.keyboard("{ArrowDown}{ArrowDown}{Enter}");
    expect(await screen.findByRole("dialog", { name: "删除 Claude 账号？" })).toBeInTheDocument();
  });
});

describe("global banners", () => {
  it("background service not running: retry and export diagnostics", async () => {
    const shell = await show(snapshot({ service: "stopped", overview: null, platforms: {} }));
    const banner = await screen.findByRole("alert");
    expect(banner).toHaveTextContent("Bee 后台服务没有运行，暂时无法共享。");
    expect(screen.getByRole("heading", { name: "暂时无法显示共享状态" })).toBeInTheDocument();
    await userEvent.click(within(banner).getByRole("button", { name: "重试" }));
    expect(shell.retryService).toHaveBeenCalled();
    await userEvent.click(within(banner).getByRole("button", { name: "导出诊断" }));
    expect(await screen.findByText(/诊断报告已保存（已脱敏）/)).toBeInTheDocument();
    within(banner).getByRole("button", { name: "后台服务" }).focus();
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/后台服务是 Bee 负责连接 TokHive/);
  });

  it("reconnecting: a warning, and cards without a conclusion", async () => {
    await show(snapshot({ overview: overview({ connection: "connecting" }), platforms: {} }));
    expect(await screen.findByText("正在重新连接 TokHive…")).toBeInTheDocument();
    expect(screen.getByText("连接中")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "暂时无法显示共享状态" })).toBeInTheDocument();
    expect(within(card(/Claude/)).queryByText("可接单")).not.toBeInTheDocument();
  });

  it("replaced: link this computer again", async () => {
    await show(snapshot({ overview: overview({ binding: "replaced", connection: "disconnected" }), platforms: {} }));
    const banner = await screen.findByRole("alert");
    expect(banner).toHaveTextContent("这台电脑已不再绑定：你的 TokHive 账号绑定了另一台电脑。");
    await userEvent.click(within(banner).getByRole("button", { name: "重新绑定这台电脑" }));
    expect(await screen.findByRole("heading", { name: "重新绑定这台电脑" })).toBeInTheDocument();
  });

  it("invalid link: says TokHive no longer accepts it", async () => {
    await show(snapshot({ overview: overview({ binding: "invalid", connection: "disconnected" }), platforms: {} }));
    expect(await screen.findByRole("alert")).toHaveTextContent("TokHive 不再接受这台电脑的绑定");
  });

  it("run from the command line: a note, and accounts are managed there", async () => {
    await show(
      snapshot({
        service: "external",
        overview: overview({ mode: "cli", accounts: undefined, sources: [{ name: "claude", platform: "claude" }] }),
        platforms: { claude: platform("ready") },
      }),
    );
    expect(await screen.findByText(/Bee 正由命令行或系统服务在后台运行/)).toBeInTheDocument();
    expect(screen.getByText(/请在命令行中用 bee setup 添加或删除账号/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "+ 添加账号" })).not.toBeInTheDocument();
    const c = card(/Claude/);
    expect(within(c).getByRole("button", { name: "暂停共享" })).toBeInTheDocument();
    expect(within(c).queryByRole("button", { name: "更多操作" })).not.toBeInTheDocument();
  });

  it("an older Bee holds the configuration: says so and offers the stop command", async () => {
    const shell = await show(snapshot({ service: "stopped", overview: null, platforms: {}, occupied: { pid: 4821 } }));
    const banner = await screen.findByRole("alert");
    expect(banner).toHaveTextContent("这台电脑上有旧版命令行 Bee 正在运行（进程 4821），请先停止它。");
    expect(banner).not.toHaveTextContent("后台服务没有运行");
    await userEvent.click(within(banner).getByRole("button", { name: "复制停止命令" }));
    expect(shell.copy).toHaveBeenCalledWith("kill 4821");
    expect(await screen.findByText("停止命令已复制")).toBeInTheDocument();
  });

  it("an older Bee whose process is unknown has no command to copy", async () => {
    await show(snapshot({ service: "stopped", overview: null, platforms: {}, occupied: { pid: null } }), { language: "en", resolved_language: "en" });
    const banner = await screen.findByRole("alert");
    expect(banner).toHaveTextContent("An older Bee run from the command line is running on this computer. Stop it first.");
    expect(within(banner).queryByRole("button", { name: /stop command/ })).not.toBeInTheDocument();
  });

  it("starting: waits for the background service", async () => {
    await show(snapshot({ service: "starting", overview: null, platforms: {} }), {}, { open: false });
    expect(await screen.findByText("正在连接后台服务…")).toBeInTheDocument();
  });
});

describe("English", () => {
  it("shows the home page in English", async () => {
    await show(snapshot({ platforms: { claude: platform("rejected", "claude_authorization_rejected"), openai: platform("paused", "manually_paused") } }), { language: "en", resolved_language: "en" });
    expect(await screen.findByRole("heading", { name: "1 account needs your attention" })).toBeInTheDocument();
    const c = card(/Claude/);
    expect(within(c).getByText("Rejected")).toBeInTheDocument();
    expect(within(c).getByText("Claude rejected this account's sign-in. It has usually expired.")).toBeInTheDocument();
    expect(within(c).getByRole("button", { name: "I signed in again, check again" })).toBeInTheDocument();
    expect(within(card(/OpenAI/)).getByRole("button", { name: "Start sharing" })).toBeInTheDocument();
  });

  it("joins Bee's cause and fix with a space in English", async () => {
    await show(snapshot({ overview: overview({ accounts: [claude] }), platforms: { claude: platform("syncing", "capabilities_unknown") } }), { language: "en", resolved_language: "en" });
    const c = await opened(/Claude/);
    expect(within(c).getByText("Bee is reading this account's models and quota. Nothing to do. It usually takes 1 to 3 minutes.")).toBeInTheDocument();
  });

  it("English failures read naturally", async () => {
    const shell = await show(snapshot(), { language: "en", resolved_language: "en" });
    shell.answer(() => refuse(0, "unreachable"));
    const c = await screen.findByRole("article", { name: /Claude/ });
    await userEvent.click(within(c).getByRole("button", { name: "Pause sharing" }));
    expect(await within(c).findByRole("alert")).toHaveTextContent("Could not pause: Cannot reach the background service; nothing changed.");
  });
});
