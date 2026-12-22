// Checks on the .field-input rules in static/styles.css that no other test sees:
// that a select is not drawn with the browser's own look, and that no state of
// a field erases the arrow it draws instead.
// Run with node:test (see web:test).

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { group } from "./fixtures.ts";

const css = readFileSync(fileURLToPath(new URL("../static/styles.css", import.meta.url)), "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
// Every rule as its selector list and its declarations.
const rules = [...css.matchAll(/([^{}]+)\{([^{}]*)\}/g)].map((m) => ({ selector: group(m, 1).trim(), body: group(m, 2) }));

test("a select gives up the browser's look, which has its own height in Safari", () => {
  const body = rules.find((r) => r.selector === "select.field-input")?.body ?? "";
  assert.ok(/(?:^|[;\s])appearance:\s*none/.test(body));
});

test("no state of a field uses the background shorthand, which erases a select's arrow", () => {
  // The base rule is left out: select.field-input, after it, sets the arrow.
  const states = rules.filter((r) => /\.field-input(?![\w-]| option)/.test(r.selector) && r.selector !== ".field-input");
  assert.ok(states.some((r) => r.selector === ".form-field.invalid .field-input"), "the invalid state is found");
  assert.deepEqual(states.filter((r) => /(?:^|[;\s])background\s*:/.test(r.body)).map((r) => r.selector), []);
});
