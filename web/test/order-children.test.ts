// Unit tests for orderChildren (lib/ui.ts): it puts managed nodes in order,
// moves nothing when they already are, and leaves unmanaged children after
// them, moves a node already in the parent with moveBefore (which keeps focus
// inside it) where the browser has it, and elsewhere gives back the focus the
// move dropped.
// A minimal stand-in for DOM elements (fake-dom.ts) keeps the test free of a
// browser. Run with node:test (see web:test).

import test from "node:test";
import assert from "node:assert/strict";

import { orderChildren } from "../src/lib/ui.ts";
import { fakeDocument, FakeNode, names, parentWith, withMoveBefore } from "./fake-dom.ts";

test("orderChildren leaves an ordered parent alone", () => {
  const [a, b, c] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("c")];
  const p = parentWith(a, b, c);
  fakeDocument.activeElement = b;
  orderChildren(p as unknown as Element, [a, b, c] as unknown as Element[]);
  assert.equal(p.moves, 0, "steady state must move no node");
  assert.deepEqual(b.focusCalls, [], "steady state must not refocus");
});

test("orderChildren puts managed nodes in order, placeholder last", () => {
  const [a, b, c, empty] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("c"), new FakeNode("placeholder")];
  const p = parentWith(empty, c, a);
  orderChildren(p as unknown as Element, [a, b, c] as unknown as Element[]);
  assert.deepEqual(names(p), ["a", "b", "c", "placeholder"]);
});

test("orderChildren moves a node in the parent with moveBefore and inserts a new one with insertBefore", () => {
  const [a, b, c, fresh] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("c"), new FakeNode("fresh")];
  const p = withMoveBefore(parentWith(c, b, a));
  fakeDocument.activeElement = b;
  orderChildren(p as unknown as Element, [a, fresh, b, c] as unknown as Element[]);
  assert.deepEqual(names(p), ["a", "fresh", "b", "c"]);
  // Only the new node is detached and inserted: moveBefore throws for a node
  // outside the parent's tree, as a new node is, and a node in the parent must
  // keep its focus.
  assert.equal(p.moves, 1);
  assert.deepEqual(b.focusCalls, [], "moveBefore kept the focus, so nothing gives it back");
});

test("orderChildren gives back the focus a move without moveBefore drops, without scrolling", () => {
  const button = new FakeNode("button");
  for (const [what, moved, focused] of [
    ["the moved node", button, button],
    ["a control inside it", new FakeNode("card", button), button],
  ] as const) {
    button.focusCalls.length = 0;
    const [a, b] = [new FakeNode("a"), new FakeNode("b")];
    const p = parentWith(a, b, moved);
    fakeDocument.activeElement = focused;
    // moved goes first, then b moves past a.
    orderChildren(p as unknown as Element, [moved, b, a] as unknown as Element[]);
    assert.equal(p.moves, 2);
    assert.equal(fakeDocument.activeElement, focused, `focus on ${what} is kept`);
    assert.deepEqual(focused.focusCalls, [{ preventScroll: true }], `focus on ${what} is given back once`);
  }
});

test("orderChildren leaves focus alone when no node it moves or inserts holds it", () => {
  const [a, b, c, fresh] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("c"), new FakeNode("fresh")];
  const p = parentWith(a, b, c);
  fakeDocument.activeElement = a;
  orderChildren(p as unknown as Element, [c, fresh, a, b] as unknown as Element[]);
  assert.deepEqual(names(p), ["c", "fresh", "a", "b"]);
  assert.deepEqual([a, b, c, fresh].flatMap((n) => n.focusCalls), []);
});
