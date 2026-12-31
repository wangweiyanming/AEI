import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";

const here = dirname(fileURLToPath(import.meta.url));

// 词条与语言清单不在 console/ 里另存一份——仓库根的 i18n/ 是唯一本体，
// 前端构建期经 @i18n 别名直接把同一套资源打进静态产物。
// 「界面术语与文档一致」唯一能成立的做法就是文案没有第二处来源。
export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      "@i18n": resolve(here, "../i18n"),
    },
  },
  server: {
    port: 5173,
    proxy: {
      // 开发态把 API 转给本机的 aei serve
      "/api": "http://127.0.0.1:8080",
    },
  },
  build: {
    outDir: "dist",
    // 产物由 `make console` 复制进 internal/delivery/siteserver/web 供 go:embed
    emptyOutDir: true,
  },
});
