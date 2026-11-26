import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { createServer } from "vite";
import { chromium } from "playwright-core";

const root = fileURLToPath(new URL("../", import.meta.url));
const vite = await createServer({
  root,
  cacheDir: root + "/../bin/wiki-vite-cache",
  server: { host: "127.0.0.1", port: 0 },
  logLevel: "error",
});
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
  const ctx = await browser.newContext({
    locale: "zh-CN",
    viewport: { width: 390, height: 844 },
  });
  const page = await ctx.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  const cid = "1".repeat(32),
    sid = "2".repeat(32),
    asset = "3".repeat(32),
    rid = "4".repeat(32),
    secondAsset = "5".repeat(32);
  const base = "/api/v1/communities/" + cid + "/wiki-spaces",
    spaceBase = base + "/" + sid;
  const source = {
    asset_id: asset,
    message_id: 101,
    revision: 1,
    source_epoch: 0,
    grant_version: 1,
    text: "A fixture quotation",
  };
  const secondSource = {
    ...source,
    asset_id: secondAsset,
    text: "A second channel viewpoint",
  };
  let role = "tenant_owner",
    space,
    grant,
    secondGrant,
    revision,
    approved = false,
    published = false;
  await ctx.route("**/*", async (route) => {
    const req = route.request(),
      url = new URL(req.url()),
      p = url.pathname,
      m = req.method();
    if (url.origin !== origin) return route.abort();
    if (p === "/_wiki/session") return route.fulfill({json:{enabled:false}});
    if (!p.startsWith("/api/")) return route.continue();
    const ok = (data) => route.fulfill({ json: { code: "OK", data } }),
      raw = (data) => route.fulfill({ json: data }),
      deny = (status = 404) =>
        route.fulfill({ status, json: { code: "UNAVAILABLE" } });
    if (p === "/api/v1/auth/session")
      return ok({
        authenticated: true,
        roles: [role],
        user_id: role,
        tenant_id: "workspace",
        community_id: cid,
        csrf_token: "fixture",
        legacy_admin_access: false,
        is_platform_owner: false,
        wiki_spaces_available: true,
        deploy_mode: "saas",
        https: true,
      });
    if (p === "/api/v1/communities")
      return ok({
        items: [{ id: cid, name: "Fixture community" }],
        community_roles: {},
      });
    if (p.endsWith("/managed-chats"))
      return ok({
        items: [
          {
            id: asset,
            title: "Archive source",
            telegram_chat_id: -100123,
            chat_type: "channel",
          },
          {
            id: secondAsset,
            title: "Second archive",
            telegram_chat_id: -100124,
            chat_type: "channel",
          },
        ],
      });
    if (p === "/api/v1/team") return ok({ members: [] });
    if (p === base) {
      if (m === "POST") {
        space = {
          ...req.postDataJSON(),
          id: sid,
          community_id: cid,
          version: 1,
          enabled: false,
          current: "",
          public_current: "",
        };
        return ok(space);
      }
      return ok(space ? [space] : []);
    }
    if (p === spaceBase && m === "PUT") {
      Object.assign(space, req.postDataJSON(), { version: space.version + 1 });
      return ok(space);
    }
    if (p === spaceBase + "/readers") return ok([]);
    if (p === spaceBase + "/grants") return ok([grant, secondGrant].filter(Boolean));
    if (p === spaceBase + "/grants/" + asset) {
      grant = { ...req.postDataJSON(), asset_id: asset, version: 1 };
      return ok(grant);
    }
    if (p === spaceBase + "/sources/" + asset)
      return ok(grant?.enabled ? [source] : []);
    if (p === spaceBase + "/grants/" + secondAsset) {
      secondGrant = { ...req.postDataJSON(), asset_id: secondAsset, version: 1 };
      return ok(secondGrant);
    }
    if (p === spaceBase + "/sources/" + secondAsset)
      return ok(secondGrant?.enabled ? [secondSource] : []);
    if (p === spaceBase + "/revisions" && m === "POST") {
      const d = req.postDataJSON();
      assert.equal(d.evidence[0].asset_id, asset);
      assert.equal(d.evidence[1].asset_id, secondAsset);
      assert.deepEqual(d.graph, [
        { kind: "event", label: "Fixture event", date: "2026-04-02", evidence: 2 },
      ]);
      revision = { ...d, id: rid, status: "draft", author_id: "tenant_owner" };
      return ok(revision);
    }
    if (p === spaceBase + "/revisions") return ok(revision ? [revision] : []);
    if (p === spaceBase + "/revisions/" + rid + "/review") {
      assert.equal(role, "moderator");
      approved = req.postDataJSON().approve;
      revision.status = "approved";
      return ok(true);
    }
    if (p === spaceBase + "/publications") {
      if (m === "POST") {
        assert.ok(approved && space.enabled && grant.public && secondGrant.public);
        assert.deepEqual(req.postDataJSON().revisions, [rid]);
        published = true;
        space.current = "edition";
        space.public_current = "edition";
        space.version++;
        return ok({ id: "edition" });
      }
      return ok([]);
    }
    const priv = p.startsWith(spaceBase + "/read"),
      pub = p.startsWith("/api/public/w/handbook");
    if (priv || pub) {
      if (!published || !grant?.enabled) return deny();
      if (p.endsWith("/graph"))
        return raw({
          nodes: [{ title: revision.title, slug: revision.slug }],
          edges: [],
          ...(url.searchParams.get("topic") === revision.slug
            ? {
                topic: {
                  slug: revision.slug,
                  channels: revision.evidence.map((e, i) => ({
                    citations: [{ number: i + 1, published_at: 1775088000, excerpt: e.excerpt }],
                  })),
                  events: revision.graph,
                },
              }
            : {}),
        });
      if (p.endsWith("/pages/first-page"))
        return raw({
          title: revision.title,
          slug: revision.slug,
          markdown: revision.markdown,
          links: [],
          citations: revision.evidence.map((e, i) => ({
            label: "[" + (i + 1) + "]",
            anchor: "source-" + (i + 1),
            excerpt: e.excerpt,
          })),
        });
      return raw({
        name: space.name,
        slug: space.slug,
        pages: [{ title: revision.title, slug: revision.slug }],
      });
    }
    if (p.endsWith("/domain")) return ok({available:false});
    return ok({});
  });
  const field = (loc, label) =>
    loc
      .locator(".n-form-item")
      .filter({
        has: loc.page().locator(".n-form-item-label", { hasText: label }),
      });
  const tab = async (name) => {
    try {await page.locator(".n-tabs-tab").filter({hasText:name}).first().click({timeout:10000})}
    catch(err){throw new Error(String(err)+" "+await page.locator("body").innerText())}
  };
  const choose = async (picker, label) => {
    await picker.locator(".n-base-selection").click();
    await page
      .locator(".n-base-select-option:visible")
      .filter({ hasText: label })
      .first()
      .click();
  };
  await page.goto(origin + "/knowledge/spaces");
  await page.getByRole("button", { name: "创建空间", exact: true }).click();
  const modal = page.locator(".n-modal");
  await field(modal, "空间名称").getByRole("textbox").fill("Fixture handbook");
  await modal.getByPlaceholder("community-news").fill("handbook");
  await modal.getByRole("button", { name: "创建空间", exact: true }).click();
  await tab("空间设置");
  const sourceItem = page
    .locator(".n-list-item")
    .filter({ hasText: "Archive source" });
  await choose(sourceItem, "允许公开引用");
  await choose(page.locator(".n-list-item").filter({ hasText: "Second archive" }), "允许公开引用");
  await page.getByRole("switch", { name: "允许对外发布" }).click();
  await page.getByRole("button", { name: "保存设置" }).click();
  await tab("编辑与发布");
  const form = page.locator("form").filter({ hasText: "Markdown" }),
    textbox = (name) => field(form, name).getByRole("textbox");
  await textbox("页面标题").fill("First article");
  await form.getByPlaceholder("release-notes").fill("first-page");
  await textbox("Markdown").fill("Public article body");
  await choose(field(form, "归档来源"), "Archive source");
  await page.getByRole("checkbox", { name: "A fixture quotation" }).check();
  await form
    .getByPlaceholder("选填，须为原文中的连续文字。")
    .fill("A fixture quotation");
  await choose(field(form, "归档来源"), "Second archive");
  await page.getByRole("checkbox", { name: "A second channel viewpoint" }).check();
  await form.getByPlaceholder("选填，须为原文中的连续文字。").last().fill("A second channel viewpoint");
  const graphEditor = field(form, "知识图谱");
  await graphEditor.locator(".n-dynamic-input button").click();
  await choose(graphEditor.locator(".n-select").first(), "事件");
  await graphEditor.getByRole("textbox", { name: "名称" }).fill("Fixture event");
  await graphEditor.getByRole("textbox", { name: "事件日期（YYYY-MM-DD）" }).fill("2026-04-02");
  await choose(graphEditor.locator(".n-select").last(), "A second channel viewpoint");
  await form.getByRole("button", { name: "保存新草稿" }).click();
  await page.getByText("First article · 待审校", { exact: true }).waitFor();
  role = "moderator";
  await page.reload();
  await tab("编辑与发布");
  await page.getByText("First article · 待审校", { exact: true }).click();
  await page.getByText("Fixture event · 2026-04-02 [2]", { exact: true }).waitFor();
  await page.getByRole("button", { name: "通过审校", exact: true }).click();
  await page.getByText("First article · 已通过", { exact: true }).waitFor();
  role = "tenant_owner";
  await page.reload();
  await tab("编辑与发布");
  await choose(
    field(page.locator("section.space-workbench"), "完整发布清单"),
    "First article",
  );
  await page.keyboard.press("Escape");
  await page.getByRole("button", { name: "发布版本", exact: true }).click();
  await Promise.all([
    page.waitForResponse(
      (r) => r.url() === origin + base && r.request().method() === "GET",
    ),
    page.locator(".n-popconfirm__action button").last().click(),
  ]);
  assert.ok(published);
  await page.goto(origin + "/w/handbook");
  const graphPicker = page.locator(".n-select[aria-label='选择话题']");
  await graphPicker.locator(".n-base-selection").click();
  await page.keyboard.press("ArrowDown");
  await page.keyboard.press("Enter");
  await page.getByRole("heading", { name: "事件时间轴" }).waitFor();
  const comparison = page.locator("section").filter({
    has: page.getByRole("heading", { name: "来源对照" }),
  });
  await comparison.getByText("A second channel viewpoint").waitFor();
  const cards = comparison.locator(".n-card");
  const mobile = await cards.evaluateAll((nodes) => nodes.map((node) => node.getBoundingClientRect().y));
  assert.equal(mobile.length, 2);
  assert.ok(mobile[1] > mobile[0]);
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.waitForFunction(() => {
    const cards = Array.from(document.querySelectorAll(".space-reader .n-grid .n-card"));
    return cards.length === 2 && cards[1].getBoundingClientRect().x > cards[0].getBoundingClientRect().x;
  });
  await page.getByRole("button", { name: "Fixture event" }).click();
  await page.getByRole("heading", { name: "First article" }).waitFor();
  assert.equal(new URL(page.url()).hash, "#source-2");
  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator("#source-1").filter({hasText:"A fixture quotation"}).waitFor();
  await page.locator("#source-1 a").click();
  assert.equal(new URL(page.url()).hash,"#source-1");
  assert.ok(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  );
  grant.enabled = false;
  await page.reload();
  await page
    .getByText("页面未发布、已撤回，或当前无权访问。", { exact: true })
    .waitFor();
  assert.equal(
    await page.getByText("Public article body", { exact: true }).count(),
    0,
  );
  assert.deepEqual(errors, []);
  console.log(
    "Wiki creation, independent review, graph keyboard navigation, responsive source comparison and revocation passed.",
  );
} finally {
  if (browser) await browser.close();
  await vite.close();
}
