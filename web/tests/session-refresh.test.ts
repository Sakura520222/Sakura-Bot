import assert from "node:assert/strict";
import test from "node:test";
import axios from "axios";
import apiClient from "../src/api/client.ts";
import type { AuthSessionData } from "../src/api/auth.ts";
import { discardStartup, takeStartupDashboard, type DashboardSnapshot } from "../src/api/startup.ts";

// 会话续期逻辑位于 axios 响应拦截器中，这里用可脚本化的 adapter 驱动真实拦截器，
// 验证：401 触发一次续期并重放、并发 401 共用同一次续期、认证接口与 Wiki 自有会话接口的 401 不触发续期、续期失败不重试。

type Call = { method: string; url: string };
type Reply = { status: number; data?: unknown } | "network-error";

const calls: Call[] = [];
let responder: (method: string, url: string, attempt: number) => Reply | Promise<Reply> = () => ({ status: 200, data: {} });
let redirectedTo: string | null = null;
const localStore = new Map<string, string>();

test("startup dashboard results cannot cross session invalidation or tenant boundaries", async () => {
  installGlobals();
  const session = { authenticated: true, user_id: "user", tenant_id: "tenant-a" } as AuthSessionData;
  const response = { success: true, data: { connected: true } };
  window.__sakuraStartup = {
    session: null,
    dashboard: Promise.resolve({ user: "user", tenant: "tenant-b", response }),
  };
  assert.equal(await takeStartupDashboard(session), null);

  let deliver!: (result: DashboardSnapshot) => void;
  window.__sakuraStartup = {
    session: null,
    dashboard: new Promise((resolve) => { deliver = resolve; }),
  };
  const waiting = takeStartupDashboard(session);
  discardStartup();
  deliver({ user: "user", tenant: "tenant-a", response });
  assert.equal(await waiting, null);
});

function installGlobals() {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    writable: true,
    value: {
      getItem: (key: string) => localStore.get(key) ?? null,
      removeItem: (key: string) => void localStore.delete(key),
      setItem: (key: string, value: string) => void localStore.set(key, value),
    },
  });
  Object.defineProperty(globalThis, "window", {
    configurable: true,
    writable: true,
    value: {
      location: {
        pathname: "/billing",
        get href() {
          return "https://console.sakura.test/billing";
        },
        set href(value: string) {
          redirectedTo = value;
        },
      },
    },
  });
}

function installAdapter() {
  const attempts = new Map<string, number>();
  const fakeAdapter = async (config) => {
    const method = String(config.method ?? "get").toLowerCase();
    const url = String(config.url ?? "");
    const key = `${method} ${url}`;
    const attempt = (attempts.get(key) ?? 0) + 1;
    attempts.set(key, attempt);
    calls.push({ method, url });

    // 应答函数允许返回 Promise，用于模拟续期请求的网络延迟。
    const reply = await responder(method, url, attempt);
    const response = {
      data: reply === "network-error" ? undefined : reply.data,
      status: reply === "network-error" ? 0 : reply.status,
      statusText: "",
      headers: {},
      config,
      request: {},
    };
    if (reply === "network-error") {
      throw new axios.AxiosError("Network Error", axios.AxiosError.ERR_NETWORK, config);
    }
    if (reply.status >= 200 && reply.status < 300) {
      return response;
    }
    throw new axios.AxiosError(
      `Request failed with status code ${reply.status}`,
      axios.AxiosError.ERR_BAD_RESPONSE,
      config,
      {},
      response,
    );
  };
  // axios.create() 创建的实例持有一份独立的默认配置：续期走全局 axios，业务请求与重放走 apiClient，两者都要接管。
  axios.defaults.adapter = fakeAdapter;
  apiClient.defaults.adapter = fakeAdapter;
}

function count(predicate: (call: Call) => boolean): number {
  return calls.filter(predicate).length;
}

const isRefresh = (call: Call) => call.method === "post" && call.url === "/api/v1/auth/refresh";
const isProtected = (call: Call) => call.method === "get" && call.url === "/v1/tenants/current";

installGlobals();
installAdapter();

test("a 401 on a protected endpoint refreshes the session once and replays the original request", async () => {
  calls.length = 0;
  responder = (method, url, attempt) => {
    if (method === "post" && url === "/api/v1/auth/refresh") return { status: 200, data: { code: "OK" } };
    if (method === "get" && url === "/v1/tenants/current") {
      return attempt === 1 ? { status: 401, data: { code: "UNAUTHORIZED" } } : { status: 200, data: { code: "OK", data: { tenant_id: "t1" } } };
    }
    return { status: 500 };
  };

  const res = await apiClient.get("/v1/tenants/current");

  assert.equal(res.status, 200);
  assert.equal(res.data.data.tenant_id, "t1");
  assert.deepEqual(calls, [
    { method: "get", url: "/v1/tenants/current" },
    { method: "post", url: "/api/v1/auth/refresh" },
    { method: "get", url: "/v1/tenants/current" },
  ]);
  assert.equal(redirectedTo, null, "续期成功后不得跳转登录页");
});

test("concurrent 401s share a single refresh instead of rotating the refresh token repeatedly", async () => {
  calls.length = 0;
  let refreshed = false;
  responder = async (method, url) => {
    if (method === "post" && url === "/api/v1/auth/refresh") {
      await new Promise((resolve) => setTimeout(resolve, 15));
      refreshed = true;
      return { status: 200, data: { code: "OK" } };
    }
    return refreshed ? { status: 200, data: { code: "OK" } } : { status: 401, data: { code: "UNAUTHORIZED" } };
  };

  const results = await Promise.all([
    apiClient.get("/v1/tenants/current"),
    apiClient.get("/v1/tenants/current"),
    apiClient.get("/v1/tenants/current"),
  ]);

  assert.deepEqual(
    results.map((r) => r.status),
    [200, 200, 200],
  );
  assert.equal(count(isRefresh), 1, "三个并发请求只应触发一次续期");
});

test("401 from the auth endpoints themselves never triggers a refresh or retry", async () => {
  calls.length = 0;
  responder = () => ({ status: 401, data: { code: "INVALID_CREDENTIALS" } });

  await assert.rejects(
    () => apiClient.post("/v1/auth/login", { username: "owner", password: "wrong-password" }),
    (error) => error.response?.status === 401,
  );

  assert.equal(count(isRefresh), 0, "密码错误（401）不应触发续期");
  assert.equal(calls.length, 1, "登录请求不得被重放");
});

test("401 from Wiki first-party session endpoints is left to the Wiki's own session handling", async () => {
  calls.length = 0;
  responder = () => ({ status: 401, data: { detail: "Wiki 会话已失效" } });

  await assert.rejects(() => apiClient.get("/wiki/account/session"), (error) => error.response?.status === 401);

  assert.equal(count(isRefresh), 0);
  assert.equal(calls.length, 1);
});

test("a failed refresh is treated as signed out: no retry, and the client is sent to the login page", async () => {
  calls.length = 0;
  localStore.set("sakura_bot_token", "stale-legacy-token");
  redirectedTo = null;
  responder = () => ({ status: 401, data: { code: "SESSION_INVALID" } });

  await assert.rejects(() => apiClient.get("/v1/tenants/current"), (error) => error.response?.status === 401);

  assert.equal(count(isRefresh), 1);
  assert.equal(count(isProtected), 1, "续期失败后不得重放原请求");
  assert.equal(localStore.has("sakura_bot_token"), false, "迁移期遗留 Token 应被清除");
  assert.equal(redirectedTo, "/login");
});

test("an unavailable session store is not mistaken for a signed-out user", async () => {
  // 后端存储抖动时续期接口返回 503（或直接网络错误）：此时无法判断登录态，
  // 不得清 Token、不得跳转登录页，否则一次抖动就会把所有在线用户清出登录态。
  for (const refreshReply of [
    { status: 503, data: { code: "AUTH_STORE_UNAVAILABLE" } },
    "network-error" as const,
  ]) {
    calls.length = 0;
    localStore.set("sakura_bot_token", "stale-legacy-token");
    redirectedTo = null;
    responder = (method, url) => {
      if (method === "post" && url === "/api/v1/auth/refresh") return refreshReply;
      return { status: 401, data: { code: "UNAUTHORIZED" } };
    };

    await assert.rejects(() => apiClient.get("/v1/tenants/current"), (error) => error.response?.status === 401);

    assert.equal(count(isRefresh), 1);
    assert.equal(count(isProtected), 1, "无法确认登录态时不得重放原请求");
    assert.equal(redirectedTo, null, `续期结果为 ${JSON.stringify(refreshReply)} 时不得跳转登录页`);
    assert.equal(localStore.has("sakura_bot_token"), true, "无法确认登录态时不得清除迁移期 Token");
  }
});
