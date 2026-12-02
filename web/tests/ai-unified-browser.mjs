import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { preview } from "vite";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await preview({ root, preview: { host: "127.0.0.1", port: 0 }, logLevel: "error" });
const origin = "http://127.0.0.1:" + vite.httpServer.address().port;
const endpoint = "/api/ai/providers";
let browser;
try {
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  for (const width of [1366, 390]) {
    const page = await browser.newPage({ viewport: { width, height: 900 }, locale: "zh-CN" });
    const provider = { name: "Fixture", provider: "openai", base_url: "https://models.example.org/v1", api_key_set: true,
      api_key_preview: "********", models: { chat: { name: "Chat", supports_vision: false } } };
    const data = {
      version: 2, revision: "one", providers: { fixture: provider }, routing: {}, effective: {},
      vision: { enabled: false, ocr: true, description: true },
      services: {
        default: { provider_id: "fixture", model_id: "chat" },
        embedding: { provider_id: "fixture", model_id: "embed-original", dimension: 1024 },
        reranking: { provider_id: "fixture", model_id: "rank", endpoint: "https://models.example.org/v1/rerank", final_k: 5 },
      },
    };
    let saves = 0, requests = 0;
    await page.route("**/*", (route) => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.origin !== origin) return route.abort();
      if (!url.pathname.startsWith("/api/")) return route.continue();
      const ok = (data, message = "") => route.fulfill({ json: { success: true, code: "OK", data, message } });
      if (url.pathname === "/api/v1/auth/session") {
        return ok({ authenticated: true, is_platform_owner: true, legacy_admin_access: true, deploy_mode: "saas", username: "owner", roles: ["platform_owner"], tenant_id: "fixture" });
      }
      if (url.pathname === endpoint && request.method() === "GET") return ok(data);
      if (url.pathname === endpoint && request.method() === "PUT") {
        const body = request.postDataJSON();
        assert.equal(body.revision, "one");
        assert.equal(body.services.default.model_id, "chat");
        assert.equal(body.services.embedding.model_id, "embed-updated");
        assert.equal(body.services.reranking.endpoint, "https://models.example.org/v1/rerank");
        assert.equal(Object.prototype.hasOwnProperty.call(body.providers.fixture, "api_key"), false);
        saves++;
        data.revision = "two";
        data.services = body.services;
        return ok(data, "配置保存完成");
      }
      if (url.pathname === endpoint + "/apply-retrieval") {
        assert.deepEqual(request.postDataJSON(), { revision: "two" });
        requests++;
        return ok(null, "已提交服务重启");
      }
      return ok({ items: [] });
    });
    try {
      await page.goto(origin + "/ai/models");
      await page.getByText("默认与检索模型", { exact: true }).waitFor();
      const field = page.locator(".n-card")
        .filter({ has: page.getByText("嵌入模型", { exact: true }) }).last()
        .locator(".n-form-item").filter({ hasText: "模型 ID" }).getByRole("textbox");
      assert.equal(await field.inputValue(), "embed-original");
      await field.fill("embed-updated");
      const apply = page.getByRole("button", { name: "应用检索配置", exact: true });
      assert.equal(await apply.isDisabled(), true);
      await page.getByRole("button", { name: "保存厂商、模型与用途", exact: true }).last().click();
      await page.getByText("配置保存完成", { exact: true }).waitFor();
      assert.equal(saves, 1);
      await apply.click();
      await page.getByText("应用已保存的检索配置将短暂重启服务。", { exact: true }).waitFor();
      await page.locator(".n-popconfirm__action button").last().click();
      await page.getByText("已提交服务重启", { exact: true }).waitFor();
      assert.equal(requests, 1);
      console.log(`Unified AI configuration accepted at ${width}px`);
    } finally {
      await page.close();
    }
  }
} finally {
  await browser?.close();
  await vite.close();
}
