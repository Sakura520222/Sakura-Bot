import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

const web = fileURLToPath(new URL("../", import.meta.url));
const dist = path.resolve(process.env.WIKI_MESSAGE_SEARCH_DIST || path.join(web, "dist"));
const index = path.join(dist, "index.html");
assert.ok(fs.existsSync(index), `Missing WebUI fixture build: ${index}`);
const output = process.env.WIKI_RESULTS_DIR;
if (output) fs.mkdirSync(output, { recursive: true });

const channel = { id: "123", title: "频道测试夹具", username: "sakura_fixture", page_count: 1 };
const article = {
  id: "1".repeat(32), slug: "fixture", title: "仅知识条目搜索显示的结果", topic: "测试", kind: "Topic",
  channel_id: channel.id, channel_username: channel.username, channel_title: channel.title, url: "/wiki/123/page/fixture",
  updated_at: "2026-11-12T16:00:00Z", revision_id: "r1", publication_id: "v1", evidence_count: 1, excerpt: "知识条目测试摘要。",
};
const messagePath = "/api/public/channel-index/search";
const query = "流萤 #发布 @sakura_fixture";
const initialExcerpt = "首批公开消息正文";
const retriedExcerpt = "重试取得的公开消息正文";
const freshExcerpt = "返回页面后新取得的公开消息正文";
const publicMessage = (id, excerpt) => ({ title: channel.title, excerpt, url: `https://t.me/${channel.username}/${id}`, published_at: 1794499200 });
const articleQueries = [];
const messageQueries = [];
const contentTypes = {
  ".html": "text/html; charset=utf-8", ".js": "application/javascript", ".css": "text/css", ".json": "application/json",
  ".svg": "image/svg+xml", ".png": "image/png", ".woff2": "font/woff2",
};
const avatar = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aCXYAAAAASUVORK5CYII=", "base64");
const json = (response, data, status = 200) => {
  if (response.destroyed) return;
  response.writeHead(status, { "content-type": "application/json", "cache-control": "no-store" });
  response.end(JSON.stringify(data));
};

let releaseReactivation;
const reactivation = new Promise(resolve => { releaseReactivation = resolve; });
const server = http.createServer((request, response) => {
  const url = new URL(request.url, "http://localhost");
  switch (url.pathname) {
    case messagePath:
      messageQueries.push({ method: request.method, query: url.searchParams.get("q") });
      switch (messageQueries.length) {
        case 1:
          return json(response, { error: "unavailable" }, 503);
        case 2:
          return json(response, { partial: true, items: [
            publicMessage(41, initialExcerpt),
            { title: "禁止的协议", excerpt: "不应渲染此摘要", url: "javascript:void(0)", published_at: 1794499200 },
            { title: "伪造的域名", excerpt: "不应渲染此摘要", url: "https://t.me.example.invalid/sakura_fixture/42", published_at: 1794499200 },
          ] });
        case 3:
          return json(response, { partial: false, items: [publicMessage(43, retriedExcerpt)] });
        case 4:
          void reactivation.then(() => json(response, { partial: false, items: [publicMessage(44, freshExcerpt)] }));
          return;
        default:
          return json(response, { error: "unexpected message search request" }, 500);
      }
    case "/api/public/wiki/feed":
      articleQueries.push(url.searchParams.get("q") || "");
      return json(response, { items: [article], has_more: false, next_cursor: null, terms: [] });
    case "/api/public/wiki/news":
      return json(response, { items: [], has_more: false, next_cursor: null });
    case "/api/public/wiki/channels":
      return json(response, [channel]);
    case "/api/public/wiki/channels/123/avatar":
      response.writeHead(200, { "content-type": "image/png" });
      return response.end(avatar);
    case "/_wiki/session":
    case "/api/wiki/account/session":
      return json(response, { enabled: false, user: null, can_refresh: false, assistant_enabled: false });
    case "/api/v1/auth/session":
      return json(response, { code: "OK", data: { authenticated: false } });
  }
  if (url.pathname.startsWith("/api/")) return json(response, { error: "unsupported fixture route" }, 404);
  const candidate = path.resolve(dist, "." + url.pathname);
  if (!candidate.startsWith(dist + path.sep) && candidate !== dist) {
    response.writeHead(404);
    return response.end();
  }
  const filename = path.extname(candidate) && fs.existsSync(candidate) ? candidate : index;
  response.writeHead(200, { "content-type": contentTypes[path.extname(filename)] ?? "application/octet-stream" });
  fs.createReadStream(filename).pipe(response);
});
await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
const origin = `http://127.0.0.1:${server.address().port}`;

let browser;
try {
  browser = await chromium.launch({
    ...(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : {}),
    args: ["--disable-gpu", "--disable-background-networking"],
  });
  const context = await browser.newContext({ locale: "zh-CN", viewport: { width: 1440, height: 950 }, reducedMotion: "reduce" });
  await context.route("**/*", route => new URL(route.request().url()).origin === origin ? route.continue() : route.abort());
  const page = await context.newPage();
  page.setDefaultTimeout(7_000);
  const errors = [];
  page.on("pageerror", error => errors.push(error.message));
  const main = page.locator("#wiki-main");
  const scope = main.getByRole("navigation", { name: "搜索范围" });
  const results = main.getByRole("region", { name: "频道消息搜索结果" });
  const retry = results.getByRole("button", { name: "重试", exact: true });

  await page.goto(`${origin}/wiki`);
  await main.getByRole("heading", { name: "资讯", exact: true }).waitFor();
  await main.getByRole("link", { name: "搜索频道消息", exact: true }).click();
  await page.waitForURL(url => url.pathname === "/wiki/search" && url.searchParams.get("source") === "messages");
  await results.getByText("输入关键词搜索公开频道消息", { exact: true }).waitFor();
  assert.equal(messageQueries.length, 0, "entering message mode without a query should not fetch");

  await scope.getByRole("link", { name: "知识条目", exact: true }).click();
  await page.waitForURL(`${origin}/wiki/search`);
  await main.getByRole("link", { name: article.title, exact: true }).waitFor();
  assert.equal(await scope.getByRole("link", { name: "知识条目", exact: true }).getAttribute("aria-current"), "page");
  assert.deepEqual(articleQueries, [""]);
  assert.equal(messageQueries.length, 0, "default article mode must use the article feed");

  await scope.getByRole("link", { name: "频道消息", exact: true }).click();
  const input = main.getByRole("searchbox", { name: "搜索频道消息" });
  await input.fill(query);
  await main.getByRole("button", { name: "搜索", exact: true }).click();
  await page.waitForURL(url => url.searchParams.get("source") === "messages" && url.searchParams.get("q") === query);
  const searchedURL = page.url();
  await results.getByText("暂时无法搜索频道消息", { exact: true }).waitFor();
  await retry.click();
  await results.getByText(initialExcerpt, { exact: true }).waitFor();
  await results.getByRole("status").filter({ hasText: "部分频道暂时无法核验。请稍后重试。" }).waitFor();
  const citation = results.getByRole("link", { name: channel.title, exact: true });
  assert.equal(await citation.getAttribute("href"), `https://t.me/${channel.username}/41`);
  assert.equal(await citation.getAttribute("target"), "_blank");
  assert.deepEqual((await citation.getAttribute("rel")).split(/\s+/).sort(), ["noopener", "noreferrer"]);
  assert.equal(await results.getByRole("link").count(), 1);
  assert.equal(await results.getByText("不应渲染此摘要", { exact: true }).count(), 0);
  if (output) await page.screenshot({ path: path.join(output, "wiki-message-search-desktop.png"), animations: "disabled" });

  await retry.click();
  await results.getByText(retriedExcerpt, { exact: true }).waitFor();
  assert.equal(await results.getByText(initialExcerpt, { exact: true }).count(), 0);
  assert.deepEqual(articleQueries, [""], "message search must not use the article feed");
  await input.evaluate(element => { window.wikiMessageSearchFixtureInput = element; });

  await page.getByRole("link", { name: "Sakura 资讯", exact: true }).click();
  await page.waitForURL(`${origin}/wiki`);
  await main.getByRole("heading", { name: "资讯", exact: true }).waitFor();
  const refreshed = page.waitForRequest(request => {
    const url = new URL(request.url());
    return url.pathname === messagePath && url.searchParams.get("q") === query;
  });
  await page.goBack();
  await page.waitForURL(searchedURL);
  await refreshed;
  await main.locator('section[aria-label="频道消息搜索结果"][aria-busy="true"]').waitFor();
  assert.ok(await input.evaluate(element => element === window.wikiMessageSearchFixtureInput), "history should reactivate the cached search view");
  assert.equal(await results.getByText(retriedExcerpt, { exact: true }).count(), 0, "cached results must clear while fresh evidence is loaded");
  releaseReactivation();
  await results.getByText(freshExcerpt, { exact: true }).waitFor();
  assert.equal(await citation.getAttribute("href"), `https://t.me/${channel.username}/44`);
  assert.deepEqual(messageQueries, Array.from({ length: 4 }, () => ({ method: "GET", query })));
  assert.deepEqual(articleQueries, [""]);
  assert.deepEqual(errors, []);

  if (output) {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.screenshot({ path: path.join(output, "wiki-message-search-mobile.png"), animations: "disabled" });
  }
  console.log("Wiki message search browser regression passed (4 message requests, 1 article feed request)");
} finally {
  releaseReactivation();
  try {
    await browser?.close();
  } finally {
    await new Promise(resolve => server.close(resolve));
  }
}
