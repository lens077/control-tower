import { act, type ComponentType } from "react";
import { createRoot, type Root } from "react-dom/client";
import { QueryClient, QueryClientProvider, notifyManager } from "@tanstack/react-query";
import { ConnectError, Code } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { afterAll, afterEach, beforeAll, describe, expect, test, vi } from "vite-plus/test";
import { Route } from "./_workspace/edit";
import { configApi, ConfigFormat } from "@/api";
import { GetKeyResponseSchema, PutKeyResponseSchema } from "@/gen/api";
import { i18next, initI18n } from "@/i18n";
import configZh from "@/locales/zh-CN/config.json";
import configEn from "@/locales/en/config.json";

vi.mock("@tanstack/react-router", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-router")>()),
  createFileRoute: () => (options: unknown) => ({ options, useSearch: () => ({ ns: "test", env: "dev", key: "sample.txt" }) }),
  useNavigate: () => vi.fn(),
  useBlocker: () => ({ status: "idle" }),
}));
vi.mock("@/api", async () => ({
  ConfigFormat: (await import("@/gen/api")).ConfigFormat,
  configApi: { getKey: vi.fn(), putKey: vi.fn(), deleteKey: vi.fn(), recycleKey: vi.fn() },
}));
vi.mock("@/api/transport", () => ({ toAppError: (e: unknown) => ({ message: String(e) }) }));
vi.mock("@/styles/color-mode", () => ({ useColorMode: () => ({ mode: "light" }) }));
vi.mock("@/components/Explorer", () => ({ EnvBand: () => null }));
vi.mock("@/components/RecycleToast", () => ({useRecycleList: () => ({isSuccess: true}),useRecycleToast: () => ({showDeleted: vi.fn()}),invalidateConfig: vi.fn()}));
vi.mock("@monaco-editor/react", () => ({
  default: ({ value, onChange }: { value: string; onChange: (v: string) => void }) => (
    <div><output data-testid="editor">{value}</output><button onClick={() => onChange("changed")}>edit sample</button></div>
  ),
}));

Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
let root: Root | undefined;
let container: HTMLDivElement | undefined;
let client: QueryClient | undefined;
beforeAll(async () => {
  notifyManager.setScheduler(queueMicrotask);
  await initI18n({ ns: "config", resources: { "zh-CN": configZh, en: configEn }, locale: "zh-CN" });
  await i18next.changeLanguage("zh-CN");
});
afterAll(() => notifyManager.setScheduler((cb) => setTimeout(cb, 0)));
afterEach(async () => {
  await act(async () => root?.unmount());
  client?.clear();
  container?.remove();
  vi.resetAllMocks();
});

const entry = { value: "original", format: ConfigFormat.PLAINTEXT, version: 3, isSecret: false, description: "" };
async function renderPage() {
  container = document.createElement("div");
  document.body.append(container);
  root = createRoot(container);
  client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const Page = Route.options.component as ComponentType & { preload?: () => Promise<unknown> };
  await Page.preload?.();
  await act(async () => root!.render(<QueryClientProvider client={client!}><Page /></QueryClientProvider>));
}

function button(text: string) {
  return [...container!.querySelectorAll("button")].find((e) => e.textContent?.trim() === text)!;
}
const notice = () => container?.querySelector('[role="status"]')?.textContent;

describe("配置编辑器的幂等保存", () => {
  test("内容未编辑时不访问写接口，并显示没有新内容", async () => {
    vi.mocked(configApi.getKey).mockResolvedValue(create(GetKeyResponseSchema, { entry }));
    await renderPage();
    await vi.waitFor(() => expect(container?.querySelector('[data-testid="editor"]')?.textContent).toBe("original"));
    await act(async () => button("保存").click());
    expect(configApi.putKey).not.toHaveBeenCalled();
    expect(notice()).toContain("没有新内容，未生成新版本");
    expect(container?.textContent).toContain("v3");
  });

  test("未修改的脱敏密钥不会提交占位符", async () => {
    vi.mocked(configApi.getKey).mockResolvedValue(create(GetKeyResponseSchema, { entry: { ...entry, value: "******", isSecret: true } }));
    await renderPage();
    await vi.waitFor(() => expect(container?.querySelector('[data-testid="editor"]')?.textContent).toBe("******"));
    await act(async () => button("保存").click());
    expect(configApi.putKey).not.toHaveBeenCalled();
    expect(notice()).toContain("没有新内容");
  });

  test("已有实际编辑，但服务端判定无需新版本时显示无变化反馈", async () => {
    const initial = create(GetKeyResponseSchema, { entry });
    const concurrent = create(GetKeyResponseSchema, { entry: { ...entry, value: "changed", version: 4 } });
    vi.mocked(configApi.getKey).mockResolvedValueOnce(initial).mockResolvedValue(concurrent);
    vi.mocked(configApi.putKey).mockResolvedValue(create(PutKeyResponseSchema, { entry: concurrent.entry, unchanged: true }));
    await renderPage();
    await vi.waitFor(() => expect(container?.querySelector('[data-testid="editor"]')?.textContent).toBe("original"));
    await act(async () => button("edit sample").click());
    await act(async () => button("保存").click());
    await vi.waitFor(() => expect(notice()).toContain("没有新内容"));
    expect(configApi.putKey).toHaveBeenCalledTimes(1);
    expect(container?.textContent).not.toContain("已保存并下发");
  });

  test("空白新建仍提交，以服务端生成首个版本", async () => {
    vi.mocked(configApi.getKey).mockRejectedValueOnce(new ConnectError("not found", Code.NotFound))
      .mockResolvedValue(create(GetKeyResponseSchema, { entry: { ...entry, value: "", version: 1 } }));
    vi.mocked(configApi.putKey).mockResolvedValue(create(PutKeyResponseSchema, { entry: { ...entry, value: "", version: 1 } }));
    await renderPage();
    await vi.waitFor(() => expect(container?.textContent).toContain("新建"));
    await act(async () => button("保存").click());
    await vi.waitFor(() => expect(configApi.putKey).toHaveBeenCalledTimes(1));
    await vi.waitFor(() => expect(notice()).toContain("已保存并下发"));
  });
});
