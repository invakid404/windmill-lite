// The Bun host SDK (ADR 0009, host mode; ADR 0012, the layout): for a
// host that is itself a Bun program and whose per-run state lives in
// AsyncLocalStorage. The host process is also the Bun
// harness. connect() checks the host's working directory, registers the
// host's instances of the bundle's host-provided modules, extracts the
// bundle's codebase assets, starts the engine binary as a child, with one
// end of a socketpair as its file descriptor 3, and runs the harness
// runtime in this process; run() submits runs, whose steps execute here,
// inside the scope the caller had when it submitted them (H11).
//
// A host shares modules with step code by registering its own instances of
// them, the host-provided modules (ADR 0010, D12), before any step loads.
// A step's bundle reaches them through a shim that takes each export from
// the registry.

import { accessSync, constants, lstatSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, statSync, writeFileSync, writeSync } from "node:fs";
import { createRequire } from "node:module";
import type { Socket } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { exitProcess, invocations, noteBundledPlugin, realStderr, realTimers } from "../runtime/context.ts";
import { loadPlugin, type Plugin, type Selector } from "../runtime/plugin.ts";
import { extractAssets, type HostHealth, RunError, Runtime } from "../runtime/runtime.ts";

export type { AroundCall, Call, Outcome, PlatformCall, Plugin, PluginParts, RunEnd, Selector, Site, SpawnedPlugin, StepOutcome, StepRecord, Trace, TraceDetail, TraceNone, TraceSummary, Warning } from "../runtime/plugin.ts";

/** The process-wide registry of host-provided modules: module path to the
 * module's namespace (ADR 0010). */
export const HOST_MODULES = Symbol.for("windmill-lite.hostModules");

export class HostError extends Error {
  constructor(
    readonly code: string,
    message: string,
  ) {
    super(`windmill-lite: ${code}: ${message}`);
  }
}

export type ConnectOptions = {
  /** The windmill-lite engine binary, and arguments to put before its
   * `host` command. */
  engine: string;
  engineArgs?: string[];
  /** Flags to put after the `host` command's own, such as `-variables`
   * and `-resources` (cmd/windmill-lite's README). */
  engineFlags?: string[];
  /** The bundle directory, which the engine and this process both load. */
  bundle: string;
  /** The part of a bundle with parts that this host serves (ADR 0014): the
   * engine runs the part's roots alone, this process registers the
   * part's host-provided modules (hostModules), and it loads the part of
   * the bundle's plugin that the part uses, or none. A bundle with parts
   * needs it, and a bundle without parts refuses it. connect() refuses
   * (options) a part that the bundle does not have, naming its parts, and
   * a part other than the one that this process served first: a process
   * serves one part, so that no other part's setup runs in it. The engine
   * gets it as -part. */
  part?: string;
  /** A writable directory that must already be this process's working
   * directory (ADR 0004, the shared-process failure model, item 5). The
   * bundle's codebase assets are extracted into it, and the engine writes
   * each step's args.json there. connect() refuses with a HostError
   * workdir_not_writable or workdir_mismatch otherwise, and so does the
   * engine, which checks it again. */
  workdir: string;
  /** The host's own instances of the bundle's host-provided modules, by
   * module path. */
  hostModules?: Record<string, object>;
  /** The host's plugin (ADR 0008): hooks for the host's runs (H1, H2, H6,
   * H8, H9, H12, H13) and the providers of the bundle's host-provided
   * sites. Its declaration goes to the engine in the hello. The engine
   * applies what the declaration holds as values itself, such as a static
   * interception and the halts of H8, and calls the TypeScript callbacks
   * over host_call: the interceptions with a function, the argument
   * rewrites, the gate before a run's first write, the module observers,
   * the environment and run-end hooks, the providers of named sites, and
   * the resource and variable callbacks. The harness runs the around
   * wrappers around a step. Each callback runs in the scope of the run it
   * serves (H11). The engine checks the declaration in the handshake and
   * refuses the host (plugin_mismatch) when a selector is malformed or
   * ambiguous, or a provider the host contract names is missing. A bundle
   * built with a plugin of its own (its host contract's plugin field)
   * gives the host that plugin when this option is absent: connect()
   * loads it once the host's modules are registered, and refuses with a
   * HostError options when the option is given too. Of a bundle with
   * parts, it gives the part of its plugin that the part uses, and only
   * that part; a part that uses none gives no plugin, and may take this
   * option. */
  plugin?: Plugin;
  /** The engine's watchdog: it kills this process when no frame has come
   * from it for killAfter milliseconds (default 30000; 0 disables it). */
  watchdog?: { killAfter: number };
  /** The read cache (deviation D21 of ADR 0001), off by default: each run
   * reads each resource and variable once, the plugin's resource and
   * variable hooks included, and answers its later reads of it, its
   * steps' $res: and $var: arguments and their reads through the job API
   * alike, from that read. Windmill reads them again for each job, so a
   * value that changes during a run reaches its later steps there, and
   * here only the next run. $WM_* strings still resolve for each job, and
   * a variable a step updates is read again. The cache keeps only the
   * host's and the bundle's answers: a state that steps wrote to the
   * resource store is read again each time, so a run sees its latest
   * value. */
  readCache?: boolean;
  /** The store of the resources that steps write through the job API: the
   * state of the stock client's setState (WA-13), which reads find after
   * the bundle's and the host's resources.
   *
   * - kind "memory", the default, keeps them in the engine's memory for
   *   this connection: a reconnect, another host process and another
   *   engine never see them (deviation D24 of ADR 0001).
   * - kind "redis" keeps them on the Redis that url names (a redis:// or
   *   rediss:// URL, or a Sentinel URL with master_name), under prefix
   *   (default "windmill-lite:"), shared by every engine on that Redis and
   *   prefix. The engine gets the URL in its environment as WL_REDIS_URL,
   *   never on its command line, and refuses to start on a Redis it cannot
   *   reach, or whose maxmemory-policy is allkeys-* unless allowEviction
   *   is set. */
  resourceStore?: { kind: "memory" } | { kind: "redis"; url: string; prefix?: string; allowEviction?: boolean };
  /** Off by default. Set, it states that this host's own code, its
   * plugin's hooks included, never reads args.json in the working
   * directory; the engine then writes no args.json for a bundle none of
   * whose scripts can read it (the manifest's no_args_file_reader), and
   * each step's arguments travel only in the invoke frame (ADR 0004 host
   * mode item 7). Otherwise every invocation's file is written, as
   * Windmill's worker writes it. */
  skipArgsFile?: boolean;
  /** The origins of real Windmill instances that the host's steps call
   * through their own client, such as "https://windmill.example.com";
   * none by default. windmill-lite's job ids name no job there. So on a
   * step's request to one of them under /api/w/{workspace}/jobs/run/,
   * where the stock clients dispatch a script or a flow, the harness
   * removes each parent_job and root_job query parameter whose value is
   * one of the step's own job ids (ADR 0007, async dispatch). Every other
   * part of the request stays as it was, and a request that does not go
   * through fetch, from a child process or a socket, keeps its links.
   * connect() refuses (options) a value with user information, a query or
   * a fragment before it starts the engine. The engine gets the rest as
   * -foreign-windmill flags, and refuses the host (engine_refused) when
   * one is not an origin that wl accepts. Neither refusal repeats the
   * value. */
  foreignWindmillOrigins?: string[];
  /** Off by default. Set, a step's result polls (getResultMaybe and
   * getResult, which waitJob uses) answer for every job of a live run that
   * its job read answers for, as Windmill answers them, and not only for
   * the runs that the host's steps dispatched. Of the jobs that no step
   * dispatched, one that the job read does not serve, and one of a run
   * that has ended, still answer 501; a dispatched run's polls keep the
   * dispatcher's answers.
   * The engine gets it as -result-polls-for-all-jobs. */
  resultPollsForAllJobs?: boolean;
  /** The reference rule of Windmill 1.901.0 and later (deviation D27 of
   * ADR 0001), off by default as on the pinned Windmill 1.862.0: a step
   * input or a for loop's iterator that an expression computes fails when
   * it holds a $res:, $var:, $jsonvar:, $encrypted: or $WM_ reference
   * that is neither written in that expression nor passed as a flow
   * input. Turn it on to fail such flows here as Windmill 1.901.0 and
   * later fail them. The engine gets it as -refuse-computed-references. */
  refuseComputedReferences?: boolean;
  /** A real Windmill on which the engine starts the jobs that the host's
   * steps dispatch to targets outside the bundle (ADR 0007, remote
   * dispatch); none by default. The bundle decides first: a root of the
   * bundle always runs here. A target that is not one goes to the real
   * Windmill when one of dispatchTargets matches it: "*" for every such
   * target, or a script's or a flow's path, in which each "*" stands for
   * any characters but "/". The engine sends the step's arguments with
   * token, which no step sees, without the step's own job ids as the
   * job's links, and passes Windmill's answer to the step unchanged.
   * With reads, the engine also reads there each resource and variable
   * that no local source holds (remote reads), and not the bundle's own;
   * dispatchTargets may then be left out. timeoutMs bounds each request
   * (default 30000). The engine gets url, dispatchTargets, reads and
   * timeoutMs as flags, and the token in its environment as
   * WL_REMOTE_WINDMILL_TOKEN, never on its command line. connect() refuses
   * (options) a url with user information, a query or a fragment, an
   * empty token, neither a target nor reads, a reads that is not a boolean
   * and a timeoutMs that is not a whole number of 0 or more, before it
   * starts the engine, and the engine refuses the host (engine_refused)
   * for a value that wl refuses. Neither refusal repeats a value. */
  remoteWindmill?: { url: string; token: string; dispatchTargets?: string[]; reads?: boolean; timeoutMs?: number };
  /** Recycle triggers (none by default): health() reports the first that
   * trips, and onRecycle is called once with it ("rss", "modules" or
   * "retired"). A host that sees one drains and exits, and its supervisor
   * starts a new generation. rss trips when the resident set is at least
   * rss bytes on samples consecutive heartbeats (default 2); modules when
   * more than that many script modules are loaded, since a module stays
   * loaded for the life of the process (ADR 0006); retired when the host's
   * pooled-connection layer reports more than max entries retired but not
   * released: entries it superseded, whose leases an abandoned invocation
   * may still hold, so that only the process's exit frees them (ADR 0004
   * host mode item 5). count is asked at every heartbeat. */
  recycle?: { rss?: number; samples?: number; modules?: number; retired?: { max: number; count: () => number } };
  onRecycle?: (reason: string) => void;
  /** The collect trigger, off by default: a soft mark for a host whose
   * resident set grows between the collections that Bun makes on its own.
   * At a heartbeat whose resident set is at least rss bytes, when no
   * collection of this trigger ended in the last cooldown milliseconds
   * (default 3000), a full collection, Bun.gc(true), is due. The
   * collection is synchronous: it stops the event loop, and every
   * invocation in this process, while it runs. policy says when a due
   * collection runs:
   *
   * - "idle", the default: once no run is open and no invocation is
   *   running (health().runs and in_flight are 0), and the host has stayed
   *   so for quiet milliseconds (default 100). The SDK checks at each
   *   heartbeat, when the run count drops to 0, and, with a collection
   *   due, once the quiet period has passed. A due collection waits as
   *   long as the host stays busy; the recycle triggers, which the host
   *   acts on, stay the bound on memory. The SDK sees only its own runs
   *   and invocations: the host's other work counts as idle. It is the
   *   default because its collections never stop a run that is open.
   * - "heartbeat": at that heartbeat, while runs may be open. It can
   *   collect sooner, which kept the peak resident set lower in a measured
   *   workload, but each collection stops the invocations that are
   *   running.
   *
   * health().collections reports what the collections cost and how long
   * they waited. A collection never trips or resets a recycle trigger. */
  collect?: { rss: number; cooldown?: number; policy?: CollectPolicy; quiet?: number };
  /** Called when the connection to the engine ends other than by close().
   * The default writes a line to stderr and exits with code 1, so that the
   * host's supervisor restarts it: without its engine a host can run
   * nothing. */
  onEngineExit?: (status: { code: number | null; signal: string | null }) => void;
  /** Writes a diagnostic line; the default is stderr. */
  diag?: (line: string) => void;
  /** The job identity of the runtime's jobs (ADR 0007): the workspace
   * they run in, the user they run as and the instance's public URL,
   * which every job's environment carries. Omitted fields take
   * windmill-lite's placeholders, such as the workspace windmill-lite. A
   * run may set its own (RunOptions.identity). */
  identity?: Identity;
};

/** A job identity (ADR 0007): what a job's environment carries of its
 * instance and user rather than of its run. Each field sets the job
 * variables it names. */
export type Identity = {
  /** WM_WORKSPACE and WM_ROOT_WORKSPACE. A job is in its run's workspace:
   * its steps find the jobs of another workspace's runs as unknown ids. */
  workspace?: string;
  /** WM_USERNAME. */
  username?: string;
  /** WM_EMAIL and WM_END_USER_EMAIL. */
  email?: string;
  /** WM_PERMISSIONED_AS, u/<user> or g/<group>; omitted means
   * u/<username>. */
  permissionedAs?: string;
  /** WM_BASE_URL, the instance's public URL. */
  baseUrl?: string;
  /** WM_WORKER_GROUP. */
  workerGroup?: string;
};

export type RunOptions = {
  /** What path names: a flow (the default) or a script, which runs as a
   * script job (WA-4). */
  kind?: "flow" | "script";
  /** Static stand-ins for modules of the flow, by module id: H1's no-code
   * form (ADR 0008). */
  intercept?: Record<string, unknown>;
  /** The flow run's write-capable selectors (H3), ahead of the plugin's:
   * the plugin's beforeFirstWrite, when it has one, is asked before the
   * first of them launches, and the run then may have mutated. */
  writeCapable?: Selector[];
  /** The flow run's halts (H8), with the plugin's: the run ends with
   * status halted before the first attempt of a module that a haltBefore
   * selector matches, or once a module that a haltAfter selector matches
   * has its final outcome and the run would start something other than a
   * failure module. Only this run halts there; other runs of the flow, on
   * this connection too, run past the module. */
  haltBefore?: Selector[];
  haltAfter?: Selector[];
  /** Error names that latch the flow run instead of failing a step (H7),
   * with the plugin's. */
  fatalErrorNames?: string[];
  /** The run's hard deadline, in milliseconds from its submission (H4): the
   * run ends canceled, with cancelCause "deadline", when it passes, and
   * steps it left running are abandoned. Only this run ends: 0 or less is a
   * deadline that has already passed, which ends the run before its first
   * module. The SDK rounds it up to a whole millisecond, and refuses the
   * run (HostError "refused") when it is not a finite number or is above
   * Number.MAX_SAFE_INTEGER. */
  deadlineMs?: number;
  /** The flow run's pre-write deadline, in milliseconds from its
   * submission (H4): it ends the run canceled, with cancelCause
   * "pre_write_deadline", if it passes before the first write is approved.
   * It takes the values deadlineMs takes. */
  preWriteDeadlineMs?: number;
  /** The flow run's clock (H10): "record" returns every sleep and retry
   * delay at once, and the run's deviations then list H10. */
  clock?: "real" | "record";
  /** The run's own job identity: each field it sets replaces the one
   * that connect's identity gives, for this run's jobs and the runs they
   * dispatch. A run with its own workspace is in that workspace. */
  identity?: Identity;
  /** The run's data (H11), any JSON value: the host plugin reads it as
   * wl.run.data in its hooks and around wrappers, in this run's calls
   * only, until the run has settled. Absent or null means none, and
   * wl.run.data is then undefined. A value that JSON.stringify throws on
   * rejects the run with that error, and one it encodes as nothing, such
   * as a function or a symbol, with HostError "refused"; neither sends a
   * frame. */
  data?: unknown;
  /** Cancels the run when it aborts. */
  signal?: AbortSignal;
  /** Called once the run has settled, after its outcome: every invocation
   * it started has settled, so no step code of it can run any more, which
   * may be never (ADR 0004 host mode item 5, onRunSettled). Resources that
   * an abandoned step may still use are released here, never on a timer. */
  onSettled?: () => void;
};

/** A run's outcome: its job id, its status, its final result, whether it
 * may have mutated (ADR 0008 H3), and its warnings. */
export type RunResult = {
  id: string;
  status: string;
  result?: unknown;
  mayHaveMutated: boolean;
  warnings: { code: string; message: string }[];
  /** The error a latched run latched (H5), such as provider_declined. */
  latched?: string;
  /** The flow run's deviations that depend on a run-time setting, as its
   * trace lists them (H7, H10). */
  deviations: string[];
  /** Why a canceled run was canceled: "deadline", "pre_write_deadline",
   * "canceled" (its signal aborted, or another cancellation), "closing"
   * (the engine closed) or "flow_timeout" (the flow's own limit). */
  cancelCause?: string;
  /** A flow run's answer: the answer that the plugin's onRunEnd returned
   * beside its warnings, parsed from JSON. The field is absent when the run
   * has no answer, and null for an answer of null. */
  answer?: unknown;
};

export type Health = HostHealth & {
  /** Runs submitted and not yet done. */
  runs: number;
  draining: boolean;
  /** The recycle trigger that tripped, or null. */
  recycle: string | null;
  /** The full collections of the collect trigger, durations in
   * milliseconds:
   *
   * - count: how many ran; a collection that threw is not counted.
   * - lastMs: how long the last successful one took, null before the
   *   first.
   * - totalMs: how long the successful ones took in all; the time of a
   *   collection that threw is in neither.
   * - due: how many times a collection became due. Each one due starts at
   *   most one collection, and a due one may wait for good on a busy host
   *   or end unstarted at close(). So due exceeds count by the collections
   *   that threw, plus 1 while dueNow is true.
   * - deferredMs and maxDeferredMs: the total and the longest wait from
   *   due to the start of a collection, failed ones included; 0 under the
   *   "heartbeat" policy, which never waits. The default policy, "idle",
   *   waits for the host to be idle.
   * - dueNow: whether a collection is due and has not started. */
  collections: { count: number; lastMs: number | null; totalMs: number; due: number; deferredMs: number; maxDeferredMs: number; dueNow: boolean };
};

/** When the collect trigger runs a due collection (connect's
 * collect.policy): "heartbeat" at the heartbeat that found it due, "idle"
 * once the host has no run open and no invocation running. The default is
 * "idle" (DEFAULT_COLLECT_POLICY), whose collections never stop a run that
 * is open. */
export type CollectPolicy = "heartbeat" | "idle";

/** The collect trigger's policy when connect's collect option gives none:
 * "idle", so that a collection never stops a run that is open. */
export const DEFAULT_COLLECT_POLICY: CollectPolicy = "idle";

/** The collect trigger's cooldown when connect's collect option gives
 * none, in milliseconds: three heartbeats at the engine's default
 * interval of 1 s. */
export const DEFAULT_COLLECT_COOLDOWN_MS = 3000;

/** How long the host must stay idle before the "idle" policy collects,
 * when connect's collect option gives no quiet, in milliseconds. A host
 * that runs several flows one after another for one request has no run
 * open for a moment between them; the quiet period keeps the collection
 * out of such a gap when the gap is shorter than the quiet period. */
export const DEFAULT_COLLECT_QUIET_MS = 100;

export type Host = {
  /** Runs the flow (or script) at path with args, inside the caller's
   * current scope. It rejects with a HostError when the run does not
   * start: "draining", or "refused": no such target, arguments that are
   * not an object, a selector option that is not a list of objects, a
   * selector that the engine finds malformed or ambiguous, or a deadline
   * option that is not a finite number or is above
   * Number.MAX_SAFE_INTEGER. */
  run(path: string, args?: Record<string, unknown>, opts?: RunOptions): Promise<RunResult>;
  /** In-flight and abandoned invocations, the age of the oldest abandoned
   * one, process-level errors no invocation owned, event-loop lag, RSS,
   * the script modules loaded, the runs in flight, the recycle trigger
   * that tripped (ADR 0004 host mode item 2) and the collect trigger's
   * collections. */
  health(): Health;
  /** Refuses new runs (HostError "draining", here and in the engine),
   * and waits up to timeoutMs for the runs in flight, until the engine
   * says bye; the host may then exit (host mode item 3). Runs still in
   * flight at the deadline end with the host. */
  drain(timeoutMs: number): Promise<void>;
  /** Ends the connection; resolves once the engine has exited. The host
   * process lives on. */
  close(): Promise<void>;
  /** The engine's process id. */
  readonly enginePid: number;
};

/** Checks the working directory (ADR 0004, the shared-process failure
 * model, item 5): the SDK never changes it, so the host must have made the
 * directory it passes its own. It must be a directory this process can
 * write, else workdir_not_writable, and the working directory once both
 * are resolved without symbolic links, else workdir_mismatch. The engine
 * checks the same (harness.CheckWorkdir), on the cases of
 * conformance/protocol/host. It returns the directory's absolute path. */
export function checkWorkdir(dir: string): string {
  const abs = resolve(dir);
  try {
    if (!statSync(abs).isDirectory()) throw new Error("not a directory");
    accessSync(abs, constants.W_OK);
  } catch (e) {
    throw new HostError("workdir_not_writable", `${dir}: ${(e as Error).message}`);
  }
  if (realpathSync(abs) !== realpathSync(process.cwd())) {
    throw new HostError("workdir_mismatch", `${dir} is not the working directory ${process.cwd()}`);
  }
  return abs;
}

/** A run option's selectors as the run frame carries them, or undefined
 * when the option is not given. The engine decodes a selector list that
 * is not an array as a broken frame, which would end the connection, so
 * the list and each entry's shape are checked here: a list of objects.
 * The engine checks the selectors themselves, as it checks a plugin's
 * (fields, form and ambiguity), and refuses the run otherwise. */
function runSelectors(option: string, list: unknown): Selector[] | undefined {
  if (list === undefined || list === null) return undefined;
  if (!Array.isArray(list)) throw new Error(`the run's ${option} is not a list of selectors`);
  list.forEach((s, i) => {
    if (s === null || typeof s !== "object" || Array.isArray(s)) throw new Error(`the run's ${option}[${i}]: a selector is an object`);
  });
  return list as Selector[];
}

/** A run option's budget in milliseconds as the run frame carries it, or
 * undefined when the option is undefined: rounded up to a whole
 * millisecond, and at least 0, a deadline that has passed. The engine
 * decodes a number that is not an integer, or one beyond the frame rules'
 * largest, as a broken frame, which would end the connection, so a value
 * that is not a finite number or is above Number.MAX_SAFE_INTEGER throws
 * here, null included: it is not an absent deadline. */
function runBudget(option: string, ms: unknown): number | undefined {
  if (ms === undefined) return undefined;
  if (typeof ms !== "number" || !Number.isFinite(ms) || ms > Number.MAX_SAFE_INTEGER) {
    throw new Error(`the run's ${option} is not a finite number of milliseconds up to ${Number.MAX_SAFE_INTEGER}: ${String(ms)}`);
  }
  return Math.max(0, Math.ceil(ms));
}

/** The JSON field of each Identity field, as the engine reads it
 * (wl.DecodeIdentity). */
const IDENTITY_FIELDS: Record<string, string> = {
  workspace: "workspace",
  username: "username",
  email: "email",
  permissionedAs: "permissioned_as",
  baseUrl: "base_url",
  workerGroup: "worker_group",
};

/** An identity as the engine reads it, JSON text of an object of its set
 * fields, or undefined when it is not given. A value that is not an
 * object, an unknown field and a field that is not a string throw. */
function identityJSON(option: string, id: unknown): string | undefined {
  if (id === undefined) return undefined;
  if (id === null || typeof id !== "object" || Array.isArray(id)) throw new Error(`${option} is not an object`);
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(id)) {
    if (!Object.hasOwn(IDENTITY_FIELDS, k)) throw new Error(`${option} has no field ${k}`);
    if (v === undefined) continue;
    if (typeof v !== "string") throw new Error(`${option}.${k} is not a string`);
    out[IDENTITY_FIELDS[k]] = v;
  }
  return JSON.stringify(out);
}

/** Registers the host's instances of host-provided modules, by the keys
 * the host contract gives them, and says which keys the bundle does not
 * list (they are never read) and which listed ones the host left out (a
 * step that imports one fails at load with "host-provided module not
 * registered", ADR 0010). */
/** The text of a thrown value, which need not be an Error: a module may
 * throw undefined, null, or a value whose inspection itself throws, such
 * as a revoked proxy. It never throws. */
function thrownText(e: unknown): string {
  try {
    return e instanceof Error ? String(e.message) : String(e);
  } catch {
    return "a thrown value that cannot be shown";
  }
}

/** What this process serves (ADR 0014), on globalThis so that every copy
 * of this SDK in the process shares it: a part of a bundle with parts, by
 * the bundle's digest, the part and its plugin part (null for none), or a
 * bundle without parts (part null). The first connect() that publishes
 * process-wide state sets it, and it stays: a part's modules and plugin
 * part stay loaded in the process. When either connect() serves a part, a
 * later one must serve the same part of the same bundle, with the same
 * plugin part; connect() calls that serve bundles without parts are not
 * bound. plugin is the load of the part's plugin part, which the first
 * connect() that loads it starts and every later one takes, from any
 * directory or copy of this SDK: the digest fixes the plugin's bytes, and
 * the part's setup runs once in the process. */
const SERVED = Symbol.for("windmill-lite.servedPart");
type Served = { digest: string; part: string | null; pluginPart: string | null; plugin?: Promise<Plugin> };

/** The refusal of a connect() that would serve want in a process that
 * serves had (SERVED), or undefined when it may. */
function servedConflict(had: Served | undefined, want: Served): string | undefined {
  if (had === undefined || (had.part === null && want.part === null)) return undefined;
  if (had.part === want.part && had.digest === want.digest && had.pluginPart === want.pluginPart) return undefined;
  const what = (s: Served) =>
    s.part === null ? "a bundle without parts" : `the part ${s.part} of the bundle ${s.digest}, with ${s.pluginPart === null ? "no plugin part" : `the plugin part ${s.pluginPart}`}`;
  return `this process serves ${what(had)}, so it cannot serve ${what(want)}: a process serves one part, so connect it from another process`;
}

/** Each bundle plugin this process has taken, by the URL of its file in the
 * bundle: its digest, the connect() calls in progress that hold it, and the
 * URL of the private copy of the checked bytes once one of them has made
 * it. connect() takes a plugin when it has checked it, before it publishes
 * any process-wide state, and gives it back when the attempt ends. A plugin
 * at the same bundle path with other bytes is refused while an attempt in
 * progress holds the entry, or once a copy exists: a release that replaced
 * the file would otherwise run beside the plugin already imported, and an
 * overlapping connect() would replace the process-wide hooks of the one it
 * overlaps. An entry without a copy goes when its last holder gives it
 * back, so a later connect() may take other bytes from that path. */
const loadedPlugins = new Map<string, { digest: string; holders: number; copy?: string }>();
// The private directories of those copies, by the temporary directory they
// are made in: each is made on first use and removed when the process exits.
const copyBases = new Map<string, string>();

/** The URL of a private copy of a plugin's checked bytes, which this
 * process imports in place of the bundle's file: a file that changes after
 * the check cannot run in its place. A plugin already copied from the same
 * bundle path with the same digest keeps its copy, so a reconnect gets the
 * module Bun already holds, as for any module. The caller holds the plugin
 * (verifiedPlugin), so its entry has this digest. A copy that cannot be
 * written leaves nothing behind, and the error is thrown. */
function pluginCopy(plugin: { url: string; digest: string; bytes: Uint8Array; file: string }): string {
  const held = loadedPlugins.get(plugin.url);
  if (held === undefined || held.digest !== plugin.digest) {
    throw new HostError("bundle", `cannot load the bundle's host plugin: this process no longer holds ${plugin.file} with these contents`);
  }
  if (held.copy !== undefined) return held.copy;
  const tmp = tmpdir();
  let base = copyBases.get(tmp);
  if (base === undefined) {
    const made = mkdtempSync(join(tmp, "windmill-lite-plugins-"));
    process.once("exit", () => rmSync(made, { recursive: true, force: true }));
    copyBases.set(tmp, made);
    base = made;
  }
  const dir = mkdtempSync(join(base, "plugin-"));
  try {
    const path = join(dir, plugin.file);
    mkdirSync(dirname(path), { recursive: true });
    writeFileSync(path, plugin.bytes, { flag: "wx", mode: 0o400 });
    held.copy = pathToFileURL(path).href;
    return held.copy;
  } catch (e) {
    rmSync(dir, { recursive: true, force: true });
    throw e;
  }
}

/** The bundle's own plugin, once it is known to be one of the bundle's
 * files, by the rules that the engine's verification applies: a key, and
 * a module of plugins/ that the manifest lists, reached through no
 * symbolic link below the bundle directory, a regular file whose bytes
 * have the digest that the manifest records for it. It is then taken
 * (loadedPlugins), unless this process holds or has copied a plugin from
 * the same path with other bytes. Else a HostError bundle. release() gives
 * the plugin back when the attempt fails before it is copied. */
function verifiedPlugin(
  bundle: string,
  entry: { key?: unknown; file?: unknown },
  files: Record<string, unknown>,
): { url: string; digest: string; bytes: Uint8Array; file: string; release: () => void } {
  const refuse = (why: string) => new HostError("bundle", `cannot load the bundle's host plugin: ${why}`);
  const file = entry.file;
  if (typeof entry.key !== "string" || entry.key === "") throw refuse("the manifest's plugin entry has no key");
  if (
    typeof file !== "string" ||
    !file.startsWith("plugins/") ||
    !file.endsWith(".mjs") ||
    file.split("/").some((seg) => seg === "" || seg === "." || seg === ".." || seg.includes("\\") || seg.includes("\0")) ||
    typeof files[file] !== "string"
  ) {
    throw refuse(`the manifest names ${JSON.stringify(file)}, which is not a module of plugins/ that it lists`);
  }
  // The bundle directory itself may be a link, as for the engine.
  const segs = file.split("/");
  let path = bundle;
  for (const [i, seg] of segs.entries()) {
    path = join(path, seg);
    let kind: string;
    try {
      const st = lstatSync(path);
      kind = st.isSymbolicLink() ? "a symbolic link" : st.isDirectory() ? "dir" : st.isFile() ? "file" : "not a regular file";
    } catch (e) {
      throw refuse(`cannot read ${file}: ${thrownText(e)}`);
    }
    if (kind !== (i === segs.length - 1 ? "file" : "dir")) {
      throw refuse(`${segs.slice(0, i + 1).join("/")} is ${kind === "dir" ? "a directory" : kind === "file" ? "a file" : kind}; the plugin is a regular file of the bundle`);
    }
  }
  let bytes: Uint8Array;
  try {
    bytes = readFileSync(path);
  } catch (e) {
    throw refuse(`cannot read ${file}: ${thrownText(e)}`);
  }
  const digest = "sha256:" + new Bun.CryptoHasher("sha256").update(bytes).digest("hex");
  if (digest !== files[file]) throw refuse(`${file} does not have the digest that the manifest records for it`);
  const url = pathToFileURL(path).href;
  const seen = loadedPlugins.get(url);
  if (seen !== undefined && seen.digest !== digest) {
    throw refuse(`this process already took a plugin from ${file} with other contents, and Bun would give back that module; restart the host to load this one`);
  }
  const held = seen ?? { digest, holders: 0 };
  held.holders++;
  loadedPlugins.set(url, held);
  let released = false;
  const release = () => {
    if (released) return;
    released = true;
    held.holders--;
    if (held.holders === 0 && held.copy === undefined && loadedPlugins.get(url) === held) loadedPlugins.delete(url);
  };
  return { url, digest, bytes, file, release };
}

/** Runs the host command with -check-bundle and the flags that connect()
 * starts it with, engineFlags included: the engine reads them as it reads
 * them at start, a -digest pin among them, checks the bundle as Open does
 * before the handshake, against its manifest, that pin and the digest of
 * the manifest this process read, and exits. Else a HostError bundle
 * (exit 1), rejected (another failure, such as a usage error), or
 * engine_start when the engine does not start. */
async function engineChecks(spawn: typeof import("node:child_process").spawn, o: ConnectOptions, hostFlags: string[], digest: string): Promise<void> {
  const child = spawn(o.engine, [...(o.engineArgs ?? []), "host", "-check-bundle", digest, ...hostFlags], { stdio: ["ignore", "ignore", "pipe"] });
  let stderr = "";
  child.stderr?.on("data", (d: Buffer) => {
    if (stderr.length < 4096) stderr += d.toString();
  });
  const end = await new Promise<{ code: number | null; error?: Error }>((resolve) => {
    child.once("error", (error) => resolve({ code: null, error }));
    child.once("close", (code) => resolve({ code }));
  });
  if (end.error !== undefined) throw new HostError("engine_start", `${o.engine}: ${end.error.message}`);
  if (end.code === 1) throw new HostError("bundle", `the engine's check refused the bundle, so its plugin was not loaded: ${stderr.trim()}`);
  if (end.code !== 0) {
    throw new HostError("rejected", `the engine's check of the bundle failed (exit ${end.code}), so its plugin was not loaded: ${stderr.trim()}`);
  }
}

type RemoteWindmill = { url: string; token: string; dispatchTargets: string[]; reads: boolean; timeoutMs?: number };

/** The remoteWindmill option, checked and copied, so that the engine's flags
 * and environment come from the values checked here whatever the caller
 * does to its object afterwards. A HostError options refuses a value that
 * is not usable, and never repeats one: the url could hold a secret where
 * it may not, and the token is one. */
function remoteWindmillOf(r: unknown): RemoteWindmill | undefined {
  if (r === undefined) return undefined;
  if (r === null || typeof r !== "object" || Array.isArray(r)) {
    throw new HostError("options", `remoteWindmill is an object of url, token, and dispatchTargets or reads; got ${r === null ? "null" : Array.isArray(r) ? "an array" : typeof r}`);
  }
  const { url, token, dispatchTargets, reads, timeoutMs } = r as Record<string, unknown>;
  if (typeof url !== "string" || url === "") throw new HostError("options", "remoteWindmill.url is a base URL, such as https://windmill.example.com");
  if (/[@?#]/.test(url)) throw new HostError("options", "remoteWindmill.url is not a base URL: it has user information, a query or a fragment");
  if (typeof token !== "string" || token === "") throw new HostError("options", "remoteWindmill.token is the real Windmill's token, a string that is not empty");
  if (reads !== undefined && typeof reads !== "boolean") throw new HostError("options", "remoteWindmill.reads is a boolean");
  if (dispatchTargets === undefined ? !reads : !Array.isArray(dispatchTargets) || (dispatchTargets.length === 0 && !reads)) {
    throw new HostError("options", 'remoteWindmill.dispatchTargets is an array of one or more target patterns, such as ["*"], unless reads is true');
  }
  const targets = [...((dispatchTargets as unknown[] | undefined) ?? [])];
  targets.forEach((target, i) => {
    if (typeof target !== "string") throw new HostError("options", `remoteWindmill.dispatchTargets[${i}] is a string; got ${target === null ? "null" : typeof target}`);
  });
  if (timeoutMs !== undefined && !(typeof timeoutMs === "number" && Number.isSafeInteger(timeoutMs) && timeoutMs >= 0)) {
    throw new HostError("options", "remoteWindmill.timeoutMs is a whole number of milliseconds, 0 or more");
  }
  return { url, token, dispatchTargets: targets as string[], reads: reads === true, timeoutMs: timeoutMs as number | undefined };
}

function register(modules: [string, object][], listed: string[], diag: (line: string) => void) {
  const g = globalThis as Record<symbol, unknown>;
  const registry = (g[HOST_MODULES] ??= new Map<string, object>()) as Map<string, object>;
  for (const [key, mod] of modules) {
    if (!listed.includes(key)) diag(`windmill-lite: the bundle lists no host-provided module ${JSON.stringify(key)}; no step reads the host's instance`);
    registry.set(key, mod);
  }
  for (const key of listed) {
    if (!registry.has(key)) diag(`windmill-lite: the host registers no instance of the host-provided module ${JSON.stringify(key)}; a step that imports it fails at load`);
  }
}

export async function connect(o: ConnectOptions): Promise<Host> {
  // A bundle's own plugin, once taken, is given back when the attempt ends;
  // its entry stays once the plugin is copied. The identity file goes then
  // too, whatever ended the attempt.
  const held: Held = {};
  try {
    return await connectOnce(o, held);
  } finally {
    try {
      held.dropIdentityFile?.();
    } finally {
      held.release?.();
    }
  }
}

type Held = { release?: () => void; dropIdentityFile?: () => void };

async function connectOnce(o: ConnectOptions, held: Held): Promise<Host> {
  // The options that select what this process loads, read once, before
  // connect() awaits anything: the part, the plugin, the host's modules
  // and the engine's flags are those checked, whatever the caller, or a
  // diagnostic callback, does to its options afterwards.
  const part = o.part;
  const hostPlugin = o.plugin;
  // The bundle directory, resolved once: the manifest, the bundle's plugin,
  // the assets, the engine's flags and the runtime all read this one
  // directory, whatever o.bundle or the working directory become.
  const given = o.bundle;
  const bundle: string = typeof given === "string" ? resolve(given) : given;
  // The host's modules, whose values are read only once the bundle's
  // plugin is checked and, for a bundle with parts, the keys and the
  // process too (below): a getter, such as a lazy require, then runs only
  // for a module that this process registers.
  const moduleSource = o.hostModules ?? {};
  // The engine takes -part once, so engineFlags that set it again are its
  // usage error; a value that reads like the flag is the other flag's.
  const engineFlags = [...(o.engineFlags ?? [])];
  const workdir = checkWorkdir(o.workdir);
  const collect = o.collect;
  const cooldown = collect?.cooldown ?? DEFAULT_COLLECT_COOLDOWN_MS;
  const quiet = collect?.quiet ?? DEFAULT_COLLECT_QUIET_MS;
  // The mark must compare greater than 0. Without this check, a missing
  // or NaN mark would never make a collection due under "idle", and under
  // "heartbeat" would collect at the first heartbeat after each cooldown.
  if (collect !== undefined && !(collect.rss > 0 && cooldown >= 0 && Number.isFinite(cooldown))) {
    throw new HostError("options", `collect needs rss, a positive number of bytes, and a cooldown of 0 ms or more; got ${JSON.stringify(collect)}`);
  }
  if (collect !== undefined && collect.policy !== undefined && collect.policy !== "heartbeat" && collect.policy !== "idle") {
    throw new HostError("options", `collect's policy is "heartbeat" or "idle"; got ${JSON.stringify(collect.policy)}`);
  }
  if (collect !== undefined && !(quiet >= 0 && Number.isFinite(quiet))) {
    throw new HostError("options", `collect's quiet period is 0 ms or more; got ${String(collect.quiet)}`);
  }
  const store = o.resourceStore;
  if (store !== undefined && store?.kind !== "memory" && store?.kind !== "redis") {
    throw new HostError("options", `resourceStore's kind is "memory" or "redis"; got ${JSON.stringify((store as { kind?: unknown } | null)?.kind)}`);
  }
  if (store?.kind === "redis") {
    // The URL holds the password: it is never put in a message.
    if (typeof store.url !== "string" || store.url === "") {
      throw new HostError("options", "resourceStore of kind redis needs url, a Redis URL");
    }
    if (store.prefix !== undefined && typeof store.prefix !== "string") {
      throw new HostError("options", `resourceStore's prefix is a string; got ${typeof store.prefix}`);
    }
    if (store.allowEviction !== undefined && typeof store.allowEviction !== "boolean") {
      throw new HostError("options", `resourceStore's allowEviction is a boolean; got ${typeof store.allowEviction}`);
    }
  }
  let identity: string | undefined;
  try {
    identity = identityJSON("identity", o.identity);
  } catch (e) {
    throw new HostError("options", (e as Error).message);
  }
  if (o.foreignWindmillOrigins !== undefined && !Array.isArray(o.foreignWindmillOrigins)) {
    const got = o.foreignWindmillOrigins;
    throw new HostError("options", `foreignWindmillOrigins is an array of origins, such as ["https://windmill.example.com"]; got ${got === null ? "null" : typeof got}`);
  }
  // A copy, read once: the engine's flags are built from the values checked
  // here, before connect() awaits anything, whatever the caller does to its
  // array afterwards. An origin has no user information, query or fragment,
  // which could hold a secret: such a value is refused here, before it
  // reaches the engine's command line, and no message repeats a value.
  const foreign = [...(o.foreignWindmillOrigins ?? [])];
  foreign.forEach((origin, i) => {
    if (typeof origin !== "string") throw new HostError("options", `foreignWindmillOrigins[${i}] is a string; got ${origin === null ? "null" : typeof origin}`);
    if (/[@?#]/.test(origin)) throw new HostError("options", `foreignWindmillOrigins[${i}] is not an origin: it has user information, a query or a fragment`);
  });
  const foreignFlags = foreign.flatMap((origin) => ["-foreign-windmill", origin]);
  const remote = remoteWindmillOf(o.remoteWindmill);
  const remoteFlags =
    remote === undefined
      ? []
      : [
          ...["-remote-windmill", remote.url],
          ...remote.dispatchTargets.flatMap((target) => ["-remote-windmill-target", target]),
          ...(remote.reads ? ["-remote-windmill-reads"] : []),
          ...(remote.timeoutMs === undefined ? [] : ["-remote-windmill-timeout", `${remote.timeoutMs}ms`]),
        ];
  // Without collect, false: a host with no trigger takes no idle check.
  const whenIdle = collect !== undefined && (collect.policy ?? DEFAULT_COLLECT_POLICY) === "idle";
  // The host's stderr as Bun has it: a step's context must never take a
  // diagnostic into the step's log.
  const diag = o.diag ?? ((line: string) => realStderr(line + "\n"));
  let manifest: Uint8Array;
  let listed: string[];
  let bundled: { key?: unknown; file?: unknown } | undefined;
  let files: Record<string, unknown>;
  let parts: Record<string, { host_modules?: unknown; plugin_part?: unknown }> | undefined;
  try {
    manifest = await Bun.file(join(bundle, "manifest.json")).bytes();
    const m = JSON.parse(new TextDecoder().decode(manifest)) as {
      host_modules?: { key?: unknown }[] | null;
      plugin?: { key?: unknown; file?: unknown } | null;
      files?: Record<string, unknown> | null;
      parts?: Record<string, { host_modules?: unknown; plugin_part?: unknown }> | null;
    };
    listed = (m.host_modules ?? []).map((h) => String(h?.key));
    bundled = m.plugin ?? undefined;
    files = m.files ?? {};
    parts = m.parts ?? undefined;
  } catch (e) {
    throw new HostError("bundle", `cannot read the bundle manifest: ${(e as Error).message}`);
  }
  const digest = "sha256:" + new Bun.CryptoHasher("sha256").update(manifest).digest("hex");
  // The part this host serves (ADR 0014): its modules and its part of the
  // bundle's plugin, before anything loads.
  let pluginPart: string | undefined;
  // Of a bundle with parts, the host's module keys, taken once.
  let moduleKeys: string[] = [];
  if (part !== undefined && typeof part !== "string") throw new HostError("options", "part is the name of a part of the bundle");
  if (parts === undefined) {
    if (part !== undefined) throw new HostError("options", `the part option is ${JSON.stringify(part)}, and the bundle has no parts`);
  } else {
    const names = Object.keys(parts).sort().join(", ");
    if (part === undefined) throw new HostError("options", `the bundle has the parts ${names}; the part option must name one`);
    if (!Object.hasOwn(parts, part)) throw new HostError("options", `the bundle has no part ${JSON.stringify(part)}; its parts are ${names}`);
    const entry = parts[part];
    const keys = entry?.host_modules;
    const own = new Set<unknown>(Array.isArray(keys) ? keys : []);
    listed = listed.filter((key) => own.has(key));
    const named = entry?.plugin_part;
    if (typeof named === "string" && named !== "") pluginPart = named;
    else bundled = undefined;
    // The registry is the process's: a module of another part, which
    // this part's processes never register, is not put in it.
    // The keys alone: no value is read yet.
    moduleKeys = Object.keys(moduleSource);
    for (const key of moduleKeys) {
      if (!listed.includes(key)) {
        throw new HostError("options", `hostModules has the module ${JSON.stringify(key)}, which the part ${part} does not list; its modules are ${listed.length > 0 ? listed.join(", ") : "none"}`);
      }
    }
  }
  const serving: Served = { digest, part: part ?? null, pluginPart: pluginPart ?? null };
  const g = globalThis as Record<symbol, unknown>;
  const conflict = servedConflict(g[SERVED] as Served | undefined, serving);
  if (conflict !== undefined) throw new HostError("options", conflict);
  if (bundled !== undefined && hostPlugin !== undefined) {
    if (pluginPart !== undefined) {
      throw new HostError("options", `the part ${part} uses the bundle's own host plugin, ${String(bundled.key)}, and the plugin option gives another; give one of them`);
    }
    throw new HostError("options", `the bundle has its own host plugin, ${String(bundled.key)}, and the plugin option gives another; give one of them`);
  }
  // This process evaluates the bundle's own plugin before the engine's
  // handshake reports whether the bundle verified, so it checks the
  // module first and takes it, before it publishes any process-wide state:
  // a plugin from the same path with other bytes, held or copied by another
  // connect(), is refused here. The engine checks the whole bundle before
  // the module is imported (below).
  const plugin = bundled === undefined ? undefined : verifiedPlugin(bundle, bundled, files);
  held.release = plugin?.release;
  // From here on the part's modules and plugin are this process's: the
  // binding holds before any module's value is read, and stays if reading
  // one throws, so a getter's effects never serve another part.
  g[SERVED] ??= serving;
  // The modules' values, now that the plugin, the keys and the process are
  // checked. Of a bundle without parts, as before parts; of a bundle with
  // parts, by the keys checked, a getter's once.
  const hostModules: [string, object][] =
    parts === undefined ? Object.entries(moduleSource) : moduleKeys.map((key) => [key, (moduleSource as Record<string, object>)[key]]);
  // Before any step module loads: a step that imports a host-provided
  // module takes it from the registry when it loads.
  register(hostModules, listed, diag);
  // The bundle's codebase assets go into the working directory before any
  // step loads, as a spawned harness extracts them into its own (WR-50,
  // D10).
  try {
    extractAssets(bundle, workdir);
  } catch (e) {
    throw new HostError("assets", `cannot extract the bundle's assets: ${(e as Error).message}`);
  }
  const killAfter = o.watchdog?.killAfter ?? 30000;
  // The extra "pipe" is a socketpair on Bun 1.4.3, as on 1.3.10: the
  // child's fd 3.
  // Through require, not a named import: a named import of a builtin fixes
  // its ESM bindings for every later importer, so a step's named import of
  // node:child_process would miss the runtime's wrappers (ADR 0004, item 7).
  const { spawn } = createRequire(import.meta.url)("node:child_process") as typeof import("node:child_process");
  // The identity reaches the engine as a file it reads before its welcome
  // (-identity), in a directory of its own, removed once the engine has
  // answered, or as soon as writing it or starting the engine fails, and
  // in any case when the attempt ends (connect).
  let identityDir: string | undefined;
  let identityFile: string | undefined;
  const dropIdentityFile = () => {
    if (identityDir) rmSync(identityDir, { recursive: true, force: true });
  };
  held.dropIdentityFile = dropIdentityFile;
  if (identity !== undefined) {
    identityDir = mkdtempSync(join(tmpdir(), "wl-identity-"));
    identityFile = join(identityDir, "identity.json");
    try {
      writeFileSync(identityFile, identity);
    } catch (e) {
      dropIdentityFile();
      throw e;
    }
  }
  // The host command's flags. A -digest pin among engineFlags means what
  // the host command makes of it, so the check before a bundle's own plugin
  // runs gets the same flags.
  const hostFlags = [
    ...["--bundle", bundle, "--workdir", workdir, "--kill-after", `${killAfter}ms`],
    ...(part !== undefined ? ["-part", part] : []),
    // This SDK serves bundles with parts, and says so: the engine refuses
    // a bundle with parts to a host that does not, such as an SDK of an
    // earlier release, whose check would let it load the plugin for any
    // part.
    ...(parts !== undefined ? ["-host-parts"] : []),
    ...(o.readCache ? ["-read-cache"] : []),
    ...(o.skipArgsFile ? ["-skip-args-file"] : []),
    ...(o.resultPollsForAllJobs ? ["-result-polls-for-all-jobs"] : []),
    ...(o.refuseComputedReferences ? ["-refuse-computed-references"] : []),
    ...foreignFlags,
    ...remoteFlags,
    ...(store ? ["-resource-store", store.kind] : []),
    ...(store?.kind === "redis" && store.prefix !== undefined ? ["-redis-prefix", store.prefix] : []),
    ...(store?.kind === "redis" && store.allowEviction ? ["-redis-allow-eviction"] : []),
    ...(identityFile ? ["-identity", identityFile] : []),
    ...engineFlags,
  ];
  // The handshake reports the engine's checks of the bundle only after the
  // plugin has run, so the engine checks it first.
  if (plugin !== undefined) await engineChecks(spawn, o, hostFlags, digest);
  // The second one, the child's fd 4, carries only the child frames that
  // announce the steps' child groups (WR-55), written synchronously: the
  // socket may hold bytes it has not written yet, which such a write would
  // overtake, and the step may block the event loop right after.
  let child: ReturnType<typeof spawn>;
  try {
    child = spawn(
      o.engine,
      [...(o.engineArgs ?? []), "host", ...hostFlags],
      {
        stdio: ["ignore", "inherit", "inherit", "pipe", "pipe"],
        // The Redis URL and the real Windmill's token reach the engine
        // only in its environment: a command line shows in ps. The engine
        // reads each once and unsets it.
        ...(store?.kind === "redis" || remote !== undefined
          ? {
              env: {
                ...process.env,
                ...(store?.kind === "redis" ? { WL_REDIS_URL: store.url } : {}),
                ...(remote !== undefined ? { WL_REMOTE_WINDMILL_TOKEN: remote.token } : {}),
              },
            }
          : {}),
      },
    );
  } catch (e) {
    dropIdentityFile();
    throw e;
  }
  let settle: { resolve: () => void; reject: (e: Error) => void };
  const ready = new Promise<void>((resolve, reject) => (settle = { resolve, reject }));
  const started = new Promise<Error | undefined>((resolve) => {
    child.once("spawn", () => resolve(undefined));
    child.once("error", (e) => resolve(e));
  });
  const failed = await started;
  const sock = child.stdio[3] as Socket | null;
  if (failed || !sock) {
    dropIdentityFile();
    throw new HostError("engine_start", `${o.engine}: ${failed?.message ?? "no socket for file descriptor 3"}`);
  }
  child.on("error", (e) => diag(`windmill-lite: engine process: ${e.message}`));
  // The child channel's own descriptor, which Bun 1.4.3's socket keeps in
  // its handle, as 1.3.10's did; the socket itself is never read or written, and holds the
  // host's event loop open no more than the engine's socket does.
  const chan = child.stdio[4] as (Socket & { _handle?: { fd?: unknown } }) | null;
  chan?.unref();
  const chanFd = chan?._handle?.fd;
  if (typeof chanFd !== "number") diag("windmill-lite: no child channel to the engine; child groups are announced on its socket");
  const children =
    typeof chanFd === "number"
      ? (b: Uint8Array) => {
          // Waits for a full channel, as a spawned harness waits for its
          // socket; the engine reads it on a goroutine of its own.
          const deadline = Date.now() + 30_000;
          for (let off = 0; off < b.length; ) {
            try {
              off += writeSync(chanFd, b, off, b.length - off);
            } catch (e) {
              if ((e as { code?: string }).code !== "EAGAIN" || Date.now() > deadline) throw e;
              Bun.sleepSync(1);
            }
          }
        }
      : undefined;
  let inflight = 0;
  // Called each time no run is in flight.
  const idle: (() => void)[] = [];
  let draining = false;
  let drained: Promise<void> | undefined;
  let closing = false;
  // Whether the connection to the engine has ended, by close() or not.
  let ended = false;
  let welcomed = false;
  let refused: HostError | undefined;
  let recycle: string | null = null;
  let rssSamples = 0;
  const trip = (reason: string, detail: string) => {
    if (recycle !== null) return;
    recycle = reason;
    diag(`windmill-lite: recycle trigger ${reason}: ${detail}`);
    o.onRecycle?.(reason);
  };
  const triggers = o.recycle;
  const checkRecycle = (h: HostHealth) => {
    if (!triggers) return;
    if (triggers.rss !== undefined) {
      rssSamples = h.rss >= triggers.rss ? rssSamples + 1 : 0;
      if (rssSamples >= (triggers.samples ?? 2)) trip("rss", `${h.rss} bytes resident on ${rssSamples} heartbeats, the trigger is ${triggers.rss}`);
    }
    if (triggers.modules !== undefined && h.modules > triggers.modules) trip("modules", `${h.modules} script modules loaded, more than ${triggers.modules}`);
    if (triggers.retired !== undefined) {
      let n: number;
      try {
        n = triggers.retired.count();
      } catch (e) {
        diag(`windmill-lite: the retired-entry count failed: ${e instanceof Error ? e.message : String(e)}`);
        return;
      }
      if (n > triggers.retired.max) trip("retired", `${n} pooled entries retired and not released, more than ${triggers.retired.max}`);
    }
  };
  const collections: Omit<Health["collections"], "dueNow"> = { count: 0, lastMs: null, totalMs: 0, due: 0, deferredMs: 0, maxDeferredMs: 0 };
  // When the last collection ended, or failed.
  let collectedAt = -Infinity;
  // The "idle" policy's state: when the due collection became due, since
  // when the host has been seen idle (null while a run is open or an
  // invocation was last seen running), and the timer that checks again
  // once the quiet period has passed.
  let dueAt: number | null = null;
  let idleSince: number | null = performance.now();
  let quietTimer: ReturnType<typeof setTimeout> | undefined;
  const disarm = () => {
    if (quietTimer === undefined) return;
    realTimers.clearTimeout(quietTimer);
    quietTimer = undefined;
  };
  const collectNow = () => {
    const start = performance.now();
    if (dueAt !== null) {
      const waited = start - dueAt;
      collections.deferredMs += waited;
      collections.maxDeferredMs = Math.max(collections.maxDeferredMs, waited);
      dueAt = null;
    }
    try {
      Bun.gc(true);
    } catch (e) {
      // The cooldown starts anyway, so a collection that keeps failing
      // writes at most one line per cooldown, or per heartbeat when the
      // cooldown is shorter than the heartbeat interval.
      collectedAt = performance.now();
      diag(`windmill-lite: the collect trigger's collection failed: ${e instanceof Error ? e.message : String(e)}`);
      return;
    }
    collectedAt = performance.now();
    const ms = collectedAt - start;
    collections.count++;
    collections.lastMs = ms;
    collections.totalMs += ms;
  };
  // The heartbeat observer calls this once the runtime has queued the
  // heartbeat's ping (under backpressure the socket takes it later), and
  // after the recycle triggers have read the same health, so a collection
  // changes neither the ping's health nor those triggers.
  const maybeCollect = (h: HostHealth) => {
    if (!collect) return;
    if (!whenIdle) {
      if (h.rss < collect.rss || performance.now() - collectedAt < cooldown) return;
      collections.due++;
      collectNow();
      return;
    }
    // A collection stays due until it runs, whatever the resident set
    // reads in the meantime.
    if (dueAt === null && h.rss >= collect.rss && performance.now() - collectedAt >= cooldown) {
      dueAt = performance.now();
      collections.due++;
    }
    checkIdle(h.in_flight, false);
  };
  // The "idle" policy's check, given the invocations running: at each
  // heartbeat, when the run count drops to 0 (atZero), and from its own
  // timer. Idle starts at connect. A submitted run clears it, and so does
  // a check that finds an invocation running; the next check that finds
  // no run open and none running starts it again. An invocation then
  // running belongs to a run that has ended, and none starts until a run
  // is submitted, so a step that outlives its run delays the quiet period
  // until a check finds it ended. running counts only invocations in the
  // running state: one that was abandoned, or whose outcome is fixed, has
  // no caller waiting for it, and counting it would let a step that never
  // settles stop every collection. At the zero the run's caller has not
  // had its outcome yet: its continuation runs before any timer, so the
  // check never collects there. The timer is outside every invocation,
  // unfenced, and keeps no process alive. close() and the end of the
  // engine connection clear it, and a check after either does nothing.
  const checkIdle = (running: number, atZero: boolean) => {
    disarm();
    if (closing || ended || inflight > 0) return;
    const now = performance.now();
    if (running > 0) idleSince = null;
    else idleSince ??= now;
    if (dueAt === null || idleSince === null) return;
    const left = quiet - (now - idleSince);
    if (left <= 0 && !atZero) {
      collectNow();
      return;
    }
    quietTimer = invocations.exit(() =>
      realTimers.setTimeout(
        () => {
          quietTimer = undefined;
          try {
            checkIdle(runtime.hostHealth().in_flight, false);
          } catch (e) {
            diag(`windmill-lite: the collect trigger's idle check failed: ${e instanceof Error ? e.message : String(e)}`);
          }
        },
        Math.max(0, left),
      ),
    );
    quietTimer.unref();
  };
  const exited = new Promise<{ code: number | null; signal: string | null }>((resolve) =>
    child.on("exit", (code, signal) => resolve({ code, signal })),
  );
  const runtime = new Runtime({
    bundleDir: bundle,
    bundleDigest: digest,
    part,
    host: true,
    children,
    diag,
    plugin: hostPlugin,
    transport: {
      // Accepting nothing while the socket's buffer is full keeps the
      // sender's order: a small frame waits behind at most one part frame
      // (ADR 0004), not behind every part already handed to the socket.
      write: (b) => {
        if (sock.destroyed) return -1;
        if (sock.writableNeedDrain) return 0;
        sock.write(b);
        return b.length;
      },
      end: () => sock.end(),
    },
    onWelcome: () => {
      welcomed = true;
      settle.resolve();
    },
    onReject: (code, message) => {
      refused = new HostError(code, message);
    },
    // Installed only when a trigger is set: without one, a heartbeat costs
    // the host nothing more than its ping.
    onHeartbeat:
      triggers || collect
        ? (h) => {
            try {
              checkRecycle(h);
            } finally {
              maybeCollect(h);
            }
          }
        : undefined,
    exit: (code) => {
      // Nothing collects once the engine has gone: the quiet timer is
      // cleared, and every later idle check returns.
      ended = true;
      disarm();
      if (!welcomed) {
        settle.reject(refused ?? new HostError("rejected", `the engine refused this host (harness exit code ${code}); see its stderr`));
        return;
      }
      exited.then((status) => {
        if (closing) return;
        if (o.onEngineExit) return o.onEngineExit(status);
        diag(`windmill-lite: the engine exited (${status.signal ?? `code ${status.code}`}); exiting so that the supervisor restarts the host`);
        // The real exit: this may run in an invocation's context, where
        // process.exit is intercepted (D11).
        exitProcess(1);
      });
    },
  });
  sock.on("data", (d: Buffer) => runtime.onData(new Uint8Array(d.buffer, d.byteOffset, d.length)));
  sock.on("drain", () => runtime.onDrain());
  sock.on("close", () => runtime.onClose());
  sock.on("error", (e) => diag(`windmill-lite: engine socket: ${e.message}`));
  // The bundle's own plugin loads as a spawned harness loads one (main.ts):
  // after the registry, from which its bundle takes the host-provided
  // modules, and after the runtime has installed its process-wide hooks
  // and the native realms have taken the web APIs, before the hello that
  // carries its declaration. A fetch wrapper it installs at load thus
  // wraps the runtime's fetch view in both modes, and reaches no native
  // realm.
  // The engine may end while the plugin loads (its own checks fail, or it
  // stops waiting for the hello): connect() then rejects with the engine's
  // refusal at once, without waiting for the plugin's evaluation, and
  // sends no hello.
  if (plugin !== undefined) {
    let engineError: unknown;
    const engineEnded = new Promise<undefined>((resolve) =>
      ready.catch((e: unknown) => {
        engineError = e;
        resolve(undefined);
      }),
    );
    // From here on this process's later runtimes give their native realms
    // the first fetch view, which a wrapper that this plugin installs on
    // globalThis.fetch does not replace.
    // The copy is part of the guarded start: a copy that cannot be made, or
    // a conflict with an overlapping connect(), stops the engine as a load
    // failure does.
    let load: Promise<{ plugin: Plugin } | { failed: unknown } | { copyFailed: unknown }>;
    try {
      // A plugin part loads once in the process, whichever connect()
      // started it (SERVED); a plugin without parts, as before, once per
      // copy that this SDK made.
      const served = g[SERVED] as Served;
      let shared = pluginPart === undefined ? undefined : served.plugin;
      const copy = shared === undefined ? pluginCopy(plugin) : undefined;
      noteBundledPlugin();
      if (shared === undefined) {
        shared = loadPlugin(copy!, pluginPart);
        if (pluginPart !== undefined) served.plugin = shared;
      }
      load = shared.then(
        (p) => ({ plugin: p }),
        (failed: unknown) => ({ failed }),
      );
    } catch (e) {
      load = Promise.resolve({ copyFailed: e });
    }
    const outcome = await Promise.race([load, engineEnded]);
    let failed: { error: unknown; kind: "engine" | "load" | "copy" } | undefined;
    if (outcome === undefined) failed = { error: engineError, kind: "engine" };
    else if ("copyFailed" in outcome) failed = { error: outcome.copyFailed, kind: "copy" };
    else if ("failed" in outcome) failed = { error: outcome.failed, kind: "load" };
    else {
      try {
        runtime.usePlugin(outcome.plugin);
      } catch (e) {
        failed = { error: e, kind: "load" };
      }
    }
    if (failed !== undefined) {
      // The engine stops first, whatever the error: it has had no hello,
      // and exits once its socket closes.
      try {
        sock.destroy();
      } finally {
        child.kill();
      }
      // Only the engine's and the copy's errors, which this module makes,
      // may be HostErrors; a plugin's thrown value is never inspected.
      if (failed.kind !== "load" && failed.error instanceof HostError) throw failed.error;
      if (failed.kind === "engine") throw new HostError("rejected", thrownText(failed.error));
      throw new HostError("bundle", `cannot ${failed.kind === "copy" ? "copy" : "load"} the bundle's host plugin: ${thrownText(failed.error)}`);
    }
  }
  runtime.start();
  try {
    await ready;
  } finally {
    dropIdentityFile();
  }

  return {
    enginePid: child.pid ?? -1,
    run(path, args = {}, opts = {}) {
      if (draining) return Promise.reject(new HostError("draining", "the host is draining and takes no new runs"));
      let selectors;
      let budgets;
      try {
        selectors = {
          write_capable: runSelectors("writeCapable", opts.writeCapable),
          halt_before: runSelectors("haltBefore", opts.haltBefore),
          halt_after: runSelectors("haltAfter", opts.haltAfter),
        };
        budgets = {
          deadline_ms: runBudget("deadlineMs", opts.deadlineMs),
          pre_write_deadline_ms: runBudget("preWriteDeadlineMs", opts.preWriteDeadlineMs),
          identity: identityJSON("the run's identity", opts.identity),
        };
      } catch (e) {
        return Promise.reject(new HostError("refused", (e as Error).message));
      }
      let runData: string | undefined;
      try {
        // Read once: an accessor runs one time, and what it throws rejects.
        const data = opts.data;
        if (data !== undefined) {
          runData = JSON.stringify(data);
          if (runData === undefined) return Promise.reject(new HostError("refused", "data: JSON.stringify encodes it as nothing"));
        }
      } catch (e) {
        return Promise.reject(e);
      }
      let submitted;
      try {
        // Submitted synchronously, so the scope captured is the caller's.
        submitted = runtime.submit(
          opts.kind ?? "flow",
          path,
          JSON.stringify(args),
          {
            intercept: opts.intercept && JSON.stringify(opts.intercept),
            ...selectors,
            fatal_error_names: opts.fatalErrorNames,
            ...budgets,
            clock: opts.clock,
            run_data: runData,
          },
          opts.onSettled,
        );
      } catch (e) {
        return Promise.reject(e);
      }
      const { id, done } = submitted;
      inflight++;
      if (whenIdle) idleSince = null;
      const cancel = () => runtime.cancelRun(id);
      if (opts.signal?.aborted) cancel();
      else opts.signal?.addEventListener("abort", cancel, { once: true });
      return done
        .then(
          (o): RunResult => ({
            id,
            status: o.status,
            result: o.result === undefined ? undefined : JSON.parse(o.result),
            mayHaveMutated: o.may_have_mutated,
            warnings: o.warnings,
            latched: o.latched,
            deviations: o.deviations,
            cancelCause: o.cancel_cause,
            ...(o.answer === undefined ? {} : { answer: JSON.parse(o.answer) }),
          }),
          (e) => {
            throw e instanceof RunError ? new HostError(e.code, e.detail) : e;
          },
        )
        .finally(() => {
          inflight--;
          opts.signal?.removeEventListener("abort", cancel);
          if (inflight === 0) for (const cb of idle.splice(0)) cb();
          if (inflight === 0 && whenIdle) checkIdle(runtime.hostHealth().in_flight, true);
        });
    },
    health: () => ({ ...runtime.hostHealth(), runs: inflight, draining, recycle, collections: { ...collections, dueNow: dueAt !== null } }),
    drain(timeoutMs) {
      draining = true;
      // The engine refuses the runs that reach it from now on, and says
      // bye once those in flight have ended.
      drained ??= new Promise<void>((resolve) => {
        try {
          runtime.drainEngine(resolve);
        } catch (e) {
          diag(`windmill-lite: drain: ${(e as Error).message}`);
          resolve();
        }
      });
      // Done once the engine said bye, after the outcome of every run it
      // took, and every caller has its run's outcome; or at the deadline.
      const settledIn = new Promise<void>((resolve) => (inflight === 0 ? resolve() : idle.push(resolve)));
      let timer: ReturnType<typeof setTimeout> | undefined;
      const deadline = new Promise<void>((resolve) => (timer = setTimeout(resolve, Math.max(0, timeoutMs))));
      return Promise.race([Promise.all([drained, settledIn]), deadline]).then(
        () => clearTimeout(timer),
        () => clearTimeout(timer),
      );
    },
    async close() {
      closing = true;
      disarm();
      sock.end();
      await exited;
    },
  };
}
