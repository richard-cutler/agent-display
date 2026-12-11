// An agent's question to the person (proto.Ask): the banner above the
// viewer's desktop with the answer buttons, and the count of open asks
// in the document title.
import { APIRequestError, type APISession, type Ask, answerAsk, MaxAskReply } from "./api";
import { h, icon, setText } from "./dom";
import { errorText, plain, since } from "./format";
import type { Store } from "./store";

/** The badge text on a session waiting for an answer. */
export const askBadgeText = "Needs you";

/** The badge's tooltip. */
export const askBadgeTitle = "The agent asked a question and is waiting for an answer";

/** Whether the session has an open ask; a dashboard older than asks sends no field. */
export function isAsking(s: APISession): boolean {
  return (s.ask ?? null) !== null;
}

/**
 * Sets the document title, with "Needs you: " in front while a session
 * waits for an answer, and "Needs you (N): " while N > 1 do. The base
 * title already ends in the session count, so a bare "(N)" in front
 * would read as a second count of the same thing.
 */
export function pageTitle(store: Store, base: string): void {
  const n = store.list().filter(isAsking).length;
  if (n === 0) {
    document.title = base;
  } else {
    document.title = n === 1 ? `Needs you: ${base}` : `Needs you (${n}): ${base}`;
  }
}

/** Who asked, as "claude (pid 4242)", or "pid 4242" without a name. */
export function askerLabel(a: Ask): string {
  const name = plain(a.asker.name);
  return name === "" ? `pid ${a.asker.pid}` : `${name} (pid ${a.asker.pid})`;
}

const encoder = new TextEncoder();

/**
 * The banner for one session's open ask. It rebuilds only when another
 * ask opens, so a reply being typed survives session updates; it hides
 * when the ask closes.
 */
export class AskBanner {
  readonly el: HTMLElement;
  private ask: Ask | null = null;
  private whoEl: HTMLElement;
  private agoEl: HTMLElement;
  private msgEl: HTMLElement;
  private field: HTMLInputElement | null = null;
  private buttons: HTMLButtonElement[] = [];
  private errorEl: HTMLElement;
  private sending = false;

  constructor(private name: string) {
    this.whoEl = h("span", { class: "ask-who agent-text" });
    this.agoEl = h("span", { class: "ask-ago muted" });
    this.msgEl = h("p", { class: "ask-message agent-text", "data-testid": "ask-message" });
    this.errorEl = h("p", { class: "note error ask-error", role: "alert", hidden: true, "data-testid": "ask-error" });
    this.el = h("section", { class: "ask-banner", hidden: true, "aria-label": "Question from the agent", "data-testid": "ask" });
  }

  /** Shows the session's open ask, or hides the banner when it has none. */
  render(s: APISession | undefined): void {
    const a = s?.ask ?? null;
    if (a === null) {
      this.ask = null;
      this.el.hidden = true;
      this.el.replaceChildren();
      return;
    }
    if (this.ask?.id !== a.id) this.build(a);
    this.ask = a;
    this.el.hidden = false;
    this.tick();
  }

  /** Once a second: how long ago the agent asked. */
  tick(): void {
    if (this.ask !== null) setText(this.agoEl, `asked ${since(this.ask.since)} ago`);
  }

  private build(a: Ask): void {
    this.sending = false;
    setText(this.whoEl, `${askerLabel(a)} asks`);
    // Text content with white-space: pre-wrap keeps the newlines.
    setText(this.msgEl, a.message);
    this.errorEl.hidden = true;
    this.errorEl.textContent = "";
    this.field = null;
    let form: HTMLElement | null = null;
    if (a.input === true) {
      const f = h("input", {
        type: "text",
        class: "ask-input",
        "aria-label": "Reply to the agent",
        placeholder: "Reply (optional)",
        autocomplete: "off",
        spellcheck: "true",
        "data-testid": "ask-input",
      });
      f.addEventListener("keydown", (e) => {
        if (e.key !== "Enter" || e.isComposing) return;
        e.preventDefault();
        const first = this.ask?.choices[0];
        if (first !== undefined) void this.send({ choice: first });
      });
      this.field = f;
      form = f;
    }
    this.buttons = a.choices.map((c, i) => {
      const b = h("button", { type: "button", class: i === 0 ? "btn primary" : "btn", "data-choice": c }, c);
      b.addEventListener("click", () => void this.send({ choice: c }));
      return b;
    });
    const decline = h("button", { type: "button", class: "btn danger-ghost", "data-testid": "ask-decline" }, "Decline");
    decline.addEventListener("click", () => void this.send({ decline: true }));
    this.buttons.push(decline);
    this.el.replaceChildren(
      h(
        "div",
        { class: "ask-head" },
        h("span", { class: "ask-mark", "aria-hidden": "true" }, icon("ask")),
        h("h2", { class: "ask-title" }, this.whoEl),
        this.agoEl,
      ),
      this.msgEl,
      ...(form !== null ? [form] : []),
      h("div", { class: "ask-actions" }, ...this.buttons),
      this.errorEl,
    );
  }

  private async send(what: { choice: string } | { decline: true }): Promise<void> {
    const a = this.ask;
    if (a === null || this.sending) return;
    const text = this.field?.value ?? "";
    if (encoder.encode(text).length > MaxAskReply) {
      this.showError(`The reply is too long; the limit is ${MaxAskReply} bytes.`);
      return;
    }
    this.sending = true;
    this.setBusy(true);
    this.errorEl.hidden = true;
    try {
      await answerAsk(this.name, { id: a.id, ...what, ...(text !== "" ? { text } : {}) });
      // The session drops the ask and the next session event hides the
      // banner; until then the buttons stay disabled.
    } catch (e) {
      if (this.ask?.id !== a.id) return;
      this.sending = false;
      this.setBusy(false);
      this.showError(
        e instanceof APIRequestError && e.status === 409
          ? "This question is no longer open: it was answered in another window, or the agent stopped waiting."
          : `The answer was not sent: ${errorText(e)}`,
      );
    }
  }

  private setBusy(on: boolean): void {
    for (const b of this.buttons) b.disabled = on;
    if (this.field !== null) this.field.disabled = on;
    this.el.toggleAttribute("aria-busy", on);
  }

  private showError(text: string): void {
    this.errorEl.textContent = text;
    this.errorEl.hidden = false;
  }
}
