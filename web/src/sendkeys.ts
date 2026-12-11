// The viewer's Send keys menu: key combinations the browser or the
// window system keeps for itself, sent to the desktop as key events.
import type RFB from "@novnc/novnc";
import { h, icon } from "./dom";

// X keysyms and DOM codes for the menu's keys.
const K = {
  ctrl: [0xffe3, "ControlLeft"],
  alt: [0xffe9, "AltLeft"],
  shift: [0xffe1, "ShiftLeft"],
  superL: [0xffeb, "MetaLeft"],
  tab: [0xff09, "Tab"],
  f4: [0xffc1, "F4"],
  w: [0x0077, "KeyW"],
  t: [0x0074, "KeyT"],
  print: [0xff61, "PrintScreen"],
  esc: [0xff1b, "Escape"],
  del: [0xffff, "Delete"],
} as const satisfies Record<string, readonly [number, string]>;

type Key = (typeof K)[keyof typeof K];

/** Sends one combination on a connection. */
export type Press = (r: RFB) => void;

interface SendKey {
  label: string;
  keys: string[];
  send: Press;
}

/** How long the modifiers of a combination stay down after its key is released. */
const comboReleaseMs = 80;

/**
 * Presses the modifiers, then presses and releases the last key, and
 * releases the modifiers comboReleaseMs later. A window manager that
 * grabs the keyboard on the key (openbox's Alt+Tab switcher) misses a
 * modifier release that arrives right behind it and keeps the switcher
 * open.
 */
function combo(...keys: Key[]): Press {
  return (r) => {
    const mods = keys.slice(0, -1);
    const last = keys.at(-1);
    if (last === undefined) return;
    for (const [sym, code] of mods) r.sendKey(sym, code, true);
    r.sendKey(last[0], last[1], true);
    r.sendKey(last[0], last[1], false);
    if (mods.length === 0) return;
    setTimeout(() => {
      for (const [sym, code] of [...mods].reverse()) r.sendKey(sym, code, false);
    }, comboReleaseMs);
  };
}

const sendKeys: SendKey[] = [
  { label: "Ctrl+Alt+Del", keys: ["Ctrl", "Alt", "Del"], send: combo(K.ctrl, K.alt, K.del) },
  { label: "Ctrl+W", keys: ["Ctrl", "W"], send: combo(K.ctrl, K.w) },
  { label: "Ctrl+T", keys: ["Ctrl", "T"], send: combo(K.ctrl, K.t) },
  { label: "Alt+Tab", keys: ["Alt", "Tab"], send: combo(K.alt, K.tab) },
  { label: "Alt+F4", keys: ["Alt", "F4"], send: combo(K.alt, K.f4) },
  { label: "Super", keys: ["Super"], send: combo(K.superL) },
  { label: "Print Screen", keys: ["PrtSc"], send: combo(K.print) },
  { label: "Escape", keys: ["Esc"], send: combo(K.esc) },
];

/**
 * The Send keys button and its menu. The menu is one tab stop: the arrow
 * keys, Home and End move between its items (a roving tabindex), and
 * Escape closes it and puts the keyboard back on the button.
 */
export class SendKeysMenu {
  /** The button with its menu, for the toolbar. */
  readonly el: HTMLElement;
  private btn: HTMLButtonElement;
  private menu: HTMLElement;
  private items: HTMLButtonElement[] = [];

  /** send: called with the chosen combination once the menu has closed. */
  constructor(send: (press: Press) => void) {
    this.menu = h("div", { class: "menu", role: "menu", hidden: true, "aria-label": "Send keys" });
    for (const k of sendKeys) {
      const item = h(
        "button",
        { type: "button", role: "menuitem", class: "menu-item" },
        h("span", null, k.label),
        h("span", { class: "keys" }, ...k.keys.map((x) => h("kbd", null, x))),
      );
      item.tabIndex = -1;
      item.addEventListener("click", () => {
        this.close();
        send(k.send);
      });
      this.items.push(item);
      this.menu.append(item);
    }
    this.menu.addEventListener("keydown", this.onMenuKey);
    this.btn = h(
      "button",
      {
        type: "button",
        class: "btn",
        "aria-haspopup": "menu",
        "aria-expanded": "false",
        title: "Send key combinations the browser keeps for itself",
      },
      icon("keyboard"),
      "Send keys",
      icon("chevronDown", "icon caret"),
    );
    this.btn.addEventListener("click", (e) => {
      e.stopPropagation();
      if (this.menu.hidden) this.open();
      else this.close();
    });
    this.btn.addEventListener("keydown", (e) => {
      if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
      e.preventDefault();
      e.stopPropagation();
      this.open(e.key === "ArrowUp" ? this.items.length - 1 : 0);
    });
    this.el = h("div", { class: "menu-anchor live-only" }, this.btn, this.menu);
    // The keyboard left the menu for another control.
    this.el.addEventListener("focusout", (e) => {
      if (e.relatedTarget instanceof Node && !this.el.contains(e.relatedTarget)) this.close();
    });
    document.addEventListener("click", this.onDocClick);
  }

  get isOpen(): boolean {
    return !this.menu.hidden;
  }

  setDisabled(disabled: boolean): void {
    this.btn.disabled = disabled;
  }

  /** Opens the menu with the keyboard on the item at index at. */
  private open(at = 0): void {
    this.menu.hidden = false;
    this.btn.setAttribute("aria-expanded", "true");
    this.moveTo(at);
  }

  /** Closes the menu; with refocus the keyboard goes back to the button. */
  close(refocus = false): void {
    if (this.menu.hidden) return;
    this.menu.hidden = true;
    this.btn.setAttribute("aria-expanded", "false");
    if (refocus) this.btn.focus();
  }

  private moveTo(i: number): void {
    const item = this.items[i];
    if (item === undefined) return;
    for (const o of this.items) o.tabIndex = o === item ? 0 : -1;
    item.focus();
  }

  private onMenuKey = (e: KeyboardEvent) => {
    const n = this.items.length;
    const i = this.items.indexOf(document.activeElement as HTMLButtonElement);
    let next: number;
    switch (e.key) {
      case "ArrowDown":
        next = (i + 1) % n;
        break;
      case "ArrowUp":
        next = i <= 0 ? n - 1 : i - 1;
        break;
      case "Home":
        next = 0;
        break;
      case "End":
        next = n - 1;
        break;
      case "Escape":
        e.preventDefault();
        e.stopPropagation();
        this.close(true);
        return;
      default:
        return;
    }
    e.preventDefault();
    e.stopPropagation();
    this.moveTo(next);
  };

  private onDocClick = (e: MouseEvent) => {
    if (!this.menu.hidden && !(e.target instanceof Node && this.menu.contains(e.target))) this.close();
  };

  destroy(): void {
    document.removeEventListener("click", this.onDocClick);
  }
}
