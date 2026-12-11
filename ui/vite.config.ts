import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

// The UI is served by the sinuelo binary at /ui/ and calls the API on the
// same origin. `npm run dev` proxies the API to a local `sinuelo dev`.
const api = (globalThis as { process?: { env: Record<string, string | undefined> } }).process?.env.SINUELO_URL ?? "http://localhost:8090";

export default defineConfig({
  base: "/ui/",
  plugins: [react()],
  build: { outDir: "../internal/ui/dist", emptyOutDir: true, chunkSizeWarningLimit: 400 },
  server: { proxy: { "/v1": api, "/health": api, "/ui/config.json": api } },
});
