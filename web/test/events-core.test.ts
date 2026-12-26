// Unit tests for the pure Events-page logic (filtering, faceted counts, the
// onset/clear lifecycle pairing, and the formatters). Run with node:test (see
// the web:test task).

import test from "node:test";
import assert from "node:assert/strict";

import {
  CATEGORIES,
  conditionLifecycles,
  dayKey,
  dayLabel,
  emptyFilter,
  exportJSON,
  facetCounts,
  filterEvents,
  filterPrevious,
  formatDuration,
  isFilterActive,
  isoOrNull,
  logLayout,
  oldestCaption,
  previousLayout,
  resultCountLabel,
  retentionText,
  rowRetained,
  rowSignature,
  rowStale,
} from "../src/lib/events-core.ts";
import type { Notification, PreviousNotification } from "../src/lib/types.ts";
import { at, notif, saved } from "./fixtures.ts";


const sample: Notification[] = [
  notif({ id: 1, severity: "info", category: "system", title: "Appliance started" }),
  notif({ id: 2, severity: "error", category: "device", source: "usbmic", title: "Device failed", kind: "onset", key: "dev:usbmic" }),
  notif({ id: 3, severity: "warning", category: "audio", source: "usbmic", title: "Silence detected", message: "No signal for 60s" }),
  notif({ id: 4, severity: "info", category: "stream", source: "10.0.0.5", title: "Client connected" }),
];

test("emptyFilter matches everything, newest first", () => {
  const f = emptyFilter();
  assert.equal(isFilterActive(f), false);
  assert.deepEqual(filterEvents(sample, f).map((n) => n.id), [4, 3, 2, 1]);
});

test("severity and category facets narrow the list", () => {
  const f = emptyFilter();
  f.severities.add("error");
  f.severities.add("warning");
  assert.equal(isFilterActive(f), true);
  assert.deepEqual(filterEvents(sample, f).map((n) => n.id), [3, 2]);
  f.categories.add("audio");
  assert.deepEqual(filterEvents(sample, f).map((n) => n.id), [3]);
});

test("source filter matches the exact subject", () => {
  const f = emptyFilter();
  f.source = "usbmic";
  assert.deepEqual(filterEvents(sample, f).map((n) => n.id), [3, 2]);
});

test("query matches title, message and source case-insensitively", () => {
  const f = emptyFilter();
  f.query = "  SIGNAL ";
  assert.deepEqual(filterEvents(sample, f).map((n) => n.id), [3]);
  f.query = "10.0.0";
  assert.deepEqual(filterEvents(sample, f).map((n) => n.id), [4]);
  f.query = "   ";
  assert.equal(isFilterActive(f), false);
});

test("facetCounts ignores a facet's own selection", () => {
  const f = emptyFilter();
  f.severities.add("error");
  const c = facetCounts(sample, f);
  // Severity counts span every severity despite the error selection.
  assert.deepEqual(c.severity, { error: 1, warning: 1, info: 2 });
  // Category counts honour the severity selection.
  assert.equal(c.category.get("device"), 1);
  assert.equal(c.category.get("audio"), 0);
  assert.equal(c.category.get("system"), 0);
});

test("facetCounts appends an unknown category", () => {
  const c = facetCounts([notif({ id: 9, category: "future" as Notification["category"] })], emptyFilter());
  assert.equal(c.category.get("future"), 1);
  assert.equal(c.category.get("device"), 0);
});

test("conditionLifecycles pairs onset and clear by key", () => {
  const items = [
    notif({ id: 1, kind: "onset", key: "k", uptimeMs: 0 }),
    notif({ id: 2, kind: "clear", key: "k", uptimeMs: 180_000 }),
    notif({ id: 3, kind: "onset", key: "k", uptimeMs: 600_000 }),
    notif({ id: 4, kind: "event" }),
  ];
  const lc = conditionLifecycles(items);
  assert.deepEqual(lc.get(1), { state: "resolved", durationMs: 180_000 });
  assert.deepEqual(lc.get(2), { state: "resolved", durationMs: 180_000 });
  assert.deepEqual(lc.get(3), { state: "ongoing", sinceUptimeMs: 600_000 });
  assert.equal(lc.has(4), false);
});

test("a clear whose onset was trimmed has an unknown duration", () => {
  const lc = conditionLifecycles([notif({ id: 7, kind: "clear", key: "gone" })]);
  assert.deepEqual(lc.get(7), { state: "resolved", durationMs: null });
});

test("conditionLifecycles is order-independent on input", () => {
  const items = [
    notif({ id: 2, kind: "clear", key: "k", uptimeMs: 30_000 }),
    notif({ id: 1, kind: "onset", key: "k", uptimeMs: 0 }),
  ];
  assert.deepEqual(conditionLifecycles(items).get(1), { state: "resolved", durationMs: 30_000 });
});

test("formatDuration picks a compact unit", () => {
  assert.equal(formatDuration(45_000), "45s");
  assert.equal(formatDuration(12 * 60_000), "12m");
  assert.equal(formatDuration(3 * 3_600_000 + 5 * 60_000), "3h 05m");
  assert.equal(formatDuration(50 * 3_600_000), "2d 2h");
  assert.equal(formatDuration(-1), "");
  assert.equal(formatDuration(Number.NaN), "");
});

interface ExportedLog {
  bootId: string;
  exportedAt: string;
  clockAnchor: { browserTime: string | null; uptimeMs: number } | null;
  events: Array<Notification & { anchoredTime: string | null }>;
}

test("exportJSON writes a chronological log", () => {
  const out = JSON.parse(exportJSON([at(sample, 2), at(sample, 0)], "boot-a", "2026-09-22T11:00:00Z")) as ExportedLog;
  assert.equal(out.bootId, "boot-a");
  assert.equal(out.exportedAt, "2026-09-22T11:00:00Z");
  assert.deepEqual(out.events.map((n) => n.id), [1, 3]);
  // No anchor yet: the export says so rather than inventing a time.
  assert.equal(out.clockAnchor, null);
  assert.equal(at(out.events, 0).anchoredTime, null);
});

test("exportJSON carries the clock anchor and a corrected time per entry", () => {
  // The browser read 12:00:00Z when the appliance had been up 100 s. An entry
  // raised at uptime 40 s therefore happened at 11:59:00Z on the browser clock,
  // whatever wall time the appliance stamped it with (here a pre-NTP 1970 one).
  const anchor = { browserMs: Date.parse("2026-09-22T12:00:00Z"), uptimeMs: 100_000 };
  const early = notif({ id: 1, uptimeMs: 40_000, time: "1970-01-01T00:00:40Z" });
  const out = JSON.parse(exportJSON([early], "boot-a", "2026-09-22T12:01:00Z", anchor)) as ExportedLog;
  assert.deepEqual(out.clockAnchor, { browserTime: "2026-09-22T12:00:00.000Z", uptimeMs: 100_000 });
  assert.equal(at(out.events, 0).anchoredTime, "2026-09-22T11:59:00.000Z");
  // The raw wall-clock time is kept as the appliance sent it.
  assert.equal(at(out.events, 0).time, "1970-01-01T00:00:40Z");
});

test("exportJSON gives a null anchored time for an entry past the Date range", () => {
  const anchor = { browserMs: Date.parse("2026-09-22T12:00:00Z"), uptimeMs: 0 };
  const far = notif({ id: 1, uptimeMs: 9e15 });
  const out = JSON.parse(exportJSON([far], "boot-a", "2026-09-22T12:01:00Z", anchor)) as ExportedLog;
  assert.equal(at(out.events, 0).anchoredTime, null);
});

test("rowStale rebuilds on a new signature or another boot, and only then", () => {
  const sig1 = rowSignature(notif({ id: 1, title: "A" }), false, undefined);
  const sig2 = rowSignature(notif({ id: 1, title: "B" }), false, undefined);
  assert.equal(rowStale(sig1, "b1", sig1, "b1"), false);
  assert.equal(rowStale(sig1, "b1", sig2, "b1"), true);
  assert.equal(rowStale(sig1, "b1", sig1, "b2"), true);
  assert.equal(rowStale(sig1, null, sig1, "b1"), true);
});

test("rowRetained holds a filtered-out row of this boot and drops a trimmed or other-boot row", () => {
  assert.equal(rowRetained("b1", "b1", true), true, "filtered out, still in the store");
  assert.equal(rowRetained("b1", "b1", false), false, "trimmed by the server");
  assert.equal(rowRetained("b2", "b1", true), false, "another boot's row is never revived");
  assert.equal(rowRetained(null, null, true), true);
});

// withTZ runs fn with the process time zone set to tz, restoring it after.
function withTZ(tz: string, fn: () => void): void {
  const prev = process.env.TZ;
  process.env.TZ = tz;
  try {
    fn();
  } finally {
    if (prev === undefined) delete process.env.TZ;
    else process.env.TZ = prev;
  }
}

test("dayKey buckets by the local calendar day", () => {
  withTZ("Europe/Helsinki", () => {
    // 21:30Z is 00:30 the next day in Helsinki (UTC+3 in summer).
    assert.equal(dayKey(Date.parse("2026-09-21T21:30:00Z")), "2026-09-22");
    assert.equal(dayKey(Date.parse("2026-09-21T20:59:59Z")), "2026-09-21");
  });
});

test("dayLabel rolls over at local midnight", () => {
  withTZ("Europe/Helsinki", () => {
    const midnight = Date.parse("2026-09-21T21:00:00Z"); // 2026-09-22 00:00 local
    assert.equal(dayLabel(midnight, midnight), "Today");
    assert.equal(dayLabel(midnight - 1000, midnight), "Yesterday");
    assert.equal(dayLabel(midnight - 1000, midnight - 2000), "Today");
    // Two days back falls through to the weekday and date.
    const twoBack = dayLabel(midnight - 25 * 3_600_000, midnight);
    assert.ok(twoBack !== "Today" && twoBack !== "Yesterday", twoBack);
  });
});

test("dayLabel finds yesterday across a 23-hour spring-forward day", () => {
  withTZ("Europe/Helsinki", () => {
    // Clocks go from 03:00 to 04:00 on 2026-03-29, so that day is 23 hours.
    // Now is 00:30 on 03-30; now minus 24 h lands on 03-28, two days back, so
    // subtracting a fixed day would miss yesterday.
    const now = Date.parse("2026-03-29T21:30:00Z");
    const noonOn29 = Date.parse("2026-03-29T09:00:00Z");
    assert.equal(dayLabel(noonOn29, now), "Yesterday");
  });
});

test("dayLabel finds yesterday across a 25-hour fall-back day", () => {
  withTZ("Europe/Helsinki", () => {
    // Clocks go from 04:00 back to 03:00 on 2026-10-25, so that day is 25 hours.
    // Now is 23:30 on 10-25; now minus 24 h is still 10-25, so subtracting a
    // fixed day would label late 10-24 as neither today nor yesterday.
    const now = Date.parse("2026-10-25T21:30:00Z");
    const lateOn24 = Date.parse("2026-10-24T20:45:00Z"); // 23:45 local
    assert.equal(dayLabel(lateOn24, now), "Yesterday");
    assert.equal(dayLabel(Date.parse("2026-10-24T21:15:00Z"), now), "Today"); // 00:15 on 10-25
  });
});

test("oldestCaption shows the time alone for today and prefixes an older day", () => {
  withTZ("UTC", () => {
    const now = Date.parse("2026-09-22T12:00:00Z");
    // The pin controls only dayKey, which picks the day prefix. The time comes
    // from a formatter built at module load in the zone the process started
    // in, and its form is locale-dependent, so only its leading digit is
    // asserted. Today: "Oldest" and the clock time, no day label.
    const today = oldestCaption(Date.parse("2026-09-22T08:05:00Z"), now);
    assert.ok(/^Oldest \d/.test(today), today);
    const yesterday = oldestCaption(Date.parse("2026-09-21T08:05:00Z"), now);
    assert.ok(/^Oldest Yesterday \d/.test(yesterday), yesterday);
    assert.equal(oldestCaption(Number.NaN, now), "");
  });
});

test("rowSignature changes with the text, so an entry updated in place is redrawn", () => {
  const n = notif({ id: 7, kind: "onset", key: "dev:mic", title: "Device failed", message: "retrying" });
  const lc = { state: "ongoing", sinceUptimeMs: 1_000 } as const;
  const base = rowSignature(n, true, lc);
  assert.notEqual(rowSignature({ ...n, title: "Device still failing" }, true, lc), base);
  assert.notEqual(rowSignature({ ...n, message: "retry 3 failed" }, true, lc), base);
  // A separator inside the text cannot make two different pairs collide.
  assert.notEqual(rowSignature({ title: "a|b", message: "c" }, false, undefined), rowSignature({ title: "a", message: "b|c" }, false, undefined));
});

test("rowSignature is stable for unchanged text and state, and follows unread and lifecycle", () => {
  const n = notif({ id: 7, title: "Device failed", message: "retrying" });
  const ongoing = { state: "ongoing", sinceUptimeMs: 1_000 } as const;
  // A later re-send of the same text (a copy, not the same object) keeps the row.
  assert.equal(rowSignature({ ...n }, true, ongoing), rowSignature(n, true, { ...ongoing }));
  assert.equal(rowSignature(n, false, undefined), rowSignature({ ...n }, false, undefined));
  // The ongoing badge's start is restamped in place, not part of the signature.
  assert.equal(rowSignature(n, true, { state: "ongoing", sinceUptimeMs: 5_000 }), rowSignature(n, true, ongoing));
  assert.notEqual(rowSignature(n, false, ongoing), rowSignature(n, true, ongoing));
  assert.notEqual(rowSignature(n, true, { state: "resolved", durationMs: 60_000 }), rowSignature(n, true, ongoing));
  assert.notEqual(rowSignature(n, true, { state: "resolved", durationMs: null }), rowSignature(n, true, { state: "resolved", durationMs: 60_000 }));
  assert.notEqual(rowSignature(n, true, undefined), rowSignature(n, true, ongoing));
});

test("isoOrNull renders an ISO instant and null for an unknown one", () => {
  assert.equal(isoOrNull(Date.parse("2026-09-22T12:00:00Z")), "2026-09-22T12:00:00.000Z");
  assert.equal(isoOrNull(Number.NaN), null);
});

test("resultCountLabel pluralizes and shows N of M only while filtering", () => {
  assert.equal(resultCountLabel(0, 0, false, true), "");
  assert.equal(resultCountLabel(1, 1, false, false), "1 event");
  assert.equal(resultCountLabel(3, 3, false, false), "3 events");
  assert.equal(resultCountLabel(2, 5, true, false), "Showing 2 of 5 events");
  assert.equal(resultCountLabel(0, 1, true, false), "Showing 0 of 1 event");
});

test("facetCounts honours a category selection when counting severities", () => {
  const f = emptyFilter();
  f.categories.add("device");
  const c = facetCounts(sample, f);
  // Only the device entry (id 2, an error) survives the category filter, so the
  // severity counts collapse onto it.
  assert.deepEqual(c.severity, { error: 1, warning: 0, info: 0 });
});

test("facetCounts under a source selection counts both facets exactly", () => {
  const f = emptyFilter();
  f.source = "usbmic";
  const c = facetCounts(sample, f);
  // usbmic carries the device error (id 2) and the audio warning (id 3).
  assert.deepEqual(c.severity, { error: 1, warning: 1, info: 0 });
  assert.deepEqual(
    [...c.category.entries()],
    [["device", 1], ["audio", 1], ["stream", 0], ["system", 0], ["config", 0]],
  );
});

test("conditionLifecycles pairs interleaved keys independently", () => {
  const items = [
    notif({ id: 1, kind: "onset", key: "k1", uptimeMs: 0 }),
    notif({ id: 2, kind: "onset", key: "k2", uptimeMs: 60_000 }),
    notif({ id: 3, kind: "clear", key: "k1", uptimeMs: 120_000 }),
    notif({ id: 4, kind: "clear", key: "k2", uptimeMs: 300_000 }),
  ];
  const lc = conditionLifecycles(items);
  assert.deepEqual(lc.get(1), { state: "resolved", durationMs: 120_000 });
  assert.deepEqual(lc.get(3), { state: "resolved", durationMs: 120_000 });
  assert.deepEqual(lc.get(2), { state: "resolved", durationMs: 240_000 });
  assert.deepEqual(lc.get(4), { state: "resolved", durationMs: 240_000 });
});

test("conditionLifecycles pairs two cycles on one key separately", () => {
  const items = [
    notif({ id: 1, kind: "onset", key: "k", uptimeMs: 0 }),
    notif({ id: 2, kind: "clear", key: "k", uptimeMs: 180_000 }),
    notif({ id: 3, kind: "onset", key: "k", uptimeMs: 600_000 }),
    notif({ id: 4, kind: "clear", key: "k", uptimeMs: 900_000 }),
  ];
  const lc = conditionLifecycles(items);
  assert.deepEqual(lc.get(1), { state: "resolved", durationMs: 180_000 });
  assert.deepEqual(lc.get(2), { state: "resolved", durationMs: 180_000 });
  assert.deepEqual(lc.get(3), { state: "resolved", durationMs: 300_000 });
  assert.deepEqual(lc.get(4), { state: "resolved", durationMs: 300_000 });
});

test("conditionLifecycles clamps a clear stamped before its onset to zero", () => {
  const items = [
    notif({ id: 1, kind: "onset", key: "k", uptimeMs: 300_000 }),
    notif({ id: 2, kind: "clear", key: "k", uptimeMs: 0 }),
  ];
  assert.deepEqual(conditionLifecycles(items).get(2), { state: "resolved", durationMs: 0 });
});

test("conditionLifecycles reports null duration for a non-finite uptime", () => {
  const items = [
    notif({ id: 1, kind: "onset", key: "k", uptimeMs: Number.NaN }),
    notif({ id: 2, kind: "clear", key: "k", uptimeMs: 60_000 }),
  ];
  assert.deepEqual(conditionLifecycles(items).get(2), { state: "resolved", durationMs: null });
});

// The #88 regression: the server's wall clock stepped from the epoch to the real
// date between onset and clear (an RTC-less Pi syncing NTP), but the monotonic
// uptime shows two minutes passed, and that is what the duration must read.
test("conditionLifecycles ignores a wall-clock step between onset and clear", () => {
  const items = [
    notif({ id: 1, kind: "onset", key: "k", time: "1970-01-01T00:00:40Z", uptimeMs: 40_000 }),
    notif({ id: 2, kind: "clear", key: "k", time: "2026-09-22T10:00:00Z", uptimeMs: 160_000 }),
  ];
  assert.deepEqual(conditionLifecycles(items).get(2), { state: "resolved", durationMs: 120_000 });
});

test("conditionLifecycles ignores a keyless onset", () => {
  const lc = conditionLifecycles([notif({ id: 1, kind: "onset" })]);
  assert.equal(lc.has(1), false);
  assert.equal(lc.size, 0);
});

test("isFilterActive is true for a source-only or category-only filter", () => {
  const bySource = emptyFilter();
  bySource.source = "usbmic";
  assert.equal(isFilterActive(bySource), true);
  const byCategory = emptyFilter();
  byCategory.categories.add("device");
  assert.equal(isFilterActive(byCategory), true);
});

test("query matches the title alone", () => {
  const f = emptyFilter();
  f.query = "appliance";
  assert.deepEqual(filterEvents(sample, f).map((n) => n.id), [1]);
});

test("filterEvents returns newest first regardless of input order", () => {
  const shuffled = [1, 3, 0, 2].map((i) => at(sample, i));
  assert.deepEqual(filterEvents(shuffled, emptyFilter()).map((n) => n.id), [4, 3, 2, 1]);
});

test("formatDuration crosses unit boundaries cleanly", () => {
  assert.equal(formatDuration(59_999), "59s");
  assert.equal(formatDuration(60_000), "1m");
  assert.equal(formatDuration(3_600_000), "1h 00m");
  assert.equal(formatDuration(86_400_000), "1d 0h");
  assert.equal(formatDuration(Number.POSITIVE_INFINITY), "");
});

test("exportJSON leaves its input untouched and carries whole events", () => {
  const input = [at(sample, 1), at(sample, 0)];
  const out = JSON.parse(exportJSON(input, "boot-a", "2026-09-22T11:00:00Z")) as {
    events: Notification[];
  };
  // exportJSON sorts a copy, so the caller's array order is unchanged.
  assert.deepEqual(input.map((n) => n.id), [2, 1]);
  // Oldest first, and each entry is the whole event object (sample[1] has every
  // field populated, so it round-trips exactly) plus its anchored time.
  assert.deepEqual(out.events.map((n) => n.id), [1, 2]);
  assert.deepEqual(out.events[1], { ...sample[1], anchoredTime: null });
});

test("facetCounts appends an unknown category after the fixed order", () => {
  const c = facetCounts([notif({ id: 9, category: "future" as Notification["category"] })], emptyFilter());
  assert.deepEqual([...c.category.keys()], [...CATEGORIES, "future"]);
});

// logLayout: the log's day headers and rows as one keyed list.
const NOON = new Date(2026, 5, 10, 12, 0, 0).getTime();
// A local noon `days` calendar days before NOON (setDate keeps it noon across a
// DST change, which subtracting DAY_MS would not).
const noonMinus = (days: number): number => {
  const d = new Date(NOON);
  d.setDate(d.getDate() - days);
  return d.getTime();
};
type Row = { id: number; ms: number };
const rowAt = (id: number, days: number): Row => ({ id, ms: noonMinus(days) });
const layout = (rows: Row[]) => logLayout(rows, (r) => r.ms, NOON);

test("logLayout puts a day header before the first row of each day", () => {
  const out = layout([rowAt(3, 0), rowAt(2, 0), rowAt(1, 1)]);
  assert.deepEqual(
    out.map((i) => i.key),
    [`day:${dayKey(NOON)}|Today`, "row:3", "row:2", `day:${dayKey(noonMinus(1))}|Yesterday`, "row:1"],
  );
  assert.deepEqual(
    out.filter((i) => i.kind === "day").map((i) => (i.kind === "day" ? [i.label, i.repeat] : [])),
    [["Today", false], ["Yesterday", false]],
  );
});

test("logLayout heads rows with no known time with Unknown time", () => {
  const out = layout([{ id: 2, ms: NaN }, { id: 1, ms: NaN }]);
  assert.deepEqual(out.map((i) => i.key), ["day:|Unknown time", "row:2", "row:1"]);
  assert.deepEqual(out[0], { kind: "day", key: "day:|Unknown time", label: "Unknown time", repeat: false });
});

test("logLayout marks a repeated day label as a repeat with its own key", () => {
  // The clock stepped between re-syncs, so the same day appears in two runs.
  const out = layout([rowAt(4, 0), rowAt(3, 1), rowAt(2, 0), rowAt(1, 1)]);
  const days = out.flatMap((i) => (i.kind === "day" ? [i] : []));
  assert.deepEqual(days.map((d) => d.repeat), [false, false, true, true]);
  assert.equal(days[2]?.key, `day:${dayKey(NOON)}|Today@2`);
  assert.equal(days[3]?.key, `day:${dayKey(noonMinus(1))}|Yesterday@1`);
  assert.equal(new Set(out.map((i) => i.key)).size, out.length, "every key is unique");
});

test("logLayout gives the same keys for the same input, and an added row leaves the others' keys alone", () => {
  const rows = [rowAt(3, 0), rowAt(2, 0), rowAt(1, 1)];
  const before = layout(rows).map((i) => i.key);
  assert.deepEqual(layout(rows).map((i) => i.key), before);
  const after = layout([rowAt(4, 0), ...rows]).map((i) => i.key);
  assert.deepEqual(after, [before[0], "row:4", ...before.slice(1)]);
});

// Two earlier boots in the server's order, oldest first. The later boot's clock
// was never set, so its wall times are the older ones.
const earlier: PreviousNotification[] = [
  saved({ id: 1, bootId: "boot-1", time: "2026-09-10T01:00:00Z", uptimeMs: 0, kind: "onset", severity: "warning" }),
  saved({ id: 2, bootId: "boot-1", time: "2026-09-10T01:02:00Z", uptimeMs: 120_000, kind: "clear" }),
  saved({ id: 1, bootId: "boot-2", time: "1970-01-01T00:00:10Z", uptimeMs: 10_000, title: "Appliance started" }),
  saved({ id: 2, bootId: "boot-2", time: "1970-01-01T00:00:20Z", uptimeMs: 20_000, kind: "onset", severity: "error" }),
];

test("previousLayout groups by boot in the server's order, never by wall time", () => {
  const layout = previousLayout(earlier, emptyFilter());
  assert.deepEqual(layout.map((it) => it.key), [
    "session:boot-2",
    "row:boot-2:2",
    "row:boot-2:1",
    "session:boot-1",
    "row:boot-1:2",
    "row:boot-1:1",
  ]);
  assert.deepEqual(previousLayout([], emptyFilter()), []);
});

test("previousLayout drops a session the filter empties", () => {
  const f = emptyFilter();
  f.severities.add("warning");
  assert.deepEqual(previousLayout(earlier, f).map((it) => it.key), ["session:boot-1", "row:boot-1:1"]);
});

test("a search over saved entries, which have no message, matches title and source", () => {
  const f = emptyFilter();
  f.query = "undefined";
  assert.deepEqual(filterPrevious(earlier, f), []);
  f.query = "started";
  assert.deepEqual(filterPrevious(earlier, f), [at(earlier, 2)]);
});

test("previousLayout names a session whose time is not a date", () => {
  const head = at(previousLayout([saved({ id: 1, bootId: "boot-1", time: "never" })], emptyFilter()), 0);
  assert.equal(head.kind === "session" && head.label, "Session with last event at an unknown time");
});

test("filterPrevious keeps the order it is given", () => {
  const f = emptyFilter();
  f.severities.add("error");
  f.severities.add("warning");
  assert.deepEqual(filterPrevious(earlier, f), [at(earlier, 0), at(earlier, 3)]);
});

test("exportJSON lists saved events apart, with no anchored time", () => {
  const anchor = { browserMs: Date.parse("2026-09-22T12:00:00Z"), uptimeMs: 60_000 };
  const live = [notif({ id: 1, uptimeMs: 0 })];
  const out = JSON.parse(exportJSON(live, "boot-a", "2026-09-22T12:01:00Z", anchor, earlier)) as ExportedLog & { previousEvents: PreviousNotification[] };
  assert.equal(out.events.length, 1);
  assert.deepEqual(out.previousEvents.map((n) => `${n.bootId}:${n.id}`), ["boot-1:1", "boot-1:2", "boot-2:1", "boot-2:2"]);
  assert.equal(out.previousEvents.some((n) => "anchoredTime" in n), false);
  // With no history on offer the export keeps its earlier shape.
  assert.equal("previousEvents" in (JSON.parse(exportJSON(live, "boot-a", "2026-09-22T12:01:00Z", anchor)) as object), false);
});

test("retentionText claims memory only just when history is off", () => {
  assert.ok(retentionText(500, false, false).startsWith("Kept in memory only"));
  const waiting = retentionText(500, true, false);
  assert.equal(waiting.includes("memory only"), false);
  assert.ok(waiting.includes("not available right now"));
  assert.ok(retentionText(500, true, true).includes("listed under Previous Sessions"));
});
