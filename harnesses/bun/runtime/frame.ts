// The harness side of the frame codec of ADR 0004 §Transport and framing.
// It mirrors internal/harness in Go: the same canonical envelope, the same
// part streams and the same error codes, checked by both against the golden
// frames in conformance/protocol/frames.json.

/** The largest frame payload: 1 MiB. Longer messages go as part frames. */
export const MAX_FRAME = 1 << 20;
/** The largest message unless the welcome lowers it: 512 MiB. */
export const DEFAULT_MAX_MESSAGE = 512 * 1024 * 1024;
/** Message bytes per part frame when splitting: the largest multiple of 3
 * whose base64 form leaves 1 KiB of the frame for the part envelope. */
export const PART_CHUNK = Math.floor((MAX_FRAME - 1024) / 4) * 3;

export class ProtocolError extends Error {
  constructor(
    readonly code: string,
    message: string,
  ) {
    super(`harness protocol: ${code}: ${message}`);
  }
}

const encoder = new TextEncoder();
// ignoreBOM keeps a leading byte order mark, which JSON.parse then
// refuses, as the Go decoder does.
const strictDecoder = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

/** A raw JSON value, spliced into an envelope byte for byte. */
export class Raw {
  constructor(readonly text: string) {}
}

export type Health = {
  in_flight: number;
  abandoned: number;
  errors: number;
  lag_ms: number;
  rss: number;
  /** How many runs' data the process holds, until their run_released;
   * written only when not 0. */
  runs_held?: number;
  /** What the host plugin's heldAge reports: the age, in whole
   * milliseconds, of the oldest resource it still holds after that
   * resource's run ended; written only when not 0. */
  held_age_ms?: number;
};

/** A message as it is encoded: raw values are Raw, the rest plain. */
export type Outgoing = { t: string; [k: string]: unknown };

/** Field order of each message type, after `t` (ADR 0004 message table). */
const FIELDS: Record<string, readonly string[]> = {
  hello: ["proto", "harness", "runtime", "caps", "bundle", "part", "pid", "workdir", "plugin"],
  welcome: ["proto", "engine", "bundle", "config", "reject"],
  invoke: ["id", "run", "site", "script", "entry", "args", "env", "boundary", "around", "budget", "run_data_id", "run_data"],
  result: ["id", "outcome", "body", "origin", "tail", "exit_code", "settled"],
  late: ["id", "kind", "body", "settled"],
  cancel: ["id", "reason"],
  log: ["id", "lines"],
  warning: ["id", "code", "message", "left", "untracked"],
  child: ["id", "pid", "token"],
  platform: ["id", "inv", "method", "url", "headers", "body"],
  platform_reply: ["id", "status", "headers", "body"],
  run: ["id", "kind", "path", "args", "intercept", "write_capable", "halt_before", "halt_after", "fatal_error_names", "deadline_ms", "pre_write_deadline_ms", "clock", "identity", "run_data"],
  run_done: ["id", "status", "result", "may_have_mutated", "warnings", "latched", "deviations", "error", "cancel_cause", "answer"],
  run_cancel: ["id", "reason", "canceler"],
  run_settled: ["id"],
  host_call: ["id", "hook", "run", "site", "payload", "run_data_id", "run_data"],
  host_reply: ["id", "payload", "error"],
  run_released: ["run", "run_data_id"],
  reserve: ["id", "inv", "bytes"],
  reserve_reply: ["id", "refused"],
  ping: ["id", "in_flight", "abandoned", "errors", "lag_ms", "rss", "runs_held", "held_age_ms"],
  pong: ["id", "in_flight", "abandoned", "errors", "lag_ms", "rss", "runs_held", "held_age_ms"],
  part: ["id", "seq", "last", "chunk"],
  drain: [],
  bye: [],
};

/** Field order of nested objects. */
const NESTED: Record<string, readonly string[]> = {
  harness: ["kind", "version"],
  caps: ["fetch", "native", "fresh", "host", "process_only"],
  config: ["module_state", "heartbeat_ms", "max_message", "facade", "foreign_windmill_origins", "process_only_env"],
  reject: ["code", "message"],
  error: ["code", "message"],
};

function value(v: unknown, nestedOrder?: readonly string[]): string {
  if (v instanceof Raw) return v.text;
  // Bytes (a platform body) travel as padded standard base64.
  if (v instanceof Uint8Array) return JSON.stringify(toBase64(v));
  if (typeof v === "number") {
    if (!Number.isSafeInteger(v)) throw new ProtocolError("bad_field", `number ${v} is not an integer`);
    return String(v);
  }
  if (typeof v === "string" || typeof v === "boolean") return JSON.stringify(v);
  if (Array.isArray(v)) return "[" + v.map((x) => value(x)).join(",") + "]";
  if (v && typeof v === "object") {
    const o = v as Record<string, unknown>;
    // Protocol objects use their fixed order; data objects (env, headers)
    // sort their keys by UTF-16 code units, as Go sorts them bytewise for
    // the ASCII names the cases use.
    const keys = nestedOrder ? nestedOrder.filter((k) => present(k, o[k])) : Object.keys(o).sort();
    return "{" + keys.map((k) => JSON.stringify(k) + ":" + value(o[k])).join(",") + "}";
  }
  throw new ProtocolError("bad_field", `cannot encode ${typeof v}`);
}

/** Lists of a protocol object that are absent when null or empty, as Go
 * reads and writes them: an empty list means none. */
const ABSENT_WHEN_EMPTY = new Set(["foreign_windmill_origins", "process_only_env"]);

/** Booleans of a protocol object that are absent when false or null, as Go
 * reads and writes them: the hello's process_only capability. */
const ABSENT_WHEN_FALSE = new Set(["process_only"]);

/** Whether field k of a protocol object, of value v, is written and kept
 * when decoded: a field that is undefined is not, and neither is an
 * ABSENT_WHEN_EMPTY list that is null or empty, or an ABSENT_WHEN_FALSE
 * boolean that is false or null. Every other field keeps the codec's rules
 * as they are. */
function present(k: string, v: unknown): boolean {
  if (ABSENT_WHEN_EMPTY.has(k)) return v != null && !(Array.isArray(v) && v.length === 0);
  if (ABSENT_WHEN_FALSE.has(k)) return v != null && v !== false;
  return v !== undefined;
}

/** Boolean fields written only when true, as Go writes them. */
const WRITTEN_WHEN_TRUE = new Set(["run_done.may_have_mutated", "invoke.budget"]);

/** String fields written only when not empty, as Go writes them: an empty
 * one counts as absent, on decoding too. */
const WRITTEN_WHEN_NOT_EMPTY = new Set(["run_done.cancel_cause", "run_cancel.reason", "run_cancel.canceler", "reserve_reply.refused"]);
/** Integer fields that Go writes only when they are not 0. */
const WRITTEN_WHEN_NOT_ZERO = new Set(["ping.runs_held", "pong.runs_held", "ping.held_age_ms", "pong.held_age_ms"]);

/** The canonical payload text of a message. */
export function encodeText(m: Outgoing): string {
  const order = Object.hasOwn(FIELDS, m.t) ? FIELDS[m.t] : undefined;
  if (!order) throw new ProtocolError("unknown_type", `message type ${JSON.stringify(m.t)}`);
  let s = '{"t":' + JSON.stringify(m.t);
  for (const k of order) {
    const v = m[k];
    if (v === undefined || (v === false && WRITTEN_WHEN_TRUE.has(`${m.t}.${k}`)) || (v === "" && WRITTEN_WHEN_NOT_EMPTY.has(`${m.t}.${k}`)) || (v === 0 && WRITTEN_WHEN_NOT_ZERO.has(`${m.t}.${k}`))) continue;
    s += "," + JSON.stringify(k) + ":" + value(v, NESTED[k]);
  }
  return s + "}";
}

/** The canonical payload bytes of a message. */
export function encode(m: Outgoing): Uint8Array {
  return encoder.encode(encodeText(m));
}

/** A frame: the payload's length as 4 bytes big-endian, then the payload. */
export function frame(payload: Uint8Array): Uint8Array {
  const out = new Uint8Array(4 + payload.length);
  new DataView(out.buffer).setUint32(0, payload.length);
  out.set(payload, 4);
  return out;
}

function toBase64(b: Uint8Array): string {
  return Buffer.from(b.buffer, b.byteOffset, b.length).toString("base64");
}

/** Strict, padded standard base64; anything else is bad_chunk. A part
 * chunk must not be empty; a platform body may be. */
function fromBase64(s: string, allowEmpty = false): Uint8Array {
  const b = Buffer.from(s, "base64");
  if ((!allowEmpty && (s.length === 0 || b.length === 0)) || b.toString("base64") !== s) {
    throw new ProtocolError("bad_chunk", allowEmpty ? "body is not padded base64" : "part chunk is not non-empty padded base64");
  }
  return new Uint8Array(b.buffer, b.byteOffset, b.length);
}

/** The part frame payloads of stream id for payload, chunk bytes each. */
export function split(id: string, payload: Uint8Array, chunk: number): Uint8Array[] {
  const out: Uint8Array[] = [];
  for (let seq = 0, off = 0; off < payload.length; seq++) {
    const end = Math.min(off + chunk, payload.length);
    out.push(encode({ t: "part", id, seq, last: end === payload.length, chunk: toBase64(payload.subarray(off, end)) }));
    off = end;
  }
  return out;
}

export type Message = { t: string; [k: string]: any };

const isInt = (v: unknown) => typeof v === "number" && Number.isSafeInteger(v);

type Check = "string" | "int" | "bool" | "raw" | "strings" | "env" | "object";

const REQUIRED: Record<string, Record<string, Check>> = {
  hello: { proto: "int", harness: "object", runtime: "string", caps: "object", bundle: "string", pid: "int" },
  welcome: { proto: "int", engine: "string", bundle: "string" },
  invoke: { id: "string", run: "string", site: "string", script: "string", entry: "string", args: "raw", env: "env", boundary: "string" },
  result: { id: "string", outcome: "string", settled: "bool" },
  late: { id: "string", kind: "string", settled: "bool" },
  cancel: { id: "string", reason: "string" },
  log: { id: "string", lines: "strings" },
  warning: { id: "string", code: "string", message: "string" },
  child: { id: "string", pid: "int" },
  platform: { id: "string", inv: "string", method: "string", url: "string", headers: "env" },
  platform_reply: { id: "string", status: "int", headers: "env" },
  run: { id: "string", kind: "string", path: "string", args: "raw" },
  run_done: { id: "string" },
  run_cancel: { id: "string" },
  run_settled: { id: "string" },
  host_call: { id: "string", hook: "string", run: "string", site: "string", payload: "raw" },
  host_reply: { id: "string" },
  run_released: { run: "string", run_data_id: "string" },
  reserve: { id: "string", inv: "string", bytes: "int" },
  reserve_reply: { id: "string" },
  ping: { id: "string" },
  pong: { id: "string" },
  part: { id: "string", seq: "int", last: "bool", chunk: "string" },
  drain: {},
  bye: {},
};

/** REQUIRED's fields of each type as [field, check] pairs, made once. */
const REQUIRED_ENTRIES: Record<string, [string, Check][]> = Object.fromEntries(Object.entries(REQUIRED).map(([t, req]) => [t, Object.entries(req)]));

function checkField(t: string, o: Record<string, unknown>, k: string, c: Check) {
  const v = o[k];
  // A raw value may be JSON null (a step that returned null); any other
  // field that is null counts as absent, as in Go.
  if (v === undefined || (v === null && c !== "raw")) throw new ProtocolError("missing_field", `${t} ${k}`);
  const ok =
    c === "raw" ||
    (c === "string" && typeof v === "string") ||
    (c === "int" && isInt(v)) ||
    (c === "bool" && typeof v === "boolean") ||
    (c === "object" && typeof v === "object" && !Array.isArray(v)) ||
    (c === "strings" && Array.isArray(v) && v.every((x) => typeof x === "string")) ||
    (c === "env" && typeof v === "object" && !Array.isArray(v) && ownValuesAreStrings(v as Record<string, unknown>));
  if (!ok) throw new ProtocolError("bad_field", `field ${JSON.stringify(k)} has the wrong type`);
}

/** Whether every own enumerable value of o is a string, as
 * Object.values(o).every(...) says, without the array. */
function ownValuesAreStrings(o: Record<string, unknown>): boolean {
  for (const k in o) if (Object.hasOwn(o, k) && typeof o[k] !== "string") return false;
  return true;
}

function checkNested(t: string, o: Record<string, unknown>, k: string, fields: Record<string, Check>) {
  const n = o[k] as Record<string, unknown>;
  for (const [f, c] of Object.entries(fields)) checkField(t, n, f, c);
}

/** Decodes one frame payload. Raw values arrive parsed: the harness reads
 * arguments with JSON.parse, as Windmill's wrapper does (WR-9). */
export function decode(payload: Uint8Array): Message {
  let text: string;
  try {
    text = strictDecoder.decode(payload);
  } catch {
    throw new ProtocolError("invalid_utf8", "payload is not valid UTF-8");
  }
  let o: unknown;
  try {
    o = JSON.parse(text);
  } catch {
    throw new ProtocolError("invalid_json", "payload is not JSON");
  }
  if (!o || typeof o !== "object" || Array.isArray(o)) throw new ProtocolError("not_object", "payload is not a JSON object");
  const m = o as Message;
  if (typeof m.t !== "string") throw new ProtocolError("missing_type", "object has no string field t");
  // Own properties only: "constructor" or "__proto__" is not a type.
  const req = Object.hasOwn(REQUIRED, m.t) ? REQUIRED[m.t] : undefined;
  if (!req) throw new ProtocolError("unknown_type", `message type ${JSON.stringify(m.t)}`);
  for (const [k, c] of REQUIRED_ENTRIES[m.t]) checkField(m.t, m, k, c);
  switch (m.t) {
    case "hello":
      checkNested(m.t, m, "harness", { kind: "string", version: "string" });
      checkNested(m.t, m, "caps", { fetch: "bool", native: "bool", fresh: "bool", host: "bool" });
      if (m.caps.process_only != null) checkField(m.t, m.caps, "process_only", "bool");
      // A host's working directory, in host mode (ADR 0004, item 5).
      if (m.workdir != null) checkField(m.t, m, "workdir", "string");
      // The part of a bundle with parts that the harness serves (ADR 0014).
      if (m.part != null) checkField(m.t, m, "part", "string");
      if (m.plugin != null && (typeof m.plugin !== "object" || Array.isArray(m.plugin))) throw new ProtocolError("bad_field", "hello plugin is not an object");
      break;
    case "invoke":
      if (m.around != null && !(Array.isArray(m.around) && m.around.every(isInt))) throw new ProtocolError("bad_field", 'field "around" has the wrong type');
      if (m.budget != null) checkField(m.t, m, "budget", "bool");
      if (m.run_data_id != null) checkField(m.t, m, "run_data_id", "string");
      break;
    case "reserve":
      if (m.bytes <= 0) throw new ProtocolError("bad_field", `reserve bytes ${m.bytes}`);
      break;
    case "reserve_reply":
      if (m.refused != null) checkField(m.t, m, "refused", "string");
      break;
    case "host_call":
      if (typeof m.payload !== "object" || m.payload === null || Array.isArray(m.payload)) throw new ProtocolError("bad_field", "host_call payload is not an object");
      if (m.run_data_id != null) checkField(m.t, m, "run_data_id", "string");
      break;
    case "host_reply":
      if (m.error != null) {
        checkField(m.t, m, "error", "object");
        checkNested(m.t, m, "error", { code: "string", message: "string" });
        if (m.payload != null) throw new ProtocolError("bad_field", "host_reply has both payload and error");
      } else {
        checkField(m.t, m, "payload", "raw");
        if (typeof m.payload !== "object" || m.payload === null || Array.isArray(m.payload)) throw new ProtocolError("bad_field", "host_reply payload is not an object");
      }
      break;
    case "welcome":
      if (m.config != null && m.reject != null) throw new ProtocolError("bad_field", "welcome has both config and reject");
      if (m.config != null) {
        checkField(m.t, m, "config", "object");
        checkNested(m.t, m, "config", { module_state: "string", heartbeat_ms: "int", max_message: "int" });
        if (m.config.facade != null) checkField(m.t, m.config, "facade", "string");
        if (m.config.foreign_windmill_origins != null) checkField(m.t, m.config, "foreign_windmill_origins", "strings");
        if (m.config.process_only_env != null) checkField(m.t, m.config, "process_only_env", "strings");
      } else if (m.reject != null) {
        checkField(m.t, m, "reject", "object");
        checkNested(m.t, m, "reject", { code: "string", message: "string" });
      } else throw new ProtocolError("missing_field", "welcome has neither config nor reject");
      break;
    case "result":
      switch (m.outcome) {
        case "error":
          checkField(m.t, m, "body", "raw");
          // Only "harness" is named: an error the harness generated.
          if (m.origin != null && m.origin !== "harness") throw new ProtocolError("bad_field", `result origin ${JSON.stringify(m.origin)}`);
          break;
        case "ok":
          checkField(m.t, m, "body", "raw");
          break;
        case "escaped":
          checkField(m.t, m, "tail", "string");
          checkField(m.t, m, "exit_code", "int");
          break;
        case "empty":
          break;
        default:
          throw new ProtocolError("bad_field", `result outcome ${JSON.stringify(m.outcome)}`);
      }
      break;
    case "late":
      if (m.kind === "result" || m.kind === "log") checkField(m.t, m, "body", "raw");
      else if (m.kind !== "error") throw new ProtocolError("bad_field", `late kind ${JSON.stringify(m.kind)}`);
      if (m.kind === "log" && m.settled) throw new ProtocolError("bad_field", "a late log cannot settle an invocation");
      break;
    case "warning":
      // left counts what an invocation left behind, and untracked what the
      // native boundary handed it untracked, by kind.
      for (const k of ["left", "untracked"]) {
        if (m[k] == null) continue;
        checkField(m.t, m, k, "object");
        if (!Object.values(m[k]).every(isInt)) throw new ProtocolError("bad_field", `field "${k}" has the wrong type`);
      }
      break;
    case "cancel":
      if (!["timeout", "canceled", "run_ended"].includes(m.reason)) throw new ProtocolError("bad_field", `cancel reason ${JSON.stringify(m.reason)}`);
      break;
    case "child":
      // A process group's id that kill can take negated: never every
      // process (-1) nor the caller's own group (0), nor beyond the
      // kernel's signed 32-bit pid, which would narrow to another target.
      if (m.pid <= 1 || m.pid > 2147483647) throw new ProtocolError("bad_field", `child pid ${m.pid}`);
      // The token of the group's guardian: letters, digits and dashes.
      if (m.token != null && (typeof m.token !== "string" || !/^[A-Za-z0-9-]{1,64}$/.test(m.token))) throw new ProtocolError("bad_field", "child token");
      break;
    case "platform":
    case "platform_reply":
      // A final HTTP status: a Response cannot be built for 1xx.
      if (m.t === "platform_reply" && (m.status < 200 || m.status > 599)) throw new ProtocolError("bad_field", `platform_reply status ${m.status}`);
      if (m.body != null) {
        checkField(m.t, m, "body", "string");
        m.body = fromBase64(m.body, true);
      }
      break;
    case "run":
      if (!["flow", "script"].includes(m.kind)) throw new ProtocolError("bad_field", `run kind ${JSON.stringify(m.kind)}`);
      // The run's own hooks and budgets: selector lists are arrays.
      for (const k of ["write_capable", "halt_before", "halt_after"]) {
        if (m[k] != null && !Array.isArray(m[k])) throw new ProtocolError("bad_field", `run ${k} is not an array`);
      }
      if (m.fatal_error_names != null) checkField(m.t, m, "fatal_error_names", "strings");
      // A deadline is any integer the frame rules allow: one of 0 or less
      // has passed, which ends that run alone (ADR 0004).
      for (const k of ["deadline_ms", "pre_write_deadline_ms"]) if (m[k] != null) checkField(m.t, m, k, "int");
      if (m.clock != null) {
        checkField(m.t, m, "clock", "string");
        if (m.clock !== "real" && m.clock !== "record") throw new ProtocolError("bad_field", `run clock ${JSON.stringify(m.clock)}`);
      }
      if (m.identity != null && (typeof m.identity !== "object" || Array.isArray(m.identity))) throw new ProtocolError("bad_field", "run identity is not an object");
      break;
    case "run_done":
      // A run the engine did not start has an error and no status.
      if (m.error != null) {
        checkField(m.t, m, "error", "object");
        checkNested(m.t, m, "error", { code: "string", message: "string" });
        if (m.status != null) throw new ProtocolError("bad_field", "run_done has both status and error");
      } else {
        checkField(m.t, m, "status", "string");
        if (!RUN_STATUSES.includes(m.status)) throw new ProtocolError("bad_field", `run_done status ${JSON.stringify(m.status)}`);
      }
      if (m.may_have_mutated != null) checkField(m.t, m, "may_have_mutated", "bool");
      if (m.latched != null) checkField(m.t, m, "latched", "string");
      if (m.deviations != null) checkField(m.t, m, "deviations", "strings");
      if (m.warnings != null && !Array.isArray(m.warnings)) throw new ProtocolError("bad_field", "run_done warnings is not an array");
      if (m.cancel_cause != null) checkField(m.t, m, "cancel_cause", "string");
      break;
    case "run_cancel":
      for (const k of ["reason", "canceler"]) if (m[k] != null) checkField(m.t, m, k, "string");
      break;
    case "ping":
    case "pong": {
      // Null counts as absent here too, as everywhere outside raw values.
      const present = ["in_flight", "abandoned", "errors", "lag_ms", "rss"].filter((k) => m[k] !== undefined && m[k] !== null);
      if (present.length > 0) for (const k of ["in_flight", "abandoned", "errors", "lag_ms", "rss"]) checkField(m.t, m, k, "int");
      for (const k of ["runs_held", "held_age_ms"]) {
        if (m[k] === null) m[k] = undefined;
        if (present.length > 0 && m[k] !== undefined) checkField(m.t, m, k, "int");
      }
      break;
    }
    case "part":
      m.chunk = fromBase64(m.chunk);
      if (m.seq < 0) throw new ProtocolError("bad_field", "negative part seq");
      break;
  }
  return own(m);
}

/** The statuses of a run_done frame (conformance.RunStatus in Go). */
const RUN_STATUSES = ["success", "failure", "canceled", "skipped", "latched", "halted"];

/** Raw values: JSON that the codec splices in and never re-encodes. An
 * optional raw field that is null counts as absent, as in Go. */
export const RAW_FIELDS: Record<string, readonly string[]> = {
  invoke: ["args", "run_data"],
  result: ["body"],
  late: ["body"],
  run: ["args", "intercept", "write_capable", "halt_before", "halt_after", "identity", "run_data"],
  run_done: ["result", "warnings", "answer"],
  hello: ["plugin"],
  host_call: ["payload", "run_data"],
  host_reply: ["payload"],
};

/** Whether a result of this outcome has field k: body for ok and error,
 * origin for error, tail and exit_code for escaped. */
function resultField(outcome: unknown, k: string): boolean {
  switch (k) {
    case "body":
      return outcome === "ok" || outcome === "error";
    case "origin":
      return outcome === "error";
    case "tail":
    case "exit_code":
      return outcome === "escaped";
  }
  return true;
}

/** The message with only the fields its type has, as Go's decoder keeps
 * them: unknown fields, and fields of another outcome, are dropped. */
function own(m: Message): Message {
  const out: Message = { t: m.t };
  for (const k of FIELDS[m.t]) {
    if (m[k] === undefined || (m[k] === "" && WRITTEN_WHEN_NOT_EMPTY.has(`${m.t}.${k}`)) || (m[k] === 0 && WRITTEN_WHEN_NOT_ZERO.has(`${m.t}.${k}`))) continue;
    if (m.t === "result" && !resultField(m.outcome, k)) continue;
    if ((m.t === "ping" || m.t === "pong") && k !== "id" && (m.in_flight === undefined || m.in_flight === null)) continue;
    const nested = Object.hasOwn(NESTED, k) ? NESTED[k] : undefined;
    if (nested && m[k] !== null) {
      const o: Record<string, unknown> = {};
      for (const n of nested) if (present(n, m[k][n])) o[n] = m[k][n];
      out[k] = o;
    } else if (m[k] !== null || KEEP_NULL.has(`${m.t}.${k}`)) {
      out[k] = m[k];
    }
  }
  return out;
}

/** Raw fields whose JSON null is a value: the required ones, run_done's
 * result, since a flow may return null, and run_done's answer, since a host
 * plugin may answer null. Any other field that is null, run's intercept
 * included, is absent. */
const KEEP_NULL = new Set(["invoke.args", "result.body", "late.body", "run.args", "run_done.result", "run_done.answer"]);

/** Splits a byte stream into frame payloads. */
export class FrameReader {
  // The bytes read and not yet returned are buf[from, to). The buffer
  // grows by doubling and is compacted before it grows, so each byte is
  // copied a bounded number of times however finely a frame arrives: a
  // copy of the whole partial frame at every read would make a large
  // invoke's delivery quadratic, about 2 GB copied for 24 MiB read 8 KiB at
  // a time (TestBunCancelDuringLargeInvoke).
  private buf = new Uint8Array(0);
  private from = 0;
  private to = 0;
  constructor(private maxFrame = MAX_FRAME) {}

  /** Adds bytes and returns the payloads they complete. */
  push(data: Uint8Array): Uint8Array[] {
    this.append(data);
    const view = new DataView(this.buf.buffer, this.buf.byteOffset, this.buf.byteLength);
    const out: Uint8Array[] = [];
    while (this.to - this.from >= 4) {
      const n = view.getUint32(this.from);
      if (n === 0) throw new ProtocolError("frame_empty", "frame of length 0");
      if (n > this.maxFrame) throw new ProtocolError("frame_too_large", `frame of ${n} bytes exceeds ${this.maxFrame}`);
      if (this.to - this.from - 4 < n) break;
      out.push(this.buf.slice(this.from + 4, this.from + 4 + n));
      this.from += 4 + n;
    }
    if (this.from === this.to) this.from = this.to = 0;
    return out;
  }

  /** Appends data after the unread bytes: compacted to the buffer's start
   * when that makes room, or into a buffer twice as large. */
  private append(data: Uint8Array) {
    if (this.to + data.length > this.buf.length) {
      const live = this.to - this.from;
      if (live + data.length <= this.buf.length) {
        this.buf.copyWithin(0, this.from, this.to);
      } else {
        const grown = new Uint8Array(Math.max(2 * this.buf.length, live + data.length, 4096));
        grown.set(this.buf.subarray(this.from, this.to));
        this.buf = grown;
      }
      this.from = 0;
      this.to = live;
    }
    this.buf.set(data, this.to);
    this.to += data.length;
  }

  /** Reports a stream that ended inside a frame. */
  end() {
    if (this.to > this.from) throw new ProtocolError("truncated", "stream ended inside a frame");
  }
}

/** Reassembles part streams. */
export class Assembler {
  private streams = new Map<string, { chunks: Uint8Array[]; size: number; next: number }>();
  constructor(public maxMessage = DEFAULT_MAX_MESSAGE) {}

  /** Takes one part; returns the reassembled payload when the stream ends. */
  add(p: Message): Uint8Array | undefined {
    let s = this.streams.get(p.id);
    if (p.seq === 0) {
      if (s) throw new ProtocolError("part_sequence", `part stream ${JSON.stringify(p.id)} started twice`);
      s = { chunks: [], size: 0, next: 0 };
      this.streams.set(p.id, s);
    } else if (!s || p.seq !== s.next) {
      throw new ProtocolError("part_sequence", `part stream ${JSON.stringify(p.id)} got seq ${p.seq}, want seq ${s ? s.next : 0}`);
    }
    if (s.size + p.chunk.length > this.maxMessage) {
      this.streams.delete(p.id);
      throw new ProtocolError("message_too_large", `part stream ${JSON.stringify(p.id)} exceeds ${this.maxMessage} bytes`);
    }
    s.chunks.push(p.chunk);
    s.size += p.chunk.length;
    s.next++;
    if (!p.last) return undefined;
    this.streams.delete(p.id);
    return Buffer.concat(s.chunks, s.size);
  }
}

/** Decodes a whole frame's payload, which counts against the message
 * limit like a reassembled one (a host may lower the limit below a frame). */
export function decodeFrame(payload: Uint8Array, maxMessage: number): Message {
  if (payload.length > maxMessage) {
    throw new ProtocolError("message_too_large", `frame of ${payload.length} bytes exceeds the message limit of ${maxMessage}`);
  }
  return decode(payload);
}

/** Decodes a reassembled payload, which must not be another part. */
export function decodeAssembled(payload: Uint8Array): Message {
  const m = decode(payload);
  if (m.t === "part") throw new ProtocolError("part_in_part", "a part stream reassembled to a part frame");
  return m;
}

/** Decodes a sequence of frame payloads, reassembling part streams. */
export function decodeAll(payloads: Uint8Array[], maxMessage = DEFAULT_MAX_MESSAGE): Message[] {
  const asm = new Assembler(maxMessage);
  const out: Message[] = [];
  for (const p of payloads) {
    const m = decodeFrame(p, maxMessage);
    if (m.t !== "part") {
      out.push(m);
      continue;
    }
    const full = asm.add(m);
    if (full) out.push(decodeAssembled(full));
  }
  return out;
}

/** The messages that are about one invocation, by their id (a platform
 * call by the invocation it names in inv), and those about one host-mode
 * run, which keep their order under a key of their own. */
const ABOUT_INVOCATION = new Set(["invoke", "cancel", "result", "late", "log", "warning"]);
const ABOUT_RUN = new Set(["run", "run_done", "run_cancel", "run_settled"]);

type OutStream = { id: string; about?: string; payload: Uint8Array; off: number; seq: number; after: Queued[] };
type Queued = { frame: Uint8Array } | { stream: OutStream };

/** Queues frames for a socket that may accept fewer bytes than offered.
 * Whole frames go before the next part frame, and part streams take turns,
 * so a small frame never waits behind a whole large message. Messages about
 * one invocation keep their order: one queued behind an open part stream
 * about the same invocation waits until that stream's last part, so a late
 * frame or a log never overtakes its own large result, and a result never
 * overtakes a large platform call its invocation made before it. */
export class Sender {
  private small: Uint8Array[] = [];
  private streams: OutStream[] = [];
  private latest = new Map<string, OutStream>();
  /** Messages sendAfter holds, in order, each until no stream about a key
   * with its prefix is open. */
  private barriers: { prefix: string; q: Queued }[] = [];
  private current: Uint8Array | null = null;
  private nextStream = 0;
  private flushed: (() => void)[] = [];
  closed = false;

  constructor(
    private write: (b: Uint8Array) => number,
    public maxMessage = DEFAULT_MAX_MESSAGE,
    private maxFrame = MAX_FRAME,
    private chunk = PART_CHUNK,
  ) {}

  /** Queues a message behind every message about a key that begins with
   * prefix that is still being sent in parts, and behind what waits about
   * those keys: it goes out once all of them have gone out whole. Other
   * messages are not held by it. A host's drain waits so behind the runs
   * it submitted before it ("run:", ADR 0004 host mode item 3). Throws
   * message_too_large without queuing it. */
  sendAfter(m: Outgoing, prefix: string) {
    const payload = encode(m);
    if (payload.length > this.maxMessage) {
      throw new ProtocolError("message_too_large", `${m.t} message of ${payload.length} bytes exceeds ${this.maxMessage}`);
    }
    if (this.closed) return;
    const q: Queued =
      payload.length <= this.maxFrame ? { frame: frame(payload) } : { stream: { id: String(++this.nextStream), about: undefined, payload, off: 0, seq: 0, after: [] } };
    if (this.barriers.length > 0 || this.open(prefix)) this.barriers.push({ prefix, q });
    else this.enqueue(q);
    this.flush();
  }

  /** Whether a stream about a key that begins with prefix has not sent
   * its last part. */
  private open(prefix: string): boolean {
    for (const about of this.latest.keys()) if (about.startsWith(prefix)) return true;
    return false;
  }

  /** Queues a message; throws message_too_large without queuing it. */
  send(m: Outgoing) {
    const payload = encode(m);
    if (payload.length > this.maxMessage) {
      throw new ProtocolError("message_too_large", `${m.t} message of ${payload.length} bytes exceeds ${this.maxMessage}`);
    }
    if (this.closed) return;
    const about =
      m.t === "platform" && typeof m.inv === "string"
        ? m.inv
        : typeof m.id !== "string"
          ? undefined
          : ABOUT_INVOCATION.has(m.t)
            ? m.id
            : ABOUT_RUN.has(m.t)
              ? `run:${m.id}`
              : undefined;
    const q: Queued =
      payload.length <= this.maxFrame
        ? { frame: frame(payload) }
        : { stream: { id: String(++this.nextStream), about, payload, off: 0, seq: 0, after: [] } };
    const held = about === undefined ? undefined : this.latest.get(about);
    if (held) held.after.push(q);
    else this.enqueue(q);
    if ("stream" in q && about !== undefined) this.latest.set(about, q.stream);
    this.flush();
  }

  /** Writes until the socket stops accepting; call again on drain. */
  flush() {
    while (!this.closed) {
      if (!this.current) this.current = this.next();
      if (!this.current) break;
      const n = this.write(this.current);
      if (n < 0) {
        this.closed = true;
        break;
      }
      if (n < this.current.length) {
        this.current = this.current.subarray(n);
        return;
      }
      this.current = null;
    }
    const cbs = this.flushed;
    this.flushed = [];
    for (const cb of cbs) cb();
  }

  /** Writes everything still queued, in the order flush would, with
   * write, which writes all of its bytes before it returns or throws: for
   * a process that ends now and cannot wait for its socket. */
  drainSync(write: (b: Uint8Array) => void) {
    while (!this.closed) {
      if (!this.current) this.current = this.next();
      if (!this.current) break;
      const b = this.current;
      this.current = null;
      write(b);
    }
  }

  /** Writes, with write, which writes all of its bytes before it returns
   * or throws, the rest of the frame being written and every whole frame
   * queued, but no part of a stream not yet begun, in the order flush
   * would: for a frame that must reach the engine before the caller goes
   * on, whatever the event loop does next (a child frame). */
  flushFramesSync(write: (b: Uint8Array) => void) {
    if (this.closed) return;
    if (this.current) {
      const b = this.current;
      this.current = null;
      write(b);
    }
    if (this.small.length > 0) write(this.next()!);
    // What is left, and the callbacks waiting for the queue, as ever.
    this.flush();
  }

  /** Calls cb once everything queued so far is written. */
  whenFlushed(cb: () => void) {
    if (!this.current && this.small.length === 0 && this.streams.length === 0 && this.barriers.length === 0) cb();
    else this.flushed.push(cb);
  }

  private enqueue(q: Queued) {
    if ("frame" in q) this.small.push(q.frame);
    else this.streams.push(q.stream);
  }

  /** Releases what waited behind a finished stream: whole frames up to the
   * next stream, which starts and keeps the rest behind it. */
  private finish(s: OutStream) {
    if (s.about !== undefined && this.latest.get(s.about) === s) this.latest.delete(s.about);
    for (let i = 0; i < s.after.length; i++) {
      const q = s.after[i];
      this.enqueue(q);
      if ("stream" in q) {
        q.stream.after.push(...s.after.slice(i + 1));
        break;
      }
    }
    // The barriers, in order, whose streams have all gone out.
    while (this.barriers.length > 0 && !this.open(this.barriers[0].prefix)) this.enqueue(this.barriers.shift()!.q);
  }

  private next(): Uint8Array | null {
    if (this.small.length === 1) return this.small.shift()!;
    if (this.small.length > 1) {
      const all = Buffer.concat(this.small);
      this.small = [];
      return all;
    }
    const s = this.streams.shift();
    if (!s) return null;
    const end = Math.min(s.off + this.chunk, s.payload.length);
    const f = frame(encode({ t: "part", id: s.id, seq: s.seq, last: end === s.payload.length, chunk: toBase64(s.payload.subarray(s.off, end)) }));
    s.off = end;
    s.seq++;
    if (s.off < s.payload.length) this.streams.push(s);
    else this.finish(s);
    return f;
  }
}
