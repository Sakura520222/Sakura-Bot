import axios, { type InternalAxiosRequestConfig } from "axios";

const apiClient = axios.create({
  baseURL: "/api",
  timeout: 15000,
  withCredentials: true,
  headers: {
    "Content-Type": "application/json",
  },
});

// 请求拦截器：优先依赖浏览器自动携带的 HttpOnly 会话 Cookie；
// 若存在迁移期遗留 localStorage Token 则作为兼容 Bearer 附加。
let displayedTenant = "";
export function setDisplayedTenant(id?: string) {
  if (id && displayedTenant && id !== displayedTenant) {
    window.location.reload();
    return;
  }
  displayedTenant = id ?? "";
}

apiClient.interceptors.request.use((config) => {
  if (displayedTenant && !["get","head","options"].includes(config.method?.toLowerCase() ?? "get") && config.url?.startsWith("/v1/") && !config.url.startsWith("/v1/auth/")) {
    config.headers["X-Tenant-ID"] ??= displayedTenant;
  }
  const token = localStorage.getItem("sakura_bot_token");
  if (token) {
    config.headers.Authorization = `Bearer ${token}`;
  }
  return config;
});

type RetriableRequestConfig = InternalAxiosRequestConfig & { _sessionRetried?: boolean };

// 访问令牌存放在 HttpOnly Cookie 中，前端读不到、也无法判断是否过期；过期后服务端对受保护接口返回 401。
// 此时用同样 HttpOnly 的刷新 Cookie 调一次 /api/v1/auth/refresh（服务端原子轮换两张令牌），
// 成功后重放原请求——否则 14 天有效期的刷新令牌形同虚设，访问令牌一到期的每次请求都会把用户弹回登录页。
// 并发请求同时遇到 401 时共用同一次续期，避免重复轮换刷新令牌。
//
// 续期结果分三种：
//   - ok：已续期，重放原请求；
//   - invalid：刷新令牌确实缺失或已失效，视为未登录；
//   - unavailable：会话存储暂时不可用（5xx）或网络错误，无法判断登录态——此时不跳转登录页，
//     否则后端一次抖动就会把所有在线用户清出登录态。
type RefreshOutcome = "ok" | "invalid" | "unavailable";

let refreshInflight: Promise<RefreshOutcome> | null = null;

function refreshSession(): Promise<RefreshOutcome> {
  if (!refreshInflight) {
    // 使用独立的 axios 实例发起续期，不经过本拦截器，避免续期请求自身的 401 再次触发续期。
    refreshInflight = axios
      .post<{ code?: string }>("/api/v1/auth/refresh", undefined, { withCredentials: true, timeout: 15000 })
      .then((res): RefreshOutcome =>
        res.status === 200 && (res.data?.code === "OK" || res.data?.code === undefined) ? "ok" : "invalid",
      )
      .catch((err): RefreshOutcome => (err?.response?.status === 401 ? "invalid" : "unavailable"))
      .finally(() => {
        refreshInflight = null;
      });
  }
  return refreshInflight;
}

// 判断某个请求的 401 是否适合「先续期再重放」：
//   - 认证接口自身的 401（如密码错误、续期失败）代表凭据无效，重试没有意义；
//   - Wiki 账户与助手接口使用各自独立的第一方 Cookie 会话，由 Wiki 侧自行处理，不走控制台续期。
function canRefreshFor(url: string | undefined): boolean {
  const path = url ?? "";
  return !path.startsWith("/v1/auth/") && !path.startsWith("/wiki/") && !path.startsWith("/public/");
}

// 响应拦截器 - 统一错误处理
apiClient.interceptors.response.use(
  (response) => response,
  async (error) => {
    const config = error?.config as RetriableRequestConfig | undefined;
    if (
      error.response?.status === 401 &&
      config &&
      !config._sessionRetried &&
      canRefreshFor(config.url)
    ) {
      config._sessionRetried = true;
      const outcome = await refreshSession();
      if (outcome === "ok") {
        return apiClient(config);
      }
      if (outcome === "unavailable") {
        console.error("[API] 会话存储暂时不可用，无法续期:", error.response?.status);
        return Promise.reject(error);
      }
    }
    if (error.response?.status === 401) {
      localStorage.removeItem("sakura_bot_token");
      // 避免在登录页面或公开 Wiki 页面循环跳转
      const p = window.location.pathname;
      if (p !== "/login" && !p.startsWith("/wiki") && !p.startsWith("/w/")) {
        window.location.href = "/login";
      }
    } else if (!error.response) {
      console.error("[API] 网络错误:", error.message);
    } else if (error.response.status >= 500) {
      console.error("[API] 服务端错误:", error.response.status, error.response.data);
    }
    return Promise.reject(error);
  },
);

export default apiClient;
