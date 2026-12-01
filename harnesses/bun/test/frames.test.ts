// Developer check: the harness's codec against the golden frames that the
// Go run writes (conformance/protocol/frames.json). Go is the comparator
// that gates a merge (ADR 0003); this keeps the two codecs in step.

import { describe, expect, test } from "bun:test";
import {
  Assembler,
  DEFAULT_MAX_MESSAGE,
  decode,
  decodeAll,
  encodeText,
  FrameReader,
  frame,
  MAX_FRAME,
  type Message,
  type Outgoing,
  ProtocolError,
  Raw,
  RAW_FIELDS,
  split,
} from "../runtime/frame.ts";

type Case = {
  case: string;
  sides?: string[];
  message?: Message;
  message_text?: string;
  split?: { stream: string; chunk_bytes: number };
  payload?: string;
  frames?: string[];
  messages?: Message[];
  bytes_hex?: string;
  max_frame?: number;
  max_message?: number;
  error?: string;
};

const file = await Bun.file(new URL("../../../conformance/protocol/frames.json", import.meta.url)).json();
const cases: Case[] = file.cases.filter((c: Case) => !c.sides || c.sides.includes("bun"));
const enc = new TextEncoder();
const dec = new TextDecoder();

/** Turns a decoded message back into one to encode: raw values become
 * their JSON.stringify text, part chunks their base64. */
function outgoing(m: Message): Outgoing {
  const o: Outgoing = { ...m };
  const raw = RAW_FIELDS[m.t] ?? [];
  for (const k of raw) if (k in m) o[k] = new Raw(JSON.stringify(m[k]));
  if (m.t === "part" && m.chunk instanceof Uint8Array) o.chunk = Buffer.from(m.chunk).toString("base64");
  return o;
}

function stream(c: Case): Uint8Array {
  if (c.bytes_hex !== undefined) return Uint8Array.from(Buffer.from(c.bytes_hex, "hex"));
  return Buffer.concat((c.frames ?? []).map((f) => frame(enc.encode(f))));
}

function readAll(bytes: Uint8Array, maxFrame = MAX_FRAME, maxMessage = DEFAULT_MAX_MESSAGE): Message[] {
  const r = new FrameReader(maxFrame);
  const payloads = r.push(bytes);
  r.end();
  return decodeAll(payloads, maxMessage);
}

describe("conformance/protocol/frames.json", () => {
  test("has cases", () => {
    expect(cases.length).toBeGreaterThan(40);
  });

  for (const c of cases) {
    test(c.case, () => {
      if (c.error) {
        let err: unknown;
        try {
          readAll(stream(c), c.max_frame, c.max_message);
        } catch (e) {
          err = e;
        }
        expect(err).toBeInstanceOf(ProtocolError);
        expect((err as ProtocolError).code).toBe(c.error);
        return;
      }
      if (c.messages) {
        const got = readAll(stream(c));
        expect(got.map((m) => encodeText(outgoing(m)))).toEqual(c.messages.map((m) => encodeText(outgoing(m))));
        return;
      }
      // Encode: the message, decoded from its text or taken as JSON, encodes
      // to the golden payload, and so does the payload decoded again.
      const m = c.message_text !== undefined ? decode(enc.encode(c.message_text)) : c.message!;
      expect(encodeText(outgoing(m))).toBe(c.payload!);
      expect(encodeText(outgoing(decode(enc.encode(c.payload!))))).toBe(c.payload!);
      if (c.split) {
        const parts = split(c.split.stream, enc.encode(c.payload!), c.split.chunk_bytes).map((p) => dec.decode(p));
        expect(parts).toEqual(c.frames!);
        const back = readAll(stream({ case: c.case, frames: parts }));
        expect(back.length).toBe(1);
        expect(encodeText(outgoing(back[0]))).toBe(c.payload!);
      }
    });
  }
});

// A welcome whose foreign_windmill_origins is an empty list, or null,
// decodes to the welcome without it, as in Go, so the runtime reads no list
// of none (the two shared cases).
test("an empty or null foreign_windmill_origins decodes to the ordinary welcome", () => {
  const two = cases.filter((c) => c.case === "welcome-config-foreign-windmill-empty" || c.case === "welcome-config-foreign-windmill-null");
  expect(two.length).toBe(2);
  for (const c of two) {
    const text = c.message_text ?? JSON.stringify(c.message);
    const got = decode(enc.encode(text));
    expect(Object.hasOwn(got.config, "foreign_windmill_origins")).toBe(false);
    expect(got).toEqual(decode(enc.encode(c.payload!)));
  }
});

// A welcome whose process_only_env is an empty list, or null, decodes to the
// welcome without it, as in Go, so the runtime hides nothing; one that is not
// a list of strings is refused. The canonical form of each is the shared
// case's welcome without the list.
test("an empty or null process_only_env decodes to the welcome without it, and a wrong one is refused", () => {
  const named = cases.find((c) => c.case === "welcome-config-process-only-env")!;
  const withList = (list: string) => named.payload!.replace(/"process_only_env":\[[^\]]*\]/, `"process_only_env":${list}`);
  const without = decode(enc.encode(named.payload!.replace(/,"process_only_env":\[[^\]]*\]/, "")));
  expect(Object.hasOwn(without.config, "process_only_env")).toBe(false);
  for (const list of ["[]", "null"]) {
    const got = decode(enc.encode(withList(list)));
    expect(Object.hasOwn(got.config, "process_only_env")).toBe(false);
    expect(got).toEqual(without);
    expect(encodeText(outgoing(got))).toBe(encodeText(outgoing(without)));
  }
  for (const list of ['"WM_TOKEN"', '["WM_TOKEN",1]', "{}"]) {
    expect(() => decode(enc.encode(withList(list)))).toThrow(ProtocolError);
  }
});

// A hello whose process_only capability is false or null decodes to the
// hello without it, as in Go, and encodes without the field; one that is
// not a boolean is refused.
test("a false or null process_only capability decodes to the hello without it, and a wrong one is refused", () => {
  const named = cases.find((c) => c.case === "hello-process-only")!;
  const on = ',"process_only":true}';
  expect(named.payload!.includes(on)).toBe(true);
  const without = named.payload!.replace(on, "}");
  const want = decode(enc.encode(without));
  expect(Object.hasOwn(want.caps, "process_only")).toBe(false);
  for (const off of ["false", "null"]) {
    const got = decode(enc.encode(named.payload!.replace(on, `,"process_only":${off}}`)));
    expect(Object.hasOwn(got.caps, "process_only")).toBe(false);
    expect(got).toEqual(want);
    expect(encodeText(outgoing(got))).toBe(without);
  }
  for (const bad of ['"true"', "1", "{}"]) {
    expect(() => decode(enc.encode(named.payload!.replace(on, `,"process_only":${bad}}`)))).toThrow(ProtocolError);
  }
});

// Outside foreign_windmill_origins, a null field of a protocol object keeps
// the codec's rules: a null facade is kept when decoded, and the encoder
// refuses it.
test("a null facade keeps the codec's rules for null fields", () => {
  const m = decode(enc.encode('{"t":"welcome","proto":1,"engine":"e","bundle":"b","config":{"module_state":"warm","heartbeat_ms":1,"max_message":1024,"facade":null}}'));
  expect(Object.hasOwn(m.config, "facade")).toBe(true);
  expect(m.config.facade).toBeNull();
  expect(() => encodeText(outgoing(m))).toThrow(ProtocolError);
});

/** readAll, with the stream pushed size bytes at a time. */
function readPieces(bytes: Uint8Array, size: number, maxFrame = MAX_FRAME, maxMessage = DEFAULT_MAX_MESSAGE): Message[] {
  const r = new FrameReader(maxFrame);
  const payloads: Uint8Array[] = [];
  for (let i = 0; i < bytes.length; i += size) payloads.push(...r.push(bytes.subarray(i, i + size)));
  r.end();
  return decodeAll(payloads, maxMessage);
}

// The reader keeps what a push leaves of a frame and the next completes,
// so a stream read in pieces gives the messages, or the error, it gives
// read whole, however it is cut.
describe("conformance/protocol/frames.json read in pieces", () => {
  for (const c of cases.filter((c) => c.error || c.messages)) {
    for (const size of [1, 3, 4096]) {
      test(`${c.case}, ${size} bytes at a time`, () => {
        const bytes = stream(c);
        if (c.error) {
          expect(() => readPieces(bytes, size, c.max_frame, c.max_message)).toThrow(ProtocolError);
          try {
            readPieces(bytes, size, c.max_frame, c.max_message);
          } catch (e) {
            expect((e as ProtocolError).code).toBe(c.error);
          }
          return;
        }
        expect(readPieces(bytes, size).map((m) => encodeText(outgoing(m)))).toEqual(c.messages!.map((m) => encodeText(outgoing(m))));
      });
    }
  }
});

test("frames a reader keeps across pushes come out whole and apart, and a stream that ends inside one is truncated", () => {
  const payloads = [new Uint8Array(70_000).fill(1), new Uint8Array(3).fill(2), new Uint8Array(9000).fill(3)];
  const bytes = Buffer.concat(payloads.map((p) => frame(p)));
  const r = new FrameReader(MAX_FRAME);
  const got: Uint8Array[] = [];
  for (let i = 0; i < bytes.length; i += 8192) got.push(...r.push(bytes.subarray(i, i + 8192)));
  r.end();
  expect(got.map((p) => [p.length, p[0], p[p.length - 1]])).toEqual(payloads.map((p) => [p.length, p[0], p[p.length - 1]]));
  // A payload is a copy: what the reader reads next does not change it.
  r.push(frame(new Uint8Array(70_000).fill(9)).subarray(0, 100));
  expect(got[0].every((b) => b === 1)).toBe(true);
  expect(() => r.end()).toThrow(ProtocolError);
});

test("an assembler refuses a stream past its limit before buffering it", () => {
  const a = new Assembler(4);
  expect(() => a.add({ t: "part", id: "1", seq: 0, last: false, chunk: new Uint8Array(5) })).toThrow(ProtocolError);
});
