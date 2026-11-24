import axios from "axios";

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
apiClient.interceptors.request.use((config) => {
  const token = localStorage.getItem("sakura_bot_token");
  if (token) {
    config.headers.Authorization = `Bearer ${token}`;
  }
  return config;
});

// 响应拦截器 - 统一错误处理
apiClient.interceptors.response.use(
  (response) => response,
  (error) => {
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
