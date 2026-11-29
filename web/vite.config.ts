import { defineConfig, normalizePath, type Plugin } from "vite";
import vue from "@vitejs/plugin-vue";
import Components from "unplugin-vue-components/vite";
import { NaiveUiResolver } from "unplugin-vue-components/resolvers";
import { resolve } from "path";

function inlineStartup(): Plugin {
  return {
    name: "sakura-inline-startup",
    generateBundle: {
      order: "post",
      handler(_, bundle) {
        const html = bundle["index.html"];
        if (!html || html.type !== "asset" || typeof html.source !== "string") return;
        const startup = Object.values(bundle).find((item) =>
          item.type === "chunk" && item.facadeModuleId && normalizePath(item.facadeModuleId).endsWith("/src/startup.ts"));
        if (startup?.type !== "chunk") return;
        const standalone = !startup.imports.length && !startup.dynamicImports.length && !startup.exports.length;
        const script = standalone
          ? `<script>(() => {${startup.code.replace(/<\/script/gi, "<\\/script")}\n})();</script>`
          : `<script async type="module" src="/${startup.fileName}"></script>`;
        html.source = html.source.replace(/(<meta charset[^>]*>)/i, (_, meta) => meta + "\n    " + script);
        if (standalone) delete bundle[startup.fileName];
      },
    },
  };
}

const advancedControls = new Set([
  "calendar", "cascader", "color-picker", "data-table", "date-picker", "transfer", "tree", "tree-select",
]);

export default defineConfig({
  plugins: [vue(), Components({ dirs: [], dts: false, resolvers: [NaiveUiResolver()] }), inlineStartup()],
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
        experimentalMinChunkSize: 30_000,
        manualChunks(id) {
          const path = normalizePath(id);
          if (/\/node_modules\/(?:@vue\/|vue\/|vue-router\/|axios\/)/.test(path)) return "vendor";
          const locale = path.match(/\/src\/i18n\/locales\/(en-US|zh-TW|ja-JP)\.json$/);
          if (locale) return "locale-" + locale[1];
          const ui = path.match(/\/node_modules\/naive-ui\/(?:es|lib)\/([^/]+)/);
          if (ui && !advancedControls.has(ui[1])) return "admin-ui";
        },
      },
    },
  },
});
