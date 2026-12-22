// Rendered UI sweep: drives Chromium through every view of the compiled web UI,
// served by the mock API in mock-server.ts, and checks what only a rendered page
// can show:
//
//   - composited text contrast (WCAG AA, plus the SMALL_TEXT floor for the
//     secondary and muted text tokens), measured on the colours the browser
//     actually computes rather than on token pairs (test/contrast.test.ts);
//   - no horizontal page overflow at a phone and a desktop width;
//   - text that grows with the browser's default font size (compared with the
//     same element at the stock 16 px);
//   - meter rows that keep their height while the live levels change;
//   - focus after a load failure: with chosen endpoints failing, focus on Retry
//     lands on the view section once the load recovers, the alert role goes, and
//     the Dashboard announces "Devices loaded." (once, in the first combination);
//   - an Available Devices card patched in place: after the device's name and
//     capabilities change between polls, a selection in its id row survives and
//     the card shows the new text (also once);
//   - the focus in a device card's settings form while the card moves or is
//     rebuilt, with Element.moveBefore and, as in Safari, without it, and that
//     a rebuild leaves the focused field in the window, and that a focused
//     control of the card itself keeps its focus or hands it to Settings (also
//     once);
//   - the settings form's selects: their labels and descriptions, and what a
//     pick in each does to the other fields; and what a save sends, a save the
//     appliance refuses, and Opus on hardware without 48 kHz (also once);
//   - the native <dialog> modals: the confirm dialog open (audited like a view,
//     in every combination), and, once, that Cancel takes focus, Escape and an
//     outside click close a confirm and return focus, the access-token
//     prompt and the restart modal stay open under Escape, and the update modal
//     closes an open confirm, goes when the update fails and shows again;
//   - the settings panel of the first device card and of the file: device's
//     card open (audited like a view, in every combination), and that nothing
//     in it passes its card's right edge;
//   - once, at a tablet width, that the Stream Status table fits its scroll
//     box with the mock's long file: device id in it;
//   - once, in both color schemes with forced colors on (Windows High Contrast),
//     that switches, channels, tabs and CLIP buttons show whether they are on, and
//     that a loading switch does not and the System page's bars can be seen.
//
// It runs every combination of theme, viewport width and browser default font
// size, over each view plus the open notification panel, theme menu and error
// toast, prints a report grouped by combination and then by finding, and exits
// non-zero on any failure.
//
//   task web:sweep
//   npx -p playwright@1.59.0 node web/e2e/sweep.ts <dist dir> [flags]
//
// Flags: --only-view <dashboard|events|system|about>, --only-theme
// <light|dark>, --only-width <px>, --only-font <px>, --headed, and
// --keep-open (leave the headed browser and mock server up after the report
// until Ctrl-C).
//
// Playwright is not a dependency of this repository: the task runs this file
// under `npx -p playwright@<version>`, which puts the package's bin directory
// on PATH, and loadPlaywright resolves the package from there.
//
// Known limits, reported rather than hidden: text drawn by ::before/::after
// content, placeholders and canvas is not checked; a background is resolved
// through the element's ancestors only, so translucent text positioned over an
// unrelated sibling is measured against its ancestors' ground; url() background
// images are treated as transparent and counted; text under a filter, a blend
// mode or a backdrop filter showing through a translucent background is not
// modelled, and is skipped and counted.

import { existsSync } from "node:fs";
import { delimiter, dirname, join, resolve } from "node:path";
import { pathToFileURL } from "node:url";

import { startMockServer, type DevicesEdit, type MockServer } from "./mock-server.ts";
import type { Browser, BrowserContext, Page, Playwright } from "./playwright.d.ts";
import type { UpdatePhase } from "../src/lib/types.ts";

const PLAYWRIGHT_VERSION = "1.59.0";
// theme-init.ts reads this key before the first paint; web/src/lib/theme.ts
// THEME_KEY holds the same value.
const THEME_KEY = "remote-mic-theme";

const THEMES = ["light", "dark"] as const;
const WIDTHS = [320, 1280] as const;
// Browser default font sizes: 16 px is the stock setting, 20 and 24 px are the
// "Large" and "Very large" settings a low-vision operator picks.
const FONT_SIZES = [16, 20, 24] as const;
const VIEWS = ["dashboard", "events", "system", "about"] as const;
type ViewName = (typeof VIEWS)[number];

// The selector each view renders once its data arrived, so a check never runs
// against a loading placeholder.
const VIEW_READY: Record<ViewName, string> = {
  dashboard: "#view-dashboard .meter-track-wrapper",
  events: "#view-events .ev-list",
  system: "#view-system:not(:has([aria-busy=\"true\"])) #sys-info-card .info-grid dd",
  about: "#view-about .about-body",
};

// WCAG 2.1 SC 1.4.3, and the stricter floor test/contrast.test.ts holds the
// secondary and muted text tokens to.
const AA = 4.5;
const AA_LARGE = 3;
const SMALL_TEXT = 5.5;
const SMALL_TEXT_TOKENS = ["--text-secondary", "--text-muted"];

// A meter row may not change height as the readout moves through every value.
// SC 1.4.4 (Resize text): with a larger browser default font size, text must
// grow in proportion. A text element fails when it reaches less than this share
// of the growth the setting asks for (at 24 px, 1.5x its 16 px size).
const SCALE_TOLERANCE = 0.95;

// Meter rows are sampled for at least one full level cycle of the mock (4 s),
// and on until every row has shown both its silent (-inf) and its widest
// (-xx.x dBFS) readout, up to two cycles.
const STABILITY_MIN_MS = 4300;
const STABILITY_MAX_MS = 8600;

// ---------------------------------------------------------------------------
// Findings and report

type Kind = "contrast" | "overflow" | "stability" | "scaling" | "render" | "js-error" | "focus";

interface Finding {
  kind: Kind;
  // Where it happened: the view or open state.
  where: string;
  // What: a stable description used to merge the same finding across combos.
  key: string;
  detail: string;
}

interface Combo {
  theme: (typeof THEMES)[number];
  width: number;
  font: number;
}

function comboName(c: Combo): string {
  return `${c.theme} ${c.width}px font ${c.font}px`;
}

interface ContrastHit {
  selector: string;
  text: string;
  fg: string;
  bg: string;
  ratio: number;
  min: number;
  floor: string;
  fontSize: number;
  fontWeight: number;
  ariaHidden: boolean;
}

interface ContrastResult {
  checked: number;
  hits: ContrastHit[];
  // The computed font size of every checked text element, keyed by its
  // selector and text, for the text-scaling comparison across font sizes.
  sizes: Array<[string, number]>;
  skipped: Record<string, number>;
}

interface OverflowResult {
  scrollWidth: number;
  clientWidth: number;
  offenders: Array<{ selector: string; right: number; width: number }>;
}

interface ContainResult {
  boxRight: number;
  // How many visible, unclipped elements in the scope were measured.
  checked: number;
  offenders: Array<{ selector: string; right: number }>;
}

interface StabilityResult {
  // heights pairs each distinct row height with the first readout seen at it.
  rows: Array<{ selector: string; heights: Array<[number, string]>; readouts: string[] }>;
  cards: Array<{ selector: string; heights: number[] }>;
}

// ---------------------------------------------------------------------------
// In-page audits. page.evaluate serializes each function to source and runs it
// in the page, so they must not reference anything outside their own bodies.

function auditContrast(opts: { scope: string | null; smallTokens: string[]; aa: number; aaLarge: number; smallText: number }): ContrastResult {
  interface RGBA { r: number; g: number; b: number; a: number }
  const TRANSPARENT: RGBA = { r: 0, g: 0, b: 0, a: 0 };
  const skipped: Record<string, number> = {};
  const skip = (why: string): void => {
    skipped[why] = (skipped[why] ?? 0) + 1;
  };

  // Parses the forms Chromium's computed style returns: rgb()/rgba() in either
  // comma or space syntax, and color(srgb ...) for colours it keeps in a wider
  // form. Channels are returned straight (not premultiplied).
  function parse(raw: string): RGBA | null {
    const s = raw.trim();
    if (s === "transparent") return TRANSPARENT;
    let m = /^rgba?\(([^)]+)\)$/.exec(s);
    if (m) {
      const [r, g, b, a = 1] = (m[1] ?? "").split(/[\s,/]+/).filter(Boolean).map(Number);
      if (r === undefined || g === undefined || b === undefined) return null;
      return { r, g, b, a };
    }
    m = /^color\(srgb ([^)]+)\)$/.exec(s);
    if (m) {
      const [r, g, b, a = 1] = (m[1] ?? "").split(/[\s/]+/).filter(Boolean).map(Number);
      if (r === undefined || g === undefined || b === undefined) return null;
      return { r: r * 255, g: g * 255, b: b * 255, a };
    }
    return null;
  }
  const hex = (c: RGBA): string => {
    const h = (v: number): string => Math.round(Math.min(255, Math.max(0, v))).toString(16).padStart(2, "0");
    return `#${h(c.r)}${h(c.g)}${h(c.b)}${c.a < 0.999 ? h(c.a * 255) : ""}`;
  };

  // Source-over on premultiplied colour, so group opacity composes exactly.
  interface Pre { r: number; g: number; b: number; a: number }
  const pre = (c: RGBA): Pre => ({ r: c.r * c.a, g: c.g * c.a, b: c.b * c.a, a: c.a });
  const over = (top: Pre, under: Pre): Pre => ({
    r: top.r + under.r * (1 - top.a),
    g: top.g + under.g * (1 - top.a),
    b: top.b + under.b * (1 - top.a),
    a: top.a + under.a * (1 - top.a),
  });
  const scale = (c: Pre, k: number): Pre => ({ r: c.r * k, g: c.g * k, b: c.b * k, a: c.a * k });
  const unpre = (c: Pre): RGBA => (c.a <= 0 ? { r: 0, g: 0, b: 0, a: 0 } : { r: c.r / c.a, g: c.g / c.a, b: c.b / c.a, a: c.a });

  const lum = (c: RGBA): number => {
    const ch = (v: number): number => {
      const s = v / 255;
      return s <= 0.04045 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
    };
    return 0.2126 * ch(c.r) + 0.7152 * ch(c.g) + 0.0722 * ch(c.b);
  };
  const ratio = (a: RGBA, b: RGBA): number => {
    const la = lum(a);
    const lb = lum(b);
    return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05);
  };

  // Splits a computed background-image list at its top-level commas.
  function layers(bgImage: string): string[] {
    if (bgImage === "none") return [];
    const out: string[] = [];
    let depth = 0;
    let start = 0;
    for (let i = 0; i < bgImage.length; i++) {
      const ch = bgImage[i];
      if (ch === "(") depth++;
      else if (ch === ")") depth--;
      else if (ch === "," && depth === 0) {
        out.push(bgImage.slice(start, i).trim());
        start = i + 1;
      }
    }
    out.push(bgImage.slice(start).trim());
    return out;
  }

  // Every paint layer of one element as a set of candidate colours in paint
  // order (bottom first): the background colour, then each background image
  // from the last listed (bottom) to the first (top). A gradient whose stops are
  // all equal is a solid layer; any other gradient contributes each stop as a
  // candidate, and the audit keeps the worst. A gradient drawn once at a size in
  // px is an icon beside the text (a select's arrow), not a ground under it.
  let imageBackgrounds = 0;
  function paintLayers(cs: CSSStyleDeclaration): RGBA[][] {
    const out: RGBA[][] = [];
    const bg = parse(cs.backgroundColor);
    if (bg && bg.a > 0) out.push([bg]);
    if (cs.backgroundImage === "none") return out;
    const sizes = layers(cs.backgroundSize);
    const repeats = layers(cs.backgroundRepeat);
    for (const [i, layer] of [...layers(cs.backgroundImage).entries()].reverse()) {
      // A list shorter than the images repeats from its start.
      const icon = repeats[i % repeats.length] === "no-repeat" && /^[\d.]+px [\d.]+px$/.test(sizes[i % sizes.length] ?? "");
      if (layer.includes("gradient(")) {
        if (icon) continue;
        const stops = (layer.match(/rgba?\([^)]*\)|color\(srgb[^)]*\)/g) ?? [])
          .map(parse)
          .filter((c): c is RGBA => c !== null);
        const unique = stops.filter((c, i) => stops.findIndex((d) => hex(d) === hex(c)) === i);
        if (unique.length > 0) out.push(unique);
      } else if (layer.startsWith("url(")) {
        imageBackgrounds++;
      }
    }
    return out;
  }

  const probeColor = (token: string): string | null => {
    if (!getComputedStyle(document.documentElement).getPropertyValue(token).trim()) return null;
    const probe = document.createElement("span");
    probe.style.color = `var(${token})`;
    document.body.appendChild(probe);
    const c = getComputedStyle(probe).color;
    probe.remove();
    return c;
  };
  const smallColors = new Set(opts.smallTokens.map(probeColor).filter((c): c is string => c !== null));
  const smallNames = new Map(opts.smallTokens.map((t) => [probeColor(t), t] as const));

  // looping reports an animation that repeats for ever, as a pulse does.
  function looping(a: Animation): boolean {
    return a.effect?.getComputedTiming().iterations === Infinity;
  }

  // Settle every animation first: finish the one-shot ones, so an entrance
  // fade is read at its end, and hold the looping ones at their start.
  for (const a of document.getAnimations()) {
    if (looping(a)) {
      a.pause();
      a.currentTime = 0;
    } else {
      try {
        a.finish();
      } catch {
        // An infinite effect cannot finish; looping() caught those already.
      }
    }
  }

  // lowestOpacity is the dimmest opacity el reaches: its current one, or the
  // lowest keyframe opacity of a looping animation on it.
  function lowestOpacity(el: Element, current: number): number {
    let low = current;
    for (const a of el.getAnimations()) {
      if (!looping(a)) continue;
      const effect = a.effect as KeyframeEffect | null;
      for (const k of effect?.getKeyframes() ?? []) {
        const o = Number(k.opacity);
        if (k.opacity !== undefined && Number.isFinite(o)) low = Math.min(low, o);
      }
    }
    return low;
  }

  function describe(el: Element): string {
    const one = (e: Element): string => {
      let s = e.tagName.toLowerCase();
      if (e.id) return `${s}#${e.id}`;
      const cls = [...e.classList].slice(0, 2);
      if (cls.length) s += "." + cls.join(".");
      return s;
    };
    const parts: string[] = [];
    let cur: Element | null = el;
    while (cur && cur !== document.body && parts.length < 3) {
      parts.unshift(one(cur));
      if (cur.id) break;
      cur = cur.parentElement;
    }
    return parts.join(" > ");
  }

  function visible(el: Element): boolean {
    const opts2 = { opacityProperty: true, visibilityProperty: true, checkOpacity: true, checkVisibilityCSS: true };
    if (!el.checkVisibility(opts2)) return false;
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  }

  const scopeRoot = opts.scope ? document.querySelector(opts.scope) : document.body;
  const hits: ContrastHit[] = [];
  const sizes: Array<[string, number]> = [];
  let checked = 0;
  if (!scopeRoot) return { checked, hits, sizes, skipped: { "scope not found": 1 } };

  // The canvas under the root: white unless the page paints its own, which
  // every theme here does on html or body.
  const canvas: Pre = pre({ r: 255, g: 255, b: 255, a: 1 });

  for (const el of scopeRoot.querySelectorAll<HTMLElement>("*")) {
    let text = "";
    const tag = el.tagName;
    if (tag === "INPUT" || tag === "TEXTAREA") {
      const input = el as HTMLInputElement;
      if (["checkbox", "radio", "range", "color", "hidden", "file"].includes(input.type)) continue;
      text = input.type === "password" ? "•".repeat(input.value.length) : input.value;
      if (!text && input.placeholder) {
        skip("placeholder (not checked)");
        continue;
      }
    } else if (tag === "SELECT") {
      const sel = el as HTMLSelectElement;
      text = sel.selectedOptions[0]?.textContent ?? "";
    } else if (tag === "SCRIPT" || tag === "STYLE" || tag === "OPTION" || tag === "svg") {
      continue;
    } else {
      for (const n of el.childNodes) if (n.nodeType === Node.TEXT_NODE) text += n.textContent ?? "";
    }
    text = text.trim();
    if (!text) continue;

    if (el.closest(".visually-hidden")) {
      skip("visually hidden");
      continue;
    }
    if (!visible(el)) continue;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 1 && rect.height <= 1) {
      skip("visually hidden");
      continue;
    }
    if (el.closest(":disabled, [aria-disabled='true']")) {
      skip("disabled control");
      continue;
    }
    // Glyph-only text (a bullet separator, an arrow) carries no words; SC 1.4.3
    // covers text, and these are decorative.
    if (!/[\p{L}\p{N}]/u.test(text)) {
      skip("decorative glyph");
      continue;
    }

    const path: HTMLElement[] = [];
    for (let cur: HTMLElement | null = el; cur; cur = cur.parentElement) path.unshift(cur);
    const styles = path.map((e) => getComputedStyle(e));
    // A filter or blend mode on the text or anything under it, or a backdrop
    // filter with no opaque background between it and the text, changes the
    // colours this model composites; such text is skipped and counted, never
    // passed. A backdrop filter under an opaque layer (the modal card over the
    // blurred scrim, the action bar's own background) cannot change the text's
    // contrast.
    let unmodelled = false;
    let opaqueAbove = false;
    for (let i = styles.length - 1; i >= 0 && !unmodelled; i--) {
      const s = styles[i];
      if (!s) continue;
      const opaque = (parse(s.backgroundColor)?.a ?? 0) >= 1 && Number(s.opacity) >= 1;
      if (s.filter !== "none" || s.mixBlendMode !== "normal") unmodelled = true;
      else if (s.backdropFilter && s.backdropFilter !== "none" && !opaqueAbove && !opaque) unmodelled = true;
      opaqueAbove ||= opaque;
    }
    if (unmodelled) {
      skip("filter, blend mode or translucent backdrop filter (not modelled)");
      continue;
    }
    const paint = styles.map(paintLayers);
    const opacity = styles.map((s, i) => {
      const e = path[i];
      return e ? lowestOpacity(e, Number(s.opacity)) : Number(s.opacity);
    });

    const cs = styles.at(-1);
    if (!cs) continue;
    const fgRaw = parse(cs.color);
    if (!fgRaw) {
      skip(`unparsed colour ${cs.color}`);
      continue;
    }
    checked++;

    // Enumerate one candidate per gradient layer (the first 64 combinations;
    // the UI paints at most one gradient under any text today), render the
    // path's groups with and without the text on top, and keep the worst ratio.
    const slots: RGBA[][] = paint.flat();
    let combos = 1;
    for (const s of slots) combos *= s.length;
    let worst = Infinity;
    let worstFg: RGBA = fgRaw;
    let worstBg: RGBA = fgRaw;
    const total = Math.min(combos, 64);
    for (let k = 0; k < total; k++) {
      let rem = k;
      const choice = slots.map((s) => {
        // The fallback never applies: an empty slot makes total 0.
        const c = s[rem % s.length] ?? TRANSPARENT;
        rem = Math.floor(rem / s.length);
        return c;
      });
      let idx = 0;
      const chosen = paint.map((lv) => lv.map(() => choice[idx++] ?? TRANSPARENT));
      const render = (i: number, withText: boolean): Pre => {
        let acc: Pre = pre(TRANSPARENT);
        for (const c of chosen[i] ?? []) acc = over(pre(c), acc);
        if (i < path.length - 1) acc = over(render(i + 1, withText), acc);
        else if (withText) acc = over(pre(fgRaw), acc);
        return scale(acc, opacity[i] ?? 1);
      };
      const bg = unpre(over(render(0, false), canvas));
      const fg = unpre(over(render(0, true), canvas));
      const r = ratio(fg, bg);
      if (r < worst) {
        worst = r;
        worstFg = fg;
        worstBg = bg;
      }
    }

    const size = parseFloat(cs.fontSize);
    sizes.push([`${describe(el)} "${text.slice(0, 32)}"`, size]);
    const weight = Number(cs.fontWeight) || 400;
    const large = size >= 24 || (size >= 18.66 && weight >= 700);
    const small = smallColors.has(cs.color);
    const min = small ? Math.max(opts.smallText, large ? opts.aaLarge : opts.aa) : large ? opts.aaLarge : opts.aa;
    const floor = small ? `SMALL_TEXT (${smallNames.get(cs.color)})` : large ? "AA large" : "AA";
    if (worst + 1e-6 < min) {
      hits.push({
        selector: describe(el),
        text: text.length > 48 ? text.slice(0, 45) + "..." : text,
        fg: hex(worstFg),
        bg: hex(worstBg),
        ratio: Math.round(worst * 100) / 100,
        min,
        floor,
        fontSize: size,
        fontWeight: weight,
        ariaHidden: el.closest("[aria-hidden='true']") !== null,
      });
    }
  }
  if (imageBackgrounds) skipped["url() background layer (treated as transparent)"] = imageBackgrounds;
  return { checked, hits, sizes, skipped };
}

function auditOverflow(): OverflowResult {
  const root = document.scrollingElement ?? document.documentElement;
  const vw = root.clientWidth;
  const describe = (el: Element): string => {
    const parts: string[] = [];
    let cur: Element | null = el;
    while (cur && cur !== document.body && parts.length < 3) {
      let s = cur.tagName.toLowerCase();
      if (cur.id) {
        parts.unshift(`${s}#${cur.id}`);
        break;
      }
      const cls = [...cur.classList].slice(0, 2);
      if (cls.length) s += "." + cls.join(".");
      parts.unshift(s);
      cur = cur.parentElement;
    }
    return parts.join(" > ");
  };
  // Content inside its own horizontal scroller (a wide table in .table-scroll)
  // does not widen the page, so it is not an offender.
  const clipped = (el: Element): boolean => {
    for (let cur = el.parentElement; cur && cur !== document.body && cur !== document.documentElement; cur = cur.parentElement) {
      const ox = getComputedStyle(cur).overflowX;
      if (ox !== "visible") return true;
    }
    return false;
  };
  const offenders: OverflowResult["offenders"] = [];
  for (const el of document.body.querySelectorAll("*")) {
    const r = el.getBoundingClientRect();
    if (r.width === 0 || r.right <= vw + 1 || clipped(el)) continue;
    // Report the element that sticks out of its parent, not every ancestor it
    // drags along.
    const parent = el.parentElement;
    if (parent && parent !== document.body && parent.getBoundingClientRect().right > vw + 1) continue;
    offenders.push({ selector: describe(el), right: Math.round(r.right), width: Math.round(r.width) });
  }
  offenders.sort((a, b) => b.right - a.right);
  return { scrollWidth: root.scrollWidth, clientWidth: vw, offenders: offenders.slice(0, 8) };
}

// auditContained finds the visible elements in scope whose right edge passes
// the right edge of box, an ancestor of scope. Unlike auditOverflow it catches
// content that sticks out of its card while the page stays within the viewport.
function auditContained(opts: { box: string; scope: string }): ContainResult {
  const box = document.querySelector(opts.box);
  const scope = document.querySelector(opts.scope);
  if (!box || !scope) return { boxRight: 0, checked: 0, offenders: [] };
  const b = box.getBoundingClientRect();
  const describe = (el: Element): string => {
    const parts: string[] = [];
    let cur: Element | null = el;
    while (cur && cur !== box && parts.length < 3) {
      let s = cur.tagName.toLowerCase();
      const cls = [...cur.classList].slice(0, 2);
      if (cls.length) s += "." + cls.join(".");
      parts.unshift(s);
      cur = cur.parentElement;
    }
    return parts.join(" > ");
  };
  let checked = 0;
  const offenders: ContainResult["offenders"] = [];
  // The scope itself is measured too: its parent is the box, so a scope that
  // passes the card is reported rather than hiding its children.
  for (const el of [scope, ...scope.querySelectorAll("*")]) {
    // Skip what is not painted, such as a switch's visually hidden input.
    if (!el.checkVisibility({ opacityProperty: true, visibilityProperty: true })) continue;
    const r = el.getBoundingClientRect();
    if (r.width === 0) continue;
    // Only the scope's content counts as measured, so an empty scope reads as
    // nothing measured.
    if (el !== scope) checked++;
    if (r.right <= b.right + 1) continue;
    // Report the element that sticks out of its parent (a button, not also its
    // label span).
    const parent = el.parentElement;
    if (parent && parent !== box && parent.getBoundingClientRect().right > b.right + 1) continue;
    offenders.push({ selector: describe(el), right: Math.round(r.right) });
  }
  offenders.sort((x, y) => y.right - x.right);
  return { boxRight: Math.round(b.right), checked, offenders: offenders.slice(0, 8) };
}

function sampleStability(opts: { minMs: number; maxMs: number }): Promise<StabilityResult> {
  const rows = [...document.querySelectorAll<HTMLElement>("#view-dashboard .meter-track-wrapper")];
  const cards = [...new Set(rows.map((r) => r.closest("article")).filter((a): a is HTMLElement => a !== null))];
  const label = (el: HTMLElement, i: number): string => {
    const card = el.closest("article");
    const name = card?.querySelector("h3, .device-name, [class*='title']")?.textContent?.trim() ?? `card`;
    return el.tagName === "ARTICLE" ? `card "${name}"` : `card "${name}" meter row ${i + 1}`;
  };
  // Each row's heights (with the readout first seen at each) and readouts,
  // and each card's heights, kept beside the element they sample.
  const rowSeen = rows.map((el) => ({ el, heights: new Map<number, string>(), readouts: new Set<string>() }));
  const cardSeen = cards.map((el) => ({ el, heights: new Set<number>() }));
  return new Promise((done) => {
    const t0 = performance.now();
    const tick = (): void => {
      for (const r of rowSeen) {
        const h = Math.round(r.el.getBoundingClientRect().height * 10) / 10;
        const ro = r.el.querySelector(".db-readout")?.textContent ?? "";
        if (!r.heights.has(h)) r.heights.set(h, ro);
        if (ro) r.readouts.add(ro);
      }
      for (const c of cardSeen) c.heights.add(Math.round(c.el.getBoundingClientRect().height * 10) / 10);
      const elapsed = performance.now() - t0;
      const covered = rowSeen.every(({ readouts }) => readouts.has("-inf") && [...readouts].some((t) => /^-\d\d\.\d dBFS$/.test(t)));
      if (elapsed < opts.minMs || (!covered && elapsed < opts.maxMs)) setTimeout(tick, 40);
      else {
        const perCard = new Map<HTMLElement, number>();
        done({
          rows: rowSeen.map((r) => {
            const card = r.el.closest("article") as HTMLElement;
            const n = perCard.get(card) ?? 0;
            perCard.set(card, n + 1);
            return { selector: label(r.el, n), heights: [...r.heights], readouts: [...r.readouts] };
          }),
          cards: cardSeen.map((c) => ({ selector: label(c.el, 0), heights: [...c.heights] })),
        });
      }
    };
    tick();
  });
}

// ---------------------------------------------------------------------------
// Driver

interface Flags {
  dist: string;
  onlyView: ViewName | null;
  onlyTheme: string | null;
  onlyWidth: number | null;
  onlyFont: number | null;
  headed: boolean;
  keepOpen: boolean;
}

// oneOf returns v when it is one of the allowed values and throws otherwise, so
// a mistyped filter fails the run instead of sweeping nothing and passing.
function oneOf(flag: string, v: string, allowed: readonly string[]): string {
  if (!allowed.includes(v)) throw new Error(`${flag} must be one of ${allowed.join(", ")}`);
  return v;
}

function parseFlags(argv: string[]): Flags {
  const f: Flags = { dist: "", onlyView: null, onlyTheme: null, onlyWidth: null, onlyFont: null, headed: false, keepOpen: false };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === undefined) break;
    const val = (): string => {
      const v = argv[++i];
      if (v === undefined) throw new Error(`${a} needs a value`);
      return v;
    };
    if (a === "--only-view") {
      const v = val();
      if (!(VIEWS as readonly string[]).includes(v)) throw new Error(`--only-view must be one of ${VIEWS.join(", ")}`);
      f.onlyView = v as ViewName;
    } else if (a === "--only-theme") f.onlyTheme = oneOf(a, val(), THEMES);
    else if (a === "--only-width") f.onlyWidth = Number(oneOf(a, val(), WIDTHS.map(String)));
    else if (a === "--only-font") f.onlyFont = Number(oneOf(a, val(), FONT_SIZES.map(String)));
    else if (a === "--headed") f.headed = true;
    else if (a === "--keep-open") f.keepOpen = f.headed = true;
    else if (a.startsWith("--")) throw new Error(`unknown flag ${a}`);
    else f.dist = a;
  }
  if (!f.dist) throw new Error("usage: node web/e2e/sweep.ts <dist dir> [--only-view v] [--only-theme t] [--only-width px] [--only-font px] [--headed] [--keep-open]");
  return f;
}

// loadPlaywright finds the package `npx -p playwright@<version>` installed: npx
// prepends its node_modules/.bin to PATH, and the package sits beside it.
async function loadPlaywright(): Promise<Playwright> {
  for (const dir of (process.env.PATH ?? "").split(delimiter)) {
    if (!dir.endsWith(join("node_modules", ".bin"))) continue;
    const entry = join(dirname(dir), "playwright", "index.mjs");
    if (existsSync(entry)) return (await import(pathToFileURL(entry).href)) as Playwright;
  }
  throw new Error(`playwright not found on PATH; run under: npx -p playwright@${PLAYWRIGHT_VERSION} node web/e2e/sweep.ts <dist dir>`);
}

// setDefaultFontSize changes the browser's default font size the way the
// settings page does (Chromium's font-size preference, over CDP), so it moves
// `medium`, rem and em exactly as an operator's setting would. If CDP refuses,
// it falls back to a root font-size rule, which cannot reproduce a stylesheet
// that sets its own px root size.
async function setDefaultFontSize(context: BrowserContext, page: Page, px: number): Promise<string> {
  if (px === 16) return "default";
  try {
    const cdp = await context.newCDPSession(page);
    await cdp.send("Page.setFontSizes", { fontSizes: { standard: px, fixed: Math.round((px * 13) / 16) } });
    return "cdp";
  } catch {
    await page.addInitScript((size: number) => {
      // Init scripts run before the document has a root element.
      document.addEventListener("DOMContentLoaded", () => {
        const style = document.createElement("style");
        style.textContent = `html{font-size:${size}px}`;
        document.head.appendChild(style);
      });
    }, px);
    return "root style";
  }
}

async function run(): Promise<number> {
  const flags = parseFlags(process.argv.slice(2));
  const dist = resolve(flags.dist);
  if (!existsSync(join(dist, "index.html")) || !existsSync(join(dist, "app.js"))) {
    throw new Error(`${dist} is not a built UI (index.html and app.js expected)`);
  }
  const pw = await loadPlaywright();
  // Port 0 lets the OS pick a free port, so a sweep never collides with a
  // mock server someone left running on the default port.
  const server = await startMockServer(dist, 0);
  let browser: Browser | null = null;
  try {
    browser = await pw.chromium.launch({ headless: !flags.headed });
    return await sweep(flags, browser, server);
  } finally {
    // A failure part way (a control that never appeared) must not leave the
    // browser and the mock's timers keeping the process alive, and a browser
    // that fails to close must not keep the mock open either.
    try {
      await browser?.close();
    } finally {
      await server.close();
    }
  }
}

// RetryCase is a view whose load can fail with a Retry button: which paths to
// fail, the alert and its Retry, how the load recovers, what shows once it has,
// and the view section that should then hold focus.
interface RetryCase {
  view: ViewName;
  fail: string[];
  alert: string;
  retry: string;
  // "poll": the failure clears and a background poll recovers the load. "click":
  // the operator presses Retry from the keyboard.
  recovery: "poll" | "click";
  settled: string;
  section: string;
  // What the polite status region says once recovered, when the view says it.
  announcement?: { region: string; text: string };
}

const RETRY_CASES: RetryCase[] = [
  {
    view: "dashboard",
    fail: ["/api/v1/devices"],
    alert: "#rack-empty[role='alert']",
    retry: "#rack-empty[role='alert'] button",
    recovery: "poll",
    settled: "#channel-rack .rack-card",
    section: "view-dashboard",
    announcement: { region: "#dashboard-announce", text: "Devices loaded." },
  },
  {
    view: "system",
    fail: ["/api/v1/system"],
    alert: "#sys-tiles [role='alert']",
    retry: "#sys-tiles [role='alert'] button",
    recovery: "poll",
    settled: "#sys-tiles .system-tile",
    section: "view-system",
  },
  {
    view: "about",
    fail: ["/licenses.json"],
    alert: "#view-about [role='alert']",
    retry: "#view-about [role='alert'] button",
    recovery: "click",
    settled: "#view-about .license-list",
    section: "view-about",
  },
];

// RECOVERY_MS bounds every wait for a state to come or go. It covers one 3 s
// poll plus a render on a loaded machine; a wait ends as soon as its state
// holds, so only a failure takes this long.
const RECOVERY_MS = 8000;

// checkRetryFocus fails each RetryCase's paths, loads the view, puts focus on
// its Retry button, lets the load recover, and checks that focus landed on the
// view section instead of dropping to the page, that the alert role went with
// the error, and that the view announced the recovery where it does. These are
// the paths clearLoadError serves; the unit tests are DOM-free and cannot reach
// them.
async function checkRetryFocus(page: Page, server: MockServer, views: readonly ViewName[], findings: Finding[]): Promise<void> {
  for (const c of RETRY_CASES) {
    if (!views.includes(c.view)) continue;
    const where = `${c.view} load error`;
    const fail = (key: string, detail: string): void => {
      findings.push({ kind: "focus", where, key: `${where}: ${key}`, detail: `${where}: ${detail}` });
    };
    server.failPaths(c.fail);
    try {
      await page.evaluate((v: string) => {
        location.hash = `#/${v}`;
      }, c.view);
      await page.reload();
      try {
        await page.waitForSelector(c.retry, { state: "visible", timeout: RECOVERY_MS });
      } catch {
        fail("no Retry", `${c.retry} never appeared with ${c.fail.join(", ")} failing`);
        continue;
      }
      await page.focus(c.retry);
      const held = await page.evaluate((sel: string) => document.activeElement?.matches(sel) === true, c.retry);
      if (!held) {
        fail("Retry not focusable", "focus did not reach the Retry button");
        continue;
      }
      server.failPaths([]);
      if (c.recovery === "click") await page.keyboard.press("Enter");
      try {
        await page.waitForSelector(c.settled, { state: "attached", timeout: RECOVERY_MS });
      } catch {
        fail("did not recover", `${c.settled} never appeared once ${c.fail.join(", ")} answered`);
        continue;
      }
      const at = await page.evaluate(
        (alert: string) => ({
          active: document.activeElement?.id || document.activeElement?.tagName || "none",
          alerts: document.querySelectorAll(alert).length,
        }),
        c.alert,
      );
      if (at.active !== c.section) fail("focus dropped", `focus is on ${at.active} after recovery, want #${c.section}`);
      if (at.alerts !== 0) fail("alert role left", `${at.alerts} element(s) still match ${c.alert} after recovery`);
      if (c.announcement) {
        try {
          await page.waitForFunction((a: { region: string; text: string }) => document.querySelector(a.region)?.textContent === a.text, c.announcement, { timeout: RECOVERY_MS });
        } catch {
          fail("not announced", `${c.announcement.region} never said "${c.announcement.text}"`);
        }
      }
    } finally {
      server.failPaths([]);
    }
  }
}

// CONFIRM selects the confirm dialog, the one modal-dialog without an id.
const CONFIRM = "dialog.modal-dialog:not([id])";

// checkModals drives the native <dialog> modals through the paths a fake cannot
// show: the browser's own top layer, Escape, outside clicks and focus return.
// The confirm opens from the System view's Restart button; the access-token
// prompt opens when the mock answers 401; the update modal opens when the mock
// reports the install of an update started here; the restart modal follows a
// confirmed restart. It ends by reloading the page, before the restart modal's
// own reload (about 6 s after it opens) can interfere.
async function checkModals(page: Page, server: MockServer, findings: Finding[]): Promise<void> {
  const where = "modal dialogs";
  const fail = (key: string, detail: string): void => {
    findings.push({ kind: "focus", where, key: `${where}: ${key}`, detail: `${where}: ${detail}` });
  };
  const RESTART = "#btn-sys-restart";
  // What holds focus, as a selector-like name.
  const active = (): Promise<string> => page.evaluate(() => document.activeElement?.id || document.activeElement?.tagName || "none");
  // openConfirm presses button from the keyboard and waits for its confirm.
  const openConfirm = async (button: string): Promise<void> => {
    await page.focus(button);
    await page.keyboard.press("Enter");
    await page.waitForSelector(`${CONFIRM}:modal`, { state: "visible", timeout: RECOVERY_MS });
  };
  // gone waits for the confirm dialog to leave the page; it removes itself
  // after its close event.
  const gone = (): Promise<unknown> => page.waitForFunction((sel: string) => document.querySelector(sel) === null, CONFIRM, { timeout: RECOVERY_MS });
  // closed waits for one of the static dialogs to close.
  const closed = (id: string): Promise<unknown> => page.waitForFunction((d: string) => document.getElementById(d)?.hasAttribute("open") === false, id, { timeout: RECOVERY_MS });
  const matches = (sel: string): Promise<boolean> => page.evaluate((s: string) => document.querySelector(s) !== null, sel);

  try {
    await page.evaluate(() => {
      location.hash = "#/system";
    });
    await page.waitForSelector(RESTART, { state: "visible", timeout: RECOVERY_MS });

    // 1. The confirm: Cancel has focus, Escape closes it and returns focus.
    await openConfirm(RESTART);
    const cancelFocused = await page.evaluate((sel: string) => document.activeElement?.matches(`${sel} button[value=cancel]`) === true, CONFIRM);
    if (!cancelFocused) fail("confirm focus", `focus is on ${await active()} in the open confirm, want its Cancel button`);
    await page.keyboard.press("Escape");
    await gone();
    if ((await active()) !== RESTART.slice(1)) fail("confirm Escape focus", `focus is on ${await active()} after Escape, want ${RESTART}`);
    if (await matches("#restart-modal[open]")) fail("restart modal opened", "Escape on the confirm opened the restart modal");

    // 2. A click outside the dialog closes it too.
    await openConfirm(RESTART);
    await page.mouse.click(2, 2);
    await gone();
    if ((await active()) !== RESTART.slice(1)) fail("confirm outside click focus", `focus is on ${await active()} after a click outside, want ${RESTART}`);

    // 3. The access-token prompt cancels an open confirm, cannot be dismissed,
    // and a token closes it.
    await openConfirm(RESTART);
    server.requireAuth(true);
    try {
      await page.waitForSelector("#login-modal:modal", { state: "visible", timeout: RECOVERY_MS });
      try {
        await gone();
      } catch {
        fail("confirm kept", "the confirm dialog stayed open under the access-token prompt");
      }
      if ((await active()) !== "login-token") fail("login focus", `focus is on ${await active()} in the open prompt, want #login-token`);
      await page.keyboard.press("Escape");
      await page.waitForTimeout(100);
      await page.keyboard.press("Escape");
      await page.waitForTimeout(300);
      if (!(await matches("#login-modal:modal"))) fail("login dismissed", "Escape closed the access-token prompt");
      server.requireAuth(false);
      await page.keyboard.type("sweep-token");
      await page.keyboard.press("Enter");
      await closed("login-modal");
      if ((await active()) !== "main-content") fail("login close focus", `focus is on ${await active()} after the prompt closed, want #main-content`);
    } catch {
      fail("login prompt", "the access-token prompt did not open, hold or close as expected");
    } finally {
      server.requireAuth(false);
    }

    // 4. The update modal closes an open confirm, goes when the update ends
    // without a restart, and shows again for a second update. The confirm under
    // it is not the Restart one, which holds the modal for itself. A step 3 that
    // failed can leave a modal open and the page inert, so start from a fresh
    // page then.
    if (await matches("dialog:modal")) await page.reload();
    const startUpdate = async (phase: UpdatePhase): Promise<void> => {
      await openConfirm("#btn-update-apply");
      // Set before the request goes out: a poll that still read "idle" after it
      // would end the update.
      server.setUpdatePhase(phase);
      await page.click(`${CONFIRM} button[value=confirm]`);
      await gone();
    };
    let missed = "open over a confirm";
    try {
      // The certificate card is inert until its first read.
      await page.waitForSelector(VIEW_READY.system, { state: "attached", timeout: RECOVERY_MS });
      await startUpdate("downloading");
      await openConfirm("#btn-cert-regenerate");
      server.setUpdatePhase("installing");
      await page.waitForSelector("#restart-modal:modal", { state: "visible", timeout: RECOVERY_MS });
      missed = "close the confirm it opened over";
      await gone();
      missed = "close when the update failed";
      server.setUpdatePhase("failed");
      await closed("restart-modal");
      missed = "open again for a second update";
      await startUpdate("installing");
      await page.waitForSelector("#restart-modal:modal", { state: "visible", timeout: RECOVERY_MS });
    } catch (err) {
      fail(`update modal did not ${missed}`, `the update modal did not ${missed}: ${err instanceof Error ? err.message : String(err)}`);
    } finally {
      server.setUpdatePhase("idle");
    }

    // 5. The restart modal cannot be dismissed and holds focus. Step 4 leaves
    // the update modal open, so start from a fresh page.
    await page.reload();
    await page.waitForSelector(RESTART, { state: "visible", timeout: RECOVERY_MS });
    await openConfirm(RESTART);
    await page.click(`${CONFIRM} .btn-danger`);
    try {
      await page.waitForSelector("#restart-modal:modal", { state: "visible", timeout: RECOVERY_MS });
      const inside = await page.evaluate(() => document.getElementById("restart-modal")?.contains(document.activeElement) === true);
      if (!inside) fail("restart focus", `focus is on ${await active()} in the open restart modal, want it inside the modal`);
      await page.keyboard.press("Escape");
      await page.waitForTimeout(100);
      await page.keyboard.press("Escape");
      await page.waitForTimeout(300);
      if (!(await matches("#restart-modal:modal"))) fail("restart dismissed", "Escape closed the restart modal");
    } catch {
      fail("restart modal", "#restart-modal never opened after the restart was confirmed");
    }
  } catch (err) {
    fail("setup", `a step of the modal checks did not finish: ${err instanceof Error ? err.message : String(err)}`);
  } finally {
    // A step that timed out can leave a modal open, which makes the rest of the
    // page inert, so the page is always reloaded with authentication off.
    server.requireAuth(false);
    try {
      await page.reload();
      await page.waitForSelector(RESTART, { state: "attached", timeout: RECOVERY_MS });
    } catch (err) {
      fail("reload", `the page did not reload after the modal checks: ${err instanceof Error ? err.message : String(err)}`);
    }
  }
}

// AVAILABLE_EDIT is what checkAvailablePatch changes the available device to:
// a new name (the card title and the Enable button's name) and a lower top
// rate (the capabilities text), both text on rows the card already has.
const AVAILABLE_EDIT = { friendlyName: "Renamed by the sweep", maxRate: 96000, caps: "up to 96 kHz" };

// checkAvailablePatch changes the available device between polls and checks
// that its card took the change in place: the id row, selected the way an
// operator copying it would, is the same node with its selection intact
// (a node identity check only: a rename leaves the id text unchanged), and the
// title, capabilities and Enable button's name show the new values.
async function checkAvailablePatch(page: Page, server: MockServer, findings: Finding[]): Promise<void> {
  const where = "available device patch";
  const fail = (key: string, detail: string): void => {
    findings.push({ kind: "focus", where, key: `${where}: ${key}`, detail: `${where}: ${detail}` });
  };
  try {
    await page.evaluate(() => {
      location.hash = "#/dashboard";
    });
    await page.waitForSelector("#available-section:not([hidden]) .available-id", { state: "visible", timeout: RECOVERY_MS });
    const selected = await page.evaluate(() => {
      const el = document.querySelector<HTMLElement>(".available-id");
      const sel = window.getSelection();
      if (!el || !sel) return "";
      el.dataset.sweepMark = "1";
      const range = document.createRange();
      range.selectNodeContents(el);
      sel.removeAllRanges();
      sel.addRange(range);
      return sel.toString();
    });
    if (!selected) {
      fail("nothing selected", "the device id row could not be selected");
      return;
    }
    server.editAvailable(AVAILABLE_EDIT);
    try {
      await page.waitForFunction(
        (want: { name: string; caps: string }) =>
          document.querySelector(".available-card .device-title")?.textContent === want.name &&
          [...document.querySelectorAll(".available-card .available-caps")].some((e) => e.textContent?.includes(want.caps) === true),
        { name: AVAILABLE_EDIT.friendlyName, caps: AVAILABLE_EDIT.caps },
        { timeout: RECOVERY_MS },
      );
    } catch {
      fail("card not updated", `the card never showed "${AVAILABLE_EDIT.friendlyName}" and "${AVAILABLE_EDIT.caps}" after the device changed`);
      return;
    }
    const at = await page.evaluate(() => {
      const el = document.querySelector<HTMLElement>(".available-id[data-sweep-mark]");
      return {
        kept: el?.isConnected === true,
        selection: window.getSelection()?.toString() ?? "",
        expected: el?.textContent ?? "",
        label: document.querySelector(".available-enable")?.getAttribute("aria-label") ?? "",
      };
    });
    if (!at.kept) fail("card rebuilt", "the device id row is not the node that was selected: the card was rebuilt, not patched");
    else if (at.selection !== at.expected) fail("selection lost", `the selection is "${at.selection}" after the patch, want "${at.expected}"`);
    if (!at.label.includes(AVAILABLE_EDIT.friendlyName)) fail("Enable name stale", `the Enable button is named "${at.label}", want it to carry "${AVAILABLE_EDIT.friendlyName}"`);
  } catch {
    fail("no Available Devices card", "the Available Devices card never showed");
  } finally {
    server.editAvailable();
  }
}

// pollNow makes the UI read the API at once, as it does when a hidden page
// shows again (AppStore.setPageHidden), so a check need not wait out the 3 s
// poll. A reload undoes the override.
async function pollNow(page: Page): Promise<void> {
  await page.evaluate(() => {
    for (const hidden of [true, false]) {
      Object.defineProperty(document, "hidden", { configurable: true, value: hidden });
      document.dispatchEvent(new Event("visibilitychange"));
    }
  });
}

// The device the settings checks share: Opus, one of two channels, stream off.
const HEDGE = "usb:0c76:161f";

// deviceCard, settingsField and openSettings reach the Dashboard card of the
// device whose id starts with device, a field of its settings form by the end of
// its id, and the form itself.
const deviceCard = (device: string): string => `#channel-rack .rack-card:has([title*="${device}"])`;
const settingsField = (device: string, name: string): string => `${deviceCard(device)} [id$="-${name}"]`;
async function openSettings(page: Page, device: string): Promise<void> {
  const toggle = `${deviceCard(device)} .card-settings-toggle`;
  await page.waitForSelector(toggle, { state: "visible", timeout: RECOVERY_MS });
  await page.click(toggle);
  await page.waitForSelector(settingsField(device, "rate"), { state: "visible", timeout: RECOVERY_MS });
}

// checkMovedCardFocus focuses the codec mode select in a device card's settings
// form and checks that it still has the focus after the card moved (the device
// order changed) and after it was rebuilt around the form (its device was
// unplugged, and plugged in again), with Element.moveBefore and without it, as
// in Safari. After a rebuild the select must also be in the window, from
// wherever in the window it was. It uses the last card, because the others move
// around the first one and all change height above it. A focused control of the
// card itself is rebuilt with it: Settings takes the focus again, and Copy URL,
// which goes when the device is unplugged, hands it to Settings and says so. The
// check ends by reloading the page, which brings moveBefore back.
async function checkMovedCardFocus(page: Page, server: MockServer, findings: Finding[]): Promise<void> {
  const where = "focus in a moved card";
  const fail = (key: string, detail: string): void => {
    findings.push({ kind: "focus", where, key: `${where}: ${key}`, detail: `${where}: ${detail}` });
  };
  const first = "#channel-rack .rack-card:first-of-type";
  const last = "#channel-rack .rack-card:last-of-type";
  const meters = ".meter-track-wrapper";
  const mode = "#channel-rack .device-settings [id$='-mode']";
  const change = async (edit: DevicesEdit | undefined, done: string): Promise<void> => {
    server.editDevices(edit);
    await pollNow(page);
    await page.waitForSelector(done, { state: "attached", timeout: RECOVERY_MS });
  };
  try {
    await page.evaluate(() => {
      location.hash = "#/dashboard";
    });
    await page.waitForSelector(`${last} ${meters}`, { state: "visible", timeout: RECOVERY_MS });
    await page.click(`${last} .card-settings-toggle`);
    for (const how of ["with moveBefore", "without moveBefore"]) {
      if (how === "without moveBefore") await page.evaluate(() => delete (Element.prototype as Partial<Element>).moveBefore);
      for (const at of ["start", "center", "end"] as const) {
        for (const [what, edit, done] of [
          ["moved", { reverse: true }, `${first} .device-settings`],
          ["moved back", undefined, `${last} .device-settings`],
          ["unplugged", { unplugged: true }, `${last}:not(:has(${meters})) .device-settings`],
          ["plugged in again", undefined, `${last}:has(${meters}) .device-settings`],
        ] as const) {
          await page.evaluate((o: { sel: string; at: ScrollLogicalPosition }) => {
            const el = document.querySelector<HTMLElement>(o.sel);
            el?.focus({ preventScroll: true });
            el?.scrollIntoView({ block: o.at });
          }, { sel: mode, at });
          await change(edit, done);
          const after = await page.evaluate(async (sel: string) => {
            // Scroll anchoring adjusts the page while it draws the next frame.
            for (let i = 0; i < 2; i++) await new Promise(requestAnimationFrame);
            const el = document.querySelector(sel);
            const box = el?.getBoundingClientRect();
            return { focused: el !== null && el === document.activeElement, top: box?.top ?? NaN, bottom: box?.bottom ?? NaN, height: innerHeight };
          }, mode);
          const when = `${what} ${how}, from the ${at} of the window`;
          if (!after.focused) fail(when, `the codec mode select lost the focus in a card ${when}`);
          else if (!what.startsWith("moved") && !(after.top >= -1 && after.bottom <= after.height + 1)) {
            fail(when, `the focused codec mode select is at ${Math.round(after.top)} to ${Math.round(after.bottom)}px of a ${after.height}px window in a card ${when}`);
          }
        }
      }
    }
    for (const [control, said] of [
      [".card-settings-toggle", ""],
      [".copy-btn", "Replay: the Copy URL button went away because the device stopped streaming. Focus moved to its device settings."],
    ] as const) {
      await page.evaluate(() => document.getElementById("dashboard-announce")?.replaceChildren());
      await page.focus(`${last} ${control}`);
      await change({ unplugged: true }, `${last}:not(:has(${meters}))`);
      const after = await page.evaluate(async (sel: string) => {
        // announce writes its text on the next frame.
        for (let i = 0; i < 2; i++) await new Promise(requestAnimationFrame);
        return { focused: document.activeElement === document.querySelector(sel), said: document.getElementById("dashboard-announce")?.textContent ?? "" };
      }, `${last} .card-settings-toggle`);
      if (!after.focused) fail(`${control} rebuilt`, `focus on ${control} did not end on Settings when the card was rebuilt`);
      if (after.said !== said) fail(`${control} announced`, `with focus on ${control} the rebuild said "${after.said}", want "${said}"`);
      await change(undefined, `${last}:has(${meters})`);
    }
  } catch (err) {
    fail("setup", `a step did not finish: ${err instanceof Error ? err.message : String(err)}`);
  } finally {
    server.editDevices();
    await page.reload();
  }
}

// checkSettingsSelects drives the settings form's native selects: their labels
// and descriptions (on the first card, whose two streams add the streams note),
// that a pick in each marks a fresh form dirty (each on another card, so nothing
// reloads), and, on a card whose bitrate follows the default, an invalid rate,
// the codec mode's effect on the other fields, and the default bitrate until one
// is picked by hand. Last, on a PCM device with four channels, that a switch to
// Opus and back keeps the PCM rate and channels, and what was changed meanwhile.
async function checkSettingsSelects(page: Page, server: MockServer, findings: Finding[]): Promise<void> {
  const where = "settings selects";
  const fail = (key: string, detail: string): void => {
    findings.push({ kind: "render", where, key: `${where}: ${key}`, detail: `${where}: ${detail}` });
  };
  // The card whose form is under test, set by open.
  let card = "";
  const id = (name: string): string => `${card} [id$="-${name}"]`;
  const open = async (device: string): Promise<void> => {
    card = deviceCard(device);
    await openSettings(page, device);
  };
  const pick = async (name: string, value: string): Promise<void> => {
    await page.selectOption(id(name), value);
  };
  // state reads the fields a select can change, as one comparable string.
  const state = (): Promise<string> =>
    page.evaluate((c: string) => {
      const select = (name: string): HTMLSelectElement | null => document.querySelector(`${c} [id$="-${name}"]`);
      const rate = select("rate");
      const bitrate = select("bitrate");
      const badge = document.querySelector<HTMLElement>(`${c} .staged-badge`);
      const group = document.querySelector(`${c} .channel-select`);
      const channels = [...group?.querySelectorAll<HTMLInputElement>("input:checked") ?? []].map((b) => b.value).join("+");
      return [
        select("mode")?.value,
        `rate ${rate?.value}${rate?.getAttribute("aria-invalid") === "true" ? " invalid" : ""}`,
        `channels ${channels}${group?.getAttribute("aria-label")?.includes("Opus") ? " (Opus)" : ""}`,
        bitrate?.checkVisibility() ? `bitrate ${bitrate.value}` : "no bitrate",
        badge?.hidden === false ? "dirty" : "clean",
      ].join(", ");
    }, card);
  const expect = async (after: string, want: string): Promise<void> => {
    const got = await state();
    if (got !== want) fail(after, `after ${after} the form shows "${got}", want "${want}"`);
  };
  try {
    await page.evaluate(() => {
      location.hash = "#/dashboard";
    });
    await open("usb:0d8c:0014");
    const wiring = await page.evaluate((c: string) => [...document.querySelectorAll<HTMLSelectElement>(`${c} select`)].map((s) => {
      const described = (s.getAttribute("aria-describedby") ?? "").split(" ").map((d) => (document.getElementById(d) ? d.replace(/^set-\d+-/, "") : `missing ${d}`));
      return `${s.labels[0]?.textContent ?? "no label"}: ${described.join(" ")}`;
    }).join("; "), card);
    const want = "Sample Rate (Hz): rate-err rate-hint; Stream Codec Mode: mode-hint streams-note; Opus Bitrate: bitrate-hint streams-note";
    if (wiring !== want) fail("labels", `the selects are labelled and described as "${wiring}", want "${want}"`);

    await expect("opening", "opus, rate 48000, channels 1 (Opus), bitrate 96000, clean");
    await pick("bitrate", "64000");
    await expect("a bitrate pick", "opus, rate 48000, channels 1 (Opus), bitrate 64000, dirty");
    await open("file:");
    await expect("opening the file source", "opus, rate 48000, channels 1 (Opus), bitrate 128000, clean");
    await pick("mode", "pcm");
    await expect("a mode pick", "pcm, rate 48000, channels 1, no bitrate, dirty");
    // Hedge: Opus, one of two channels, the default bitrate.
    await open(HEDGE);
    await expect("opening Hedge", "opus, rate 48000, channels 1 (Opus), bitrate 128000, clean");
    await pick("rate", "88200");
    await expect("an 88.2 kHz pick in Opus", "opus, rate 88200 invalid, channels 1 (Opus), bitrate 128000, dirty");
    await page.click(`${card} .settings-actions .btn-primary`);
    const rejected = await page.evaluate((s: { rate: string; name: string }) => {
      const rate = document.querySelector(s.rate);
      const name = document.querySelector(s.name);
      return {
        focused: rate !== null && document.activeElement === rate,
        marked: rate !== null && name !== null && getComputedStyle(rate).backgroundColor !== getComputedStyle(name).backgroundColor,
      };
    }, { rate: id("rate"), name: id("name") });
    if (!rejected.focused) fail("rejected save focus", "Save with an invalid rate did not move focus to the rate select");
    if (!rejected.marked) fail("invalid rate look", "an invalid rate select looks like a valid text field");
    await pick("mode", "pcm");
    await expect("a switch to PCM", "pcm, rate 88200, channels 1, no bitrate, dirty");
    await pick("mode", "opus");
    await expect("a switch back to Opus", "opus, rate 48000, channels 1 (Opus), bitrate 128000, dirty");
    await page.click(`${card} .channel-checkbox:nth-child(2)`);
    await expect("adding a channel", "opus, rate 48000, channels 1+2 (Opus), bitrate 256000, dirty");
    await pick("bitrate", "192000");
    await page.click(`${card} .channel-checkbox:nth-child(2)`);
    await expect("picking a bitrate and removing the channel", "opus, rate 48000, channels 1 (Opus), bitrate 192000, dirty");

    // Feeder: PCM at 96 kHz, given four channels.
    server.editDevices({ supportedChannels: [1, 2, 3, 4] });
    await page.reload();
    await open("hw:5,0");
    await expect("opening Feeder", "pcm, rate 96000, channels 1, no bitrate, clean");
    for (const ch of [2, 3, 4]) await page.click(`${card} .channel-checkbox:nth-child(${ch})`);
    await expect("adding three channels", "pcm, rate 96000, channels 1+2+3+4, no bitrate, dirty");
    await pick("mode", "opus");
    await expect("a switch from PCM to Opus", "opus, rate 48000, channels 1+2 (Opus), bitrate 256000, dirty");
    await pick("mode", "pcm");
    await expect("a switch back to PCM", "pcm, rate 96000, channels 1+2+3+4, no bitrate, dirty");
    await pick("mode", "opus");
    await pick("rate", "88200");
    await pick("mode", "pcm");
    await expect("a rate change in Opus and a switch back", "pcm, rate 88200, channels 1+2+3+4, no bitrate, dirty");
    await pick("mode", "opus");
    await page.click(`${card} .channel-checkbox:nth-child(1)`);
    await pick("mode", "pcm");
    await expect("a channel change in Opus and a switch back", "pcm, rate 88200, channels 2, no bitrate, dirty");
  } catch (err) {
    fail("setup", `a step did not finish: ${err instanceof Error ? err.message : String(err)}`);
  } finally {
    server.editDevices();
    await page.reload();
  }
}

// checkSettingsSave edits device settings and checks the entry each save sends,
// that a rate the appliance refuses is marked on its field, and that a device
// saved as Opus opens on PCM, and says so, on hardware without 48 kHz.
async function checkSettingsSave(page: Page, server: MockServer, findings: Finding[]): Promise<void> {
  const where = "settings save";
  const fail = (key: string, detail: string): void => {
    findings.push({ kind: "render", where, key: `${where}: ${key}`, detail: `${where}: ${detail}` });
  };
  const save = (device: string): Promise<void> => page.click(`${deviceCard(device)} .settings-actions .btn-primary`);
  // saved saves the form, waits until it closed, and returns what was sent.
  const saved = async (device: string): Promise<string> => {
    await save(device);
    await page.waitForFunction((sel: string) => document.querySelector(sel) === null, `${deviceCard(device)} .device-settings`, { timeout: RECOVERY_MS });
    const d = server.patchedDevices().find((x) => x.device.startsWith(device));
    return d ? `${d.name} ${d.path} ${d.mode} ${d.rate} ${d.channels.join("+")} bitrate ${d.opus?.bitrate ?? "none"} quiet ${d.quietAlert}` : "nothing";
  };
  const expect = (what: string, got: string, want: string): void => {
    if (got !== want) fail(what, `${what}: got "${got}", want "${want}"`);
  };
  const FEEDER = "hw:5,0";
  try {
    await page.evaluate(() => {
      location.hash = "#/dashboard";
    });
    await openSettings(page, HEDGE);
    await page.focus(settingsField(HEDGE, "name"));
    await page.keyboard.type("2");
    const dirty = await page.evaluate((sel: string) => document.querySelector<HTMLElement>(sel)?.hidden === false, `${deviceCard(HEDGE)} .staged-badge`);
    if (!dirty) fail("typing", "typing in Device Name did not mark the form unsaved");
    await page.focus(settingsField(HEDGE, "path"));
    await page.keyboard.type("2");
    await page.click(`${deviceCard(HEDGE)} .channel-checkbox:nth-child(2)`);
    expect("a save on the default bitrate", await saved(HEDGE), "Hedge2 /hedge2 opus 48000 1+2 bitrate 0 quiet true");
    await openSettings(page, HEDGE);
    await page.selectOption(settingsField(HEDGE, "bitrate"), "192000");
    expect("a save of a picked bitrate", await saved(HEDGE), "Hedge /hedge opus 48000 1 bitrate 192000 quiet true");
    await openSettings(page, HEDGE);
    await page.selectOption(settingsField(HEDGE, "mode"), "pcm");
    await page.selectOption(settingsField(HEDGE, "rate"), "96000");
    expect("a save as PCM", await saved(HEDGE), "Hedge /hedge pcm 96000 1 bitrate 128000 quiet true");

    // Feeder is the fifth device of the config.
    server.refuseConfig({ field: "devices[4].rate", reason: "not supported by the device" });
    await openSettings(page, FEEDER);
    await page.selectOption(settingsField(FEEDER, "rate"), "192000");
    await save(FEEDER);
    await page.waitForSelector(`${deviceCard(FEEDER)} .form-field.invalid`, { state: "visible", timeout: RECOVERY_MS });
    const refused = await page.evaluate((sel: string) => {
      const el = document.querySelector(sel);
      return `${el?.getAttribute("aria-invalid")}, ${el === document.activeElement ? "focused" : "not focused"}, ${el?.closest(".form-field")?.querySelector(".field-error")?.textContent}`;
    }, settingsField(FEEDER, "rate"));
    expect("a refused rate", refused, "true, focused, Not supported by the device.");
    server.refuseConfig();

    server.editDevices({ supportedRates: [32000, 96000] });
    await page.reload();
    await openSettings(page, HEDGE);
    const coerced = await page.evaluate((c: string) => {
      const select = (name: string): HTMLSelectElement | null => document.querySelector(`${c} [id$="-${name}"]`);
      const unsaved = document.querySelector<HTMLElement>(`${c} .staged-badge`)?.hidden === false;
      return `${select("mode")?.value} of ${select("mode")?.options.length}, rate ${select("rate")?.value}, ${unsaved ? "unsaved" : "clean"}`;
    }, deviceCard(HEDGE));
    expect("Opus without 48 kHz", coerced, "pcm of 1, rate 32000, unsaved");
    const told = await page.evaluate(() => [...document.querySelectorAll(".toast")].some((t) => t.textContent?.includes("Hedge does not support Opus") === true));
    if (!told) fail("downgrade notice", "no toast said that Hedge does not support Opus");
  } catch (err) {
    fail("setup", `a step did not finish: ${err instanceof Error ? err.message : String(err)}`);
  } finally {
    server.refuseConfig();
    server.editDevices();
    await page.reload();
  }
}

// TABLET_WIDTH is a viewport inside the band where the Stream Status table
// needs its source-id wrap rule: narrower, the table scrolls in its box with
// or without the rule; wider, it fits either way.
const TABLET_WIDTH = 768;

// checkStreamTableFits loads the System view at TABLET_WIDTH and checks that
// the Stream Status table, with the mock's long file: device id in it, fits
// its scroll box. The page overflow check cannot see this: a table that
// scrolls inside .table-scroll never widens the page (auditOverflow's clipped).
async function checkStreamTableFits(browser: Browser, serverUrl: string, findings: Finding[]): Promise<void> {
  const where = `stream status at ${TABLET_WIDTH}px`;
  const context = await browser.newContext({ viewport: { width: TABLET_WIDTH, height: 900 } });
  try {
    const page = await context.newPage();
    await page.goto(`${serverUrl}/#/system`);
    try {
      await page.waitForSelector(VIEW_READY.system, { state: "attached", timeout: RECOVERY_MS });
      await page.waitForFunction(
        (sel: string) => [...document.querySelectorAll(sel)].some((td) => td.textContent?.startsWith("file:") === true),
        "#sys-device-rows td.source-id",
        { timeout: RECOVERY_MS },
      );
    } catch {
      findings.push({ kind: "render", where, key: `${where}: no file: device row`, detail: "the Stream Status table never showed a file: device id" });
      return;
    }
    await page.evaluate(() => document.fonts.ready.then(() => undefined));
    const m = await page.evaluate(() => {
      const el = document.querySelector("#view-system .client-card .table-scroll");
      return el ? { scrollWidth: el.scrollWidth, clientWidth: el.clientWidth } : null;
    });
    // A hidden box measures 0 = 0 and would pass.
    if (!m || m.clientWidth === 0) {
      findings.push({ kind: "render", where, key: `${where}: no scroll box`, detail: "the Stream Status .table-scroll is missing or has no width" });
      return;
    }
    if (m.scrollWidth > m.clientWidth + 1) {
      findings.push({
        kind: "overflow",
        where,
        key: "Stream Status table wider than its scroll box",
        detail: `table scrollWidth ${m.scrollWidth}px > clientWidth ${m.clientWidth}px at ${TABLET_WIDTH}px`,
      });
    }
  } finally {
    await context.close();
  }
}

// paint is the opaque color that a computed color gives over the ones under it,
// topmost first; the last one must be opaque.
function paint(...colors: string[]): [number, number, number] {
  let under: [number, number, number] = [0, 0, 0];
  for (const color of colors.reverse()) {
    const [r = 0, g = 0, b = 0, alpha = 1] = (color.match(/[\d.]+/g) ?? []).map(Number);
    const mix = (top: number, below: number): number => top * alpha + below * (1 - alpha);
    under = [mix(r, under[0]), mix(g, under[1]), mix(b, under[2])];
  }
  return under;
}

// contrast is the WCAG contrast ratio of two painted colors.
function contrast(a: [number, number, number], b: [number, number, number]): number {
  const luminance = (rgb: [number, number, number]): number => {
    const [r, g, b] = rgb.map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4)) as [number, number, number];
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
  };
  const [x, y] = [luminance(a), luminance(b)];
  return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05);
}

// A control as checkForcedColors reads it: whether it is on, the color that
// shows it, and the mark or text in it (null without one) with what is painted
// behind that.
interface ForcedControl {
  on: boolean;
  box: string;
  mark: string | null;
  behind: string;
}

// checkForcedColors turns forced colors on (Windows High Contrast) and checks
// that a control that is on differs from one that is off, that the mark or text
// in it can be seen, that a switch still loading does not show its position, that
// PCM channels keep the browser's own checkbox, and that the System page's bars
// can be seen. It opens the settings of Hedge, which has its stream off, both of
// its other switches on, and one of two Opus channels selected.
async function checkForcedColors(browser: Browser, serverUrl: string, findings: Finding[]): Promise<void> {
  let where = "forced colors";
  const fail = (key: string, detail: string): void => {
    findings.push({ kind: "render", where, key: `${where}: ${key}`, detail: `${where}: ${detail}` });
  };
  // Reduced motion cuts the color transitions, so no read lands inside one.
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, forcedColors: "active", reducedMotion: "reduce" });
  try {
    const page = await context.newPage();
    await page.goto(`${serverUrl}/#/dashboard`);
    await openSettings(page, HEDGE);
    const system = await context.newPage();
    await system.goto(`${serverUrl}/#/system`);
    await system.waitForSelector(VIEW_READY.system, { state: "attached", timeout: RECOVERY_MS });
    for (const scheme of THEMES) {
      where = `forced colors, ${scheme}`;
      await page.emulateMedia({ colorScheme: scheme });
      await system.emulateMedia({ colorScheme: scheme });
      const seen = await page.evaluate((card: string) => {
        const color = (el: Element, pseudo?: string): string => getComputedStyle(el, pseudo).backgroundColor;
        const ground = color(document.body);
        const inputs = (group: string): HTMLInputElement[] => [...document.querySelectorAll<HTMLInputElement>(`${card} ${group} input`)];
        const track = (input: Element): Element => input.nextElementSibling as Element;
        // Reads a copy of the first match in a state the page may not be in now.
        const copy = <T>(selector: string, read: (el: HTMLElement) => T): T => {
          const el = document.querySelector(selector)?.cloneNode(true) as HTMLElement;
          document.querySelector("#channel-rack")?.append(el);
          const got = read(el);
          el.remove();
          return got;
        };
        const states = [true, false];
        const controls: Record<string, ForcedControl[]> = {
          switches: inputs(".switch-control").map((el) => {
            const box = color(track(el));
            return { on: el.checked, box, mark: color(track(el).firstElementChild as Element), behind: box };
          }),
          channels: inputs(".opus-select").map((el) => {
            const box = color(el);
            return { on: el.checked, box, mark: el.checked ? color(el, "::after") : null, behind: box };
          }),
          "channel borders": inputs(".channel-select").map((el) => ({ on: el.checked, box: getComputedStyle(el.parentElement as Element).borderTopColor, mark: null, behind: "" })),
          tabs: [...document.querySelectorAll(".nav-item")].map((el) => {
            const style = getComputedStyle(el);
            return { on: el.classList.contains("active"), box: style.borderTopColor, mark: style.color, behind: ground };
          }),
          "CLIP buttons": states.map((on) => copy(".clip-latch-btn", (el) => {
            el.classList.toggle("clipped", on);
            const style = getComputedStyle(el);
            // Text that is still forced is painted on a box of the page's color.
            const opaque = style.getPropertyValue("forced-color-adjust") === "none";
            return { on, box: style.backgroundColor, mark: style.color, behind: opaque ? style.backgroundColor : ground };
          })),
        };
        const loading = states.map((on) => copy(`${card} .switch-control`, (el) => {
          el.classList.add("is-loading");
          const input = el.querySelector("input") as HTMLInputElement;
          input.checked = on;
          const style = getComputedStyle(track(input));
          const thumb = getComputedStyle(track(input).firstElementChild as Element).visibility;
          return `${style.backgroundColor} ${style.borderTopColor}, thumb ${thumb}`;
        }));
        // PCM mode drops the class that replaces the browser's own checkbox.
        const pcm = copy(`${card} .opus-select`, (el) => {
          el.classList.remove("opus-select");
          return getComputedStyle(el.querySelector("input") as HTMLInputElement).appearance;
        });
        return { ground, controls, loading, pcm };
      }, deviceCard(HEDGE));
      const { ground } = seen;
      for (const [name, list] of Object.entries(seen.controls)) {
        const on = list.filter((c) => c.on);
        const off = list.filter((c) => !c.on);
        if (on.length === 0 || off.length === 0) {
          fail(`${name} not found`, `found ${on.length} ${name} on and ${off.length} off, want both`);
          continue;
        }
        const hidden = list.find((c) => c.mark !== null && contrast(paint(c.mark, c.behind, ground), paint(c.behind, ground)) < 3);
        if (hidden) fail(`${name} mark`, `the mark or text of ${name} that are ${hidden.on ? "on" : "off"} is ${hidden.mark} on ${hidden.behind}`);
        // The channel border only backs up the tick or the filled box.
        const min = name === "channel borders" ? 1.5 : 3;
        if (on.some((a) => off.some((b) => contrast(paint(a.box, ground), paint(b.box, ground)) < min))) fail(`${name} state`, `${name} that are on are ${on[0]?.box}, too close to ${off[0]?.box} of those that are off`);
      }
      if (seen.loading[0] !== seen.loading[1] || !seen.loading[0]?.endsWith("hidden")) fail("loading switch", `a switch that is still loading shows its position: ${seen.loading.join(" when on, ")} when off`);
      if (seen.pcm === "none") fail("PCM channels", "a PCM channel has lost the browser's own checkbox, whose tick shows that it is on");
      const bars = await system.evaluate(() => [...document.querySelectorAll(".progress-bar-fill")].map((el) => getComputedStyle(el).backgroundColor));
      if (bars.length === 0 || bars.some((fill) => contrast(paint(fill, ground), paint(ground)) < 3)) fail("bars", `the System page's bars are ${bars.join(", ") || "missing"} on ${ground}`);
    }
  } catch (err) {
    fail("setup", `a step did not finish: ${err instanceof Error ? err.message : String(err)}`);
  } finally {
    await context.close();
  }
}

async function sweep(flags: Flags, browser: Browser, server: MockServer): Promise<number> {
  const serverUrl = server.url;

  const combos: Combo[] = [];
  for (const theme of THEMES) {
    if (flags.onlyTheme && theme !== flags.onlyTheme) continue;
    for (const width of WIDTHS) {
      if (flags.onlyWidth && width !== flags.onlyWidth) continue;
      for (const font of FONT_SIZES) {
        if (flags.onlyFont && font !== flags.onlyFont) continue;
        combos.push({ theme, width, font });
      }
    }
  }
  if (combos.length === 0) throw new Error("the filters leave no combination to sweep");
  const views = flags.onlyView ? [flags.onlyView] : [...VIEWS];

  const byCombo = new Map<string, Finding[]>();
  // Text sizes at the stock 16 px default, per theme, width and view, which the
  // larger font sizes are compared against. The font size loop runs 16 px first.
  const baseSizes = new Map<string, Map<string, number>>();
  const skippedTotals: Record<string, number> = {};
  // Font sizes swept without a 16 px run to compare against (an --only-font
  // filter), whose scaling therefore went unchecked.
  const unscaled = new Set<string>();
  let checkedTotal = 0;
  const fontMethods = new Set<string>();
  const t0 = Date.now();

  for (const combo of combos) {
    const name = comboName(combo);
    const findings: Finding[] = [];
    byCombo.set(name, findings);
    process.stderr.write(`sweep: ${name}\n`);

    const context = await browser.newContext({
      viewport: { width: combo.width, height: 900 },
      colorScheme: combo.theme,
    });
    // Save the theme before theme-init.ts runs, as an operator's choice would be.
    await context.addInitScript(
      (args: { key: string; theme: string }) => {
        try {
          localStorage.setItem(args.key, args.theme);
        } catch {
          // Storage blocked: colorScheme above still selects the same theme.
        }
      },
      { key: THEME_KEY, theme: combo.theme },
    );
    const page = await context.newPage();
    page.on("pageerror", (err: Error) => {
      findings.push({ kind: "js-error", where: "page", key: `uncaught: ${err.message}`, detail: err.message });
    });
    fontMethods.add(await setDefaultFontSize(context, page, combo.font));
    // Transitions are off, so a check never reads a fade half way. The
    // contrast audit settles CSS animations itself: a one-shot one (an
    // entrance) is finished, and a looping one (a pulse) is judged at its
    // lowest keyframe opacity. Reduced motion is not emulated, so the meters
    // run their animated path, the one most viewers see.
    await page.addInitScript(() => {
      document.addEventListener("DOMContentLoaded", () => {
        const style = document.createElement("style");
        style.textContent = "*,*::before,*::after{transition:none!important}";
        document.head.appendChild(style);
      });
    });

    const check = async (where: string, scope: string | null): Promise<void> => {
      const c = await page.evaluate(auditContrast, { scope, smallTokens: SMALL_TEXT_TOKENS, aa: AA, aaLarge: AA_LARGE, smallText: SMALL_TEXT });
      checkedTotal += c.checked;
      // A check that looked at nothing is a failure, not a pass: the scope
      // never rendered, or the page came up empty.
      if (c.skipped["scope not found"] || c.checked === 0) {
        findings.push({ kind: "render", where, key: `${where}: nothing checked`, detail: `${scope ?? "page"} had no text to check` });
      }
      for (const [why, n] of Object.entries(c.skipped)) skippedTotals[why] = (skippedTotals[why] ?? 0) + n;
      for (const h of c.hits) {
        findings.push({
          kind: "contrast",
          where,
          key: `${h.selector} "${h.text}" ${h.fg} on ${h.bg}`,
          detail: `${h.ratio}:1 < ${h.min}:1 (${h.floor}) ${h.selector} "${h.text}" ${h.fg} on ${h.bg}, ${h.fontSize}px/${h.fontWeight}${h.ariaHidden ? ", aria-hidden" : ""}`,
        });
      }
      const base = `${combo.theme}|${combo.width}|${where}`;
      if (combo.font === 16) {
        baseSizes.set(base, new Map(c.sizes));
      } else if (!baseSizes.has(base)) {
        unscaled.add(`${combo.font}px`);
      } else {
        const want = combo.font / 16;
        const baseline = baseSizes.get(base) as Map<string, number>;
        let compared = 0;
        const stuck: string[] = [];
        for (const [key, size] of c.sizes) {
          const was = baseline.get(key);
          if (was === undefined) continue;
          compared++;
          if (size < was * want * SCALE_TOLERANCE) stuck.push(`${key} ${was}px -> ${size}px`);
        }
        if (compared === 0) {
          findings.push({
            kind: "scaling",
            where,
            key: `${where}: nothing to compare`,
            detail: `no text element matched the ${combo.font}px run against the 16px one`,
          });
        }
        if (stuck.length) {
          findings.push({
            kind: "scaling",
            where,
            key: `${where}: text does not follow the browser font size`,
            detail: `${stuck.length} of ${compared} text elements did not grow ${want}x with the ${combo.font}px default, e.g. ${stuck.slice(0, 3).join("; ")}`,
          });
        }
      }
      const o = await page.evaluate(auditOverflow);
      if (o.scrollWidth > o.clientWidth + 1) {
        const list = o.offenders.map((x) => `${x.selector} (right ${x.right}px, width ${x.width}px)`).join("; ");
        findings.push({
          kind: "overflow",
          where,
          key: o.offenders[0]?.selector ?? "page",
          detail: `page scrollWidth ${o.scrollWidth}px > clientWidth ${o.clientWidth}px; widest: ${list || "none found outside scrollers"}`,
        });
      }
    };

    const ready = async (view: ViewName): Promise<boolean> => {
      try {
        await page.waitForSelector(VIEW_READY[view], { state: "attached", timeout: RECOVERY_MS });
        await page.evaluate(() => document.fonts.ready.then(() => undefined));
        // Let one more poll and a few level frames land.
        await page.waitForTimeout(400);
        return true;
      } catch {
        findings.push({ kind: "render", where: view, key: `${view} did not render`, detail: `${VIEW_READY[view]} never appeared` });
        return false;
      }
    };

    // A device card's settings panel open (toggle is its settings button),
    // audited like a view, plus a check that it stays inside its card: at
    // 320 px and a 16 px font the Save button once ended 10 px past its card
    // while the page stayed 320 px wide, which the page overflow check cannot
    // see.
    const checkSettingsPanel = async (toggle: string, where: string): Promise<void> => {
      const card = ".rack-card.expanded";
      try {
        await page.click(toggle);
        await page.waitForSelector(`${card} .card-settings:not([hidden]) .settings-actions`, { state: "visible", timeout: RECOVERY_MS });
      } catch {
        findings.push({ kind: "render", where, key: `${where}: did not open`, detail: `no open .card-settings after ${toggle}` });
        // The click may have expanded the card without showing the panel;
        // reload so the next call does not find this card as .expanded.
        await page.reload();
        await ready("dashboard");
        return;
      }
      await check(where, `${card} .card-settings`);
      const c = await page.evaluate(auditContained, { box: card, scope: `${card} .card-settings` });
      if (c.checked === 0) {
        findings.push({ kind: "render", where, key: `${where}: nothing measured`, detail: "the open settings panel had no visible element to measure against its card" });
      }
      for (const o of c.offenders) {
        findings.push({ kind: "overflow", where, key: `${o.selector} past its card`, detail: `${o.selector} right ${o.right}px > card right ${c.boxRight}px` });
      }
      try {
        await page.click(`${card} .card-settings-toggle`);
      } catch {
        findings.push({ kind: "focus", where, key: `${where}: close click failed`, detail: "the settings button could not be clicked to close the panel" });
        await page.reload();
        await ready("dashboard");
        return;
      }
      const closed = await page
        .waitForFunction((sel: string) => document.querySelector(sel) === null, card, { timeout: RECOVERY_MS })
        .then(() => true)
        .catch(() => false);
      if (closed) return;
      // A form that loaded dirty (a downgraded codec) asks to discard first,
      // which is expected; any other way of staying open is a finding.
      const confirming = await page.evaluate((sel: string) => document.querySelector(sel) !== null, `${CONFIRM}[open]`);
      if (confirming) {
        await page.keyboard.press("Escape");
      } else {
        findings.push({ kind: "focus", where, key: "settings panel did not close", detail: "the settings button left the panel open" });
      }
      await page.reload();
      await ready("dashboard");
    };

    await page.goto(`${serverUrl}/#/${views[0]}`);
    for (const view of views) {
      await page.evaluate((v: string) => {
        location.hash = `#/${v}`;
      }, view);
      if (!(await ready(view))) continue;
      await check(view, null);

      if (view === "system") {
        // The confirm dialog open, audited for contrast, text scaling and
        // overflow. It is the first confirm on the page, so its ids match
        // between font sizes.
        try {
          await page.click("#btn-sys-restart");
          await page.waitForSelector(`${CONFIRM}[open]`, { state: "visible", timeout: RECOVERY_MS });
          await page.waitForTimeout(200);
          await check("confirm dialog open", `${CONFIRM}[open]`);
        } catch {
          findings.push({ kind: "render", where: "confirm dialog open", key: "confirm dialog did not open", detail: "no dialog.modal-dialog[open] after Restart" });
        }
        await page.keyboard.press("Escape");
        const closed = await page
          .waitForFunction((sel: string) => document.querySelector(sel) === null, CONFIRM, { timeout: RECOVERY_MS })
          .then(() => true)
          .catch(() => false);
        if (!closed) {
          findings.push({ kind: "focus", where: "confirm dialog open", key: "confirm dialog not dismissed", detail: "Escape left the confirm dialog open" });
          // An open modal leaves the rest of the page inert for the next view.
          await page.reload();
          await page.waitForSelector("#btn-sys-restart", { state: "attached", timeout: RECOVERY_MS });
        }
      }

      if (view === "dashboard") {
        const s = await page.evaluate(sampleStability, { minMs: STABILITY_MIN_MS, maxMs: STABILITY_MAX_MS });
        if (s.rows.length === 0) {
          findings.push({ kind: "stability", where: view, key: "no meter rows", detail: "no .meter-track-wrapper to sample" });
        }
        for (const r of s.rows) {
          if (r.heights.length > 1) {
            const at = r.heights.map(([h, ro]) => `${h}px at "${ro}"`).join(", ");
            findings.push({ kind: "stability", where: view, key: `${r.selector} height changes`, detail: `${r.selector} height changes with the readout: ${at}` });
          }
        }
        for (const c of s.cards) {
          if (c.heights.length > 1) {
            findings.push({ kind: "stability", where: view, key: `${c.selector} height changes`, detail: `${c.selector} height took ${c.heights.join(", ")}px` });
          }
        }
        for (const r of s.rows) {
          if (!r.readouts.includes("-inf") || !r.readouts.some((t) => /^-\d\d\.\d dBFS$/.test(t))) {
            findings.push({ kind: "stability", where: view, key: `${r.selector} level cycle not seen`, detail: `${r.selector} never showed both -inf and a -xx.x dBFS readout (saw ${r.readouts.join(", ") || "none"})` });
          }
        }
        // The first card, and the file: device's card, whose form carries the
        // longer file source hints (its id tooltip names the file: id).
        await checkSettingsPanel("#channel-rack .rack-card .card-settings-toggle", "settings panel open");
        await checkSettingsPanel(`#channel-rack .rack-card:has([title*=": file:"]) .card-settings-toggle`, "file settings panel open");
      }
    }

    // The load-failure paths behave the same in every combination, so the
    // first one is enough.
    if (combo === combos[0]) {
      await checkRetryFocus(page, server, views, findings);
      if (views.includes("dashboard")) {
        await checkAvailablePatch(page, server, findings);
        await checkMovedCardFocus(page, server, findings);
        await checkSettingsSelects(page, server, findings);
        await checkSettingsSave(page, server, findings);
      }
      if (views.includes("system")) {
        await checkModals(page, server, findings);
        await checkStreamTableFits(browser, serverUrl, findings);
      }
      // It reads both views.
      if (views.includes("dashboard") || views.includes("system")) await checkForcedColors(browser, serverUrl, findings);
    }

    // Open states, checked on the dashboard: only the overlay is audited for
    // contrast (the page under it was checked above), the whole page for
    // overflow.
    if (!flags.onlyView || flags.onlyView === "dashboard") {
      await page.evaluate(() => {
        location.hash = "#/dashboard";
      });
      await ready("dashboard");

      await page.click("#theme-menu-btn");
      try {
        await page.waitForSelector("[role='menu']:not([hidden])", { timeout: RECOVERY_MS });
        await check("theme menu open", "[role='menu']:not([hidden])");
      } catch {
        findings.push({ kind: "render", where: "theme menu open", key: "theme menu did not open", detail: "[role=menu] stayed hidden" });
      }
      await page.keyboard.press("Escape");

      await page.click("#header-bell-btn");
      try {
        await page.waitForSelector("#notif-panel:not([hidden])", { timeout: RECOVERY_MS });
        await page.waitForTimeout(200);
        await check("notification panel open", "#notif-panel");
      } catch {
        findings.push({ kind: "render", where: "notification panel open", key: "notification panel did not open", detail: "#notif-panel stayed hidden" });
      }
      await page.keyboard.press("Escape");

      // Last, because an error toast lingers for seconds over whatever follows.
      await fetch(`${serverUrl}/__mock/notify`, { method: "POST" });
      try {
        await page.waitForSelector(".toast-container .toast", { timeout: RECOVERY_MS });
        await page.waitForTimeout(200);
        await check("error toast", ".toast-stack");
      } catch {
        findings.push({ kind: "render", where: "error toast", key: "error toast did not appear", detail: "no .toast after a live error notification" });
      }
    }

    await context.close();
  }

  // Report: per combination, then the same findings merged across
  // combinations, which is the list to fix from.
  const out: string[] = [];
  let failures = 0;
  out.push("", "=== Rendered UI sweep ===", "");
  for (const [name, findings] of byCombo) {
    failures += findings.length;
    out.push(`--- ${name}: ${findings.length ? `${findings.length} failure(s)` : "ok"}`);
    const where = [...new Set(findings.map((f) => f.where))];
    for (const w of where) {
      out.push(`  [${w}]`);
      for (const f of findings.filter((x) => x.where === w)) out.push(`    ${f.kind}: ${f.detail}`);
    }
  }

  const merged = new Map<string, { kind: Kind; detail: string; where: Set<string>; combos: Set<string> }>();
  for (const [name, findings] of byCombo) {
    for (const f of findings) {
      const k = `${f.kind}|${f.key}`;
      const m = merged.get(k) ?? { kind: f.kind, detail: f.detail, where: new Set<string>(), combos: new Set<string>() };
      m.where.add(f.where);
      m.combos.add(name);
      merged.set(k, m);
    }
  }
  out.push("", `=== Unique findings (${merged.size}) ===`);
  for (const kind of ["render", "js-error", "focus", "overflow", "stability", "scaling", "contrast"] as const) {
    const list = [...merged.values()].filter((m) => m.kind === kind);
    if (!list.length) continue;
    out.push("", `${kind} (${list.length}):`);
    for (const m of list) {
      out.push(`  - ${m.detail}`);
      out.push(`      in: ${[...m.where].join(", ")} | ${m.combos.size === combos.length ? "every combination" : [...m.combos].join("; ")}`);
    }
  }

  out.push("", "=== Coverage ===");
  out.push(`combinations: ${combos.length}; views: ${views.join(", ")}; text elements checked: ${checkedTotal}`);
  out.push(`font size method: ${[...fontMethods].join(", ")}`);
  if (unscaled.size) out.push(`scaling not checked at ${[...unscaled].join(", ")}: no 16px run to compare against`);
  out.push(`not checked: ${Object.entries(skippedTotals).map(([k, v]) => `${k} x${v}`).join(", ") || "nothing"}; also ::before/::after text and canvas drawing`);
  out.push(`result: ${failures ? `FAIL, ${failures} failure(s)` : "PASS"} in ${Math.round((Date.now() - t0) / 1000)}s`);
  console.log(out.join("\n"));

  if (flags.keepOpen) {
    const page = await (await browser.newContext({ viewport: { width: 1280, height: 900 } })).newPage();
    await page.goto(`${serverUrl}/#/dashboard`);
    console.log(`keep-open: browser and ${serverUrl} stay up; Ctrl-C to quit`);
    await new Promise<never>(() => {});
  }
  return failures ? 1 : 0;
}

try {
  process.exitCode = await run();
} catch (err) {
  console.error("sweep:", err instanceof Error ? err.message : err);
  process.exitCode = 2;
}
