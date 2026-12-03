import { act, fireEvent, render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../app/App";
import { parseLine } from "../screens/Logs";
import { claude, codex, earningsAnswer, fakeShell, overview, platform, refuse, snapshot } from "./fakeShell";
import { clock } from "../lib/stats";
import type { Settings, Snapshot } from "../lib/bee";

function show(first: Snapshot, settings: Partial<Settings> = {}) {
  const shell = fakeShell(first, settings);
  render(<App shell={shell} />);
  return shell;
}

afterEach(() => {
  vi.restoreAllMocks();
  delete document.documentElement.dataset.theme;
  localStorage.clear();
});

describe("the dashboard", () => {
  it("opens first and says who is linked, the connection and how many accounts share", async () => {
    show(snapshot({ platforms: { claude: platform("sharing"), openai: platform("action", "codex_authorization_rejected") } }));
    expect(await screen.findByRole("heading", { name: "仪表盘" })).toBeInTheDocument();
    const main = screen.getByRole("main");
    expect(within(main).getByText("a.chen@gmail.com")).toBeInTheDocument();
    expect(within(main).getByText("已连接")).toBeInTheDocument();
    expect(within(main).getByText("1 个在共享")).toBeInTheDocument();
    expect(within(main).getByText(/1 个待处理/)).toBeInTheDocument();
    await userEvent.click(within(main).getByRole("button", { name: /共享账号/ }));
    expect(await screen.findByRole("article", { name: /Claude/ })).toBeInTheDocument();
  });

  it("with no accounts, the accounts card adds the first one", async () => {
    show(snapshot({ overview: overview({ accounts: [] }), platforms: {} }));
    await screen.findByRole("heading", { name: "仪表盘" });
    const main = screen.getByRole("main");
    expect(await within(main).findByText("还没有账号")).toBeInTheDocument();
    await userEvent.click(within(main).getByRole("button", { name: /共享账号/ }));
    expect(await screen.findByRole("heading", { name: "添加账号" })).toBeInTheDocument();
  });

  it("says when Bee is reconnecting", async () => {
    show(snapshot({ overview: overview({ connection: "connecting" }) }));
    await screen.findByRole("heading", { name: "仪表盘" });
    const main = screen.getByRole("main");
    expect(await within(main).findByText("正在连接 TokHive")).toBeInTheDocument();
  });
});

describe("the dashboard's figures", () => {
  const statsCalls = (shell: ReturnType<typeof show>, kind: string) => shell.calls.filter((c) => c.path.startsWith(`/v1/stats/${kind}`)).map((c) => c.path);

  it("shows the account's earnings, where they came from and the shared tokens", async () => {
    const shell = show(snapshot());
    const earnings = await screen.findByRole("region", { name: "收益" });
    expect(await within(earnings).findByTestId("earnings-total")).toHaveTextContent(/^78\.25\s*USDT$/);
    expect(within(earnings).getByTestId("earnings-month")).toHaveTextContent(/^73\.12\s*USDT$/);
    expect(within(earnings).getByText("TokHive 账号合计")).toBeInTheDocument();
    const trend = screen.getByRole("region", { name: "收益趋势" });
    expect(within(trend).getByText("收益来源 · 按订阅类型 · 近 7 天")).toBeInTheDocument();
    for (const [name, amount] of [["OpenAI Pro", "35.00 USDT"], ["Claude Max", "15.00 USDT"], ["Claude API", "2.50 USDT"]]) {
      expect(within(trend).getByText(name).parentElement).toHaveTextContent(amount);
    }
    expect(within(trend).getByRole("img", { name: /收益趋势柱状图，近 7 天合计 52\.51 USDT/ })).toBeInTheDocument();
    // Only the highest and the latest bar carry their amount.
    expect(within(trend).getByText("30.31")).toBeInTheDocument();
    expect(within(trend).getByText("0.96")).toBeInTheDocument();
    expect(within(trend).queryByText("8.10")).toBeNull();

    const tokens = screen.getByRole("region", { name: "Token 共享趋势" });
    expect(within(tokens).getByText("10.2M")).toHaveAttribute("title", "10,150,000");
    expect(within(tokens).getByText("800K")).toBeInTheDocument();
    expect(within(tokens).getByText("9M")).toBeInTheDocument();
    // 9M read of 9.85M input.
    expect(within(tokens).getByText("91.4%")).toBeInTheDocument();
    expect(screen.getByText(`更新于 ${clock("2026-11-30T06:32:00Z")}`)).toBeInTheDocument();
    // The ranges the page opens with, in this computer's time zone.
    const zone = encodeURIComponent(Intl.DateTimeFormat().resolvedOptions().timeZone);
    expect(statsCalls(shell, "earnings")).toEqual([`/v1/stats/earnings?range=7d&tz=${zone}`]);
    expect(statsCalls(shell, "tokens")).toEqual([`/v1/stats/tokens?range=24h&tz=${zone}`]);
  });

  it("switches each chart's range on its own", async () => {
    const shell = show(snapshot());
    const trend = await screen.findByRole("region", { name: "收益趋势" });
    await userEvent.click(within(trend).getByRole("radio", { name: "近 30 天" }));
    await waitFor(() => expect(statsCalls(shell, "earnings").at(-1)).toMatch(/range=30d/));
    expect(await within(trend).findByText("收益来源 · 按订阅类型 · 近 30 天")).toBeInTheDocument();
    await userEvent.click(within(trend).getByRole("radio", { name: "今日" }));
    await waitFor(() => expect(statsCalls(shell, "earnings").at(-1)).toMatch(/range=today/));
    const tokens = screen.getByRole("region", { name: "Token 共享趋势" });
    await userEvent.click(within(tokens).getByRole("radio", { name: "7 天" }));
    await waitFor(() => expect(statsCalls(shell, "tokens").at(-1)).toMatch(/range=7d/));
    expect(statsCalls(shell, "tokens")).toHaveLength(2);
  });

  it("hides a token line from the legend, but never the last one", async () => {
    show(snapshot());
    const tokens = await screen.findByRole("region", { name: "Token 共享趋势" });
    const read = await within(tokens).findByRole("button", { name: "缓存读取" });
    await userEvent.click(read);
    expect(read).toHaveAttribute("aria-pressed", "false");
    for (const name of ["输入", "输出", "缓存写入"]) await userEvent.click(within(tokens).getByRole("button", { name }));
    expect(within(tokens).getAllByRole("button", { pressed: true })).toHaveLength(1);
  });

  it("keeps the last figures when Bee cannot update them, and says so", async () => {
    const shell = fakeShell(snapshot());
    shell.answer((_method, path) => {
      if (path.startsWith("/v1/stats/earnings")) return { ...earningsAnswer(), stale: true, fetched_at: "2026-11-30T06:05:00Z", problem: { code: "BEE-HIVE-UNREACHABLE", message: "" } };
      return undefined;
    });
    render(<App shell={shell} />);
    expect(await screen.findByText(`暂时无法更新 · 显示 ${clock("2026-11-30T06:05:00Z")} 的数据`)).toBeInTheDocument();
    expect(screen.getByTestId("earnings-total")).toHaveTextContent(/^78\.25\s*USDT$/);
  });

  it("never shows zeros it does not have", async () => {
    const shell = fakeShell(snapshot());
    shell.answer((_method, path) => (path.startsWith("/v1/stats/") ? refuse(502, "BEE-HIVE-UNREACHABLE") : undefined));
    render(<App shell={shell} />);
    const trend = await screen.findByRole("region", { name: "收益趋势" });
    expect(await within(trend).findByText("还没有拿到数据")).toBeInTheDocument();
    expect(within(trend).getByText("无法连接 TokHive")).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "收益" })).not.toHaveTextContent(/0\.00/);
    expect(within(screen.getByRole("region", { name: "Token 共享趋势" })).getByText("还没有拿到数据")).toBeInTheDocument();
  });

  it("links to the web when the Hive is too old to give figures", async () => {
    const shell = fakeShell(snapshot());
    shell.answer((_method, path) => (path.startsWith("/v1/stats/") ? refuse(404, "BEE-STATS-UNSUPPORTED") : undefined));
    render(<App shell={shell} />);
    // Earnings and tokens each show only the way to the web.
    const links = await screen.findAllByRole("button", { name: "在网页查看收益 ↗" });
    expect(links).toHaveLength(2);
    expect(screen.queryByRole("region", { name: "收益趋势" })).toBeNull();
    await userEvent.click(links[0]);
    expect(shell.openUrl).toHaveBeenCalledWith("https://console.tokhive.ai/earnings");
  });

  it("asks again on ⌘R and from the refresh button", async () => {
    const shell = show(snapshot());
    await screen.findByTestId("earnings-total");
    act(() => shell.menu("refresh"));
    await waitFor(() => expect(statsCalls(shell, "earnings")).toHaveLength(2));
    await userEvent.click(screen.getByRole("button", { name: "刷新" }));
    await waitFor(() => expect(statsCalls(shell, "tokens")).toHaveLength(3));
  });

  it("turns the refresh icon while asking, finishing the turn it is on", async () => {
    const shell = show(snapshot());
    await screen.findByTestId("earnings-total");
    const button = screen.getByRole("button", { name: "刷新" });
    const icon = button.firstElementChild!;
    // The first answer is in: the turn under way ends and the icon stops.
    await waitFor(() => {
      fireEvent.animationIteration(icon);
      expect(button).toHaveAttribute("aria-busy", "false");
    });

    let release!: () => void;
    const held = new Promise<void>((resolve) => (release = resolve));
    const request = vi.mocked(shell.request);
    const answer = request.getMockImplementation()!;
    request.mockImplementation(async (method, path, body) => {
      if (path.startsWith("/v1/stats/")) await held;
      return answer(method, path, body);
    });
    await userEvent.click(button);
    // Figures already shown stay, and the icon turns until Bee answers.
    expect(button).toHaveAttribute("aria-busy", "true");
    expect(screen.getByTestId("earnings-total")).toHaveTextContent(/78\.25/);
    fireEvent.animationIteration(icon);
    expect(button).toHaveAttribute("aria-busy", "true");
    await act(async () => release());
    expect(button).toHaveAttribute("aria-busy", "true");
    fireEvent.animationIteration(icon);
    expect(button).toHaveAttribute("aria-busy", "false");
  });

  it("names the TokHive server unless it is the production one", async () => {
    show(snapshot({ overview: overview({ hive: "https://dev.tokhive.ai" }) }));
    await screen.findByRole("heading", { name: "仪表盘" });
    expect(await within(screen.getByRole("main")).findByText("dev.tokhive.ai")).toBeInTheDocument();
  });

  it("shows hours for today, with an empty bucket as an empty bar", async () => {
    const shell = fakeShell(snapshot());
    shell.answer((_method, path) => (path.includes("range=today") ? earningsAnswer("today", {}, [0, 0.004]) : undefined));
    render(<App shell={shell} />);
    const trend = await screen.findByRole("region", { name: "收益趋势" });
    await userEvent.click(within(trend).getByRole("radio", { name: "今日" }));
    expect(await within(trend).findByText("00:00")).toBeInTheDocument();
    // Less than a cent shows as such, not as zero.
    expect(within(trend).getByRole("img", { name: /今日合计 < 0\.01 USDT/ })).toBeInTheDocument();
  });
});

describe("the sidebar", () => {
  it("lists the pages, marks the current one and counts sharing accounts", async () => {
    show(snapshot());
    const nav = await screen.findByRole("navigation", { name: "页面" });
    expect(within(nav).getByRole("button", { name: "仪表盘" })).toHaveAttribute("aria-current", "page");
    expect(within(nav).getByRole("button", { name: "共享账号" })).toHaveAccessibleDescription("2/2 个在共享");
    await userEvent.click(within(nav).getByRole("button", { name: "日志" }));
    expect(within(nav).getByRole("button", { name: "日志" })).toHaveAttribute("aria-current", "page");
    expect(await screen.findByRole("heading", { name: "日志" })).toBeInTheDocument();
  });

  it("marks an account that needs the person", async () => {
    show(snapshot({ platforms: { claude: platform("action", "claude_authorization_rejected"), openai: platform("sharing") } }));
    const nav = await screen.findByRole("navigation", { name: "页面" });
    expect(within(nav).getByRole("button", { name: "共享账号" })).toHaveAccessibleDescription("有账号需要处理");
  });

  it("collapses to icons and remembers it", async () => {
    const shell = show(snapshot());
    const collapse = await screen.findByRole("button", { name: "收起侧边栏" });
    await userEvent.hover(collapse);
    expect(await screen.findByRole("tooltip")).toHaveTextContent("收起侧边栏");
    await userEvent.click(collapse);
    expect(shell.setSettings).toHaveBeenCalledWith({ sidebar_collapsed: true });
    expect(await screen.findByRole("button", { name: "展开侧边栏" })).toBeInTheDocument();
    // The pages keep their names for a screen reader.
    expect(screen.getByRole("button", { name: "设置" })).toBeInTheDocument();
  });

  it("follows the app menu's page items", async () => {
    const shell = show(snapshot());
    await screen.findByRole("heading", { name: "仪表盘" });
    act(() => shell.menu("settings"));
    expect(await screen.findByRole("heading", { name: "设置" })).toBeInTheDocument();
    act(() => shell.menu("accounts"));
    expect(await screen.findByRole("heading", { name: "共享账号" })).toBeInTheDocument();
    // The tray's "Add account…".
    act(() => shell.menu("add"));
    expect(await screen.findByRole("heading", { name: "添加账号" })).toBeInTheDocument();
  });
});

describe("appearance and keeping awake", () => {
  it("applies the colour mode at once and keeps it for the next start", async () => {
    const shell = show(snapshot());
    await userEvent.click(await screen.findByRole("button", { name: "设置" }));
    await userEvent.click(screen.getByRole("radio", { name: "深色" }));
    expect(shell.setSettings).toHaveBeenCalledWith({ theme: "dark" });
    await waitFor(() => expect(document.documentElement.dataset.theme).toBe("dark"));
    expect(localStorage.getItem("bee-theme")).toBe("dark");
    await userEvent.click(screen.getByRole("radio", { name: "跟随系统" }));
    await waitFor(() => expect(document.documentElement.dataset.theme).toBeUndefined());
  });

  it("turns keeping the computer awake on, and says what it does", async () => {
    const shell = show(snapshot());
    await userEvent.click(await screen.findByRole("button", { name: "设置" }));
    expect(screen.getByText(/合上笔记本盖子仍会休眠/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("switch", { name: "防止电脑休眠" }));
    expect(shell.setSettings).toHaveBeenCalledWith({ prevent_sleep: true });
  });

  it("shows a shortcuts group and sidebar hints on macOS only", async () => {
    // Non-macOS (default jsdom UA): shortcuts section is omitted.
    const { unmount } = render(<App shell={fakeShell(snapshot())} />);
    await userEvent.click(await screen.findByRole("button", { name: "设置" }));
    expect(screen.queryByRole("region", { name: "快捷键" })).toBeNull();
    unmount();

    vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)");
    show(snapshot());
    const nav = await screen.findByRole("navigation", { name: "页面" });
    expect(within(nav).getByRole("button", { name: "仪表盘" })).toHaveAttribute("title", "仪表盘 ⌘1");
    expect(within(nav).getByRole("button", { name: "设置" })).toHaveAttribute("title", "设置 ⌘4");
    await userEvent.click(within(nav).getByRole("button", { name: "设置" }));
    const group = screen.getByRole("region", { name: "快捷键" });
    expect(within(screen.getByRole("region", { name: "通用" })).queryByText("⌘R")).toBeNull();
    expect(within(group).getByText("⌘1–⌘4")).toBeInTheDocument();
    expect(within(group).getByText("刷新数据")).toBeInTheDocument();
    expect(within(group).getByText("⌘R")).toBeInTheDocument();
    expect(within(group).getByText("⌘Q")).toBeInTheDocument();
  });
});

describe("the log page", () => {
  const lines = [
    'time=2026-11-27T14:20:03.000+08:00 level=INFO msg="connected to hive" service=bee hive=https://console.tokhive.ai',
    'time=2026-11-27T14:24:30.000+08:00 level=WARN msg="quota window near limit" service=bee platform=claude used_percent=91',
    'time=2026-11-27T14:27:10.000+08:00 level=ERROR msg="token refresh failed" service=bee platform=claude status=400',
    "a line that is not structured",
  ];

  it("reads Bee's structured lines", () => {
    expect(parseLine(lines[1])).toMatchObject({ level: "WARN", message: "quota window near limit", rest: "platform=claude used_percent=91" });
    expect(parseLine(lines[3])).toMatchObject({ level: "", message: "a line that is not structured" });
  });

  it("shows the log, filters by level and searches", async () => {
    const shell = fakeShell(snapshot());
    shell.log = { ...shell.log, lines };
    render(<App shell={shell} />);
    await userEvent.click(await screen.findByRole("button", { name: "日志" }));
    const log = await screen.findByRole("log", { name: "日志" });
    expect(await within(log).findByText("connected to hive")).toBeInTheDocument();
    expect(screen.getByText("4 行")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("radio", { name: "WARN" }));
    expect(within(log).queryByText("connected to hive")).not.toBeInTheDocument();
    expect(within(log).getByText("token refresh failed")).toBeInTheDocument();
    expect(screen.getByText("2 行")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("radio", { name: "全部" }));
    await userEvent.type(screen.getByRole("searchbox", { name: "搜索日志" }), "refresh");
    expect(screen.getByText("1 行")).toBeInTheDocument();
    expect(within(log).getByText("refresh", { selector: "mark" })).toBeInTheDocument();
    await userEvent.clear(screen.getByRole("searchbox", { name: "搜索日志" }));
    await userEvent.type(screen.getByRole("searchbox", { name: "搜索日志" }), "nothing like this");
    expect(within(log).getByText("没有符合条件的日志。")).toBeInTheDocument();
  });

  it("says where the log is when Bee runs from the command line", async () => {
    const shell = fakeShell(snapshot({ service: "external", overview: overview({ mode: "cli", accounts: undefined, sources: [{ name: "claude", platform: "claude" }] }) }));
    shell.log = { ...shell.log, own: false };
    render(<App shell={shell} />);
    await userEvent.click(await screen.findByRole("button", { name: "日志" }));
    expect(await screen.findByText(/日志在它自己的输出里/)).toBeInTheDocument();
  });

  it("opens the folder and exports a report from the page", async () => {
    const shell = show(snapshot({ overview: overview({ accounts: [claude, codex] }) }));
    await userEvent.click(await screen.findByRole("button", { name: "日志" }));
    await userEvent.click(await screen.findByRole("button", { name: "打开日志文件夹" }));
    expect(shell.openLogs).toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "导出诊断报告" }));
    expect(shell.exportDiagnostics).toHaveBeenCalled();
  });
});
