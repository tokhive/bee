import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { App } from "../app/App";
import type { ApiKey, ExtraUsage, OfficialSupply, Snapshot } from "../lib/bee";
import { fakeShell, overview, refuse, snapshot } from "./fakeShell";

const print = (seed: string) => seed.padEnd(64, "0");

function supply(change: Partial<OfficialSupply> = {}): OfficialSupply {
  return { platform: "openai_api", key_fingerprint: print("a1b2c3d4"), ready: true, reasons: [], models: ["gpt-6", "gpt-6-mini"], unsold_models: ["gpt-image-2"], denied_models: [], max_concurrent: 4, ...change };
}

const company: ApiKey = {
  id: "acc_key1",
  kind: "openai_api",
  name: "公司账户",
  last4: "x7Qa",
  key_fingerprint: print("a1b2c3d4"),
  managed: "desktop",
  added_at: "2026-12-09T08:00:00Z",
  models: ["gpt-6", "gpt-6-mini", "gpt-image-2"],
  supply: supply(),
};

const hand: ApiKey = {
  id: "egress_1",
  kind: "openai_api",
  last4: "Q0zd",
  key_fingerprint: print("e5f6"),
  managed: "egress",
  models: ["gpt-6"],
  supply: supply({ key_fingerprint: print("e5f6") }),
};

const coding: ApiKey = {
  id: "acc_key2",
  kind: "zhipu_coding",
  last4: "mT3e",
  key_fingerprint: print("c0d1"),
  managed: "desktop",
  models: ["glm-5.4"],
  supply: supply({ platform: "zhipu_coding", key_fingerprint: print("c0d1"), ready: false, reasons: ["rate_limited"], models: ["glm-5.4"], unsold_models: [], blocked_until: new Date(Date.now() + 2 * 3600e3).toISOString() }),
};

type Handler = (method: string, path: string, body: unknown) => unknown;

/** The app on the shared accounts page with keys listed by GET /v1/api-keys. */
async function show(keys: ApiKey[] | "unsupported", handler: Handler = () => undefined, first: Snapshot = snapshot({ overview: overview({ accounts: [] }), platforms: {} })) {
  const shell = fakeShell(first);
  let listed = keys;
  shell.answer((method, path, body) => {
    if (method === "GET" && path === "/v1/api-keys") {
      if (listed === "unsupported") refuse(404, "not_found");
      return { keys: listed };
    }
    const answered = handler(method, path, body);
    if (method === "POST" && path === "/v1/api-keys" && answered && listed !== "unsupported") listed = [...listed, answered as ApiKey];
    return answered;
  });
  render(<App shell={shell} />);
  await userEvent.click(await screen.findByRole("button", { name: "共享账号" }));
  return shell;
}

async function openAdd() {
  await userEvent.click(await screen.findByRole("button", { name: /添加/ }));
  return screen.getByRole("dialog");
}

describe("API keys", () => {
  it("a key is listed with its plan, quota, status and models", async () => {
    await show([company, coding]);
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    expect(within(row).getByText("OpenAI API")).toBeInTheDocument();
    expect(within(row).getAllByText("按量").length).toBeGreaterThan(0);
    // The quota column says there is no window instead of repeating the plan.
    expect(within(row).getByText("无额度窗口")).toBeInTheDocument();
    expect(within(row).queryByText(/按量计费/)).not.toBeInTheDocument();
    expect(within(row).getByText("可接单")).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
    expect(within(row).getByText("gpt-6-mini")).toBeInTheDocument();
    expect(within(row).getByText("TokHive 不卖的模型（1）")).toBeInTheDocument();
    expect(within(row).getByText("a1b2c3d4")).toBeInTheDocument();

    const plan = screen.getByRole("article", { name: "智谱 GLM ·mT3e" });
    expect(within(plan).getByText("额度用完")).toBeInTheDocument();
    expect(within(plan).getByText(/^.+ 重置$/)).toBeInTheDocument();
  });

  it("a Zhipu key shows what Zhipu says it has left", async () => {
    const soon = new Date(Date.now() + 2 * 3600e3).toISOString();
    const windows = [
      { seconds: 18000, used_percent: 62, reset_at: soon },
      { seconds: 604800, used_percent: 30, reset_at: new Date(Date.now() + 4 * 86400e3).toISOString() },
    ];
    const ready = supply({ platform: "zhipu_coding", key_fingerprint: print("c0d1"), models: ["glm-5.4"], unsold_models: [] });
    const plan: ApiKey = { ...coding, supply: ready, usage: { observed_at: new Date().toISOString(), plan: "lite", windows } };
    const payg: ApiKey = { ...coding, id: "acc_key3", kind: "zhipu_api", last4: "Pa9g", key_fingerprint: print("9a96"), supply: { ...ready, platform: "zhipu_api", key_fingerprint: print("9a96") }, usage: { observed_at: new Date().toISOString(), balance: "14.68" } };
    const broke: ApiKey = { ...payg, id: "acc_key4", last4: "Br0k", key_fingerprint: print("b40c"), usage: { observed_at: new Date().toISOString(), balance: "0.00" } };
    await show([plan, payg, broke]);

    // The row shows the window closest to running out; opened, every window and the tier.
    const row = await screen.findByRole("article", { name: "智谱 GLM ·mT3e" });
    expect(within(row).getByText("5 小时 · 已用 62%")).toBeInTheDocument();
    expect(within(row).getByRole("progressbar", { name: "5 小时" })).toHaveAttribute("aria-valuenow", "62");
    await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
    const list = within(row).getByRole("list", { name: "额度" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(2);
    expect(within(list).getByText("每周 · 已用 30%")).toBeInTheDocument();
    expect(within(row).getByText(/Lite 套餐/)).toBeInTheDocument();

    // A pay-as-you-go key shows its account's balance, an empty one in warning.
    const paygRow = screen.getByRole("article", { name: "智谱 GLM ·Pa9g" });
    expect(within(paygRow).getByText("余额 ¥14.68")).toBeInTheDocument();
    expect(within(paygRow).queryByText("无额度窗口")).not.toBeInTheDocument();
    expect(within(screen.getByRole("article", { name: "智谱 GLM ·Br0k" })).getByText("余额 ¥0.00")).toHaveClass("text-warn");
  });

  it("Hive's word that a Coding Plan ran out wins, and an unread quota says so", async () => {
    const out: ApiKey = { ...coding, usage: { observed_at: new Date().toISOString(), plan: "lite", windows: [{ seconds: 18000, used_percent: 40 }] } };
    const unread: ApiKey = { ...coding, id: "acc_key5", last4: "Un7d", key_fingerprint: print("u47d"), supply: supply({ platform: "zhipu_coding", key_fingerprint: print("u47d"), models: ["glm-5.4"], unsold_models: [] }) };
    await show([out, unread]);
    const row = await screen.findByRole("article", { name: "智谱 GLM ·mT3e" });
    expect(within(row).getByText(/^.+ 重置$/)).toBeInTheDocument();
    expect(within(row).queryByText("5 小时 · 已用 40%")).not.toBeInTheDocument();
    expect(within(screen.getByRole("article", { name: "智谱 GLM ·Un7d" })).getByText("还没读到额度")).toBeInTheDocument();
  });

  it("choose models offers what any key of the kind reached, unselected", async () => {
    const more: ApiKey = { ...company, id: "acc_key9", name: "", last4: "Zz99", key_fingerprint: print("9999"), listed_models: ["gpt-6", "o5"] };
    await show([{ ...company, listed_models: ["gpt-6", "gpt-6-mini"] }, more]);
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
    await userEvent.click(within(row).getByRole("button", { name: "选择模型" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("checkbox", { name: "o5" })).not.toBeChecked();
    expect(within(dialog).getByRole("checkbox", { name: "gpt-6-mini" })).toBeChecked();
  });

  it("a key whose file Bee cannot read needs the person, whatever Hive last said", async () => {
    const lost: ApiKey = { ...company, id: "acc_key8", name: "", last4: "Lo57", key_fingerprint: print("8888"), problem: { code: "BEE-CONFIG-OPENAI-API-KEY", message: "the file does not exist" } };
    await show([company, lost]);
    const rows = await screen.findAllByRole("article");
    expect(rows[0]).toHaveAccessibleName("OpenAI API ·Lo57");
    expect(within(rows[0]).getByText("读不到 Key 文件")).toBeInTheDocument();
    expect(within(rows[0]).queryByText("可接单")).not.toBeInTheDocument();
    expect(within(rows[0]).getByText(/贴回同一把 Key/)).toBeInTheDocument();
    expect(within(rows[0]).getByRole("button", { name: "更换 Key" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "共享账号" })).toHaveAccessibleDescription("有账号需要处理");
  });

  it("adds an OpenAI API key: paste, check, then the row", async () => {
    const shell = await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") return { ...company, id: "acc_new", name: "", last4: "9fK2", supply: undefined };
    });
    expect(await screen.findByText(/或者 OpenAI、Claude、Google、智谱、Kimi、DeepSeek 的 API Key/)).toBeInTheDocument();
    const dialog = await openAdd();
    expect(within(dialog).getByText("订阅账号")).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: /^OpenAI API/ }));
    expect(screen.getByRole("heading", { name: "添加 OpenAI API Key" })).toBeInTheDocument();
    expect(screen.getByText("第 2 步，共 2 步 · 粘贴 Key")).toBeInTheDocument();
    const field = screen.getByLabelText("Key");
    expect(field).toHaveAttribute("type", "password");
    await userEvent.type(field, "sk-test-9fK2");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys", body: { kind: "openai_api", key: "sk-test-9fK2" } });
    expect(await screen.findByRole("article", { name: "OpenAI API ·9fK2" })).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("a key the provider refuses stays in the field with the reason", async () => {
    await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") refuse(422, "api_key_rejected");
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^OpenAI API/ }));
    await userEvent.type(screen.getByLabelText("Key"), "bad-key");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("厂商拒绝了这把 Key");
    expect(screen.getByLabelText("Key")).toHaveValue("bad-key");
  });

  it("a second OpenAI key keeps the selection and names the models it leaves out", async () => {
    await show([company], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") return { ...company, id: "acc_more", name: "", last4: "Zz99", supply: undefined, unselected_models: ["o5"] };
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^OpenAI API/ }));
    await userEvent.type(screen.getByLabelText("Key"), "sk-more-Zz99");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(await screen.findByText("已添加 OpenAI API ·Zz99，正在同步。它还能调用 1 个没选的模型，需要的话在“选择模型”里加上")).toBeInTheDocument();
  });

  it("an unreachable provider offers the network settings", async () => {
    await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") refuse(502, "api_key_unreachable");
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^OpenAI API/ }));
    await userEvent.type(screen.getByLabelText("Key"), "net-key");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    await userEvent.click(await screen.findByRole("button", { name: "检查网络设置" }));
    expect(await screen.findByRole("heading", { name: "设置" })).toBeInTheDocument();
  });

  it("Zhipu asks which kind first, warns of the Coding Plan and offers only what is not added", async () => {
    const shell = await show([coding], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") return { ...coding, id: "acc_payg", kind: "zhipu_api", last4: "Ab12", supply: undefined };
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^智谱 GLM/ }));
    expect(screen.getByText("第 2 步，共 3 步 · 选择 Key 类型")).toBeInTheDocument();
    const plan = screen.getByRole("radio", { name: "Coding Plan Key" });
    expect(plan).toHaveAttribute("aria-disabled", "true");
    expect(within(plan).getByText("已添加")).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "按量付费 API Key" })).toHaveAttribute("aria-checked", "true");
    await userEvent.click(screen.getByRole("button", { name: "下一步" }));
    expect(screen.getByText("第 3 步，共 3 步 · 粘贴 Key")).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Key"), "zp-key-Ab12");
    await userEvent.type(screen.getByLabelText("名称（可选）"), "家里");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys", body: { kind: "zhipu_api", key: "zp-key-Ab12", name: "家里" } });
  });

  it("adds a Claude API key in two steps", async () => {
    const shell = await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") return { ...company, id: "acc_claude", kind: "claude_api", name: "", last4: "Cl4u", models: ["claude-opus-5-5"], supply: undefined };
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^Claude API/ }));
    expect(screen.getByRole("heading", { name: "添加 Claude API Key" })).toBeInTheDocument();
    expect(screen.getByText("第 2 步，共 2 步 · 粘贴 Key")).toBeInTheDocument();
    expect(screen.getByText(/console.anthropic.com/)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Key"), "sk-ant-Cl4u");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys", body: { kind: "claude_api", key: "sk-ant-Cl4u" } });
    expect(await screen.findByRole("article", { name: "Claude API ·Cl4u" })).toBeInTheDocument();
  });

  it("Kimi asks which kind first, and a membership key shows its quota", async () => {
    const shell = await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys")
        return {
          ...company,
          id: "acc_kimicode",
          kind: "kimi_coding",
          name: "",
          last4: "Kc0d",
          models: ["k3.1-pro"],
          supply: supply({ platform: "kimi_coding", ready: false, reasons: ["quota_exhausted"], models: ["k3.1-pro"], blocked_until: new Date(Date.now() + 2 * 3600e3).toISOString() }),
          usage: { observed_at: new Date().toISOString(), plan: "plus", windows: [{ seconds: 18000, used_percent: 100, reset_at: new Date(Date.now() + 2 * 3600e3).toISOString() }, { seconds: 2592000, used_percent: 12, reset_at: new Date(Date.now() + 20 * 86400e3).toISOString() }] },
        };
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^Kimi/ }));
    // Past the quota, Extra Usage charges the person's own balance.
    await userEvent.click(screen.getByRole("radio", { name: /会员 Key/ }));
    expect(screen.getByText(/关掉 Extra Usage/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "下一步" }));
    expect(screen.getByRole("heading", { name: "添加 Kimi Code 会员 Key" })).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Key"), "sk-kimi-Kc0d");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys", body: { kind: "kimi_coding", key: "sk-kimi-Kc0d" } });
    const row = await screen.findByRole("article", { name: "Kimi Code ·Kc0d" });
    expect(within(row).getByText("额度用完")).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
    expect(within(row).getByText("30 天 · 已用 12%")).toBeInTheDocument();
    expect(within(row).getByText(/Plus 套餐/)).toBeInTheDocument();
    expect(within(row).getByText(/关掉 Extra Usage/)).toBeInTheDocument();
  });

  it("shows no reset for a window that has none, and warns again when a membership key is replaced", async () => {
    const windows = [{ seconds: 18000, used_percent: 7, reset_at: "0001-01-01T00:00:00Z" }, { seconds: 2592000, used_percent: 1, reset_at: new Date(Date.now() + 20 * 86400e3).toISOString() }];
    await show([{ ...coding, kind: "kimi_coding", supply: supply({ platform: "kimi_coding", key_fingerprint: print("c0d1") }), usage: { observed_at: new Date().toISOString(), plan: "plus", windows } }]);
    const row = await screen.findByRole("article", { name: "Kimi Code ·mT3e" });
    expect(within(row).getByText("5 小时 · 已用 7%")).toBeInTheDocument();
    expect(within(row).queryByText(/重置/)).not.toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
    // Only the monthly window names one.
    expect(within(row).getAllByText(/ 重置$/)).toHaveLength(1);
    await userEvent.click(within(row).getByRole("button", { name: "更多操作" }));
    await userEvent.click(await screen.findByRole("menuitem", { name: "更换 Key" }));
    expect(within(screen.getByRole("dialog")).getByText(/关掉 Extra Usage/)).toBeInTheDocument();
  });

  it("says how a membership's Extra Usage is set, and warns in general when that is not known", async () => {
    const note = async (extra_usage?: ExtraUsage, minutes = 0) => {
      const observed_at = new Date(Date.now() - minutes * 60e3).toISOString();
      await show([{ ...coding, kind: "kimi_coding", supply: supply({ platform: "kimi_coding", key_fingerprint: print("c0d1") }), usage: { observed_at, plan: "plus", windows: [{ seconds: 18000, used_percent: 7 }], extra_usage } }]);
      const row = await screen.findByRole("article", { name: "Kimi Code ·mT3e" });
      await userEvent.click(within(row).getByRole("button", { name: "展开详情" }));
      const p = within(row).getByText(/Extra Usage/);
      const said = { text: p.textContent, warns: p.classList.contains("text-warn") };
      cleanup();
      return said;
    };
    const general = { text: expect.stringMatching(/^请在 Kimi Code 控制台关掉 Extra Usage/), warns: true };
    expect(await note()).toEqual(general);
    expect(await note({ enabled: false })).toEqual({ text: expect.stringContaining("Extra Usage 已关闭"), warns: false });
    expect(await note({ enabled: true })).toEqual({ text: expect.stringContaining("没有设每月上限"), warns: true });
    expect(await note({ enabled: true, monthly_limit: "200.00", monthly_used: "96.05", currency: "CNY" })).toEqual({ text: expect.stringContaining("每月上限 ¥200.00，本月已扣 ¥96.05。"), warns: false });
    expect(await note({ enabled: true, monthly_limit: "200.00", currency: "CNY" })).toEqual({ text: expect.stringContaining("每月上限 ¥200.00。"), warns: false });
    // An old reading does not say the balance is safe now.
    expect(await note({ enabled: false }, 60)).toEqual(general);
  });

  it("says why a plan's key waits for its quota or its concurrency", async () => {
    const key = (id: string, reasons: string[]): ApiKey => ({ ...coding, id, kind: "kimi_coding", last4: id, key_fingerprint: print(id), supply: supply({ platform: "kimi_coding", key_fingerprint: print(id), ready: false, reasons }) });
    const windows = [{ seconds: 18000, used_percent: 41, reset_at: new Date(Date.now() + 3600e3).toISOString() }];
    const read = (minutes: number) => ({ observed_at: new Date(Date.now() - minutes * 60e3).toISOString(), plan: "plus", windows });
    await show([{ ...key("a1a1", ["quota_unknown"]), usage: read(6) }, { ...key("b2b2", ["plan_not_configured", "quota_unknown"]), usage: read(6) }, { ...key("c3c3", []), usage: read(40) }, { ...key("d4d4", ["quota_exhausted"]), usage: read(1) }]);
    // An old reading is not shown as what is left now.
    expect(screen.queryByText(/已用 41%/)).not.toBeInTheDocument();
    expect(within(await screen.findByRole("article", { name: "Kimi Code ·c3c3" })).getByText(/40 分钟/)).toBeInTheDocument();
    for (const last4 of ["a1a1", "b2b2"]) {
      const waiting = screen.getByRole("article", { name: `Kimi Code ·${last4}` });
      await userEvent.click(within(waiting).getByRole("button", { name: "展开详情" }));
      expect(within(waiting).queryByText(/已用 41%/)).not.toBeInTheDocument();
    }
    // Hive may not know when a spent quota resets.
    expect(within(screen.getByRole("article", { name: "Kimi Code ·d4d4" })).getByText("额度已用完")).toBeInTheDocument();
    expect(within(await screen.findByRole("article", { name: "Kimi Code ·a1a1" })).getByText("正在读取额度")).toBeInTheDocument();
    expect(within(screen.getByRole("article", { name: "Kimi Code ·b2b2" })).getByText("套餐未开放")).toBeInTheDocument();
  });

  it("adds a pay-as-you-go Kimi key, and shows the balance it draws on", async () => {
    const shell = await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") return { ...company, id: "acc_kimi", kind: "kimi_api", name: "", last4: "Km1k", models: ["kimi-k3.1-pro"], supply: undefined, usage: { observed_at: new Date().toISOString(), balance: "49.58" } };
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^Kimi/ }));
    await userEvent.click(screen.getByRole("radio", { name: /按量付费/ }));
    await userEvent.click(screen.getByRole("button", { name: "下一步" }));
    expect(screen.getByRole("heading", { name: "添加 Kimi Key" })).toBeInTheDocument();
    expect(screen.getByText("第 3 步，共 3 步 · 粘贴 Key")).toBeInTheDocument();
    // Below ¥50 topped up, Kimi's limits leave the key nearly useless here.
    expect(screen.getByText(/累计充值满 50 元/)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Key"), "sk-kimi-Km1k");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys", body: { kind: "kimi_api", key: "sk-kimi-Km1k" } });
    const row = await screen.findByRole("article", { name: "Kimi ·Km1k" });
    expect(within(row).getByText(/49\.58/)).toBeInTheDocument();
  });

  it("adds a DeepSeek key in two steps, says what its terms risk, and shows both currencies", async () => {
    const shell = await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") return { ...company, id: "acc_ds", kind: "deepseek_api", name: "", last4: "Ds4k", models: ["deepseek-flash"], supply: undefined, usage: { observed_at: new Date().toISOString(), balance: "19.83", balance_usd: "4.50" } };
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^DeepSeek/ }));
    expect(screen.getByRole("heading", { name: "添加 DeepSeek Key" })).toBeInTheDocument();
    expect(screen.getByText("第 2 步，共 2 步 · 粘贴 Key")).toBeInTheDocument();
    expect(screen.getByText(/不允许与他人共享 Key/)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Key"), "sk-ds-Ds4k");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys", body: { kind: "deepseek_api", key: "sk-ds-Ds4k" } });
    const row = await screen.findByRole("article", { name: "DeepSeek ·Ds4k" });
    expect(within(row).getByText("余额 ¥19.83 + $4.50")).not.toHaveClass("text-warn");
  });

  it("warns of an empty balance only when no currency holds any", async () => {
    const usage = (balance?: string, balance_usd?: string) => ({ observed_at: new Date().toISOString(), balance, balance_usd });
    const key = (last4: string, left: ApiKey["usage"]): ApiKey => ({ ...company, id: `acc_${last4}`, kind: "deepseek_api", name: "", last4, usage: left });
    await show([key("Us4d", usage(undefined, "4.50")), key("Em0t", usage("0.00"))]);
    expect(within(await screen.findByRole("article", { name: "DeepSeek ·Us4d" })).getByText("余额 $4.50")).not.toHaveClass("text-warn");
    expect(within(screen.getByRole("article", { name: "DeepSeek ·Em0t" })).getByText("余额 ¥0.00")).toHaveClass("text-warn");
  });

  it("Google asks which kind first, and a Vertex AI key needs its project", async () => {
    const gemini: ApiKey = { ...company, id: "acc_gem", kind: "gemini_api", name: "", last4: "Gm1n", models: ["gemini-4-neon"] };
    const shell = await show([gemini], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") return { ...company, id: "acc_vtx", kind: "vertex_api", name: "", last4: "Vx7a", project: "my-project-123456", models: ["gemini-4-neon"], supply: undefined };
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^Google Gemini/ }));
    expect(screen.getByRole("heading", { name: "添加 Google Gemini Key" })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "Gemini API Key" })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("radio", { name: "Vertex AI Key" })).toHaveAttribute("aria-checked", "true");
    await userEvent.click(screen.getByRole("button", { name: "下一步" }));
    expect(screen.getByText("第 3 步，共 3 步 · 粘贴 Key")).toBeInTheDocument();
    expect(screen.getByText(/对 TokHive 在售的每个 Gemini 模型计算一次 Token 数/)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Key"), "AQ.vertex-Vx7a");
    const submit = screen.getByRole("button", { name: "验证并开始共享" });
    expect(submit).toBeDisabled();
    await userEvent.type(screen.getByLabelText("Google Cloud 项目 ID"), "my-project-123456");
    await userEvent.click(submit);
    expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys", body: { kind: "vertex_api", key: "AQ.vertex-Vx7a", project: "my-project-123456" } });
    const row = await screen.findByRole("article", { name: "Vertex AI ·Vx7a" });
    expect(row).toBeInTheDocument();
  });

  it("a Vertex AI key Google refuses says what to check", async () => {
    await show([], (method, path) => {
      if (method === "POST" && path === "/v1/api-keys") refuse(422, "api_key_rejected");
    });
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^Google Gemini/ }));
    await userEvent.click(screen.getByRole("radio", { name: "Vertex AI Key" }));
    await userEvent.click(screen.getByRole("button", { name: "下一步" }));
    await userEvent.type(screen.getByLabelText("Key"), "AQ.bad");
    await userEvent.type(screen.getByLabelText("Google Cloud 项目 ID"), "my-project-123456");
    await userEvent.click(screen.getByRole("button", { name: "验证并开始共享" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("项目是否已启用 Vertex AI API");
  });

  it("the Coding Plan warning shows when it is chosen", async () => {
    await show([]);
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole("button", { name: /^智谱 GLM/ }));
    expect(screen.queryByText(/添加即表示你接受这个风险/)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("radio", { name: "Coding Plan Key" }));
    expect(screen.getByText(/添加即表示你接受这个风险/)).toBeInTheDocument();
  });

  it("pauses one key, and a hand-written key can only be paused", async () => {
    const shell = await show([company, hand], (method, path) => {
      if (method === "PUT" && path.endsWith("/supply")) return supply({ reasons: ["manually_paused"], ready: false });
    });
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    await userEvent.click(within(row).getByRole("button", { name: "暂停共享" }));
    expect(shell.calls).toContainEqual({ method: "PUT", path: "/v1/api-keys/acc_key1/supply", body: { paused: true } });

    const written = screen.getByRole("article", { name: "OpenAI API ·Q0zd" });
    expect(within(written).getAllByText("配置文件").length).toBeGreaterThan(0);
    await userEvent.click(within(written).getByRole("button", { name: "更多操作" }));
    expect(screen.queryByRole("menuitem", { name: "移除" })).not.toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: "更换 Key" })).not.toBeInTheDocument();
    expect(screen.getByRole("menuitem", { name: "复制 Key 编号" })).toBeInTheDocument();
  });

  it("removes a key after confirming", async () => {
    const shell = await show([company], () => ({ removed: "acc_key1" }));
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    await userEvent.click(within(row).getByRole("button", { name: "更多操作" }));
    await userEvent.click(screen.getByRole("menuitem", { name: "移除" }));
    const dialog = screen.getByRole("dialog", { name: "移除 公司账户 ·x7Qa？" });
    expect(within(dialog).getByText(/本机保存的 Key 文件会被删除/)).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: "移除" }));
    await waitFor(() => expect(shell.calls).toContainEqual({ method: "DELETE", path: "/v1/api-keys/acc_key1", body: undefined }));
  });

  it("an invalid key is opened and offers to replace it", async () => {
    const shell = await show([{ ...company, supply: supply({ ready: false, reasons: ["api_key_invalid"] }) }], (method) => {
      if (method === "PATCH") return { ...company, last4: "Nw77" };
    });
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    expect(within(row).getByText("Key 无效")).toBeInTheDocument();
    expect(within(row).getByText(/它可能已被删除或停用/)).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "更换 Key" }));
    expect(screen.getByRole("heading", { name: "更换 Key" })).toBeInTheDocument();
    expect(screen.queryByLabelText("名称（可选）")).not.toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Key"), "sk-new-Nw77");
    await userEvent.click(screen.getByRole("button", { name: "验证并更换" }));
    expect(shell.calls).toContainEqual({ method: "PATCH", path: "/v1/api-keys/acc_key1", body: { key: "sk-new-Nw77" } });
  });

  it("a key out of credit is re-enabled from the app", async () => {
    const shell = await show([{ ...company, supply: supply({ ready: false, reasons: ["api_key_out_of_credit"] }) }], (method, path) => {
      if (method === "POST" && path.endsWith("/resume")) return supply({ reasons: [], ready: true });
    });
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    expect(within(row).getByText(/充值后点“重新启用”/)).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: "重新启用" }));
    await waitFor(() => expect(shell.calls).toContainEqual({ method: "POST", path: "/v1/api-keys/acc_key1/resume", body: undefined }));
  });

  it("a Hive that cannot re-enable a key says where to retry", async () => {
    await show([{ ...company, supply: supply({ ready: false, reasons: ["api_key_out_of_credit"] }) }], (method, path) => {
      if (method === "POST" && path.endsWith("/resume")) refuse(409, "api_key_resume_unsupported");
    });
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    await userEvent.click(within(row).getByRole("button", { name: "重新启用" }));
    expect(await within(row).findByRole("alert")).toHaveTextContent("重新启用失败：当前的 TokHive 还不支持从 Bee 重新启用 Key");
  });

  it("a Bee without API keys in the app offers only subscriptions", async () => {
    await show("unsupported");
    const dialog = await openAdd();
    expect(within(dialog).queryByText("API Key")).not.toBeInTheDocument();
    expect(within(dialog).queryByRole("button", { name: /^OpenAI API/ })).not.toBeInTheDocument();
  });

  it("a Hive that cannot pause one key says where to pause it", async () => {
    await show([company], (method, path) => {
      if (method === "PUT" && path.endsWith("/supply")) refuse(409, "api_key_pause_unsupported");
    });
    const row = await screen.findByRole("article", { name: "公司账户 ·x7Qa" });
    await userEvent.click(within(row).getByRole("button", { name: "暂停共享" }));
    expect(await within(row).findByRole("alert")).toHaveTextContent("暂停失败：当前的 TokHive 还不支持从 Bee 单独暂停一把 Key");
  });
});
