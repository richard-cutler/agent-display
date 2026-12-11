// The viewer's activity list: the session's action log, newest first,
// loaded when the list is first shown and kept current from the action
// events.
import { type Action, APIRequestError, getActions, MaxActions } from "./api";
import { h, setText } from "./dom";
import { argvLabel, duration, errorText, plain } from "./format";
import type { Store } from "./store";

/** What the list asks its viewer. */
export interface ActivityHost {
  name: string;
  /** The viewer is open and its session hasn't ended. */
  live(): boolean;
  /** The session is known to the dashboard and past starting. */
  ready(): boolean;
  /** The activity section is shown. */
  visible(): boolean;
}

export class ActivityList {
  readonly list: HTMLOListElement;
  readonly empty: HTMLElement;
  /** The highest seq shown; entries at or below it are already in the list. */
  private last = 0;
  private loaded = false;
  private loading = false;
  /** Entries that arrived while the log was loading. */
  private pending: Action[] = [];
  private gen = 0;
  private unsub: () => void;

  constructor(
    private host: ActivityHost,
    store: Store,
  ) {
    this.list = h("ol", { class: "activity", "data-testid": "activity", "aria-label": "Activity, newest first" });
    this.empty = h("p", { class: "muted small", "data-testid": "activity-empty" }, "Nothing recorded yet");
    this.unsub = store.subscribeActions((name, added) => {
      if (name !== this.host.name) return;
      if (added === null) {
        this.loaded = false;
        void this.load();
      } else {
        this.add(added, true);
      }
    });
  }

  /** Loads the log if the list is shown and hasn't loaded it yet. */
  async load(): Promise<void> {
    if (this.loaded || this.loading || !this.host.live() || !this.host.ready() || !this.host.visible()) return;
    this.loading = true;
    this.pending = [];
    const gen = ++this.gen;
    try {
      const r = await getActions(this.host.name, MaxActions);
      if (gen !== this.gen) return;
      this.list.replaceChildren();
      this.last = 0;
      this.loaded = true;
      this.add(r.actions, false);
      this.add(this.pending, false);
    } catch (e) {
      if (gen !== this.gen) return;
      // The viewer already shows that the session ended.
      if (!(e instanceof APIRequestError && e.status === 404)) {
        this.empty.hidden = false;
        setText(this.empty, `Couldn't load the activity: ${errorText(e)}`);
      }
    } finally {
      if (gen === this.gen) {
        this.loading = false;
        this.pending = [];
      }
    }
  }

  /**
   * Adds entries (oldest first) at the top of the list, skipping those
   * already shown. A new entry from an event (live) numbered below the
   * newest shown belongs to a new session of the same name, so the list
   * starts again from the log.
   */
  private add(entries: Action[], live: boolean): void {
    if (!this.loaded) {
      if (this.loading && live) this.pending.push(...entries);
      return;
    }
    for (const a of entries) {
      if (live && a.seq < this.last) {
        this.loaded = false;
        void this.load();
        return;
      }
      if (a.seq <= this.last) continue;
      this.last = a.seq;
      this.list.prepend(entryItem(a));
    }
    while (this.list.childElementCount > MaxActions) this.list.lastElementChild?.remove();
    this.empty.hidden = this.list.childElementCount > 0;
    setText(this.empty, "Nothing recorded yet");
  }

  /** Empties the list for a new session of the same name; load fills it again. */
  reset(): void {
    this.gen++;
    this.loaded = false;
    this.loading = false;
    this.pending = [];
    this.last = 0;
    this.list.replaceChildren();
    this.empty.hidden = false;
    setText(this.empty, "Nothing recorded yet");
  }

  destroy(): void {
    this.unsub();
    this.gen++;
  }
}

/**
 * A duration in ms for an entry, in the units the rest of the page uses:
 * "12ms", "1.5s", "42s", "2m 10s", then "3h 5m".
 */
function shortDuration(ms: number): string {
  if (ms < 1000) return `${Math.max(0, Math.round(ms))}ms`;
  if (ms < 10_000) return `${(Math.floor(ms / 100) / 10).toFixed(1)}s`;
  const s = Math.floor(ms / 1000);
  if (s < 3600) {
    const m = Math.floor(s / 60);
    if (m === 0) return `${s}s`;
    return s % 60 === 0 ? `${m}m` : `${m}m ${s % 60}s`;
  }
  return duration(ms);
}

function timeLabel(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

/** The process behind an entry as the grid names owners: "claude 4242". */
function whoLabel(a: Action): string | null {
  if (a.who === undefined) return null;
  const name = plain(a.who.name);
  return name === "" ? `pid ${a.who.pid}` : `${name} ${a.who.pid}`;
}

/** What an entry says, as one line. */
function entryText(a: Action): string {
  const d = a.duration_ms;
  switch (a.source) {
    case "agent":
      // A program (the answer command) answered a question in place of a person.
      switch (a.event) {
        case "answered":
          return `Answered "${plain(a.detail ?? "")}" for the person`;
        case "declined":
          return "Declined for the person";
      }
      return argvLabel([a.command ?? "", ...(a.args ?? [])]);
    case "person":
      switch (a.event) {
        case "desktop":
          return d < 1000 ? "Used the desktop for under a second" : `Used the desktop for ${shortDuration(d)}`;
        case "answered":
          return `Answered "${plain(a.detail ?? "")}" after ${shortDuration(d)}`;
        case "declined":
          return `Declined after ${shortDuration(d)}`;
      }
      break;
    case "session":
      switch (a.event) {
        case "started":
          return a.detail ? `Session started, ${plain(a.detail)}` : "Session started";
        case "stopping":
          return a.detail ? `Stopping: ${plain(a.detail)}` : "Stopping";
        case "withdrawn": {
          const why = a.detail ? `: ${plain(a.detail)}` : "";
          return `Question withdrawn after ${shortDuration(d)}${why}`;
        }
        case "exited": {
          const how =
            a.signal !== undefined ? `killed by ${plain(a.signal)}` : a.exit !== undefined ? `exited with status ${a.exit}` : "exited";
          const argv = a.args !== undefined && a.args.length > 0 ? `: ${argvLabel(a.args)}` : "";
          return `pid ${a.pid ?? "?"} ${how} after ${shortDuration(d)}${argv}`;
        }
      }
      break;
  }
  return plain(a.event ?? "");
}

/** The status pill, or null when there is nothing to say. */
function entryStatus(a: Action): { kind: string; text: string; title?: string } | null {
  if (a.source === "agent") {
    if (a.exec === true) {
      return { kind: "done", text: "exec", title: "The command became the program it runs, so its exit status is not known" };
    }
    if (a.exit !== undefined && a.exit !== 0) return { kind: "failed", text: `exit ${a.exit}` };
    return null;
  }
  if (a.source === "session" && a.event === "exited") {
    if (a.signal !== undefined) return { kind: "signal", text: plain(a.signal) };
    if (a.exit !== undefined && a.exit !== 0) return { kind: "failed", text: `exit ${a.exit}` };
  }
  return null;
}

function entryItem(a: Action): HTMLElement {
  const st = entryStatus(a);
  const failed = st !== null && (st.kind === "failed" || st.kind === "signal");
  const text = entryText(a);
  const who = whoLabel(a);
  const time = new Date(a.time);
  return h(
    "li",
    {
      class: "action",
      "data-source": a.source,
      "data-seq": a.seq,
      "data-failed": failed ? "true" : null,
      title: Number.isNaN(time.getTime()) ? null : time.toLocaleString(),
    },
    h(
      "div",
      { class: "action-meta" },
      h("span", { class: "action-time" }, timeLabel(a.time)),
      h("span", { class: `source ${a.source}` }, a.source),
      st !== null ? h("span", { class: `pill ${st.kind}`, title: st.title ?? null }, st.text) : null,
      a.source === "agent" ? h("span", { class: "action-took" }, shortDuration(a.duration_ms)) : null,
      who !== null ? h("span", { class: "action-who muted agent-text", title: who }, who) : null,
    ),
    h("div", { class: `action-text agent-text${a.source === "agent" && a.event === undefined ? " mono" : ""}`, title: text }, text),
    a.error !== undefined && a.error !== "" ? h("div", { class: "action-error agent-text" }, plain(a.error)) : null,
  );
}
