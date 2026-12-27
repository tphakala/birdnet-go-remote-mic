// I/O-free logic behind the Events page: the filter model, faceted counts, the
// onset/clear lifecycle pairing, and small formatters. Like notifications-core it
// has no DOM, fetch, storage or timers, so it is unit-tested with node:test. The
// page reads the same NotificationStore state as the bell but does not hide
// entries in the per-browser dismissed set; they only count as read, so clearing
// the bell tidies the popover without removing an entry from the full event log.

import { anchorToMs, notificationKey, type ClockAnchor } from "./notifications-core.ts";
import type { EventEntry, Notification, NotificationSeverity, PreviousNotification } from "./types.ts";

// SEVERITIES and CATEGORIES fix the facet order the page renders, most severe
// first and categories in the order an operator scans an appliance (hardware to
// host). A category the server adds later still filters and counts; it is just
// appended after these.
export const SEVERITIES: readonly NotificationSeverity[] = ["error", "warning", "info"];
export const CATEGORIES: readonly string[] = ["device", "audio", "stream", "system", "config"];

// EventFilter is the page's filter state. An empty severities or categories set
// means "all" for that facet; source null means any subject; query is matched
// case-insensitively against the title, message and source.
export interface EventFilter {
  query: string;
  severities: Set<NotificationSeverity>;
  categories: Set<string>;
  source: string | null;
}

// emptyFilter returns a filter that matches every entry.
export function emptyFilter(): EventFilter {
  return { query: "", severities: new Set(), categories: new Set(), source: null };
}

// isFilterActive reports whether any facet narrows the list, which drives the
// Reset control and the "N of M" wording.
export function isFilterActive(f: EventFilter): boolean {
  return f.query.trim() !== "" || f.severities.size > 0 || f.categories.size > 0 || f.source !== null;
}

// Facet names one filter dimension, so facetCounts can leave a facet's own
// selection out when counting it.
type Facet = "severity" | "category";

function matches(n: EventEntry, f: EventFilter, skip?: Facet): boolean {
  if (skip !== "severity" && f.severities.size > 0 && !f.severities.has(n.severity)) return false;
  if (skip !== "category" && f.categories.size > 0 && !f.categories.has(n.category)) return false;
  if (f.source !== null && n.source !== f.source) return false;
  const q = f.query.trim().toLowerCase();
  if (q !== "") {
    const hay = `${n.title}\n${n.message ?? ""}\n${n.source ?? ""}`.toLowerCase();
    if (!hay.includes(q)) return false;
  }
  return true;
}

// filterEvents returns the entries that pass every facet, newest first.
export function filterEvents<N extends EventEntry>(items: Iterable<N>, f: EventFilter): N[] {
  const out: N[] = [];
  for (const n of items) if (matches(n, f)) out.push(n);
  return out.sort((a, b) => b.id - a.id);
}

// filterPrevious returns the saved entries of earlier boots that pass every
// facet, in the order given: ids of different boots do not compare.
export function filterPrevious(previous: readonly PreviousNotification[], f: EventFilter): PreviousNotification[] {
  return previous.filter((n) => matches(n, f));
}

// FacetCounts is the number of entries each chip would show if selected.
export interface FacetCounts {
  severity: Record<NotificationSeverity, number>;
  category: Map<string, number>;
}

// facetCounts counts each facet value under every OTHER active filter, the usual
// faceted-search convention: selecting "error" must not zero the warning and info
// chips, or the operator could never see what widening the filter would add.
export function facetCounts(items: Iterable<EventEntry>, f: EventFilter): FacetCounts {
  const severity: Record<NotificationSeverity, number> = { error: 0, warning: 0, info: 0 };
  const category = new Map<string, number>();
  for (const c of CATEGORIES) category.set(c, 0);
  for (const n of items) {
    if (matches(n, f, "severity") && n.severity in severity) severity[n.severity]++;
    if (matches(n, f, "category")) category.set(n.category, (category.get(n.category) ?? 0) + 1);
  }
  return { severity, category };
}

// Lifecycle describes where a condition entry sits in its onset/clear pair. An
// ongoing onset carries the server uptime it started at; a resolved pair carries
// its duration, or null when the partner entry is no longer retained (the ring
// trimmed the onset of a long-past clear). Both come from the entries' monotonic
// uptimeMs, never their wall-clock times, so a server clock step between onset
// and clear (an RTC-less Pi syncing NTP) cannot inflate or zero a duration.
export type Lifecycle =
  | { state: "ongoing"; sinceUptimeMs: number }
  | { state: "resolved"; durationMs: number | null };

// conditionLifecycles pairs onset and clear entries by key in id order and
// returns the lifecycle of every condition entry, keyed by id. The server
// alternates onset and clear per key (a duplicate of either is refused), so a
// clear always closes the latest open onset for its key. Discrete events get no
// entry.
export function conditionLifecycles(items: Iterable<Notification>): Map<number, Lifecycle> {
  const sorted = [...items].sort((a, b) => a.id - b.id);
  const open = new Map<string, Notification>();
  const out = new Map<number, Lifecycle>();
  for (const n of sorted) {
    if (!n.key) continue;
    if (n.kind === "onset") {
      open.set(n.key, n);
      out.set(n.id, { state: "ongoing", sinceUptimeMs: n.uptimeMs });
    } else if (n.kind === "clear") {
      const onset = open.get(n.key);
      open.delete(n.key);
      let durationMs: number | null = null;
      if (onset) {
        // Uptime is monotonic within a boot, so a negative span only comes from a
        // malformed entry; clamp it rather than render "-3s".
        const d = n.uptimeMs - onset.uptimeMs;
        durationMs = Number.isFinite(d) ? Math.max(0, d) : null;
      }
      const lc: Lifecycle = { state: "resolved", durationMs };
      out.set(n.id, lc);
      if (onset) out.set(onset.id, lc);
    }
  }
  return out;
}

// formatDuration renders a span as a compact label: seconds under a minute,
// minutes under an hour, then hours with a zero-padded minutes field and days
// with an unpadded hours field.
export function formatDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return "";
  const s = Math.floor(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ${String(m % 60).padStart(2, "0")}m`;
  const d = Math.floor(h / 24);
  return `${d}d ${h % 24}h`;
}

// isoOrNull renders an instant as an ISO 8601 UTC string, or null when it is
// unknown (NaN), which JSON keeps as an explicit null.
export function isoOrNull(ms: number): string | null {
  return Number.isFinite(ms) ? new Date(ms).toISOString() : null;
}

// rowSignature is the part of an Events-page or bell row's rendered state that can
// change after the row is first drawn: the text (the server re-sends an entry
// under the same id with new text when it updates it in place), the unread
// marker, and the lifecycle badge. The page rebuilds a cached row when this
// changes. Relative and absolute times, the tooltip, and ongoing durations are
// restamped in place, so they are deliberately left out.
export function rowSignature(n: Pick<Notification, "title" | "message">, unread: boolean, lc: Lifecycle | undefined): string {
  const life = !lc ? "" : lc.state === "ongoing" ? "on" : `res:${lc.durationMs ?? "?"}`;
  // JSON quoting keeps a separator inside the text from making two different
  // title and message pairs collide.
  return JSON.stringify([n.title, n.message, unread, life]);
}

// rowStale says a cached row must be rebuilt for the next item: its signature
// changed, or it was drawn under another boot. Ids restart from 1 on an
// appliance restart, so a reused row would keep the old boot's time stamps.
export function rowStale(cachedSig: string, cachedBoot: string | null, nextSig: string, nextBoot: string | null): boolean {
  return cachedSig !== nextSig || cachedBoot !== nextBoot;
}

// rowRetained says a row that is no longer listed stays held, out of the DOM,
// for a quick return: only while it is of the current boot and the store still
// has its id (the filter hid it). Once the server trimmed the entry, or the
// row is of another boot, it is dropped.
export function rowRetained(cachedBoot: string | null, currentBoot: string | null, inStore: boolean): boolean {
  return cachedBoot === currentBoot && inStore;
}

// exportJSON serializes the entries for download, oldest first so the file reads
// as a chronological log. The caller passes the export instant so this stays
// clock-free.
//
// Each entry's own time is the appliance wall clock when it was raised, which
// on a Pi without an RTC can be the pre-NTP clock. The export therefore also
// carries the clock anchor the page places entries with (the browser time at
// which the appliance's uptime was anchor.uptimeMs), and each event an
// anchoredTime derived from it and the entry's uptimeMs, the same corrected
// time the page shows. Both are null before any anchor exists.
//
// previous holds the shown entries of earlier boots, exported as previousEvents
// in the order given. They carry no anchoredTime: the anchor belongs to the
// current boot and says nothing about when an earlier one ran.
export function exportJSON(
  items: readonly Notification[],
  bootId: string | null,
  exportedAt: string,
  anchor: ClockAnchor | null = null,
  previous: readonly PreviousNotification[] | null = null,
): string {
  const clockAnchor = anchor ? { browserTime: isoOrNull(anchor.browserMs), uptimeMs: anchor.uptimeMs } : null;
  const events = items
    .toSorted((a, b) => a.id - b.id)
    .map((n) => ({
      ...n,
      anchoredTime: isoOrNull(anchorToMs(anchor, n.uptimeMs)),
    }));
  return JSON.stringify({ bootId, exportedAt, clockAnchor, events, ...(previous && { previousEvents: previous }) }, null, 2);
}

// dayKey buckets an instant by the viewer's local calendar day, as a local
// YYYY-MM-DD string (getMonth is zero-based, hence the +1).
export function dayKey(ms: number): string {
  const d = new Date(ms);
  const mm = String(d.getMonth() + 1).padStart(2, "0");
  const dd = String(d.getDate()).padStart(2, "0");
  return `${d.getFullYear()}-${mm}-${dd}`;
}

// Constructing an Intl formatter costs far more than formatting with one, and
// the Events page formats day labels and the oldest-entry caption on every
// render, so the formatters are built once (as notification-row.ts does).
//
// A formatter fixes its time zone when it is built, at module load, while
// dayKey reads the zone live through the Date getters. If the browser's zone
// changes while the page is open (a laptop that travels, a changed system
// setting), the day buckets follow at once but the weekday labels and caption
// times keep the old zone until a reload. That edge is accepted: it is rare,
// and a reload fixes it.
const DAY_LABEL_FMT = new Intl.DateTimeFormat(undefined, { weekday: "long", month: "short", day: "numeric" });
const CAPTION_TIME_FMT = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });

// dayLabel names the local day an instant falls on, relative to nowMs: "Today",
// "Yesterday", or the weekday and date.
export function dayLabel(ms: number, nowMs: number): string {
  const key = dayKey(ms);
  if (key === dayKey(nowMs)) return "Today";
  // Compute yesterday by decrementing the calendar date, not by subtracting 24h:
  // around a DST transition a day is 23 or 25 hours, so now minus 86_400_000 can
  // land on today or two days back.
  const y = new Date(nowMs);
  y.setDate(y.getDate() - 1);
  if (key === dayKey(y.getTime())) return "Yesterday";
  return DAY_LABEL_FMT.format(ms);
}

// LogItem is one line of the event log's list: a day header or a row. Each has
// a key that depends only on the item, so the list reuses a node for the same
// thing across renders.
export type LogItem<N> =
  | { kind: "day"; key: string; label: string; repeat: boolean }
  | { kind: "row"; key: string; n: N };

// logLayout lays out the shown notifications, in the order given, as day
// headers and rows: a header before the first row of each local day, "Unknown
// time" for a row whose time is not known. Rows are ordered by id and
// uptime-derived times follow id order, but a browser clock change between
// re-syncs (or two runs of "Unknown time") can still split one day label into
// two runs. A key names one node and a node cannot sit in two places, so the
// later header of a label is marked repeat and keyed by the row it precedes.
export function logLayout<N extends { id: number }>(shown: readonly N[], timeMs: (n: N) => number, nowMs: number): LogItem<N>[] {
  const out: LogItem<N>[] = [];
  const seen = new Set<string>();
  // null, not "": an unknown time also yields the "" key, and the first group
  // must still get its "Unknown time" header.
  let lastDay: string | null = null;
  for (const n of shown) {
    const ms = timeMs(n);
    const key = Number.isFinite(ms) ? dayKey(ms) : "";
    if (key !== lastDay) {
      lastDay = key;
      const label = Number.isFinite(ms) ? dayLabel(ms, nowMs) : "Unknown time";
      const base = `day:${key}|${label}`;
      const repeat = seen.has(base);
      seen.add(base);
      out.push({ kind: "day", key: repeat ? `${base}@${n.id}` : base, label, repeat });
    }
    out.push({ kind: "row", key: `row:${n.id}`, n });
  }
  return out;
}

// SESSION_TIME_FMT names the last event of an earlier session. The year is left
// to the row tooltips, as in the day headers above.
const SESSION_TIME_FMT = new Intl.DateTimeFormat(undefined, { weekday: "short", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

// wallTimeMs is an entry's own time, by the appliance clock when it was raised,
// or NaN when it is not a date. It is the only time an earlier boot's entry has.
export function wallTimeMs(n: Pick<EventEntry, "time">): number {
  return Date.parse(n.time);
}

// PreviousItem is one line of the Previous Sessions list: a session header or
// a row, keyed as LogItem is.
export type PreviousItem =
  | { kind: "session"; key: string; label: string }
  | { kind: "row"; key: string; n: PreviousNotification };

// previousLayout lays out the entries of earlier boots that pass the filter,
// the most recent session first and newest first within one. previous is in the
// server's order, oldest boot first; that order is what ranks the sessions,
// never their wall-clock times, which a Pi without an RTC can get wrong.
// A saved entry has no condition key, so onsets and clears are not paired: no
// row claims an issue is ongoing, resolved, or how long it lasted.
export function previousLayout(previous: readonly PreviousNotification[], f: EventFilter): PreviousItem[] {
  const sessions = new Map<string, PreviousNotification[]>();
  for (const n of previous) {
    const session = sessions.get(n.bootId);
    if (session) session.push(n);
    else sessions.set(n.bootId, [n]);
  }
  const out: PreviousItem[] = [];
  for (const [bootId, items] of [...sessions].reverse()) {
    const shown = filterEvents(items, f);
    if (shown.length === 0) continue;
    const last = items.reduce((a, b) => (b.id > a.id ? b : a));
    const lastMs = wallTimeMs(last);
    const when = Number.isFinite(lastMs) ? SESSION_TIME_FMT.format(lastMs) : "at an unknown time";
    out.push({ kind: "session", key: `session:${bootId}`, label: `Session with last event ${when}` });
    for (const n of shown) out.push({ kind: "row", key: `row:${notificationKey(n)}`, n });
  }
  return out;
}

// oldestCaption is the Retained tile's caption for the oldest entry's instant:
// the clock time alone when it is from today, else prefixed with its day label.
// An unknown instant yields "".
export function oldestCaption(ms: number, nowMs: number): string {
  if (!Number.isFinite(ms)) return "";
  const time = CAPTION_TIME_FMT.format(ms);
  return dayKey(ms) === dayKey(nowMs) ? `Oldest ${time}` : `Oldest ${dayLabel(ms, nowMs)} ${time}`;
}

// retentionText is the log's footer: how much it holds, and what a restart does
// to it. offered says the appliance lists saved events, historyOn that it is set
// to. Set but not offered covers a file it could not read yet and a run that
// cannot save, so the text claims neither that events are saved nor that the
// setting is off; the appliance raises a notification with the cause.
export function retentionText(capacity: number, historyOn: boolean, offered: boolean): string {
  if (offered) {
    return `The log holds the most recent ${capacity} events since the appliance started, plus any issue still in effect. After a restart, saved events are listed under Previous Sessions.`;
  }
  if (historyOn) {
    return `The log holds the most recent ${capacity} events since the appliance started, plus any issue still in effect. Keeping events across restarts is on, but the saved events are not available right now. If this lasts, check the notifications for the cause.`;
  }
  return `Kept in memory only: the appliance holds the most recent ${capacity} events plus any issue still in effect, and the log starts empty after a restart.`;
}

// resultCountLabel is the filter status line: nothing while loading, "N of M"
// while a filter narrows the list, else the plain count, pluralized.
export function resultCountLabel(shown: number, total: number, filterActive: boolean, loading: boolean): string {
  if (loading) return "";
  const noun = total === 1 ? "event" : "events";
  return filterActive ? `Showing ${shown} of ${total} ${noun}` : `${total} ${noun}`;
}
