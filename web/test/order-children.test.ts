// Unit tests for orderChildren (lib/ui.ts): it puts managed nodes in order,
// moves nothing when they already are, and leaves unmanaged children after
// them, moves a node in the page with moveBefore (which keeps focus inside it)
// where the browser has it, and elsewhere gives back the focus the move dropped.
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
  assert.equal(fakeDocument.activeElement, b);
  assert.deepEqual(b.focusCalls, [], "steady state must not refocus");
});

test("orderChildren puts managed nodes in order, placeholder last", () => {
  const [a, b, c, empty] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("c"), new FakeNode("placeholder")];
  const p = parentWith(empty, c, a);
  orderChildren(p as unknown as Element, [a, b, c] as unknown as Element[]);
  assert.deepEqual(names(p), ["a", "b", "c", "placeholder"]);
});

test("orderChildren moves a node in the page with moveBefore and inserts a new one with insertBefore", () => {
  const [a, b, c, fresh] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("c"), new FakeNode("fresh")];
  const p = withMoveBefore(parentWith(c, b, a));
  fakeDocument.activeElement = b;
  orderChildren(p as unknown as Element, [a, fresh, b, c] as unknown as Element[]);
  assert.deepEqual(names(p), ["a", "fresh", "b", "c"]);
  // Only the new node is inserted: moveBefore throws for a node outside the
  // page, and a node in the page must keep its focus.
  assert.equal(p.moves, 1);
  assert.equal(fakeDocument.activeElement, b);
  assert.deepEqual(b.focusCalls, [], "moveBefore kept the focus, so nothing gives it back");
});

test("orderChildren gives back the focus a move without moveBefore drops, without scrolling", () => {
  for (const [what, inCard] of [["the moved node", false], ["a control inside it", true]] as const) {
    const button = new FakeNode("button");
    const moved = inCard ? new FakeNode("card", button) : button;
    const [a, b] = [new FakeNode("a"), new FakeNode("b")];
    const p = parentWith(a, b, moved);
    fakeDocument.activeElement = button;
    // moved goes first, then b moves past a.
    orderChildren(p as unknown as Element, [moved, b, a] as unknown as Element[]);
    assert.equal(p.moves, 2);
    assert.equal(fakeDocument.activeElement, button, `focus on ${what} is kept`);
    assert.deepEqual(button.focusCalls, [{ preventScroll: true }], `focus on ${what} is given back once`);
  }
});

test("orderChildren keeps the focus in a node it takes from another parent", () => {
  for (const [how, p, calls] of [
    ["with moveBefore", withMoveBefore(parentWith(new FakeNode("a"))), []],
    ["without moveBefore", parentWith(new FakeNode("a")), [{ preventScroll: true }]],
  ] as const) {
    const button = new FakeNode("button");
    const card = new FakeNode("card", button);
    const other = parentWith(card);
    fakeDocument.activeElement = button;
    orderChildren(p as unknown as Element, [card, ...p.kids] as unknown as Element[]);
    assert.deepEqual([names(p), names(other)], [["card", "a"], []], how);
    assert.equal(fakeDocument.activeElement, button, `focus is kept ${how}`);
    assert.deepEqual(button.focusCalls, calls, `focus given back ${how}`);
  }
});

test("orderChildren takes a node from the page into a parent outside it", () => {
  const [a, card] = [new FakeNode("a"), new FakeNode("card")];
  const p = withMoveBefore(parentWith(a));
  p.isConnected = false;
  const page = parentWith(card);
  orderChildren(p as unknown as Element, [card, a] as unknown as Element[]);
  assert.deepEqual([names(p), names(page)], [["card", "a"], []]);
});

test("orderChildren gives back the focus when its list of nodes throws part way", () => {
  const button = new FakeNode("button");
  const [a, b, card] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("card", button)];
  const p = parentWith(a, b, card);
  fakeDocument.activeElement = button;
  function* nodes(): Generator<Element> {
    yield card as unknown as Element;
    throw new Error("no more nodes");
  }
  assert.throws(() => orderChildren(p as unknown as Element, nodes()));
  assert.deepEqual(names(p), ["card", "a", "b"], "the card moved before the error");
  assert.equal(fakeDocument.activeElement, button);
});

test("orderChildren leaves focus alone when no node it moves or inserts holds it", () => {
  const [a, b, c, fresh] = [new FakeNode("a"), new FakeNode("b"), new FakeNode("c"), new FakeNode("fresh")];
  const p = parentWith(a, b, c);
  fakeDocument.activeElement = a;
  orderChildren(p as unknown as Element, [c, fresh, a, b] as unknown as Element[]);
  assert.deepEqual(names(p), ["c", "fresh", "a", "b"]);
  assert.equal(fakeDocument.activeElement, a);
  assert.deepEqual([a, b, c, fresh].flatMap((n) => n.focusCalls), []);
});
