import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

declare const process: { env: Record<string, string | undefined> };

// In development the monitor API runs on :8082; production nginx proxies /api the same way.
export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      "/api": {
        target: process.env.SANCHO_MONITOR_URL ?? "http://localhost:8082",
        rewrite: (p) => p.replace(/^\/api/, ""),
      },
    },
  },
});
