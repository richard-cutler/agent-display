// The grid: one tile per session. Visible tiles go live (view-only
// noVNC) in grid order up to the live cap; the rest, tiles out of view
// and tiles in a background tab show PNG snapshots every 5 s.
import { type APISession, sessionHash } from "./api";
import { askBadgeText, askBadgeTitle, isAsking, pageTitle } from "./ask";
import { h, icon, setText, toggle } from "./dom";
import { ownerLabel, plain, shortPath, since } from "./format";
import type { Leases } from "./leases";
import { RfbConn } from "./rfb";
import { Snapshot } from "./snapshot";
import type { Store } from "./store";
import { drivingTitle } from "./ui";

/** How long a tab may be hidden before its tiles let their streams go. */
const hiddenMs = 10_000;

/** Numbers the tiles, for the ids their links are labeled by. */
let tileSeq = 0;

class Tile {
  readonly el: HTMLElement;
  private link: HTMLAnchorElement;
  private box: HTMLElement;
  private snap: Snapshot;
  private nameEl: HTMLElement;
  /**
   * The link's description for a screen reader: owner, directory, uptime
   * and badges in one sentence. Hidden, and read through aria-describedby.
   */
  private descEl: HTMLElement;
  private uptimeEl: HTMLElement;
  private ownerEl: HTMLElement;
  private cwdEl: HTMLElement;
  private viewersEl: HTMLElement;
  private viewersN: HTMLElement;
  private drivingEl: HTMLElement;
  private askEl: HTMLElement;
  private stateEl: HTMLElement;
  private liveDot: HTMLElement;
  private me = Symbol("tile");
  private conn: RfbConn | null = null;
  private live = false;
  /** The stream said the session ended; the removed event follows. */
  private gone = false;
  private destroyed = false;
  private inView = false;
  private rank = 0;
  private io: IntersectionObserver;

  constructor(
    public s: APISession,
    private leases: Leases,
    private hidden: () => boolean,
  ) {
    this.snap = new Snapshot(s.name, () => this.box.clientWidth || 400, `Snapshot of ${s.name}`);
    this.box = h("div", { class: "screen-box tile-live", "aria-hidden": "true" });
    this.drivingEl = h("span", { class: "badge driving", title: drivingTitle }, icon("pointer"), "Person driving");
    this.askEl = h("span", { class: "badge asking", title: askBadgeTitle, "data-testid": "ask-badge" }, icon("ask"), askBadgeText);
    this.viewersN = h("span");
    this.viewersEl = h("span", { class: "badge viewers" }, icon("eye"), this.viewersN);
    this.stateEl = h("span", { class: "badge state" });
    const id = `tile-${++tileSeq}`;
    this.nameEl = h("span", { class: "tile-name", id: `${id}-name` });
    this.descEl = h("span", { id: `${id}-desc`, hidden: true });
    this.uptimeEl = h("span", { class: "tile-uptime", title: "Uptime" });
    this.ownerEl = h("span", { class: "tile-owner agent-text" });
    this.cwdEl = h("span", { class: "tile-cwd agent-text" });
    this.liveDot = h("span", { class: "live-dot" });
    this.link = h(
      "a",
      { class: "tile-link", href: sessionHash(s.name), "aria-labelledby": `${id}-name`, "aria-describedby": `${id}-desc` },
      h(
        "div",
        { class: "tile-screen" },
        this.snap.canvas,
        this.box,
        h("div", { class: "tile-badges" }, this.askEl, this.drivingEl, this.stateEl, h("span", { class: "grow" }), this.viewersEl),
      ),
      h(
        "div",
        { class: "tile-meta" },
        h("div", { class: "tile-line" }, this.liveDot, this.nameEl, h("span", { class: "grow" }), this.uptimeEl),
        h("div", { class: "tile-line sub" }, this.ownerEl, h("span", { class: "sep", "aria-hidden": "true" }, "·"), this.cwdEl),
      ),
    );
    this.el = h("article", { class: "tile", "data-name": s.name, "data-testid": "tile" }, this.link, this.descEl);
    this.io = new IntersectionObserver((entries) => {
      const e = entries[entries.length - 1];
      if (e === undefined) return;
      this.inView = e.isIntersecting;
      this.sync();
    });
    this.io.observe(this.el);
    this.update(s);
  }

  setRank(rank: number): void {
    this.rank = rank;
    this.sync();
  }

  update(s: APISession): void {
    this.s = s;
    setText(this.nameEl, s.name);
    setText(this.ownerEl, ownerLabel(s.owner));
    this.ownerEl.title = plain(s.owner.cmdline.join(" "));
    setText(this.cwdEl, shortPath(s.cwd));
    this.cwdEl.title = plain(s.cwd);
    setText(this.viewersN, String(s.viewers));
    this.viewersEl.hidden = s.viewers === 0;
    this.viewersEl.title = s.viewers === 1 ? "1 viewer" : `${s.viewers} viewers`;
    this.drivingEl.hidden = !s.human_active;
    toggle(this.el, "data-driving", s.human_active);
    const asking = isAsking(s);
    this.askEl.hidden = !asking;
    toggle(this.el, "data-asking", asking);
    const state = s.state !== "ready" ? s.state : !s.registered ? "reconnecting" : "";
    this.stateEl.hidden = state === "";
    setText(
      this.stateEl,
      state === "starting" ? "Starting" : state === "stopping" ? "Stopping" : state === "reconnecting" ? "Reconnecting" : "",
    );
    this.tick();
    this.sync();
  }

  /** Once a second, and after every update: the uptime and the link's description. */
  tick(): void {
    const s = this.s;
    setText(this.uptimeEl, since(s.started_at));
    const state = this.stateEl.hidden ? null : this.stateEl.textContent;
    const parts = [
      `Owner ${ownerLabel(s.owner)}`,
      `directory ${plain(s.cwd)}`,
      `up ${since(s.started_at)}`,
      isAsking(s) ? "needs you: the agent asked a question" : null,
      s.human_active ? "person driving" : null,
      s.viewers > 0 ? (s.viewers === 1 ? "1 viewer" : `${s.viewers} viewers`) : null,
      state !== null && state !== "" ? state.toLowerCase() : null,
    ];
    setText(this.descEl, parts.filter((p) => p !== null).join(", "));
  }

  /** Decides between live and snapshot after any change. */
  sync(): void {
    if (this.destroyed) return;
    const eligible = this.inView && !this.hidden() && this.s.state === "ready";
    if (eligible) this.leases.want(this.me, this.rank);
    else this.leases.drop(this.me);
    const held = eligible && this.leases.held(this.me);
    if (held && this.conn === null) {
      const conn = new RfbConn(this.box, {
        name: this.s.name,
        viewOnly: true,
        scale: "fit",
        interactive: false,
        tile: true,
        onState: (st) => {
          if (this.conn !== conn) return;
          if (st.kind === "ended" || st.kind === "notfound" || st.kind === "forbidden") this.gone = true;
          this.setLive(st.kind === "connected");
        },
        onDrop: () => this.keepFrame(),
      });
      this.conn = conn;
      conn.start();
    } else if (!held && this.conn !== null) {
      const conn = this.conn;
      this.conn = null;
      this.keepFrame();
      this.setLive(false);
      void conn.stop().then(() => this.leases.release(this.me));
    }
    this.snap.setActive(this.snapshotWanted());
  }

  /** Snapshots only of a ready desktop; a starting one has nothing to show yet. */
  private snapshotWanted(): boolean {
    return this.inView && !this.live && !this.gone && this.s.state === "ready";
  }

  private keepFrame(): void {
    const c = this.box.querySelector("canvas");
    if (c !== null) this.snap.copyFrom(c);
  }

  private setLive(on: boolean): void {
    if (on === this.live) return;
    this.live = on;
    toggle(this.el, "data-live", on);
    this.liveDot.title = on ? "Live" : "Snapshot, refreshed every 5 s";
    this.snap.setActive(this.snapshotWanted());
  }

  destroy(): void {
    this.destroyed = true;
    this.io.disconnect();
    this.leases.drop(this.me);
    this.snap.setActive(false);
    const conn = this.conn;
    this.conn = null;
    if (conn !== null) void conn.stop().then(() => this.leases.release(this.me));
    this.el.remove();
  }
}

export class GridView {
  readonly el: HTMLElement;
  private list: HTMLElement;
  private empty: HTMLElement;
  private count: HTMLElement;
  private banner: HTMLElement;
  private tiles = new Map<string, Tile>();
  private unsub: () => void;
  private unsubLeases: () => void;
  private hiddenLong = false;
  private hideTimer: ReturnType<typeof setTimeout> | null = null;
  private ticker: ReturnType<typeof setInterval>;
  private active = true;

  constructor(
    private store: Store,
    private leases: Leases,
    header: HTMLElement,
  ) {
    this.count = h("span", { class: "count", "data-testid": "session-count" });
    header.querySelector(".topbar-title")?.append(this.count);
    this.banner = h("div", { class: "banner", role: "status", hidden: true });
    this.list = h("div", { class: "grid", "data-testid": "grid" });
    this.empty = h(
      "div",
      { class: "empty", hidden: true, "data-testid": "empty" },
      h("div", { class: "empty-art", "aria-hidden": "true" }, icon("terminal", "icon big")),
      h("h2", null, "No sessions running"),
      h(
        "p",
        null,
        "Start a desktop with ",
        h("code", null, "agent-display session"),
        ", then run programs on it with ",
        h("code", null, "agent-display run -- CMD"),
        ". It shows up here as soon as it's ready.",
      ),
      h("p", { class: "muted small" }, "The dashboard exits a few seconds after the last session ends."),
    );
    this.el = h("div", { class: "grid-page" }, this.banner, this.list, this.empty);
    this.unsub = store.subscribe(() => this.render());
    this.unsubLeases = leases.subscribe(() => {
      for (const t of this.tiles.values()) t.sync();
    });
    document.addEventListener("visibilitychange", this.onVisibility);
    // Uptime shows seconds for the first minute, so it ticks every second.
    this.ticker = setInterval(() => {
      for (const t of this.tiles.values()) t.tick();
    }, 1000);
    this.render();
  }

  private onVisibility = () => {
    if (this.hideTimer !== null) clearTimeout(this.hideTimer);
    this.hideTimer = null;
    if (document.visibilityState === "hidden") {
      this.hideTimer = setTimeout(() => {
        this.hiddenLong = true;
        this.syncAll();
      }, hiddenMs);
    } else {
      if (this.hiddenLong) {
        this.hiddenLong = false;
        this.syncAll();
      }
    }
  };

  private isHidden = () => this.hiddenLong || !this.active;

  /** The grid stays in the DOM under the viewer but lets its streams go. */
  setActive(on: boolean): void {
    if (on === this.active) return;
    this.active = on;
    this.el.hidden = !on;
    this.syncAll();
  }

  private syncAll(): void {
    for (const t of this.tiles.values()) t.sync();
  }

  private render(): void {
    const sessions = this.store.list();
    const names = new Set(sessions.map((s) => s.name));
    for (const [name, t] of this.tiles) {
      if (!names.has(name)) {
        t.destroy();
        this.tiles.delete(name);
      }
    }
    sessions.forEach((s, i) => {
      let t = this.tiles.get(s.name);
      if (t === undefined) {
        t = new Tile(s, this.leases, this.isHidden);
        this.tiles.set(s.name, t);
      } else {
        t.update(s);
      }
      if (this.list.children[i] !== t.el) this.list.insertBefore(t.el, this.list.children[i] ?? null);
      t.setRank(i);
    });
    const loaded = this.store.loaded;
    this.empty.hidden = !loaded || sessions.length > 0;
    this.list.hidden = sessions.length === 0;
    setText(this.count, loaded ? (sessions.length === 1 ? "1 session" : `${sessions.length} sessions`) : "");
    const st = this.store.stream;
    this.banner.hidden = st !== "lost" && st !== "full";
    setText(
      this.banner,
      st === "lost"
        ? "Lost the connection to the dashboard. Retrying…"
        : st === "full"
          ? "Too many open streams: the dashboard has no room for this tab's session list. Close other dashboard tabs; this one tries again."
          : "",
    );
    if (this.active) pageTitle(this.store, loaded && sessions.length > 0 ? `agent-display (${sessions.length})` : "agent-display");
  }

  destroy(): void {
    this.unsub();
    this.unsubLeases();
    clearInterval(this.ticker);
    if (this.hideTimer !== null) clearTimeout(this.hideTimer);
    document.removeEventListener("visibilitychange", this.onVisibility);
    for (const t of this.tiles.values()) t.destroy();
    this.tiles.clear();
    this.el.remove();
  }
}
