import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { preview } from "vite";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await preview({ root, preview: { host: "127.0.0.1", port: 0 }, logLevel: "error" });
const origin = "http://127.0.0.1:" + vite.httpServer.address().port;
const endpoint = "/api/v1/admin/deployment-settings";
let browser;
try {
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  for (const width of [1366, 390]) {
    const page = await browser.newPage({ viewport: { width, height: 900 }, locale: "zh-CN" });
    let reads = 0;
    let saves = 0;
    let applies = 0;
    const state = {
      version: 1, applied_version: 1, active_version: 1, pending: false, can_apply: true,
      settings: [
        { key: "LLM_MODEL", kind: "text", value: "legacy-model", set: true, secret: false },
        { key: "LLM_API_KEY", kind: "text", set: true, secret: true },
      ],
    };
    await page.route("**/*", (route) => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.origin !== origin) return route.abort();
      if (!url.pathname.startsWith("/api/")) return route.continue();
      const ok = (data, status = 200) => route.fulfill({ json: { code: "OK", data }, status });
      if (url.pathname === "/api/v1/auth/session") {
        return ok({ authenticated: true, is_platform_owner: true, legacy_admin_access: true, deploy_mode: "saas", username: "owner", roles: ["platform_owner"], tenant_id: "fixture" });
      }
      if (url.pathname === endpoint && request.method() === "GET") {
        reads++;
        return ok(state);
      }
      if (url.pathname === endpoint && request.method() === "PUT") {
        assert.deepEqual(request.postDataJSON(), { version: 1, changes: { LLM_MODEL: "approved-model" } });
        saves++;
        state.settings[0].value = "approved-model";
        state.version++;
        state.pending = true;
        return ok(state);
      }
      if (url.pathname === endpoint + "/apply" && request.method() === "POST") {
        assert.deepEqual(request.postDataJSON(), { version: 2 });
        applies++;
        state.version++;
        state.applied_version = state.active_version = 2;
        state.pending = false;
        return ok({ active_version: 2 }, 202);
      }
      return ok({ items: [] });
    });
    try {
      await page.goto(origin + "/admin/runtime");
      const tab = page.getByText("部署配置", { exact: true });
      try {
        await tab.waitFor({ timeout: 12_000 });
      } catch (err) {
        throw new Error(`Deployment tab missing on ${page.url()}\n${(await page.locator("body").innerText()).slice(0, 1400)}`, { cause: err });
      }
      assert.equal(reads, 0);
      await tab.click();
      const form = page.locator(".deployment-fields");
      const model = form.locator(".n-form-item").filter({ hasText: "LLM_MODEL" }).getByRole("textbox");
      const password = form.locator('input[type="password"]');
      await model.waitFor();
      assert.equal(await model.inputValue(), "legacy-model");
      assert.equal(await password.inputValue(), "");
      await model.fill("approved-model");
      await page.getByRole("button", { name: "保存", exact: true }).click();
      await page.getByText("已保存的配置等待应用", { exact: true }).waitFor();
      assert.equal(saves, 1);
      assert.equal(applies, 0);
      await page.getByRole("button", { name: "应用并重启", exact: true }).click();
      await page.getByText("应用已保存的配置将短暂重启服务。", { exact: true }).waitFor();
      await page.locator(".n-popconfirm__action button").last().click();
      await page.getByText("部署配置已生效", { exact: true }).waitFor();
      assert.equal(applies, 1);
      assert.equal(await model.inputValue(), "approved-model");
      assert.equal(await password.inputValue(), "");
      console.log(`Deployment settings accepted at ${width}px`);
    } finally {
      await page.close();
    }
  }
} finally {
  await browser?.close();
  await vite.close();
}
