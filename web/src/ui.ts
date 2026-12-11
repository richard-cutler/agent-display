// Shared widgets: segmented controls, toasts, the shortcut help dialog.
import { h, icon } from "./dom";

export interface Segment<T extends string> {
  value: T;
  label: string;
  title?: string;
}

/** A radio group drawn as a segmented control, with arrow-key movement. */
export function segmented<T extends string>(
  label: string,
  segments: Segment<T>[],
  value: T,
  onChange: (v: T) => void,
): { el: HTMLElement; set: (v: T) => void; setDisabled: (v: T, d: boolean) => void } {
  const el = h("div", { class: "segmented", role: "radiogroup", "aria-label": label });
  const buttons = new Map<T, HTMLButtonElement>();
  let current = value;
  const set = (v: T) => {
    current = v;
    for (const [k, b] of buttons) {
      b.setAttribute("aria-checked", String(k === v));
      b.tabIndex = k === v ? 0 : -1;
    }
  };
  for (const s of segments) {
    const b = h("button", { type: "button", role: "radio", title: s.title, "data-value": s.value }, s.label);
    b.addEventListener("click", () => {
      if (b.disabled || s.value === current) return;
      set(s.value);
      onChange(s.value);
    });
    buttons.set(s.value, b);
    el.append(b);
  }
  el.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    const vals = segments.map((s) => s.value).filter((v) => !buttons.get(v)!.disabled);
    const i = vals.indexOf(current);
    const next = vals[(i + (e.key === "ArrowRight" ? 1 : -1) + vals.length) % vals.length];
    if (next === undefined || next === current) return;
    set(next);
    buttons.get(next)!.focus();
    onChange(next);
  });
  set(value);
  return {
    el,
    set,
    setDisabled: (v, d) => {
      const b = buttons.get(v);
      if (b !== undefined) b.disabled = d;
    },
  };
}

/** The tooltip of a "Person driving" badge. */
export const drivingTitle = "A person is using this desktop";

let toastHost: HTMLElement | null = null;

/** A short message at the bottom of the window. */
export function toast(text: string, kind: "info" | "error" = "info"): void {
  if (toastHost === null) {
    toastHost = h("div", { class: "toasts", role: "status", "aria-live": "polite" });
    document.body.append(toastHost);
  }
  const t = h("div", { class: `toast ${kind}` }, text);
  toastHost.append(t);
  requestAnimationFrame(() => t.classList.add("in"));
  setTimeout(() => {
    t.classList.remove("in");
    setTimeout(() => t.remove(), 250);
  }, 2800);
}

interface Shortcut {
  keys: string[];
  what: string;
}

const gridShortcuts: Shortcut[] = [
  { keys: ["?"], what: "Show this help" },
  { keys: ["Enter"], what: "Open the focused session" },
];

const viewerShortcuts: Shortcut[] = [
  { keys: ["g"], what: "Back to all sessions" },
  { keys: ["["], what: "Previous session" },
  { keys: ["]"], what: "Next session" },
  { keys: ["f"], what: "Full screen" },
  { keys: ["v"], what: "Switch between Interact and View only" },
  { keys: ["p"], what: "Show or hide the side panel" },
  { keys: ["1", "2", "3"], what: "Fit, 1:1, Resize desktop" },
  { keys: ["Enter"], what: "Give the keyboard to the desktop" },
  { keys: ["?"], what: "Show this help" },
];

let helpDialog: HTMLDialogElement | null = null;

export function helpOpen(): boolean {
  return helpDialog?.open === true;
}

export function showHelp(viewer: boolean): void {
  helpDialog?.remove();
  const table = (list: Shortcut[]) =>
    h(
      "dl",
      { class: "shortcuts" },
      ...list.flatMap((s) => [h("dt", null, ...s.keys.flatMap((k, i) => [i > 0 ? " " : null, h("kbd", null, k)])), h("dd", null, s.what)]),
    );
  const close = h("button", { type: "button", class: "icon-btn", "aria-label": "Close", title: "Close" }, icon("close"));
  const d = h(
    "dialog",
    { class: "help", "aria-labelledby": "help-title", "data-testid": "help" },
    h("div", { class: "help-head" }, h("h2", { id: "help-title" }, "Keyboard shortcuts"), close),
    table(viewer ? viewerShortcuts : gridShortcuts),
    viewer
      ? h(
          "p",
          { class: "muted small" },
          "Shortcuts work while the desktop doesn't have the keyboard. Click outside the desktop, or on the side panel, to take it back. In full screen every key goes to the desktop; hold Esc to leave full screen. The desktop still has the keyboard after you leave.",
        )
      : null,
    h(
      "p",
      { class: "muted small" },
      h("a", { href: "/THIRD-PARTY-LICENSES.txt", target: "_blank", rel: "noopener" }, "Third-party licenses"),
    ),
  );
  close.addEventListener("click", () => d.close());
  d.addEventListener("click", (e) => {
    if (e.target === d) d.close();
  });
  d.addEventListener("close", () => {
    d.remove();
    if (helpDialog === d) helpDialog = null;
  });
  helpDialog = d;
  document.body.append(d);
  d.showModal();
}

/** True when a key event should be left alone by page shortcuts. */
export function typingTarget(e: KeyboardEvent): boolean {
  if (e.ctrlKey || e.metaKey || e.altKey) return true;
  const t = e.target;
  if (!(t instanceof Element)) return false;
  if (t.closest("input, textarea, select, [contenteditable], dialog[open], .menu")) return true;
  // noVNC's canvas: keys belong to the desktop.
  if (t.closest(".screen-box")) return true;
  return false;
}
