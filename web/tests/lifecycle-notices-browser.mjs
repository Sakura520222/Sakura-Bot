import assert from "node:assert/strict";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { createServer } from "vite";

const root = fileURLToPath(new URL("../", import.meta.url));
const scratch = process.env.SAKURA_WEBUI_TEST_DIR;
const vite = await createServer({
  root,
  ...(scratch ? { cacheDir: join(scratch, "notices-vite") } : {}),
  server: { host: "127.0.0.1", port: 0 },
  logLevel: "error",
});
let browser;
try {
  await vite.listen();
  const origin = "http://127.0.0.1:" + vite.httpServer.address().port;
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  const page = await browser.newPage({ viewport: { width: 1440, height: 1000 }, locale: "zh-CN" });
  await page.clock.install({ time: new Date("2026-11-28T12:00:00Z") });
  await page.addInitScript(() => localStorage.setItem("sakura_bot_locale", "zh-CN"));
  const tenant = "b".repeat(32);
  const noticePath = "/api/v1/tenant/lifecycle/notices";
  const deadline = Date.parse("2026-12-05T12:00:00Z") / 1000;
  const alpha = { tenant_id: "a".repeat(32), tenant_name: "另一租户", status: "cooling", deadline };
  const long = { tenant_id: "c".repeat(32), tenant_name: "LongTenantFixture".repeat(7), status: "deleting", deadline };
  const session = {
    authenticated: true, user_id: "member", tenant_id: tenant, roles: ["analyst"],
    csrf_token: "fixture", tenant_lifecycle_available: true, tenant_closing: false,
    deploy_mode: "saas", local_auth_ready: true,
  };
  let items = [];
  let noticeStatus = 200;
  let refreshCalls = 0;
  let hold = null;
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(err.message));
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== origin) return route.abort();
    if (!url.pathname.startsWith("/api/")) return route.continue();
    if (url.pathname === noticePath) {
      if (hold) await hold;
      return route.fulfill({
        status: noticeStatus,
        json: noticeStatus === 200 ? { code: "OK", data: { items } } : { code: "FIXTURE_ERROR" },
      });
    }
    if (url.pathname === "/api/v1/auth/refresh") refreshCalls++;
    const data = {
      "/api/health/ready": { status: "ready" },
      "/api/v1/auth/session": session,
      "/api/v1/team/me": { memberships: [{ tenant_id: tenant, name: "当前租户", role: "analyst" }], invitations: [] },
      "/api/v1/team": { members: [], invitations: [], events: [] },
      "/api/v1/communities": { items: [], community_roles: {} },
      "/api/v1/tenant/lifecycle": { status: "active", owner: false },
    }[url.pathname] ?? {};
    return route.fulfill({ json: { code: "OK", data } });
  });

  const alert = page.locator('#admin-content > [role="status"] > .n-alert');
  const noticeResponse = () => page.waitForResponse((res) => new URL(res.url()).pathname === noticePath);
  const advance = async () => {
    const response = noticeResponse();
    await page.clock.fastForward(30_000);
    await response;
  };
  await Promise.all([noticeResponse(), page.goto(origin + "/team")]);
  await alert.waitFor({ state: "hidden" });
  items = [alpha, long];
  await advance();
  await alert.getByText(/另一租户.*已申请注销/).waitFor();
  assert.match(await alert.innerText(), /冷静期截止时间为/);
  assert.match(await alert.innerText(), /正在清理数据/);
  const contrast = await alert.evaluate((element) => {
    const luminance = (color) => {
      const [r, g, b] = color.match(/\d+(?:\.\d+)?/g).map(Number).map((value) => {
        const channel = value / 255;
        return channel <= 0.04045 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    const text = luminance(getComputedStyle(element.querySelector(".lifecycle-notice")).color);
    const background = luminance(getComputedStyle(element).backgroundColor);
    return (Math.max(text, background) + 0.05) / (Math.min(text, background) + 0.05);
  });
  assert.ok(contrast >= 4.5, "warning body text must retain readable contrast");
  const link = alert.getByRole("link");
  await link.focus();
  assert.equal(await link.evaluate((el) => el === document.activeElement), true);
  assert.equal(await link.getAttribute("href"), "/team");
  if (scratch) await alert.screenshot({ path: join(scratch, "notice-desktop.png") });
  await page.setViewportSize({ width: 390, height: 844 });
  assert.equal(await alert.evaluate((el) => el.scrollWidth <= el.clientWidth + 1), true);
  const box = await alert.boundingBox();
  assert.ok(box.x >= 0 && box.x + box.width <= 390, "warning must stay inside the mobile viewport");
  if (scratch) await alert.screenshot({ path: join(scratch, "notice-mobile.png") });

  noticeStatus = 503;
  await advance();
  assert.match(await alert.innerText(), /另一租户/);
  noticeStatus = 200;
  items = [];
  await advance();
  await alert.waitFor({ state: "hidden" });
  items = [alpha];
  await advance();
  await alert.waitFor({ state: "visible" });
  noticeStatus = 401;
  await advance();
  await alert.waitFor({ state: "hidden" });
  assert.equal(refreshCalls, 0);
  assert.equal(new URL(page.url()).pathname, "/team");

  noticeStatus = 200;
  items = [];
  session.tenant_closing = true;
  let release;
  hold = new Promise((resolve) => { release = resolve; });
  await page.reload();
  await alert.getByText(/此租户已进入注销流程/).waitFor();
  release();
  hold = null;
  await alert.waitFor({ state: "hidden" });
  assert.deepEqual(pageErrors, []);
  console.log("lifecycle_notices_live_refresh_and_responsive_alerts=passed");
} finally {
  await browser?.close();
  await vite.close();
}
