// Runs processonly.cases.ts, the developer checks of the process-only
// variables of the environment view and of the Worker wrappers
// (runtime/context.ts, hideProcessOnly and installWorkers), with bun test
// in a process of its own. Those checks wrap the Worker constructors, which
// loads node:worker_threads, and on Bun 1.4.3 that gives MessagePort an
// emitter's prototype below EventTarget's for the rest of the process. Run
// here, they would leave a native realm made later in this process
// (native.test.ts) a MessagePort without its EventTarget parent, in
// whichever order bun test takes the files. The default pattern of bun
// test does not match the cases file, so only this test runs it.

import { expect, test } from "bun:test";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

// The cases of processonly.cases.ts, in its order: each must pass, and
// none may be skipped or missing.
const cases = [
  "without process-only names, an invocation reads the process's variables, and the Worker constructors are Bun's own",
  "a process-only name is absent on every path inside an invocation that has no value of its own, and reads as its own value where it has one",
  "an invocation's write and delete of a process-only name stay with it",
  "outside every invocation, a write and a delete reach the process's value, which invocations still do not see",
  "a worker that an invocation starts without env gets the invocation's view, one given env keeps it, and the wrappers are transparent",
];

const entities: Record<string, string> = { amp: "&", apos: "'", quot: '"', lt: "<", gt: ">" };

/** Each test case of a JUnit report that bun test wrote, with its outcome. */
function outcomes(xml: string): { name: string; outcome: string }[] {
  return xml
    .split("<testcase ")
    .slice(1)
    .map((c) => ({
      name: (/^name="([^"]*)"/.exec(c)?.[1] ?? "").replace(/&(amp|apos|quot|lt|gt);/g, (_, e: string) => entities[e]),
      outcome: c.includes("<failure") ? "fail" : c.includes("<skipped") ? "skip" : "pass",
    }));
}

test(
  "the process-only checks pass in a process of their own, and leave this process's MessagePort an EventTarget's",
  async () => {
    const dir = mkdtempSync(join(tmpdir(), "wl-processonly-"));
    try {
      const report = join(dir, "report.xml");
      const child = Bun.spawn([process.execPath, "test", "--reporter=junit", `--reporter-outfile=${report}`, join(import.meta.dir, "processonly.cases.ts")], {
        cwd: join(import.meta.dir, ".."),
        stdout: "pipe",
        stderr: "pipe",
      });
      const [out, err, code] = await Promise.all([new Response(child.stdout).text(), new Response(child.stderr).text(), child.exited]);
      if (code !== 0) console.error(out + err);
      expect({ code, cases: outcomes(readFileSync(report, "utf8")) }).toEqual({ code: 0, cases: cases.map((name) => ({ name, outcome: "pass" })) });
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
    expect(Object.getPrototypeOf(MessagePort.prototype) === EventTarget.prototype).toBe(true);
  },
  30_000,
);
