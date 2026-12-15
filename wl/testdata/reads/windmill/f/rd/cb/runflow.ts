// Runs the flow f/rd/one through the stock client, which windmill-lite
// dispatches locally, and returns what it returned. This directory is a
// codebase, so the build inlines the client from its node_modules, which
// the tests copy in.
import * as wmill from "windmill-client";

export async function main() {
  return await wmill.runFlow("f/rd/one", {});
}
