import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { createServer } from "vite";
const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await createServer({
  root,
  cacheDir: root + "/../bin/role-vite-cache",
  server: { host: "127.0.0.1", port: 0 },
  logLevel: "error",
});
const cid = "1".repeat(32),
  uid = "2".repeat(32),
  rid = "3".repeat(32),
  gid = "4".repeat(32),
  sid = "5".repeat(32);
const tenant = "Tenant fixture",
  member = {
    user_id: uid,
    role: "analyst",
    username: "alex",
    display_name: "Alex Nguyen",
    community_ids: [cid],
  };
const model = {
  catalog: [
    "wiki.draft.edit",
    "wiki.draft.review",
    "community.media.read",
    "community.media.upload",
  ],
  roles: [],
  grants: [],
  events: [],
};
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
  async function userPage(owner) {
    const page = await browser.newPage({
      viewport: { width: 390, height: 844 },
      locale: "zh-CN",
    });
    await page.route("**/*", async (route) => {
      const req = route.request(),
        url = new URL(req.url()),
        p = url.pathname,
        m = req.method();
      if (url.origin !== origin) return route.abort();
      if (!p.startsWith("/api/")) return route.continue();
      const ok = (data) => route.fulfill({ json: { data, code: "OK" } });
      if (p === "/api/v1/auth/session")
        return ok({
          authenticated: true,
          business_roles_available: true,
          csrf_token: "fixture",
          tenant_id: "tenant",
          user_id: owner ? "owner" : uid,
          username: owner ? "owner" : "alex",
          roles: owner ? ["tenant_owner"] : ["analyst"],
          legacy_admin_access: false,
          deploy_mode: "saas",
          wiki_spaces_available: true,
          https: true,
          is_platform_owner: false,
        });
      if (p === "/api/v1/team/me")
        return ok({
          memberships: [
            {
              tenant_id: "tenant",
              name: tenant,
              role: owner ? "tenant_owner" : "analyst",
            },
          ],
          invitations: [],
        });
      if (p === "/api/v1/team")
        return ok({ members: [member], invitations: [], events: [] });
      if (p === "/api/v1/communities")
        return ok({
          items: [{ id: cid, name: "Field group" }],
          community_roles: {},
        });
      if (p === "/api/v1/team/business-roles") {
        assert.ok(owner);
        if (m === "POST") {
          const d = req.postDataJSON();
          assert.deepEqual(d.permissions, ["wiki.draft.edit"]);
          model.roles.push({
            id: rid,
            name: d.name,
            permissions: d.permissions,
            enabled: true,
            version: 1,
          });
          return ok(model.roles[0]);
        }
        return ok(model);
      }
      if (p === "/api/v1/team/business-grants" && m === "POST") {
        const body = req.postDataJSON();
        assert.ok(owner);
        assert.equal(body.community_id, cid);
        assert.equal(body.user_id, uid);
        assert.equal(body.role_id, rid);
        assert.ok(body.expires_at_ms > Date.now());
        const g = { ...body, id: gid, version: 1, state: "active" };
        model.grants = [g];
        model.events.unshift({
          id: "e1",
          at_ms: Date.now(),
          action: "grant.assign",
          actor_id: "owner",
          role_id: rid,
          user_id: uid,
          community_id: cid,
          details: { expires_at_ms: g.expires_at_ms },
        });
        return ok(g);
      }
      if (p === "/api/v1/team/business-grants/" + gid && m === "DELETE") {
        assert.ok(owner);
        assert.equal(req.postDataJSON().version, 1);
        model.grants[0].state = "revoked";
        model.grants[0].version++;
        model.events.unshift({
          id: "e2",
          at_ms: Date.now(),
          action: "grant.revoke",
          actor_id: "owner",
          role_id: rid,
          user_id: uid,
          community_id: cid,
          details: { version: 2 },
        });
        return ok(true);
      }
      if (p.endsWith("/business-permissions"))
        return ok(
          !owner && model.grants[0]?.state === "active"
            ? ["wiki.draft.edit"]
            : [],
        );
      if (p.endsWith("/wiki-spaces"))
        return ok([
          {
            id: sid,
            community_id: cid,
            slug: "fixture",
            name: "Team handbook",
            version: 1,
            enabled: false,
          },
        ]);
      if (p.endsWith("/revisions") || p.endsWith("/publications"))
        return ok([]);
      if (p.endsWith("/managed-chats")) return ok({ items: [] });
      if (p.includes("/read"))
        return route.fulfill({ status: 404, json: { code: "WIKI_NOT_FOUND" } });
      return ok({});
    });
    return page;
  }
  const owner = await userPage(true),
    reader = await userPage(false);
  await owner.goto(origin + "/team");
  await owner
    .getByRole("button", { name: "创建业务角色", exact: true })
    .click();
  const modal = owner.locator(".n-modal");
  await modal.getByRole("textbox").fill("Field editors");
  await modal
    .getByText("查看 Wiki 来源和草稿、创建修订", { exact: true })
    .click();
  await modal.getByRole("button", { name: "保存设置" }).click();
  await owner.getByText("Field editors", { exact: true }).waitFor();
  await owner.locator(".n-tabs-tab").filter({ hasText: "成员授权" }).click();
  await owner.getByRole("button", { name: "授予权限", exact: true }).click();
  const choose = async (label, value) => {
    await modal
      .locator(".n-form-item")
      .filter({ has: owner.locator(".n-form-item-label", { hasText: label }) })
      .locator(".n-base-selection")
      .click();
    await owner
      .locator(".n-base-select-option")
      .filter({ hasText: value })
      .first()
      .click();
  };
  await choose("目标成员", "Alex Nguyen");
  await choose("社区范围", "Field group");
  await modal.getByRole("button", { name: "授予权限", exact: true }).click();
  await owner
    .getByText("Alex Nguyen · Field editors", { exact: true })
    .waitFor();
  await reader.goto(origin + "/knowledge/spaces");
  await reader.locator(".n-tabs-tab").filter({ hasText: "编辑与发布" }).click();
  await reader
    .getByRole("button", { name: "保存新草稿", exact: true })
    .waitFor();
  assert.equal(
    await reader.locator(".n-tabs-tab").filter({ hasText: "空间设置" }).count(),
    0,
  );
  await owner.getByRole("button", { name: "撤销授权", exact: true }).click();
  await owner.locator(".n-popconfirm__action button").last().click();
  await owner.locator(".n-tabs-tab").filter({ hasText: "授权审计" }).click();
  await owner.getByText("撤销授权 · Field editors", { exact: true }).waitFor();
  await reader.reload();
  await reader.getByText("Team handbook", { exact: true }).first().waitFor();
  assert.equal(
    await reader
      .locator(".n-tabs-tab")
      .filter({ hasText: "编辑与发布" })
      .count(),
    0,
  );
  assert.ok(
    await owner.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  );
  console.log(
    "Business role creation, scoped timed grant, editorial access, revocation and audit passed at 390px.",
  );
} finally {
  if (browser) await browser.close();
  await vite.close();
}
