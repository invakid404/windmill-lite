// A codebase step that imports its client inside its entrypoint. The build
// inlines the client, so the client's module initialises there, in the
// step's invocation.
import { createHash } from "node:crypto";

const hash = (v: string | undefined) => (v === undefined ? null : createHash("sha256").update(v).digest("hex"));

export async function main() {
  const wmill = await import("windmill-client");
  const client = { base: wmill.OpenAPI.BASE, token: hash(wmill.OpenAPI.TOKEN) };
  let variable: unknown;
  try {
    variable = { ok: await wmill.getVariable("f/app/setting") };
  } catch (e) {
    variable = { error: String((e as Error)?.message ?? e) };
  }
  return { client, variable };
}
