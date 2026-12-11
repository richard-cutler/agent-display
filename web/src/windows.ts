// The viewer's windows list: the desktop's windows, polled while the
// panel shows them; a click focuses a window on the desktop.
import { APIRequestError, type Window as DesktopWindow, focusWindow, getWindows } from "./api";
import { h, icon, setText } from "./dom";
import { classLabel, errorText, plain } from "./format";
import { toast } from "./ui";

const windowsPollMs = 3000;

/** What the list asks its viewer. */
export interface WindowsHost {
  name: string;
  /** The viewer is open and its session hasn't ended. */
  live(): boolean;
  /** The session is known to the dashboard and has a desktop. */
  ready(): boolean;
  /** Someone can see the list: the panel is open and the tab visible. */
  visible(): boolean;
  viewOnly(): boolean;
}

export class WindowsList {
  readonly list: HTMLElement;
  readonly empty: HTMLElement;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private gen = 0;
  /** What the list shows, to skip refreshes that change nothing. */
  private key = "";
  /** The window id that holds the list's one tab stop. */
  private stop: string | null = null;

  constructor(private host: WindowsHost) {
    this.list = h("ul", { class: "windows", "data-testid": "windows", "aria-label": "Windows; arrow keys move between them" });
    this.list.addEventListener("keydown", this.onKey);
    this.empty = h("p", { class: "muted small", hidden: true }, "No windows open");
  }

  /** Loads the list now and keeps polling it while the viewer is live. */
  async load(): Promise<void> {
    if (this.timer !== null) clearTimeout(this.timer);
    this.timer = null;
    const gen = ++this.gen;
    if (!this.host.live() || !this.host.ready()) return;
    // Polled only while someone can see the list.
    const visible = this.host.visible();
    try {
      if (visible) {
        const w = await getWindows(this.host.name);
        if (gen === this.gen) this.render(w.windows);
      }
    } catch (e) {
      if (gen === this.gen && !(e instanceof APIRequestError && e.status === 404)) {
        this.list.replaceChildren();
        this.key = "";
        this.empty.hidden = false;
        setText(this.empty, "Couldn't list windows");
      }
    } finally {
      if (gen === this.gen && this.host.live()) {
        this.timer = setTimeout(() => void this.load(), windowsPollMs);
      }
    }
  }

  /**
   * The windows list, by window id, which is stable and roughly the
   * order they were opened; the focused window is marked, not moved, so
   * a click never slides another window under the pointer. It is one tab stop;
   * the arrow keys, Home and End move within it (a roving tabindex), so
   * a desktop with fifty windows doesn't put fifty stops before the rest
   * of the panel. A refresh that changes nothing leaves the list alone,
   * and one that does keeps the keyboard on the same window.
   */
  private render(list: DesktopWindow[]): void {
    const viewOnly = this.host.viewOnly();
    const sorted = [...list].sort((a, b) => windowOrder(a.id, b.id));
    const key = JSON.stringify([viewOnly, sorted]);
    this.empty.hidden = sorted.length > 0;
    setText(this.empty, "No windows open");
    if (key === this.key) return;
    this.key = key;
    const active = document.activeElement;
    const hadFocus = active instanceof HTMLElement && this.list.contains(active);
    const focusedID = hadFocus ? active.getAttribute("data-id") : null;
    const items = sorted.map((w) => {
      const title = plain(w.title) || "(untitled)";
      const b = h(
        "button",
        {
          type: "button",
          class: "window",
          "data-id": w.id,
          "aria-current": w.focused ? "true" : null,
          title: `${title}\n${plain(w.class)} · pid ${w.pid} · ${w.width}×${w.height} at ${w.x},${w.y}`,
          disabled: viewOnly,
        },
        icon("window"),
        h(
          "span",
          { class: "window-text" },
          h("span", { class: "window-title agent-text" }, title),
          h("span", { class: "window-class agent-text" }, plain(classLabel(w.class)) || "unknown"),
        ),
        w.focused ? h("span", { class: "focused-mark" }, "focused") : null,
      );
      b.tabIndex = -1;
      b.addEventListener("click", () => void this.focusWin(w));
      b.addEventListener("focus", () => this.rovingTo(b));
      return h("li", null, b);
    });
    this.list.replaceChildren(...items);
    const buttons = this.buttons();
    const keep =
      (focusedID !== null ? buttons.find((b) => b.getAttribute("data-id") === focusedID) : undefined) ??
      (this.stop !== null ? buttons.find((b) => b.getAttribute("data-id") === this.stop) : undefined) ??
      buttons[0];
    if (keep !== undefined) {
      this.rovingTo(keep);
      if (hadFocus) keep.focus({ preventScroll: true });
    }
  }

  private buttons(): HTMLButtonElement[] {
    return [...this.list.querySelectorAll<HTMLButtonElement>("button.window")];
  }

  private rovingTo(b: HTMLButtonElement): void {
    for (const o of this.buttons()) o.tabIndex = o === b ? 0 : -1;
    this.stop = b.getAttribute("data-id");
  }

  private onKey = (e: KeyboardEvent) => {
    const buttons = this.buttons();
    if (buttons.length === 0) return;
    const i = buttons.indexOf(document.activeElement as HTMLButtonElement);
    let next: number;
    switch (e.key) {
      case "ArrowDown":
        next = Math.min(buttons.length - 1, i + 1);
        break;
      case "ArrowUp":
        next = Math.max(0, i - 1);
        break;
      case "Home":
        next = 0;
        break;
      case "End":
        next = buttons.length - 1;
        break;
      default:
        return;
    }
    e.preventDefault();
    e.stopPropagation();
    const b = buttons[next];
    if (b === undefined) return;
    this.rovingTo(b);
    b.focus();
  };

  private async focusWin(w: DesktopWindow): Promise<void> {
    try {
      await focusWindow(this.host.name, w.id);
    } catch (e) {
      toast(`Couldn't focus the window: ${errorText(e)}`, "error");
    }
    await this.load();
  }

  /** Ends the polling; an answer still on its way is ignored. */
  destroy(): void {
    if (this.timer !== null) clearTimeout(this.timer);
    this.timer = null;
    this.gen++;
  }
}

/** Orders window ids ("0x..." or decimal) by number. */
function windowOrder(a: string, b: string): number {
  const na = Number(a);
  const nb = Number(b);
  if (Number.isFinite(na) && Number.isFinite(nb) && na !== nb) return na - nb;
  return a < b ? -1 : a > b ? 1 : 0;
}
