// DOM helpers. Text always goes in through textContent or text nodes,
// never innerHTML, because window titles, argv, cwd and names are
// written by programs on the desktop. Styles come from classes; the CSP
// (style-src 'self') refuses style attributes.

export type Child = Node | string | number | null | undefined | false;

type Attrs = Record<string, string | number | boolean | null | undefined | EventListener>;

export function h<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  attrs: Attrs | null = null,
  ...children: Child[]
): HTMLElementTagNameMap[K] {
  const el = document.createElement(tag);
  if (attrs !== null) setAttrs(el, attrs);
  append(el, children);
  return el;
}

function setAttrs(el: Element, attrs: Attrs): void {
  for (const [k, v] of Object.entries(attrs)) {
    if (v === null || v === undefined || v === false) continue;
    if (k === "style") throw new Error("style attributes are refused by the CSP");
    if (typeof v === "function") {
      el.addEventListener(k.replace(/^on/, ""), v);
    } else if (k === "class") {
      el.setAttribute("class", String(v));
    } else if (k === "text") {
      el.textContent = String(v);
    } else {
      el.setAttribute(k, v === true ? "" : String(v));
    }
  }
}

function append(el: Node, children: Child[]): void {
  for (const c of children) {
    if (c === null || c === undefined || c === false) continue;
    el.appendChild(typeof c === "string" || typeof c === "number" ? document.createTextNode(String(c)) : c);
  }
}

export function setText(el: Element, text: string): void {
  if (el.textContent !== text) el.textContent = text;
}

export function toggle(el: Element, attr: string, on: boolean): void {
  if (on) el.setAttribute(attr, "");
  else el.removeAttribute(attr);
}

const SVG = "http://www.w3.org/2000/svg";

// Icons are 16x16 strokes in currentColor, drawn on a 24 unit grid.
const paths: Record<string, string[]> = {
  grid: ["M4 4h6v6H4z", "M14 4h6v6h-6z", "M4 14h6v6H4z", "M14 14h6v6h-6z"],
  prev: ["M15 6l-6 6 6 6"],
  next: ["M9 6l6 6-6 6"],
  fullscreen: ["M4 9V4h5", "M20 9V4h-5", "M4 15v5h5", "M20 15v5h-5"],
  exitFullscreen: ["M9 4v5H4", "M15 4v5h5", "M9 20v-5H4", "M15 20v-5h5"],
  camera: ["M4 8h3l2-3h6l2 3h3v11H4z", "M12 16.5a3.5 3.5 0 1 0 0-7 3.5 3.5 0 0 0 0 7z"],
  download: ["M12 4v11", "M7 10l5 5 5-5", "M5 20h14"],
  copy: ["M9 9h11v11H9z", "M5 15H4V4h11v1"],
  keyboard: ["M3 6h18v12H3z", "M7 10h.01", "M11 10h.01", "M15 10h.01", "M8 14h8"],
  panelOpen: ["M4 4h16v16H4z", "M15 4v16"],
  stop: ["M7 7h10v10H7z"],
  eye: ["M2 12s3.5-6 10-6 10 6 10 6-3.5 6-10 6S2 12 2 12z", "M12 14.5a2.5 2.5 0 1 0 0-5 2.5 2.5 0 0 0 0 5z"],
  pointer: ["M6 3l12 9-5.5 1L15 19l-2.5 1-2.5-6L6 17z"],
  close: ["M6 6l12 12", "M18 6L6 18"],
  help: ["M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18z", "M9.5 9.5a2.5 2.5 0 1 1 3.5 2.3c-.6.3-1 .8-1 1.5v.7", "M12 17h.01"],
  refresh: ["M20 12a8 8 0 1 1-2.3-5.7", "M20 4v5h-5"],
  clipboard: ["M9 4h6v3H9z", "M9 5H6v15h12V5h-3"],
  window: ["M4 5h16v14H4z", "M4 9h16"],
  chevronDown: ["M6 9l6 6 6-6"],
  terminal: ["M4 5h16v14H4z", "M8 10l3 2-3 2", "M13 15h3"],
  ask: ["M4 5h16v11h-8l-5 4v-4H4z", "M10 9.2a2 2 0 1 1 2.8 1.8c-.5.2-.8.6-.8 1.1v.4", "M12 14.5h.01"],
  activity: ["M3 12h4l3-7 4 14 3-7h4"],
};

export type IconName = keyof typeof paths;

export function icon(name: IconName, cls = "icon"): SVGSVGElement {
  const svg = document.createElementNS(SVG, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("class", cls);
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("focusable", "false");
  for (const d of paths[name] ?? []) {
    const p = document.createElementNS(SVG, "path");
    p.setAttribute("d", d);
    svg.appendChild(p);
  }
  return svg;
}

/** A button with an icon and an accessible name; the label shows as a tooltip. */
export function iconButton(name: IconName, label: string, onClick: (e: MouseEvent) => void, extra: Attrs = {}): HTMLButtonElement {
  const b = h("button", { type: "button", class: "icon-btn", "aria-label": label, title: label, ...extra }, icon(name));
  b.addEventListener("click", onClick);
  return b;
}
