import { chromium, type FullConfig, type Page } from "@playwright/test";
import { mkdirSync, writeFileSync } from "node:fs";
import { CONFIG_URL, E2E_USER_AGENT, STORAGE_STATE } from "./playwright.config";
import { navigate } from "./nav";
import { classifyLoginText, diagnoseLoginFailure, LoginNetworkProbe, safeLocation, waitForAuthenticatedConsole } from "./login-diagnostics";

/**
 * 登录失败只记录分类、HTTP 计数和脱敏位置，不输出 OAuth query、响应正文、
 * 输入值、帐号或错误原文。网络观察与错误分类均是诊断；不放宽成功判定。
 */
async function dumpLoginFailure(page: Page, phase: string, probe?: LoginNetworkProbe): Promise<string> {
  const url = page.url();
  let body = "";
  try { body = await page.locator("body").innerText({ timeout: 5_000 }); } catch { /* unreadable */ }
  let onAuth = false;
  try {
    const current = new URL(url);
    onAuth = probe ? current.origin === probe.origin : current.pathname === "/login/oauth/authorize";
  } catch { /* invalid URL */ }
  const signals = [...new Set([...classifyLoginText(body), ...(await probe?.alertSignals() ?? [])])];
  const network = probe?.summary();
  const hint = diagnoseLoginFailure(onAuth, signals, network);
  const report = [
    `===== global-setup 登录失败 (${phase}) =====`,
    `CONFIG_URL : ${safeLocation(CONFIG_URL)}`,
    `当前 URL   : ${safeLocation(url)}`,
    `可见提示分类: ${signals.join(", ") || "未识别到明确提示"}`,
    `提交网络计数: ${network ? JSON.stringify(network) : "尚未进入提交观察"}`,
    `判断       : ${hint}`,
    "=============================================",
  ].join("\n") + "\n";
  console.log(report);
  try {
    mkdirSync("./test-results", { recursive: true });
    writeFileSync("./test-results/global-setup-failure.txt", report);
  } catch { /* diagnostics must not override the failure */ }
  return hint;
}

/**
 * 登录一次，把 **Casdoor 那边的会话 Cookie** 存下来给所有用例复用。
 *
 * 注意这里存的不是控制台自己的登录态：控制台把 access token 只放在内存里，
 * 整页加载后靠隐藏 iframe 向 Casdoor 做 prompt=none 的静默续期把它换回来。
 * 所以「存 Casdoor Cookie + 每个用例整页打开」这套组合，顺带把静默续期这条链路
 * 也持续回归了 —— 它一旦被 CSP 拦掉（2026-08-30 就发生过），用例会立刻红。
 */
async function globalSetup(_config: FullConfig) {
  const username = process.env.E2E_USERNAME;
  const password = process.env.E2E_PASSWORD;
  if (!username || !password) {
    throw new Error(
      "缺少 E2E_USERNAME / E2E_PASSWORD。凭据不进仓库，运行时从环境变量给：\n" +
        "  E2E_USERNAME=<账号> E2E_PASSWORD=<口令> pnpm test",
    );
  }

  mkdirSync("./.auth", { recursive: true });
  const browser = await chromium.launch();
  // ⚠️ 这里必须显式带 UA：globalSetup 是自己 launch 的 browser，不走 playwright.config.ts
  // 的 use.userAgent。漏掉的话登录这一次请求不会被标记，指标里会剩下一小撮裸流量。
  const page = await browser.newPage({ userAgent: E2E_USER_AGENT });

  let probe: LoginNetworkProbe | undefined;
  let phase = "控制台导航";
  try {
    // 隧道抖动偶发让首屏导航超时；这里用带重试的 navigate（见 nav.ts）。
    // globalSetup 不受单条用例 90s 超时约束，所以多给几次重试、单次超时也放宽到 30s。
    await navigate(page, CONFIG_URL, { retries: 3, timeout: 30_000 });
    // ⚠️ 必须限定在 <main> 里。0.2.16 的控制台改版给 header 也放了一个「登录」按钮
    // （`web/src/routes/__root.tsx`：header 一个、SignedOut 落地页一个，点击行为相同），
    // 不限定作用域会撞 Playwright 严格模式：`resolved to 2 elements`，
    // 从 2026-09-18 起每次 6 小时巡检都挂在这一行。
    // 取 <main> 里那个而不是 .first()：未登录落地页的 CTA 才是这条链路要走的入口。
    phase = "控制台登录入口";
    await page.getByRole("main").getByRole("button", { name: "登录" }).click();
    phase = "身份服务表单等待";

    // Casdoor 的登录页。已有会话时它会直接跳回来，所以这两个框可能根本不出现。
    // ⚠️ 这里必须用 waitFor 而不是 isVisible():isVisible() **不接受 timeout**,
    // 它立刻返回当下的可见性 —— 页面还没渲染完就会得到 false,于是静默跳过登录,
    // 最后表现成后面 waitForURL 超时,看上去像是登录失败。
    //
    // 2026-10-20：globalSetup 用的是全新 browser context（无任何 Cookie），
    // Casdoor 会话必然不存在、登录表单必然要出现，「未出现」只有两种可能：
    // ① SPA 渲染慢（海外 runner 打国内 Casdoor，JS 包加载 + hydrate 可能超过 15s）；
    // ② 选择器失配（表单在但 getByRole 匹配不到，含严格模式多匹配）。
    // 15s 在 2026-10-20 连续两轮派发里都不够用（表单在 ~30s 后才可见），放宽到 45s；
    // 同时把 waitFor 的失败原因打出来（超时 vs 严格模式冲突），dumpLoginFailure
    // 会记录当前阶段与脱敏状态，不把超时当成通过。
    const usernameBox = page.getByRole("textbox", { name: /username|用户名/i });
    const needsLogin = await usernameBox
      .waitFor({ state: "visible", timeout: 45_000 })
      .then(() => true)
      .catch((err) => {
        console.log(`[global-setup] 登录表单等待失败: ${err instanceof Error ? err.name : "unknown"}`);
        return false;
      });
    console.log(`[global-setup] Casdoor 登录表单: ${needsLogin ? "已出现" : "未出现（见下方 waitForURL 失败 dump）"}`);

    if (needsLogin) {
      phase = "凭据填写与提交";
      probe = new LoginNetworkProbe(page, new URL(page.url()).origin);
      await probe.installAlertObserver();
      await usernameBox.fill(username);
      await page.getByRole("textbox", { name: /password|密码/i }).fill(password);
      await page.getByRole("button", { name: /sign in|登录/i }).click();
      // 保持原本的等待节奏。瞬态可见错误由 observer 分类捕获；不能把
      // HTTP 200 或这段等待结束当成登录成功。
      await page.waitForTimeout(3_000);
    }

    // 回到控制台且确实进去了：登出按钮只在已登录时出现。
    phase = "waitForURL / 登出按钮";
    await waitForAuthenticatedConsole(page, CONFIG_URL);
  } catch (err) {
    const hint = await dumpLoginFailure(page, phase, probe);
    probe?.dispose();
    await browser.close();
    throw new Error(`${hint}\n阶段: ${phase}；错误类型: ${err instanceof Error ? err.name : "unknown"}`);
  }
  probe?.dispose();

  await page.context().storageState({ path: STORAGE_STATE });
  await browser.close();
}

export default globalSetup;
