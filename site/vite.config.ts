import react from "@vitejs/plugin-react";
import { defineConfig, type Plugin } from "vite";

// Where the site is served. The path becomes Vite's base, so moving to a
// domain of its own only takes SITE_URL=https://example.com/ at build time.
const siteUrl = new URL(process.env.SITE_URL ?? "https://ernandescavalheiro.github.io/sinuelo/");
if (!siteUrl.pathname.endsWith("/")) siteUrl.pathname += "/";

/** In dev, renders each page on request, as scripts/prerender.mjs does at build time. */
function pages(): Plugin {
  return {
    name: "sinuelo-pages",
    configureServer(server) {
      return () => {
        server.middlewares.use(async (req, res, next) => {
          try {
            const url = req.originalUrl ?? "/";
            const { render } = await server.ssrLoadModule("/src/render.tsx");
            const path = "/" + url.split(/[?#]/)[0]!.slice(siteUrl.pathname.length);
            const { html, status } = render(path, {
              head: `<script type="module" src="${siteUrl.pathname}src/client.tsx"></script>`,
            });
            res.statusCode = status;
            res.setHeader("content-type", "text/html");
            res.end(await server.transformIndexHtml(url, html));
          } catch (e) {
            next(e);
          }
        });
      };
    },
  };
}

export default defineConfig(({ isSsrBuild, isPreview }) => ({
  base: siteUrl.pathname,
  appType: isPreview ? "mpa" : "custom",
  plugins: [react(), pages()],
  define: { __SITE_URL__: JSON.stringify(siteUrl.href) },
  server: { fs: { allow: [".."] } },
  build: isSsrBuild
    ? { copyPublicDir: false }
    : { manifest: true, rollupOptions: { input: "src/client.tsx" } },
}));
