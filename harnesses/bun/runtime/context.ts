// Per-invocation identity in a shared process (ADR 0004, WA-31): each
// invocation runs inside an AsyncLocalStorage context that holds its id,
// its run, its environment, its log and its abort signal. This module
// installs what reads that context:
//
// - the environment view, so that process.env, Bun.env and import.meta.env
//   answer from the current invocation first;
// - the fetch view: requests to the platform facade become platform frames
//   attributed to the invocation whose context made them, and every other
//   request it starts is aborted when it settles;
// - the timer fence: the setTimeout, setInterval and setImmediate handles
//   an invocation leaves pending are cleared when it settles (D9);
// - the log view: console and process.stdout/stderr writes go to the
//   invocation's log, and are dropped once it has settled;
// - child processes started without an environment get the invocation's,
//   and in a warm process each leads a process group, killed on a timeout,
//   a cancellation and at settlement (WR-55);
// - the process-level error handlers, which never exit;
// - the process.exit interception, which ends the invocation, not the
//   process (D11).
//
// Everything here is installed once per process, before any step module
// loads, because the stock client reads its configuration at import
// (WA-1) and a module evaluates inside its first invocation's context.

import { AsyncLocalStorage } from "node:async_hooks";
import { accessSync, constants, statSync } from "node:fs";
import { createRequire, syncBuiltinESMExports } from "node:module";
import { isAbsolute, join } from "node:path";

const require = createRequire(import.meta.url);

export type InvocationContext = {
  id: string;
  run: string;
  /** The invocation's environment: its own copy, so a step's writes stay
   * with it. A null-prototype object, so any variable name is a plain key. */
  env: Record<string, string>;
  /** Variables the step deleted: absent for it, whatever the process has. */
  unset?: Set<string>;
  signal: AbortSignal;
  /** What the invocation holds that its settlement must release, and
   * whether it has settled. */
  resources: InvocationResources;
  /** Where timers, fetch requests and child processes started in this
   * context register: the invocation's own resources, or undefined while
   * a step module evaluates, whose work belongs to the module (D1) and is
   * never fenced (ADR 0004, loading). */
  work: InvocationResources | undefined;
  /** The invocation's log (WR-20, WR-23). */
  log: InvocationLog;
  /** Latches text on the invocation's run (H5, wl.latch); throws once the
   * engine no longer waits for the invocation. */
  latch?: (text: string) => void;
  /** Asks the engine for bytes of the run's byte budget (wl.reserve);
   * undefined when the run has none, and a reservation then takes
   * nothing. */
  reserve?: (bytes: number) => Promise<void>;
  /** The invocation's own job ids, as its invoke frame set them
   * (jobIdsOf): a request to a foreign Windmill loses each link to one of
   * them (installFetch). A step's later writes to its environment do not
   * change them. */
  jobIds?: ReadonlySet<string>;
};

/** The variables of an invocation's environment whose values the stock
 * clients send as parent_job and root_job
 * ({@link https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-15 | WA-15}).
 * Only these count as the invocation's own job ids: another variable, such
 * as a dispatched script's WM_FLOW_JOB_ID, can hold a parent that its
 * dispatcher named, which a link to a real Windmill keeps unless its value
 * is one of these two. */
const JOB_ID_VARIABLES = ["WM_JOB_ID", "WM_ROOT_FLOW_JOB_ID"];

/** The non-empty values of WM_JOB_ID and WM_ROOT_FLOW_JOB_ID in env. */
export function jobIdsOf(env: Record<string, unknown>): ReadonlySet<string> {
  const ids = new Set<string>();
  for (const k of JOB_ID_VARIABLES) {
    const v = env[k];
    if (typeof v === "string" && v !== "") ids.add(v);
  }
  return ids;
}

/** The registry that work started in the caller's context registers in,
 * if any: none outside every invocation, in a process scope, or while a
 * step module evaluates. */
function workOf(): InvocationResources | undefined {
  return invocations.getStore()?.work;
}

/** The per-invocation registry of what an invocation started that can
 * outlive its entrypoint call, kept in its async-context store, so code
 * running in that context finds it with current() and nothing global is
 * keyed by invocation. The runtime settles it when it queues the frame
 * that settles the invocation (ADR 0004, settlement), or when its
 * connection ends and the invocation settles with the process.
 *
 * The settle-time fence (D9, decisions 2026-10-28) registers here: the
 * timer wrappers each pending setTimeout, setInterval and setImmediate
 * handle, the fetch view each request in flight, the child-process
 * wrappers each child still running, each with a release that clears or
 * aborts it (a child's group the engine kills, and a detached child is left
 * running, WR-55) and is unregistered when the resource ends on its own;
 * the log and platform
 * paths check settled. A child's process group can outlive the child, so
 * a child registers with a liveness check, which pending() consults.
 * Work started in a process scope (PROCESS_SCOPE) has no invocation, and
 * work a step module starts while it evaluates belongs to the module, so
 * neither registers here or is ever fenced. What pending() counts just
 * before settlement is the leak report: Bun's process._getActiveHandles()
 * lists nothing (1.4.3, as 1.3.10), so this registry is the only record of
 * what an invocation left behind. */
export class InvocationResources {
  /** Set once the invocation has settled; it never clears. */
  settled = false;
  private live = new Map<() => void, { kind: string; alive?: () => boolean }>();
  /** Kinds revoked before settlement (revoke): one registered later is
   * released at once. */
  private revoked = new Set<string>();

  /** Registers a resource of a kind ("timeout", "fetch" and the like) and
   * the release that revokes it. The returned function unregisters it,
   * for a resource that ended by itself. alive, if given, says whether the
   * resource still runs, for one whose end no event reports, such as a
   * child's process group; a resource it says has ended is dropped. After
   * settlement, or once its kind is revoked, the release runs at once,
   * since nothing may outlive it. */
  track(kind: string, release: () => void, alive?: () => boolean): () => void {
    if (this.settled || this.revoked.has(kind)) {
      release();
      return () => {};
    }
    // A function of its own, so one release can be tracked twice.
    const key = () => release();
    this.live.set(key, { kind, alive });
    return () => {
      this.live.delete(key);
    };
  }

  /** How many resources of each kind are registered now and still run, by
   * kind in sorted order: what the call would leave behind if it settled
   * now. */
  pending(): Record<string, number> {
    const counts: Record<string, number> = {};
    for (const [key, { kind, alive }] of this.live) {
      if (alive !== undefined && !alive()) {
        this.live.delete(key);
        continue;
      }
      counts[kind] = (counts[kind] ?? 0) + 1;
    }
    return Object.fromEntries(Object.entries(counts).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)));
  }

  /** Releases every resource of kind now, and any registered later, before
   * settlement: the runtime revokes "child" when it abandons an
   * invocation, whose children the engine kills (WR-55, WR-37), so they
   * are no longer counted. A release that throws is skipped. */
  revoke(kind: string) {
    this.revoked.add(kind);
    for (const [key, e] of this.live) {
      if (e.kind !== kind) continue;
      this.live.delete(key);
      try {
        key();
      } catch {
        // One failed release must not keep the others.
      }
    }
  }

  /** Marks the invocation settled and releases what it still held, once.
   * Returns how many resources of each kind were still registered: what
   * the call left behind (D9). A release that throws is skipped; the
   * others still run. */
  settle(): Record<string, number> {
    if (this.settled) return {};
    const left = this.pending();
    this.settled = true;
    const live = this.live;
    this.live = new Map();
    for (const release of live.keys()) {
      try {
        release();
      } catch {
        // One failed release must not keep the others.
      }
    }
    return left;
  }
}

/** How many characters of an invocation's log its WR-20 tail keeps. */
export const TAIL_LENGTH = 600;

/** One invocation's log: what it wrote through console, process.stdout
 * and process.stderr, merged line by line with empty lines dropped
 * (WR-23). Lines wait in a batch until the runtime takes them for a log
 * frame; the last TAIL_LENGTH characters stay for the tail of an escaped
 * outcome (WR-20). Once closed, at the invocation's settlement, every
 * write is dropped (the D9 fence). */
export class InvocationLog {
  closed = false;
  /** The Console that formats this invocation's console calls, made on
   * its first one, so counters, timers and groups are its own. It is typed
   * as an instance of node:console's Console constructor, which
   * `@types/node` 24 and later all declare; 24 exports no Console type. */
  console?: InstanceType<typeof import("node:console").Console>;
  private batch: string[] = [];
  private partial: Record<string, string> = {};
  private recent = "";

  /** onLines is called when a write leaves lines in an empty batch, so
   * the runtime can schedule a log frame. */
  constructor(private onLines: () => void = () => {}) {}

  /** Appends text written to a stream ("stdout" or "stderr"). A line ends
   * at a newline; text after the last one waits for the rest of its line,
   * or for take(true). */
  write(stream: string, text: string) {
    if (this.closed || text === "") return;
    const parts = ((this.partial[stream] ?? "") + text).split("\n");
    this.partial[stream] = parts.pop()!;
    this.add(parts);
  }

  /** Appends whole lines, as the runtime does for an error the process
   * would have printed on its way out. */
  lines(text: string) {
    if (!this.closed) this.add(text.split("\n"));
  }

  private add(lines: string[]) {
    const was = this.batch.length;
    for (const line of lines) {
      if (line === "") continue;
      this.batch.push(line);
      this.recent = (this.recent === "" ? line : this.recent + "\n" + line).slice(-4 * TAIL_LENGTH);
    }
    if (was === 0 && this.batch.length > 0) this.onLines();
  }

  /** Takes the lines waiting to be sent; with all, also each stream's
   * unfinished line, as a line of its own. */
  take(all = false): string[] {
    if (all) {
      const rest = Object.values(this.partial).filter((s) => s !== "");
      this.partial = {};
      this.add(rest);
    }
    const out = this.batch;
    this.batch = [];
    return out;
  }

  /** The last TAIL_LENGTH characters (code points) of the log so far. */
  tail(): string {
    const cps = Array.from(this.recent);
    return cps.length > TAIL_LENGTH ? cps.slice(-TAIL_LENGTH).join("") : this.recent;
  }

  /** Drops every later write. */
  close() {
    this.closed = true;
    this.batch = [];
    this.partial = {};
  }
}

/** Settles an invocation: the settle-time fence (D9). It marks the
 * invocation's registry settled and runs every release still pending,
 * once, so its pending timers are cleared, its requests aborted and its
 * children's groups released; then it closes the invocation's log, so its
 * later writes are dropped. It returns what the invocation still held, by
 * kind in sorted order (InvocationResources.settle): empty when it held
 * nothing, and empty on a second call, which changes nothing. Every
 * settlement of the runtime goes through it, and so does the test entry's
 * (host/testing.ts), so both fence an invocation with the same code. */
export function settleInvocation(inv: { resources: InvocationResources; log: InvocationLog }): Record<string, number> {
  const left = inv.resources.settle();
  inv.log.close();
  return left;
}

export const invocations = new AsyncLocalStorage<InvocationContext>();

/** The invocation whose context the caller runs in, if any. */
export function current(): InvocationContext | undefined {
  return invocations.getStore();
}

/** The key, on globalThis, of the process-scope API: what a pooled client
 * or a host-provided module uses to keep work it starts for the whole
 * process out of the invocation that happens to trigger it. A step module
 * evaluates inside its first invocation's context, and a pool's first
 * client is often created inside a step, so without it the pool's
 * maintenance timers would be that invocation's, and the settle-time
 * fence would clear them. Code that the harness does not bundle reaches it
 * through the symbol, as shims reach the host-provided modules:
 *
 *   const inProcess = globalThis[Symbol.for("windmill-lite.processScope")]?.capture() ?? ((f) => f());
 *   export function getClient() { return inProcess(() => pool.connect()); }
 *
 * The runtime publishes it before the bundle's host-provided modules load,
 * so a capture at load finds it. Loading outside every invocation is not
 * enough on its own: a function a module exports runs in its caller's
 * context, so a factory a step calls later must re-enter the captured
 * scope, as getClient does, for what it starts to belong to no invocation.
 */
export const PROCESS_SCOPE = Symbol.for("windmill-lite.processScope");

/** The process-scope API. */
export type ProcessScope = {
  /** Captures the caller's async context, with every store it holds but
   * the invocation's, and returns a function that runs a callback in it.
   * Timers, promises and handles the callback starts belong to no
   * invocation: they are never attributed to one, never fenced, and an
   * error they throw is unattributed (ADR 0004, the shared-process failure
   * model, item 3). Captured at load, it keeps a module's own context. */
  capture(): <R>(fn: (...args: any[]) => R, ...args: any[]) => R;
};

const processScope: ProcessScope = {
  capture() {
    return invocations.exit(() => AsyncLocalStorage.snapshot());
  },
};

/** Publishes the process-scope API on globalThis, before any step or
 * host-provided module loads. This module publishes it when it is
 * evaluated, so a host that imports the host SDK before the modules that
 * capture the scope gives them the API; the runtime calls it again, which
 * changes nothing. */
export function installProcessScope() {
  const g = globalThis as Record<symbol, unknown>;
  if (g[PROCESS_SCOPE] === undefined) {
    Object.defineProperty(g, PROCESS_SCOPE, { value: Object.freeze(processScope), enumerable: false });
  }
}

installProcessScope();

/** The step API (ADR 0008 H4 and H5): `wl` on globalThis,
 * which step code calls without importing anything, so a script that
 * guards it (`globalThis.wl?.latch(e)`) still runs on Windmill.
 *
 * - `wl.latch(error)` latches error on the step's run (H5): the run starts
 *   nothing more and ends latched with error's text (`<name>: <message>`
 *   for an Error), whatever the step then returns or throws.
 * - `wl.signal()` is the step's AbortSignal: it aborts, with the cancel's
 *   reason (`timeout`, `canceled`, `run_ended`), when the engine abandons
 *   the step: its timeout, the run's cancellation or deadlines (H4), or
 *   the run's end. A step that ties its I/O to it stops with the run.
 * - `wl.reserve(bytes)` reserves bytes, a positive integer, of the run's
 *   byte budget and the runtime's total, which the engine keeps across
 *   processes (ADR 0004 §Pooling). It resolves once they are reserved,
 *   and rejects with a RangeError when they do not fit. What a step
 *   reserves returns when its invocation settles. A run with neither a
 *   budget nor a total reserves nothing, and it resolves at once.
 *
 * All three throw a TypeError outside an open invocation (wl.reserve
 * rejects with it), so a host plugin's hook, which runs outside every
 * invocation, latches by throwing; an around wrapper runs inside its
 * step's invocation and may call them. A native step's realm (D5) has no
 * `wl`. */
export type StepAPI = {
  latch(error: unknown): void;
  signal(): AbortSignal;
  reserve(bytes: number): Promise<void>;
  /** The current run, as the host plugin sees it (ADR 0008 H11). */
  readonly run: { readonly data: unknown };
};

/** The run data that the host plugin's code reads as wl.run.data: the
 * runtime sets the run's cell around each call of a hook or an around
 * wrapper, and an around wrapper's next() leaves it, so the step and the
 * inner wrappers do not see the outer wrapper's. The cell is emptied when
 * the process drops the data, also for code that kept running. Outside
 * plugin code it holds nothing. */
export const pluginRun = new AsyncLocalStorage<{ data: unknown }>();

/** The current invocation, or a TypeError naming what needs one. */
function openInvocation(what: string): InvocationContext {
  const inv = invocations.getStore();
  if (inv === undefined || inv.resources.settled) throw new TypeError(`windmill-lite: ${what} needs an open invocation: call it from step code while the step runs`);
  return inv;
}

/** An error's text as a latch carries it. It never throws. */
function latchText(error: unknown): string {
  try {
    if (error instanceof Error) return `${error.name}: ${error.message}`;
    if (typeof error === "string") return error;
    return JSON.stringify(error) ?? String(error);
  } catch {
    return "(an error that cannot be printed)";
  }
}

const stepAPI: StepAPI = Object.freeze({
  latch(error: unknown) {
    const inv = openInvocation("wl.latch");
    if (error === undefined || error === null) throw new TypeError("windmill-lite: wl.latch needs the error to latch");
    if (inv.latch === undefined) throw new TypeError("windmill-lite: wl.latch needs an open invocation: call it from step code while the step runs");
    inv.latch(latchText(error));
  },
  signal() {
    return openInvocation("wl.signal").signal;
  },
  async reserve(bytes: number) {
    const inv = openInvocation("wl.reserve");
    if (!Number.isSafeInteger(bytes) || bytes <= 0) throw new TypeError(`windmill-lite: wl.reserve needs a positive integer of bytes, not ${String(bytes)}`);
    if (inv.reserve !== undefined) await inv.reserve(bytes);
  },
  run: Object.freeze({
    /** The run's data, frozen, in the host plugin's hooks and around
     * wrappers until the run has settled; undefined for a run without
     * data and outside plugin code, in step code too. */
    get data(): unknown {
      return pluginRun.getStore()?.data;
    },
  }),
});

/** Publishes the step API as globalThis.wl, before any step module loads;
 * a step cannot replace it for the steps that share its process. */
export function installStepAPI() {
  if (!Object.hasOwn(globalThis, "wl")) Object.defineProperty(globalThis, "wl", { value: stepAPI, enumerable: false });
}

/** ABSENT: the current invocation deleted the variable. */
const ABSENT = Symbol("absent");

/** The names of the process's variables that belong to it alone, which
 * the welcome named (hideProcessOnly). */
const processOnly = new Set<string>();

/** The current invocation's say on variable k: its value, ABSENT, or
 * undefined when it has none and the process environment answers. A
 * process-only variable that the invocation has no value of its own for is
 * ABSENT. */
function ownVar(k: string | symbol): string | typeof ABSENT | undefined {
  const c = invocations.getStore();
  if (c === undefined || typeof k !== "string") return undefined;
  if (Object.hasOwn(c.env, k)) return c.env[k];
  return c.unset?.has(k) || processOnly.has(k) ? ABSENT : undefined;
}

/** A read through the view: the invocation's value, else the process's. */
function read(k: string | symbol, fallback: () => unknown): unknown {
  const v = ownVar(k);
  if (v === ABSENT) return undefined;
  return v !== undefined ? v : fallback();
}

// process.env, Bun.env and import.meta.env start out as one object.
const real = process.env as Record<string, string | undefined>;
const realProto: object | null = Object.getPrototypeOf(real);
let envInstalled = false;
/** The prototype installEnvView gives the original object (path 2). */
let envTrap: object | null = realProto;
/** Variables some invocation has had a say on (shadow): the original
 * object never holds one as its own property again. */
const claimed = new Set<string>();
/** The process's values of the claimed variables it has (path 3). */
const moved = new Map<string, string>();

/** Installs the environment view. Three paths read the environment, and
 * each is made to see the current invocation's variables first:
 *
 * 1. process.env is replaced by a Proxy over the process environment.
 *    Bun 1.4.3 lets it be assigned, but Bun.env and import.meta.env keep
 *    pointing at the original object, and neither Bun.env nor the global
 *    Bun can be redefined.
 * 2. That original object accepts a new prototype: a read of a variable
 *    the object does not hold falls through to it, and it answers from
 *    the current invocation. This reaches code that reads Bun.env or
 *    import.meta.env at run time, bundled or not.
 * 3. A variable the process has as its own property would hide that
 *    prototype, and Bun 1.4.3 takes only data properties there, so
 *    shadow() moves each one an invocation has a say on into the view's
 *    own store (moved), which path 2 answers from when the current
 *    invocation has nothing of its own.
 *
 * Outside any invocation every path reads the process environment, so a
 * host's own code sees no change. Writes and deletes through process.env
 * inside an invocation go to its own copy and never reach the process
 * environment; the first write or delete of a variable the process has
 * moves it, so Bun.env and import.meta.env answer with the invocation's
 * value too. Enumerating process.env lists the invocation's view, and so
 * does a child process started without an environment
 * (installChildProcesses). Enumerating Bun.env, or asking it for an own
 * property, sees only what the original object holds: the process's
 * variables that no invocation has claimed.
 *
 * Writes through the original object itself (Bun.env.X = … in code the
 * build does not rewrite, such as an unbundled dependency) are isolated
 * too: one of a variable the object does not hold, moved or not, reaches
 * the prototype's set trap, which keeps it in the invocation's copy. Two
 * remain outside the view, because Bun's object cannot trap them: a
 * delete through it, which removes a variable no invocation has claimed
 * from the process and does nothing to a claimed one, and a write of a
 * variable the process has that no invocation has claimed yet. */
export function installEnvView() {
  if (envInstalled) return;
  envInstalled = true;
  const view = new Proxy(real, {
    get(t, k) {
      return read(k, () => Reflect.get(t, k));
    },
    has(t, k) {
      const v = ownVar(k);
      return v === ABSENT ? false : v !== undefined || Reflect.has(t, k);
    },
    set(t, k, v) {
      const c = invocations.getStore();
      if (c && typeof k === "string") {
        c.env[k] = envString(v);
        c.unset?.delete(k);
        // Bun.env reads a variable the process has as its own property:
        // move it, so it answers with the written value there too.
        shadow({ [k]: "" });
        return true;
      }
      if (typeof k !== "string") return Reflect.set(t, k, v);
      writeProcess(k, v);
      return true;
    },
    deleteProperty(t, k) {
      const c = invocations.getStore();
      if (c && typeof k === "string") {
        delete c.env[k];
        (c.unset ??= new Set()).add(k);
        // Bun.env reads a variable the process has as its own property:
        // move it, so it is gone for this invocation there too.
        shadow({ [k]: "" });
        return true;
      }
      if (typeof k === "string" && claimed.has(k)) {
        moved.delete(k);
        return true;
      }
      return Reflect.deleteProperty(t, k);
    },
    ownKeys(t) {
      const keys = new Set([...Reflect.ownKeys(t), ...moved.keys()]);
      const c = invocations.getStore();
      if (c) {
        for (const k of c.unset ?? []) keys.delete(k);
        for (const k of processOnly) keys.delete(k);
        for (const k of Object.keys(c.env)) keys.add(k);
      }
      return [...keys];
    },
    getOwnPropertyDescriptor(t, k) {
      const v = ownVar(k);
      if (v === ABSENT) return undefined;
      const value = v ?? (typeof k === "string" ? moved.get(k) : undefined);
      if (value !== undefined) return { value, writable: true, enumerable: true, configurable: true };
      return Reflect.getOwnPropertyDescriptor(t, k);
    },
  });
  (process as { env: unknown }).env = view;
  envTrap = new Proxy(realProto ?? Object.prototype, {
    get(t, k, receiver) {
      return read(k, () => (typeof k === "string" && moved.has(k) ? moved.get(k) : Reflect.get(t, k, receiver)));
    },
    has(t, k) {
      const v = ownVar(k);
      return v === ABSENT ? false : v !== undefined || (typeof k === "string" && moved.has(k)) || Reflect.has(t, k);
    },
    // A write of a variable the original object does not hold as its own
    // property walks up to here: inside an invocation it goes to the
    // invocation's copy, outside it becomes the process's. Bun 1.4.3's
    // object walks a write back to this prototype for as long as it does
    // not hold the variable, so the trap never writes into it directly.
    set(t, k, v, receiver) {
      if (receiver !== real) return Reflect.set(t, k, v, receiver);
      const c = invocations.getStore();
      if (c && typeof k === "string") {
        c.env[k] = envString(v);
        c.unset?.delete(k);
        claimed.add(k);
        return true;
      }
      if (typeof k !== "string") return writeOwn(k, envString(v));
      writeProcess(k, v);
      return true;
    },
  });
  Object.setPrototypeOf(real, envTrap);
}

/** A value as the environment keeps it: its string, converted as Bun's
 * object converts it, so a symbol throws a TypeError, as there (String()
 * would accept one). The conversion can run the caller's code, which can
 * claim a variable or write the environment, so every write converts
 * first and decides where the value goes only afterwards. */
function envString(v: unknown): string {
  return `${v}`;
}

/** Writes the process's value of variable k, outside every invocation:
 * the moved value if an invocation has claimed k, else an own property of
 * the original object. The value is converted before the choice, since
 * the conversion may claim k. */
function writeProcess(k: string, v: unknown) {
  const value = envString(v);
  if (claimed.has(k)) moved.set(k, value);
  else writeOwn(k, value);
}

/** Writes k on the original object with path 2's prototype swapped out,
 * so that Bun 1.4.3's object, which walks a write of a key it does not
 * hold to its prototype, cannot reach the trap again. The value is a
 * string already, so no code of the caller's runs while the trap is out. */
function writeOwn(k: string | symbol, value: string): boolean {
  Object.setPrototypeOf(real, realProto);
  try {
    return Reflect.set(real, k, value);
  } finally {
    Object.setPrototypeOf(real, envTrap);
  }
}

/** Hides each of names, the process's variables that belong to it alone
 * (the welcome's process_only_env), from every invocation that has no value
 * of its own for it, on every path of the view (installEnvView): a read
 * answers undefined, a test of its presence false, and an enumeration, a
 * spread of process.env and the environment of a child process or a worker
 * that the invocation starts without one (envSnapshot) leave it out. A
 * value that the invocation has, from its invoke frame or its own write,
 * reads as usual, and its delete makes it absent, as for any variable.
 * Outside every invocation nothing changes: each one is claimed (shadow),
 * so code there reads, writes and deletes the process's value, as for any
 * claimed variable. The runtime calls it on the welcome, before any
 * invocation. The first names also install the Worker wrappers
 * (installWorkers), when the runtime has not installed them already; with
 * none, the Worker constructors stay Bun's own. */
export function hideProcessOnly(names: readonly string[]) {
  if (names.length === 0) return;
  shadow(Object.fromEntries(names.map((k) => [k, ""])));
  for (const k of names) processOnly.add(k);
  installWorkers();
}

let workersInstalled = false;

/** Wraps the web Worker and node:worker_threads' Worker so that a worker
 * that an invocation starts without an env option gets the invocation's
 * view (envSnapshot), as a child process does (installChildProcesses). One
 * started with env keeps it, and one started outside every invocation is
 * unchanged. On Bun 1.4.3 a web Worker started without env gets the
 * environment the process started with, process-only variables included,
 * and a worker_threads one gets only the variables that the original
 * object holds, which no claimed variable is.
 *
 * The runtime installs them when it is made with processOnly (the engine
 * passed --process-only), before any module of the bundle loads: Bun 1.4.3
 * fixes the named exports of a built-in module when an ES module first
 * imports them, and a host-provided module or the plugin can keep a Worker
 * constructor from its load. It installs them after the native realms take
 * the web APIs (Native.capture): loading node:worker_threads, which this
 * does, gives Bun 1.4.3's MessagePort an emitter's prototype below
 * EventTarget's. Without process-only variables nothing installs them, and
 * both constructors stay Bun's own.
 *
 * Each wrapper is a Proxy of the constructor that changes only the
 * arguments of a call inside an invocation, so instanceof, the prototype,
 * the static members and subclasses keep working. The global Worker is
 * replaced, and so is the Worker of the node:worker_threads module object,
 * which require() and every import then return. The prototype's
 * constructor, which every instance's constructor is, becomes the wrapper
 * too, so that it leads to no unwrapped constructor. */
export function installWorkers() {
  if (workersInstalled) return;
  workersInstalled = true;
  const wrap = (base: unknown): unknown => {
    if (typeof base !== "function") return base;
    const proxy: unknown = new Proxy(base, {
      construct(target, args, newTarget) {
        return Reflect.construct(target, workerArgs(args), newTarget === proxy ? target : newTarget);
      },
    });
    const prototype = (base as { prototype?: object }).prototype;
    const own = prototype ? Object.getOwnPropertyDescriptor(prototype, "constructor") : undefined;
    if (prototype && own?.value === base && own.configurable) Object.defineProperty(prototype, "constructor", { ...own, value: proxy });
    return proxy;
  };
  const g = globalThis as { Worker?: unknown };
  g.Worker = wrap(g.Worker);
  const wt = require("node:worker_threads") as { Worker?: unknown };
  wt.Worker = wrap(wt.Worker);
}

/** The arguments of a Worker constructor, inside an invocation, with its
 * options, the second argument, given the invocation's view as env when
 * they have none. */
function workerArgs(args: unknown[]): unknown[] {
  if (invocations.getStore() === undefined) return args;
  const o = args[1];
  if (o === undefined || o === null) return [args[0], { env: envSnapshot() }, ...args.slice(2)];
  if (typeof o === "object" && (o as { env?: unknown }).env === undefined) return [args[0], { ...o, env: envSnapshot() }, ...args.slice(2)];
  return args;
}

/** Claims each variable of env for the view: each one the original object
 * holds as its own property moves into the view's store, so that path 2
 * answers it from the current invocation first (path 3 of
 * installEnvView). A claimed variable stays claimed. Before the view is
 * installed it does nothing, since nothing would answer a moved variable. */
export function shadow(env: Record<string, string>) {
  if (!envInstalled) return;
  for (const k of Object.keys(env)) {
    if (claimed.has(k)) continue;
    claimed.add(k);
    if (!Object.hasOwn(real, k)) continue;
    const v = real[k];
    if (v !== undefined) moved.set(k, v);
    delete real[k];
  }
}

export type PlatformCall = {
  inv: string;
  method: string;
  url: string;
  headers: Record<string, string>;
  body?: Uint8Array;
};

export type PlatformAnswer = { status: number; headers: Record<string, string>; body?: Uint8Array<ArrayBuffer> };

/** Request's constructor with any input that fetch takes. Bun's Request
 * takes a URL, which it reads as its string, but Bun's type declarations
 * without the DOM library list only a string, a Request and an object
 * with a url, and no union of them. */
export type RequestOf = new (input: string | URL | Request, init?: RequestInit) => Request;

// The process-wide hooks are installed once and route to the runtime that
// installed them last, so a host that reconnects counts its errors and
// sends its facade calls on its current connection.
let fetchRoute:
  | {
      origin: () => string | undefined;
      call: (c: PlatformCall, signal: AbortSignal) => Promise<PlatformAnswer>;
      foreign: () => ReadonlySet<string>;
    }
  | undefined;
let errorRoute: ((kind: string, e: unknown, promise?: unknown) => void) | undefined;
// The fetch view that installFetch installed first.
let fetchView: typeof fetch | undefined;
// Whether this process has loaded a bundle's own host plugin (the host SDK
// notes it, noteBundledPlugin). Such a plugin may wrap globalThis.fetch,
// and the wrapper outlives its connection.
let bundledPluginLoaded = false;

/** Notes that this process loads a bundle's own host plugin: from then on,
 * installFetch gives a later runtime the fetch view it installed first,
 * not globalThis.fetch, so a wrapper the plugin installs never reaches a
 * later connection's native realms. */
export function noteBundledPlugin(): void {
  bundledPluginLoaded = true;
}

/** The reason a request an invocation left in flight is aborted with when
 * it settles: an AbortError, as for any aborted fetch. */
function settledAbort(): DOMException {
  return new DOMException("windmill-lite: the invocation has settled, so its request was aborted", "AbortError");
}

/** Wraps globalThis.fetch, before any step module loads: the fetch view.
 *
 * - A request to the facade origin becomes a platform call attributed to
 *   the invocation whose context made it. The caller is identified by its
 *   context, never by the token it sends, which the stock client captured
 *   at import (WA-31). One made after its invocation settled is refused
 *   with a TypeError (the D9 fence), as is one outside every invocation.
 * - Any other request passes through, with a signal of the fence's added
 *   to its own when an invocation starts it: it is registered as "fetch"
 *   until it fails or there is positive evidence that its response
 *   body's transfer has ended (observeTransfer), and aborted with an
 *   AbortError if the invocation settles first, which also fails a body
 *   still being read. The response is Bun's own.
 * - A request made in an invocation's context to one of the foreign
 *   origins, real Windmill instances, loses the links to the invocation's
 *   own job ids first (withoutLocalLinks): those ids name no job there
 *   (ADR 0007, async dispatch).
 *
 * origin() and foreign() are read per call, because the welcome names the
 * facade and the foreign origins after this is installed. It returns the
 * fetch that the runtime's native realms take: the view, when it installs
 * it. A later call, from a host that reconnects, returns globalThis.fetch
 * as it is then, a host's own replacement included, unless the process has
 * loaded a bundle's own plugin (noteBundledPlugin): then it returns the
 * view again. */
export function installFetch(
  origin: () => string | undefined,
  call: (c: PlatformCall, signal: AbortSignal) => Promise<PlatformAnswer>,
  foreign: () => ReadonlySet<string> = () => NO_ORIGINS,
): typeof fetch {
  fetchRoute = { origin, call, foreign };
  if (fetchView !== undefined) return bundledPluginLoaded ? fetchView : globalThis.fetch;
  const inner = globalThis.fetch;
  const wrapped = async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const route = fetchRoute!;
    const facade = route.origin();
    const inv = invocations.getStore();
    const own = init?.signal ?? (input instanceof Request ? input.signal : undefined);
    if (facade === undefined || originOf(input) !== facade) {
      if (inv?.jobIds !== undefined) input = withoutLocalLinks(input, route.foreign(), inv.jobIds) ?? input;
      const work = inv?.work;
      if (work === undefined) return inner(input, init);
      const fence = new AbortController();
      const done = work.track("fetch", () => fence.abort(settledAbort()));
      let res: Response;
      try {
        res = await inner(input, { ...init, signal: own ? AbortSignal.any([own, fence.signal]) : fence.signal });
      } catch (e) {
        done();
        throw e;
      }
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      return observeTransfer(res, method, done);
    }
    if (inv === undefined) throw new TypeError("windmill-lite: a platform call outside any invocation cannot be attributed");
    if (inv.resources.settled) throw new TypeError("windmill-lite: the invocation has settled, so its platform calls are refused");
    const req = new (Request as RequestOf)(input, init);
    req.signal.throwIfAborted();
    // Bodies travel as bytes, so binary uploads and downloads stay exact.
    const body = req.method === "GET" || req.method === "HEAD" ? undefined : new Uint8Array(await req.arrayBuffer());
    const fence = new AbortController();
    const done = inv.work?.track("fetch", () => fence.abort(settledAbort()));
    try {
      const signal = AbortSignal.any([req.signal, fence.signal]);
      const a = await route.call({ inv: inv.id, method: req.method, url: req.url, headers: Object.fromEntries(req.headers), body }, signal);
      // The status line's reason phrase, as the facade's TCP transport
      // sends it, so that both transports give a client the same response
      // (WA-30/a; an ApiError carries it as statusText, WA-41/a). The answer
      // to HEAD, and one with a null-body status, has no body, as over TCP;
      // a Response with such a status cannot be built with one.
      const answer = req.method === "HEAD" || NO_BODY.has(a.status) ? null : (a.body ?? null);
      return new Response(answer, { status: a.status, statusText: REASON[a.status] ?? "", headers: a.headers });
    } finally {
      done?.();
    }
  };
  fetchView = Object.assign(wrapped, { preconnect: inner.preconnect }) as typeof fetch;
  globalThis.fetch = fetchView;
  return fetchView;
}

/** The reason phrases Go's net/http writes on a status line
 * (http.StatusText), which the facade's TCP transport sends. */
const REASON: Record<number, string> = {
  100: "Continue", 101: "Switching Protocols", 102: "Processing", 103: "Early Hints",
  200: "OK", 201: "Created", 202: "Accepted", 203: "Non-Authoritative Information", 204: "No Content",
  205: "Reset Content", 206: "Partial Content", 207: "Multi-Status", 208: "Already Reported", 226: "IM Used",
  300: "Multiple Choices", 301: "Moved Permanently", 302: "Found", 303: "See Other", 304: "Not Modified",
  305: "Use Proxy", 307: "Temporary Redirect", 308: "Permanent Redirect",
  400: "Bad Request", 401: "Unauthorized", 402: "Payment Required", 403: "Forbidden", 404: "Not Found",
  405: "Method Not Allowed", 406: "Not Acceptable", 407: "Proxy Authentication Required", 408: "Request Timeout",
  409: "Conflict", 410: "Gone", 411: "Length Required", 412: "Precondition Failed", 413: "Request Entity Too Large",
  414: "Request URI Too Long", 415: "Unsupported Media Type", 416: "Requested Range Not Satisfiable",
  417: "Expectation Failed", 418: "I'm a teapot", 421: "Misdirected Request", 422: "Unprocessable Entity",
  423: "Locked", 424: "Failed Dependency", 425: "Too Early", 426: "Upgrade Required", 428: "Precondition Required",
  429: "Too Many Requests", 431: "Request Header Fields Too Large", 451: "Unavailable For Legal Reasons",
  500: "Internal Server Error", 501: "Not Implemented", 502: "Bad Gateway", 503: "Service Unavailable",
  504: "Gateway Timeout", 505: "HTTP Version Not Supported", 506: "Variant Also Negotiates",
  507: "Insufficient Storage", 508: "Loop Detected", 510: "Not Extended", 511: "Network Authentication Required",
};

/** Statuses whose responses have no body, whatever Bun gives them. */
const NO_BODY = new Set([204, 205, 304]);
const BODY_METHODS = ["arrayBuffer", "blob", "bytes", "formData", "json", "text"] as const;
const nativeBody = Object.getOwnPropertyDescriptor(Response.prototype, "body")!.get!;

/** res, the native response, with done called once there is positive
 * evidence that its body's transfer has ended: a reading method (text,
 * json, arrayBuffer, bytes, blob, formData) of the response, or of a clone
 * made while the body was unused, that was the call that consumed the
 * body and fulfilled. Such a read fulfils only once the source has
 * reached its end. Bun marks a body used as soon as a read starts, a
 * reader is taken, it is canceled, teed or piped, so a call on a body
 * already used, which fails or reads nothing, is no evidence. Nothing
 * else is either: no stream, reader or pipe event, no rejection, no
 * cancellation. A request whose body is read any other way (a reader, a
 * pipe, a tee, Bun's own helpers), whose read fails, or that is never
 * read, stays registered until settlement, which counts it and aborts
 * what, if anything, is still arriving: the count may be too high, never
 * too low. A response with no body, a 204, 205 or 304, or the answer to a
 * HEAD request, is done at once.
 *
 * Nothing of the response is replaced: its body, its stream and the
 * stream's readers and pipes are Bun's own. The reading methods and clone
 * are own properties that call the native ones; a reading method returns
 * the native promise's continuation, so a rejection reaches the step
 * unchanged, unhandled if the step leaves it so. */
function observeTransfer(res: Response, method: string, done: () => void): Response {
  if (nativeBody.call(res) === null || NO_BODY.has(res.status) || method.toUpperCase() === "HEAD") {
    done();
    return res;
  }
  let ended = false;
  observeReads(res, () => {
    if (ended) return;
    ended = true;
    done();
  });
  return res;
}

/** Puts the observing reading methods and clone on res. Each acts on the
 * evidence only when called on res itself: borrowed for another receiver
 * (res.text.call(other)), it calls the native method on that receiver and
 * leaves res's registration alone, since the other body's end says
 * nothing of res's source; likewise only res's own clone is observed. */
function observeReads(res: Response, end: () => void) {
  const r = res as unknown as Record<string, TimerFn>;
  for (const m of BODY_METHODS) {
    const real = r[m];
    if (typeof real !== "function") continue;
    Object.defineProperty(res, m, {
      configurable: true,
      writable: true,
      value: function (this: Response, ...args: unknown[]) {
        const consuming = this === res && !this.bodyUsed;
        const p = real.apply(this, args) as Promise<unknown>;
        if (!consuming) return p;
        return p.then((v) => {
          end();
          return v;
        });
      },
    });
  }
  const clone = r.clone;
  Object.defineProperty(res, "clone", {
    configurable: true,
    writable: true,
    value: function (this: Response) {
      // A clone of a used body reads what is left of it, which says
      // nothing of the source.
      const unused = this === res && !this.bodyUsed;
      const c = clone.call(this) as Response;
      if (unused) observeReads(c, end);
      return c;
    },
  });
}

const NO_ORIGINS: ReadonlySet<string> = new Set();

/** The origins of a welcome's foreign_windmill_origins, as the URL parser
 * that reads a request's URL gives them, so that the two compare equal:
 * the engine sends each in one form, but leaves an internationalised name
 * such as bücher.example as it is, and this parser gives
 * xn--bcher-kva.example. A value that this parser refuses, or that is not
 * an http or https URL, is left out, and dropped is called with its index:
 * no request URL can have a host that the parser refuses, so it names no
 * origin that a request can go to. */
export function foreignOrigins(list: readonly string[], dropped: (index: number) => void = () => {}): Set<string> {
  const out = new Set<string>();
  list.forEach((o, i) => {
    let u: URL;
    try {
      u = new URL(o);
    } catch {
      dropped(i);
      return;
    }
    if (u.protocol !== "http:" && u.protocol !== "https:") dropped(i);
    else out.add(u.origin);
  });
  return out;
}

/** The path of Windmill's API under which the stock clients dispatch a
 * script or a flow, with parent_job and root_job in the query
 * ({@link https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-15 | WA-15}). */
const DISPATCH_PATH = /^\/api\/w\/[^/]+\/jobs\/run\//;

/** The query parameters that link a dispatched job to its parent and its
 * root. */
const LINKS = new Set(["parent_job", "root_job"]);

/** The request without its links to the invocation's own job ids: when
 * input goes to one of the foreign origins (each a URL's origin) under
 * DISPATCH_PATH, each parent_job and root_job query parameter whose value
 * is one of ids is removed. Only those parameters go: every other byte of
 * the URL stays, and a Request keeps its method, headers, body and signal.
 * undefined when nothing is removed, so the request goes out as it came. */
function withoutLocalLinks(input: string | URL | Request, foreign: ReadonlySet<string>, ids: ReadonlySet<string>): string | URL | Request | undefined {
  if (foreign.size === 0 || ids.size === 0) return undefined;
  let url: URL;
  try {
    url = new URL(input instanceof Request ? input.url : String(input));
  } catch {
    return undefined;
  }
  if (url.search === "" || !foreign.has(url.origin) || !DISPATCH_PATH.test(url.pathname)) return undefined;
  const pairs = url.search.slice(1).split("&");
  const kept = pairs.filter((pair) => !isLocalLink(pair, ids));
  if (kept.length === pairs.length) return undefined;
  // The setter takes one leading "?" as the delimiter, so it gets its own:
  // a kept pair that starts with "?" keeps it.
  url.search = kept.length === 0 ? "" : "?" + kept.join("&");
  if (input instanceof Request) return new (Request as RequestOf)(url.href, input as unknown as RequestInit);
  return input instanceof URL ? url : url.href;
}

/** Whether one name=value pair of a query is a link to one of ids. Names
 * and values are read as a form decodes them, as a server reads them. */
function isLocalLink(pair: string, ids: ReadonlySet<string>): boolean {
  const eq = pair.indexOf("=");
  if (!LINKS.has(formDecode(eq < 0 ? pair : pair.slice(0, eq)))) return false;
  return ids.has(eq < 0 ? "" : formDecode(pair.slice(eq + 1)));
}

function formDecode(s: string): string {
  const spaced = s.replaceAll("+", " ");
  try {
    return decodeURIComponent(spaced);
  } catch {
    return spaced;
  }
}

function originOf(input: string | URL | Request): string | undefined {
  try {
    if (input instanceof Request) return new URL(input.url).origin;
    return new URL(String(input)).origin;
  } catch {
    return undefined;
  }
}

type TimerFn = (...args: any[]) => any;

// The timer functions as Bun has them; bound copies lose the properties
// util.promisify reads, so the wrappers copy those from these.
const bunTimers = {
  setTimeout: globalThis.setTimeout,
  setInterval: globalThis.setInterval,
  setImmediate: globalThis.setImmediate,
} as unknown as Record<string, Record<symbol, unknown>>;

/** The timer functions as Bun has them, before the fence wraps them. The
 * runtime's own timers use these, since its code may run in an
 * invocation's context. */
export const realTimers = {
  setTimeout: globalThis.setTimeout.bind(globalThis) as typeof setTimeout,
  clearTimeout: globalThis.clearTimeout.bind(globalThis) as typeof clearTimeout,
  setInterval: globalThis.setInterval.bind(globalThis) as typeof setInterval,
  clearInterval: globalThis.clearInterval.bind(globalThis) as typeof clearInterval,
  setImmediate: globalThis.setImmediate.bind(globalThis) as typeof setImmediate,
  clearImmediate: globalThis.clearImmediate.bind(globalThis) as typeof clearImmediate,
};

let timersInstalled = false;

/** The functions of Bun's networking modules that set a socket's own
 * timers, by the module file and function name their call sites give,
 * measured on Bun 1.4.3: node:net's Socket.prototype.setTimeout (a
 * socket's idle timeout, which the node:http agent and socket.setTimeout
 * arm), closeSocketHandle and internalConnectMultiple, and node:http
 * server's socket timeout and connection tracking. None of them calls a
 * step's function, so a timer whose call site is one of them is the
 * socket's (calledBySocketModule). */
const SOCKET_TIMER_SITES = new Map([
  ["node:net", new Set(["setTimeout", "closeSocketHandle", "internalConnectMultiple"])],
  ["node:_http_server", new Set(["setTimeout", "setupConnectionsTracking"])],
]);

/** The prepareStackTrace calledBySocketModule sets while it captures a
 * frame: it keeps the call sites. */
const callSites = (_: Error, sites: unknown[]) => sites;

/** Error as the harness found it, and what reads a stack, taken before any
 * step module loads: a step may replace the global Error, its stack hooks,
 * captureStackTrace and the methods of a call site. */
const HarnessError = Error as unknown as Record<string, unknown>;
const captureStackTrace = (Error as unknown as { captureStackTrace(o: object, fn?: unknown): void }).captureStackTrace;
const ownDescriptor = Object.getOwnPropertyDescriptor;
const applyFn = Reflect.apply;

/** Sets one of Error's stack hooks for the length of one capture, only
 * when it is a writable data property of Error's own: assigning it then
 * runs no code of the step's (and Bun can leave a hook unread that was
 * defined over the old one rather than assigned). It returns the value to
 * put back, or null for a hook the step made an accessor, read-only or
 * removed, which stays untouched. */
function swapHook(key: string, value: unknown): { value: unknown } | null {
  const old = ownDescriptor(HarnessError, key);
  if (old === undefined || !("value" in old) || !old.writable) return null;
  HarnessError[key] = value;
  return { value: old.value };
}

/** The first call site of the stack above fn, or undefined when the hooks
 * cannot be swapped or the capture fails. */
function callerSite(fn: unknown): unknown {
  const prepare = swapHook("prepareStackTrace", callSites);
  if (prepare === null) return undefined;
  const limit = swapHook("stackTraceLimit", 1);
  try {
    if (limit === null) return undefined;
    const at: { stack?: unknown } = {};
    captureStackTrace(at, fn);
    const sites = at.stack;
    return typeof sites === "object" && sites !== null ? (sites as unknown[])[0] : undefined;
  } catch {
    return undefined;
  } finally {
    if (limit !== null) HarnessError.stackTraceLimit = limit.value;
    HarnessError.prepareStackTrace = prepare.value;
  }
}

/** A call site's getFileName and getFunctionName, as Bun has them. */
const siteMethods = ((): { file: () => unknown; name: () => unknown } | undefined => {
  try {
    const site = callerSite(undefined) as object | undefined;
    const proto = site === undefined ? undefined : (Object.getPrototypeOf(site) as { getFileName?: () => unknown; getFunctionName?: () => unknown });
    if (typeof proto?.getFileName !== "function" || typeof proto.getFunctionName !== "function") return undefined;
    return { file: proto.getFileName, name: proto.getFunctionName };
  } catch {
    return undefined;
  }
})();

/** Whether fn was called by one of the functions of Bun's networking
 * modules that set a socket's timers (SOCKET_TIMER_SITES), told by the
 * file and function name of the frame that called it. Reading it runs
 * none of the step's code: Error's hooks are swapped only where swapHook
 * can, and put back, and where they cannot be, the caller counts as the
 * step's. */
function calledBySocketModule(fn: (...args: never[]) => unknown): boolean {
  const site = callerSite(fn);
  if (site === undefined || siteMethods === undefined) return false;
  const names = SOCKET_TIMER_SITES.get(applyFn(siteMethods.file, site, []) as string);
  return names !== undefined && names.has(applyFn(siteMethods.name, site, []) as string);
}

/** Installs the timer fence (D9, decisions 2026-10-28), before any step
 * module loads: setTimeout, setInterval and setImmediate, on globalThis
 * and on node:timers, register each handle an invocation creates in its
 * context's registry ("timeout", "interval", "immediate"), and the
 * invocation's settlement clears every one still pending. A timeout or an
 * immediate that fires, and any handle cleared, is unregistered first. A
 * handle created after settlement, by a continuation of the invocation's
 * code that was already queued, is cleared at once, so it never fires.
 *
 * Handles created outside every invocation, in a process scope, or by a
 * step module while it evaluates belong to no invocation: they are never
 * registered or cleared. Nor are those Bun's networking modules set for
 * a socket (calledBySocketModule), which the fence leaves running (D9).
 * On Bun 1.4.3, node:net times a socket's idle time with a setTimeout,
 * which the node:http agent arms on each socket it keeps alive and
 * socket.setTimeout arms too, waits between connection attempts with
 * one, and closes a destroyed socket's handle in a setImmediate; a
 * node:http server times its sockets and tracks its connections with a
 * setInterval. Clearing them would leave the socket without its
 * timeouts. They are told by the function that calls the timer function,
 * not by the module alone: JavaScriptCore drops the frame of a function
 * that ends by returning a call (a proper tail call), so a step's own
 * callback that node:net calls directly, such as net.connect's lookup,
 * shows node:net's lookupAndConnect as the caller of a timer it sets that
 * way, and that timer stays the step's. Promise-based waits (Bun.sleep,
 * node:timers/promises) do not go through these functions and are not
 * fenced. node:timers is patched before any step module imports it. On
 * Bun 1.4.3, as on 1.3.10, the first named import of a builtin fixes its
 * named bindings for every later importer, so when a host's own module
 * imported it by name before the runtime was made, named imports keep
 * Bun's functions; the default import and require see these. */
export function installTimers() {
  if (timersInstalled) return;
  timersInstalled = true;
  // The unregister function of each live handle the fence registered, by
  // the handle and by its numeric id, which the clear functions accept too.
  const live = new Map<unknown, () => void>();
  const forget = (h: unknown) => {
    const done = live.get(h);
    if (done) done();
  };
  // Handles the step cleared, which refresh() does not re-arm on Bun
  // 1.4.3 (nor on 1.3.10), and the live ones by numeric id, for a clear by
  // id.
  const cleared = new WeakSet<object>();
  const byId = new Map<number, object>();
  const remember = (work: InvocationResources, kind: string, h: object, clear: (h: any) => void) => {
    const id = Number(h);
    let gone = false;
    const done = work.track(kind, () => {
      drop();
      clear(h);
    });
    function drop() {
      gone = true;
      live.delete(h);
      if (!Number.isNaN(id)) {
        live.delete(id);
        byId.delete(id);
      }
    }
    if (gone) return;
    const end = () => {
      drop();
      done();
    };
    live.set(h, end);
    if (!Number.isNaN(id)) {
      live.set(id, end);
      byId.set(id, h);
    }
  };
  const wrap = (name: string, real: TimerFn, kind: string, clear: (h: any) => void, once: boolean): TimerFn => {
    const w = function (fn: unknown, ...rest: unknown[]) {
      const work = workOf();
      if (typeof fn !== "function" || work === undefined || calledBySocketModule(w)) return real(fn, ...rest);
      // A timeout or an immediate fires once: it is unregistered first.
      const cb = once
        ? function (this: unknown, ...a: unknown[]) {
            forget(h);
            return (fn as TimerFn).apply(this, a);
          }
        : fn;
      const h = real(cb, ...rest) as { refresh?: () => unknown };
      remember(work, kind, h, clear);
      // refresh() re-arms a timeout that fired, even from its own callback:
      // it is the invocation's again, so it is registered again, with the
      // invocation that made it. Once that invocation has settled, refresh
      // re-arms nothing.
      const refresh = h.refresh;
      if (typeof refresh === "function") {
        Object.defineProperty(h, "refresh", {
          configurable: true,
          writable: true,
          value: function (this: object) {
            if (work.settled) return h;
            if (!live.has(h) && !cleared.has(h)) remember(work, kind, h, clear);
            refresh.call(h);
            return h;
          },
        });
      }
      return h;
    };
    // util.promisify(setTimeout) reads this, as on Bun's own functions.
    const custom = bunTimers[name][Symbol.for("nodejs.util.promisify.custom")];
    if (custom !== undefined) Object.defineProperty(w, Symbol.for("nodejs.util.promisify.custom"), { value: custom });
    Object.defineProperty(w, "name", { value: name });
    return w;
  };
  const unwrap = (name: string, real: TimerFn): TimerFn =>
    Object.defineProperty(
      function (h: unknown) {
        const handle = typeof h === "number" ? byId.get(h) : h;
        forget(h);
        if (handle !== null && typeof handle === "object") cleared.add(handle);
        return real(h);
      },
      "name",
      { value: name },
    ) as TimerFn;
  const r = realTimers;
  const fenced = {
    setTimeout: wrap("setTimeout", r.setTimeout, "timeout", r.clearTimeout, true),
    setInterval: wrap("setInterval", r.setInterval, "interval", r.clearInterval, false),
    setImmediate: wrap("setImmediate", r.setImmediate, "immediate", r.clearImmediate, true),
    clearTimeout: unwrap("clearTimeout", r.clearTimeout),
    clearInterval: unwrap("clearInterval", r.clearInterval),
    clearImmediate: unwrap("clearImmediate", r.clearImmediate),
  };
  Object.assign(globalThis, fenced);
  Object.assign(require("node:timers"), fenced);
  syncBuiltinESMExports();
}

/** process.stderr.write and process.stdout.write as Bun has them: output
 * no invocation owns, such as the runtime's diagnostics, goes through
 * these, never through an invocation's log. */
export const realStdout = process.stdout.write.bind(process.stdout) as (s: string) => boolean;
export const realStderr = process.stderr.write.bind(process.stderr) as (s: string) => boolean;

const CONSOLE_METHODS = [
  "log",
  "info",
  "debug",
  "warn",
  "error",
  "trace",
  "dir",
  "dirxml",
  "table",
  "assert",
  "count",
  "countReset",
  "group",
  "groupCollapsed",
  "groupEnd",
  "time",
  "timeEnd",
  "timeLog",
] as const;

let logsInstalled = false;

/** The context whose log a write goes to, if any. Work a step module
 * started while it evaluated is the module's, not the invocation's that
 * loaded it (ADR 0004, loading): once that invocation has settled, what
 * the work writes goes to the process's streams, as from a process scope. */
function logContext(): InvocationContext | undefined {
  const c = invocations.getStore();
  return c === undefined || (c.work === undefined && c.resources.settled) ? undefined : c;
}

/** Installs the log view (ADR 0004, per-invocation logs), before any step
 * module loads: inside an invocation, console's methods and
 * process.stdout.write and process.stderr.write write to the invocation's
 * log instead of the process's streams. A console call is formatted by a
 * Console of the invocation's own, Node's, without colours. Once the
 * invocation has settled its writes are dropped (the D9 fence). Outside
 * every invocation, in a process scope included, and from a module's own
 * work after its loading invocation settled (logContext), both write to
 * the process's streams as before. Bun.stdout, a raw file descriptor and
 * a child's inherited stdio are not attributed. */
export function installLogs() {
  if (logsInstalled) return;
  logsInstalled = true;
  const { Console } = require("node:console") as typeof import("node:console");
  const { Writable } = require("node:stream") as typeof import("node:stream");
  const sink = (log: InvocationLog, stream: string) =>
    new Writable({
      decodeStrings: false,
      write(chunk, _enc, cb) {
        log.write(stream, typeof chunk === "string" ? chunk : String(chunk));
        cb();
      },
    });
  const con = console as unknown as Record<string, TimerFn>;
  for (const m of CONSOLE_METHODS) {
    const real = con[m];
    if (typeof real !== "function") continue;
    con[m] = Object.defineProperty(
      function (this: unknown, ...args: unknown[]) {
        const c = logContext();
        if (c === undefined) return real.apply(console, args);
        if (c.log.closed) return;
        c.log.console ??= new Console({ stdout: sink(c.log, "stdout"), stderr: sink(c.log, "stderr"), colorMode: false });
        return (c.log.console as unknown as Record<string, TimerFn>)[m](...args);
      },
      "name",
      { value: m },
    ) as TimerFn;
  }
  for (const [name, stream] of [
    ["stdout", process.stdout],
    ["stderr", process.stderr],
  ] as const) {
    const real = stream.write;
    stream.write = function (this: unknown, chunk: unknown, encoding?: unknown, cb?: unknown) {
      const c = logContext();
      if (c === undefined) return (real as TimerFn).apply(stream, [chunk, encoding, cb].slice(0, arguments.length));
      const text =
        typeof chunk === "string" ? chunk : Buffer.from(chunk as Uint8Array).toString(typeof encoding === "string" ? (encoding as BufferEncoding) : "utf8");
      c.log.write(name, text);
      const done = typeof encoding === "function" ? encoding : cb;
      if (typeof done === "function") queueMicrotask(() => (done as TimerFn)());
      return true;
    } as typeof stream.write;
  }
}

/** A plain copy of the environment the current invocation sees, through
 * the process.env view: what a child process it starts inherits. */
function envSnapshot(): Record<string, string> {
  const env: Record<string, string> = {};
  for (const k of Object.keys(process.env)) {
    const v = process.env[k];
    if (v !== undefined) env[k] = v;
  }
  return env;
}

/** Whether children started in an invocation get a process group of their
 * own, which stands for the step's process group (WR-55): in a warm or
 * host process, where steps share the harness's group. A fresh process
 * leads the job's group itself (the engine spawns it so), so its children
 * stay in it. The runtime sets it from the welcome's module state. */
let childGroups = true;

/** Sets whether children started in an invocation get a process group of
 * their own (see childGroups): false in a fresh process. */
export function setChildGroups(on: boolean) {
  childGroups = on;
}

/** Tells the engine of a child group an invocation started (a child
 * frame), before the step's code goes on, so the engine can kill it
 * without this process's event loop, which the step may block (WR-55).
 * The runtime sets it. */
let announceChild: ((id: string, pid: number, token?: string) => void) | undefined;

/** Sets what announces a child group to the engine (announceChild). */
export function setChildAnnouncer(fn: (id: string, pid: number, token?: string) => void) {
  announceChild = fn;
}

/** The prologue that starts a grouped child with its group's guardian
 * (WR-55): /bin/sh, as the group's leader, runs a subshell that starts a
 * guardian in the background, in the group, and exits; the shell reaps
 * the subshell and then execs the step's command, which keeps the shell's
 * pid, stdio and place, so child.pid, its streams and its exit status are
 * the command's. The guardian's parent is gone before the command starts,
 * so it is no child of the command: a command that waits for all its
 * children (wait(), waitpid(-1)) does not wait for it. The guardian
 * closes the descriptors a spawn gives a child (0 to 9), so it holds none
 * of the child's pipes, and sleeps for 999999999.<token> seconds: the
 * token, digits, is in its arguments, by which the engine knows it (macOS
 * gives another process's arguments, not its environment). While it
 * lives, the group's id cannot be given to another process, so the
 * engine's kill can only reach the original group; once only the guardian
 * is left, the engine kills the guardian and then forgets the group. */
export function guardedCommand(token: string, cmd: string[]): string[] {
  // Descriptors 3 to 9 are the ones a spawn's extra stdio and IPC pipes
  // take; dash, Linux's /bin/sh, names no descriptor above 9.
  const script =
    "( exec </dev/null >/dev/null 2>&1 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&-; " + `sleep 999999999.${token} & ); exec "$0" "$@"`;
  return ["/bin/sh", "-c", script, ...cmd];
}

/** Whether the command a spawn names can be run as given: a path to an
 * executable file, or a name PATH finds, as the spawn would look it up.
 * One that cannot is spawned unguarded, so the spawn fails as Bun fails
 * it (ENOENT), not as a shell that cannot exec it. */
function runnable(cmd: string, o: { cwd?: unknown; env?: unknown }): boolean {
  const cwd = typeof o.cwd === "string" ? o.cwd : process.cwd();
  if (cmd.includes("/")) {
    const path = isAbsolute(cmd) ? cmd : join(cwd, cmd);
    try {
      accessSync(path, constants.X_OK);
      return statSync(path).isFile();
    } catch {
      return false;
    }
  }
  const env = o.env as Record<string, string | undefined> | undefined;
  return Bun.which(cmd, { PATH: env?.PATH ?? process.env.PATH ?? "", cwd }) !== null;
}

/** Starts a grouped child through guardedCommand, in Bun.spawn's
 * arguments a (the command array, then the options; or one object with
 * cmd), and returns the guardian's token; undefined when the child is
 * spawned as it is: a form it does not know, an argv0 other than the
 * command (node:child_process always passes one, the command by default),
 * which the shell cannot pass on, or a command that cannot be run as
 * given. */
function guard(a: unknown[], at: number): string | undefined {
  const o = (a[at] ?? {}) as Record<string, unknown>;
  const cmd = at === 1 ? a[0] : o.cmd;
  if (!Array.isArray(cmd) || cmd.length === 0) return undefined;
  if ((o.argv0 !== undefined && o.argv0 !== cmd[0]) || !runnable(String(cmd[0]), o)) return undefined;
  const token = Array.from(crypto.getRandomValues(new Uint8Array(15)), (b) => b % 10).join("");
  const { argv0: _, ...rest } = o;
  const guarded = guardedCommand(token, cmd.map(String));
  if (at === 1) {
    a[0] = guarded;
    a[1] = rest;
  } else a[at] = { ...rest, cmd: guarded };
  return token;
}

/** Whether a process has the pid. One the harness may not signal still
 * has it. */
function processAlive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch (e) {
    return (e as { code?: string }).code === "EPERM";
  }
}

/** Whether a process is left in the process group pgid. A member the
 * harness may not signal is still a member. */
function groupAlive(pgid: number): boolean {
  try {
    process.kill(-pgid, 0);
    return true;
  } catch (e) {
    return (e as { code?: string }).code === "EPERM";
  }
}

/** The arguments of a child-process call, inside an invocation, with its
 * options at index at given an env when they have none, and with group,
 * detached: true, so the child leads a process group of its own. A
 * callback in their place moves along to make room. */
function withOptions(args: unknown[], at: number, group: boolean): unknown[] {
  if (invocations.getStore() === undefined) return args;
  const a = [...args];
  const o = a[at];
  const extra = group ? { detached: true } : {};
  if (o === undefined || o === null) a[at] = { env: envSnapshot(), ...extra };
  else if (typeof o === "function") a.splice(at, 0, { env: envSnapshot(), ...extra });
  else if (typeof o === "object") {
    const env = (o as { env?: unknown }).env === undefined ? { env: envSnapshot() } : {};
    if (group || "env" in env) a[at] = { ...o, ...env, ...extra };
  }
  return a;
}

/** The arguments of a node:child_process call with its options given an
 * env, when called inside an invocation without one (withOptions). The
 * options are the argument after the command, or after the argument list
 * for the functions that take one (hasArgs), read as Node reads them: an
 * array, null or undefined there is the argument list, an object the
 * options. */
function withEnv(args: unknown[], hasArgs: boolean): unknown[] {
  const at = hasArgs && args.length > 1 && (Array.isArray(args[1]) || args[1] === null || args[1] === undefined) ? 2 : 1;
  return withOptions(args, at, false);
}

let childrenInstalled = false;

/** Wraps child_process's spawn, exec, execFile and fork, their sync forms,
 * and Bun.spawn and Bun.spawnSync (ADR 0004, failure model item 7), before
 * any step module loads: a child started inside an invocation without an
 * explicit environment gets the invocation's view, not the process
 * environment, which Bun would otherwise pass: on Bun 1.4.3 Bun.spawn and
 * Bun.spawnSync pass the environment the process started with, reading
 * neither process.env nor its view (the node:child_process functions read
 * process.env at the call; on 1.3.10 the sync ones did not).
 *
 * On Bun 1.4.3 every node:child_process function starts its child through
 * Bun.spawn (the asynchronous ones) or Bun.spawnSync (the sync ones), each
 * once, with detached set only where Bun honours the step's own: spawn,
 * fork and the sync forms (1.3.10 dropped it for the sync forms; both drop
 * it for exec and execFile). So the Bun functions alone register children
 * and give them groups, and a child is counted once whichever way it
 * started. Bun.$ starts its processes by neither, and is not wrapped.
 *
 * Each job of Windmill's leads its own process group, which its children
 * join, and the group is killed on a timeout or a cancellation (WR-55).
 * In a warm or host process (childGroups), a child the invocation starts
 * asynchronously leads a group of its own instead, which stands for the
 * step's: the wrapper starts it detached, and it registers as "child",
 * alive while a process is left in its group, so what the child started
 * counts after the child itself has exited. Before the step's code goes
 * on, the group is announced to the engine (announceChild, a child frame
 * written synchronously), and the engine alone kills it: on the
 * invocation's timeout or cancellation, at its settlement, and when the
 * process ends, without this event loop, which the step may block, and
 * only while the group is still the child's (the engine holds it with its
 * members, so a later group given the same id is never signalled; the
 * harness, which cannot tell them apart, never signals a group). The
 * left_behind warning reports what is left at settlement first: Windmill
 * would hold the job open until those processes exit, which a warm
 * process cannot do without letting the step's code run after it settles
 * (an open question in docs/design/README.md; fresh mode does what
 * Windmill does).
 *
 * A synchronous call's child gets no group of its own: its pid is known
 * only once it has exited, too late to announce, so it stays in the
 * harness's group, which the engine spawned as its leader and kills when
 * the process ends, a watchdog's kill of a process the call blocks
 * included. What a synchronous child leaves running after it exits stays
 * in that group too, unattributed: it is not reported, and runs until the
 * process ends. A synchronous child the step started detached leads a
 * group of its own, which registers as "detached" if it outlives the
 * child.
 *
 * A child the step itself starts detached, where Bun honours it, is in a
 * session of its own on Windmill too, outside the job's group: never
 * waited for, never killed. It registers as "detached", left running at
 * settlement, so the warning still flags it. In a fresh process the
 * engine spawned the harness as the group's leader, so a child stays in
 * that group, which the engine waits for or kills: its "child" release
 * does nothing. A child started while a step module evaluates is the
 * module's (ADR 0004, loading) and registers nowhere. */
export function installChildProcesses() {
  if (childrenInstalled) return;
  childrenInstalled = true;
  const cp = require("node:child_process") as Record<string, TimerFn>;
  for (const [name, hasArgs] of [
    ["spawn", true],
    ["exec", false],
    ["execFile", true],
    ["fork", true],
  ] as const) {
    const real = cp[name];
    const wrapped = Object.defineProperty(
      function (this: unknown, ...args: unknown[]) {
        return real.apply(this, withEnv(args, hasArgs));
      },
      "name",
      { value: real.name },
    ) as TimerFn;
    // util.promisify(exec) resolves {stdout, stderr} through this, as on
    // Node's own functions; the env view reaches it too.
    const custom = (real as unknown as Record<symbol, TimerFn | undefined>)[Symbol.for("nodejs.util.promisify.custom")];
    if (custom !== undefined) {
      Object.defineProperty(wrapped, Symbol.for("nodejs.util.promisify.custom"), {
        value: function (this: unknown, ...args: unknown[]) {
          return custom.apply(this, withEnv(args, hasArgs));
        },
      });
    }
    cp[name] = wrapped;
  }
  for (const [name, hasArgs] of [
    ["spawnSync", true],
    ["execSync", false],
    ["execFileSync", true],
  ] as const) {
    const real = cp[name];
    cp[name] = Object.defineProperty(
      function (this: unknown, ...args: unknown[]) {
        return real.apply(this, withEnv(args, hasArgs));
      },
      "name",
      { value: real.name },
    ) as TimerFn;
  }
  syncBuiltinESMExports();
  /** The child's options and how it starts: at, where its options are
   * (Bun.spawn(cmd, options) or Bun.spawn({cmd, ...options})); detached,
   * whether the step asked for a session of its own; group, whether the
   * wrapper gives it a group. */
  const plan = (args: unknown[], sync: boolean) => {
    const at = Array.isArray(args[0]) || typeof args[0] === "string" ? 1 : 0;
    const o = args[at];
    const detached = typeof o === "object" && o !== null && Boolean((o as { detached?: unknown }).detached);
    const group = childGroups && !sync && !detached && workOf() !== undefined;
    const out = withOptions(args, at, group);
    return { args: out, detached, group, token: group ? guard(out, at) : undefined };
  };
  /** Registers a child with pid in the caller's registry: a group of its
   * own (the step's detached one, or the wrapper's), alive while a process
   * is left in it; or, in a fresh process, a child in the process's group,
   * alive until ended reports its exit. */
  const register = (pid: number | undefined, detached: boolean, group: boolean, ended?: (done: () => void) => void, token?: string) => {
    const work = workOf();
    if (pid === undefined || work === undefined) return;
    if (!detached && !group) {
      const done = work.track("child", () => {});
      ended?.(done);
      return;
    }
    // The harness only reports the group: the engine, which can tell the
    // group from a later one given its id, kills it (announceChild). A
    // guarded group keeps its guardian until the engine releases it, so it
    // counts while the child's own process runs; what the child left in
    // the group after it exited is killed with the group but not counted.
    const alive = token === undefined ? () => groupAlive(pid) : () => processAlive(pid);
    const done = work.track(detached ? "detached" : "child", () => {}, alive);
    if (!detached) {
      const id = invocations.getStore()?.id;
      if (id !== undefined) announceChild?.(id, pid, token);
    }
    // The group can outlive its leader; pending() looks again.
    ended?.(() => {
      if (!alive()) done();
    });
  };
  const spawn = Bun.spawn;
  const spawnSync = Bun.spawnSync;
  (Bun as { spawn: unknown }).spawn = function (...args: unknown[]) {
    const p = plan(args, false);
    const child = (spawn as TimerFn)(...p.args) as { pid?: number; exited: Promise<unknown> };
    register(child.pid, p.detached, p.group, (done) => child.exited.then(done, done), p.token);
    return child;
  };
  (Bun as { spawnSync: unknown }).spawnSync = function (...args: unknown[]) {
    const p = plan(args, true);
    const out = (spawnSync as TimerFn)(...p.args) as { pid?: number };
    // The child has exited; what a detached one started is left in its
    // own group, and runs on.
    if (p.detached && out.pid !== undefined && groupAlive(out.pid)) register(out.pid, true, false);
    return out;
  };
}

let handlersInstalled = false;

/** Installs uncaughtException and unhandledRejection handlers that never
 * exit, before any step module loads (ADR 0004, the shared-process failure
 * model, item 1): without them one detached rejection ends the process and
 * every invocation in it. Each error goes to onError, called inside the
 * handler, where current() names the invocation whose context raised it,
 * if any: on Bun 1.4.3 a throw from a timer, or from a node:fs or node:dns
 * callback, keeps its context (1.3.10 raised the latter as unhandled
 * rejections, with none), and an unhandled rejection or a throw from a
 * microtask has none (item 2). For
 * a rejection, onError also gets the promise, whose realm names a native
 * invocation (native.ts). A ProcessExit thrown out of a callback never
 * reaches onError: its call already fixed the outcome or was reported. */
export function installProcessHandlers(onError: (kind: string, e: unknown, promise?: unknown) => void) {
  errorRoute = onError;
  if (handlersInstalled) return;
  handlersInstalled = true;
  const handle = (kind: string) => (e: unknown, promise?: unknown) => {
    if (e instanceof ProcessExit) return;
    errorRoute!(kind, e, promise);
  };
  process.on("uncaughtException", handle("uncaughtException"));
  process.on("unhandledRejection", handle("unhandledRejection"));
}

/** The sentinel an intercepted process.exit throws (D11): the exit fixed
 * the invocation's outcome, and the step's code goes on only if it catches
 * this. status is the exit status the call asked for. */
export class ProcessExit extends Error {
  constructor(readonly status: number) {
    super(`process.exit(${status})`);
    this.name = "ProcessExit";
  }
}

/** process.exit as Bun has it, which ends the process. The runtime ends
 * the process through it, since its own code may run inside an
 * invocation's context. */
export const exitProcess: (code?: number) => never = process.exit.bind(process);

let exitRoute: ((c: InvocationContext, status: number) => void) | undefined;
let exitInstalled = false;

/** Replaces process.exit, before any step module loads (ADR 0004, the
 * shared-process failure model, item 6): called inside an invocation, it
 * reports the exit status to onExit, which fixes the invocation's outcome,
 * and throws a ProcessExit, so finally blocks run and a catch can swallow
 * it (D11). The code is checked as Bun checks it, so an invalid one throws
 * Bun's own error instead, which the step sees as from the real call.
 * Outside every invocation it is the real process.exit. */
export function installExit(onExit: (c: InvocationContext, status: number) => void) {
  exitRoute = onExit;
  if (exitInstalled) return;
  exitInstalled = true;
  process.exit = function exit(code?: number | string | null): never {
    const c = invocations.getStore();
    if (c === undefined) return exitProcess(code as number);
    const status = exitStatus(code);
    exitRoute!(c, status);
    throw new ProcessExit(status);
  } as typeof process.exit;
}

/** The exit status process.exit(code) gives on Bun 1.4.3, as on 1.3.10,
 * which checks a code before it exits:
 *
 * - no code (undefined or null) is process.exitCode, or 0;
 * - a number must be an integer within ±(2^53 − 1);
 * - a string other than "" is read as Number reads it (so " " is 0 and
 *   " 0x1F " 31) and must then be such an integer;
 * - anything else is refused.
 *
 * A valid code exits with it modulo 256. Bun refuses an invalid one with
 * its own RangeError or TypeError (code ERR_OUT_OF_RANGE or
 * ERR_INVALID_ARG_TYPE) and does not exit; assigning such a code to
 * process.exitCode, which Bun checks the same way, throws that very error
 * here and leaves process.exitCode as it was. */
export function exitStatus(code: unknown): number {
  if (code === undefined || code === null) code = process.exitCode ?? 0;
  const n = typeof code === "number" ? code : typeof code === "string" && code !== "" ? Number(code) : NaN;
  if (Number.isSafeInteger(n)) return ((n % 256) + 256) % 256;
  const before = process.exitCode;
  process.exitCode = code as number;
  // Not reached on Bun 1.4.3 or 1.3.10, which refuse every such code.
  // Should a later Bun accept one, the step's exit is not changed by the
  // probe.
  if (before !== undefined) process.exitCode = before;
  throw new TypeError(`windmill-lite: process.exit(${String(code)}) was accepted as an exit code`);
}
