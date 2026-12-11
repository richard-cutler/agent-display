// `pnpm build`: builds the frontend into a staging directory and swaps
// it into web/dist, so web/dist is never empty or half written while a
// `go build` embeds it. Every build holds dist/.gitkeep, as web/embed.go
// and .gitignore expect, and dist/THIRD-PARTY-LICENSES.txt, the notices
// for the code the bundle contains, which the help dialog links to.
//
// The swap is one renameat2(RENAME_EXCHANGE) through `mv --exchange`
// (GNU coreutils 9.5 and later). Without it, two renames leave a moment
// with no web/dist at all, which a concurrent go build reports as an
// error rather than embedding a partial build.
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { build } from "vite";
import { stagingDir } from "../vite.config.ts";

const web = fileURLToPath(new URL("..", import.meta.url));
const dist = `${web}dist`;
// Under node_modules, which git ignores and the same file system holds.
const next = `${web}${stagingDir}`;
const old = `${web}node_modules/.dist-old`;
const novnc = `${web}node_modules/@novnc/novnc/`;

/**
 * The notices for the third-party code in the bundle, from the installed
 * noVNC package: its license overview and authors, the MPL-2.0 text, the
 * notices in the header of its DES implementation, and pako's license.
 */
function thirdPartyLicenses(): string {
  const read = (path: string) => readFileSync(`${novnc}${path}`, "utf8").trimEnd();
  const version = (JSON.parse(read("package.json")) as { version: string }).version;
  const des = /^\/\*[\s\S]*?\*\//.exec(read("core/crypto/des.js"));
  if (des === null) throw new Error("core/crypto/des.js has no header comment to take its notices from");
  const rule = "=".repeat(72);
  const section = (title: string, text: string) => `${rule}\n${title}\n${rule}\n\n${text}\n`;
  return [
    `Third-party software in the agent-display dashboard

The dashboard's page contains noVNC ${version}, licensed under the Mozilla
Public License 2.0. Its source code is at https://github.com/novnc/noVNC

noVNC contains pako (MIT license) and a DES implementation with notices
of its own. The notices and license texts below are copied from the
@novnc/novnc ${version} package.
`,
    section("noVNC: LICENSE.txt", read("LICENSE.txt")),
    section("noVNC: AUTHORS", read("AUTHORS")),
    section("noVNC: docs/LICENSE.MPL-2.0", read("docs/LICENSE.MPL-2.0")),
    section("noVNC: notices in core/crypto/des.js", des[0]),
    section("pako: vendor/pako/LICENSE", read("vendor/pako/LICENSE")),
  ].join("\n");
}

rmSync(next, { recursive: true, force: true });
rmSync(old, { recursive: true, force: true });
await build({ root: web, logLevel: "warn", build: { outDir: next, emptyOutDir: true } });
writeFileSync(`${next}/.gitkeep`, "");
writeFileSync(`${next}/THIRD-PARTY-LICENSES.txt`, thirdPartyLicenses());

if (!existsSync(dist)) {
  renameSync(next, dist);
} else {
  let exchanged = false;
  try {
    execFileSync("mv", ["--exchange", "--no-target-directory", next, dist], { stdio: "ignore" });
    exchanged = true;
  } catch {
    // mv without --exchange
  }
  if (exchanged) {
    rmSync(next, { recursive: true, force: true });
  } else {
    renameSync(dist, old);
    renameSync(next, dist);
    rmSync(old, { recursive: true, force: true });
  }
}
console.log("web/dist updated");
