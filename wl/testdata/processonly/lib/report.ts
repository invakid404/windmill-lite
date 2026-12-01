// A module of the codebase that the host contract does not list: each step
// bundle that imports it inlines its own copy, and its own copy of the stock
// windmill-client, which reads its base URL and token when the step's
// module loads. report() returns what the step sees of NAMES through every
// path that reads the environment: each value as its SHA-256, or null when
// the path shows none.
import * as cp from "node:child_process";
import { createHash } from "node:crypto";
import { writeFileSync } from "node:fs";
import { join } from "node:path";
import nodeProcess from "node:process";
import { pathToFileURL } from "node:url";
import { Worker as NodeWorker } from "node:worker_threads";
import * as wmill from "windmill-client";
import { dispatch, earlyWorkers } from "@lib/platform";

/** The variables that report() reads. */
export const NAMES = ["BASE_INTERNAL_URL", "WM_TOKEN", "WM_WORKSPACE", "WL_TEST_PLAIN"];

/** The SHA-256 of a value that a path shows, or null for none. */
export function hash(v: unknown): string | null {
  return v === undefined || v === null ? null : createHash("sha256").update(String(v)).digest("hex");
}

type Seen = Record<string, string | null>;

const pick = (read: (n: string) => unknown): Seen => Object.fromEntries(NAMES.map((n) => [n, hash(read(n))]));
const flags = (test: (n: string) => boolean) => Object.fromEntries(NAMES.map((n) => [n, test(n)]));

// What the step's own client took when its module loaded.
const loaded = { base: wmill.OpenAPI.BASE, token: hash(wmill.OpenAPI.TOKEN) };

/** What each path in the step's own process shows. import.meta.env is
 * there only in an ES module bundle: a CommonJS one has no import.meta. */
function inProcess() {
  const pe = process.env as Record<string, string | undefined>;
  const spread = { ...pe };
  const json = JSON.parse(JSON.stringify(pe)) as Record<string, string>;
  const meta = (import.meta as { env?: Record<string, string | undefined> }).env;
  return {
    get: pick((n) => pe[n]),
    descriptor: pick((n) => Object.getOwnPropertyDescriptor(pe, n)?.value),
    spread: pick((n) => spread[n]),
    json: pick((n) => json[n]),
    bunEnv: pick((n) => Bun.env[n]),
    ...(meta === undefined ? {} : { importMetaEnv: pick((n) => meta[n]) }),
    globalBunEnv: pick((n) => (globalThis as { Bun?: { env: Record<string, string | undefined> } })?.Bun?.env[n]),
    nodeProcessEnv: pick((n) => nodeProcess.env[n]),
    in: flags((n) => n in pe),
    inBunEnv: flags((n) => n in Bun.env),
    keys: flags((n) => Object.keys(pe).includes(n)),
    ownNames: flags((n) => Object.getOwnPropertyNames(pe).includes(n)),
  };
}

// A child prints, or sends over its IPC channel, the values of NAMES it
// started with; a worker posts them.
const childSource = `const o = Object.fromEntries(${JSON.stringify(NAMES)}.map((n) => [n, process.env[n] ?? null]));
if (process.send) process.send(o, () => process.disconnect());
else process.stdout.write(JSON.stringify(o));
`;
const workerSource = `import { parentPort } from "node:worker_threads";
const o = Object.fromEntries(${JSON.stringify(NAMES)}.map((n) => [n, process.env[n] ?? null]));
if (parentPort) parentPort.postMessage(o); else postMessage(o);
`;

/** What each way of starting a child process or a worker, without an
 * environment of its own, gives it, and what a worker_threads Worker given
 * process.env gets. Each child has exited, and each worker ended, before
 * it returns. */
async function started() {
  const id = process.env.WM_JOB_ID ?? "job";
  const child = join(process.cwd(), `child-${id}.cjs`);
  const worker = join(process.cwd(), `worker-${id}.mjs`);
  writeFileSync(child, childSource);
  writeFileSync(worker, workerSource);
  const bun = process.execPath;
  const text = (s: unknown) => pick((n) => (JSON.parse(String(s)) as Seen)[n]);
  const values = (o: unknown) => pick((n) => (o as Seen)[n]);
  const callback = (start: (done: (e: unknown, out: unknown) => void) => void) =>
    new Promise((resolve, reject) => start((e, out) => (e ? reject(e) : resolve(out))));
  const early = await earlyWorkers(worker);
  const webWorker = (W: unknown) =>
    new Promise((resolve, reject) => {
      const w = new (W as typeof Worker)(pathToFileURL(worker).href);
      w.onmessage = (e) => (resolve(e.data), w.terminate());
      w.onerror = reject;
    });
  const nodeWorker = (W: unknown, options?: object) =>
    new Promise((resolve, reject) => {
      const w = new (W as typeof NodeWorker)(worker, options);
      w.once("message", (m) => (resolve(m), w.terminate()));
      w.once("error", reject);
    });
  const out = (c: cp.ChildProcess) =>
    new Promise((resolve, reject) => {
      let s = "";
      c.stdout!.on("data", (d) => (s += d));
      c.on("error", reject);
      c.on("close", () => resolve(s));
    });
  return {
    execFileSync: text(cp.execFileSync(bun, [child])),
    execSync: text(cp.execSync(`"${bun}" "${child}"`)),
    spawnSync: text(cp.spawnSync(bun, [child]).stdout),
    execFile: text(await callback((done) => cp.execFile(bun, [child], (e, so) => done(e, so)))),
    exec: text(await callback((done) => cp.exec(`"${bun}" "${child}"`, (e, so) => done(e, so)))),
    spawn: text(await out(cp.spawn(bun, [child]))),
    fork: values(
      await new Promise((resolve, reject) => {
        let got: unknown;
        const c = cp.fork(child);
        c.on("message", (m) => (got = m));
        c.on("error", reject);
        c.on("exit", () => resolve(got));
      }),
    ),
    bunSpawn: text(await new Response(Bun.spawn([bun, child], { stdout: "pipe" }).stdout).text()),
    bunSpawnSync: text(Bun.spawnSync([bun, child]).stdout),
    bunShell: text(await Bun.$`${bun} ${child}`.text()),
    webWorker: values(await webWorker(Worker)),
    nodeWorker: values(await nodeWorker(NodeWorker)),
    nodeWorkerProcessEnv: values(await nodeWorker(NodeWorker, { env: process.env })),
    // Through each constructor that an instance's prototype names.
    webWorkerPrototype: values(await webWorker(Worker.prototype.constructor)),
    nodeWorkerPrototype: values(await nodeWorker(NodeWorker.prototype.constructor)),
    // Through the constructors that the host-provided module kept when it
    // loaded, at the process's start.
    earlyWebWorker: values(early.web),
    earlyNodeWorker: values(early.node),
  };
}

/** The step's report: what its own client took at load, what every path
 * shows, and what its own client and the host-provided module's client
 * answer. A call that fails reports its error's message. */
export async function report() {
  const attempt = async (f: () => Promise<unknown>) => {
    try {
      return { ok: await f() };
    } catch (e) {
      return { error: String((e as Error)?.message ?? e) };
    }
  };
  return {
    loaded,
    inProcess: inProcess(),
    started: await started(),
    ownVariable: await attempt(() => wmill.getVariable("f/app/setting")),
    ownResource: await attempt(() => wmill.getResource("f/app/remote")),
    dispatched: await attempt(() => dispatch("f/remote/job", { x: 1 })),
  };
}
