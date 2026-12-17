// The Bun harness runtime: the harness side of ADR 0004's protocol. It
// greets the engine, runs invocations concurrently on one event loop, each
// inside its own context (context.ts), reports health, turns a cancel into
// an abandoned invocation whose end is reported late, and exits after
// drain. In host mode (the host SDK, ../host) the process is also the host:
// it submits runs, and each invocation of a run re-enters the scope the
// host had when it submitted it (H11).
//
// The step runner applies Windmill's Bun wrapper rules (wrapper.ts): the
// entrypoint's signature from the bundle, binding and Date hydration, the
// result and error serialisation, the missing-export error, process.exit
// interception (D11) and the attribution of process-level errors to the
// invocation whose context raised them. The runtime also provides the
// per-invocation environment and logs, the facade fetch, child-process
// wrapping, the process-level handlers, the settle-time fence (D9) with
// its report of the work an invocation leaves behind, and host mode. A
// step invoked with the native boundary runs in a realm of its own with
// the native runtime's rules instead (native.ts). In fresh mode each
// process runs one invocation and ends with it, as Windmill's job process
// does, and leads its job's process group. In a warm process, an
// asynchronous child that an invocation's code starts through the wrapped
// child-process calls (not Bun.$), unless the step starts it detached,
// leads a process group of its own, which a timeout, a cancellation and
// settlement kill (WR-55). A synchronous call's child stays in the
// harness's group, unless the step starts it detached: then it leads a
// group of its own, which outlives it while another member remains
// (context.ts).

import { AsyncLocalStorage } from "node:async_hooks";
import { copyFileSync, existsSync, mkdirSync, readdirSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import {
  Assembler,
  decodeAssembled,
  decodeFrame,
  encode,
  frame,
  FrameReader,
  type Health,
  type Message,
  type Outgoing,
  ProtocolError,
  Raw,
  Sender,
} from "./frame.ts";
import {
  current,
  exitProcess,
  foreignOrigins,
  hideProcessOnly,
  installChildProcesses,
  installEnvView,
  installExit,
  installFetch,
  installLogs,
  installProcessHandlers,
  installProcessScope,
  installWorkers,
  installStepAPI,
  installTimers,
  pluginRun,
  type InvocationContext,
  InvocationLog,
  InvocationResources,
  invocations,
  jobIdsOf,
  type PlatformAnswer,
  type PlatformCall,
  ProcessExit,
  realStderr,
  realTimers,
  setChildAnnouncer,
  setChildGroups,
  settleInvocation,
  shadow,
} from "./context.ts";
import { Native, type NativeJob } from "./native.ts";
import { AnswerText, declaration, dispatch, HostCallFailure, type Plugin, type ReplyForm, replyText, type Selector, type SpawnedPlugin, type StepOutcome } from "./plugin.ts";
import { HARNESS_VERSION, versionsPair } from "./version.ts";
import { bind, errorText, patchBigInt, resultText, type Signature, signatureErrorText, signatureOf, stepContext } from "./wrapper.ts";

const require = createRequire(import.meta.url);

export { TAIL_LENGTH } from "./context.ts";

/** The protocol version this harness speaks. */
export const PROTOCOL_VERSION = 1;
/** The harness's version: the release it belongs to, which a host's SDK
 * must share with its engine (version.ts). */
export { HARNESS_VERSION } from "./version.ts";
/** The code of a warning frame for a process-level error that no
 * invocation's context raised (ADR 0004, the shared-process failure model,
 * item 3). */
export const UNATTRIBUTED = "unattributed_error";
/** The code of the warning that reports what an invocation left behind at
 * its settlement, which the D9 fence then revoked: its left field counts
 * the handles, requests and children by kind, a "detached" child being
 * the one kind left running (WR-55). */
export const LEFT_BEHIND = "left_behind";
/** The code of the warning that reports what the native boundary handed a
 * native invocation but does not track (ADR 0001, D5), sent when the
 * invocation settles, its untracked field counting it by kind; and of the
 * one for what it handed out in no invocation's context. */
export const NATIVE_UNTRACKED = "native_untracked";
/** The most bytes of one log frame; longer batches are split. */
const LOG_FRAME = 64 * 1024;

/** Exit codes of the harness process. */
export const EXIT = {
  /** After drain, or when the engine's end of the socket closed. */
  ok: 0,
  /** The engine rejected the harness, or its welcome is unusable. */
  rejected: 2,
  /** The engine violated the protocol. */
  protocol: 3,
  /** No frame that ends an invocation fits max_message, so the engine
   * could never learn how it ended; it settles it with the process. */
  unreportable: 5,
} as const;

/** The benchmark timings' sink (harnesses/bun README, Benchmark timings):
 * while globalThis holds an array under this key, the runtime appends to
 * it one record of Bun.nanoseconds() readings for each invocation it
 * settles with a result frame. A benchmark's own step sets and drains it;
 * otherwise it is unset, and the runtime reads it once per frame and once
 * per settled invocation. */
export const TIMINGS = Symbol.for("windmill-lite.timings");

/** One invocation's readings: its frame read in full, decoded, the
 * entrypoint called and returned, its result serialised, and its result
 * frame handed to the socket. A stage the invocation did not reach, such
 * as the call of one that failed to load, is absent. */
export type InvocationTiming = { id: string; rx: number; dec: number; call?: number; ret?: number; ser?: number; sent: number };

function timingSink(): InvocationTiming[] | undefined {
  const sink = (globalThis as Record<symbol, unknown>)[TIMINGS];
  return Array.isArray(sink) ? (sink as InvocationTiming[]) : undefined;
}

export type Transport = {
  /** Writes bytes; returns how many were accepted, or -1 when closed. */
  write(b: Uint8Array): number;
  /** Writes all of b before it returns, waiting for the socket if need
   * be, or throws. A fresh process that has one ends synchronously,
   * through the real process.exit, once its frames are written: the step's
   * code never runs again (ADR 0004, failure model item 8). */
  writeSync?(b: Uint8Array): void;
  /** Closes the harness's end. */
  end(): void;
};

export type Options = {
  bundleDir: string;
  bundleDigest: string;
  /** The part of a bundle with parts whose modules and plugin part the
   * process loaded (ADR 0014), which its hello names; the engine refuses a
   * hello that names another part, or none for a part. */
  part?: string;
  transport: Transport;
  /** Ends the process; tests replace it. In host mode it is called instead
   * when the connection to the engine ends. */
  exit: (code: number) => void;
  /** Writes a diagnostic line no invocation owns. */
  diag?: (line: string) => void;
  /** Host mode: this process is the host, and submits runs (ADR 0009). */
  host?: boolean;
  /** Offers the process_only capability in the hello: the engine started
   * this process with process-only variables (--process-only), which it
   * names in the welcome and the runtime hides from every invocation
   * (hideProcessOnly). The engine refuses such a process's hello without
   * it; without the flag the hello is as it was. The web Worker's wrapper
   * (installWorkers) is then installed when the runtime is made, before any
   * module of the bundle loads. */
  processOnly?: boolean;
  /** Writes one frame, all of it, before it returns or throws: the side
   * channel on which a host announces its steps' child groups (child
   * frames, WR-55), whose transport cannot write synchronously in order
   * with what its socket already holds. Without it, child frames go on
   * the socket. */
  children?: (b: Uint8Array) => void;
  /** Called once the engine's welcome has been accepted. */
  onWelcome?: () => void;
  /** Called when the engine's welcome refuses this process, with the
   * reject's code and message, before the process stops. */
  onReject?: (code: string, message: string) => void;
  /** Host mode: called with the process's health at every heartbeat, from
   * the runtime's own timer, outside every invocation (the host SDK's
   * recycle triggers). */
  onHeartbeat?: (h: HostHealth) => void;
  /** The host plugin (ADR 0008), whose declaration the
   * hello carries and whose hooks answer the engine's host_calls. */
  plugin?: Plugin;
};

/** An invocation from invoke until the frame that settles it is queued:
 * running while its outcome is open, fixed once an intercepted
 * process.exit or an attributed process-level error has reported its
 * outcome with the call still going on, abandoned once the engine
 * canceled it. A fixed or abandoned invocation's end is reported late. */
type Invocation = {
  id: string;
  state: "running" | "fixed" | "abandoned";
  /** When the engine abandoned it (performance.now()). */
  abandonedAt?: number;
  controller: AbortController;
  /** Its registry in its async-context store, settled with it. */
  resources: InvocationResources;
  /** Its log, closed when it settles. */
  log: InvocationLog;
  /** Its async-context store, which names its native job, if it has one. */
  context?: InvocationContext;
};

/** The module-state mode of the process (ADR 0006): a warm process serves
 * any number of invocations; a fresh one serves one, and ends with it. */
export type Mode = "warm" | "fresh";

/** A run's outcome, as run_done reports it: result is its JSON text,
 * warnings its warnings, each with a code and a message, cancel_cause
 * why a canceled run was canceled, and answer the JSON text of the host
 * plugin's run-end answer, absent when it gave none. */
export type RunOutcome = {
  status: string;
  result?: string;
  may_have_mutated: boolean;
  warnings: { code: string; message: string }[];
  latched?: string;
  deviations: string[];
  cancel_cause?: string;
  answer?: string;
};

/** What a run frame carries besides its target and arguments: its static
 * intercept (JSON text), and the run's own hooks and budgets, which a Go
 * host gives in its run options: write-capable selectors (H3), halts
 * before and after the modules selectors match (H8), fatal error names
 * (H7), the hard and pre-write deadlines in milliseconds (H4), present
 * when given, 0 or less for one that has passed, the clock (H10), and the
 * run's data (H11, JSON text). */
export type RunFields = {
  intercept?: string;
  write_capable?: Selector[];
  halt_before?: Selector[];
  halt_after?: Selector[];
  fatal_error_names?: string[];
  deadline_ms?: number;
  pre_write_deadline_ms?: number;
  clock?: "real" | "record";
  /** The run's own job identity (ADR 0007), as JSON text of an object. */
  identity?: string;
  run_data?: string;
};

/** A run the engine did not start (run_done with an error): code is
 * "draining" while the engine drains, else "refused". */
export class RunError extends Error {
  constructor(
    readonly code: string,
    readonly detail: string,
  ) {
    super(`windmill-lite: ${code}: ${detail}`);
  }
}

/** The health of this process: what pings report, plus the age of the
 * oldest abandoned invocation and the number of script modules loaded,
 * which the host SDK's health() exposes. */
export type HostHealth = Health & { oldest_abandoned_ms: number; modules: number };

/** The warning code of a host plugin's around wrapper that failed,
 * which latches the run (engine.WarningPluginError). */
const PLUGIN_ERROR = "plugin_error";
/** The warning code of a step's wl.latch, which latches the run
 * (engine.WarningLatch). */
const LATCH = "latch";

/** A run's data as plugin code reads it; data is undefined once the data
 * has been dropped. */
type RunDataCell = { data: unknown };

/** v with every object and array in it frozen: run data is read, never
 * changed. */
function deepFreeze(v: unknown): unknown {
  if (typeof v === "object" && v !== null && !Object.isFrozen(v)) {
    Object.freeze(v);
    for (const x of Object.values(v)) deepFreeze(x);
  }
  return v;
}

/** An outcome as an around wrapper's next() gives it. */
function stepView(o: Outcome): StepOutcome {
  if (o.outcome === "ok" || o.outcome === "error") {
    try {
      return { outcome: o.outcome, result: JSON.parse(o.body) };
    } catch {
      return { outcome: o.outcome };
    }
  }
  return { outcome: o.outcome };
}

/** How an invocation ended. An escaped one's tail is the invocation's log
 * when its frame is sent (WR-20), after print, the error the process would
 * have printed on its way out, has been added to the log. An error's
 * origin is "harness" when the harness generated it in place of the
 * worker's (WR-37, WR-43), so the engine records it as generated (ADR 0001
 * §2, D14). */
type Outcome =
  | { outcome: "ok"; body: string }
  | { outcome: "error"; body: string; origin?: "harness" }
  | { outcome: "escaped"; exit_code: number; print?: string }
  | { outcome: "empty" };

/** A platform call waiting for its reply; DISCARD once its caller stopped
 * waiting, so that the reply, which the engine sends anyway, is dropped. */
type PendingCall = { resolve: (a: PlatformAnswer) => void; reject: (e: unknown) => void } | typeof DISCARD;
const DISCARD = Symbol("discard");

/** A step's wl.reserve waiting for its reserve_reply. */
type PendingReserve = { resolve: () => void; reject: (e: unknown) => void };

export class Runtime {
  private reader = new FrameReader();
  private assembler = new Assembler();
  private sender: Sender;
  private welcomed = false;
  private stopped = false;
  private byeSent = false;
  private mode: Mode = "warm";
  /** A fresh process's one invocation has been invoked. */
  private served = false;
  /** A fresh process is ending: it sends nothing more, and stops once what
   * it queued has been written. */
  private exiting = false;
  private invocations = new Map<string, Invocation>();
  private modules = new Map<string, Promise<Record<string, unknown>>>();
  private metas = new Map<string, Promise<unknown>>();
  /** The working directory the process started in (ADR 0004): codebase
   * modules load from copies there. */
  private workdir = process.cwd();
  private heartbeat: ReturnType<typeof setInterval> | undefined;
  private pingSeq = 0;
  private lagMs = 0;
  private errors = 0;
  private facade: string | undefined;
  /** The welcome's foreign Windmill origins, each as a URL's origin: a
   * step's dispatch there loses its links to the invocation's own job ids
   * (installFetch). */
  private foreign: ReadonlySet<string> = new Set();
  private platformSeq = 0;
  private platformCalls = new Map<string, PendingCall>();
  private reserveSeq = 0;
  private reserves = new Map<string, PendingReserve>();
  private runs = new Map<string, { resolve: (o: RunOutcome) => void; reject: (e: Error) => void }>();
  private scopes = new Map<string, <R>(fn: () => R) => R>();
  /** The data of the runs that reached this process with an invoke or a
   * host_call that carried it, by run_data_id, deeply frozen, until their
   * run_released or the end of the connection (ADR 0004 host plugins,
   * item 9). Plugin code reads a cell through pluginRun, and dropping the
   * data empties the cell, so a continuation that plugin code left behind
   * reads nothing once it is dropped. */
  private runData = new Map<string, RunDataCell>();
  /** Host mode: what to call when a run settles, from its submission
   * until run_settled (onRunSettled), bound to the run's scope. */
  private settledHandlers = new Map<string, () => void>();
  /** Host mode: called when the engine answers a drain with bye. */
  private onBye: (() => void) | undefined;
  private diag: (line: string) => void;
  private native: Native;
  /** The benchmark timings of the invocations in flight, by id, while
   * the sink is set (TIMINGS). */
  private timed = new Map<string, Partial<InvocationTiming>>();

  constructor(private opts: Options) {
    this.sender = new Sender((b) => opts.transport.write(b));
    // Diagnostics go to the process's own stderr, never to the log of the
    // invocation whose context the runtime happens to run in, even when the
    // host's own diag writes through console or process.stderr.
    const diag = opts.diag ?? ((line: string) => realStderr(line + "\n"));
    this.diag = (line) => invocations.exit(() => diag(line));
    // A fresh process is not told the facade, which it reaches over TCP at
    // the BASE_URL it was spawned with (ADR 0007); a native
    // realm reads that origin then.
    const spawnedBase = process.env.BASE_URL;
    this.native = new Native({
      bundleDir: opts.bundleDir,
      baseURL: () => this.facade ?? spawnedBase,
      onError: (job, e) => this.guard("an error from a microtask", () => this.nativeError(job, e, "microtask")),
      onUntracked: (job, kind) => this.guard("an untracked object", () => this.untracked(job, kind)),
    });
    installEnvView();
    installProcessScope();
    installClosures(opts.bundleDir);
    installStepAPI();
    installTimers();
    installLogs();
    installChildProcesses();
    const nativeFetch = installFetch(
      () => this.facade,
      (c, signal) => this.platformCall(c, signal),
      () => this.foreign,
    );
    installProcessHandlers((kind, e, promise) => this.onProcessError(kind, e, promise));
    installExit((c, status) => this.onExit(c, status));
    // Native realms get the web APIs as they are now, before any step
    // module can change them, and the fetch that installFetch returns: on a
    // host's reconnect, the fetch view itself once the process has loaded a
    // bundle's plugin, which may have wrapped globalThis.fetch.
    this.native.capture(nativeFetch);
    // Before any module of the bundle loads, so that every reference to
    // the Worker constructor that one keeps is the wrapper.
    if (opts.processOnly) installWorkers();
  }

  /** Sets the host plugin before start, for a harness that loads it once
   * the runtime has installed its process-wide hooks (main.ts). */
  usePlugin(p: Plugin | SpawnedPlugin) {
    if (this.welcomed) throw new Error("windmill-lite: a plugin is set before the handshake");
    declaration(p);
    // heldAge is a spawned harness's alone (SpawnedPlugin): host mode
    // neither reads, checks nor calls it (ADR 0004 §Host plugins item 11),
    // so a host's plugin may have an accessor of its own by that name.
    if (!this.opts.host) {
      const age = (p as SpawnedPlugin).heldAge;
      if (age !== undefined && typeof age !== "function") throw new Error("windmill-lite plugin: heldAge is not a function");
    }
    this.opts.plugin = p;
  }

  /** Sends hello; the engine answers with welcome. */
  start() {
    this.send({
      t: "hello",
      proto: PROTOCOL_VERSION,
      harness: { kind: "bun", version: HARNESS_VERSION },
      runtime: Bun.version,
      // Host mode always runs warm (ADR 0006): the steps run in the host.
      caps: { fetch: true, native: true, fresh: this.opts.host !== true, host: this.opts.host === true, process_only: this.opts.processOnly === true ? true : undefined },
      bundle: this.opts.bundleDigest,
      part: this.opts.part,
      pid: process.pid,
      // The host's working directory, which the engine checks against the
      // directory the host passed it (ADR 0004, item 5).
      workdir: this.opts.host ? process.cwd() : undefined,
      plugin: this.opts.plugin ? new Raw(JSON.stringify(declaration(this.opts.plugin))) : undefined,
    });
  }

  /** Bytes from the engine. */
  onData(data: Uint8Array) {
    if (this.stopped) return;
    try {
      for (const payload of this.reader.push(data)) {
        // The benchmark timings, when their sink is set: when the frame
        // that completes a message was read, and when it was decoded.
        const rx = timingSink() ? Bun.nanoseconds() : 0;
        let m = decodeFrame(payload, this.assembler.maxMessage);
        if (m.t === "part") {
          const full = this.assembler.add(m);
          if (!full) continue;
          m = decodeAssembled(full);
        }
        if (rx > 0 && m.t === "invoke") this.timed.set(m.id, { id: m.id, rx, dec: Bun.nanoseconds() });
        this.handle(m);
      }
    } catch (e) {
      this.protocolError(e);
    }
  }

  /** The socket accepts bytes again. */
  onDrain() {
    this.sender.flush();
  }

  /** The engine's end closed: nobody is left to report to. */
  onClose() {
    if (this.stopped) return;
    try {
      this.reader.end();
    } catch (e) {
      this.diag(`windmill-lite harness: ${(e as Error).message}`);
    }
    this.stop(EXIT.ok);
  }

  private handle(m: Message) {
    if (!this.welcomed) {
      if (m.t !== "welcome") throw new ProtocolError("unexpected_message", `${m.t} before welcome`);
      this.onWelcome(m);
      return;
    }
    switch (m.t) {
      case "invoke":
        this.invoke(m);
        break;
      case "cancel":
        this.cancel(m);
        break;
      case "ping":
        this.send({ t: "pong", id: m.id, ...this.health() });
        break;
      case "pong":
        break;
      case "platform_reply":
        this.onPlatformReply(m);
        break;
      case "reserve_reply":
        this.onReserveReply(m);
        break;
      case "run_done":
        this.onRunDone(m);
        break;
      case "run_settled":
        this.onRunSettled(m);
        break;
      case "host_call":
        this.onHostCall(m);
        break;
      case "run_released":
        this.dropRunData(m.run_data_id);
        break;
      case "drain":
        if (this.opts.host) throw new ProtocolError("unexpected_message", "drain from the engine in host mode");
        this.drain();
        break;
      case "bye":
        if (!this.opts.host || !this.onBye) throw new ProtocolError("unexpected_message", "bye from the engine");
        this.onBye();
        this.onBye = undefined;
        break;
      default:
        throw new ProtocolError("unexpected_message", `${m.t} from the engine`);
    }
  }

  private onWelcome(m: Message) {
    if (m.reject) {
      this.diag(`windmill-lite harness: rejected: ${m.reject.code}: ${m.reject.message}`);
      this.opts.onReject?.(m.reject.code, m.reject.message);
      this.stop(EXIT.rejected);
      return;
    }
    if (this.opts.host && !versionsPair(HARNESS_VERSION, m.engine)) {
      // A host takes the SDK of its engine's release (ADR 0009); an engine
      // of another release that does not check is refused here.
      const message = `the host's SDK is version ${HARNESS_VERSION}, the engine ${m.engine}; a host takes the SDK of its engine's release`;
      this.diag(`windmill-lite harness: rejected: version_mismatch: ${message}`);
      this.opts.onReject?.("version_mismatch", message);
      this.stop(EXIT.rejected);
      return;
    }
    const c = m.config;
    const modes = this.opts.host ? ["warm"] : ["warm", "fresh"];
    if (m.proto !== PROTOCOL_VERSION || !modes.includes(c.module_state) || c.heartbeat_ms < 1 || c.max_message < 1) {
      this.diag(`windmill-lite harness: unusable welcome: proto ${m.proto}, config ${JSON.stringify(c)}`);
      this.stop(EXIT.rejected);
      return;
    }
    this.welcomed = true;
    this.mode = c.module_state;
    // A fresh process leads its job's process group; a warm one gives each
    // invocation's children groups of their own, which it announces to the
    // engine (WR-55).
    setChildGroups(this.mode !== "fresh");
    setChildAnnouncer((id, pid, token) => this.announceChild(id, pid, token));
    this.facade = c.facade;
    this.foreign = foreignOrigins(c.foreign_windmill_origins ?? [], (i) =>
      this.diag(`windmill-lite harness: foreign_windmill_origins[${i}] is not a URL that this runtime's URL parser reads, so no request can go to it; it is left out`),
    );
    // In every module state, before any invocation: each invocation's
    // view hides them, while code outside every invocation, such as the
    // host-provided modules' copies and the plugin, which loaded before
    // the hello, reads the process's values.
    hideProcessOnly(c.process_only_env ?? []);
    this.sender.maxMessage = c.max_message;
    this.assembler.maxMessage = c.max_message;
    this.startHeartbeat(c.heartbeat_ms);
    this.opts.onWelcome?.();
  }

  /** Pings the engine every interval with this process's health. The
   * engine's watchdog measures silence from the frames it receives, so a
   * harness whose event loop runs keeps it quiet; one that is blocked
   * cannot. Lag is how late the timer fired. The timer is the runtime's
   * own, outside every invocation's fence. */
  private startHeartbeat(intervalMs: number) {
    let last = performance.now();
    this.heartbeat = realTimers.setInterval(() => {
      const now = performance.now();
      this.lagMs = Math.max(0, Math.round(now - last - intervalMs));
      last = now;
      this.send({ t: "ping", id: `h${++this.pingSeq}`, ...this.health() });
      const on = this.opts.onHeartbeat;
      if (on) this.guard("a heartbeat observer", () => invocations.exit(() => on(this.hostHealth())));
    }, intervalMs);
  }

  private health(): Health {
    const { oldest_abandoned_ms: _, modules: __, ...h } = this.hostHealth();
    return h;
  }

  /** Invocations in flight and abandoned, unattributed process-level
   * errors, event-loop lag, RSS, and how long ago the oldest abandoned
   * invocation was abandoned (0 when none is). */
  hostHealth(): HostHealth {
    let inFlight = 0;
    let abandoned = 0;
    let oldest = 0;
    const now = performance.now();
    for (const inv of this.invocations.values()) {
      if (inv.state === "running") inFlight++;
      if (inv.state !== "abandoned") continue;
      abandoned++;
      oldest = Math.max(oldest, Math.round(now - (inv.abandonedAt ?? now)));
    }
    return {
      in_flight: inFlight,
      abandoned,
      errors: this.errors,
      lag_ms: this.lagMs,
      rss: process.memoryUsage.rss(),
      oldest_abandoned_ms: oldest,
      modules: this.modules.size,
      runs_held: this.runData.size,
      ...this.heldAgeField(),
    };
  }

  /** The health's held_age_ms, in a harness that the engine spawned and
   * whose plugin reports an age (heldAge); nothing otherwise, host mode
   * included. */
  private heldAgeField(): { held_age_ms?: number } {
    if (this.opts.host) return {};
    const ms = this.heldAge();
    return ms === undefined ? {} : { held_age_ms: ms };
  }

  /** What the host plugin's heldAge reports, in whole milliseconds, or
   * undefined when it reports nothing: it has no heldAge, heldAge threw,
   * or it returned something other than a finite number of at least 0,
   * such as a promise. It runs outside every invocation. The first
   * failure goes to stderr, once. */
  private heldAge(): number | undefined {
    // Called only in a spawned harness (heldAgeField), whose plugin is a
    // SpawnedPlugin.
    const plugin = this.opts.plugin as SpawnedPlugin | undefined;
    const f = plugin?.heldAge;
    if (typeof f !== "function") return undefined;
    let v: unknown;
    try {
      // With the plugin as this, as its hooks are called.
      v = invocations.exit(() => f.call(plugin));
    } catch (e) {
      this.heldAgeFailed(`threw: ${e instanceof Error ? e.message : String(e)}`);
      return undefined;
    }
    if (v === undefined) return undefined;
    if (v !== null && typeof v === "object" && typeof (v as { then?: unknown }).then === "function") {
      // A promise is not an age. Its rejection is consumed here, so it is
      // no process-level error and reaches no invocation.
      (v as PromiseLike<unknown>).then(undefined, () => {});
      this.heldAgeFailed("returned a promise, not a number of milliseconds");
      return undefined;
    }
    if (typeof v !== "number" || !Number.isFinite(v) || v < 0) {
      this.heldAgeFailed(`returned ${typeof v === "number" ? String(v) : typeof v}, not a number of milliseconds`);
      return undefined;
    }
    const ms = Math.floor(v);
    return ms > 0 ? ms : undefined;
  }

  private heldAgeReported = false;

  /** Writes why heldAge reported nothing to stderr, the first time only. */
  private heldAgeFailed(why: string) {
    if (this.heldAgeReported) return;
    this.heldAgeReported = true;
    process.stderr.write(`windmill-lite harness: the host plugin's heldAge ${why}; the process reports no held age\n`);
  }

  /** Keeps the run data that m carries, if any, under its run_data_id. A
   * later frame that carries the same data again keeps the first cell. */
  private keepRunData(m: Message) {
    if (m.run_data === undefined || m.run_data === null || m.run_data_id === undefined || m.run_data_id === null) return;
    if (!this.runData.has(m.run_data_id)) this.runData.set(m.run_data_id, { data: deepFreeze(m.run_data) });
  }

  /** Drops the run data that id names, and empties its cell. */
  private dropRunData(id: string) {
    const cell = this.runData.get(id);
    if (cell === undefined) return;
    cell.data = undefined;
    this.runData.delete(id);
  }

  /** Runs fn, the host plugin's code for the run that m is of, with the
   * data that m's run_data_id names as wl.run.data: none for a frame
   * without one, which is of a run without data. */
  private asPlugin<R>(m: Message, fn: () => R): R {
    const cell = typeof m.run_data_id === "string" ? this.runData.get(m.run_data_id) : undefined;
    return pluginRun.run(cell ?? { data: undefined }, fn);
  }

  private invoke(m: Message) {
    if (this.invocations.has(m.id)) throw new ProtocolError("unexpected_message", `invocation ${JSON.stringify(m.id)} is already in flight`);
    this.keepRunData(m);
    if (this.mode === "fresh") {
      if (this.served) throw new ProtocolError("unexpected_message", "a fresh process serves one invocation");
      this.served = true;
    }
    const resources = new InvocationResources();
    const inv: Invocation = { id: m.id, state: "running", controller: new AbortController(), resources, log: undefined! };
    // A log frame goes out once the code that wrote the lines has run on,
    // so lines written together travel together.
    inv.log = new InvocationLog(() => queueMicrotask(() => this.sendLog(inv)));
    this.invocations.set(m.id, inv);
    const env: Record<string, string> = Object.assign(Object.create(null), m.env);
    shadow(env);
    const ctx: InvocationContext = { id: m.id, run: m.run, env, signal: inv.controller.signal, resources, work: resources, log: inv.log, jobIds: jobIdsOf(m.env) };
    // A step's wl.latch goes out ahead of the frame that settles it, after
    // what it wrote before the call, while the engine still waits for it.
    ctx.latch = (text) => {
      if (inv.state !== "running") throw new TypeError("windmill-lite: wl.latch needs an open invocation: this step's outcome is already decided");
      this.sendLog(inv);
      this.sendWarning(inv.id, text, LATCH);
    };
    // Only an invoke that says the run has a budget gets reserve frames.
    if (m.budget === true) ctx.reserve = (bytes) => this.reserveCall(inv, bytes);
    inv.context = ctx;
    // The module loads and the entrypoint runs inside the invocation's
    // context, and in host mode inside the scope the host had when it
    // submitted the run; inside the host plugin's around wrappers, when
    // the engine names any.
    const go = () => invocations.run(ctx, () => (Array.isArray(m.around) && m.around.length > 0 ? this.runAround(m, inv) : this.run(m)));
    const scope = this.scopes.get(m.run);
    // Nothing that goes wrong while one invocation ends may end the
    // process: it would take every co-resident invocation with it.
    (scope ? scope(go) : go())
      .then((o) => this.finish(inv, o))
      .catch((e) => {
        this.diag(`windmill-lite harness: invocation ${JSON.stringify(inv.id)}: ${describe(e)}`);
        this.finish(inv, { outcome: "escaped", exit_code: 1 });
      });
  }

  /** Runs one invocation inside the host plugin's around wrappers that
   * m.around names, outermost first (ADR 0008 H1). Each wrapper calls
   * next() once to run what is inside it, which runs in the invocation's
   * context wherever the wrapper calls next() from; the step's outcome is
   * its own, whatever a wrapper returns. A wrapper that throws, or that never calls
   * next(), is reported in a plugin_error warning, ahead of the frame that
   * settles the invocation, which latches the run; a step that did not
   * run then fails with an error the harness generated. */
  private async runAround(m: Message, inv: Invocation): Promise<Outcome> {
    const plugin = this.opts.plugin;
    const indices = m.around as number[];
    const wrappers = indices.map((i) => plugin?.around?.[i]);
    let result: Outcome | undefined;
    const failed = (index: number, reason: string) => this.sendWarning(inv.id, `around[${index}] at ${m.site}: ${reason}`, PLUGIN_ERROR);
    const missing = indices.filter((_, k) => !wrappers[k]);
    if (missing.length > 0) {
      failed(missing[0], "the harness's host plugin has no such around wrapper");
      return { outcome: "error", body: JSON.stringify({ name: "PluginError", message: "the harness's host plugin has no such around wrapper" }), origin: "harness" };
    }
    const call = { run: m.run, site: m.site, script: m.script, args: m.args as Record<string, unknown>, env: { ...(m.env as Record<string, string>) } };
    const at = async (k: number): Promise<void> => {
      if (k === wrappers.length) {
        result = await this.run(m);
        return;
      }
      let inner: Promise<StepOutcome> | undefined;
      // The async context in which the runtime calls this wrapper: the
      // invocation's, and in host mode the host's scope too.
      const called = AsyncLocalStorage.snapshot();
      // next() runs the step once, while the wrapper runs and the engine
      // still waits for the invocation: once the wrapper has returned, or
      // the invocation was abandoned, a first call starts nothing (H5), so
      // a continuation the wrapper left behind cannot run the step after
      // its failure settled the invocation.
      let closed = false;
      const next = () => {
        if (inner) return inner;
        if (closed || inv.state !== "running") {
          return Promise.reject(new TypeError(`windmill-lite: around[${indices[k]}] at ${m.site} called next() after it returned or its invocation ended`));
        }
        // What runs inside, the step included, does not read this
        // wrapper's wl.run.data; an inner wrapper reads its own.
        const inside = () => pluginRun.exit(() => at(k + 1));
        // A call in this invocation's context runs what is inside there,
        // with every store the wrapper set around the call. A call from
        // any other context, such as a process scope that the plugin
        // captured at load, a callback of a resource it made outside every
        // invocation, or another invocation's context, runs it in the
        // context the wrapper was called in: the step's module and its
        // entrypoint never run outside their invocation.
        const own = invocations.getStore()?.resources === inv.resources;
        return (inner = (own ? inside() : called(inside)).then(() => stepView(result!)));
      };
      try {
        await this.asPlugin(m, () => wrappers[k]!.fn(call, next));
      } catch (e) {
        failed(indices[k], `it threw ${describe(e)}`);
      }
      closed = true;
      if (inner === undefined) failed(indices[k], "it never called next()");
      else await inner.catch(() => {});
    };
    await at(0);
    return result ?? { outcome: "error", body: JSON.stringify({ name: "PluginError", message: "a host plugin's around wrapper did not run the step" }), origin: "harness" };
  }

  /** Answers a host_call with the host plugin's hook: outside every
   * invocation, and in host mode inside the scope the host had when it
   * submitted the run (H11). The reply goes out whatever happens; a
   * failure is its error. */
  private onHostCall(m: Message) {
    const plugin = this.opts.plugin;
    // A reply that carries a run-end answer goes in the first of its forms,
    // tried in this order, that fits max_message: with the answer; without
    // it and with its size; and with the warnings alone as dropped. Each
    // form is built and sent inside the guard, and only a reply over
    // max_message tries the next. When none
    // can go, its error reply has its message cut to fit, as a warning's
    // is, so it always goes; one that cannot go at all is only written to
    // the diagnostics.
    const answerReply = (payload: Record<string, unknown>) => {
      const forms: readonly ReplyForm[] = ["answer", "size", "dropped"];
      let failure: unknown;
      for (const form of forms) {
        try {
          this.send({ t: "host_reply", id: m.id, payload: new Raw(replyText(payload, form)) });
          return;
        } catch (e) {
          failure = e;
          if (!(e instanceof ProtocolError && e.code === "message_too_large")) break;
        }
      }
      const out = fitText((message) => ({ t: "host_reply", id: m.id, error: { code: "plugin_error", message } }), `the answer cannot be sent: ${describe(failure)}`, this.sender.maxMessage);
      try {
        if (out === undefined) throw new Error("not even an empty message fits max_message");
        this.send(out);
      } catch (e) {
        this.diag(`windmill-lite harness: the error reply to host_call ${JSON.stringify(m.id)} cannot be sent: ${describe(e)}`);
      }
    };
    // Every other reply, every hook's error included, keeps its rule: one
    // that cannot be sent is replaced by an attempt to send a plugin_error
    // that says why, whose message is not cut, so it can fail too.
    const reply = (payload: Record<string, unknown> | undefined, error?: { code: string; message: string }) => {
      if (!error && payload?.answer instanceof AnswerText) {
        answerReply(payload);
        return;
      }
      try {
        this.send(error ? { t: "host_reply", id: m.id, error } : { t: "host_reply", id: m.id, payload: new Raw(JSON.stringify(payload)) });
      } catch (e) {
        // An answer too large, or not JSON: the engine hears why.
        this.send({ t: "host_reply", id: m.id, error: { code: "plugin_error", message: `the answer cannot be sent: ${describe(e)}` } });
      }
    };
    this.keepRunData(m);
    if (!plugin) {
      reply(undefined, { code: "unknown_hook", message: "the harness loaded no host plugin" });
      return;
    }
    const answer = () => invocations.exit(() => this.asPlugin(m, () => dispatch(plugin, m.hook, m.run, m.payload as Record<string, unknown>)));
    const scope = this.scopes.get(m.run);
    let p: Promise<Record<string, unknown>>;
    try {
      p = scope ? scope(answer) : answer();
    } catch (e) {
      p = Promise.reject(e);
    }
    p.then(
      (payload) => reply(payload),
      (e) => reply(undefined, e instanceof HostCallFailure ? { code: e.code, message: e.message } : { code: "plugin_error", message: describe(e) }),
    );
  }

  /** Runs one invocation with the wrapper's rules, in the wrapper's order
   * (WR-2). Its module's top-level code, and a failure to load it, come
   * first; then the export is checked, the arguments are bound and
   * hydrated, and the entrypoint is called and awaited, its result
   * serialised. A throw from any of those is caught and shaped (WR-18). */
  private async run(m: Message): Promise<Outcome> {
    if (m.boundary === "native") return this.runNative(m);
    let sig: Signature | undefined;
    let meta: unknown;
    try {
      meta = await this.meta(m.script);
      if (isNative(meta)) return escaped(`windmill-lite: script ${JSON.stringify(m.script)} is built for the native boundary, not bun`);
      sig = signatureOf(meta, m.entry);
    } catch (e) {
      return escaped(`windmill-lite: cannot read the metadata of script ${JSON.stringify(m.script)}: ${describe(e)}`);
    }
    // Windmill's worker fails the job before its process starts when the
    // entrypoint's signature does not parse (WR-7, WR-37), so the module
    // never loads.
    if (sig?.error !== undefined) return { outcome: "error", body: signatureErrorText(sig.error, stepId()), origin: "harness" };
    let mod: Record<string, unknown>;
    try {
      mod = await this.load(m.script, meta);
    } catch (e) {
      // A module that fails to load or evaluate escapes the wrapper
      // (WR-19), and Bun prints its error on the way out, so the error
      // ends the log its tail is taken from. One that called process.exit
      // while it evaluated ends as the exit did, for every invocation of it
      // (D11).
      if (e instanceof ProcessExit) return exited(e.status);
      return escaped(describe(e));
    }
    const fn = mod[m.entry];
    if (typeof fn === "function" && sig === undefined) {
      // A Bun-built module's metadata signs every export of its bundle. A
      // codebase module's cannot always: CommonJS source has no static
      // export list, so a callable export its source does not declare gets
      // an empty parameter list, as Windmill's parser gives a function it
      // does not find in the script's content (WR-6, WR-7).
      if (!isCodebase(meta)) {
        return escaped(`windmill-lite: the bundle records no signature for export ${JSON.stringify(m.entry)} of script ${JSON.stringify(m.script)}`);
      }
      sig = { params: [] };
    }
    let value: unknown;
    const timed = this.timed.get(m.id);
    try {
      // The export check happens where the wrapper makes it, after the
      // import (ADR 0004, entrypoints), in the wrapper-catch shape.
      if (typeof fn !== "function") throw new Error(`${m.entry} function is missing`);
      const argv = bind(sig!.params!, m.args as Record<string, unknown>);
      patchBigInt();
      if (timed) timed.call = Bun.nanoseconds();
      value = await fn(...argv);
      if (timed) timed.ret = Bun.nanoseconds();
    } catch (e) {
      if (e instanceof ProcessExit) return exited(e.status);
      return caught(e);
    }
    try {
      const body = resultText(value);
      if (timed) timed.ser = Bun.nanoseconds();
      return { outcome: "ok", body };
    } catch (e) {
      return caught(e);
    }
  }

  /** Runs one invocation with the native boundary's rules (native.ts): in
   * a realm of its own, so no module state survives it in any mode
   * (WR-41), with outcome ok or error, never escaped (WR-43). */
  private async runNative(m: Message): Promise<Outcome> {
    const c = current()!;
    let meta: unknown;
    try {
      meta = await this.meta(m.script);
    } catch (e) {
      return escaped(`windmill-lite: cannot read the metadata of script ${JSON.stringify(m.script)}: ${describe(e)}`);
    }
    if (!isNative(meta)) return escaped(`windmill-lite: script ${JSON.stringify(m.script)} is not built for the native boundary`);
    const inv = {
      id: m.id,
      script: m.script,
      entry: m.entry,
      args: m.args as Record<string, unknown>,
      env: m.env,
      resources: c.resources,
      stopped: () => this.invocations.get(m.id)?.state !== "running",
    };
    const r = await this.native.run(inv, meta, c, stepId());
    if ("ok" in r) return { outcome: "ok", body: r.ok };
    return r.generated ? { outcome: "error", body: r.error, origin: "harness" } : { outcome: "error", body: r.error };
  }

  /** Loads a script's bundled module once per process (warm module state,
   * ADR 0006), on its first invocation, from the file its metadata names
   * (moduleFile): under shared code, outside fresh mode, its shared-layout
   * module, which makes its own instance of its group's closure when it
   * loads (ADR 0013). The module evaluates in that invocation's context, so
   * its top-level code reads the invocation's environment (WA-1) and
   * writes to its log, and a throw fails it; but the timers, requests and
   * children its evaluation starts belong to the module, which outlives
   * the invocation (D1), so they are registered in no invocation and never
   * fenced (ADR 0004, loading). loadModule keeps that context through the
   * evaluation, its top-level awaits and what it starts. */
  private load(script: string, meta: unknown): Promise<Record<string, unknown>> {
    let p = this.modules.get(script);
    if (!p) {
      const c = current();
      const shared = this.mode !== "fresh" && sharedClosure(meta) !== undefined;
      const evaluate = () => moduleFile(this.opts.bundleDir, script, meta, this.workdir, shared).then(loadModule);
      p = c === undefined ? evaluate() : invocations.run({ ...c, work: undefined }, evaluate);
      this.modules.set(script, p);
    }
    return p;
  }

  /** Reads a script's metadata (scripts/bun/<id>.meta.json, ADR 0010)
   * once per process: the signature of each of its exports, which the
   * build recorded (ADR 0002), its module's form, and its shared code
   * (ADR 0013). It keeps only the fields the runtime reads (runtimeMeta):
   * the rest, a codebase script's metafile above all, would stay in memory
   * for the life of the process. */
  private meta(script: string): Promise<unknown> {
    let p = this.metas.get(script);
    if (!p) {
      p = scriptPath(this.opts.bundleDir, script, ".meta.json").then((path) => Bun.file(path).json()).then(runtimeMeta);
      this.metas.set(script, p);
    }
    return p;
  }

  /** An intercepted process.exit (D11). In a fresh process the process is
   * the invocation, so it exits, as on Windmill, once the log has gone
   * out. In a running invocation it fixes the outcome: empty for status 0,
   * since no result was written (WR-V2), escaped with the status
   * otherwise. The call goes on until the sentinel ends it or is caught,
   * and its end is reported late. In an invocation whose outcome is
   * already fixed, that was abandoned, or that has settled, it changes
   * nothing and is reported as a late error. */
  private onExit(c: InvocationContext, status: number) {
    const inv = c.resources.settled ? undefined : this.invocations.get(c.id);
    if (this.mode === "fresh") {
      this.exitNow(status);
      return;
    }
    if (inv?.state === "running") {
      this.fix(inv, exited(status));
      return;
    }
    this.lateError(c.id, new ProcessExit(status));
  }

  /** Fresh mode: ends the process with status, as the job's process would
   * end, once what its invocation logged has been written, and sends
   * nothing else: no result, late frame or warning. With a synchronous
   * transport the process ends before this returns, so the step's code,
   * its catch and finally blocks included, never runs again (WR-2); a
   * second call, or one after the connection ended, changes nothing. */
  private exitNow(status: number) {
    if (this.stopped || this.exiting) return;
    for (const inv of this.invocations.values()) {
      this.sendLog(inv, true);
      settleInvocation(inv);
    }
    this.end(status);
  }

  /** Ends a fresh process with status once everything queued has been
   * written: at once, through the synchronous transport, when there is one
   * (the harness's); otherwise when the sender has flushed. */
  private end(status: number) {
    this.exiting = true;
    const writeSync = this.opts.transport.writeSync;
    if (writeSync) {
      try {
        this.sender.drainSync((b) => writeSync(b));
      } catch (e) {
        this.diag(`windmill-lite harness: the last frames were not written: ${describe(e)}`);
      }
      exitProcess(status);
    }
    this.sender.whenFlushed(() => this.stop(status));
  }

  /** A process-level error (ADR 0004, the shared-process failure model).
   * One raised in an invocation's context is attributed to it: a running
   * invocation fails as escaped, with exit code 1 (Q-WR-2) and the error's
   * text at the end of its log, while its call may go on; for any other,
   * it is a late error, and its outcome stands (D9). One raised in no
   * invocation's context fails nothing: it is counted in health, written
   * to the diagnostics, and attached as a warning to every invocation in
   * flight. In a fresh process either ends the process with exit code 1,
   * as on Windmill, where nothing handles them; a native invocation's own
   * fails it as a native job's fails it, in either mode (nativeError). */
  private onProcessError(kind: string, e: unknown, promise?: unknown) {
    this.guard(`a ${kind}`, () => this.processError(kind, e, promise));
  }

  /** Runs a report that must never throw: from a process-level handler, an
   * exception would reach the other handler, and one thrown from there
   * ends the process (Bun exits 7), which item 1 forbids. */
  private guard(what: string, report: () => void) {
    try {
      report();
    } catch (err) {
      try {
        this.diag(`windmill-lite harness: could not report ${what}: ${describe(err)}`);
      } catch {
        // Nothing is left to report it to.
      }
    }
  }

  private processError(kind: string, e: unknown, promise?: unknown) {
    const c = current();
    // A native invocation's errors are its own, by its async context or,
    // for a rejection, which has none, by the realm of its promise.
    const job = c !== undefined ? this.native.jobOfContext(c) : kind === "unhandledRejection" ? this.native.jobOfPromise(promise) : undefined;
    if (job !== undefined) {
      this.nativeError(job, e, kind);
      return;
    }
    if (this.mode === "fresh") {
      this.diag(`windmill-lite harness: ${kind}: ${describe(e)}`);
      for (const inv of this.invocations.values()) inv.log.lines(describe(e));
      this.exitNow(1);
      return;
    }
    if (c !== undefined) {
      this.diag(`windmill-lite harness: ${kind} in invocation ${JSON.stringify(c.id)}: ${describe(e)}`);
      const inv = c.resources.settled ? undefined : this.invocations.get(c.id);
      if (inv?.state === "running") this.fix(inv, escaped(describe(e)));
      else this.lateError(c.id, e);
      return;
    }
    this.errors++;
    this.diag(`windmill-lite harness: ${kind} that no invocation owns: ${describe(e)}`);
    const message = `${kind}: ${describe(e)}`;
    for (const inv of this.invocations.values()) {
      // What the invocation wrote before the error goes out first.
      this.sendLog(inv);
      this.sendWarning(inv.id, message);
    }
  }

  /** A process-level error of a native invocation: it fails a running one
   * with its WR-43 error object, as a rejection nobody handles or a throw
   * from a timer fails a native job (the outcome is fixed and the call goes
   * on); for any other, it is a late error. */
  private nativeError(job: NativeJob, e: unknown, kind: string) {
    const id = job.inv.id;
    this.diag(`windmill-lite harness: ${kind} in native invocation ${JSON.stringify(id)}: ${describe(e)}`);
    const inv = job.inv.resources.settled ? undefined : this.invocations.get(id);
    if (inv?.state === "running") this.fix(inv, { outcome: "error", body: job.errorText(e) });
    else this.lateError(id, e, () => job.errorText(e));
  }

  /** What the native boundary handed over untracked that no unsettled
   * job counts (Native.untracked): one handed to a native invocation
   * after it settled is written to the diagnostics; one handed out in no
   * invocation's context is reported as an unattributed error is, as a
   * warning to every invocation in flight, but counts in no health. */
  private untracked(job: NativeJob | undefined, kind: string) {
    if (job !== undefined) {
      this.diag(`windmill-lite harness: native invocation ${JSON.stringify(job.inv.id)} was handed ${kind} after it settled, which the native boundary does not track`);
      return;
    }
    const message = `the native boundary handed out ${kind} in no invocation's context, so it is not tracked (ADR 0001, D5)`;
    this.diag(`windmill-lite harness: ${message}`);
    for (const inv of this.invocations.values()) this.sendWarning(inv.id, message, NATIVE_UNTRACKED);
  }

  /** Sends a warning, its message cut to fit max_message: the error's
   * text can be as long as the step made it. A warning that cannot fit at
   * all is only written to the diagnostics. It never throws. */
  private sendWarning(id: string, message: string, code = UNATTRIBUTED) {
    const m = fitString({ t: "warning", id, code, message: "" }, "message", message, this.sender.maxMessage);
    if (m === undefined) {
      this.diag(`windmill-lite harness: a warning for invocation ${JSON.stringify(id)} does not fit max_message`);
      return;
    }
    try {
      this.send(m);
    } catch (err) {
      this.diag(`windmill-lite harness: ${describe(err)}`);
    }
  }

  /** Sends the lines inv's log holds as log frames, each within
   * LOG_FRAME bytes and max_message; a line too long for one frame is cut,
   * ending in "…". With all, a line still unfinished goes too: the frame
   * that follows ends what the invocation said. It never throws. */
  private sendLog(inv: Invocation, all = false) {
    const lines = inv.log.take(all);
    if (lines.length === 0 || this.closing()) return;
    const limit = Math.min(LOG_FRAME, this.sender.maxMessage);
    const base = encode({ t: "log", id: inv.id, lines: [] }).length;
    let batch: string[] = [];
    let size = base;
    const flush = () => {
      if (batch.length === 0) return;
      try {
        this.sender.send({ t: "log", id: inv.id, lines: batch });
      } catch (e) {
        this.diag(`windmill-lite harness: a log frame of invocation ${JSON.stringify(inv.id)}: ${describe(e)}`);
      }
      batch = [];
      size = base;
    };
    for (let line of lines) {
      let n = Buffer.byteLength(JSON.stringify(line)) + 1;
      if (base + n > limit) {
        line = cutToFit(line, limit - base - 1);
        if (line === "") continue;
        n = Buffer.byteLength(JSON.stringify(line)) + 1;
      }
      if (size + n > limit) flush();
      batch.push(line);
      size += n;
    }
    flush();
  }

  /** The tail of an escaped outcome, and whatever ends the log before it:
   * the error the process would have printed, then every line not yet
   * sent, unfinished ones included, so that the log frames come before
   * the frame that reports the outcome. */
  private endLog(inv: Invocation, o: Outcome): string {
    if (o.outcome === "escaped" && o.print) inv.log.lines(o.print);
    this.sendLog(inv, true);
    return inv.log.tail();
  }

  /** Reports a running invocation's outcome while its call goes on: a
   * result frame with settled false. The call's end is reported late. */
  private fix(inv: Invocation, o: Outcome) {
    if (this.closing()) return;
    inv.state = "fixed";
    const tail = this.endLog(inv, o);
    for (const msg of [
      { t: "result", id: inv.id, ...rawBody(o, tail), settled: false },
      { t: "result", id: inv.id, outcome: "escaped", tail: "", exit_code: "exit_code" in o ? o.exit_code : 1, settled: false },
    ]) {
      try {
        this.sender.send(msg);
        return;
      } catch (e) {
        this.diag(`windmill-lite harness: ${e instanceof ProtocolError ? e.message : describe(e)}`);
      }
    }
    this.stop(EXIT.unreportable);
  }

  /** Reports an error of an invocation whose outcome is already fixed, as
   * a late error that settles nothing (D9). Its body is the error's WR-18
   * object (a native invocation's WR-43 one), or none when that cannot be
   * built. */
  private lateError(id: string, e: unknown, text: () => string = () => errorText(e, stepContext(process.env))) {
    let body: Raw | undefined;
    try {
      body = new Raw(text());
    } catch {
      body = undefined;
    }
    const inv = this.invocations.get(id);
    if (inv) this.sendLog(inv, true);
    // One too large for max_message goes without its body.
    for (const b of body === undefined ? [undefined] : [body, undefined]) {
      try {
        this.send({ t: "late", id, kind: "error", body: b, settled: false });
        return;
      } catch (err) {
        this.diag(`windmill-lite harness: ${describe(err)}`);
      }
    }
  }

  /** Announces a child group of invocation id to the engine (a child
   * frame) and writes it at once, on the host's child channel (children)
   * or through the synchronous transport (the spawned harness's), so it
   * reaches the engine whatever the step's code does next, a blocked event
   * loop or a backed-up socket included; the engine then kills the group
   * on the invocation's timeout or cancellation, at its settlement and when
   * the process ends (WR-55). A failure is written to the
   * diagnostics, and the spawn goes on. */
  private announceChild(id: string, pid: number, token?: string) {
    if (this.closing()) return;
    try {
      // A host's socket may hold bytes it has not written yet, which a
      // synchronous write would overtake: its own channel takes the frame.
      if (this.opts.children) {
        this.opts.children(frame(encode({ t: "child", id, pid, token })));
        return;
      }
      this.sender.send({ t: "child", id, pid, token });
      const writeSync = this.opts.transport.writeSync;
      if (writeSync) this.sender.flushFramesSync((b) => writeSync(b));
    } catch (e) {
      this.diag(`windmill-lite harness: a child frame was not written: ${describe(e)}`);
    }
  }

  /** Abandons a running invocation. A cancel that crossed the result of an
   * invocation whose outcome is already fixed changes nothing. The cancel
   * is the engine's timeout or cancellation, which kills the job's process
   * group on Windmill (WR-55, WR-37): the engine kills the invocation's
   * announced children, and any it announces later at once, so the
   * harness stops counting them; the call itself goes on (D9).
   * windmill-lite has no log limit, WR-37's third trigger. */
  private cancel(m: Message) {
    const inv = this.invocations.get(m.id);
    if (inv?.state !== "running") return;
    inv.state = "abandoned";
    inv.abandonedAt = performance.now();
    inv.resources.revoke("child");
    inv.controller.abort(m.reason);
  }

  /** Sends a platform frame for a facade fetch and waits for its reply.
   * When signal aborts first, the call rejects with its reason and the
   * reply is dropped when it comes: the engine has the request already. */
  private platformCall(c: PlatformCall, signal: AbortSignal): Promise<PlatformAnswer> {
    if (this.closing()) return Promise.reject(new TypeError("windmill-lite: the engine connection is closed"));
    if (signal.aborted) return Promise.reject(signal.reason);
    // What the invocation wrote before the call goes out first.
    const inv = this.invocations.get(c.inv);
    if (inv) this.sendLog(inv);
    const id = `p${++this.platformSeq}`;
    return new Promise((resolve, reject) => {
      const call: PendingCall = { resolve, reject };
      this.platformCalls.set(id, call);
      try {
        this.send({ t: "platform", id, inv: c.inv, method: c.method, url: c.url, headers: c.headers, body: c.body });
      } catch (e) {
        this.platformCalls.delete(id);
        reject(e as Error);
        return;
      }
      signal.addEventListener(
        "abort",
        () => {
          if (this.platformCalls.get(id) !== call) return;
          this.platformCalls.set(id, DISCARD);
          reject(signal.reason);
        },
        { once: true },
      );
    });
  }

  /** Sends a reserve frame for a step's wl.reserve and waits for its
   * reply, which the engine always sends. */
  private reserveCall(inv: Invocation, bytes: number): Promise<void> {
    if (inv.state !== "running") return Promise.reject(new TypeError("windmill-lite: wl.reserve needs an open invocation: this step's outcome is already decided"));
    if (this.closing()) return Promise.reject(new TypeError("windmill-lite: the engine connection is closed"));
    const id = `r${++this.reserveSeq}`;
    return new Promise((resolve, reject) => {
      this.reserves.set(id, { resolve, reject });
      try {
        this.send({ t: "reserve", id, inv: inv.id, bytes });
      } catch (e) {
        this.reserves.delete(id);
        reject(e as Error);
      }
    });
  }

  private onReserveReply(m: Message) {
    const call = this.reserves.get(m.id);
    if (!call) throw new ProtocolError("unexpected_message", `reserve_reply for unknown request ${JSON.stringify(m.id)}`);
    this.reserves.delete(m.id);
    if (typeof m.refused === "string") call.reject(new RangeError(m.refused));
    else call.resolve();
  }

  private onPlatformReply(m: Message) {
    const call = this.platformCalls.get(m.id);
    if (!call) throw new ProtocolError("unexpected_message", `platform_reply for unknown request ${JSON.stringify(m.id)}`);
    this.platformCalls.delete(m.id);
    if (call !== DISCARD) call.resolve({ status: m.status, headers: m.headers, body: m.body });
  }

  /** Host mode: submits a run of the flow or script at path with args, a
   * JSON object's text, and resolves with its outcome, or rejects with a
   * RunError when the engine does not start it. The run's id is a fresh
   * UUID, which the engine uses as the run's id. The scope the caller has
   * now is captured, and every invocation of the run re-enters it (H11).
   * intercept, a JSON object's text, maps module ids to the results that
   * stand in for them (H1's static form). onSettled is called once the
   * run has settled (run_settled, after its outcome): every invocation it
   * started has settled, which may be never (ADR 0004 host mode item 5). */
  submit(
    kind: "flow" | "script",
    path: string,
    args: string,
    fields: RunFields = {},
    onSettled?: () => void,
  ): { id: string; done: Promise<RunOutcome> } {
    if (!this.opts.host) throw new Error("windmill-lite: runs are submitted only in host mode");
    if (!this.welcomed || this.stopped) throw new Error("windmill-lite: the engine is not connected");
    const id = crypto.randomUUID();
    // The host's own stores, without the plugin's run data: a run that a
    // plugin hook submits is not the hook's run.
    const scope = pluginRun.exit(() => AsyncLocalStorage.snapshot());
    const done = new Promise<RunOutcome>((resolve, reject) => {
      this.runs.set(id, { resolve, reject });
      this.scopes.set(id, scope);
      // onSettled is a host hook of the run, so it runs in the scope the
      // run was submitted in (H11), outside every invocation; the handler
      // keeps that scope until the run settles, is refused, or the
      // connection ends.
      if (onSettled) this.settledHandlers.set(id, () => scope(() => invocations.exit(onSettled)));
      try {
        const { intercept, write_capable, halt_before, halt_after, identity, run_data, ...budgets } = fields;
        const selectors = (s: Selector[] | undefined) => (s === undefined ? undefined : new Raw(JSON.stringify(s)));
        this.send({
          t: "run",
          id,
          kind,
          path,
          args: new Raw(args),
          intercept: intercept === undefined ? undefined : new Raw(intercept),
          write_capable: selectors(write_capable),
          halt_before: selectors(halt_before),
          halt_after: selectors(halt_after),
          ...budgets,
          identity: identity === undefined ? undefined : new Raw(identity),
          run_data: run_data === undefined ? undefined : new Raw(run_data),
        });
      } catch (e) {
        this.runs.delete(id);
        this.scopes.delete(id);
        this.settledHandlers.delete(id);
        reject(e as Error);
      }
    });
    return { id, done };
  }

  /** Host mode: asks the engine to drain (ADR 0004 host mode item 3): it
   * starts no new run, answering each with a RunError "draining", and
   * says bye once the runs in flight have ended, when onBye is called. */
  drainEngine(onBye: () => void) {
    if (!this.opts.host) throw new Error("windmill-lite: only a host drains its engine");
    if (this.onBye) throw new Error("windmill-lite: the engine is already draining");
    this.onBye = onBye;
    // Behind every run submitted before it, whole: the engine starts each
    // of them, and says bye only once they have ended.
    if (!this.closing()) this.sender.sendAfter({ t: "drain" }, "run:");
  }

  /** Host mode: cancels a run this process submitted. */
  cancelRun(id: string) {
    if (this.runs.has(id)) this.send({ t: "run_cancel", id });
  }

  private onRunDone(m: Message) {
    const run = this.runs.get(m.id);
    if (!this.opts.host || !run) throw new ProtocolError("unexpected_message", `run_done for unknown run ${JSON.stringify(m.id)}`);
    this.runs.delete(m.id);
    if (m.error) {
      // Not started: it never settles either.
      this.scopes.delete(m.id);
      this.settledHandlers.delete(m.id);
      run.reject(new RunError(m.error.code, m.error.message));
      return;
    }
    const warnings = Array.isArray(m.warnings)
      ? m.warnings.map((w: { code?: unknown; message?: unknown }) => ({ code: String(w?.code ?? ""), message: String(w?.message ?? "") }))
      : [];
    run.resolve({
      status: m.status,
      result: m.result === undefined ? undefined : JSON.stringify(m.result),
      may_have_mutated: m.may_have_mutated === true,
      warnings,
      latched: typeof m.latched === "string" ? m.latched : undefined,
      deviations: Array.isArray(m.deviations) ? m.deviations : [],
      cancel_cause: typeof m.cancel_cause === "string" ? m.cancel_cause : undefined,
      // A run_done keeps an answer of JSON null; an absent one is none.
      ...(m.answer === undefined ? {} : { answer: JSON.stringify(m.answer) }),
    });
  }

  /** A run settled (ADR 0004 host mode item 5): its handler runs outside
   * every invocation, and what it throws is only written to the
   * diagnostics. */
  private onRunSettled(m: Message) {
    if (!this.opts.host || this.runs.has(m.id)) throw new ProtocolError("unexpected_message", `run_settled for run ${JSON.stringify(m.id)}, which has no outcome`);
    const on = this.settledHandlers.get(m.id);
    this.settledHandlers.delete(m.id);
    // The run's scope was kept for its host plugin's hooks, onRunSettled
    // among them, which come before this frame.
    this.scopes.delete(m.id);
    if (on) this.guard("a run's onSettled", on);
  }

  /** Reports how the entrypoint call ended: as the result, or, for an
   * invocation that was abandoned or whose outcome was fixed early, as the
   * late frame that settles it. The invocation stays in flight until one
   * such frame is queued. When the outcome is larger than max_message, a
   * smaller frame that fits takes its place: an escaped result whose tail
   * says why, then one with no tail; for a late end, a late error without
   * a body. If none fits, the connection ends, and the engine settles the
   * invocation with the process. A result above max_message is refused
   * by the protocol's limit, not by Windmill's size limits, which are the
   * engine's at completion (WR-15).
   *
   * Settling it is the D9 fence: what the invocation still has registered
   * is reported first, in a left_behind warning, and then revoked; its log
   * is closed. A fresh process then ends, as the job's process ends right
   * after the wrapper writes its result (WR-2). */
  private finish(inv: Invocation, o: Outcome) {
    const timed = this.timed.get(inv.id);
    this.timed.delete(inv.id);
    if (this.closing() || this.invocations.get(inv.id) !== inv) return;
    const tail = this.endLog(inv, o);
    const left = inv.resources.pending();
    if (Object.keys(left).length > 0) {
      const counts = Object.entries(left)
        .map(([k, n]) => `${n} ${k}`)
        .join(", ");
      try {
        this.send({ t: "warning", id: inv.id, code: LEFT_BEHIND, message: `left at settlement: ${counts}`, left });
      } catch (e) {
        this.diag(`windmill-lite harness: ${describe(e)}`);
      }
    }
    // What the native boundary handed it untracked is reported the same
    // way (ADR 0001, D5).
    const job = inv.context === undefined ? undefined : this.native.jobOfContext(inv.context);
    const untracked = job?.untracked ?? {};
    if (Object.keys(untracked).length > 0) {
      try {
        this.send({ t: "warning", id: inv.id, code: NATIVE_UNTRACKED, message: job!.untrackedText()!, untracked });
      } catch (e) {
        this.diag(`windmill-lite harness: ${describe(e)}`);
      }
    }
    const running = inv.state === "running";
    for (const msg of this.terminalFrames(inv, o, tail)) {
      try {
        this.sender.send(msg);
        if (timed && running) timingSink()?.push({ ...timed, sent: Bun.nanoseconds() } as InvocationTiming);
        this.invocations.delete(inv.id);
        settleInvocation(inv);
        // A fresh process ends once its result has been written, as the
        // wrapper exits right after writing it (WR-2): a frame the socket
        // did not take at once must not be cut off.
        if (this.mode === "fresh") this.end(EXIT.ok);
        return;
      } catch (e) {
        this.diag(`windmill-lite harness: ${e instanceof ProtocolError ? e.message : describe(e)}`);
      }
    }
    this.diag(`windmill-lite harness: no frame that ends invocation ${JSON.stringify(inv.id)} fits; ending the connection`);
    this.stop(EXIT.unreportable);
  }

  private terminalFrames(inv: Invocation, o: Outcome, tail: string): Outgoing[] {
    if (inv.state !== "running") {
      const kind = o.outcome === "ok" ? "result" : "error";
      const full: Outgoing = { t: "late", id: inv.id, kind, body: "body" in o ? new Raw(o.body) : undefined, settled: true };
      return [full, { t: "late", id: inv.id, kind: "error", settled: true }];
    }
    const escaped = (tail: string): Outgoing => ({ t: "result", id: inv.id, outcome: "escaped", tail, exit_code: 1, settled: true });
    return [
      { t: "result", id: inv.id, ...rawBody(o, tail), settled: true },
      escaped(`result exceeds the protocol's maximum message size of ${this.sender.maxMessage} bytes`),
      escaped(""),
    ];
  }

  /** bye is the last frame: heartbeats stop, everything queued goes out
   * first, and nothing is sent after it. */
  private drain() {
    if (this.heartbeat) realTimers.clearInterval(this.heartbeat);
    this.heartbeat = undefined;
    this.sender.whenFlushed(() => {
      this.send({ t: "bye" });
      this.byeSent = true;
      this.sender.whenFlushed(() => this.stop(EXIT.ok));
    });
  }

  private send(m: Outgoing) {
    if (!this.closing()) this.sender.send(m);
  }

  /** Nothing more is sent: the connection ended, bye went out, or a fresh
   * process is ending. */
  private closing(): boolean {
    return this.stopped || this.byeSent || this.exiting;
  }

  private protocolError(e: unknown) {
    this.diag(`windmill-lite harness: ${e instanceof ProtocolError ? e.message : describe(e)}`);
    this.stop(EXIT.protocol);
  }

  private stop(code: number) {
    if (this.stopped) return;
    this.stopped = true;
    if (this.heartbeat) realTimers.clearInterval(this.heartbeat);
    for (const inv of this.invocations.values()) {
      inv.controller.abort("harness_exit");
      settleInvocation(inv);
    }
    const lost = new Error("windmill-lite: the engine connection ended");
    for (const c of this.platformCalls.values()) if (c !== DISCARD) c.reject(lost);
    for (const c of this.reserves.values()) c.reject(lost);
    for (const r of this.runs.values()) r.reject(lost);
    this.platformCalls.clear();
    this.reserves.clear();
    this.runs.clear();
    this.scopes.clear();
    this.settledHandlers.clear();
    // No run_released comes any more: the data of every run goes now.
    for (const id of [...this.runData.keys()]) this.dropRunData(id);
    this.opts.transport.end();
    this.opts.exit(code);
  }
}

/** text, from the start, as long as its JSON string spells in at most
 * limit bytes, ending in "…" when cut; it never splits a surrogate pair. */
function cutToFit(text: string, limit: number): string {
  const size = (t: string) => Buffer.byteLength(JSON.stringify(t));
  if (size(text) <= limit) return text;
  if (size("…") > limit) return "";
  let lo = 0;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    let k = mid;
    if (k > 0 && k < text.length && /[\uD800-\uDBFF]/.test(text[k - 1])) k--;
    if (size(text.slice(0, k) + "…") <= limit) lo = mid;
    else hi = mid - 1;
  }
  let k = lo;
  if (k > 0 && k < text.length && /[\uD800-\uDBFF]/.test(text[k - 1])) k--;
  return text.slice(0, k) + "…";
}

/** The message m with its string field set to as much of text, from the
 * start, as keeps the message's canonical payload within limit bytes,
 * ending in "…" when cut; undefined when not even an empty string fits. A
 * cut never splits a surrogate pair. */
export function fitString(m: Outgoing, field: string, text: string, limit: number): Outgoing | undefined {
  return fitText((t) => ({ ...m, [field]: t }), text, limit);
}

/** The message that build makes of as much of text, from the start, as
 * keeps its canonical payload within limit bytes, ending in "…" when cut;
 * undefined when not even an empty string fits. fitString's rule, for a
 * string anywhere in the message, such as a host_reply's error message. */
export function fitText(build: (text: string) => Outgoing, text: string, limit: number): Outgoing | undefined {
  const size = (t: string) => encode(build(t)).length;
  if (size(text) <= limit) return build(text);
  const cut = (k: number) => {
    if (k > 0 && k < text.length && /[\uD800-\uDBFF]/.test(text[k - 1])) k--;
    return text.slice(0, k) + "…";
  };
  if (size(cut(0)) > limit) return size("") <= limit ? build("") : undefined;
  let lo = 0;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (size(cut(mid)) <= limit) lo = mid;
    else hi = mid - 1;
  }
  return build(cut(lo));
}

function rawBody(o: Outcome, tail: string): Record<string, unknown> {
  switch (o.outcome) {
    case "escaped":
      return { outcome: o.outcome, tail, exit_code: o.exit_code };
    case "empty":
      return { outcome: o.outcome };
    case "error":
      // An origin left undefined is not written.
      return { outcome: o.outcome, body: new Raw(o.body), origin: o.origin };
    default:
      return { outcome: o.outcome, body: new Raw(o.body) };
  }
}

/** Whether a script's metadata says it was built for the native boundary. */
function isNative(meta: unknown): boolean {
  const m = meta as { boundary?: unknown; native?: unknown } | null;
  return m?.boundary === "native" && typeof m.native === "object" && m.native !== null;
}

/** An outcome that escaped the wrapper's error shaping (WR-19), with exit
 * code 1 until Q-WR-2 is recorded. text is what the process would have
 * printed on its way out: it ends the invocation's log, whose last
 * TAIL_LENGTH characters are the tail (WR-20). */
function escaped(text: string, exitCode = 1): Outcome {
  return { outcome: "escaped", exit_code: exitCode, print: text };
}

/** The outcome of process.exit(status): empty for 0, since no result was
 * written (WR-V2); escaped with the status otherwise, its tail the log as
 * it stands, since Bun prints nothing. */
function exited(status: number): Outcome {
  return status === 0 ? { outcome: "empty" } : { outcome: "escaped", exit_code: status };
}

/** The outcome of a caught throw: an error with WR-18's object. The
 * wrapper first prints the exception to stderr, so it reaches the logs.
 * When the object cannot be built or serialised (null or undefined thrown,
 * a throwing getter, a cycle in extra), the failure escapes the error
 * shaping, as in WR-19. */
function caught(e: unknown): Outcome {
  try {
    console.error(e);
  } catch {
    // Printing is for the logs; it never changes the outcome.
  }
  try {
    return { outcome: "error", body: errorText(e, stepContext(process.env)) };
  } catch (inner) {
    return escaped(describe(inner));
  }
}

/** The step id the worker's own errors carry: WM_FLOW_STEP_ID as the
 * invocation sees it, when it is not empty (WR-37). It is read through the
 * environment view, in the invocation's context, as a wrapper error reads
 * its step context keys (WR-18). */
function stepId(): string | undefined {
  return process.env.WM_FLOW_STEP_ID || undefined;
}

/** An error as the harness's own texts give it (diagnostics, warnings, a
 * fresh process's log, an escaped invocation's tail): an Error's stack,
 * whose first line names the error and its message, or the value as text.
 * It never throws. */
export function describe(e: unknown): string {
  try {
    if (!(e instanceof Error)) return String(e);
    return e.stack ?? `${e.name}: ${e.message}`;
  } catch {
    return "(an error that cannot be printed)";
  }
}

/** A file of an inventory id: scripts/bun/<id><ext> in the bundle
 * (ADR 0010), its module (.mjs) or its metadata (.meta.json). An id is one
 * or more `/`-separated segments, none empty, `.` or `..`. */
async function scriptPath(bundleDir: string, script: string, ext: string): Promise<string> {
  return join(bundleDir, "scripts", "bun", ...idSegments(script)) + ext;
}

/** The fields of a script's metadata that the runtime reads. */
const RUNTIME_META = ["bundler", "format", "boundary", "native", "signatures", "shared"] as const;

/** A script's metadata with only the fields the runtime reads. */
export function runtimeMeta(meta: unknown): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  if (meta === null || typeof meta !== "object") return out;
  for (const k of RUNTIME_META) if (Object.hasOwn(meta, k)) out[k] = (meta as Record<string, unknown>)[k];
  return out;
}

/** The closure of a script's shared code, or undefined for a script
 * without it or one that keeps its per-script bundle (ADR 0013). */
export function sharedClosure(meta: unknown): string | undefined {
  const c = (meta as { shared?: { closure?: unknown } } | null)?.shared?.closure;
  return typeof c === "string" && c !== "" ? c : undefined;
}

/** What a shared-layout module passes for its instance of a closure: its
 * module and exports (a CommonJS module's; an ES module has neither),
 * require, file names and, for an ES module, import.meta. */
type ClosureScope = { module?: unknown; exports?: unknown; require?: unknown; filename?: unknown; dirname?: unknown; meta?: unknown };

/** A closure file's export: a factory that runs the closure with a step
 * module's scope, whose entry hands over, through CLOSURE_TABLE, a table
 * from each dependency module's key to the function that initialises it in
 * that instance and returns its exports. A CommonJS closure file's factory
 * takes the step's module and exports first; an ES module closure file
 * (<id>.mjs, an ES module codebase group's) binds neither, as its
 * dependencies' ES module per-script bundle does not. */
type ClosureFactory = (module: unknown, exports: unknown, require: unknown, filename: unknown, dirname: unknown, meta: unknown) => void;
type ModuleClosureFactory = (require: unknown, filename: unknown, dirname: unknown, meta: unknown) => void;

/** The global property a closure's entry puts its table on while the
 * closure runs (the build's ClosureTable). */
const CLOSURE_TABLE = Symbol.for("windmill-lite.closure-table");

/** Installs the process-wide registry of the closures of shared code (ADR
 * 0013), globalThis[Symbol.for("windmill-lite.closures")]: instance(id,
 * scope) loads the bundle's scripts/bun/closures/<id>.cjs (or <id>.mjs)
 * once per process
 * and returns an accessor of a fresh instance of it, made with the
 * calling module's scope (its module, exports, require, file names and
 * import.meta, which the instance's dependency code sees as in the
 * module's per-script bundle), so each step module that calls it has module
 * state of its own while the closure's code is compiled once. The accessor
 * returns a dependency module's exports by its key, initialising the
 * module in that instance the first time. Loading a closure runs none of
 * its modules, so no invocation owns anything it starts. */
export function installClosures(bundleDir: string): void {
  const key = Symbol.for("windmill-lite.closures");
  if (Object.hasOwn(globalThis, key)) return;
  const dir = join(bundleDir, "scripts", "bun", "closures");
  const load = createRequire(join(dir, "index.cjs"));
  const factories = new Map<string, (scope: ClosureScope | undefined) => void>();
  const registry = {
    instance(id: string, scope: ClosureScope): (key: string) => unknown {
      if (typeof id !== "string" || !/^[a-z0-9-]+$/.test(id)) throw new Error(`windmill-lite: no closure ${JSON.stringify(id)}`);
      let factory = factories.get(id);
      if (factory === undefined) {
        const esm = existsSync(join(dir, id + ".mjs"));
        const f = esm ? (load(join(dir, id + ".mjs")) as { default?: unknown }).default : load(join(dir, id + ".cjs"));
        if (typeof f !== "function") throw new Error(`windmill-lite: the closure ${id} is not a factory`);
        factory = esm
          ? (sc) => (f as ModuleClosureFactory)(sc?.require, sc?.filename, sc?.dirname, sc?.meta)
          : (sc) => (f as ClosureFactory)(sc?.module, sc?.exports, sc?.require, sc?.filename, sc?.dirname, sc?.meta);
        factories.set(id, factory);
      }
      let table: Record<string, unknown>;
      try {
        factory(scope);
        table = (globalThis as Record<symbol, unknown>)[CLOSURE_TABLE] as Record<string, unknown>;
      } finally {
        delete (globalThis as Record<symbol, unknown>)[CLOSURE_TABLE];
      }
      if (table === null || typeof table !== "object") throw new Error(`windmill-lite: the closure ${id} gave no table of modules`);
      return (k: string) => {
        const init = Object.hasOwn(table, k) ? table[k] : undefined;
        if (typeof init !== "function") throw new Error(`windmill-lite: the closure ${id} has no module ${JSON.stringify(k)}`);
        return init();
      };
    },
  };
  Object.defineProperty(globalThis, key, { value: Object.freeze(registry), enumerable: false });
}

/** Whether a script's metadata is a codebase script's, which esbuild
 * bundled. */
function isCodebase(meta: unknown): boolean {
  return (meta as { bundler?: unknown } | null)?.bundler === "esbuild";
}

/** The file a script's module loads from. A module of the Bun build is
 * scripts/bun/<id>.mjs in the bundle. A codebase script's (its metadata's
 * bundler is esbuild) is scripts/bun/<id>.cjs for CommonJS,
 * which Bun's CommonJS loader runs (D13), or .mjs for ESM; it loads from a
 * copy in the working directory, as Windmill places a codebase bundle as
 * main.js in the job directory beside its assets (WR-50), so its
 * __dirname, __filename and import.meta, and the relative paths its own
 * require resolves at run time, are the working directory's. The copy is
 * named by a digest of the id, with a leading dot. With shared, the
 * script's shared-layout module, scripts/bun/<id>.shared.mjs or
 * .shared.cjs, loads in its place, from the same copy for a codebase
 * script (ADR 0013). */
export async function moduleFile(bundleDir: string, script: string, meta: unknown, workdir: string, shared = false): Promise<string> {
  const m = meta as { bundler?: unknown; format?: unknown } | null;
  const ext = m?.format === "cjs" ? ".cjs" : ".mjs";
  const file = await scriptPath(bundleDir, script, (shared ? ".shared" : "") + ext);
  if (!isCodebase(meta)) return file;
  const copy = join(workdir, ".windmill-lite-" + new Bun.CryptoHasher("sha256").update(script).digest("hex").slice(0, 16) + ext);
  copyFileSync(file, copy);
  return copy;
}

/** Loads the module at path and returns its namespace, evaluating it in
 * the caller's async context. Bun 1.4.3 evaluates a module that import()
 * loads outside every async context (1.3.10 kept the caller's), and one
 * that require() loads inside the caller's. So require() evaluates it, and
 * import() of the same file then returns the namespace it always did,
 * without evaluating the module again. What require() returns is dropped,
 * so an exported then, or a CommonJS module's thenable exports, is called
 * or awaited by import() alone, as before. A top-level await still
 * pending makes require() throw a TypeError once the evaluation has
 * started, in that context, and import() waits for that evaluation. An ES
 * module's failure stays with the module, so import() rejects with the
 * same error; a CommonJS module's does not, and import() would evaluate
 * the module again, so its error is thrown as it is. */
export async function loadModule(path: string): Promise<Record<string, unknown>> {
  try {
    require(path);
  } catch (e) {
    if (path.endsWith(".cjs")) throw e;
  }
  return import(pathToFileURL(path).href);
}

/** Extracts a bundle's codebase assets, assets/ in the bundle (ADR 0010),
 * into the working directory at their paths there, before any module
 * loads: Windmill unpacks them beside main.js in the job directory, which
 * is its working directory (WR-50); here every codebase entry's assets
 * share the process's one working directory (D10). The bundle holds only
 * regular files and directories. */
export function extractAssets(bundleDir: string, workdir: string) {
  const root = join(bundleDir, "assets");
  const walk = (rel: string) => {
    let entries;
    try {
      entries = readdirSync(join(root, rel), { withFileTypes: true });
    } catch (e) {
      if (rel === "" && (e as { code?: string }).code === "ENOENT") return;
      throw e;
    }
    for (const d of entries) {
      const r = rel === "" ? d.name : join(rel, d.name);
      if (d.isDirectory()) {
        walk(r);
      } else if (d.isFile()) {
        mkdirSync(dirname(join(workdir, r)), { recursive: true });
        copyFileSync(join(root, r), join(workdir, r));
      } else {
        throw new Error(`assets/${r} is not a regular file`);
      }
    }
  };
  walk("");
}

/** The segments of an inventory id or a host-provided module's id, which
 * name files below the bundle. */
function idSegments(id: string): string[] {
  const segs = id.split("/");
  if (id === "" || segs.some((s) => s === "" || s === "." || s === ".." || s.includes("\\") || s.includes("\0"))) {
    throw new Error(`invalid script id ${JSON.stringify(id)}`);
  }
  return segs;
}

/** The registry of host-provided modules: a Map from the module's key, as
 * the host contract names it, to its exports, which every shim reads
 * (ADR 0010, D12). */
export const HOST_MODULES = Symbol.for("windmill-lite.hostModules");

/** The export under which a copy that esbuild builds in a group's module
 * gives a view of its module's exports, whose properties read the
 * module's bindings (internal/bundle's CopyExports). The registry takes
 * that view in place of the copy's namespace when the copy exports it and
 * nothing else, as such a copy does. */
export const COPY_EXPORTS = "windmill-lite.exports";

/** Registers the bundle's own copies of its host-provided modules, for a
 * harness the engine spawned: manifest.json lists them in registration
 * order (host_modules, a module after those it imports), and each copy is
 * scripts/bun/provided/<id>.mjs. The registry holds a copy's namespace, or
 * the view it exports under COPY_EXPORTS when that is its one export. They load
 * before any step does, outside every invocation. In host mode the host
 * registers its own instances instead (the host SDK). Of a bundle with
 * parts (ADR 0014), the process registers the modules of its part alone,
 * which the manifest's entry for the part lists; a bundle with parts
 * needs part, and one without refuses it. */
export async function registerHostModules(bundleDir: string, manifest: unknown, part?: string) {
  const m = manifest as { host_modules?: unknown; parts?: Record<string, { host_modules?: unknown }> | null } | null;
  let list = m?.host_modules;
  const parts = m?.parts;
  if (parts !== undefined && parts !== null) {
    const names = Object.keys(parts).sort().join(", ");
    if (part === undefined) throw new Error(`the bundle has the parts ${names}, and --part names none`);
    if (!Object.hasOwn(parts, part)) throw new Error(`the bundle has no part ${JSON.stringify(part)}; its parts are ${names}`);
    const keys = parts[part]?.host_modules;
    if (!Array.isArray(keys)) throw new Error(`manifest parts.${part}.host_modules is not an array`);
    if (list === undefined || list === null) return;
    if (!Array.isArray(list)) throw new Error("manifest host_modules is not an array");
    const own = new Set(keys);
    list = list.filter((h: { key?: unknown }) => own.has(h?.key));
  } else if (part !== undefined) {
    throw new Error(`the part ${JSON.stringify(part)} is selected, and the bundle has no parts`);
  }
  if (list === undefined || list === null) return;
  if (!Array.isArray(list)) throw new Error("manifest host_modules is not an array");
  const g = globalThis as Record<symbol, unknown>;
  const registry = (g[HOST_MODULES] ??= new Map<string, object>()) as Map<string, object>;
  for (const h of list) {
    if (!h || typeof h.key !== "string" || typeof h.id !== "string") throw new Error(`manifest host_modules entry ${JSON.stringify(h)} needs a key and an id`);
    const path = join(bundleDir, "scripts", "bun", "provided", ...idSegments(h.id)) + ".mjs";
    const ns = (await import(pathToFileURL(path).href)) as Record<string, unknown>;
    const names = Object.keys(ns);
    registry.set(h.key, (names.length === 1 && names[0] === COPY_EXPORTS ? ns[COPY_EXPORTS] : ns) as object);
  }
}
