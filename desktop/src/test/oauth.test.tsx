import { render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { App } from "../app/App";
import { claude, codex, fakeShell, type FakeShell, overview, platform, refuse, snapshot } from "./fakeShell";
import type { Account, Authorization, Snapshot } from "../lib/bee";

// Bee asks how the sign-in goes every 1.5 seconds.
const POLLED = { timeout: 4000 };

async function show(first: Snapshot, answer?: Parameters<FakeShell["answer"]>[0]) {
  const shell = fakeShell(first);
  if (answer) shell.answer(answer);
  render(<App shell={shell} />);
  await userEvent.click(await screen.findByRole("button", { name: "共享账号" }));
  return shell;
}

const pending = (platform: "openai" | "claude", change: Partial<Authorization> = {}): Authorization => ({
  id: "auth_1",
  platform,
  status: "pending",
  url: platform === "openai" ? "https://auth.openai.com/oauth/authorize?x" : "https://claude.com/cai/oauth/authorize?x",
  code_url: platform === "claude" ? "https://claude.com/cai/oauth/authorize?manual" : undefined,
  expires_at: new Date(Date.now() + 600e3).toISOString(),
  manual: false,
  ...change,
});

const notHere = { available: false, problem: { code: "BEE-CLAUDE-SOURCE", message: "" } };

describe("adding an OpenAI or Claude account in the browser", () => {
  it("Claude: the browser is chosen when Claude Code is not signed in here, and a pasted code finishes it", async () => {
    const shell = await show(snapshot({ overview: overview({ accounts: [codex] }), platforms: { openai: platform("sharing") } }), (method, path, body) => {
      if (path === "/v1/platforms/claude/login") return { platform: "claude", ...notHere };
      if (method === "POST" && path === "/v1/platforms/claude/authorize") return pending("claude");
      if (method === "GET" && path.endsWith("/auth_1")) return pending("claude");
      if (method === "POST" && path.endsWith("/auth_1/code")) {
        if (!String((body as { code: string }).code).includes("#")) refuse(422, "BEE-OAUTH-LOGIN");
        return pending("claude", { status: "completed", account_id: "acc_new", email: "m.chen@gmail.com", plan: "max" });
      }
    });
    await userEvent.click(screen.getByRole("button", { name: "+ 添加账号" }));
    await userEvent.click(screen.getByRole("button", { name: /Claude/ }));
    expect(await screen.findByRole("heading", { name: "添加 Claude 账号" })).toBeInTheDocument();
    await screen.findByText(/没有检测到 Claude Code 的登录/);
    expect(screen.getByRole("radio", { name: "浏览器授权" })).toHaveAttribute("aria-checked", "true");
    expect(screen.getByText("推荐")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "在浏览器中授权" }));
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/platforms/claude/authorize", body: {} });
    expect(await screen.findByText("请在浏览器中完成登录和授权")).toBeInTheDocument();
    expect(shell.openUrl).toHaveBeenCalledWith("https://claude.com/cai/oauth/authorize?x");

    // The browser did not come back: Anthropic's page gives a code instead.
    await userEvent.click(screen.getByText("浏览器没有跳回来？"));
    expect(screen.getByText(/改用授权码/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "打开授权码页面" }));
    expect(shell.openUrl).toHaveBeenLastCalledWith("https://claude.com/cai/oauth/authorize?manual");
    const field = screen.getByRole("textbox", { name: "粘贴回调地址或授权码" });
    await userEvent.type(field, "not-a-code");
    await userEvent.click(screen.getByRole("button", { name: "提交" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("浏览器里的授权没有完成");
    await userEvent.clear(field);
    await userEvent.type(field, "abc123#state");
    await userEvent.click(screen.getByRole("button", { name: "提交" }));
    expect(await screen.findByRole("heading", { name: "Claude 账号已添加" })).toBeInTheDocument();
    expect(screen.getByText(/m\.chen@gmail\.com · Max/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "完成" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("OpenAI: when its one port is taken, the address the browser stops on is pasted", async () => {
    await show(snapshot({ overview: overview({ accounts: [claude] }), platforms: { claude: platform("sharing") } }), (method, path) => {
      if (path === "/v1/platforms/openai/login") return { platform: "openai", available: false, problem: { code: "BEE-SETUP-CODEX-NOT-FOUND", message: "" } };
      if (method === "POST" && path === "/v1/platforms/openai/authorize") return pending("openai", { manual: true });
      if (method === "GET" && path.endsWith("/auth_1")) return pending("openai", { manual: true });
    });
    await userEvent.click(screen.getByRole("button", { name: "+ 添加账号" }));
    await userEvent.click(screen.getByRole("button", { name: /^OpenAI/ }));
    await userEvent.click(await screen.findByRole("button", { name: "在浏览器中授权" }));
    expect(await screen.findByText(/1455 端口正被占用/)).toBeInTheDocument();
    expect(screen.getByRole("textbox", { name: "粘贴回调地址或授权码" })).toHaveFocus();
  });

  it("a sign-in that cannot be shared says why, and can be tried again", async () => {
    let starts = 0;
    const shell = await show(snapshot({ overview: overview({ accounts: [claude] }), platforms: { claude: platform("sharing") } }), (method, path) => {
      if (path === "/v1/platforms/openai/login") return { platform: "openai", available: false };
      if (method === "POST" && path === "/v1/platforms/openai/authorize") return pending("openai", { id: `auth_${++starts}` });
      if (method === "GET" && path.endsWith("/auth_1")) return pending("openai", { status: "failed", problem: { code: "BEE-OAUTH-ACCOUNT", message: "" } });
      if (method === "GET") return pending("openai", { id: "auth_2" });
    });
    await userEvent.click(screen.getByRole("button", { name: "+ 添加账号" }));
    await userEvent.click(screen.getByRole("button", { name: /^OpenAI/ }));
    await userEvent.click(await screen.findByRole("button", { name: "在浏览器中授权" }));
    const alert = await screen.findByRole("alert", {}, POLLED);
    expect(alert).toHaveTextContent("授权的账号没有可共享的订阅");
    // A new account has nobody to replace.
    expect(screen.queryByRole("button", { name: "替换为新账号" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "重新授权" }));
    await waitFor(() => expect(shell.calls.filter((c) => c.method === "POST")).toHaveLength(2));
  });
});

describe("signing an OpenAI or Claude account in again", () => {
  const oauthCodex: Account = { ...codex, source: "oauth" };

  it("an account Bee signed in to in the browser is signed in again there, keeping it", async () => {
    let polls = 0;
    const shell = await show(
      snapshot({ overview: overview({ accounts: [claude, oauthCodex] }), platforms: { claude: platform("sharing"), openai: platform("action", "codex_authorization_rejected") } }),
      (method, path) => {
        if (method === "POST" && path === "/v1/platforms/openai/authorize") return pending("openai", { account_id: "acc_codex" });
        if (method === "GET" && path.endsWith("/auth_1")) {
          polls++;
          return polls < 2 ? pending("openai") : pending("openai", { status: "completed", account_id: "acc_codex", email: "c.wu@outlook.com", plan: "plus" });
        }
      },
    );
    const row = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(row).getByText("浏览器授权")).toBeInTheDocument();
    // Not the official client's way: the app does it.
    expect(within(row).getByText(/点“重新授权”，在浏览器里重新登录同一个 OpenAI 账号/)).toBeInTheDocument();
    expect(within(row).queryByText(/codex login/)).not.toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: "重新导入凭证文件" })).not.toBeInTheDocument();
    await userEvent.click(within(row).getAllByRole("button", { name: "重新授权" })[0]);
    expect(await screen.findByRole("heading", { name: "重新授权 OpenAI 账号" })).toBeInTheDocument();
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/platforms/openai/authorize", body: { account_id: "acc_codex" } });
    expect(await screen.findByRole("heading", { name: "已重新授权 OpenAI 账号" }, POLLED)).toBeInTheDocument();
  });

  it("an account read from the official client offers the browser instead", async () => {
    const shell = await show(
      snapshot({ platforms: { claude: platform("action", "claude_authorization_rejected"), openai: platform("sharing") } }),
      (method, path) => {
        if (method === "POST" && path === "/v1/platforms/claude/authorize") return pending("claude", { account_id: "acc_claude" });
        if (method === "GET" && path.endsWith("/auth_1")) return pending("claude", { status: "failed", problem: { code: "BEE-OAUTH-OTHER-ACCOUNT", message: "" } });
      },
    );
    const row = await screen.findByRole("article", { name: /Claude/ });
    // Signing in again in Claude Code still works; the browser frees the account from it.
    expect(within(row).getByRole("button", { name: "我已重新登录，重新检测" })).toBeInTheDocument();
    expect(within(row).getByText(/改用浏览器授权后，就不再依赖 Claude Code 的登录/)).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "改用浏览器授权" }));
    expect(await screen.findByRole("heading", { name: "重新授权 Claude 账号" })).toBeInTheDocument();
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/platforms/claude/authorize", body: { account_id: "acc_claude" } });
    // Another account: nothing changed, and it may replace the shared one.
    const alert = await screen.findByRole("alert", {}, POLLED);
    expect(alert).toHaveTextContent("浏览器里授权的账号和正在共享的不是同一个，什么都没有改。");
    expect(screen.getByRole("button", { name: "替换为新账号" })).toBeInTheDocument();
  });

  it("an imported account can be signed in again in the browser, or imported again", async () => {
    await show(snapshot({ platforms: { claude: platform("sharing"), openai: platform("action", "codex_authorization_rejected") } }));
    const row = await screen.findByRole("article", { name: /OpenAI/ });
    expect(within(row).getAllByRole("button", { name: "重新授权" }).length).toBeGreaterThan(0);
    expect(within(row).getByRole("button", { name: "重新导入凭证文件" })).toBeInTheDocument();
  });
});
