// Runs the root script f/rd/quiet through the stock client, which
// windmill-lite dispatches locally, with the $res:f/app/db argument, which
// the dispatched job resolves itself, and prev, the hosts so far. It
// returns what the dispatched job returned. This directory is a codebase,
// so the build inlines the client from its node_modules, which the tests
// copy in.
import * as wmill from "windmill-client";

export async function main(prev: string[]) {
  return await wmill.runScriptByPath("f/rd/quiet", { db: "$res:f/app/db", prev });
}
