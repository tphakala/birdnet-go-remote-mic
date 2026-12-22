// A minimal stand-in for DOM elements, shared by the tests of orderChildren
// and KeyedList so they run in node:test without a browser. Not a test file
// itself (web:test runs test/*.test.ts only).

// fakeDocument holds the focus, as the page's document does; null stands for
// focus on the body.
export const fakeDocument: { activeElement: FakeNode | null } = { activeElement: null };

// FakeParent keeps an ordered child list and counts insertBefore calls
// (moves) and detaching removals (removes); its children expose
// nextElementSibling as the DOM does.
export class FakeParent {
  kids: FakeNode[] = [];
  moves = 0;
  removes = 0;
  // moveBefore moves a child without detaching it, so it does not count in
  // moves; only withMoveBefore sets it.
  moveBefore?: (node: FakeNode, target: FakeNode | null) => void;
  readonly ownerDocument = fakeDocument;
  readonly isConnected = true;

  get firstElementChild(): FakeNode | null {
    return this.kids[0] ?? null;
  }

  // insertBefore detaches a node that is already a child, which drops a focus
  // inside it, as the DOM does.
  insertBefore(node: FakeNode, target: FakeNode | null): void {
    this.moves++;
    if (node.parent && node.contains(fakeDocument.activeElement)) fakeDocument.activeElement = null;
    this.place(node, target);
  }

  place(node: FakeNode, target: FakeNode | null): void {
    const from = node.parent ?? this;
    from.kids = from.kids.filter((k) => k !== node);
    const i = target ? this.kids.indexOf(target) : this.kids.length;
    this.kids.splice(i, 0, node);
    node.parent = this;
  }
}

export class FakeNode {
  parent: FakeParent | null = null;
  readonly name: string;
  // The options of every focus() call.
  readonly focusCalls: (FocusOptions | undefined)[] = [];
  private readonly inner: FakeNode | null;
  private outer: FakeNode | null = null;

  // inner is a node inside this one, as a control is inside a card.
  constructor(name: string, inner: FakeNode | null = null) {
    this.name = name;
    this.inner = inner;
    if (inner) inner.outer = this;
  }

  // isConnected is true for a node in a parent, which stands for the page.
  get isConnected(): boolean {
    return this.parent !== null || this.outer?.isConnected === true;
  }

  contains(other: FakeNode | null): boolean {
    return other !== null && (other === this || other === this.inner);
  }

  focus(options?: FocusOptions): void {
    this.focusCalls.push(options);
    fakeDocument.activeElement = this;
  }

  get parentNode(): FakeParent | null {
    return this.parent;
  }

  get nextElementSibling(): FakeNode | null {
    const kids = this.parent?.kids ?? [];
    return kids[kids.indexOf(this) + 1] ?? null;
  }

  // remove detaches the node; like Element.remove it does nothing when the
  // node has no parent.
  remove(): void {
    const p = this.parent;
    if (!p) return;
    p.kids = p.kids.filter((k) => k !== this);
    p.removes++;
    this.parent = null;
  }

  // replaceWith puts other where this node is, without counting a move.
  replaceWith(other: FakeNode): void {
    const p = this.parent;
    if (!p) return;
    p.kids[p.kids.indexOf(this)] = other;
    other.parent = p;
    this.parent = null;
  }
}

export function parentWith(...nodes: FakeNode[]): FakeParent {
  const p = new FakeParent();
  for (const n of nodes) {
    p.kids.push(n);
    n.parent = p;
  }
  return p;
}

// withMoveBefore gives p a state-preserving moveBefore, as a browser with
// Element.moveBefore has. Like the real one it refuses a node outside the page,
// so a new node needs insertBefore.
export function withMoveBefore(p: FakeParent): FakeParent {
  p.moveBefore = (node, target) => {
    if (!node.isConnected) throw new Error("moveBefore of a node outside the page");
    p.place(node, target);
  };
  return p;
}

export const names = (p: FakeParent): string[] => p.kids.map((k) => k.name);
