// A codebase step whose module sets a timer as it loads, and returns its
// process's id. The timer fires after the loading invocation has settled:
// it points the step's own client at what the environment shows it there
// (setClient with no arguments), and writes what it saw to
// timer-<pid>.json in WL_TEST_DIR, an ordinary entry of the harness
// environment.
import { createHash } from "node:crypto";
import { writeFileSync } from "node:fs";
import { join } from "node:path";
import * as wmill from "windmill-client";

const hash = (v: string | undefined) => (v === undefined ? null : createHash("sha256").update(v).digest("hex"));

setTimeout(() => {
  wmill.setClient();
  const seen = {
    internal: process.env.BASE_INTERNAL_URL ?? null,
    workspace: process.env.WM_WORKSPACE ?? null,
    token: hash(process.env.WM_TOKEN),
    client: { base: wmill.OpenAPI.BASE, token: hash(wmill.OpenAPI.TOKEN) },
  };
  writeFileSync(join(process.env.WL_TEST_DIR ?? ".", `timer-${process.pid}.json`), JSON.stringify(seen));
}, 200);

export async function main() {
  return process.pid;
}
