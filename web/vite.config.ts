import { fileURLToPath } from "node:url";
import { defineConfig, type ProxyOptions } from "vite";

// noVNC's logging module, which its package exports map doesn't list.
// The frontend turns noVNC's console logging off: it reports a plain HTTP
// origin as an error on every connection, and the viewer shows the
// connection state itself.
const novncLogging = fileURLToPath(new URL("./node_modules/@novnc/novnc/core/util/logging.js", import.meta.url));

/**
 * Where a build goes: a staging directory under node_modules, never
 * web/dist itself. `pnpm build` (scripts/build.ts) builds here and swaps
 * the result into web/dist with dist/.gitkeep, which web/embed.go and
 * .gitignore expect. A plain `vite build` therefore only fills the
 * staging directory and can't empty web/dist.
 */
export const stagingDir = "node_modules/.dist-next";

// `pnpm dev` serves the page with hot reload and passes /api and /ws on
// to a dashboard: the one on the default port, or the one named by
// AGENT_DISPLAY_DEV_TARGET. For the mock dashboard, run `pnpm mock` in
// another terminal and then
//
//   AGENT_DISPLAY_DEV_TARGET=http://127.0.0.1:7391 pnpm dev
//
// The dashboard and the mock refuse requests whose Host or Origin isn't
// their own, so the proxy sends the target's. Token mode doesn't work
// through the proxy: the token cookie is named after the dashboard's
// port, and the page asks under the dev server's.
const target = process.env.AGENT_DISPLAY_DEV_TARGET ?? "http://127.0.0.1:7390";

const proxy: ProxyOptions = {
  target,
  changeOrigin: true,
  ws: true,
  rewriteWsOrigin: true,
  configure: (p) => {
    p.on("proxyReq", (req) => {
      if (req.hasHeader("origin")) req.setHeader("origin", target);
    });
  },
};

export default defineConfig({
  resolve: { alias: { "novnc-logging": novncLogging } },
  build: {
    outDir: stagingDir,
    emptyOutDir: true,
    // Without the polyfill no code lives outside the bundle, which keeps
    // the CSP at script-src 'self'.
    modulePreload: { polyfill: false },
    sourcemap: false,
  },
  server: { proxy: { "/api": proxy, "/ws": proxy } },
});
