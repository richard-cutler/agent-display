// Resize desktop changes the desktop's size for everyone, so leaving it
// puts the size back. This keeps what "back" is for one viewer: the size
// the dashboard says it will restore (HeaderRestore), or else the size
// the desktop had when this viewer entered Resize desktop.
import { getSessionDetail } from "./api";
import type { ScaleMode } from "./layout";
import type { RfbConn } from "./rfb";

type Size = { w: number; h: number };

/** What the restore logic asks its viewer. */
export interface RestoreHost {
  name: string;
  conn(): RfbConn | null;
  scale(): ScaleMode;
  destroyed(): boolean;
  /** A lookup answered, so what the Resize note says may have changed. */
  changed(): void;
}

/** The lookups of the restore size for one Resize desktop entry. */
interface FromLookup {
  /** The newest answer's size; null while none named one. */
  from: Size | null;
  /** The request number of the answer applied. */
  seq: number;
  /** Some lookup has answered (or failed). */
  known: boolean;
  /** Resolves when known becomes true. */
  ready: Promise<void>;
  done: () => void;
}

function newLookup(): FromLookup {
  let done = () => {};
  const ready = new Promise<void>((r) => {
    done = r;
  });
  return { from: null, seq: 0, known: false, ready, done };
}

export class ResizeRestore {
  /** The desktop's size when Resize desktop was entered; put back when it is left. */
  from: Size | null = null;
  /**
   * The lookups of the size the dashboard will put the desktop back to
   * (HeaderRestore) for this Resize desktop entry; null outside Resize.
   */
  private look: FromLookup | null = null;
  /** The desktop size the lookup was last asked at, so each size is asked once. */
  private askedAt = "";
  /** Numbers the lookups, so a late answer never replaces a newer one. */
  private seq = 0;
  private timer: ReturnType<typeof setTimeout> | null = null;

  constructor(private host: RestoreHost) {}

  /** A lookup is under way and none has answered for this entry yet. */
  get pending(): boolean {
    return this.look !== null && !this.look.known;
  }

  /** The size leaving Resize desktop puts the desktop back to, as far as is known. */
  get target(): Size | null {
    return this.pending ? null : (this.look?.from ?? this.from);
  }

  /**
   * Leaving Resize desktop: asks the desktop to go back to the size the
   * dashboard will restore, or else the size it had when Resize was
   * entered. Until the dashboard has answered once for this entry, the
   * own size may be wrong (another viewer's resize), so the request
   * waits for that answer, up to a second. With wait false the stream
   * is closing: the dashboard restores then, so nothing is sent before
   * the answer.
   */
  restore(wait: boolean): void {
    const look = this.look;
    const own = this.from;
    const conn = this.host.conn();
    this.from = null;
    this.clear();
    const send = () => {
      const from = look?.from ?? own;
      if (from !== null) conn?.requestSize(from.w, from.h);
    };
    if (look === null || look.known) {
      send();
      return;
    }
    if (!wait) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const late = new Promise<void>((r) => {
      timer = setTimeout(r, 1000);
    });
    void Promise.race([look.ready, late]).then(() => {
      clearTimeout(timer);
      // Not if the stream changed or this viewer is in Resize desktop again.
      if (this.host.destroyed() || this.host.conn() !== conn || this.host.scale() === "resize") return;
      send();
    });
  }

  /** Forgets the lookups of the current entry. */
  clear(): void {
    this.look = null;
    this.askedAt = "";
    this.stop();
  }

  /**
   * In Resize desktop, asks the dashboard which size it will restore,
   * once on entering and again once the desktop's size has settled
   * after a change (the first resize from any viewer is what sets it).
   * The lookup also scans the session's processes, so a run of size
   * changes asks once, 300 ms after the last.
   */
  check(force = false): void {
    if (this.host.scale() !== "resize" || this.host.destroyed()) return;
    const size = this.host.conn()?.fbSize() ?? null;
    const at = size === null ? "" : `${size.w}x${size.h}`;
    if (!force && at === this.askedAt) return;
    this.askedAt = at;
    if (force || this.look === null) this.look = newLookup();
    const look = this.look;
    const ask = () => {
      const seq = ++this.seq;
      const done = (restore: Size | null) => {
        // Answers can arrive out of order: keep the newest request's.
        if (seq < look.seq) return;
        look.seq = seq;
        if (restore !== null) look.from = restore;
        look.known = true;
        look.done();
        if (this.look === look) this.host.changed();
      };
      getSessionDetail(this.host.name).then(
        ({ restore }) => done(restore),
        () => done(null),
      );
    };
    this.stop();
    if (force) {
      ask();
      return;
    }
    this.timer = setTimeout(() => {
      this.timer = null;
      if (this.look === look) ask();
    }, 300);
  }

  /** Cancels a lookup that is waiting for the size to settle. */
  stop(): void {
    if (this.timer !== null) clearTimeout(this.timer);
    this.timer = null;
  }
}
