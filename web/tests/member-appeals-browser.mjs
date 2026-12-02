import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { createServer } from "vite";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await createServer({
  root,
  cacheDir: root + "/../bin/member-appeals-vite",
  server: { host: "127.0.0.1", port: 0 },
  logLevel: "error",
});
const community = "1".repeat(32);
const group = "2".repeat(32);
const directoryPath = "/api/v1/communities/" + community + "/managed-chats";
const appealsPath = directoryPath + "/" + group + "/guard/appeals";
const appealLink = "https://t.me/SakuraGuardBot?start=managed_appeal_" + group;
const pendingID = "3".repeat(32);
const receiptID = "4".repeat(32);
const openStatuses = { pending: "待审核", need_info: "待补材料", executing: "正在执行" };
const resolvedStatuses = { approved: "已通过", rejected: "已驳回", superseded: "原案件已变更" };
const reason = "核对群记录后通过。";
const rejectedReason = "现有申诉材料无法核实。";
let browser;

try {
  await vite.listen();
  const origin = "http://127.0.0.1:" + vite.httpServer.address().port;
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  for (const width of [1366, 390]) {
    const page = await browser.newPage({ viewport: { width, height: 844 }, locale: "zh-CN" });
    let providedLink = appealLink;
    let receiptPolls = 0;
    await page.addInitScript(() => {
      Object.defineProperty(navigator, "clipboard", {
        value: { writeText: async (text) => { window.copiedAppealLink = text; } },
      });
    });
    await page.route("**/*", async (route) => {
      const url = new URL(route.request().url());
      const path = url.pathname;
      if (url.origin !== origin) return route.abort();
      if (!path.startsWith("/api/")) return route.continue();
      const ok = (data) => route.fulfill({ json: { code: "OK", data } });
      if (path === "/api/v1/auth/session") return ok({
        authenticated: true, tenant_id: "tenant", user_id: "owner",
        roles: ["tenant_owner"], csrf_token: "fixture", deploy_mode: "saas", https: true,
      });
      if (path === "/api/v1/communities") return ok({
        items: [{ id: community, name: "Community fixture" }], managed_guard_available: true,
      });
      if (path === directoryPath) return ok({
        items: [{ id: group, title: "Group fixture", telegram_chat_id: -10012345, chat_type: "supergroup" }],
      });
      if (path === appealsPath + "/" + pendingID + "/decision") {
        assert.equal(route.request().method(), "POST");
        const decision = route.request().postDataJSON();
        assert.equal(decision.action, "reject");
        assert.equal(decision.reason, rejectedReason);
        assert.equal(decision.revision, 1);
        assert.match(decision.request_key, /^[a-f0-9]{32}$/);
        return route.fulfill({ status: 202, json: { code: "OK", data: { id: receiptID, status: "pending" } } });
      }
      if (path === appealsPath + "/" + pendingID + "/requests/" + receiptID) {
        return ok(++receiptPolls === 1
          ? { id: receiptID, status: "pending", appeal_status: "executing" }
          : { id: receiptID, status: "done", appeal_status: "rejected", decision_reason: rejectedReason });
      }
      if (path === appealsPath) {
        const statuses = url.searchParams.get("resolved") === "true" ? resolvedStatuses : openStatuses;
        const items = Object.keys(statuses).map((status, index) => ({
          id: status === "pending" ? pendingID : String(index + 5).repeat(32),
          user_id: String(1000 + index), status, revision: 1, evidence: [],
          decision_reason: status === "approved" ? reason : undefined,
        })).filter((item) => item.status !== "pending" || receiptPolls < 2);
        return ok({ items, has_more: false, linked_telegram: true, appeal_url: providedLink });
      }
      return ok({ items: [] });
    });

    await page.goto(origin + "/members?tab=appeals");
    for (const label of Object.values(openStatuses)) await page.getByText(label, { exact: true }).waitFor();
    const input = page.getByRole("textbox", { name: "申诉链接" });
    assert.equal(await input.inputValue(), appealLink);
    assert.equal(await input.getAttribute("readonly"), "");
    const anchor = page.getByRole("link", { name: "打开 Telegram", exact: true });
    assert.equal(await anchor.getAttribute("href"), appealLink);
    assert.equal(await anchor.getAttribute("rel"), "noopener noreferrer");
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true);
    await page.getByRole("button", { name: "复制链接", exact: true }).click();
    await page.getByText("已复制申诉链接", { exact: true }).waitFor();
    assert.equal(await page.evaluate(() => window.copiedAppealLink), appealLink);

    const pending = page.locator(".n-list-item").filter({ hasText: "待审核" });
    await pending.getByRole("button", { name: "查看", exact: true }).click();
    const dialog = page.locator(".n-modal");
    await dialog.locator(".n-base-selection").click();
    await page.locator(".n-base-select-option").filter({ hasText: "驳回" }).click();
    await dialog.getByRole("textbox").fill(rejectedReason);
    await dialog.getByRole("button", { name: "提交决定", exact: true }).click();
    await dialog.getByText("正在执行", { exact: true }).waitFor();
    await dialog.getByText("已驳回", { exact: true }).waitFor();
    await dialog.getByText(rejectedReason, { exact: true }).waitFor();
    await dialog.getByRole("button", { name: "关闭", exact: true }).click();

    await page.getByText("已处理", { exact: true }).click();
    for (const label of Object.values(resolvedStatuses)) await page.getByText(label, { exact: true }).waitFor();
    const approved = page.locator(".n-list-item").filter({ hasText: "已通过" });
    await approved.getByRole("button", { name: "查看", exact: true }).click();
    await dialog.getByText(reason, { exact: true }).waitFor();
    assert.equal(await dialog.getByRole("button", { name: "提交决定", exact: true }).count(), 0);
    await dialog.getByRole("button", { name: "关闭", exact: true }).click();

    for (const link of [undefined, "https://t.me.evil.example/SakuraGuardBot?start=appeal_group", "https://t.me/SakuraGuardBot?start=appeal_group&start=other"]) {
      providedLink = link;
      await Promise.all([
        page.waitForResponse((response) => new URL(response.url()).pathname === appealsPath),
        page.getByRole("button", { name: "重新加载", exact: true }).click(),
      ]);
      await input.waitFor({ state: "detached" });
      assert.equal(await anchor.count(), 0);
      await page.getByText("已通过", { exact: true }).waitFor();
    }
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true);
    await page.close();
  }
  console.log("Member appeals browser flow passed at 1366px and 390px");
} finally {
  await browser?.close();
  await vite.close();
}
