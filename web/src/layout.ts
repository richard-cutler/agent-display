// Device-pixel layout of the viewer's noVNC canvas: the scale and
// position that give every desktop pixel a whole number of device
// pixels, at any device pixel ratio, and the scroll positions that keep
// it so.
//
// CrispLayout reads and replaces private parts of noVNC's RFB object, so
// the exact @novnc/novnc version in package.json is load-bearing. On an
// upgrade, check that these still exist and behave as described here:
// RFB._updateScale (runs on every size or scaling change, sets the
// display scale and then forces a layout), RFB._screenSize, RFB._screen,
// RFB._canvas, and on RFB._display: scale, _scale, width, height and
// _rescale (sets the canvas's CSS size). A missing one turns the crisp
// layout off and leaves noVNC's own; the specs in e2e/mock/crisp.spec.ts
// and pointer.spec.ts then fail.
import type RFB from "@novnc/novnc";

export type ScaleMode = "fit" | "actual" | "resize";

/**
 * Device pixels per desktop pixel at 1:1: the nearest whole number to
 * the device pixel ratio, at least 1. At a ratio of 1, 2 or 3 that is
 * one desktop pixel per CSS pixel; at 1.25 or 1.5 the desktop is drawn
 * at 1 or 2 device pixels per pixel, so it stays sharp but looks a
 * little smaller or larger than other pages.
 */
export function actualDeviceScale(dpr = devicePixelRatio || 1): number {
  return Math.max(1, Math.round(dpr));
}

/**
 * Device pixels per desktop pixel for Fit: the largest scale that fits
 * the area, but above 1 only whole numbers, so a small desktop is
 * enlarged only by 2x, 3x and so on and never blurred by a fractional
 * upscale. Below 1 it scales down freely.
 */
function fitDeviceScale(areaW: number, areaH: number, fbW: number, fbH: number, dpr = devicePixelRatio || 1): number {
  if (!(areaW > 0 && areaH > 0 && fbW > 0 && fbH > 0)) return 0;
  const f = Math.min(areaW / fbW, areaH / fbH) * dpr;
  return f >= 1 ? Math.floor(f + 1e-6) : f;
}

/**
 * The spacing, in CSS pixels, of positions that fall on whole device
 * pixels and that the browser can also lay out exactly. Chromium places
 * boxes in 1/64 CSS pixel steps, so 1/3 or 0.8 of a pixel can't be
 * placed; the smallest whole number of CSS pixels that is a whole number
 * of device pixels always can: 1 at ratios 1, 2 and 3, 2 at 1.5, 4 at
 * 1.25.
 */
function pixelGrid(dpr: number): number {
  for (let m = 1; m <= 64; m++) {
    if (Math.abs(m * dpr - Math.round(m * dpr)) < 1e-6) return m;
  }
  return 1;
}

/** The parts of noVNC's RFB object CrispLayout reads and replaces. */
interface RfbLayout {
  _display?: { scale: number; _scale: number; width: number; height: number; _rescale?: (f: number) => void };
  _screen?: HTMLElement;
  _canvas?: HTMLCanvasElement;
  _updateScale?: () => void;
  _screenSize?: () => { w: number; h: number };
}

/** The crisp layout of one view's canvas, across its connections. */
export class CrispLayout {
  /** Device pixels per desktop pixel that layout chose; 0 before it ran. */
  private dev = 0;
  /** Whether the canvas is laid out so that every desktop pixel covers whole device pixels. */
  exact = false;

  /** scale: the view's current scaling mode. */
  constructor(private scale: () => ScaleMode) {}

  /** Lays the canvas out again, for a change noVNC doesn't see (the device pixel ratio). */
  relayout(r: RFB): void {
    this.layout(r as unknown as RfbLayout);
  }

  /**
   * Wraps noVNC's _updateScale, which runs whenever the desktop or its
   * area changes size and when the scaling mode changes, so that after
   * noVNC has scaled the canvas, layout picks the scale and
   * position in whole device pixels; and the display's _rescale, which
   * sets the canvas's CSS size, so that the size style chose stays.
   * noVNC maps pointer positions through the same display scale, so
   * clicks stay where they land.
   *
   * Inside _updateScale noVNC first sets its own scale (1 at 1:1) and
   * then forces a layout (_fixScrollbars). Applied to the canvas, that
   * scale would be laid out for a moment at the wrong size, and a canvas
   * that shrinks clamps the scroll position: a scroll near the end jumps
   * back, even when layout then restores the same size. So the
   * scale noVNC picks there is only recorded, and the canvas is sized
   * once, by layout.
   */
  hook(r: RFB): void {
    const ri = r as unknown as RfbLayout;
    const orig = ri._updateScale;
    const d = ri._display;
    if (typeof orig !== "function" || d === undefined || typeof d._rescale !== "function") return;
    const rescale = d._rescale;
    this.layoutKey = "";
    let deferred = false;
    ri._updateScale = () => {
      deferred = true;
      try {
        orig.call(ri);
      } finally {
        deferred = false;
      }
      if (this.layout(ri)) return;
      // No crisp layout (no desktop or no area yet): noVNC's own scale.
      rescale.call(d, d._scale);
      this.style(ri);
    };
    d._rescale = (f: number) => {
      if (deferred) {
        d._scale = f;
        return;
      }
      rescale.call(d, f);
      this.style(ri);
    };
    const screen = ri._screen;
    screen?.addEventListener(
      "scroll",
      () => {
        this.scrolledAt = performance.now();
      },
      { passive: true },
    );
    screen?.addEventListener(
      "scrollend",
      () => {
        this.scrolledAt = null;
        this.snapScroll(screen);
      },
      { passive: true },
    );
    // Resize desktop asks for the area's size in device pixels divided
    // by the same whole factor as 1:1 (actualDeviceScale), so the
    // desktop stays sharp at a fractional device pixel ratio: at 125% it
    // gets one desktop pixel per device pixel, at 150% one per 2x2.
    const screenSize = ri._screenSize;
    if (typeof screenSize === "function") {
      ri._screenSize = () => {
        const z = screenSize.call(ri);
        if (this.scale() !== "resize") return z;
        const dpr = devicePixelRatio || 1;
        const k = actualDeviceScale(dpr);
        return { w: Math.floor((z.w * dpr) / k), h: Math.floor((z.h * dpr) / k) };
      };
    }
  }

  /** Lays the canvas out in whole device pixels; false when there is nothing to lay out yet. */
  private layout(ri: RfbLayout): boolean {
    const d = ri._display;
    const screen = ri._screen;
    const canvas = ri._canvas;
    if (d === undefined || screen === undefined || canvas === undefined) return false;
    const fw = d.width;
    const fh = d.height;
    const rect = screen.getBoundingClientRect();
    if (!(fw > 0 && fh > 0) || !(rect.width > 0 && rect.height > 0)) return false;
    const dpr = devicePixelRatio || 1;
    // Resize desktop is drawn as 1:1; the size it asks for matches (hook's _screenSize).
    const dev = this.scale() === "fit" ? fitDeviceScale(rect.width, rect.height, fw, fh, dpr) : actualDeviceScale(dpr);
    if (!(dev > 0)) return false;
    this.dev = dev;
    // The setter calls _rescale, which calls style.
    if (d.scale !== dev / dpr) d.scale = dev / dpr;
    else this.style(ri);
    const cw = (fw * dev) / dpr;
    const ch = (fh * dev) / dpr;
    // Centered when smaller than the area, else at its start; either way
    // on a whole device pixel of the page (pixelGrid).
    const grid = pixelGrid(dpr);
    const at = (start: number, area: number, size: number) => {
      const want = size < area ? start + (area - size) / 2 : start;
      let snapped = size < area ? Math.round(want / grid) * grid : Math.ceil(want / grid - 1e-6) * grid;
      // Rounded to before the area's start: the next step after it.
      if (snapped < start) snapped = Math.ceil(want / grid - 1e-6) * grid;
      return Math.max(0, snapped - start);
    };
    const left = at(rect.left, rect.width, cw);
    const top = at(rect.top, rect.height, ch);
    // A canvas larger than the area scrolls. The canvas stays on whole
    // device pixels at scroll offsets that are whole grid steps
    // (snapScroll), so the margin on the far side makes the largest
    // offset one too: scrolled to the end, the far edge shows whole.
    // The drawn canvas (cw) can be up to a grid step wider than its
    // layout box (style rounds that to the nearest step), so the
    // end is taken at cw rounded up to a whole step, and the margin
    // also covers what the drawn canvas adds past the layout box.
    let right = 0;
    let bottom = 0;
    if (this.exact) {
      const mod = (v: number) => ((v % grid) + grid) % grid;
      const box = (v: number) => Math.max(grid, Math.round(v / grid) * grid); // style's layout size
      const lw = Math.max(grid, Math.ceil(cw / grid - 1e-6) * grid);
      const lh = Math.max(grid, Math.ceil(ch / grid - 1e-6) * grid);
      const viewRight = rect.left + screen.clientLeft + screen.clientWidth;
      const viewBottom = rect.top + screen.clientTop + screen.clientHeight;
      const endX = rect.left + left + lw;
      const endY = rect.top + top + lh;
      if (endX > viewRight + 0.01) right = lw - box(cw) + mod(viewRight - endX);
      if (endY > viewBottom + 0.01) bottom = lh - box(ch) + mod(viewBottom - endY);
    }
    const margin = `${top}px ${right}px ${bottom}px ${left}px`;
    if (canvas.style.margin !== margin) canvas.style.margin = margin;
    // A pass with the same inputs as the last one lays out the same
    // canvas, so the scroll position is as much on the grid as it was:
    // snapped at its last scrollend, or about to be at the next one.
    const key = [
      fw,
      fh,
      rect.left,
      rect.top,
      rect.width,
      rect.height,
      screen.clientWidth,
      screen.clientHeight,
      dpr,
      this.scale(),
      this.exact,
    ].join(" ");
    const changed = key !== this.layoutKey;
    this.layoutKey = key;
    if (changed && !this.scrolling()) this.snapScroll(screen);
    return true;
  }

  /** The inputs of the last layout pass, for telling whether a pass changed anything. */
  private layoutKey = "";

  /** When the scroll area last scrolled, while no scrollend has followed. */
  private scrolledAt: number | null = null;

  /**
   * Whether the scroll area is scrolling: a scroll event came less than
   * half a second ago and scrollend hasn't followed it. The time limit
   * covers a scroll that never gets a scrollend (one the browser clamped
   * to a smaller area).
   */
  private scrolling(): boolean {
    return this.scrolledAt !== null && performance.now() - this.scrolledAt < 500;
  }

  /**
   * Moves the scroll area's scroll position to the nearest whole grid
   * step (pixelGrid), where the canvas starts on a whole device pixel.
   * At 1.5 an odd scroll offset is half a device pixel and the desktop
   * is resampled. It runs when scrolling ends, and after a layout that
   * changed something unless a scroll is under way: writing the
   * position stops a smooth scroll where it is, and the snap at its
   * scrollend puts it on the grid anyway (the largest offsets are whole
   * steps, so a scroll to the end needs none).
   */
  private snapScroll(screen: HTMLElement): void {
    if (!this.exact) return;
    const grid = pixelGrid(devicePixelRatio || 1);
    if (grid === 1) return;
    const snap = (v: number, max: number) => {
      let t = Math.round(v / grid) * grid;
      if (t > max) t = Math.floor(max / grid) * grid;
      return Math.max(0, t);
    };
    const x = snap(screen.scrollLeft, screen.scrollWidth - screen.clientWidth);
    const y = snap(screen.scrollTop, screen.scrollHeight - screen.clientHeight);
    if (x !== screen.scrollLeft) screen.scrollLeft = x;
    if (y !== screen.scrollTop) screen.scrollTop = y;
  }

  /**
   * Sizes the canvas so that a whole number of device pixels per
   * desktop pixel is exact. A CSS size of fw*dev/dpr pixels is usually
   * not a size Chromium can lay out (it places boxes in 1/64 pixel
   * steps), and the canvas is then drawn a fraction of a pixel too
   * small or large, which resamples a column here and there. So the
   * layout size is rounded to a whole number of pixelGrid steps, which
   * Chromium places exactly, and a scale transform takes it to exactly
   * fw*dev device pixels. Any other scale is left as noVNC sets it.
   */
  private style(ri: RfbLayout): void {
    const d = ri._display;
    const canvas = ri._canvas;
    if (d === undefined || canvas === undefined) return;
    const dpr = devicePixelRatio || 1;
    const dev = this.dev;
    const fw = d.width;
    const fh = d.height;
    const st = canvas.style;
    const whole = dev >= 1 && Math.abs(dev - Math.round(dev)) < 1e-9 && Math.abs(d._scale - dev / dpr) < 1e-9 && fw > 0 && fh > 0;
    if (!whole) {
      // noVNC's own size, in case an earlier whole layout rounded it.
      this.exact = false;
      if (st.transform !== "") st.transform = "";
      if (fw > 0 && fh > 0 && d._scale > 0) {
        const width = `${d._scale * fw}px`;
        const height = `${d._scale * fh}px`;
        if (st.width !== width) st.width = width;
        if (st.height !== height) st.height = height;
      }
      return;
    }
    const grid = pixelGrid(dpr);
    const vw = (fw * dev) / dpr;
    const vh = (fh * dev) / dpr;
    const lw = Math.max(grid, Math.round(vw / grid) * grid);
    const lh = Math.max(grid, Math.round(vh / grid) * grid);
    const width = `${lw}px`;
    const height = `${lh}px`;
    const transform = lw === vw && lh === vh ? "" : `scale(${vw / lw}, ${vh / lh})`;
    if (st.width !== width) st.width = width;
    if (st.height !== height) st.height = height;
    if (st.transformOrigin !== "0px 0px") st.transformOrigin = "0px 0px";
    if (st.transform !== transform) st.transform = transform;
    this.exact = true;
  }
}

/**
 * Whether a canvas is drawn crisp: its layout gives each desktop pixel
 * exactly n by n device pixels and it starts on a device pixel. The size
 * is checked to a hundredth of a device pixel over the whole canvas.
 */
export function drawnCrisp(c: HTMLCanvasElement): boolean {
  if (!(c.width > 0 && c.height > 0)) return false;
  const dpr = devicePixelRatio || 1;
  const r = c.getBoundingClientRect();
  const n = Math.round((r.width * dpr) / c.width);
  const near = (v: number) => Math.abs(v - Math.round(v)) < 0.01;
  return (
    n >= 1 &&
    Math.abs(r.width * dpr - n * c.width) < 0.01 &&
    Math.abs(r.height * dpr - n * c.height) < 0.01 &&
    near(r.left * dpr) &&
    near(r.top * dpr)
  );
}
