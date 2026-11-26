import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { createServer } from "vite";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await createServer({
  root,
  cacheDir: root + "/../bin/guard-list-vite",
  server: { host: "127.0.0.1", port: 0 },
  logLevel: "error",
});
const cid = "1".repeat(32),
  gid = "2".repeat(32),
  path = "/api/v1/communities/" + cid + "/managed-chats/" + gid + "/guard";
const first = "4300123456789001",
  last = "4503599627370496",
  additional = "4300123456789002",
  exempt = "7001";
const subjects = { block: [first, additional], exempt: [exempt] },
  writes = [],
  pages = [];
let role = "owner",
  saved,
  policy = { mode: "off", revision: 0, rules: [] },
  browser,
  denyNext = false;
try {
  await vite.listen();
  const origin = "http://127.0.0.1:" + vite.httpServer.address().port;
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH
      ? { executablePath: process.env.CHROME_PATH }
      : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  const page = await browser.newPage({
    viewport: { width: 390, height: 844 },
    locale: "zh-CN",
  });
  await page.route("**/*", async (route) => {
    const req = route.request(),
      url = new URL(req.url()),
      p = url.pathname;
    if (url.origin !== origin) return route.abort();
    if (!p.startsWith("/api/")) return route.continue();
    const ok = (data) => route.fulfill({ json: { code: "OK", data } }),
      deny = () => route.fulfill({ status: 403, json: { code: "FORBIDDEN" } });
    if (p === "/api/v1/auth/session")
      return ok({
        authenticated: true,
        tenant_id: "tenant",
        user_id: "owner",
        roles: ["tenant_owner"],
        legacy_admin_access: false,
        is_platform_owner: false,
        csrf_token: "fixture",
        deploy_mode: "saas",
        https: true,
      });
    if (p === "/api/v1/communities")
      return ok({
        items: [{ id: cid, name: "Community fixture" }],
        can_bind_chats: false,
        managed_guard_available: true,
      });
    if (p.endsWith("/managed-chats"))
      return ok({
        items: [
          {
            id: gid,
            title: "Group fixture",
            telegram_chat_id: -10012345,
            chat_type: "supergroup",
          },
        ],
      });
    if (p === path) {
      if (req.method() === "PUT") {
        saved = req.postDataJSON();
        policy = { ...saved, revision: policy.revision + 1 };
      }
      return ok(policy);
    }
    if (p.startsWith(path + "/subjects/")) {
      const [kind, user] = p.slice((path + "/subjects/").length).split("/");
      assert.ok(["block", "exempt"].includes(kind));
      if (role === "none" || (kind === "block" && role !== "owner"))
        return deny();
      const canEdit = role === "owner" || role === "community_admin";
      if (req.method() === "PUT") {
        if (denyNext) {
          role = "moderator";
          denyNext = false;
          return deny();
        }
        if (!canEdit) return deny();
        const enabled = req.postDataJSON().enabled;
        writes.push([kind, user, enabled]);
        subjects[kind] = subjects[kind].filter((u) => u !== user);
        if (enabled) subjects[kind].push(user);
        return ok(true);
      }
      const after = url.searchParams.get("after") || "";
      pages.push([kind, after]);
      const list = subjects[kind],
        offset = after ? list.indexOf(after) + 1 : 0,
        users = list.slice(offset, offset + 1);
      return ok({
        users,
        next:
          list.length > offset + users.length
            ? users[users.length - 1]
            : undefined,
        can_edit: canEdit,
      });
    }
    return ok({ items: [] });
  });
  await page.goto(origin + "/communities");
  await page.getByRole("button", { name: "Sakura Guard", exact: true }).click();
  const dialog = page.locator(".n-modal");
  await dialog.locator(".n-base-selection").first().click();
  await page
    .locator(".n-base-select-option")
    .filter({ hasText: "仅记录" })
    .click();
  await Promise.all([
    page.waitForResponse(
      (r) => r.url() === origin + path && r.request().method() === "PUT",
    ),
    dialog.getByRole("button", { name: "保存策略", exact: true }).click(),
  ]);
  await page
    .getByText("未设置文本规则。Guard 仍会检查封禁和豁免名单。", {
      exact: true,
    })
    .waitFor();
  assert.equal(saved.mode, "observe");
  assert.deepEqual(saved.rules, []);
  await dialog.locator(".n-base-selection").first().click();
  await page.locator(".n-base-select-option").filter({hasText:"删除命中消息"}).click();
  await dialog.getByRole("button",{name:"添加规则",exact:true}).click();
  assert.equal(await dialog.getByRole("button",{name:"保存策略",exact:true}).isDisabled(),true);
  await dialog.getByRole("button",{name:"移除规则",exact:true}).click();
  await Promise.all([page.waitForResponse(r=>r.url()===origin+path&&r.request().method()==="PUT"),dialog.getByRole("button",{name:"保存策略",exact:true}).click()]);
  assert.equal(saved.mode,"delete");
  assert.deepEqual(saved.rules,[]);
  await dialog.locator(".n-tabs-tab").filter({ hasText: "名单" }).click();
  const block = dialog.getByRole("region", { name: "租户封禁名单" }),
    group = dialog.getByRole("region", { name: "本群豁免名单" });
  await block.getByText(first, { exact: true }).waitFor();
  await group.getByText(exempt, { exact: true }).waitFor();
  await block.getByRole("button", { name: "加载更多用户" }).click();
  await block.getByText(additional, { exact: true }).waitFor();
  assert.ok(pages.some(([k, id]) => k === "block" && id === first));
  const input = block.getByRole("textbox"),
    add = block.getByRole("button", { name: "添加用户", exact: true });
  for (const invalid of ["0", "-7", "4503599627370497", "9223372036854775808"]) {
    await input.fill(invalid);
    assert.equal(await add.isDisabled(), true);
  }
  await input.fill(last);
  await add.click();
  await page.locator(".n-popconfirm__action button").last().click();
  await page.getByText("已添加用户 " + last + "。", { exact: true }).waitFor();
  assert.deepEqual(writes[0], ["block", last, true]);
  await group.getByRole("button", { name: "移除用户 " + exempt }).click();
  await page.locator(".n-popconfirm__action button").last().click();
  await group.getByText("名单中暂无用户。", { exact: true }).waitFor();
  assert.deepEqual(writes[1], ["exempt", exempt, false]);
  role = "community_admin";
  await dialog.getByRole("button", { name: "重新加载" }).click();
  await block.waitFor({ state: "detached" });
  await group.getByRole("textbox").fill("7002");
  // The management cookie remains the same. The server has withdrawn edit
  // privileges, but still allows the moderator to view the group's exemptions.
  denyNext = true;
  await group.getByRole("button", { name: "添加用户", exact: true }).click();
  await page.locator(".n-popconfirm__action button").last().click();
  await group.getByRole("textbox").waitFor({ state: "detached" });
  await group.getByText("名单中暂无用户。", { exact: true }).waitFor();
  assert.equal(await group.getByRole("textbox").count(), 0);
  assert.equal(writes.length, 2);
  assert.equal(await dialog.getByText(first, { exact: true }).count(), 0);
  role = "none";
  await dialog.getByRole("button", { name: "重新加载" }).click();
  await dialog
    .getByText("当前账号没有可查看的名单。", { exact: true })
    .waitFor();
  assert.ok(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  );
  console.log(
    "Guard lists passed: empty policy, 52-bit Telegram ID boundary, pagination, edits, 403 visibility and moderator read-only at 390px.",
  );
} finally {
  if (browser) await browser.close();
  await vite.close();
}
