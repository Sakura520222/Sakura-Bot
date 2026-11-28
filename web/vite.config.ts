import { defineConfig, normalizePath, type Plugin } from "vite";
import vue from "@vitejs/plugin-vue";
import Components from "unplugin-vue-components/vite";
import { NaiveUiResolver } from "unplugin-vue-components/resolvers";
import { resolve } from "path";

function startupHints(): Plugin {
  return {
    name: "sakura-startup-hints",
    generateBundle: {
      order: "post",
      handler(_, bundle) {
        const html = bundle["index.html"];
        if (!html || html.type !== "asset" || typeof html.source !== "string") return;
        const find = (suffix: string) => Object.values(bundle).find((item) =>
          item.type === "chunk" && item.facadeModuleId && normalizePath(item.facadeModuleId).endsWith(suffix));
        const startup = find("/src/startup.ts");
        if (!startup) return;
        const collect = (components: string[]) => {
          const seen = new Set<string>();
          const visit = (name: string) => {
            const chunk = bundle[name];
            if (seen.has(name) || chunk?.type !== "chunk") return;
            seen.add(name);
            chunk.imports.forEach(visit);
          };
          for (const path of components) {
            const chunk = find(`/src/${path}`);
            if (chunk) visit(chunk.fileName);
          }
          return [...seen].map((name) => `/${name}`).join(" ");
        };
        const providers = "components/AdminProviders.vue";
        const login = collect(["views/LoginView.vue", providers]);
        const dashboard = collect(["components/AppLayout.vue", "views/DashboardView.vue", providers]);
        html.source = html.source.replace("</head>", [
          `<meta name="sakura-login-modules" content="${login}">`,
          `<meta name="sakura-dashboard-modules" content="${dashboard}">`,
          `<script async type="module" src="/${startup.fileName}"></script>`,
          "</head>",
        ].join("\n  "));
      },
    },
  };
}

export default defineConfig({
  plugins: [vue(), Components({ dirs: [], dts: false, resolvers: [NaiveUiResolver()] }), startupHints()],
  resolve: {
    alias: {
      "@": resolve(__dirname, "src"),
    },
  },
  server: {
    port: 3000,
    proxy: {
      "/api": {
        target: "http://localhost:8080",
        changeOrigin: true,
      },
    },
  },
  build: {
    outDir: "dist",
    assetsDir: "assets",
    target: "es2020",
    chunkSizeWarningLimit: 600,
    rollupOptions: {
      input: { app: resolve(__dirname, "index.html"), startup: resolve(__dirname, "src/startup.ts") },
      output: {
        experimentalMinChunkSize: 60_000,
        manualChunks: {
          vendor: ["vue", "vue-router", "axios"],
          "locale-en-US": [resolve(__dirname, "src/i18n/locales/en-US.json")],
          "locale-zh-TW": [resolve(__dirname, "src/i18n/locales/zh-TW.json")],
          "locale-ja-JP": [resolve(__dirname, "src/i18n/locales/ja-JP.json")],
        },
      },
    },
  },
});
