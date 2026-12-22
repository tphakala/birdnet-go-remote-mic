import assert from "node:assert/strict";
import { test } from "node:test";
import { CONFIRM_VALUE, HeldDialog, TransientDialogs, type DialogPort } from "../src/lib/modal-core.ts";

// FakeDialog stands in for HTMLDialogElement: close() takes effect at once and
// queues the close event, which flush() delivers, as the browser fires it in a
// later task. As in a browser, showModal() does nothing on a dialog already open
// as a modal and throws on one that is not in the page.
class FakeDialog extends EventTarget implements DialogPort {
  open = false;
  connected = true;
  returnValue = "";
  shows = 0;
  closes = 0;
  private pending = 0;

  showModal(): void {
    if (this.open) return;
    if (!this.connected) throw new DOMException("showModal refused", "InvalidStateError");
    this.open = true;
    this.shows++;
  }
  close(returnValue?: string): void {
    this.closes++;
    if (!this.open) return;
    this.open = false;
    if (returnValue !== undefined) this.returnValue = returnValue;
    this.pending++;
  }
  flush(): void {
    for (; this.pending > 0; this.pending--) this.dispatchEvent(new Event("close"));
  }
  // escape is a close request: it closes unless a cancel listener refuses, or
  // always when forced (a browser ignoring preventDefault).
  escape(forced = false): void {
    const allowed = this.dispatchEvent(new Event("cancel", { cancelable: true }));
    if (forced || allowed) this.close();
  }
}

test("ask resolves true only for the confirming button, each time the same dialog is asked", async () => {
  const dialogs = new TransientDialogs();
  const d = new FakeDialog();
  let asked = 0;
  let disposed = 0;
  for (const [how, want] of [
    [() => d.close(CONFIRM_VALUE), true],
    [() => d.close("cancel"), false],
    [() => d.escape(), false],
    [() => d.close(CONFIRM_VALUE), true],
  ] as const) {
    // A value left from an earlier close must not answer this ask.
    d.returnValue = CONFIRM_VALUE;
    asked++;
    const p = dialogs.ask(d, () => disposed++);
    assert.equal(d.open, true);
    how();
    d.flush();
    assert.equal(await p, want);
    assert.equal(disposed, asked, "each ask disposes once, on its own close");
  }
});

test("ask rejects, disposes and leaves nothing behind when the dialog cannot be shown", async () => {
  const dialogs = new TransientDialogs();
  const d = new FakeDialog();
  d.connected = false;
  let disposed = 0;
  await assert.rejects(dialogs.ask(d, () => disposed++), { name: "InvalidStateError" });
  assert.equal(disposed, 1);
  dialogs.closeAll();
  assert.equal(d.closes, 0, "a dialog that never opened is not tracked");
  // A listener left from the failed ask would dispose again and take this answer.
  d.connected = true;
  const p = dialogs.ask(d);
  d.close(CONFIRM_VALUE);
  d.flush();
  assert.equal(await p, true);
  assert.equal(disposed, 1);
});

test("closeAll cancels every open dialog and leaves a confirmed one confirmed", async () => {
  const stack = new TransientDialogs();
  const a = new FakeDialog();
  const b = new FakeDialog();
  const pa = stack.ask(a);
  const pb = stack.ask(b);
  b.close(CONFIRM_VALUE);
  stack.closeAll();
  stack.closeAll();
  a.flush();
  b.flush();
  assert.deepEqual([await pa, await pb], [false, true]);
  // Both dialogs have closed and delivered their close events, so the set is
  // empty and closeAll reaches neither.
  const before = a.closes + b.closes;
  stack.closeAll();
  assert.equal(a.closes + b.closes, before);
});

test("HeldDialog stays open until hide", () => {
  const d = new FakeDialog();
  const held = new HeldDialog(d);
  held.show();
  held.show();
  assert.equal(d.shows, 1);
  d.escape();
  assert.equal(d.open, true, "a refused close request");
  d.escape(true);
  d.flush();
  assert.equal(d.open, true, "reopened after a forced close");
  d.escape(true);
  held.show();
  d.flush();
  assert.equal(d.shows, 3);
  held.hide();
  d.flush();
  assert.equal(d.open, false);
  held.hide();
  held.show();
  held.hide();
  held.show();
  d.flush();
  assert.equal(d.open, true);
  assert.equal(held.shown, true);
});
