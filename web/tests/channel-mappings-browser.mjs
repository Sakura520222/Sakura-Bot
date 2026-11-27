import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { createServer } from "vite";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await createServer({ root, server: { host: "127.0.0.1", port: 0 } });
const firstID = "03cf5385af81405abe289558750ea189";
const secondID = "582b07a2830349ad8cd483a220bef784";
const assetID = "0193642f696e725995683a2af9e50186";
const path = "/api/v1/admin/channel-mappings";
const mappings = [
  { id: firstID, reference: "#0123456789abcdef", status: "unresolved", version: "a".repeat(64) },
  { id: secondID, reference: "@history_news", status: "conflict", version: "b".repeat(64) },
];
let browser;
try {
  await vite.listen();
  const base = "http://127.0.0.1:" + vite.httpServer.address().port;
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  const page = await browser.newPage({ viewport: { width: 390, height: 844 }, locale: "zh-CN" });
  const cursors = [], writes = [], searches = [];
  let platformStats = 0;
  await page.route("**/*", async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (url.origin !== base) return route.abort();
    if (!url.pathname.startsWith("/api/")) return route.continue();
    let data = {};
    if (url.pathname === "/api/v1/auth/session") {
      data = { authenticated: true, is_platform_owner: false, can_confirm_channel_mappings: true,
        legacy_admin_access: false, roles: ["tenant_owner"], deploy_mode: "saas", user_id: "fixture", tenant_id: "original", https: true };
    } else if (url.pathname === path) {
      const after = url.searchParams.get("after");
      cursors.push(after);
      data = after === firstID
        ? { items: writes.length ? [] : [mappings[1]], more: false }
        : { items: [mappings[0]], more: true };
    } else if (url.pathname === path + "/assets") {
      searches.push(url.searchParams.get("q"));
      data = { items: [{ id: assetID, chat_id: "-1000000001234", alias: "@example_group", title: "示例发布频道" }], more: false };
    } else if (url.pathname.startsWith(path + "/") && req.method() === "PUT") {
      writes.push({ path: url.pathname, body: req.postDataJSON() });
      data = { status: "linked" };
    } else if (url.pathname === "/api/v1/admin/operations") {
      platformStats++;
    }
    return route.fulfill({ json: { code: "OK", data } });
  });
  await page.goto(base + "/admin/operations");
  await page.getByText(mappings[0].reference, { exact: true }).waitFor();
  await page.getByRole("button", { name: "下一页" }).click();
  await page.getByText(mappings[1].reference, { exact: true }).waitFor();
  await page.getByRole("button", { name: "上一页" }).click();
  await page.getByText(mappings[0].reference, { exact: true }).waitFor();
  await page.getByRole("button", { name: "下一页" }).click();
  await page.getByText(mappings[1].reference, { exact: true }).waitFor();
  await page.getByRole("button", { name: "选择受管资产" }).click();
  await page.getByPlaceholder("输入用户名或完整频道 ID").fill("@example_group");
  await page.getByRole("button", { name: "搜索", exact: true }).click();
  await page.locator(".n-modal .n-base-selection").click();
  await page.getByText("@example_group · 示例发布频道", { exact: true }).click();
  await page.getByRole("button", { name: "确认关联", exact: true }).click();
  await page.getByText("没有待确认的历史频道。", { exact: true }).waitFor();
  assert.deepEqual(cursors, [null, firstID, null, firstID, firstID]);
  assert.deepEqual(writes, [{ path: path + "/" + secondID, body: { version: mappings[1].version, managed_chat_id: assetID } }]);
  assert.ok(searches.includes("@example_group"));
  assert.equal(platformStats, 0);
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  console.log("Channel mapping UUID pagination and confirmation passed at 390px.");
} finally {
  if (browser) await browser.close();
  await vite.close();
}
