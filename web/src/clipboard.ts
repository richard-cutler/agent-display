// Two-way clipboard sync for the interactive viewer:
//
//   - Browser to desktop: when the viewer gains focus, read the browser
//     clipboard and send it if it changed; also on paste events.
//   - Desktop to browser: the desktop's clipboard is written to the
//     browser's only for the session in the interactive viewer, while
//     the page has focus. Grid tiles and view-only streams never write.
//   - Without the Clipboard API or its permission, a paste box and a
//     "desktop clipboard" pane with a Copy button take over, and the
//     status says why.
//   - At most maxClipboardBytes per transfer, the session's limit.
import { h, icon, setText, toggle } from "./dom";
import { bytesLabel } from "./format";

/** proto.MaxClipText: one byte under 1 MiB of UTF-8. */
const maxClipboardBytes = (1 << 20) - 1;

export type ClipStatus = "synced" | "prompt" | "denied" | "insecure" | "unsupported" | "viewonly" | "offline" | "toolarge";

const statusText: Record<ClipStatus, string> = {
  synced: "Syncs both ways while this tab has focus",
  prompt: "Waiting for clipboard permission",
  denied: "Clipboard permission denied; use the box below",
  insecure: "Sync needs localhost or HTTPS; use the box below",
  unsupported: "This browser can't sync the clipboard; use the box below",
  viewonly: "Off while view only",
  offline: "Not connected",
  toolarge: "Clipboard too large to send",
};

function utf8Len(s: string): number {
  return new TextEncoder().encode(s).length;
}

function isDenied(e: unknown): boolean {
  return e instanceof DOMException && (e.name === "NotAllowedError" || e.name === "SecurityError");
}

export interface ClipTarget {
  /** Sends text to the desktop; false if there is no interactive connection. */
  send(text: string): boolean;
}

export class ClipboardSync {
  readonly el: HTMLElement;
  private statusEl: HTMLElement;
  private dot: HTMLElement;
  private note: HTMLElement;
  private pasteBox: HTMLTextAreaElement;
  private pasteBtn: HTMLButtonElement;
  private fallback: HTMLElement;
  private desktopPane: HTMLElement;
  private desktopText: HTMLTextAreaElement;
  private desktopMeta: HTMLElement;
  private copyBtn: HTMLButtonElement;

  private permission: "granted" | "prompt" | "denied" | "unknown" = "unknown";
  private failed = false;
  private interactive = false;
  private connected = false;
  /** The last text seen on either side, so neither side echoes the other. */
  private lastBrowser: string | null = null;
  private lastDesktop: string | null = null;
  private reading = false;
  /**
   * A read was turned down while the permission was still being asked
   * for (Chromium rejects the read that raises its prompt, even when the
   * person then allows it). The read is tried again when the permission
   * changes and on the next focus or pointer press.
   */
  private retryRead = false;
  private retryTimer: ReturnType<typeof setTimeout> | null = null;
  private destroyed = false;
  /** The permission and its change listener, removed by destroy. */
  private perm: { status: PermissionStatus; onChange: () => void } | null = null;
  /** Desktop text that arrived while sync was off, written to the browser once it is on. */
  private pendingDesktop: string | null = null;
  /** Bytes of the last text that was over the limit and not sent; cleared by the next send. */
  private tooLarge: number | null = null;

  constructor(private target: ClipTarget) {
    this.dot = h("span", { class: "dot" });
    this.statusEl = h("span", { class: "clip-status-text", "data-testid": "clipboard-status" });
    this.note = h("p", { class: "note", hidden: true });
    this.pasteBox = h("textarea", {
      class: "paste-box",
      rows: 3,
      placeholder: "Paste here, then send it to the desktop",
      "aria-label": "Text to send to the desktop",
      spellcheck: "false",
    });
    this.pasteBtn = h("button", { type: "button", class: "btn" }, "Send to desktop");
    this.pasteBtn.addEventListener("click", () => {
      const t = this.pasteBox.value;
      if (t !== "" && this.sendToDesktop(t, true)) this.pasteBox.value = "";
    });
    this.pasteBox.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) {
        e.preventDefault();
        this.pasteBtn.click();
      }
    });
    this.fallback = h("div", { class: "clip-fallback", hidden: true }, this.pasteBox, h("div", { class: "row end" }, this.pasteBtn));

    this.desktopText = h("textarea", {
      class: "desktop-clip",
      rows: 3,
      readonly: true,
      "aria-label": "Desktop clipboard",
      "data-testid": "desktop-clipboard",
      spellcheck: "false",
    });
    this.desktopMeta = h("span", { class: "muted small" });
    this.copyBtn = h("button", { type: "button", class: "btn" }, icon("copy"), "Copy");
    this.copyBtn.addEventListener("click", () => void this.copyDesktop());
    this.desktopPane = h(
      "div",
      { class: "clip-desktop", hidden: true },
      h("div", { class: "row between" }, h("span", { class: "sublabel" }, "Desktop clipboard"), this.desktopMeta),
      this.desktopText,
      h("div", { class: "row end" }, this.copyBtn),
    );

    this.el = h(
      "div",
      { class: "clipboard" },
      h("div", { class: "clip-status" }, this.dot, this.statusEl),
      this.note,
      this.fallback,
      this.desktopPane,
    );
    void this.watchPermission();
    this.render();
  }

  private async watchPermission(): Promise<void> {
    if (!this.apiAvailable()) return;
    try {
      const p = await navigator.permissions.query({ name: "clipboard-read" as PermissionName });
      if (this.destroyed) return;
      const set = () => {
        this.permission = p.state;
        if (p.state === "granted") this.failed = false;
        this.render();
        if (p.state === "granted" && this.retryRead) void this.pull();
      };
      p.addEventListener("change", set);
      this.perm = { status: p, onChange: set };
      set();
    } catch {
      // Firefox has no clipboard-read permission; reading works on a user gesture.
    }
  }

  private apiAvailable(): boolean {
    return window.isSecureContext && navigator.clipboard !== undefined && typeof navigator.clipboard.readText === "function";
  }

  get status(): ClipStatus {
    if (!this.connected) return "offline";
    if (!this.interactive) return "viewonly";
    if (!window.isSecureContext) return "insecure";
    if (!this.apiAvailable()) return "unsupported";
    if (this.permission === "denied" || this.failed) return "denied";
    if (this.permission === "prompt") return "prompt";
    if (this.tooLarge !== null) return "toolarge";
    return "synced";
  }

  /** The connection changed: connected or not, interactive or view only. */
  setConnection(connected: boolean, interactive: boolean): void {
    this.connected = connected;
    this.interactive = interactive;
    this.render();
  }

  private render(): void {
    const s = this.status;
    setText(
      this.statusEl,
      s === "toolarge" && this.tooLarge !== null
        ? `Clipboard too large to send (${this.tooLarge} bytes; the limit is just under 1 MiB)`
        : statusText[s],
    );
    this.dot.className = `dot ${s === "synced" ? "ok" : s === "viewonly" || s === "offline" ? "off" : s === "prompt" ? "wait" : "warn"}`;
    this.el.setAttribute("data-status", s);
    const manual = s === "denied" || s === "insecure" || s === "unsupported" || s === "prompt";
    this.fallback.hidden = !manual;
    this.pasteBtn.disabled = !this.connected || !this.interactive;
    this.pasteBox.disabled = !this.interactive;
    this.desktopPane.hidden = this.lastDesktop === null;
  }

  private setNote(text: string | null): void {
    this.note.hidden = text === null;
    setText(this.note, text ?? "");
  }

  private sendToDesktop(text: string, manual: boolean): boolean {
    if (!this.connected || !this.interactive) return false;
    const n = utf8Len(text);
    if (n > maxClipboardBytes) {
      this.tooLarge = n;
      this.setNote(manual ? `This text is ${n} bytes, over the limit of ${maxClipboardBytes} bytes; not sent.` : null);
      this.render();
      return false;
    }
    if (!this.target.send(text)) return false;
    this.tooLarge = null;
    this.lastDesktop = text;
    if (!manual) this.lastBrowser = text;
    this.setNote(null);
    this.showDesktop(text);
    return true;
  }

  /** Browser to desktop: read the clipboard on focus and send it if it changed. */
  async pull(): Promise<void> {
    if (this.status !== "synced" && this.status !== "prompt" && this.status !== "toolarge") return;
    if (this.reading || !document.hasFocus()) return;
    this.reading = true;
    let rejected = false;
    try {
      const t = await navigator.clipboard.readText();
      this.failed = false;
      this.stopRetry();
      // The read went through, so the person allowed it; Chromium may
      // send the permission's change event late or not at all.
      if (this.permission === "prompt") this.permission = "granted";
      // Desktop text that came while waiting is newer than what was on
      // the browser's clipboard before, so it goes first.
      const pending = this.pendingDesktop;
      this.pendingDesktop = null;
      if (pending !== null && pending === this.lastDesktop) {
        this.lastBrowser = t;
        if (pending !== t) {
          try {
            await navigator.clipboard.writeText(pending);
            this.lastBrowser = pending;
          } catch {
            // left as it was; the desktop pane still has the text
          }
        }
      } else if (t !== this.lastBrowser) {
        this.lastBrowser = t;
        if (t !== "" && t !== this.lastDesktop) this.sendToDesktop(t, false);
      }
    } catch (e) {
      rejected = isDenied(e);
    } finally {
      this.reading = false;
      this.render();
    }
    if (rejected) await this.afterRejectedRead();
  }

  /**
   * Retries a read that was waiting for permission, on a focus or a
   * pointer press in the viewer. Does nothing otherwise, so ordinary
   * clicks don't read the clipboard.
   */
  retry(): void {
    if (this.retryRead) void this.pull();
  }

  /**
   * A read was rejected. It only means denied when the permission says
   * so: while the prompt is still up the read is tried again later.
   */
  private async afterRejectedRead(): Promise<void> {
    let state: PermissionState | null = null;
    try {
      state = (await navigator.permissions.query({ name: "clipboard-read" as PermissionName })).state;
    } catch {
      state = null;
    }
    if (state === "prompt" || state === "granted") {
      this.permission = state;
      this.retryRead = true;
      this.scheduleRetry();
    } else {
      // Denied, or no permission to ask about (Firefox).
      if (state === "denied") this.permission = "denied";
      this.failed = true;
      this.stopRetry();
    }
    this.render();
  }

  /**
   * Looks at the permission again every second while a read waits, for
   * browsers that don't send its change event, and reads once it is
   * granted.
   */
  private scheduleRetry(): void {
    if (this.retryTimer !== null || this.destroyed) return;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null;
      if (!this.retryRead || this.destroyed) return;
      // Not while the tab is hidden: it starts again when it is shown.
      if (document.hidden) {
        document.addEventListener("visibilitychange", this.onShown);
        return;
      }
      void navigator.permissions
        .query({ name: "clipboard-read" as PermissionName })
        .then((p) => {
          if (!this.retryRead) return;
          if (p.state === "denied") {
            this.permission = "denied";
            this.stopRetry();
            this.render();
            return;
          }
          if (p.state === "granted" && this.permission !== "granted") {
            this.permission = "granted";
            this.render();
          }
          if (p.state === "granted") void this.pull();
          this.scheduleRetry();
        })
        .catch(() => undefined);
    }, 1000);
  }

  private onShown = () => {
    if (document.hidden) return;
    document.removeEventListener("visibilitychange", this.onShown);
    if (this.retryRead) this.scheduleRetry();
  };

  private stopRetry(): void {
    this.retryRead = false;
    if (this.retryTimer !== null) clearTimeout(this.retryTimer);
    this.retryTimer = null;
    document.removeEventListener("visibilitychange", this.onShown);
  }

  /** Stops the permission checks and listeners; the viewer is gone. */
  destroy(): void {
    this.destroyed = true;
    this.stopRetry();
    if (this.perm !== null) this.perm.status.removeEventListener("change", this.perm.onChange);
    this.perm = null;
  }

  /** A paste event in the viewer (outside the desktop's own key handling). */
  paste(text: string): void {
    if (text === "" || text === this.lastDesktop) return;
    this.lastBrowser = text;
    this.sendToDesktop(text, false);
  }

  /** Desktop to browser: noVNC's clipboard event on the interactive stream. */
  async fromDesktop(text: string): Promise<void> {
    if (!this.interactive) return;
    this.lastDesktop = text;
    this.showDesktop(text);
    if (this.status === "prompt") this.pendingDesktop = text;
    if ((this.status !== "synced" && this.status !== "toolarge") || !document.hasFocus()) return;
    this.pendingDesktop = null;
    if (text === this.lastBrowser) return;
    try {
      await navigator.clipboard.writeText(text);
      this.lastBrowser = text;
    } catch (e) {
      if (isDenied(e)) {
        this.failed = true;
        this.render();
      }
    }
  }

  private showDesktop(text: string): void {
    this.desktopText.value = text;
    setText(this.desktopMeta, bytesLabel(utf8Len(text)));
    this.render();
  }

  private async copyDesktop(): Promise<void> {
    const text = this.desktopText.value;
    let ok = false;
    if (this.apiAvailable()) {
      try {
        await navigator.clipboard.writeText(text);
        this.lastBrowser = text;
        ok = true;
      } catch {
        ok = false;
      }
    }
    if (!ok) {
      // Without the Clipboard API, a selected textarea and execCommand
      // still copy on a click.
      this.desktopText.focus();
      this.desktopText.select();
      try {
        ok = document.execCommand("copy");
      } catch {
        ok = false;
      }
      this.desktopText.setSelectionRange(0, 0);
    }
    const label = this.copyBtn.lastChild;
    if (label !== null) label.textContent = ok ? "Copied" : "Copy failed";
    toggle(this.copyBtn, "data-done", ok);
    setTimeout(() => {
      if (label !== null) label.textContent = "Copy";
      toggle(this.copyBtn, "data-done", false);
    }, 1500);
  }
}
