// Host plugins (ADR 0008): TypeScript hooks and providers that the engine
// calls over host_call frames, answered here, in the harness, and around
// wrappers, which the harness runs around a step when an invoke names
// them. A plugin declares its hooks and their selectors up front; the
// harness sends that declaration in its hello, and the engine builds its
// Go hook seams from it, asking the plugin only for the sites the
// selectors match. Selector matching stays in Go, written once: a
// host_call for an interception or an argument rewrite names the declared
// entry by its index, as an invoke names its around wrappers; the other
// hooks and the providers go by name.
//
// In host mode the plugin is an object the host passes to the host SDK's
// connect; in a warm harness the engine spawned, it is the default export
// of a module the engine names (wl.Options.Plugin, `--plugin`). A bundle's
// own plugin module may define parts (ADR 0014, PluginParts): a process
// then calls the function of its runtime's part alone (`--plugin-part`).

/** A selector (ADR 0008): a flow's module, with an optional occurrence,
 * iterations or branches, or a script. The form of the host contract's
 * selectors (ir.Selector). */
export type Selector = {
  flow?: string;
  module?: string;
  occurrence?: number;
  iterations?: number[];
  branches?: string[];
  script?: string;
};

/** A call site as a hook sees it: its typed path (ADR 0011), the flow
 * whose module list holds it, the module's id, and a leaf's script path. */
export type Site = { path: string; flow: string; module: string; script: string };

/** What an interception, an argument rewrite or a provider gets. */
export type Call = { run: string; site: Site; args: Record<string, unknown> };

/** What an interception or a provider answers in place of the job: its
 * result, or, with failed, its error value (H1). */
export type Outcome = { result: unknown; failed?: boolean };

/** How a step's invocation ended, as an around wrapper's next() gives it:
 * the harness's outcome, and for ok and error the result or error value. */
export type StepOutcome = { outcome: "ok" | "error" | "escaped" | "empty"; result?: unknown };

/** What an around wrapper gets: the invocation's run, site path, script,
 * arguments and environment. */
export type AroundCall = { run: string; site: string; script: string; args: Record<string, unknown>; env: Record<string, string> };

/** A site's record in the trace (H6, H9), as the hooks see it: every
 * field of the engine's record, as a Go hook sees it, in snake_case.
 * Arguments and results are in stored form; `args` are the arguments as
 * stored, after H2, and `resolved_args` the same after `$var:`/`$res:`
 * resolution, as the step received them (JE-V3); `args_before_rewrite`
 * are those H2 replaced. `carried` is what the module carries on, which
 * differs from `result` after an error stop. `start` is RFC 3339 and
 * `duration_ms` times the site's job. */
export type StepRecord = {
  site: string;
  attempt: number;
  failed_retries: string[];
  job?: string;
  status: string;
  module?: string;
  ran: boolean;
  skipped: boolean;
  abandoned: boolean;
  cached: boolean;
  hooks: string[];
  args_before_rewrite?: unknown;
  args?: unknown;
  resolved_args?: unknown;
  result?: unknown;
  carried?: unknown;
  result_origin?: string;
  carried_origin?: string;
  result_nested?: string[];
  carried_nested?: string[];
  branch_chosen?: { type: string; branch?: number };
  start?: string;
  duration_ms: number;
  /** What the invocation produced after it settled or was abandoned (D9). */
  late: { kind: string; body?: unknown; final: boolean }[];
};

/** A platform call a step of the run made (ADR 0007), as the facade
 * recorded it. */
export type PlatformCall = {
  site: string;
  job: string;
  method: string;
  path: string;
  query: string;
  route: string;
  status: number;
  unsupported: boolean;
  message?: string;
};

/** A run's trace (H9), as onRunEnd and onRunSettled see it: every field of
 * the engine's trace, as a Go hook sees it, in snake_case. */
export type Trace = {
  run: string;
  bundle: string;
  module_state: string;
  shared_code: boolean;
  status: string;
  result?: unknown;
  result_origin?: string;
  result_nested?: string[];
  may_have_mutated: boolean;
  cached: boolean;
  latched?: string;
  /** Why a canceled run was canceled: "deadline", "pre_write_deadline",
   * "canceled", "closing" or "flow_timeout". */
  cancel_cause?: string;
  steps: StepRecord[];
  children: { site: string; id: string; modules: string[]; virtual: boolean[]; failure: boolean }[];
  warnings: Warning[];
  /** The deviations that depend on a run-time setting (H7, H10, D2, D15). */
  deviations: string[];
  /** The run's timings (ADR 0011). */
  spans: { site: string; kind: string; start: string; duration_ms: number }[];
  platform_calls: PlatformCall[];
};

/** A run's trace without its per-step parts: what a run-end hook that
 * declares "summary" gets (traceDetail). It has result, and result_nested,
 * only for a run whose status is "failure" or "canceled": the run's error,
 * with result_origin set, or what the flow's failure module returned. */
export type TraceSummary = Omit<Trace, "steps" | "children" | "spans" | "platform_calls">;

/** What a run-end hook that declares "none" gets (traceDetail). */
export type TraceNone = Pick<Trace, "run" | "status">;

/** How much of a run's trace a run-end hook gets: "full", the default,
 * "summary" (TraceSummary) or "none" (TraceNone). */
export type TraceDetail = "full" | "summary" | "none";

export type Warning = { code: string; message: string };

/** What onRunEnd may return besides warnings or nothing: a plain object
 * whose keys are warnings, answer or both, so at least one of them is
 * present. warnings are added to the run; answer, any JSON value, is the
 * run's answer, which its result carries (wl.Result.Answer). An answer of
 * null is an answer; leaving answer out, or undefined, gives none. */
export type RunEnd = { warnings: Warning[] | undefined; answer?: unknown } | { warnings?: Warning[]; answer: unknown };

/** The JSON text of the answer that onRunEnd gave, as JSON.stringify wrote
 * it once. The reply carries these bytes (replyText), so a getter or a
 * toJSON of the answer runs once. */
export class AnswerText {
  constructor(readonly text: string) {}
}

type MaybePromise<T> = T | Promise<T>;

export type Plugin = {
  /** H1: the first interception whose selector matches a site answers for
   * its job: a static value, or fn's outcome; undefined declines. */
  intercept?: { selector: Selector; static?: unknown; fn?: (c: Call) => MaybePromise<Outcome | undefined> }[];
  /** H2: every matching rewrite, in order, returns the arguments. */
  rewriteArgs?: { selector: Selector; fn: (c: Call) => MaybePromise<Record<string, unknown>> }[];
  /** H8: halts before or after the modules the selectors match. */
  haltBefore?: Selector[];
  haltAfter?: Selector[];
  /** H3: the write-capable sites; before the first of them launches in a
   * run, beforeFirstWrite is called once, and a throw vetoes the write,
   * which latches the run. */
  writeCapable?: Selector[];
  beforeFirstWrite?: (e: { run: string; site: Site }) => MaybePromise<void>;
  /** H7: error names that latch the run instead of reaching retry,
   * continue_on_error, skip_failures or skip_failure. */
  fatalErrorNames?: string[];
  /** H1's wrap: every matching wrapper runs around a leaf's invocation,
   * here, outermost first. It calls next() once to run the step; the
   * step's outcome stays its own, whatever the wrapper returns. A wrapper
   * that throws latches the run. */
  around?: { selector: Selector; fn: (c: AroundCall, next: () => Promise<StepOutcome>) => MaybePromise<unknown> }[];
  /** H6: observers of every module. */
  onModuleStart?: (e: { run: string; site: Site }) => MaybePromise<void>;
  onModuleEnd?: (e: { run: string; site: Site; record: StepRecord }) => MaybePromise<void>;
  /** H6: the modules whose end onModuleEnd gets, those that one of these
   * selectors matches; every module when absent. The engine sends a
   * module's whole record for each call, so a hook that reads few modules
   * names them here. */
  onModuleEndAt?: Selector[];
  /** H12: returns the invocation's environment, or changes e.env and
   * returns nothing. */
  invocationEnv?: (e: { run: string; site: Site; env: Record<string, string> }) => MaybePromise<Record<string, string> | void>;
  /** H9: warnings to append to the run's outcome, or a RunEnd, which also
   * gives the run its answer. */
  onRunEnd?: (t: Trace) => MaybePromise<Warning[] | RunEnd | void>;
  onRunSettled?: (t: Trace) => MaybePromise<void>;
  /** H9: how much of the trace each run-end hook gets; the full trace for
   * a hook it does not name. The full trace costs the engine and the host
   * about 3 µs per KB for every run, about 2 to 4 KB per step. A hook that
   * declares less types its argument as TraceSummary or TraceNone. */
  traceDetail?: { onRunEnd?: TraceDetail; onRunSettled?: TraceDetail };
  /** The named providers of mandatory host-provided sites (ADR 0002, ADR
   * 0008): an outcome, or undefined, which declines and fails the run
   * closed (provider_declined). */
  providers?: Record<string, (c: Call) => MaybePromise<Outcome | undefined>>;
  /** H13, the provider bridge (ADR 0007): the raw value of a resource or
   * a variable for a run, or undefined for none, when the run's own and
   * then the runtime's answer otherwise. The engine's router does
   * interpolation, errors and the 501 policy. */
  resource?: (path: string, e: { run: string }) => MaybePromise<{ type: string; value: unknown } | undefined>;
  variable?: (path: string, e: { run: string }) => MaybePromise<{ value: string; secret?: boolean } | undefined>;
};

/** The plugin of a harness that the engine spawned: a Plugin, which can
 * also report what it holds past its runs. A host's Plugin (host mode)
 * has no such member: host mode reads none, so a host's plugin keeps a
 * member of its own by that name, of any type. */
export type SpawnedPlugin = Plugin & {
  /** The age, in milliseconds, of the oldest resource that the plugin
   * still holds after that resource's run ended, or undefined (or 0) when
   * it holds none. The runtime calls it with the plugin as this, at every
   * health report, at once and outside every run, and reports the whole
   * milliseconds in the process's health; a warm pool's held-age trigger
   * replaces the process once the age reaches its bound. It answers no
   * host_call, so the declaration does not name it. */
  heldAge?: () => number | undefined;
};

/** A plugin module of several parts (ADR 0014): its default export, or
 * its export named plugin, is a plain object whose one own key is parts,
 * which maps each part's name to a function that returns the part's
 * plugin. A process of a bundle with parts calls the function of its
 * runtime's part alone, once, when it loads the plugin, and never another
 * part's: a part's setup, such as a fetch wrapper that it installs or a
 * module that it imports with import(), belongs in its function. The
 * module's top level runs in every process that loads the plugin. */
export type PluginParts = {
  parts: Record<string, () => MaybePromise<SpawnedPlugin>>;
};

/** A plugin's failure to answer a host_call: code is plugin_error or
 * unknown_hook. */
export class HostCallFailure extends Error {
  constructor(
    readonly code: "plugin_error" | "unknown_hook",
    message: string,
  ) {
    super(message);
  }
}

const SELECTOR_KEYS = ["flow", "module", "occurrence", "iterations", "branches", "script"] as const;

function selector(where: string, s: unknown): Selector {
  if (!s || typeof s !== "object" || Array.isArray(s)) throw new Error(`windmill-lite plugin: ${where}: a selector is an object`);
  const out: Record<string, unknown> = {};
  for (const k of SELECTOR_KEYS) if ((s as Record<string, unknown>)[k] !== undefined) out[k] = (s as Record<string, unknown>)[k];
  return out as Selector;
}

function fn(where: string, f: unknown) {
  if (typeof f !== "function") throw new Error(`windmill-lite plugin: ${where} is not a function`);
}

/** The plugin's declaration, the hello's plugin field: the hooks it
 * answers and their selectors (static interceptions with their values).
 * It throws on a plugin whose shape is wrong; the engine checks the
 * selectors themselves. */
export function declaration(p: Plugin): Record<string, unknown> {
  if (!p || typeof p !== "object") throw new Error("windmill-lite plugin: a plugin is an object");
  const d: Record<string, unknown> = {};
  if (p.intercept) {
    d.intercept = p.intercept.map((x, i) => {
      const where = `intercept[${i}]`;
      if ((x.fn === undefined) === (x.static === undefined)) throw new Error(`windmill-lite plugin: ${where}: give exactly one of static and fn`);
      if (x.fn !== undefined) fn(`${where}.fn`, x.fn);
      return x.fn !== undefined ? { selector: selector(where, x.selector) } : { selector: selector(where, x.selector), static: x.static };
    });
  }
  if (p.rewriteArgs) {
    d.rewrite_args = p.rewriteArgs.map((x, i) => {
      fn(`rewriteArgs[${i}].fn`, x.fn);
      return { selector: selector(`rewriteArgs[${i}]`, x.selector) };
    });
  }
  if (p.haltBefore) d.halt_before = p.haltBefore.map((s, i) => selector(`haltBefore[${i}]`, s));
  if (p.haltAfter) d.halt_after = p.haltAfter.map((s, i) => selector(`haltAfter[${i}]`, s));
  if (p.writeCapable) d.write_capable = p.writeCapable.map((s, i) => selector(`writeCapable[${i}]`, s));
  if (p.fatalErrorNames) {
    if (!Array.isArray(p.fatalErrorNames) || p.fatalErrorNames.some((n) => typeof n !== "string")) throw new Error("windmill-lite plugin: fatalErrorNames is a list of names");
    d.fatal_error_names = [...p.fatalErrorNames];
  }
  if (p.around) {
    d.around = p.around.map((x, i) => {
      fn(`around[${i}].fn`, x.fn);
      return { selector: selector(`around[${i}]`, x.selector) };
    });
  }
  for (const [key, name] of [
    ["beforeFirstWrite", "before_first_write"],
    ["onModuleStart", "on_module_start"],
    ["onModuleEnd", "on_module_end"],
    ["invocationEnv", "invocation_env"],
    ["onRunEnd", "on_run_end"],
    ["onRunSettled", "on_run_settled"],
    ["resource", "resource"],
    ["variable", "variable"],
  ] as const) {
    if (p[key] === undefined) continue;
    fn(key, p[key]);
    d[name] = true;
  }
  if (p.onModuleEndAt !== undefined) {
    if (!Array.isArray(p.onModuleEndAt) || p.onModuleEndAt.length === 0) throw new Error("windmill-lite plugin: onModuleEndAt is a list of at least one selector");
    if (p.onModuleEnd === undefined) throw new Error("windmill-lite plugin: onModuleEndAt without onModuleEnd");
    d.on_module_end_at = p.onModuleEndAt.map((s, i) => selector(`onModuleEndAt[${i}]`, s));
  }
  if (p.traceDetail !== undefined) {
    if (!p.traceDetail || typeof p.traceDetail !== "object") throw new Error("windmill-lite plugin: traceDetail is an object");
    const td: Record<string, TraceDetail> = {};
    for (const key of Object.keys(p.traceDetail)) {
      if (key !== "onRunEnd" && key !== "onRunSettled") throw new Error(`windmill-lite plugin: traceDetail.${key} is not a run-end hook`);
      const v = p.traceDetail[key];
      if (v === undefined) continue;
      if (v !== "full" && v !== "summary" && v !== "none") throw new Error(`windmill-lite plugin: traceDetail.${key} is "full", "summary" or "none"`);
      if (p[key] === undefined) throw new Error(`windmill-lite plugin: traceDetail.${key} without ${key}`);
      if (v !== "full") td[key === "onRunEnd" ? "on_run_end" : "on_run_settled"] = v;
    }
    // The default is left out, so a plugin that declares only "full"
    // declares what a plugin without traceDetail does.
    if (Object.keys(td).length > 0) d.trace_detail = td;
  }
  if (p.providers) {
    const names = Object.keys(p.providers).sort();
    for (const n of names) fn(`providers.${n}`, p.providers[n]);
    d.providers = names;
  }
  return d;
}

/** The outcome an interception or a provider answered, as the reply's
 * payload: decline, or a result with its failed flag. */
function outcome(where: string, o: Outcome | undefined): Record<string, unknown> {
  if (o === undefined) return { decline: true };
  if (!o || typeof o !== "object" || !("result" in o)) throw new HostCallFailure("plugin_error", `${where} answered ${JSON.stringify(o)}, neither undefined nor an outcome with a result`);
  return o.failed ? { result: o.result ?? null, failed: true } : { result: o.result ?? null };
}

/** Whether onRunEnd returned a RunEnd: a plain object, with no prototype
 * but Object's, whose keys are warnings, answer or both. Any other value
 * keeps the rules of warnings or nothing, so a Map, a Date, {} or an object
 * with another key answers plugin_error, as it always did. */
function isRunEnd(v: unknown): v is RunEnd {
  if (!v || typeof v !== "object" || Array.isArray(v)) return false;
  const proto = Object.getPrototypeOf(v);
  if (proto !== Object.prototype && proto !== null) return false;
  const keys = Object.keys(v);
  return keys.length > 0 && keys.every((k) => k === "warnings" || k === "answer");
}

/** The reply to on_run_end: the warnings that onRunEnd returned, and its
 * answer when it gave one, as an AnswerText. Each property of a RunEnd is
 * read once, and the answer is serialised once. An answer that JSON cannot
 * encode, such as a function, is a plugin_error, and so is one that
 * JSON.stringify throws on, such as a cycle; the engine bounds its size. */
function runEnd(out: unknown): Record<string, unknown> {
  let ws: unknown = out ?? [];
  let answer: unknown;
  if (isRunEnd(out)) {
    const keys = Object.keys(out);
    ws = (keys.includes("warnings") ? out.warnings : undefined) ?? [];
    if (keys.includes("answer")) answer = out.answer;
  }
  if (!Array.isArray(ws) || ws.some((w) => !w || typeof w.code !== "string" || typeof w.message !== "string")) {
    throw new HostCallFailure("plugin_error", "onRunEnd answered warnings that are not {code, message} objects");
  }
  const reply: Record<string, unknown> = { warnings: ws.map((w: Warning) => ({ code: w.code, message: w.message })) };
  if (answer !== undefined) {
    const text = JSON.stringify(answer);
    if (text === undefined) throw new HostCallFailure("plugin_error", "onRunEnd answered an answer that JSON cannot encode");
    reply.answer = new AnswerText(text);
  }
  return reply;
}

/** The forms of an on_run_end reply that carries an answer, smallest last:
 * with the answer; with its size in UTF-8 bytes as answer_bytes instead;
 * and with the warnings alone under dropped, a key one byte shorter than
 * warnings, which tells the engine that an answer was left out. */
export type ReplyForm = "answer" | "size" | "dropped";

/** A host_reply payload as JSON text: JSON.stringify's, with an on_run_end
 * reply's AnswerText written last as the raw answer, or in the smaller
 * form that form names. A payload without an AnswerText has one form. */
export function replyText(payload: Record<string, unknown>, form: ReplyForm = "answer"): string {
  const { answer, ...rest } = payload;
  if (!(answer instanceof AnswerText)) return JSON.stringify(payload);
  if (form === "size") return JSON.stringify({ ...rest, answer_bytes: new TextEncoder().encode(answer.text).length });
  if (form === "dropped") return JSON.stringify({ dropped: rest.warnings });
  const text = JSON.stringify(rest);
  return `${text.slice(0, -1)}${text === "{}" ? "" : ","}"answer":${answer.text}}`;
}

function entry<T>(list: T[] | undefined, index: unknown, hook: string): T {
  const e = typeof index === "number" ? list?.[index] : undefined;
  if (e === undefined) throw new HostCallFailure("unknown_hook", `the plugin declares no ${hook} entry ${JSON.stringify(index)}`);
  return e;
}

/** Answers one host_call: the hook's answer as the reply's payload. It
 * throws a HostCallFailure: unknown_hook for a hook the plugin does not
 * declare, plugin_error when the hook throws or answers what it does not
 * answer. */
export async function dispatch(p: Plugin, hook: string, run: string, payload: Record<string, unknown>): Promise<Record<string, unknown>> {
  const site = payload.site as Site;
  const call = (): Call => ({ run, site, args: (payload.args ?? {}) as Record<string, unknown> });
  const unknown = () => new HostCallFailure("unknown_hook", `the plugin declares no ${hook} hook`);
  try {
    switch (hook) {
      case "intercept": {
        const x = entry(p.intercept, payload.index, hook);
        if (!x.fn) throw new HostCallFailure("unknown_hook", `intercept entry ${payload.index} is static`);
        return outcome(`intercept[${payload.index}]`, await x.fn(call()));
      }
      case "rewrite_args": {
        const args = await entry(p.rewriteArgs, payload.index, hook).fn(call());
        if (!args || typeof args !== "object" || Array.isArray(args)) throw new HostCallFailure("plugin_error", `rewriteArgs[${payload.index}] answered arguments that are not an object`);
        return { args };
      }
      case "before_first_write":
        if (!p.beforeFirstWrite) throw unknown();
        await p.beforeFirstWrite({ run, site });
        return {};
      case "on_module_start":
        if (!p.onModuleStart) throw unknown();
        await p.onModuleStart({ run, site });
        return {};
      case "on_module_end":
        if (!p.onModuleEnd) throw unknown();
        await p.onModuleEnd({ run, site, record: payload.record as StepRecord });
        return {};
      case "invocation_env": {
        if (!p.invocationEnv) throw unknown();
        const env = { ...(payload.env as Record<string, string>) };
        const out = await p.invocationEnv({ run, site, env });
        const next = out ?? env;
        if (!next || typeof next !== "object" || Object.values(next).some((v) => typeof v !== "string")) {
          throw new HostCallFailure("plugin_error", "invocationEnv answered an environment whose values are not all strings");
        }
        return { env: next };
      }
      case "on_run_end":
        if (!p.onRunEnd) throw unknown();
        return runEnd(await p.onRunEnd(payload.trace as Trace));
      case "on_run_settled":
        if (!p.onRunSettled) throw unknown();
        await p.onRunSettled(payload.trace as Trace);
        return {};
      case "provide": {
        const name = String(payload.name);
        const f = p.providers && Object.hasOwn(p.providers, name) ? p.providers[name] : undefined;
        if (!f) throw new HostCallFailure("unknown_hook", `the plugin declares no provider ${JSON.stringify(name)}`);
        return outcome(`providers.${name}`, await f(call()));
      }
      case "resource": {
        if (!p.resource) throw unknown();
        const r = await p.resource(String(payload.path), { run });
        if (r === undefined) return { found: false };
        if (!r || typeof r.type !== "string") throw new HostCallFailure("plugin_error", "resource answered neither undefined nor {type, value}");
        return { found: true, type: r.type, value: r.value ?? null };
      }
      case "variable": {
        if (!p.variable) throw unknown();
        const v = await p.variable(String(payload.path), { run });
        if (v === undefined) return { found: false };
        if (!v || typeof v.value !== "string") throw new HostCallFailure("plugin_error", "variable answered neither undefined nor {value}");
        return { found: true, value: v.value, secret: v.secret === true };
      }
    }
    throw unknown();
  } catch (e) {
    if (e instanceof HostCallFailure) throw e;
    throw new HostCallFailure("plugin_error", e instanceof Error ? `${e.name}: ${e.message}` : String(e));
  }
}

/** Whether a plugin module's export is a PluginParts: a plain object (of
 * Object.prototype or of no prototype) whose one own key, by
 * Reflect.ownKeys, is parts. Any other export is a plugin without parts,
 * as it always was: one with a hook beside parts, enumerable or not, or a
 * symbol key, and an instance of a class, whose hooks its prototype holds,
 * with an own field parts. */
function isPluginParts(p: object): p is PluginParts {
  const proto = Object.getPrototypeOf(p);
  if (proto !== Object.prototype && proto !== null) return false;
  const keys = Reflect.ownKeys(p);
  return keys.length === 1 && keys[0] === "parts";
}

/** Each plugin part a process has made, by its module's namespace and the
 * part's name: a module that loads again, as for a host's second
 * connect(), gives back the same plugin, and the part's function runs
 * once, even for loads that overlap. The parts object is read once per
 * part, so a getter that makes a new one each time is called once. */
const partPlugins = new WeakMap<object, Map<string, Promise<SpawnedPlugin>>>();

/** Loads a warm harness's plugin: the default export of the module at
 * path, or its export named plugin. With part, the export must be a
 * PluginParts (ADR 0014): the plugin is what the function of that part
 * returns, and no other part's function runs. Without part, a PluginParts
 * is refused, and so is a part for a plugin without parts; the refusals of
 * a PluginParts without a part, or without the part, name its parts. */
export async function loadPlugin(path: string, part?: string): Promise<SpawnedPlugin> {
  const mod = (await import(path)) as { default?: SpawnedPlugin | PluginParts; plugin?: SpawnedPlugin | PluginParts };
  const p = mod.default ?? mod.plugin;
  if (!p || typeof p !== "object") throw new Error(`${path} exports no plugin (a default export, or one named plugin)`);
  if (!isPluginParts(p)) {
    if (part !== undefined) throw new Error(`${path} defines no parts, and the part ${JSON.stringify(part)} is selected`);
    declaration(p);
    return p;
  }
  // From the check of the cache to its entry nothing awaits, so a load
  // that overlaps this one finds the entry.
  let made = partPlugins.get(mod);
  if (made === undefined) partPlugins.set(mod, (made = new Map()));
  let plugin = part === undefined ? undefined : made.get(part);
  if (plugin === undefined) {
    const parts = p.parts;
    if (!parts || typeof parts !== "object" || Array.isArray(parts)) throw new Error(`${path}: parts is an object of parts by name`);
    const names = Object.keys(parts).sort();
    if (part === undefined) throw new Error(`${path} defines the parts ${names.join(", ")}, and none is selected`);
    if (!Object.hasOwn(parts, part)) throw new Error(`${path} defines no part ${JSON.stringify(part)}; its parts are ${names.join(", ")}`);
    const make = parts[part];
    if (typeof make !== "function") throw new Error(`${path}: parts.${part} is not a function`);
    plugin = Promise.resolve().then(() => make());
    made.set(part, plugin);
  }
  const out = await plugin;
  if (!out || typeof out !== "object") throw new Error(`${path}: the part ${part} returned no plugin`);
  declaration(out);
  return out;
}
