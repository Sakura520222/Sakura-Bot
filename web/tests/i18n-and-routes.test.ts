import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { createMemoryHistory, createRouter } from "vue-router";
import { normalizeLocale, preloadLocale, SUPPORTED_LOCALES, translate } from "../src/i18n/index.ts";
import { appRoutes } from "../src/router/routes.ts";
import type { AuthSessionData } from "../src/api/auth.ts";
import { canAccessPlatformPage, platformStartPath } from "../src/router/platform-access.ts";
import { isTenantPage } from "../src/router/tenant-pages.ts";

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

test("platform pages use a separate route tree and respect each session's capabilities", () => {
  const router = createRouter({ history: createMemoryHistory(), routes: appRoutes });
  const tenant: AuthSessionData = {
    authenticated: true,
    https: true,
    deploy_mode: "saas",
    dev_mode: false,
    local_auth_ready: true,
    needs_local_setup: false,
    legacy_token_auth: false,
    legacy_admin_access: false,
    roles: ["tenant_admin"],
  };
  const owner = { ...tenant, is_platform_owner: true };
  const originalOwner = { ...owner, legacy_admin_access: true };
  const support = { ...tenant, break_glass_operator: true };
  const reviewer = { ...tenant, can_confirm_channel_mappings: true };
  const expected = {
    "/admin/runtime": ["AdminRuntime", "legacy-owner", [true, false, false, false, false]],
    "/admin/commands": ["AdminCommands", "legacy-owner", [true, false, false, false, false]],
    "/admin/operations": ["AdminOperations", "mappings", [true, true, false, true, false]],
    "/admin/break-glass": ["BreakGlass", "support", [false, false, true, false, false]],
    "/admin/telegram": ["AdminTelegram", "owner", [true, true, false, false, false]],
    "/admin/pricing": ["AdminPricing", "owner", [true, true, false, false, false]],
    "/admin/tenants": ["AdminTenants", "owner", [true, true, false, false, false]],
    "/admin/invites": ["AdminInvites", "owner", [true, true, false, false, false]],
    "/admin/shared-knowledge": ["SharedReview", "owner", [true, true, false, false, false]],
  } as const;
  for (const [path, [name, access, permitted]] of Object.entries(expected)) {
    const resolved = router.resolve(path);
    assert.equal(resolved.name, name);
    assert.equal(resolved.matched[0]?.path, "/admin", path);
    assert.equal(resolved.meta.adminArea, true, path);
    assert.equal(resolved.meta.platformAccess, access, path);
    assert.equal(isTenantPage(path), false, path);
    assert.deepEqual(
      [originalOwner, owner, support, reviewer, tenant].map((session) => canAccessPlatformPage(resolved.meta.platformAccess, session)),
      permitted,
      path,
    );
    assert.equal(canAccessPlatformPage(resolved.meta.platformAccess, { ...originalOwner, authenticated: false }), false);
  }
  assert.equal(router.resolve("/admin").name, "PlatformAdmin");
  assert.equal(router.resolve("/forwarding").matched[0]?.path, "/");
  assert.equal(router.resolve("/forwarding").meta.adminArea, undefined);
  assert.equal(platformStartPath(originalOwner), "/admin/runtime");
  assert.equal(platformStartPath(owner), "/admin/operations");
  assert.equal(platformStartPath(reviewer), "/admin/operations");
  assert.equal(platformStartPath(support), "/admin/break-glass");
  assert.equal(platformStartPath(tenant), undefined);
});
