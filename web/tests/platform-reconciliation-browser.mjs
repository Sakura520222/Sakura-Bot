import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { preview } from "vite";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await preview({
  root,
  build: { outDir: process.env.SAKURA_RECONCILIATION_TEST_DIST || "dist" },
  preview: { host: "127.0.0.1", port: 0 },
  logLevel: "error",
});
const origin = "http://127.0.0.1:" + vite.httpServer.address().port;
const endpoint = "/api/v1/admin/billing/reconciliation";
const dates = { from: "2026-03-08", to: "2026-03-09" };
const report = {
  ...dates,
  snapshot_at: "2026-03-09T13:00:00Z",
  wallets: { count: 2, balance_micros: "9007199254740993", reserved_micros: "100000" },
  orders: [{
    source: "live", provider: "stripe", currency: "EUR", code: "paid", count: 2,
    amount_micros: "2500000", wallet_micros: "0",
  }],
  ledger: [{ source: "retained", provider: "", currency: "USD", code: "ai_usage", count: 1, amount_micros: "-300000" }],
  adjustments: [],
};
const csv = "from_utc,through_utc,snapshot_utc,category,source,provider,currency,type,count,amount_micros,wallet_micros\r\n"
  + "2026-03-08,2026-03-09,2026-03-09T13:00:00Z,wallets,live,,USD,available_balance,2,9007199254740993,\r\n";
let browser;
try {
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  for (const width of [1366, 390]) {
    const page = await browser.newPage({ viewport: { width, height: 900 }, locale: "zh-CN", acceptDownloads: true });
    const requests = [];
    let rejectNext = true;
    await page.route("**/*", async (route) => {
      const url = new URL(route.request().url());
      if (url.origin !== origin) return route.abort();
      if (!url.pathname.startsWith("/api/")) return route.continue();
      const ok = (data) => route.fulfill({ json: { code: "OK", data } });
      if (url.pathname === "/api/v1/auth/session") {
        return ok({
          authenticated: true, is_platform_owner: true, deploy_mode: "saas", legacy_admin_access: false,
          roles: ["platform_owner"], tenant_id: "fixture", username: "fixture", https: true,
        });
      }
      if (url.pathname !== endpoint) return ok({ items: [], next: "" });
      assert.equal(route.request().method(), "GET");
      assert.equal(url.searchParams.get("from"), dates.from);
      assert.equal(url.searchParams.get("to"), dates.to);
      requests.push(url.searchParams.get("format"));
      if (url.searchParams.get("format") === "csv") {
        return route.fulfill({ contentType: "text/csv; charset=utf-8", body: csv });
      }
      if (rejectNext) {
        rejectNext = false;
        return route.fulfill({ status: 503, json: { code: "BILLING_UNAVAILABLE", message: "对账暂不可用" } });
      }
      return ok(report);
    });
    try {
      await page.goto(origin + "/admin/tenants");
      const reportTitle = page.getByText("平台财务对账", { exact: true });
      await reportTitle.waitFor();
      const card = page.locator(".n-card").filter({ has: reportTitle });
      assert.deepEqual(requests, []);
      await page.getByRole("textbox", { name: "开始日期（UTC）" }).fill(dates.from);
      await page.getByRole("textbox", { name: "结束日期（UTC）" }).fill(dates.to);
      const query = page.getByRole("button", { name: "查询对账报表" });
      const rejected = page.waitForResponse((response) => new URL(response.url()).pathname === endpoint && response.status() === 503);
      await query.click();
      await rejected;
      await card.locator(".n-alert").waitFor();
      await query.click();
      await card.locator(".n-alert").waitFor({ state: "hidden" });
      await page.getByText("9,007,199,254.740993 USD", { exact: true }).waitFor();
      const amount = page.getByText("2.50 EUR", { exact: true });
      await amount.waitFor();
      const amountBox = await amount.boundingBox();
      assert.ok(amountBox && amountBox.x + amountBox.width <= width + 1);
      if (process.env.SAKURA_RECONCILIATION_TEST_OUTPUT) {
        await page.screenshot({
          path: join(process.env.SAKURA_RECONCILIATION_TEST_OUTPUT, `platform-reconciliation-${width}.png`),
          fullPage: true,
        });
      }
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1));
      await card.getByText("钱包流水", { exact: true }).click();
      await page.getByText("注销留存", { exact: true }).waitFor();
      await page.getByText("-0.30 USD", { exact: true }).waitFor();
      await card.getByText("支付调整", { exact: true }).click();
      await page.getByText("该日期范围内没有记录", { exact: true }).waitFor();
      const download = page.waitForEvent("download");
      await page.getByRole("button", { name: "下载 CSV" }).click();
      const file = await download;
      assert.equal(file.suggestedFilename(), "sakura-reconciliation-2026-03-08-2026-03-09.csv");
      assert.equal(await readFile(await file.path(), "utf8"), csv);
      assert.deepEqual(requests, [null, null, "csv"]);
      await page.getByText("登记线下订阅收款", { exact: true }).waitFor();
      console.log(`Platform reconciliation passed at ${width}px`);
    } finally {
      await page.close();
    }
  }
} finally {
  await browser?.close();
  await vite.close();
}
