import { render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { App } from "../app/App";
import { claude, codex, fakeShell, type FakeShell, google, overview, platform, refuse, snapshot } from "./fakeShell";
import type { Authorization, Snapshot } from "../lib/bee";

// Bee asks how the sign-in goes every 1.5 seconds.
const POLLED = { timeout: 4000 };

async function show(first: Snapshot, answer?: Parameters<FakeShell["answer"]>[0]) {
  const shell = fakeShell(first);
  if (answer) shell.answer(answer);
  render(<App shell={shell} />);
  await userEvent.click(await screen.findByRole("button", { name: "共享账号" }));
  return shell;
}

const pending = (change: Partial<Authorization> = {}): Authorization => ({
  id: "auth_1",
  platform: "google",
  status: "pending",
  url: "https://accounts.google.com/o/oauth2/v2/auth?client_id=x",
  expires_at: new Date(Date.now() + 600e3).toISOString(),
  manual: false,
  ...change,
});

const gemini = (used: number) => ({ seconds: 18000, used_percent: used, reset_at: new Date(Date.now() + 3600e3).toISOString() });
const claudeGroup = (used: number) => ({ scope: "claude", seconds: 18000, used_percent: used, reset_at: new Date(Date.now() + 1800e3).toISOString() });

describe("a Google account", () => {
  it("is a browser sign-in whose quota comes in a Gemini and a Claude group", async () => {
    await show(
      snapshot({
        overview: overview({ accounts: [claude, codex, google] }),
        platforms: { claude: platform("ready"), openai: platform("ready"), google: platform("ready", undefined, { windows: [gemini(28), claudeGroup(71)] }) },
      }),
    );
    const row = await screen.findByRole("article", { name: /Google/ });
    expect(within(row).getByText("浏览器授权")).toBeInTheDocument();
    expect(within(row).getByText("5 小时 · Claude · 已用 71%")).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
    expect(within(row).getByText("Gemini")).toBeInTheDocument();
    expect(within(row).getByText("5 小时 · 已用 28%")).toBeInTheDocument();
    expect(within(row).getByText(/共享量可能偏低，这是正常的/)).toBeInTheDocument();
    // Every provider has its account, so there is nothing left to add.
    expect(screen.getByRole("button", { name: "+ 添加账号" })).toBeDisabled();
    expect(screen.getByText(/每个厂商只能添加一个账号/)).toBeInTheDocument();
  });

  it("a sign-in to renew is renewed in the browser, keeping the account", async () => {
    let polls = 0;
    const shell = await show(
      snapshot({
        overview: overview({ accounts: [claude, google] }),
        platforms: { claude: platform("ready"), google: platform("rejected", "antigravity_authorization_rejected") },
      }),
      (method, path) => {
        if (method === "POST" && path === "/v1/platforms/google/authorize") return pending({ account_id: "acc_google" });
        if (method === "GET" && path === "/v1/platforms/google/authorize/auth_1") {
          polls++;
          return polls < 2 ? pending() : pending({ status: "completed", account_id: "acc_google", email: "g.zhao@gmail.com", plan: "pro" });
        }
      },
    );
    const row = await screen.findByRole("article", { name: /Google/ });
    // The fix is a button here, not a command in a terminal.
    expect(within(row).getByText(/点“重新授权”，在浏览器里重新登录同一个 Google 账号/)).toBeInTheDocument();
    expect(within(row).queryByText(/bee antigravity-login/)).not.toBeInTheDocument();
    await userEvent.click(within(row).getAllByRole("button", { name: "重新授权" })[0]);
    // Choosing it starts the sign-in at once.
    expect(await screen.findByRole("heading", { name: "重新授权 Google 账号" })).toBeInTheDocument();
    expect(await screen.findByText("请在浏览器中完成登录和授权")).toBeInTheDocument();
    expect(screen.getByText(/请登录同一个账号（g\.zhao@gmail\.com）/)).toBeInTheDocument();
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/platforms/google/authorize", body: { account_id: "acc_google" } });
    expect(shell.openUrl).toHaveBeenCalledWith("https://accounts.google.com/o/oauth2/v2/auth?client_id=x");
    expect(await screen.findByRole("heading", { name: "已重新授权 Google 账号" }, POLLED)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "完成" }));
    expect(await screen.findByRole("heading", { name: "共享账号" })).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("signing in to another account says so, and can replace the shared one", async () => {
    let starts = 0;
    const shell = await show(
      snapshot({
        overview: overview({ accounts: [google] }),
        platforms: { google: platform("rejected", "antigravity_authorization_rejected") },
      }),
      (method, path) => {
        if (method === "POST" && path === "/v1/platforms/google/authorize") return pending({ id: `auth_${++starts}` });
        if (method === "GET" && path.endsWith("/auth_1")) return pending({ status: "failed", problem: { code: "BEE-ANTIGRAVITY-OTHER-ACCOUNT", message: "" } });
        if (method === "GET" && path.endsWith("/auth_2")) return pending({ id: "auth_2" });
        if (method === "DELETE") return {};
      },
    );
    const row = await screen.findByRole("article", { name: /Google/ });
    await userEvent.click(within(row).getAllByRole("button", { name: "重新授权" })[0]);
    const alert = await screen.findByRole("alert", {}, POLLED);
    expect(alert).toHaveTextContent("授权没有完成");
    expect(alert).toHaveTextContent("浏览器登录的 Google 账号和正在共享的不是同一个，什么都没有改。");
    expect(screen.getByRole("button", { name: "重新授权" })).toBeInTheDocument();
    expect(screen.getByText(/替换会先删除正在共享的账号/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "替换为新账号" }));
    expect(await screen.findByRole("heading", { name: "在浏览器中授权 Google" })).toBeInTheDocument();
    await waitFor(() =>
      expect(shell.calls.filter((c) => c.method !== "GET").map((c) => `${c.method} ${c.path} ${JSON.stringify(c.body ?? null)}`)).toEqual([
        'POST /v1/platforms/google/authorize {"account_id":"acc_google"}',
        "DELETE /v1/accounts/acc_google null",
        "POST /v1/platforms/google/authorize {}",
      ]),
    );
  });
});

describe("adding a Google account", () => {
  async function chooseGoogle() {
    await userEvent.click(screen.getByRole("button", { name: "+ 添加账号" }));
    await userEvent.click(await screen.findByRole("button", { name: /^Google/ }));
    expect(await screen.findByRole("heading", { name: "添加 Google 账号" })).toBeInTheDocument();
    // The browser is the only way, and there is no file to import.
    expect(screen.getAllByRole("radio").map((r) => r.getAttribute("aria-label"))).toEqual(["浏览器授权"]);
    expect(screen.getByText(/不需要安装 Antigravity/)).toBeInTheDocument();
    expect(screen.queryByText("其他方式：从文件导入")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "在浏览器中授权" }));
  }

  it("is signed in to in the browser; a paste brings the browser's address back", async () => {
    const shell = await show(snapshot(), (method, path, body) => {
      if (method === "POST" && path === "/v1/platforms/google/authorize") return pending({ manual: true });
      if (method === "GET" && path.endsWith("/auth_1")) return pending({ manual: true });
      if (method === "POST" && path.endsWith("/auth_1/code")) {
        if (!String((body as { code: string }).code).includes("code=")) refuse(422, "BEE-ANTIGRAVITY-LOGIN");
        return pending({ status: "completed", account_id: "acc_new", email: "h.lin@gmail.com", plan: "ultra" });
      }
    });
    await chooseGoogle();
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/platforms/google/authorize", body: {} });
    // Nothing listens for the browser, so the paste box is open and says why.
    expect(await screen.findByText("在浏览器里完成登录，然后把地址粘贴回来")).toBeInTheDocument();
    expect(screen.getByText(/浏览器不会自动跳回 Bee/)).toBeInTheDocument();
    const field = screen.getByRole("textbox", { name: "粘贴回调地址或授权码" });
    await userEvent.type(field, "it did not load");
    await userEvent.click(screen.getByRole("button", { name: "提交" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("浏览器里的 Google 登录没有完成");
    await userEvent.clear(field);
    await userEvent.type(field, "http://localhost:51121/oauth-callback?state=s&code=c");
    await userEvent.click(screen.getByRole("button", { name: "提交" }));
    expect(await screen.findByRole("heading", { name: "Google 账号已添加" })).toBeInTheDocument();
    expect(screen.getByText(/h\.lin@gmail\.com · Ultra/)).toBeInTheDocument();
  });

  it("cancelling ends the sign-in, so Bee stops listening", async () => {
    const shell = await show(snapshot(), (method, path) => {
      if (method === "POST") return pending();
      if (method === "GET" && path.endsWith("/auth_1")) return pending();
      if (method === "DELETE") return pending({ status: "cancelled" });
    });
    await chooseGoogle();
    await userEvent.click(await screen.findByRole("button", { name: "取消" }));
    await waitFor(() => expect(shell.calls).toContainEqual({ method: "DELETE", path: "/v1/platforms/google/authorize/auth_1", body: undefined }));
    expect(screen.getByRole("button", { name: "在浏览器中授权" })).toBeInTheDocument();
  });

  it("closing the dialog while the browser is awaited ends the sign-in too", async () => {
    const shell = await show(snapshot(), (method, path) => {
      if (method === "POST") return pending();
      if (method === "GET" && path.endsWith("/auth_1")) return pending();
      if (method === "DELETE") return pending({ status: "cancelled" });
    });
    await chooseGoogle();
    await screen.findByText("请在浏览器中完成登录和授权");
    await userEvent.click(screen.getByRole("button", { name: "关闭" }));
    await waitFor(() => expect(shell.calls).toContainEqual({ method: "DELETE", path: "/v1/platforms/google/authorize/auth_1", body: undefined }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("an expired sign-in asks to start again", async () => {
    await show(snapshot(), (method, path) => {
      if (method === "POST") return pending();
      if (method === "GET" && path.endsWith("/auth_1")) return pending({ status: "expired" });
    });
    await chooseGoogle();
    expect(await screen.findByRole("alert", {}, POLLED)).toHaveTextContent("10 分钟内没有完成授权，请重新开始。");
    expect(screen.getByRole("button", { name: "重新授权" })).toBeInTheDocument();
  });

  it("Google asks to verify: the link opens, and the status is Unverified", async () => {
    const verified = platform("ready");
    verified.status = { id: "unverified", label: "Unverified", severity: "error", summary: "", url: "https://accounts.google.com/verify" };
    verified.supply.notice = { reason: "validation_required", url: "https://accounts.google.com/verify", at: new Date().toISOString() };
    const shell = await show(snapshot({ overview: overview({ accounts: [claude, google] }), platforms: { claude: platform("ready"), google: verified } }));
    const row = await screen.findByRole("article", { name: /Google/ });
    expect(within(row).getByText("需要验证")).toBeInTheDocument();
    expect(within(row).getByText("Google 要求先验证这个账号，验证后才能继续接单。")).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "打开验证链接" }));
    expect(shell.openUrl).toHaveBeenCalledWith("https://accounts.google.com/verify");
    await userEvent.click(within(row).getByRole("button", { name: "查看状态说明" }));
    expect(shell.openUrl).toHaveBeenCalledWith("https://docs.tokhive.ai/provider/account-status#unverified");
  });

  it("Google's notice still shows behind another status", async () => {
    const throttled = platform("throttled", "rate_limited");
    throttled.supply.notice = { reason: "terms_of_service", at: new Date().toISOString() };
    await show(snapshot({ overview: overview({ accounts: [claude, google] }), platforms: { claude: platform("ready"), google: throttled } }));
    const row = await screen.findByRole("article", { name: /Google/ });
    await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
    expect(within(row).getByText("被限流")).toBeInTheDocument();
    expect(within(row).getByText("Google 还暂停了这个账号的 Antigravity。")).toBeInTheDocument();
  });
});
