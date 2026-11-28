import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { createMemoryHistory, createRouter } from "vue-router";
import { normalizeLocale, preloadLocale, SUPPORTED_LOCALES, translate } from "../src/i18n/index.ts";
import { appRoutes } from "../src/router/routes.ts";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const webLocalesDir = path.resolve(__dirname, "../src/i18n/locales");
const goLocalesDir = path.resolve(__dirname, "../../internal/i18n/locales");

function extractVars(text: string): string[] {
  const vars = new Set<string>();
  for (const m of text.matchAll(/\{([a-zA-Z0-9_]+)\}/g)) {
    vars.add(m[1]);
  }
  return [...vars].sort();
}

test("all 4 WebUI locale catalogs have complete keys and matching placeholders", () => {
  const base = JSON.parse(fs.readFileSync(path.join(webLocalesDir, "zh-CN.json"), "utf8")) as Record<string, string>;
  const baseKeys = Object.keys(base).sort();
  assert.ok(baseKeys.length > 0);

  for (const { code } of SUPPORTED_LOCALES) {
    const file = path.join(webLocalesDir, `${code}.json`);
    const dict = JSON.parse(fs.readFileSync(file, "utf8")) as Record<string, string>;
    assert.deepEqual(Object.keys(dict).sort(), baseKeys, `locale ${code} keys diverged from zh-CN`);
    for (const k of baseKeys) {
      assert.ok(dict[k].trim().length > 0, `locale ${code} has blank value for ${k}`);
      assert.deepEqual(extractVars(dict[k]), extractVars(base[k]), `locale ${code} placeholders mismatch for ${k}`);
    }

    // 若仓库内存在 Go 单源词典目录，校验前后端 100% 同步。
    const goFile = path.join(goLocalesDir, `${code}.json`);
    if (fs.existsSync(goFile)) {
      const goDict = JSON.parse(fs.readFileSync(goFile, "utf8")) as Record<string, string>;
      assert.deepEqual(dict, goDict, `WebUI and Go locale catalog ${code}.json drifted`);
    }
  }
});

test("locale normalization and translation interpolation work across all 4 locales", async () => {
  assert.equal(normalizeLocale("zh-Hant-TW"), "zh-TW");
  assert.equal(normalizeLocale("zh_CN"), "zh-CN");
  assert.equal(normalizeLocale("en-GB"), "en-US");
  assert.equal(normalizeLocale("ja"), "ja-JP");
  assert.equal(normalizeLocale("fr-FR"), null);
  await Promise.all(SUPPORTED_LOCALES.map(({ code }) => preloadLocale(code)));

  assert.equal(
    translate("en-US", "platform.error.config_conflict", { version: 7 }),
    "Configuration version conflict, please reload (current v7)",
  );
  assert.equal(
    translate("ja-JP", "platform.nav.security_queue"),
    "モデレーションキュー",
  );
});

test("P0 WebUI routes split Security, unify Communities, and remove DatabaseView from tenant workspace", () => {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: appRoutes,
  });

  assert.equal(router.resolve("/communities").name, "Communities");
  assert.equal(router.resolve("/security/queue").name, "SecurityQueue");
  assert.equal(router.resolve("/security/policies").name, "SecurityPolicies");
  assert.equal(router.resolve("/security/ai-learning").name, "SecurityAILearning");

  // P1 物理分域：平台运维后台隔离至 /admin/* 并要求 platform_owner 权限。
  assert.equal(router.resolve("/admin/runtime").name, "AdminRuntime");
  assert.equal(router.resolve("/admin/runtime").meta.requiresPlatformOwner, true);
  assert.equal(router.resolve("/admin/telegram").name, "AdminTelegram");
  assert.equal(router.resolve("/admin/telegram").meta.requiresPlatformOwner, true);
  assert.equal(router.resolve("/admin/pricing").name, "AdminPricing");
  assert.equal(router.resolve("/admin/pricing").meta.requiresPlatformOwner, true);
  assert.equal(router.resolve("/admin/commands").name, "AdminCommands");
  assert.equal(router.resolve("/admin/commands").meta.requiresPlatformOwner, true);

  // P2 AI 与商业域拆解：Models & Prompts + AI Assistant + Billing & Usage。
  assert.equal(router.resolve("/ai/models").name, "ModelsAndPrompts");
  assert.equal(router.resolve("/ai/assistant").name, "AIAssistant");
  assert.equal(router.resolve("/billing").name, "Billing");
  assert.equal(router.resolve("/ai-config").matched.at(-1)?.redirect, "/ai/models");

  // 历史入口重定向保持兼容，租户工作区不再暴露 DatabaseView。
  assert.equal(router.resolve("/guard").matched.at(-1)?.redirect, "/security/queue");
  assert.equal(router.resolve("/database").matched.at(-1)?.redirect, "/");
  assert.equal(router.resolve("/system").matched.at(-1)?.redirect, "/admin/runtime");
  assert.equal(router.resolve("/commands").matched.at(-1)?.redirect, "/admin/commands");
  assert.equal(router.resolve("/channels").matched.at(-1)?.redirect, "/communities");
  assert.deepEqual(router.resolve("/bot-chats").matched.at(-1)?.redirect, {
    path: "/communities",
    query: { tab: "bot-chats" },
  });
  assert.equal(router.getRoutes().some((r) => r.name === "Database"), false);
});
