// What the viewer remembers between pages, in localStorage.
import type { ScaleMode } from "./layout";

/**
 * What the viewer remembers between pages. Resize desktop is never
 * remembered: it changes the desktop's size, so it is an explicit choice
 * for one viewer and one session.
 */
export interface Prefs {
  scale: Exclude<ScaleMode, "resize">;
  panel: boolean;
  /** The Activity section of the side panel is shown. */
  activity: boolean;
}

const prefsKey = "agent-display.viewer";

export function loadPrefs(): Prefs {
  const d: Prefs = { scale: "fit", panel: true, activity: true };
  try {
    const raw = localStorage.getItem(prefsKey);
    if (raw === null) return d;
    const p = JSON.parse(raw) as Partial<Prefs>;
    return {
      scale: p.scale === "actual" || p.scale === "fit" ? p.scale : d.scale,
      panel: typeof p.panel === "boolean" ? p.panel : d.panel,
      activity: typeof p.activity === "boolean" ? p.activity : d.activity,
    };
  } catch {
    return d;
  }
}

export function savePrefs(p: Prefs): void {
  try {
    localStorage.setItem(prefsKey, JSON.stringify(p));
  } catch {
    // storage off; the defaults come back next time
  }
}
