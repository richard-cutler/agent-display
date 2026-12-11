// The viewer's screenshot buttons: the desktop as a PNG, saved to the
// browser's download folder or copied to its clipboard.
import { ScreenshotHeaderHeight, ScreenshotHeaderWidth, screenshotURL } from "./api";
import { h } from "./dom";
import { errorText } from "./format";
import { toast } from "./ui";

/** Fetches a screenshot of the session and downloads or copies it; says so in a toast. */
export async function takeScreenshot(name: string, mode: "download" | "copy"): Promise<void> {
  try {
    const r = await fetch(screenshotURL(name), { credentials: "same-origin" });
    if (!r.ok) throw new Error(r.status === 404 ? "the session is gone" : `HTTP ${r.status}`);
    const blob = await r.blob();
    if (mode === "copy") {
      if (!window.isSecureContext || navigator.clipboard?.write === undefined) throw new Error("the clipboard needs localhost or HTTPS");
      await navigator.clipboard.write([new ClipboardItem({ "image/png": blob })]);
      const w = r.headers.get(ScreenshotHeaderWidth);
      const hh = r.headers.get(ScreenshotHeaderHeight);
      toast(`Screenshot copied${w !== null && hh !== null ? ` (${w}×${hh})` : ""}`);
      return;
    }
    const url = URL.createObjectURL(blob);
    const stamp = localStamp(new Date());
    const a = h("a", { href: url, download: `${name}-${stamp}.png`, hidden: true });
    document.body.append(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 10_000);
  } catch (e) {
    toast(`Couldn't ${mode === "copy" ? "copy" : "save"} the screenshot: ${errorText(e)}`, "error");
  }
}

/** Local time as 2026-11-27-14-03-09, for file names. */
function localStamp(d: Date): string {
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}-${p(d.getHours())}-${p(d.getMinutes())}-${p(d.getSeconds())}`;
}
