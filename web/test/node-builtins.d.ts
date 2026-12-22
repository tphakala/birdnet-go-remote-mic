// Minimal ambient declarations for the Node built-ins the tests use, covering
// only that surface. This keeps the test type check dependency-free (no
// @types/node): the file lives under web/test, so only test/tsconfig.json
// reads it, never the dist build.

declare module "node:test" {
  type TestFn = () => void | Promise<void>;
  function test(name: string, fn: TestFn): void;
  export default test;
  export { test };
}

declare module "node:assert/strict" {
  interface StrictAssert {
    (value: unknown, message?: string): asserts value;
    equal(actual: unknown, expected: unknown, message?: string): void;
    notEqual(actual: unknown, expected: unknown, message?: string): void;
    deepEqual(actual: unknown, expected: unknown, message?: string): void;
    ok(value: unknown, message?: string): asserts value;
    throws(fn: () => unknown, error?: new (...args: never[]) => Error, message?: string): void;
    rejects(promise: Promise<unknown>, error?: { name: string }, message?: string): Promise<void>;
    fail(message?: string): never;
  }
  const assert: StrictAssert;
  export default assert;
}

// process.env, for the tests that pin the time zone. Node re-reads TZ on
// assignment, which the Date getters see at once; an Intl formatter built
// before the assignment keeps the zone it was built in.
declare const process: { env: Record<string, string | undefined> };

declare module "node:fs" {
  export function readFileSync(path: string, encoding: "utf8"): string;
}

declare module "node:url" {
  export function fileURLToPath(url: string | URL): string;
}

// node:vm, for running a classic (non-module) browser script against stubbed
// globals with script semantics rather than as an ES module.
declare module "node:vm" {
  export class Script {
    constructor(code: string, options?: { filename?: string });
    runInNewContext(contextObject?: object): unknown;
  }
}
