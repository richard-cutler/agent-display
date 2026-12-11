// A PNG snapshot of a desktop drawn on a canvas, refreshed every 5 s
// while active and the tab is visible; a hidden tab takes no snapshots
// and takes one as soon as it is shown again. createImageBitmap decodes
// the bytes without a URL, so the CSP's img-src needs nothing beyond
// 'self'. Fetches go through the profile-wide screenshot slots
// (limit.ts).
import { screenshotURL } from "./api";
import { fetchWithTimeout, shotTimeoutMs, withShotSlot } from "./limit";

const snapshotMs = 5000;

/** Snapshots waiting for the tab to be shown, each once. */
const waitingVisible = new Set<Snapshot>();
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState !== "visible") return;
  const all = [...waitingVisible];
  waitingVisible.clear();
  for (const s of all) s.shown();
});

export class Snapshot {
  readonly canvas: HTMLCanvasElement;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private active = false;
  private gen = 0;
  /** The gen that waits for the tab to be shown. */
  private waitGen = -1;
  /** Set once a picture has been drawn. */
  drawn = false;

  constructor(
    private name: string,
    private width: () => number,
    label: string,
  ) {
    this.canvas = document.createElement("canvas");
    this.canvas.className = "snapshot";
    this.canvas.width = 0;
    this.canvas.height = 0;
    this.canvas.setAttribute("role", "img");
    this.canvas.setAttribute("aria-label", label);
  }

  setActive(on: boolean): void {
    if (on === this.active) return;
    this.active = on;
    this.gen++;
    if (this.timer !== null) clearTimeout(this.timer);
    this.timer = null;
    waitingVisible.delete(this);
    if (on) void this.take(this.gen);
  }

  /** The tab was shown while this snapshot waited for it. */
  shown(): void {
    if (this.waitGen === this.gen && this.active) void this.take(this.gen);
  }

  /** Copies another canvas (the live view's last frame) onto this one. */
  copyFrom(src: HTMLCanvasElement): void {
    if (src.width === 0 || src.height === 0) return;
    this.canvas.width = src.width;
    this.canvas.height = src.height;
    this.canvas.getContext("2d")?.drawImage(src, 0, 0);
    this.mark();
  }

  private mark(): void {
    this.drawn = true;
    this.canvas.setAttribute("data-drawn", "");
  }

  private async take(gen: number): Promise<void> {
    if (document.visibilityState === "hidden") {
      this.waitGen = gen;
      waitingVisible.add(this);
      return;
    }
    try {
      const w = Math.min(1280, Math.max(320, Math.ceil((this.width() * devicePixelRatio) / 160) * 160));
      const r = await withShotSlot(() =>
        gen === this.gen ? fetchWithTimeout(screenshotURL(this.name, w), shotTimeoutMs) : Promise.reject(new Error("stale")),
      );
      if (!r.ok) throw new Error(String(r.status));
      const bmp = await createImageBitmap(await r.blob());
      if (gen !== this.gen) {
        bmp.close();
        return;
      }
      this.canvas.width = bmp.width;
      this.canvas.height = bmp.height;
      this.canvas.getContext("2d")?.drawImage(bmp, 0, 0);
      bmp.close();
      this.mark();
    } catch {
      // The next round tries again; a stopped session leaves the grid.
    } finally {
      if (gen === this.gen && this.active) this.timer = setTimeout(() => void this.take(gen), snapshotMs);
    }
  }
}
