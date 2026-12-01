// A codebase step built as an ES module, with a top-level await. After the
// await, its module reads the environment and points its own client at
// what it reads (setClient with no arguments).
import { createHash } from "node:crypto";
import * as wmill from "windmill-client";

const hash = (v: string | undefined) => (v === undefined ? null : createHash("sha256").update(v).digest("hex"));

await new Promise((r) => setTimeout(r, 20));

const afterAwait = {
  internal: process.env.BASE_INTERNAL_URL ?? null,
  workspace: process.env.WM_WORKSPACE ?? null,
  token: hash(process.env.WM_TOKEN),
};
wmill.setClient();
const client = { base: wmill.OpenAPI.BASE, token: hash(wmill.OpenAPI.TOKEN) };

export async function main() {
  let variable: unknown;
  try {
    variable = { ok: await wmill.getVariable("f/app/setting") };
  } catch (e) {
    variable = { error: String((e as Error)?.message ?? e) };
  }
  return { afterAwait, client, variable };
}
