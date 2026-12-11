// A minimal RFB 3.8 server on a WebSocket, standing in for the
// dashboard's bridge to a session's Xvnc, on a real socket so the page's
// own WebSocket code runs: version, security None, ServerInit, then one
// framebuffer update (an ExtendedDesktopSize rectangle so noVNC may
// resize, an RRE background with a few blocks, and a small Raw
// gradient). It parses every client message the bridge allows and
// records the input it gets, on view-only streams too, so specs can
// check that the page never sends input it shouldn't. Like the bridge,
// it sends no Tight, JPEG or cursor encodings, so noVNC needs no data:
// URLs.
import { crc32, deflateSync } from "node:zlib";
import type { WebSocket } from "ws";

export interface RfbInput {
  keys: number;
  /** Keysyms of key-down events, in order. */
  keysyms: number[];
  /** Every key event: keysym, down, and when it arrived (ms). */
  keyEvents: [number, boolean, number][];
  pointers: number;
  /** Positions of the pointer events, in order. */
  pointerAt: [number, number][];
  cuts: string[];
  resizes: [number, number][];
  /** Messages the bridge would reject. */
  bad: number;
}

export function newInput(): RfbInput {
  return { keys: 0, keysyms: [], keyEvents: [], pointers: 0, pointerAt: [], cuts: [], resizes: [], bad: 0 };
}

export type Color = [number, number, number];

export interface RfbOptions {
  width: number;
  height: number;
  name: string;
  color: Color;
  input: RfbInput;
  /** Called when the desktop size changes through SetDesktopSize. */
  onResize?: (w: number, h: number) => void;
  /** Draw the checker pattern (checkerPixel) over the whole desktop, for pixel-exact checks. */
  checker?: boolean;
}

/**
 * The checker pattern's pixel at (x, y) inside it: alternating black and
 * white single pixels, with a colored stripe every 8 columns, so any
 * blur or off-by-one shows.
 */
export function checkerPixel(x: number, y: number): Color {
  if (x % 8 === 7) return [255, 0, 0];
  return (x + y) % 2 === 0 ? [0, 0, 0] : [255, 255, 255];
}

function u16(n: number): Buffer {
  const b = Buffer.alloc(2);
  b.writeUInt16BE(n);
  return b;
}

function u32(n: number): Buffer {
  const b = Buffer.alloc(4);
  b.writeUInt32BE(n >>> 0);
  return b;
}

function s32(n: number): Buffer {
  const b = Buffer.alloc(4);
  b.writeInt32BE(n);
  return b;
}

function rectHead(x: number, y: number, w: number, h: number, enc: number): Buffer {
  return Buffer.concat([u16(x), u16(y), u16(w), u16(h), s32(enc)]);
}

// Pixels are in the client's format; noVNC asks for 32 bpp, depth 24,
// little-endian, red at shift 0: bytes R, G, B, padding.
function px([r, g, b]: Color): Buffer {
  return Buffer.from([r, g, b, 0]);
}

export class RfbConn {
  private buf = Buffer.alloc(0);
  private phase: "version" | "security" | "init" | "normal" = "version";
  private w: number;
  private h: number;
  private sentFull = false;
  private ws: WebSocket;
  private o: RfbOptions;

  constructor(ws: WebSocket, o: RfbOptions) {
    this.ws = ws;
    this.o = o;
    this.w = o.width;
    this.h = o.height;
    ws.on("message", (m: Buffer | ArrayBuffer | Buffer[]) => {
      const b = Buffer.isBuffer(m) ? m : Array.isArray(m) ? Buffer.concat(m) : Buffer.from(m);
      this.recv(b);
    });
    ws.send(Buffer.from("RFB 003.008\n", "latin1"));
  }

  get size(): [number, number] {
    return [this.w, this.h];
  }

  /** ServerCutText, as a copy on the desktop would send. */
  cutText(text: string): void {
    if (this.phase !== "normal") return;
    const data = Buffer.from(text, "latin1");
    this.ws.send(Buffer.concat([Buffer.from([3, 0, 0, 0]), u32(data.length), data]));
  }

  /** The desktop changed size on its own (another viewer resized it). */
  serverResize(w: number, h: number): void {
    this.w = w;
    this.h = h;
    if (this.phase === "normal") this.update(0);
  }

  /**
   * A FramebufferUpdate holding only an ExtendedDesktopSize rectangle at
   * the current size (reason 0), as a server sends when its screen layout
   * is reported again without a change. noVNC resizes to the same size.
   */
  sameSize(): void {
    if (this.phase !== "normal") return;
    const screen = Buffer.concat([Buffer.from([1, 0, 0, 0]), u32(1), u16(0), u16(0), u16(this.w), u16(this.h), u32(0)]);
    this.ws.send(Buffer.concat([Buffer.from([0, 0]), u16(1), rectHead(0, 0, this.w, this.h, -308), screen]));
  }

  private recv(b: Buffer): void {
    this.buf = Buffer.concat([this.buf, b]);
    for (;;) {
      const n = this.step();
      if (n === 0) return;
      this.buf = this.buf.subarray(n);
    }
  }

  // step handles one message at the head of the buffer and returns its
  // length, or 0 when more bytes are needed.
  private step(): number {
    const b = this.buf;
    switch (this.phase) {
      case "version":
        if (b.length < 12) return 0;
        if (b.subarray(0, 12).toString("latin1") !== "RFB 003.008\n") this.o.input.bad++;
        this.phase = "security";
        this.ws.send(Buffer.from([1, 1]));
        return 12;
      case "security":
        if (b.length < 1) return 0;
        this.phase = "init";
        this.ws.send(u32(0));
        return 1;
      case "init": {
        if (b.length < 1) return 0;
        this.phase = "normal";
        const name = Buffer.from(this.o.name, "utf8");
        const format = Buffer.from([32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0]);
        this.ws.send(Buffer.concat([u16(this.w), u16(this.h), format, u32(name.length), name]));
        return 1;
      }
      case "normal":
        return this.message(b);
    }
  }

  private message(b: Buffer): number {
    if (b.length < 1) return 0;
    const input = this.o.input;
    switch (b[0]) {
      case 0: // SetPixelFormat
        return b.length < 20 ? 0 : 20;
      case 2: {
        // SetEncodings
        if (b.length < 4) return 0;
        const n = 4 + 4 * b.readUInt16BE(2);
        return b.length < n ? 0 : n;
      }
      case 3: // FramebufferUpdateRequest
        if (b.length < 10) return 0;
        if (b[1] === 0 || !this.sentFull) this.update();
        return 10;
      case 4: // KeyEvent
        if (b.length < 8) return 0;
        input.keys++;
        if (b[1] === 1) input.keysyms.push(b.readUInt32BE(4));
        input.keyEvents.push([b.readUInt32BE(4), b[1] === 1, Date.now()]);
        return 8;
      case 5: // PointerEvent
        if (b.length < 6) return 0;
        input.pointers++;
        input.pointerAt.push([b.readUInt16BE(2), b.readUInt16BE(4)]);
        return 6;
      case 6: {
        // ClientCutText; a negative length is the extended form.
        if (b.length < 8) return 0;
        const len = Math.abs(b.readInt32BE(4));
        if (b.length < 8 + len) return 0;
        input.cuts.push(b.subarray(8, 8 + len).toString("latin1"));
        return 8 + len;
      }
      case 150: // EnableContinuousUpdates
        return b.length < 10 ? 0 : 10;
      case 248: {
        // ClientFence
        if (b.length < 9) return 0;
        const n = 9 + (b[8] ?? 0);
        return b.length < n ? 0 : n;
      }
      case 251: {
        // SetDesktopSize
        if (b.length < 8) return 0;
        const n = 8 + 16 * (b[6] ?? 0);
        if (b.length < n) return 0;
        this.w = b.readUInt16BE(2);
        this.h = b.readUInt16BE(4);
        input.resizes.push([this.w, this.h]);
        this.o.onResize?.(this.w, this.h);
        this.update(1);
        return n;
      }
      case 255: // QEMU extended key event
        if (b.length < 12) return 0;
        input.keys++;
        if (b[3] === 1) input.keysyms.push(b.readUInt32BE(4));
        return 12;
      default:
        input.bad++;
        this.ws.close(4001, "message not allowed");
        return b.length;
    }
  }

  // update sends the whole screen: the desktop size (reason 0 for the
  // server's own, 1 answering a SetDesktopSize), an RRE background with
  // blocks, and a 64x36 Raw gradient in the bottom right corner.
  private update(reason = 0): void {
    this.sentFull = true;
    const { w, h } = this;
    const screen = Buffer.concat([Buffer.from([1, 0, 0, 0]), u32(1), u16(0), u16(0), u16(w), u16(h), u32(0)]);
    const blocks: [number, number, number, number, Color][] = [
      [Math.floor(w * 0.05), Math.floor(h * 0.08), Math.floor(w * 0.5), Math.floor(h * 0.12), [240, 240, 245]],
      [Math.floor(w * 0.05), Math.floor(h * 0.3), Math.floor(w * 0.9), Math.floor(h * 0.55), [250, 250, 250]],
      [Math.floor(w * 0.1), Math.floor(h * 0.4), Math.floor(w * 0.3), Math.floor(h * 0.06), this.o.color],
    ];
    const rre = Buffer.concat([
      rectHead(0, 0, w, h, 2),
      u32(blocks.length),
      px([32, 36, 48]),
      ...blocks.map(([x, y, bw, bh, c]) => Buffer.concat([px(c), u16(x), u16(y), u16(bw), u16(bh)])),
    ]);
    const rw = Math.min(64, w);
    const rh = Math.min(36, h);
    const raw = Buffer.alloc(rw * rh * 4);
    for (let y = 0; y < rh; y++) {
      for (let x = 0; x < rw; x++) {
        const i = (y * rw + x) * 4;
        raw[i] = (x * 4) & 255;
        raw[i + 1] = (y * 7) & 255;
        raw[i + 2] = 200;
      }
    }
    const rects = [
      Buffer.concat([rectHead(reason, 0, w, h, -308), screen]),
      rre,
      Buffer.concat([rectHead(w - rw, h - rh, rw, rh, 0), raw]),
    ];
    if (this.o.checker === true) {
      const c = Buffer.alloc(w * h * 4);
      for (let y = 0; y < h; y++) {
        for (let x = 0; x < w; x++) px(checkerPixel(x, y)).copy(c, (y * w + x) * 4);
      }
      rects.push(Buffer.concat([rectHead(0, 0, w, h, 0), c]));
    }
    this.ws.send(Buffer.concat([Buffer.from([0, 0]), u16(rects.length), ...rects]));
  }
}

/** A PNG of a desktop in a session's color with a lighter band, for screenshots. */
export function png(width: number, height: number, [r, g, b]: Color): Buffer {
  const row = 1 + width * 3;
  const raw = Buffer.alloc(row * height);
  for (let y = 0; y < height; y++) {
    raw[y * row] = 0;
    const band = y > height * 0.3 && y < height * 0.85;
    for (let x = 0; x < width; x++) {
      const i = y * row + 1 + x * 3;
      const inner = band && x > width * 0.05 && x < width * 0.95;
      raw[i] = inner ? 250 : y < height * 0.08 ? 32 : r;
      raw[i + 1] = inner ? 250 : y < height * 0.08 ? 36 : g;
      raw[i + 2] = inner ? 250 : y < height * 0.08 ? 48 : b;
    }
  }
  const chunk = (type: string, data: Buffer) => {
    const t = Buffer.from(type, "latin1");
    return Buffer.concat([u32(data.length), t, data, u32(crc32(Buffer.concat([t, data])))]);
  };
  const ihdr = Buffer.concat([u32(width), u32(height), Buffer.from([8, 2, 0, 0, 0])]);
  return Buffer.concat([
    Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
    chunk("IHDR", ihdr),
    chunk("IDAT", deflateSync(raw)),
    chunk("IEND", Buffer.alloc(0)),
  ]);
}
