import type { Page, Request, Response } from "@playwright/test";

export type LoginSignal = "redirect_not_allowed" | "credentials_rejected" | "challenge" | "rate_limited" | "generic_error";

export function classifyLoginText(text: string): LoginSignal[] {
  const signals: LoginSignal[] = [];
  if (/doesn.t exist in the allowed redirect uri|redirect[_\s-]*uri.{0,30}(?:not allowed|invalid|不允许|无效)/i.test(text)) signals.push("redirect_not_allowed");
  if (/incorrect (?:username|password|credentials|account)|invalid credentials|wrong password|用户名或密码|密码错误|账号错误|凭据错误/i.test(text)) signals.push("credentials_rejected");
  if (/captcha|human verification|verification code (?:required|invalid)|验证码|人机验证/i.test(text)) signals.push("challenge");
  if (/too many|rate limit|try again later|请求过多|频率限制|稍后重试/i.test(text)) signals.push("rate_limited");
  if (!signals.length && /\berror\b|\bfailed\b|错误|失败/i.test(text)) signals.push("generic_error");
  return signals;
}

/** Never log OAuth query/hash/userinfo or arbitrary path segments (which may be identifiers). */
export function safeLocation(raw: string): string {
  try {
    const u = new URL(raw);
    if (!["http:", "https:"].includes(u.protocol)) return "(non-http location)";
    const pathname = ["/", "/callback", "/login/oauth/authorize"].includes(u.pathname) ? u.pathname : "/(path omitted)";
    return u.origin + pathname;
  } catch { return "(invalid location)"; }
}

/** Exact origin and configured path prefix; the logout button is a separate mandatory gate. */
export function matchesConsoleOrigin(actual: URL, configured: string): boolean {
  const target = new URL(configured);
  if (actual.origin !== target.origin) return false;
  const prefix = target.pathname.replace(/\/$/, "");
  return !prefix || actual.pathname === prefix || actual.pathname.startsWith(prefix + "/");
}

export class LoginNetworkProbe {
  readonly origin: string;
  private readonly pending = new Set<Request>();
  private postCount = 0;
  private authCount = 0;
  private failedCount = 0;
  private responses = new Map<number, number>();
  private readonly onRequest = (request: Request) => {
    try {
      const u = new URL(request.url());
      if (u.origin !== this.origin || request.method() !== "POST") return;
      this.postCount++;
      // A same-origin POST can be telemetry rather than login: classify only auth path shape.
      if (/(?:\/|^)(?:login|signin|oauth|auth)(?:\/|$)/i.test(u.pathname)) this.authCount++;
      this.pending.add(request);
    } catch { /* malformed or non-HTTP URL */ }
  };
  private readonly onResponse = (response: Response) => {
    if (!this.pending.delete(response.request())) return;
    this.responses.set(response.status(), (this.responses.get(response.status()) ?? 0) + 1);
  };
  private readonly onFailed = (request: Request) => {
    if (this.pending.delete(request)) this.failedCount++;
  };

  constructor(private readonly page: Page, origin: string) {
    this.origin = origin;
    page.on("request", this.onRequest);
    page.on("response", this.onResponse);
    page.on("requestfailed", this.onFailed);
  }
  dispose() {
    this.page.off("request", this.onRequest);
    this.page.off("response", this.onResponse);
    this.page.off("requestfailed", this.onFailed);
  }
  summary() {
    // Only counters/status codes; no URL, body, request headers, error payload, input values.
    return { postCount: this.postCount, authPathCount: this.authCount, failed: this.failedCount,
      pending: this.pending.size, http: Object.fromEntries(this.responses) };
  }
  async installAlertObserver() {
    try {
      await this.page.evaluate(() => {
        const key = "__ctE2eLoginSignals";
        const target = window as unknown as Record<string, unknown>;
        const flags = new Set<string>();
        target[key] = flags;
        const scan = () => {
          for (const el of document.querySelectorAll("[role=alert],.ant-message-notice-content,.ant-notification-notice-message,.ant-form-item-explain-error")) {
            if (!el.getClientRects().length) continue;
            const text = el.textContent ?? "";
            // Only retain classifications; never persist raw account/token/error strings.
            if (/doesn.t exist in the allowed redirect uri|redirect[_\s-]*uri.{0,30}(?:not allowed|invalid|不允许|无效)/i.test(text)) flags.add("redirect_not_allowed");
            else if (/incorrect (?:username|password|credentials|account)|invalid credentials|wrong password|用户名或密码|密码错误|账号错误|凭据错误/i.test(text)) flags.add("credentials_rejected");
            else if (/captcha|human verification|verification code (?:required|invalid)|验证码|人机验证/i.test(text)) flags.add("challenge");
            else if (/too many|rate limit|try again later|请求过多|频率限制|稍后重试/i.test(text)) flags.add("rate_limited");
            else if (/\berror\b|\bfailed\b|错误|失败/i.test(text)) flags.add("generic_error");
          }
        };
        const observer = new MutationObserver(scan);
        observer.observe(document.documentElement, {subtree:true, childList:true, characterData:true, attributes:true});
        scan();
      });
    } catch { /* best effort, never alter the login flow */ }
  }
  async alertSignals(): Promise<LoginSignal[]> {
    try {
      return await this.page.evaluate(() => {
        const signals = (window as unknown as Record<string, Set<string>>).__ctE2eLoginSignals;
        return signals ? [...signals] : [];
      }) as LoginSignal[];
    } catch { return []; }
  }
}

export function diagnoseLoginFailure(
  onAuth: boolean,
  signals: readonly LoginSignal[],
  network?: ReturnType<LoginNetworkProbe["summary"]>,
): string {
  if (signals.includes("redirect_not_allowed")) return "身份服务报告回调地址不允许，核对目标 origin 与 Casdoor 应用回调白名单";
  if (signals.includes("credentials_rejected")) return "身份服务报告凭据拒绝，核对测试账户状态与 Secrets（不要输出凭据）";
  if (signals.includes("challenge")) return "身份服务出现交互验证；人工核对专用测试账户策略，不绕过验证";
  if (signals.includes("rate_limited") || (network?.http[429] ?? 0) > 0) return "身份服务出现限流/稍后重试，核对测试账户和服务策略";
  if (!onAuth) return "已离开身份服务但未确认控制台登录；检查 OAuth 回调、会话兑换与登出按钮";
  if (!network) return "停留身份服务，未观测到提交阶段（检查表单渲染或等待）";
  if (network.postCount === 0) return "停留身份服务，点击阶段未观测到同源 POST：检查表单提交、前端校验与水合";
  if (network.failed || network.pending) return "停留身份服务，存在阻断或未完成的同源 POST：检查网络与服务响应";
  if (Object.keys(network.http).some(s => Number(s) >= 400)) return "停留身份服务，出现同源 HTTP 错误；结合状态码查询身份服务日志";
  return "停留身份服务，同源 POST 已响应但没有回调；仅凭 HTTP 成功不能判断登录成功，需核查身份服务业务日志/账户配置";
}

/** Strict success: exact target origin AND actual signed-in control, never one alone. */
export async function waitForAuthenticatedConsole(page: Page, configured: string, timeout = 30_000): Promise<void> {
  await page.waitForURL(url => matchesConsoleOrigin(url, configured), { timeout });
  await page.getByRole("button", { name: "登出" }).waitFor({ timeout });
}
