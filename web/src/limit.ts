// Screenshot fetches share the browser's six HTTP/1.1 connections to
// the dashboard with every API call of every tab of the dashboard, and
// a screenshot can wait seconds for a free slot on the dashboard. So at
// most shotSlots of them run at once in the whole browser profile (Web
// Locks span tabs), and the API always has connections left. Without
// Web Locks (a plain HTTP origin other than localhost) the limit is per
// tab.

const shotSlots = 2;

/** A screenshot fetch that takes longer than this is given up, so it can't hold a slot. */
export const shotTimeoutMs = 15_000;

const lockPrefix = "agent-display-shot-";
const miss = Symbol("miss");

let localBusy = 0;
const localWaiting: (() => void)[] = [];

async function withLocalSlot<T>(f: () => Promise<T>): Promise<T> {
  while (localBusy >= shotSlots) await new Promise<void>((r) => localWaiting.push(r));
  localBusy++;
  try {
    return await f();
  } finally {
    localBusy--;
    localWaiting.shift()?.();
  }
}

/** Runs f while holding one of the profile's screenshot slots. */
export async function withShotSlot<T>(f: () => Promise<T>): Promise<T> {
  const locks = window.isSecureContext ? navigator.locks : undefined;
  if (locks === undefined || typeof locks.request !== "function") return withLocalSlot(f);
  for (let i = 0; i < shotSlots; i++) {
    const r = await locks.request(`${lockPrefix}${i}`, { ifAvailable: true }, async (lock) => (lock === null ? miss : await f()));
    if (r !== miss) return r as T;
  }
  return (await locks.request(`${lockPrefix}${Math.floor(Math.random() * shotSlots)}`, () => f())) as T;
}

/** fetch with a time limit. */
export async function fetchWithTimeout(url: string, ms: number): Promise<Response> {
  const ac = new AbortController();
  const t = setTimeout(() => ac.abort(), ms);
  try {
    const r = await fetch(url, { credentials: "same-origin", signal: ac.signal });
    // The body is read by the caller; keep the timer for it too.
    const body = await r.blob();
    return new Response(body, { status: r.status, statusText: r.statusText, headers: r.headers });
  } finally {
    clearTimeout(t);
  }
}
