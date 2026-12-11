// Global setup for AGENT_DISPLAY_E2E=real: starts two sessions with the
// real binary (which spawns the dashboard), puts an xterm on each, and
// stops everything afterwards. Needs Xvnc, openbox, xterm and the other
// programs docker/Dockerfile installs.
//
// Everything runs in a private installation under a short directory in
// /tmp: its own XDG_RUNTIME_DIR (socket paths are limited to 107 bytes),
// XDG_STATE_HOME and XDG_CONFIG_HOME, and its own port, never the user's
// runtime dir or the default port 7390. AGENT_DISPLAY_LISTEN picks the
// port (default 127.0.0.1:17475); the grace exit spec uses the next one.
//
// The first session's xterm runs `cat > typed.txt`, so the specs can
// check that text typed in the browser reached the desktop.
import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, openSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";

export const listen = process.env.AGENT_DISPLAY_LISTEN ?? "127.0.0.1:17475";
export const bin = process.env.AGENT_DISPLAY_BIN ?? fileURLToPath(new URL("../../../bin/agent-display", import.meta.url));
export const sessions = ["e2e-a", "e2e-b"];
/** session.human_idle in the test config, so "person driving" ends quickly. */
export const humanIdleMs = 2000;

/** One private agent-display installation. */
export interface Install {
  root: string;
  listen: string;
  env: NodeJS.ProcessEnv;
}

/** Makes a private installation under a new short directory in /tmp. */
export function makeInstall(listenAddr: string, config: string): Install {
  const root = mkdtempSync("/tmp/ade-");
  const run = `${root}/run`;
  mkdirSync(run, { mode: 0o700 });
  mkdirSync(`${root}/config/agent-display`, { recursive: true, mode: 0o700 });
  mkdirSync(`${root}/state`, { mode: 0o700 });
  writeFileSync(`${root}/config/agent-display/config.toml`, config);
  const env: NodeJS.ProcessEnv = { ...process.env };
  for (const k of ["AGENT_DISPLAY_SESSION", "AGENT_DISPLAY_CONFIG", "AGENT_DISPLAY_URL"]) delete env[k];
  Object.assign(env, {
    XDG_RUNTIME_DIR: run,
    XDG_STATE_HOME: `${root}/state`,
    XDG_CONFIG_HOME: `${root}/config`,
    AGENT_DISPLAY_LISTEN: listenAddr,
  });
  return { root, listen: listenAddr, env };
}

/** The installation global setup made, from the environment it exported. */
export function mainInstall(): Install {
  const root = process.env.AGENT_DISPLAY_E2E_ROOT;
  if (root === undefined) throw new Error("AGENT_DISPLAY_E2E_ROOT is not set; run through playwright with AGENT_DISPLAY_E2E=real");
  const env: NodeJS.ProcessEnv = { ...process.env };
  for (const k of ["AGENT_DISPLAY_SESSION", "AGENT_DISPLAY_CONFIG"]) delete env[k];
  Object.assign(env, {
    XDG_RUNTIME_DIR: `${root}/run`,
    XDG_STATE_HOME: `${root}/state`,
    XDG_CONFIG_HOME: `${root}/config`,
    AGENT_DISPLAY_LISTEN: listen,
  });
  return { root, listen, env };
}

/** Runs the binary in an installation and returns its stdout. Throws on a non-zero exit. */
export function cli(inst: Install, ...args: string[]): string {
  return execFileSync(bin, args, { encoding: "utf8", env: inst.env, stdio: ["ignore", "pipe", "pipe"] });
}

/**
 * Starts a session owned by this process and waits for its ready line.
 * The process goes into started (when given) at once, so a caller can
 * stop it even if it never becomes ready.
 */
export function startSession(inst: Install, name: string, started?: ChildProcess[]): Promise<ChildProcess> {
  const err = openSync(`${inst.root}/${name}.err`, "a");
  const p = spawn(bin, ["session", "--name", name, "--size", "1280x720", "--owner-pid", String(process.pid)], {
    env: inst.env,
    stdio: ["ignore", "pipe", err],
  });
  started?.push(p);
  return new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error(`session ${name} not ready after 30 s`)), 30_000);
    p.once("exit", (code) => reject(new Error(`session ${name} exited with ${code}; see ${inst.root}/${name}.err`)));
    createInterface({ input: p.stdout! }).once("line", (line) => {
      clearTimeout(t);
      if (!line.includes("ready")) reject(new Error(`session ${name}: ${line}`));
      else resolve(p);
    });
  });
}

/**
 * The pid of the dashboard this installation runs, or null. It comes
 * from the dashboard's log and is checked against /proc: the process
 * must be this binary's `dashboard` command with this installation's
 * runtime dir, so the specs never signal anything else.
 */
export function dashboardPid(inst: Install): number | null {
  let log: string;
  try {
    log = readFileSync(`${inst.root}/state/agent-display/dashboard.log`, "utf8");
  } catch {
    return null;
  }
  const pids = [...log.matchAll(/msg="dashboard running" pid=(\d+)/g)].map((m) => Number(m[1]));
  for (const pid of pids.reverse()) {
    try {
      const cmdline = readFileSync(`/proc/${pid}/cmdline`, "utf8").split("\0");
      const environ = readFileSync(`/proc/${pid}/environ`, "utf8").split("\0");
      if (cmdline[1] === "dashboard" && environ.includes(`XDG_RUNTIME_DIR=${inst.env.XDG_RUNTIME_DIR}`)) return pid;
    } catch {
      // gone
    }
  }
  return null;
}

export function alive(pid: number): boolean {
  try {
    const stat = readFileSync(`/proc/${pid}/stat`, "utf8");
    const state = stat.slice(stat.lastIndexOf(")") + 2, stat.lastIndexOf(")") + 3);
    return state !== "Z" && state !== "X";
  } catch {
    return false;
  }
}

export async function waitGone(pid: number, ms: number): Promise<boolean> {
  for (const end = Date.now() + ms; Date.now() < end; await new Promise((r) => setTimeout(r, 100))) {
    if (!alive(pid)) return true;
  }
  return !alive(pid);
}

export const typedFile = (inst: Install) => `${inst.root}/typed.txt`;

export default async function setup(): Promise<() => Promise<void>> {
  const inst = makeInstall(listen, `[session]\nhuman_idle = "${humanIdleMs / 1000}s"\n\n[dashboard]\ngrace = "1s"\n`);
  process.env.AGENT_DISPLAY_E2E_ROOT = inst.root;
  process.env.AGENT_DISPLAY_URL ??= `http://${listen}`;
  const procs: ChildProcess[] = [];
  const teardown = async () => {
    for (const p of procs) if (p.exitCode === null && p.signalCode === null) p.kill("SIGTERM");
    await Promise.all(
      procs.map((p) => (p.exitCode !== null || p.signalCode !== null ? Promise.resolve() : new Promise((r) => p.once("exit", r)))),
    );
    // With grace = 1s the dashboard exits on its own; wait for it so the
    // directory can go.
    const pid = dashboardPid(inst);
    if (pid !== null) await waitGone(pid, 15_000);
    if (process.env.AGENT_DISPLAY_E2E_KEEP === undefined) rmSync(inst.root, { recursive: true, force: true });
  };
  try {
    writeFileSync(typedFile(inst), "");
    for (const n of sessions) await startSession(inst, n, procs);
    // allowTitleOps off, so the user's shell prompt can't retitle the xterm.
    // Every session gets one, so its desktop isn't a blank black screen
    // (the specs check that a frame with content was painted). The first
    // one runs cat into typed.txt instead of a shell.
    for (const n of sessions) {
      const first = n === sessions[0];
      const cmd = ["xterm", "-title", `${first ? "e2e" : n} xterm`, "-xrm", "XTerm*allowTitleOps: false"];
      if (first) cmd.push("-e", "sh", "-c", 'exec cat > "$0"', typedFile(inst));
      cli(inst, "run", "--detach", "-s", n, "--", ...cmd);
    }
  } catch (e) {
    // Stop what started and remove the installation before failing.
    await teardown();
    throw e;
  }
  return teardown;
}
