// Unit tests for the pure Notifications settings-card logic. Run with Node's
// built-in test runner (see the web:test task): no browser, no DOM, no
// dependencies.

import test from "node:test";
import assert from "node:assert/strict";

import {
  HistoryEdit,
  NOTIFY_FIELDS,
  buildNotificationsPatch,
  fieldForServerPath,
  parseThreshold,
  savedText,
  unparsedThresholds,
} from "../src/lib/notification-settings-core.ts";

test("NOTIFY_FIELDS covers the five audio and eight host thresholds with unique keys and paths", () => {
  assert.equal(NOTIFY_FIELDS.length, 13);
  assert.equal(NOTIFY_FIELDS.filter((f) => f.group === "audio").length, 5);
  assert.equal(NOTIFY_FIELDS.filter((f) => f.group === "host").length, 8);
  const keys = new Set(NOTIFY_FIELDS.map((f) => f.key));
  const paths = new Set(NOTIFY_FIELDS.map((f) => f.server));
  assert.equal(keys.size, 13, "field keys are unique");
  assert.equal(paths.size, 13, "server paths are unique");
  for (const f of NOTIFY_FIELDS) {
    assert.ok(f.min < f.max, `${f.key} min below max`);
    assert.ok(f.server.startsWith(`notifications.${f.group}.`), `${f.key} path in its group`);
  }
});

test("parseThreshold accepts whole numbers (including negative), rejects blank and non-integers", () => {
  assert.equal(parseThreshold("90"), 90);
  assert.equal(parseThreshold("  -60 "), -60);
  assert.equal(parseThreshold("0"), 0);
  assert.equal(parseThreshold(""), null);
  assert.equal(parseThreshold("   "), null);
  assert.equal(parseThreshold("12.5"), null);
  assert.equal(parseThreshold("abc"), null);
  assert.equal(parseThreshold("Infinity"), null);
});

test("buildNotificationsPatch nests parsed integers under audio and host with the enabled flag", () => {
  const values: Record<string, string> = {};
  for (const f of NOTIFY_FIELDS) values[f.key] = String(f.min);
  const patch = buildNotificationsPatch(false, true, values);
  assert.equal(patch.enabled, false);
  assert.equal(patch.history, true);
  assert.ok(patch.audio && patch.host);
  // Spot-check one field per group and confirm the value is a number, not a string.
  assert.equal(patch.audio?.quietDbfs, -99);
  assert.equal(patch.host?.cpuClearPercent, 1);
  assert.equal(typeof patch.host?.memFreeMiB, "number");
  // All thirteen fields are present when every box parses.
  assert.equal(Object.keys(patch.audio ?? {}).length, 5);
  assert.equal(Object.keys(patch.host ?? {}).length, 8);
});

test("buildNotificationsPatch omits a field whose box does not parse and drops an empty group", () => {
  const values: Record<string, string> = { cpuPercent: "95" };
  const patch = buildNotificationsPatch(true, null, values);
  assert.equal(patch.enabled, true);
  assert.equal(patch.audio, undefined, "no audio field parsed, so the sub-object is dropped");
  assert.deepEqual(patch.host, { cpuPercent: 95 });
});

test("buildNotificationsPatch sends history only when it changed, since a false deletes the saved events", () => {
  assert.equal("history" in buildNotificationsPatch(true, null, {}), false);
  assert.equal(buildNotificationsPatch(true, false, {}).history, false);
  assert.equal(buildNotificationsPatch(true, true, {}).history, true);
});

test("unparsedThresholds flags blank and non-integer boxes, in display order, and is empty when all parse", () => {
  const good: Record<string, string> = {};
  for (const f of NOTIFY_FIELDS) good[f.key] = String(f.min);
  assert.deepEqual(unparsedThresholds(good), [], "all valid -> no invalid keys");

  const bad = { ...good, quietDbfs: "", cpuPercent: "12.5", diskPercent: "abc" };
  // NOTIFY_FIELDS order is audio (quietDbfs first) then host (cpuPercent before
  // diskPercent), so the returned order is display order, which the caller uses
  // to focus the first offending input.
  assert.deepEqual(unparsedThresholds(bad), ["quietDbfs", "cpuPercent", "diskPercent"]);

  // A missing key (not in the map at all) is treated as unparsed, not skipped.
  const missing: Record<string, string> = { ...good };
  delete missing.memFreeMiB;
  assert.deepEqual(unparsedThresholds(missing), ["memFreeMiB"]);
});

test("fieldForServerPath resolves every catalogue path and the paired clear paths, null otherwise", () => {
  for (const f of NOTIFY_FIELDS) {
    assert.equal(fieldForServerPath(f.server)?.key, f.key);
  }
  // The "clear below onset" errors reuse the clear field's own path.
  assert.equal(fieldForServerPath("notifications.host.cpu_clear_percent")?.key, "cpuClearPercent");
  assert.equal(fieldForServerPath("notifications.host.temp_clear_celsius")?.key, "tempClearCelsius");
  assert.equal(fieldForServerPath("notifications.host.disk_clear_percent")?.key, "diskClearPercent");
  assert.equal(fieldForServerPath("notifications.audio.unknown"), null);
  assert.equal(fieldForServerPath("devices.0.name"), null);
});

test("temperature labels spell the unit as (°C), never (C)", () => {
  const labels = NOTIFY_FIELDS.filter((f) => f.key === "tempCelsius" || f.key === "tempClearCelsius").map((f) => f.label);
  assert.equal(labels.length, 2);
  for (const label of labels) {
    assert.ok(label.endsWith("(°C)"), label);
  }
});

// edited is a HistoryEdit whose form was filled with on and whose switch the
// operator then moved.
function edited(on: boolean): HistoryEdit {
  const e = new HistoryEdit();
  e.filled(on);
  e.touch();
  return e;
}

test("HistoryEdit sends a moved switch only when it differs from the appliance's setting", () => {
  assert.equal(edited(false).change(true), true);
  assert.equal(edited(true).change(false), false);
  // Moved and moved back.
  assert.equal(edited(false).change(false), null);
  assert.equal(edited(true).change(true), null);
});

test("HistoryEdit sends the opposite choice after an unanswered save, in both directions", () => {
  for (const first of [true, false]) {
    const e = edited(!first);
    e.unconfirmed(e.change(first));
    // A read while the form holds edits does not settle it.
    e.seen(!first);
    assert.equal(e.change(!first), !first);
    assert.equal(e.change(first), first);
    // Filling the form again does.
    e.filled(!first);
    assert.equal(e.change(!first), null);
  }
});

test("HistoryEdit leaves the setting out while the switch is untouched, whatever another client chose", () => {
  const e = new HistoryEdit();
  e.filled(false);
  e.seen(true);
  assert.equal(e.change(false), null);
  // An unanswered save of the thresholds alone changes nothing about that.
  e.unconfirmed(e.change(false));
  assert.equal(e.change(false), null);
});

test("HistoryEdit sends a chosen off after another client turned history on", () => {
  const e = edited(false);
  e.seen(true);
  assert.equal(e.change(false), false);
});

test("savedText reports a requested deletion, never a finished one", () => {
  assert.equal(savedText(null, false), "Notification settings applied.");
  assert.equal(savedText(true, false), "Notification settings applied.");
  assert.equal(savedText(false, false), "Notification settings applied. The appliance was asked to delete the saved events.");
  const restart = "Restart the appliance to finish applying the configuration.";
  assert.equal(savedText(null, true), `Notification settings saved. ${restart}`);
  assert.equal(savedText(true, true), `Notification settings saved. ${restart}`);
  assert.equal(
    savedText(false, true),
    `Notification settings saved. The appliance was asked to delete the saved events. ${restart}`,
  );
});
