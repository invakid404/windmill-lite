// A codebase step whose module, as it loads, starts an interval that waits
// for the file gate-<pid> in WL_TEST_DIR, an ordinary entry of the harness
// environment. The test writes that file only once the step's run has
// returned, so the interval's callback runs after the loading invocation
// has settled. The callback then points the step's own client at what the
// environment shows it there (setClient with no arguments), and writes what
// it saw to timer-<pid>.json. The step returns its process's id, its job id
// and its invocation's WM_TOKEN, as its SHA-256.
import { createHash } from "node:crypto";
import { existsSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import * as wmill from "windmill-client";

const hash = (v: string | undefined) => (v === undefined ? null : createHash("sha256").update(v).digest("hex"));

const dir = process.env.WL_TEST_DIR ?? ".";
const gate = join(dir, `gate-${process.pid}`);
const poll = setInterval(() => {
  if (!existsSync(gate)) return;
  clearInterval(poll);
  wmill.setClient();
  const seen = {
    internal: process.env.BASE_INTERNAL_URL ?? null,
    workspace: process.env.WM_WORKSPACE ?? null,
    job: process.env.WM_JOB_ID ?? null,
    token: hash(process.env.WM_TOKEN),
    client: { base: wmill.OpenAPI.BASE, token: hash(wmill.OpenAPI.TOKEN) },
  };
  writeFileSync(join(dir, `timer-${process.pid}.json`), JSON.stringify(seen));
}, 20);

export async function main() {
  return { pid: process.pid, job: process.env.WM_JOB_ID ?? null, token: hash(process.env.WM_TOKEN) };
}
