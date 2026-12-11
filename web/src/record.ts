// The viewer's record of a session: who owns it, where it runs, and
// the programs started on it with `run`.
import type { APISession, RunInfo } from "./api";
import { h, setText } from "./dom";
import { argvLabel, clockTime, duration, ownerLabel, plain, runStatus, since } from "./format";

export class SessionRecord {
  readonly info: HTMLElement;
  readonly runsList: HTMLElement;
  readonly runsEmpty: HTMLElement;
  private uptimeEl: HTMLElement | null = null;
  /** The running time of each running program, with when it started. */
  private runningTook: [HTMLElement, number][] = [];

  constructor() {
    this.info = h("dl", { class: "info", "data-testid": "session-info" });
    this.runsList = h("ol", { class: "runs", "data-testid": "runs" });
    this.runsEmpty = h("p", { class: "muted small" }, "No programs started with run yet");
  }

  /** Once a second: uptime and the running time of running programs. */
  tick(s: APISession): void {
    if (this.uptimeEl !== null) setText(this.uptimeEl, since(s.started_at));
    const now = Date.now();
    for (const [el, start] of this.runningTook) setText(el, duration(now - start));
  }

  /** runs: oldest first; shown newest first. */
  render(s: APISession, runs: RunInfo[] | undefined): void {
    const rows: [string, string, string?][] = [
      ["Owner", ownerLabel(s.owner), plain(s.owner.exe)],
      ["Command", plain(s.owner.cmdline.join(" "))],
      ["Directory", plain(s.cwd)],
      ["Display", s.display],
      ["Size", `${s.width} × ${s.height}`],
      ["Uptime", since(s.started_at), `Started ${new Date(s.started_at).toLocaleString()}`],
    ];
    this.uptimeEl = null;
    this.info.replaceChildren(
      ...rows.flatMap(([k, v, title]) => {
        const dd = h("dd", { title: title ?? v, class: k === "Uptime" || k === "Size" || k === "Display" ? "" : "mono agent-text" }, v);
        if (k === "Uptime") this.uptimeEl = dd;
        return [h("dt", null, k), dd];
      }),
    );

    this.runsList.replaceChildren();
    this.runningTook = [];
    this.runsEmpty.hidden = runs !== undefined && runs.length > 0;
    for (const r of [...(runs ?? [])].reverse()) {
      const st = runStatus(r);
      const start = Date.parse(r.started_at);
      const end = r.ended_at !== undefined ? Date.parse(r.ended_at) : Date.now();
      const took = h("span", null, duration(end - start));
      if (r.ended_at === undefined) this.runningTook.push([took, start]);
      this.runsList.append(
        h(
          "li",
          { class: "run", "data-status": st.kind },
          h("div", { class: "run-argv mono agent-text", title: argvLabel(r.argv) }, argvLabel(r.argv)),
          h(
            "div",
            { class: "run-meta" },
            h("span", { class: `pill ${st.kind}`, title: st.title ?? null }, st.text),
            h("span", null, clockTime(r.started_at)),
            took,
            h("span", { class: "muted" }, r.detached ? "detached" : "foreground"),
            h("span", { class: "muted" }, `pid ${r.pid}`),
          ),
        ),
      );
    }
  }
}
