// Live connection leases: a tab holds at most max live desktop streams
// (dashboard.max_live_tiles). Each live stream costs the dashboard a
// bridge and the browser decoding, so the viewer ranks first, then
// visible tiles in grid order; everything else shows snapshots.
//
// A consumer that loses its lease is draining: its slot stays taken
// until it reports its socket closed, or drainMs passes, so the tab
// never holds more than max sockets even for a moment.

const drainMs = 5000;

export const viewerRank = -1;

export class Leases {
  private wants = new Map<symbol, number>();
  private granted = new Set<symbol>();
  private draining = new Map<symbol, ReturnType<typeof setTimeout>>();
  private listeners = new Set<() => void>();

  constructor(private max: number) {}

  setMax(max: number): void {
    if (max === this.max) return;
    this.max = max;
    this.recompute();
  }

  subscribe(l: () => void): () => void {
    this.listeners.add(l);
    return () => this.listeners.delete(l);
  }

  want(me: symbol, rank: number): void {
    if (this.wants.get(me) === rank) return;
    this.wants.set(me, rank);
    this.recompute();
  }

  drop(me: symbol): void {
    if (!this.wants.delete(me)) return;
    this.recompute();
  }

  /** release says the consumer's socket is closed, so its slot is free. */
  release(me: symbol): void {
    const t = this.draining.get(me);
    if (t === undefined) return;
    clearTimeout(t);
    this.draining.delete(me);
    this.recompute();
  }

  held(me: symbol): boolean {
    return this.granted.has(me);
  }

  private recompute(): void {
    const desired = [...this.wants.entries()]
      .sort((a, b) => a[1] - b[1])
      .slice(0, this.max)
      .map(([s]) => s);
    const keep = new Set(desired);
    for (const s of this.granted) {
      if (!keep.has(s) && !this.draining.has(s)) {
        this.draining.set(
          s,
          setTimeout(() => this.release(s), drainMs),
        );
      }
    }
    const next = new Set([...this.granted].filter((s) => keep.has(s)));
    const room = this.max - this.draining.size;
    for (const s of desired) {
      if (next.size >= room) break;
      if (!this.draining.has(s)) next.add(s);
    }
    const same = next.size === this.granted.size && [...next].every((s) => this.granted.has(s));
    if (same) return;
    this.granted = next;
    for (const l of [...this.listeners]) l();
  }
}
