import type { APIOwner, RunInfo } from "./api";

/** A duration in ms as "45s", "12m", "3h 12m", "2d 4h". */
export function duration(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const hr = Math.floor(m / 60);
  if (hr < 24) return m % 60 === 0 ? `${hr}h` : `${hr}h ${m % 60}m`;
  const d = Math.floor(hr / 24);
  return hr % 24 === 0 ? `${d}d` : `${d}d ${hr % 24}h`;
}

export function since(iso: string, now = Date.now()): string {
  const t = Date.parse(iso);
  return Number.isNaN(t) ? "" : duration(now - t);
}

function basename(p: string): string {
  const parts = p.split("/").filter((x) => x !== "");
  return parts[parts.length - 1] ?? p;
}

/**
 * The owner as "claude 41233": the name it was started by (argv[0]),
 * as `list` shows it, else the executable's name. The executable can
 * be a versioned file such as ~/.local/share/claude/versions/2.1.332.
 */
export function ownerLabel(o: APIOwner): string {
  const arg0 = plain(basename(o.cmdline[0] ?? ""));
  const name = arg0 !== "" ? arg0 : o.exe !== "" ? plain(basename(o.exe)) : "";
  return name === "" ? `pid ${o.pid}` : `${name} ${o.pid}`;
}

/** The last two parts of a path, for labels; the full path goes in a tooltip. */
export function shortPath(p: string): string {
  p = plain(p);
  const parts = p.split("/").filter((x) => x !== "");
  if (parts.length <= 2) return p;
  return `…/${parts.slice(-2).join("/")}`;
}

/** argv joined for display, quoting words that need it. */
export function argvLabel(argv: string[]): string {
  return argv
    .map(plain)
    .map((a) => {
      if (/^[\w@%+=:,./-]+$/.test(a)) return a;
      if (!/["$`\\!]/.test(a)) return `"${a}"`;
      return `'${a.replace(/'/g, `'\\''`)}'`;
    })
    .join(" ");
}

export type RunStatus = { kind: "running" | "ok" | "failed" | "signal" | "done"; text: string; title?: string };

/** Why a foreground run shows "ended" without an exit status. */
const foregroundEndedTitle =
  "Exit status is not available for foreground runs: the program replaced the run command, so only its caller saw how it exited.";

export function runStatus(r: RunInfo): RunStatus {
  if (r.ended_at === undefined) return { kind: "running", text: "running" };
  if (r.signal !== undefined) return { kind: "signal", text: r.signal };
  if (r.exit_code === undefined) {
    return r.detached ? { kind: "done", text: "ended" } : { kind: "done", text: "ended", title: foregroundEndedTitle };
  }
  return r.exit_code === 0 ? { kind: "ok", text: "exit 0" } : { kind: "failed", text: `exit ${r.exit_code}` };
}

export function clockTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
}

export function bytesLabel(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(0)} KiB`;
  return `${(n / 1024 / 1024).toFixed(1)} MiB`;
}

/**
 * Text written by programs (window titles, argv, paths) without the
 * bidirectional formatting characters, which could reorder what is
 * shown around them: the same ones the CLI's fenced output drops
 * (fence.IsBidi), and U+061C. The elements that show such text also
 * isolate it with unicode-bidi: isolate (style.css .agent-text).
 */
export function plain(s: string): string {
  return s.replace(/[‪-‮⁦-⁩‎‏؜]/g, "");
}

/**
 * A window's WM_CLASS ("instance.Class", as `windows` gives it) for the
 * list: the class part. Chrome's instance can hold its whole profile
 * path ("google-chrome (/tmp/...).Google-chrome"), and the class part is
 * what names the program. The full value goes in the tooltip.
 */
export function classLabel(c: string): string {
  for (let i = c.indexOf("."); i >= 0; i = c.indexOf(".", i + 1)) {
    if (c.slice(0, i).toLowerCase() === c.slice(i + 1).toLowerCase()) return c.slice(i + 1);
  }
  const i = c.lastIndexOf(".");
  return i > 0 && i < c.length - 1 ? c.slice(i + 1) : c;
}

/** What went wrong, for a message: an Error's message, else the value as text. */
export function errorText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}
