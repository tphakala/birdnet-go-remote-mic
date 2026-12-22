// Shared UI helpers used across views and components. Extracted so the DOM
// builder, the uptime formatter (which had diverged between the dashboard and
// the system view), the load-error/retry pattern, and the per-mode/per-state
// label maps live in exactly one place.
import { ERROR_TTL_MS, showToast } from "../components/toast.ts";
import { unconfirmedText } from "./api.ts";
import type { FocusTarget } from "./menu-core.ts";
import { h } from "./h.ts";
import { svgIcon } from "./svg.ts";

export { h, svgIcon };

// ICON_COPY is the shared copy glyph for every copy-to-clipboard control, so the
// affordance reads the same on the dashboard, the system view, and the device
// settings form. It lived in dashboard.ts, where only the dashboard's own copy
// buttons could reach it; the other copy buttons shipped without an icon as a
// result. Keep new copy controls pointed here.
export const ICON_COPY = svgIcon('<rect width="14" height="14" x="8" y="8" rx="2" ry="2"></rect><path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"></path>', 12);

// ICON_VERSION is the build-version tag glyph, shared by the System Information
// card and the About page so the same fact carries the same icon.
export const ICON_VERSION = svgIcon('<path d="M20.59 13.41 13.42 20.58a2 2 0 0 1-2.83 0L2 12V2h10l8.59 8.59a2 2 0 0 1 0 2.82z"></path><line x1="7" x2="7.01" y1="7" y2="7"></line>', 14);

// ICON_EXTERNAL marks a link that opens in a new tab, for sighted users; the
// visually hidden note in externalLink tells screen reader users.
const ICON_EXTERNAL = svgIcon('<path d="M15 3h6v6"></path><path d="M10 14 21 3"></path><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"></path>', 12);

// iconSpan wraps trusted, static icon markup in a decorative (aria-hidden) span.
// The control's own text or aria-label carries the meaning, so the graphic is
// hidden from assistive tech rather than announced unlabeled.
export function iconSpan(markup: string, className?: string): HTMLElement {
  const s = document.createElement("span");
  if (className) s.className = className;
  s.setAttribute("aria-hidden", "true");
  // Static trusted markup only; never runtime/user data.
  s.innerHTML = markup;
  return s;
}

// infoRow builds one key and value pair of an .info-grid: the key with an
// optional leading icon, the value as text or an element (a link). mono sets
// the value in the monospace face, for ids, versions and addresses. The caller
// places both and keeps dd to update the value.
export function infoRow(key: string, value: Node | string, opts: { icon?: string; mono?: boolean } = {}): { dt: HTMLElement; dd: HTMLElement } {
  return {
    dt: h("dt", { class: "info-key" }, opts.icon && iconSpan(opts.icon, "info-key-icon"), key),
    dd: h("dd", { class: opts.mono ? "info-val mono" : "info-val" }, value),
  };
}

// sectionHead builds a card heading in the System view's style: an icon title
// and a one-line description on the left. className adds a modifier to the
// head; a caller with actions appends them to head.
export function sectionHead(icon: string, title: string, desc: string, className?: string): { head: HTMLElement; titleEl: HTMLElement; descEl: HTMLElement } {
  const titleEl = h("h2", { class: "section-title" }, iconSpan(icon), h("span", title));
  const descEl = h("span", { class: "section-desc" }, desc);
  const head = h("div", { class: className ? `section-head ${className}` : "section-head" }, h("div", titleEl, descEl));
  return { head, titleEl, descEl };
}

// button builds a .btn control: variant fill, an optional leading icon, a label,
// and the attributes every button repeats (type=button, aria-label, id, click).
// It replaces the createElement + setAttribute("type","button") pattern that
// was copied at each call site, so a button cannot drift from the shared shape.
// It covers the button-shaped variants only; the inline text link
// (.btn-link) and the chip controls (.copy-btn, .icon-btn, .clip-latch-btn) keep
// their own construction.
export interface ButtonOptions {
  variant?: "primary" | "secondary" | "danger";
  label?: string;
  icon?: string;
  ariaLabel?: string;
  id?: string;
  title?: string;
  extraClass?: string;
  type?: "button" | "submit" | "reset";
  onClick?: (ev: MouseEvent) => void;
}

export function button(opts: ButtonOptions = {}): HTMLButtonElement {
  const b = document.createElement("button");
  b.type = opts.type ?? "button";
  const classes = ["btn", `btn-${opts.variant ?? "secondary"}`];
  if (opts.extraClass) classes.push(opts.extraClass);
  b.className = classes.join(" ");
  if (opts.icon) b.appendChild(iconSpan(opts.icon, "btn-icon"));
  // Label lives in its own span so setButtonLabel/setBusy can rewrite the text
  // without wiping a leading icon.
  if (opts.label !== undefined) b.appendChild(h("span", { class: "btn-label" }, opts.label));
  if (opts.ariaLabel) b.setAttribute("aria-label", opts.ariaLabel);
  if (opts.id) b.id = opts.id;
  if (opts.title) b.title = opts.title;
  if (opts.onClick) b.addEventListener("click", opts.onClick);
  return b;
}

// SwitchBase holds the switchControl options that do not name the switch.
interface SwitchBase {
  // caption is a short visible caption placed before the input and hidden from
  // assistive tech, for a switch named by ariaLabel whose bare track would
  // otherwise read as an unlabeled control.
  caption?: string;
  extraClass?: string;
  id?: string;
  checked?: boolean;
  describedBy?: string;
  title?: string;
}

// SwitchOptions configures switchControl. A switch must have an accessible
// name, so the type requires label, ariaLabel, or both.
export type SwitchOptions = SwitchBase &
  (
    | {
        // label is a visible caption after the track that also names the input.
        label: string;
        ariaLabel?: string;
      }
    | {
        label?: undefined;
        // ariaLabel names the input when it has no visible label. A caller may
        // rewrite the attribute later, as the dashboard does on a rename.
        ariaLabel: string;
      }
  );

// switchControl builds the shared on/off switch: a <label class="switch-control">
// wrapping a visually hidden checkbox with role="switch" (announced as "switch,
// on/off" rather than "checkbox, checked") followed by the drawn track. The
// input must stay directly before the track for the `input + .switch-track`
// state selectors. The caller wires any change listener on the returned input.
export function switchControl(opts: SwitchOptions): { el: HTMLLabelElement; input: HTMLInputElement } {
  const el = document.createElement("label");
  el.className = opts.extraClass ? `switch-control ${opts.extraClass}` : "switch-control";
  if (opts.title) el.title = opts.title;
  const input = document.createElement("input");
  input.type = "checkbox";
  input.className = "visually-hidden";
  input.setAttribute("role", "switch");
  if (opts.id) input.id = opts.id;
  input.checked = opts.checked ?? false;
  if (opts.describedBy) input.setAttribute("aria-describedby", opts.describedBy);
  if (opts.ariaLabel !== undefined) input.setAttribute("aria-label", opts.ariaLabel);
  if (opts.caption !== undefined) {
    const caption = h("span", { class: "switch-caption" }, opts.caption);
    caption.setAttribute("aria-hidden", "true");
    el.append(caption);
  }
  const track = h("span", { class: "switch-track" });
  track.append(h("span", { class: "switch-thumb" }));
  el.append(input, track);
  if (opts.label !== undefined) el.append(h("span", { class: "switch-label" }, opts.label));
  return { el, input };
}

// setButtonLabel updates a button's visible text without disturbing a leading
// icon: it writes into the .btn-label span the factory adds, and falls back to
// the element's own text for a plain button that has no such span. It writes
// only when the text changed.
export function setButtonLabel(el: HTMLElement, text: string): void {
  let label = el.querySelector<HTMLElement>(".btn-label");
  // An icon-only button has a .btn-icon but no label span; add one rather than
  // wiping the icon via textContent.
  if (!label && el.querySelector(".btn-icon")) {
    label = h("span", { class: "btn-label" });
    el.appendChild(label);
  }
  // A render may re-apply the same busy label on every poll.
  setText(label ?? el, text);
}

// setBusy marks a control in-progress WITHOUT removing it from the tab order:
// aria-disabled (not the disabled property) keeps it focusable, so a keyboard
// user is not dumped to <body> when the focused control goes busy. Because
// aria-disabled does not block activation, the caller must guard re-entry (a
// boolean flag, or checking aria-disabled). aria-busy announces the state and
// the .is-busy class dims the control and shows a progress cursor. This is the
// canonical busy affordance; prefer it over toggling `disabled` on a focused
// control, which steals focus.
export function setBusy(el: HTMLElement, label?: string): void {
  if (label !== undefined) setButtonLabel(el, label);
  el.setAttribute("aria-disabled", "true");
  el.setAttribute("aria-busy", "true");
  el.classList.add("is-busy");
}

// clearBusy reverses setBusy, restoring the control's label when one is given.
export function clearBusy(el: HTMLElement, label?: string): void {
  if (label !== undefined) setButtonLabel(el, label);
  el.removeAttribute("aria-disabled");
  el.removeAttribute("aria-busy");
  el.classList.remove("is-busy");
}

// How long a download's object URL outlives the click. Some browsers start
// the download asynchronously and cancel it when the URL is revoked on the next
// tick; half a minute is ample, and holding the blob that long is harmless.
const DOWNLOAD_REVOKE_MS = 30_000;

// downloadBlob saves blob under filename through a temporary object URL and a
// synthetic link click, then revokes the URL once the download has had time to
// start.
export function downloadBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), DOWNLOAD_REVOKE_MS);
}

// setFieldError marks (or clears) a form field's invalid state uniformly: the
// red border/background via .invalid on the wrapper, aria-invalid on the input
// so a screen reader announces it, and the rule text in the error element. An
// empty message clears all three. Shared by the hand-rolled per-field error
// setters across the views.
export function setFieldError(
  field: HTMLElement | null,
  input: HTMLElement | null | undefined,
  errorEl: HTMLElement | null,
  message: string,
): void {
  field?.classList.toggle("invalid", !!message);
  input?.setAttribute("aria-invalid", message ? "true" : "false");
  if (errorEl) errorEl.textContent = message;
}

// CLIPBOARD_UNAVAILABLE_MSG is shown when the Clipboard API is absent (an
// insecure plain-http origin, or an embedded browser). Defined once so every
// copy path reports it identically.
export const CLIPBOARD_UNAVAILABLE_MSG =
  "Copy is unavailable in this browser; it may need a secure (https) connection.";

// writeToClipboard is the shared clipboard primitive: it never throws, reporting
// the outcome instead. "unavailable" means the Clipboard API is absent; "failed"
// means the write was rejected; "ok" means it succeeded. The availability check
// and the rejection catch live here so a caller cannot silently no-op (the old
// Copy URL bug) or leak an unhandled rejection. Callers add their own feedback (a
// toast, a button pulse) on the result.
export async function writeToClipboard(value: string): Promise<"ok" | "unavailable" | "failed"> {
  // The Clipboard API is missing outright, or present but unusable outside a
  // secure context (plain http on a non-localhost origin, and some embedded
  // browsers). Treat both as "unavailable" so the caller shows the actionable
  // message instead of a bare "Copy failed".
  if (!navigator.clipboard || window.isSecureContext === false) return "unavailable";
  try {
    await navigator.clipboard.writeText(value);
    return "ok";
  } catch {
    return "failed";
  }
}

// reportClipboardFailure shows the standard toast for a non-ok writeToClipboard
// result, so the unavailable and failed cases read the same at every Copy button.
export function reportClipboardFailure(result: "unavailable" | "failed"): void {
  if (result === "unavailable") showToast(CLIPBOARD_UNAVAILABLE_MSG, "warn");
  else showToast("Copy failed", "error");
}

// copyText writes value to the clipboard and reports the outcome as a toast: the
// success message on success, and the shared unavailable/failed toast otherwise.
// Used by the plain Copy buttons; the dashboard's copy buttons call
// writeToClipboard directly so they can add their "copied" pulse.
export function copyText(value: string, successMessage: string): void {
  void writeToClipboard(value).then((result) => {
    if (result === "ok") showToast(successMessage);
    else reportClipboardFailure(result);
  });
}

// setText and setHidden write only when the value actually changes. A card is
// re-synced on every 3 s poll, so an unconditional write would dirty the DOM and,
// for a role=status live region, re-announce an unchanged message to a screen
// reader on every tick. These make the diffed-write convention uniform rather
// than repeating a hand-written guard at each call site.
export function setText(el: HTMLElement, text: string): void {
  if (el.textContent !== text) el.textContent = text;
}

// setAttr writes an attribute only when its value changes, like setText. A poll
// re-renders every card, and an unchanged write still costs a mutation record and
// can make a screen reader repeat the attribute. An empty value means the
// attribute is absent: it is removed, never written empty, so an empty title does
// not mask an ancestor's tooltip. Covers title, class, aria-* and data-*; a write
// that also swaps other state stays inline.
export function setAttr(el: Element, name: string, value: string): void {
  if (value === "") {
    if (el.hasAttribute(name)) el.removeAttribute(name);
  } else if (el.getAttribute(name) !== value) el.setAttribute(name, value);
}
// announce puts a message in a polite live region (role=status, present in the
// page from load so the first message is read). The region is cleared first,
// so a repeat of the same message is announced again.
export function announce(region: HTMLElement | null, message: string): void {
  if (!region) return;
  region.textContent = "";
  // The next frame, so the clear and the new text are separate mutations.
  requestAnimationFrame(() => {
    region.textContent = message;
  });
}

// focusTarget classifies where focus (or a click) went relative to a popup and
// the control that opens it, for closesOnFocusOut: nowhere (the window blurred),
// into the popup, onto the opener, or elsewhere on the page.
export function focusTarget(t: EventTarget | null, popup: Node, opener: Node): FocusTarget {
  if (!(t instanceof Node)) return "none";
  if (popup.contains(t)) return "menu";
  if (opener.contains(t)) return "button";
  return "outside";
}

// focusDropped reports whether keyboard focus fell to the document body (or
// nowhere), as it does when the element holding it is removed; a focus move
// the operator made since then must be left alone.
export function focusDropped(): boolean {
  return document.activeElement === null || document.activeElement === document.body;
}

// showUnconfirmed shows the toast for a change whose outcome is unknown
// (unconfirmedText), held as long as an error so its advice can be read, and
// dismissible.
export function showUnconfirmed(what: string, next: string): void {
  showToast(unconfirmedText(what, next), "warn", ERROR_TTL_MS);
}

// focusOnOrDropped reports whether focus is still on el (or inside it) or
// has fallen to the page: where an action that settles later may move it.
export function focusOnOrDropped(el: Element): boolean {
  return holdsFocus(el) || focusDropped();
}

// holdsFocus reports whether keyboard focus is on el or inside it.
export function holdsFocus(el: Element): boolean {
  const active = document.activeElement;
  return active !== null && el.contains(active);
}

// focusWorkspace moves focus to the workspace region when the control
// holding it went away, without scrolling (see web/AGENTS.md), and returns
// it.
export function focusWorkspace(): HTMLElement | null {
  const main = document.getElementById("main-content");
  main?.focus({ preventScroll: true });
  return main;
}

// focusNeighbour moves focus, after the item holding it went away, to the
// control of the first of ids that find still resolves (the item's
// neighbours from neighbourOrder; after an Enable, the new device card), else
// to the workspace, and announces message(that item's name, or null) in
// region.
export function focusNeighbour(
  region: HTMLElement | null,
  ids: readonly string[],
  find: (id: string) => { control: HTMLElement; name: string } | undefined,
  message: (next: string | null) => string,
): void {
  const next = ids.map(find).find((n) => n !== undefined);
  if (next) {
    // The control may be out of view (the removed item was last and the one
    // before it is tall), so bring it just into view.
    next.control.focus({ preventScroll: true });
    next.control.scrollIntoView({ block: "nearest" });
  } else {
    focusWorkspace();
  }
  announce(region, message(next?.name ?? null));
}

// scrollBehavior is how a scripted scroll moves: smoothly, unless the viewer
// asked for reduced motion (an explicit "smooth" is not overridden by the
// stylesheet's reduced-motion rule).
export function scrollBehavior(): ScrollBehavior {
  return window.matchMedia?.(REDUCED_MOTION_QUERY).matches ? "auto" : "smooth";
}

// REDUCED_MOTION_QUERY is the media query for the viewer's reduced-motion
// preference, shared by the scripts that follow it.
export const REDUCED_MOTION_QUERY = "(prefers-reduced-motion: reduce)";

// moveNode puts node before target in parent (last when null). Between two
// places in the page that is Element.moveBefore, which keeps a focus inside
// node; it throws for a node or a parent outside the page, and Safari does not
// have it, so there insertBefore moves the node, which drops the focus: see
// keepFocus.
export function moveNode(parent: Element, node: Element, target: Element | null): void {
  if (typeof parent.moveBefore === "function" && parent.isConnected && node.isConnected) parent.moveBefore(node, target);
  else parent.insertBefore(node, target);
}

// keepFocus runs change, which moves nodes about the page, and gives a focus
// that it dropped back to the element that held it, if that is still in the
// page. It does so once, after the whole change or when it throws, and without
// scrolling: the caller decides whether the page should follow the focus.
export function keepFocus(doc: Document, change: () => void): void {
  const held = doc.activeElement as HTMLElement | null;
  try {
    change();
  } finally {
    const now = doc.activeElement;
    if (held !== now && held?.isConnected && (now === null || now === doc.body)) held.focus({ preventScroll: true });
  }
}

// orderChildren puts nodes into parent in the given order. In steady state
// nothing moves, so keyboard focus and a screen reader's position inside a
// node survive the render; a focus inside a node that does move is kept
// (moveNode, keepFocus). It walks element siblings from the first, so a child
// it does not manage (a placeholder) ends up after the managed ones.
export function orderChildren(parent: Element, nodes: Iterable<Element>): void {
  keepFocus(parent.ownerDocument, () => {
    let prev: Element | null = null;
    for (const node of nodes) {
      const target: Element | null = prev ? prev.nextElementSibling : parent.firstElementChild;
      if (node !== target) moveNode(parent, node, target);
      prev = node;
    }
  });
}

// part finds an element of a card's static markup by id, looking only inside
// the card's root, so a card class reaches no markup but its own. Like
// querySelector's, the type parameter is an unchecked narrowing.
export function part<T extends HTMLElement = HTMLElement>(root: HTMLElement | null, id: string): T | null {
  return root?.querySelector<T>(`#${id}`) ?? null;
}

// setLoading marks a region that is laid out before its first read arrives:
// .is-loading draws the placeholders, aria-busy tells assistive technology the
// content is not there yet, and inert on its body keeps its controls from being
// used or focused before their values are known. The region itself and its
// .section-head stay out of inert, so the heading and the busy state remain in
// the accessibility tree. A child added while loading is not made inert.
export function setLoading(el: HTMLElement, loading: boolean): void {
  if (el.classList.contains("is-loading") === loading) return;
  el.classList.toggle("is-loading", loading);
  for (const child of el.children) {
    if (child instanceof HTMLElement && !child.classList.contains("section-head")) child.inert = loading;
  }
  if (loading) el.setAttribute("aria-busy", "true");
  else el.removeAttribute("aria-busy");
}

export function setHidden(el: HTMLElement, hidden: boolean): void {
  if (el.hidden !== hidden) el.hidden = hidden;
}

// formatUptime renders a seconds count as a compact human string. Seconds are
// shown only below one hour, and only when the caller opts in: the dashboard top
// ribbon passes { seconds: true } so a freshly (re)started appliance shows its
// uptime advancing, while a long-running appliance settles to minute resolution
// rather than churning a seconds field forever. This matches the pre-existing
// dashboard formatter byte-for-byte. The system info list omits seconds entirely
// because it is a static row that should not churn on every render.
export function formatUptime(totalSeconds: number, opts: { seconds?: boolean } = {}): string {
  const d = Math.floor(totalSeconds / 86400);
  const h = Math.floor((totalSeconds % 86400) / 3600);
  const m = Math.floor((totalSeconds % 3600) / 60);
  if (d > 0) return `${d}d ${h}h ${String(m).padStart(2, "0")}m`;
  if (h > 0) return `${h}h ${String(m).padStart(2, "0")}m`;
  if (opts.seconds) return `${m}m ${String(Math.floor(totalSeconds % 60)).padStart(2, "0")}s`;
  return `${m}m`;
}

// formatRelative renders the age of an event as a compact "N ago" string, given
// two epoch-millisecond instants (the event and now). Callers map the event onto
// the browser clock before calling, so this stays a pure, browser-free
// formatter. A future-dated instant (small forward skew) clamps to "just now".
export function formatRelative(fromMs: number, toMs: number): string {
  // An unknown instant (NaN) would otherwise fall through every threshold to
  // "NaN ago"; render nothing instead.
  if (!Number.isFinite(fromMs) || !Number.isFinite(toMs)) return "";
  const s = Math.floor(Math.max(0, toMs - fromMs) / 1000);
  if (s < 10) return "just now";
  if (s < 60) return `${s}s ago`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ago`;
  return `${Math.floor(h / 24)}d ago`;
}

// modeLabel maps a stream mode to its display label.
export function modeLabel(mode: string): string {
  return mode === "pcm" ? "PCM L16" : "OPUS";
}

// deviceStateBadge maps a device runtime state to the status-badge class and
// label shown in both the dashboard cards and the system device table.
export function deviceStateBadge(state: string): { cls: string; label: string } {
  if (state === "skipped") return { cls: "status-badge crit", label: "Skipped" };
  if (state === "failed") return { cls: "status-badge crit", label: "Failed" };
  if (state === "disabled") return { cls: "status-badge idle", label: "Disabled" };
  return { cls: "status-badge ok", label: "Serving" };
}

// parkFocus moves focus to the view section holding container (focusable,
// ringless, and never removed), else to container itself, for a control in
// container that is about to go or has just gone. It does not scroll.
export function parkFocus(container: HTMLElement): void {
  const target = container.closest<HTMLElement>(".view-container") ?? container;
  if (!target.hasAttribute("tabindex")) target.tabIndex = -1;
  target.focus({ preventScroll: true });
}

// renderLoadError replaces a container's contents with a failure message and a
// Retry button, and marks the container as an assertive live region (role=alert)
// so the cold load error is announced to screen readers rather than appearing
// silently. loadingText is shown in place while the retry runs; onRetry performs
// the reload. The caller owns which element is the container (an existing
// placeholder for the dashboard, a dedicated paragraph for the system view) so
// this never disturbs the surrounding layout.
export function renderLoadError(
  container: HTMLElement,
  message: string,
  loadingText: string,
  onRetry: () => void,
): void {
  container.hidden = false;
  container.setAttribute("role", "alert");
  container.textContent = `${message} `;
  const retry = button({ variant: "secondary", label: "Retry" });
  retry.addEventListener("click", () => {
    // Replacing the content removes the focused Retry button; clearLoadError
    // parks focus so it does not drop to the page body, and drops the alert
    // role so the loading text is not read as an alert. A later failure re-adds
    // the role when renderLoadError runs again.
    clearLoadError(container);
    container.textContent = loadingText;
    onRetry();
  });
  container.appendChild(retry);
}

// clearLoadError ends a load-error state ahead of the caller rewriting or
// removing the container: it drops the alert role, so the benign text that
// follows is not announced as an error, and parks focus (see parkFocus) when
// the Retry button held it, since that button is about to go. It returns
// whether focus was parked, so the caller can announce the recovery.
export function clearLoadError(container: HTMLElement): boolean {
  container.removeAttribute("role");
  if (!holdsFocus(container)) return false;
  parkFocus(container);
  return true;
}

// The longest last word kept whole next to the new-tab icon; a longer word
// keeps only its last TAIL_CHARS characters there.
const TAIL_WORD_MAX = 12;
const TAIL_CHARS = 6;

// externalTailStart is where the no-wrap tail of an external link's text
// starts: the last word, or the end of a long one.
export function externalTailStart(text: string): number {
  const word = text.lastIndexOf(" ") + 1;
  return text.length - word > TAIL_WORD_MAX ? Math.max(word, text.length - TAIL_CHARS) : word;
}

// externalLink builds a link that opens in a new tab (the appliance UI stays
// open behind it), with rel="noopener" so the new page cannot reach back into
// this one, a small external-link icon kept on one line with the end of the
// text (see externalTailStart), and a visually hidden
// note so a screen reader says so too. Pass a .btn class and an icon for a
// button-styled link.
export function externalLink(href: string, text: string, opts: { className?: string; icon?: string } = {}): HTMLAnchorElement {
  const a = document.createElement("a");
  if (opts.className) a.className = opts.className;
  a.href = href;
  a.target = "_blank";
  a.rel = "noopener";
  if (opts.icon) a.appendChild(iconSpan(opts.icon, "btn-icon"));
  // The end of the text and the new-tab icon share a no-wrap span, so a
  // wrapping link never leaves the icon alone on the next line. The span holds
  // the last word, or only its last few characters when the word is long (a
  // repository URL), which must still wrap to fit a narrow screen. One label
  // span holds both parts, so a .btn link's flex gap does not split them.
  const cut = externalTailStart(text);
  const tail = h("span", { class: "external-tail" }, text.slice(cut));
  tail.appendChild(iconSpan(ICON_EXTERNAL, "external-icon"));
  const label = h("span", text.slice(0, cut));
  label.appendChild(tail);
  a.appendChild(label);
  a.appendChild(h("span", { class: "visually-hidden" }, " (opens in a new tab)"));
  return a;
}
