import { afterEach, expect, test, vi } from "vite-plus/test";

afterEach(() => {
  localStorage.removeItem("config_editor_ctx");
  vi.resetModules();
});

test.each([
  ["null", "", "dev"],
  ["[]", "", "dev"],
  ["{", "", "dev"],
  ['{"namespace":{},"environment":true}', "", "dev"],
  ['{"namespace":"team","environment":1}', "team", "dev"],
  ['{"namespace":"team","environment":"pre"}', "team", "pre"],
])("restores only valid editor context from %s", async (raw, namespace, environment) => {
  localStorage.setItem("config_editor_ctx", raw);
  const { editorStore } = await import("./editor");
  expect(editorStore.namespace).toBe(namespace);
  expect(editorStore.environment).toBe(environment);
});
