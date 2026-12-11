// Runs the mock dashboard by itself, for working on the frontend
// without a real dashboard: `pnpm mock` (port 7391, or PORT), then open
// the URL it prints. It serves web/dist, so run `pnpm build` first and
// again after each change. For hot reload, run `pnpm dev` against it
// instead (see vite.config.ts).
import { MockDashboard } from "./server.ts";

const port = Number(process.env.PORT ?? "7391");
const m = await new MockDashboard({ allowedHosts: ["agent-display.test"] }).start(port);
console.log(`mock dashboard on ${m.url}`);
