// Developer checks of the process-only variables of the environment view
// (runtime/context.ts, hideProcessOnly). The gates are wl's
// TestHarnessEnvProcessOnly and cmd/windmill-lite's
// TestPluginProcessOnlyEnv, which run the stock client on the real
// harness; these pin the view's rules in one process. The tests run in
// order: the first one before any name is hidden.
//
// They run in a process of their own: processonly.test.ts runs this file
// with bun test, whose default pattern does not match its name. They start
// worker_threads Workers, which loads node:worker_threads, and on Bun 1.4.3
// that gives MessagePort an emitter's prototype below EventTarget's for the
// rest of the process: a native realm made later in a shared test process
// (native.test.ts) would take that MessagePort.

import { afterAll, expect, test } from "bun:test";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { hideProcessOnly, installEnvView, type InvocationContext, InvocationLog, InvocationResources, invocations, shadow } from "../runtime/context.ts";

process.env.WL_PO_TEST_HIDDEN = "process-hidden";
process.env.WL_PO_TEST_OWN = "process-own";
process.env.WL_PO_TEST_PLAIN = "process-plain";
installEnvView();

const bunWorker = globalThis.Worker;
const nodeWorker = require("node:worker_threads").Worker;

function context(env: Record<string, string>): InvocationContext {
  const e = Object.assign(Object.create(null), env);
  shadow(e);
  const resources = new InvocationResources();
  return { id: "i", run: "r", env: e, signal: new AbortController().signal, resources, work: resources, log: new InvocationLog() };
}

function inside<T>(env: Record<string, string>, fn: () => T): T {
  return invocations.run(context(env), fn);
}

/** What each path of the view shows of variable k, where it is called. */
function channels(k: string) {
  const pe = process.env as Record<string, string | undefined>;
  return {
    get: pe[k] ?? null,
    bunEnv: Bun.env[k] ?? null,
    metaEnv: import.meta.env[k] ?? null,
    in: k in pe,
    inBunEnv: k in Bun.env,
    keys: Object.keys(pe).includes(k),
    ownNames: Object.getOwnPropertyNames(pe).includes(k),
    reflectKeys: Reflect.ownKeys(pe).includes(k),
    spread: { ...pe }[k] ?? null,
    json: (JSON.parse(JSON.stringify(pe)) as Record<string, string>)[k] ?? null,
    descriptor: Object.getOwnPropertyDescriptor(pe, k)?.value ?? null,
  };
}

const absent = { get: null, bunEnv: null, metaEnv: null, in: false, inBunEnv: false, keys: false, ownNames: false, reflectKeys: false, spread: null, json: null, descriptor: null };
const present = (v: string) => ({ get: v, bunEnv: v, metaEnv: v, in: true, inBunEnv: true, keys: true, ownNames: true, reflectKeys: true, spread: v, json: v, descriptor: v });

test("without process-only names, an invocation reads the process's variables, and the Worker constructors are Bun's own", () => {
  hideProcessOnly([]);
  expect(inside({}, () => channels("WL_PO_TEST_HIDDEN"))).toEqual(present("process-hidden"));
  expect([globalThis.Worker === bunWorker, require("node:worker_threads").Worker === nodeWorker]).toEqual([true, true]);
});

test("a process-only name is absent on every path inside an invocation that has no value of its own, and reads as its own value where it has one", () => {
  hideProcessOnly(["WL_PO_TEST_HIDDEN", "WL_PO_TEST_OWN", "WL_PO_TEST_NOT_SET"]);
  expect(inside({}, () => channels("WL_PO_TEST_HIDDEN"))).toEqual(absent);
  expect(inside({}, () => channels("WL_PO_TEST_NOT_SET"))).toEqual(absent);
  expect(inside({ WL_PO_TEST_OWN: "invocation-own" }, () => channels("WL_PO_TEST_OWN"))).toEqual(present("invocation-own"));
  // An ordinary variable is unchanged.
  expect(inside({}, () => channels("WL_PO_TEST_PLAIN"))).toEqual(present("process-plain"));
  // Outside every invocation the process's values answer, through every
  // name, and the claimed ones are not the original object's own any more,
  // as for any claimed variable.
  const pe = process.env as Record<string, string | undefined>;
  expect([pe.WL_PO_TEST_HIDDEN, Bun.env.WL_PO_TEST_HIDDEN, import.meta.env.WL_PO_TEST_HIDDEN, "WL_PO_TEST_HIDDEN" in pe, Object.keys(pe).includes("WL_PO_TEST_HIDDEN")]).toEqual([
    "process-hidden",
    "process-hidden",
    "process-hidden",
    true,
    true,
  ]);
  expect([pe.WL_PO_TEST_OWN, Object.hasOwn(Bun.env, "WL_PO_TEST_HIDDEN"), Object.keys(Bun.env).includes("WL_PO_TEST_HIDDEN")]).toEqual(["process-own", false, false]);
});

test("an invocation's write and delete of a process-only name stay with it", () => {
  const written = inside({}, () => {
    process.env.WL_PO_TEST_HIDDEN = "written";
    const viaProcess = channels("WL_PO_TEST_HIDDEN");
    delete process.env.WL_PO_TEST_HIDDEN;
    return [viaProcess, channels("WL_PO_TEST_HIDDEN")];
  });
  expect(written).toEqual([present("written"), absent]);
  // A write through Bun.env's original object, as code the build does not
  // rewrite makes it, stays with the invocation too.
  expect(
    inside({}, () => {
      Bun.env.WL_PO_TEST_HIDDEN = "written-bun";
      return channels("WL_PO_TEST_HIDDEN");
    }),
  ).toEqual(present("written-bun"));
  expect(
    inside({ WL_PO_TEST_OWN: "invocation-own" }, () => {
      delete process.env.WL_PO_TEST_OWN;
      return channels("WL_PO_TEST_OWN");
    }),
  ).toEqual(absent);
  // The process and the next invocation are unchanged.
  expect([process.env.WL_PO_TEST_HIDDEN, process.env.WL_PO_TEST_OWN]).toEqual(["process-hidden", "process-own"]);
  expect(inside({}, () => channels("WL_PO_TEST_HIDDEN"))).toEqual(absent);
});

test("outside every invocation, a write and a delete reach the process's value, which invocations still do not see", () => {
  process.env.WL_PO_TEST_HIDDEN = "process-later";
  expect([process.env.WL_PO_TEST_HIDDEN, Bun.env.WL_PO_TEST_HIDDEN]).toEqual(["process-later", "process-later"]);
  expect(inside({}, () => channels("WL_PO_TEST_HIDDEN"))).toEqual(absent);
  delete process.env.WL_PO_TEST_HIDDEN;
  expect([process.env.WL_PO_TEST_HIDDEN, "WL_PO_TEST_HIDDEN" in process.env]).toEqual([undefined, false]);
  process.env.WL_PO_TEST_HIDDEN = "process-hidden";
  expect(inside({}, () => channels("WL_PO_TEST_HIDDEN"))).toEqual(absent);
});

const dir = mkdtempSync(join(tmpdir(), "wl-processonly-"));
afterAll(() => rmSync(dir, { recursive: true, force: true }));
const workerFile = join(dir, "worker.mjs");
writeFileSync(
  workerFile,
  `import { parentPort } from "node:worker_threads";
const names = ["WL_PO_TEST_HIDDEN", "WL_PO_TEST_OWN", "WL_PO_TEST_PLAIN", "WL_PO_TEST_GIVEN"];
const seen = Object.fromEntries(names.map((n) => [n, process.env[n] ?? null]));
if (parentPort) parentPort.postMessage(seen); else postMessage(seen);
`,
);

/** What a web Worker or a worker_threads Worker made with args saw. */
function webSeen(...args: unknown[]): Promise<unknown> {
  return new Promise((resolve, reject) => {
    const w = new (globalThis.Worker as unknown as new (...a: unknown[]) => Worker)(...args);
    w.onmessage = (e) => (resolve(e.data), w.terminate());
    w.onerror = reject;
  });
}

function nodeSeen(...args: unknown[]): Promise<unknown> {
  const { Worker: W } = require("node:worker_threads");
  return new Promise((resolve, reject) => {
    const w = new W(...args);
    w.once("message", (m: unknown) => (resolve(m), w.terminate()));
    w.once("error", reject);
  });
}

test("a web Worker that an invocation starts without env gets the invocation's view, a worker_threads one no process-only value, one given env keeps it, and the web wrapper is transparent", async () => {
  const W = globalThis.Worker;
  const N = require("node:worker_threads").Worker;
  // The web Worker is wrapped; worker_threads' Worker stays Bun's own.
  expect([W === bunWorker, N === nodeWorker, W.prototype === bunWorker.prototype, W.name]).toEqual([false, true, true, bunWorker.name]);
  const view = { WL_PO_TEST_HIDDEN: null, WL_PO_TEST_OWN: "invocation-own", WL_PO_TEST_PLAIN: "process-plain", WL_PO_TEST_GIVEN: null };
  // A worker_threads Worker copies what the original object holds: no
  // claimed variable, so no process-only value and not the invocation's.
  const copied = { WL_PO_TEST_HIDDEN: null, WL_PO_TEST_OWN: null, WL_PO_TEST_PLAIN: "process-plain", WL_PO_TEST_GIVEN: null };
  const given = { WL_PO_TEST_HIDDEN: null, WL_PO_TEST_OWN: null, WL_PO_TEST_PLAIN: null, WL_PO_TEST_GIVEN: "given" };
  const url = new URL(`file://${workerFile}`);
  const env = { WL_PO_TEST_OWN: "invocation-own" };
  const got = await inside(env, async () => [
    await webSeen(url),
    await webSeen(url, {}),
    await nodeSeen(workerFile),
    await nodeSeen(workerFile, { stdout: false }),
    await webSeen(url, { env: { WL_PO_TEST_GIVEN: "given" } }),
    await nodeSeen(workerFile, { env: { WL_PO_TEST_GIVEN: "given" } }),
  ]);
  expect(got).toEqual([view, view, copied, copied, given, given]);
  // Given process.env, a worker_threads Worker gets what the view
  // enumerates there: never the process's value of a process-only name.
  const viaProcessEnv = (await inside(env, () => nodeSeen(workerFile, { env: process.env }))) as Record<string, string | null>;
  expect([viaProcessEnv.WL_PO_TEST_HIDDEN, viaProcessEnv.WL_PO_TEST_OWN === "process-own"]).toEqual([null, false]);
  // The constructor that the prototype, and so every instance, names is
  // the wrapper for the web Worker, and Bun's own for worker_threads.
  expect([bunWorker.prototype.constructor === W, nodeWorker.prototype.constructor === nodeWorker]).toEqual([true, true]);
  const viaPrototype = await inside(env, async () => {
    const web = await new Promise((resolve, reject) => {
      const w = new (bunWorker.prototype.constructor as typeof Worker)(url);
      w.onmessage = (e) => (resolve(e.data), w.terminate());
      w.onerror = reject;
    });
    const node = await new Promise((resolve, reject) => {
      const w = new nodeWorker.prototype.constructor(workerFile);
      w.once("message", (m: unknown) => (resolve(m), w.terminate()));
      w.once("error", reject);
    });
    return [web, node];
  });
  expect(viaPrototype).toEqual([view, copied]);
  const web = inside(env, () => new W(url));
  expect(web instanceof bunWorker).toBe(true);
  web.terminate();
  // Outside every invocation the wrapper passes its arguments on.
  expect(await webSeen(url, { env: { WL_PO_TEST_GIVEN: "given" } })).toEqual(given);
});
