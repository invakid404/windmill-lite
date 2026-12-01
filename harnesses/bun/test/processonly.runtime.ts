// Run by processonly.test.ts in a process of its own, with --process-only or
// without it: makes a spawned harness's Runtime, with processOnly as main.ts
// sets it from the flag, and with the flag hides a name as the welcome does
// (hideProcessOnly). Then it writes to the file that its last argument
// names what the global MessagePort and a native realm's MessagePort are:
// the own keys of each prototype of their chains, and whether each one's
// parent is its realm's EventTarget. Nothing here loads node:worker_threads.

import { writeFileSync } from "node:fs";
import { hideProcessOnly, type InvocationContext, InvocationResources } from "../runtime/context.ts";
import { Native } from "../runtime/native.ts";
import { Runtime } from "../runtime/runtime.ts";

const processOnly = process.argv.includes("--process-only");
const out = process.argv[process.argv.length - 1];
const bunWorker = globalThis.Worker;

new Runtime({ bundleDir: "/nonexistent", bundleDigest: "sha256:b", processOnly, transport: { write: (b) => b.length, end: () => {} }, exit: () => {} });
if (processOnly) hideProcessOnly(["WL_PO_TEST_HIDDEN"]);

/** The own keys of each prototype from proto up, in order. */
function chain(proto: object | null): string[][] {
  const keys: string[][] = [];
  for (let p = proto; p !== null; p = Object.getPrototypeOf(p)) keys.push(Reflect.ownKeys(p).map(String).sort());
  return keys;
}

// A native realm made now, after everything that the opt-in installs.
const native = new Native({ bundleDir: "/nonexistent", baseURL: () => undefined, onError: () => {}, onUntracked: () => {} });
native.capture();
const resources = new InvocationResources();
const ctx = { id: "i", run: "r", env: {}, signal: new AbortController().signal, resources } as InvocationContext;
const job = native.open({ id: "i", script: "s", entry: "main", args: {}, env: {}, resources }, { kind: "nativets", param: "P", preamble_at: 0, imports: [], links: [] }, ctx);
const g = job.g as Record<string, { prototype: object }>;
const { port1, port2 } = new MessageChannel();

writeFileSync(
  out,
  JSON.stringify({
    workerWrapped: globalThis.Worker !== bunWorker,
    global: chain(MessagePort.prototype),
    globalParent: Object.getPrototypeOf(MessagePort.prototype) === EventTarget.prototype,
    port: chain(Object.getPrototypeOf(port1)),
    realm: chain(g.MessagePort.prototype),
    realmParent: Object.getPrototypeOf(g.MessagePort.prototype) === g.EventTarget.prototype,
  }),
);
port1.close();
port2.close();
