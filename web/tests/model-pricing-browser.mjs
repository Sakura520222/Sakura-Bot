import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { createServer } from "vite";
import { chromium } from "playwright-core";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await createServer({
  root,
  cacheDir: root + "/../bin/pricing-vite-test",
  server: { host: "127.0.0.1", port: 0 },
  logLevel: "error",
});
const unpriced = "upstream/reasoner",
  priced = "upstream/basic",
  rowID = "a".repeat(32);
const rate = (model, v, input = 1000000) => ({
  model,
  price_version: v,
  input_micros_per_1m: input,
  output_micros_per_1m: 2200000,
  cache_read_micros_per_1m: 0,
  cache_write_micros_per_1m: 0,
  reasoning_micros_per_1m: 0,
  context_window: 32768,
  min_reserve_micros: 5000,
});
const prices = new Map([[priced, rate(priced, "AUTO_INITIAL_PRIVATE")]]);
const quote = rate(priced, "AUTO_REVIEW_PRIVATE", 375000);
let browser;
try {
  await vite.listen();
  const origin = "http://127.0.0.1:" + vite.httpServer.address().port;
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH
      ? { executablePath: process.env.CHROME_PATH }
      : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  const requests = [],
    writes = [],
    decisions = [];
  let reviewPending = true;
  async function pageFor(owner) {
    const page = await browser.newPage({
      viewport: { width: 390, height: 844 },
      locale: "zh-CN",
    });
    await page.route("**/*", async (route) => {
      const req = route.request(),
        u = new URL(req.url()),
        p = u.pathname,
        m = req.method();
      if (u.origin !== origin) return route.abort();
      if (!p.startsWith("/api/")) return route.continue();
      requests.push({ owner, p, m });
      const ok = (data) => route.fulfill({ json: { code: "OK", data } });
      if (p === "/api/v1/auth/session")
        return ok({
          authenticated: true,
          is_platform_owner: owner,
          deploy_mode: "saas",
          legacy_admin_access: false,
          roles: [owner ? "platform_owner" : "tenant_owner"],
          csrf_token: "fixture",
          tenant_id: "test",
          username: "fixture",
          https: true,
        });
      if (p === "/api/ai/providers") {
        assert.ok(owner);
        const r = { provider_id: "p", model_id: priced };
        return route.fulfill({
          json: {
            success: true,
            data: {
              version: 2,
              revision: "fixture",
              vision: { enabled: false, ocr: true, description: true },
              providers: {
                p: {
                  name: "Fixture Provider",
                  provider: "openai",
                  base_url: "https://example.test/v1",
                  api_key_set: true,
                  models: {
                    [priced]: { name: "Basic", supports_vision: false },
                    [unpriced]: { name: "Reasoner", supports_vision: false },
                  },
                },
              },
              routing: { summary: r, assistant: r },
              effective: { summary: r, assistant: r },
              legacy_revision: "legacy",
            },
          },
        });
      }
      if (p.endsWith("/byok/credentials"))
        return ok({ items: [], deploy_mode: "saas" });
      if (p === "/api/v1/admin/model-prices/catalog") {
        assert.ok(owner);
        return ok({
          items: [
            {
              model: priced,
              sources: ["Fixture Provider"],
              purposes: ["summary"],
            },
            { model: unpriced, sources: ["Fixture Provider"], purposes: [] },
          ],
        });
      }
      if (p === "/api/v1/admin/model-prices" && m === "GET") {
        assert.ok(owner);
        return ok({ configured_model: priced, items: [...prices.values()] });
      }
      if (p === "/api/v1/admin/model-prices" && m === "POST") {
        assert.ok(owner);
        const value = req.postDataJSON();
        const current = prices.get(value.model),
          h = req.headers();
        assert.ok(h["idempotency-key"]);
        assert.equal(value.model, unpriced);
        assert.equal("price_version" in value, false);
        assert.equal(
          current ? h["if-match"] : h["if-none-match"],
          current ? '"' + current.price_version + '"' : "*",
        );
        writes.push(value);
        const updated = {
          ...value,
          price_version: "AUTO_SAVED_PRIVATE_" + writes.length,
        };
        prices.set(value.model, updated);
        return ok(updated);
      }
      if (p === "/api/v1/admin/inference-reviews")
        return ok({
          next: "",
          items: reviewPending
            ? [
                {
                  id: rowID,
                  model: priced,
                  tenant_id: "tenant-fixture",
                  billing_mode: "platform",
                  needs_price_version: true,
                  created_at: "2026-01-15 03:20:00",
                },
              ]
            : [],
        });
      if (p === "/api/v1/admin/inference-reviews/" + rowID + "/prices")
        return ok({ items: [{ ...quote, created_at: "2026-01-10 12:00:00" }] });
      if (p === "/api/v1/admin/inference-reviews/" + rowID && m === "POST") {
        decisions.push(req.postDataJSON());
        reviewPending = false;
        return ok({ id: rowID });
      }
      return ok({ items: [] });
    });
    return page;
  }
  const admin = await pageFor(true);
  await admin.goto(origin + "/ai/models");
  const modelCard = admin
    .locator(".n-card")
    .filter({
      has: admin.locator(".n-card-header__main", { hasText: unpriced }),
    })
    .last();
  await modelCard
    .getByRole("button", { name: "设置售价", exact: true })
    .click();
  await admin.waitForURL(
    (u) =>
      u.pathname === "/admin/pricing" &&
      u.searchParams.get("model") === unpriced,
  );
  await admin
    .getByText("尚未定价。请输入每百万 Token 的输入价和输出价。", {
      exact: true,
    })
    .waitFor();
  const field = (root, label) =>
    root
      .locator(".n-form-item")
      .filter({
        has: root.page().locator(".n-form-item-label", { hasText: label }),
      });
  const editor = admin.locator("form").first();
  const fill = async (f, v) => {
    const input = f.locator("input").first();
    await input.fill(v);
    await input.press("Tab");
  };
  await fill(field(editor, "输入单价"), "1.5");
  await fill(field(editor, "输出单价"), "2.5");
  await admin.getByRole("button", { name: "保存售价", exact: true }).click();
  await admin
    .getByText("已定价。修改后的售价适用于之后受理的请求。", { exact: true })
    .waitFor();
  assert.equal(writes[0].input_micros_per_1m, 1500000);
  assert.equal(writes[0].output_micros_per_1m, 2500000);
  await fill(field(editor, "输入单价"), "1.75");
  await Promise.all([
    admin.waitForResponse(
      (r) =>
        r.url() === origin + "/api/v1/admin/model-prices" &&
        r.request().method() === "POST",
    ),
    admin.getByRole("button", { name: "保存售价", exact: true }).click(),
  ]);
  assert.equal(writes[1].input_micros_per_1m, 1750000);
  assert.ok(
    requests.some((q) => q.p === "/api/v1/admin/billing/payment-reviews"),
  );
  await admin.getByRole("button", { name: "核对", exact: true }).click();
  const modal = admin.locator(".n-modal");
  await field(modal, "处理方式").locator(".n-base-selection").click();
  await admin
    .locator(".n-base-select-option")
    .filter({ hasText: "按确认用量结算" })
    .click();
  await field(modal, "请求受理时的售价").locator(".n-base-selection").click();
  await admin
    .locator(".n-base-select-option")
    .filter({ hasText: "$0.3750" })
    .click();
  await modal.getByPlaceholder("INV-2026-001").fill("Invoice-24");
  const counts = modal.locator(".counts .n-input-number input");
  await counts.nth(0).fill("8");
  await counts.nth(0).press("Tab");
  await counts.nth(1).fill("4");
  await counts.nth(1).press("Tab");
  assert.ok(!(await admin.locator("body").innerText()).includes("AUTO_"));
  await modal.getByRole("button", { name: "确认处理", exact: true }).click();
  await modal.waitFor({ state: "detached" });
  assert.equal(decisions[0].price_version, quote.price_version);
  assert.equal(decisions[0].evidence_ref, "Invoice-24");
  const tenant = await pageFor(false);
  await tenant.goto(origin + "/ai/models");
  await tenant
    .getByText("BYOK 自有密钥托管", { exact: true })
    .waitFor({ state: "attached" });
  assert.equal(
    await tenant.getByRole("button", { name: "设置售价" }).count(),
    0,
  );
  await tenant.goto(origin + "/admin/pricing");
  await tenant.waitForURL((u) => u.pathname !== "/admin/pricing");
  assert.ok(
    !requests.some(
      (q) =>
        !q.owner &&
        (q.p === "/api/ai/providers" || q.p.includes("/admin/model-prices")),
    ),
  );
  assert.ok(
    await admin.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  );
  console.log(
    "Configured model shortcut, unpriced and current rate editing, historical fee review and tenant isolation passed at 390px.",
  );
} finally {
  if (browser) await browser.close();
  await vite.close();
}
