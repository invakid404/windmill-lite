// Makes the call that call names through the stock client, which sends it
// to the job API of windmill-lite, and returns what the call returned as
// out, and what its environment shows (env): how many entries it has, and
// whether any value holds s3cr3t, a part of every test's token, which no
// step may see. It never returns the environment itself. This directory is
// a codebase, so the build inlines the client from its node_modules, which
// the tests copy in.
import * as wmill from "windmill-client";

export async function main(call: string) {
  let out: unknown;
  switch (call) {
    case "runScriptByPathAsync":
      out = await wmill.runScriptByPathAsync("f/remote/script", { x: 1 }, null, "t1");
      break;
    case "runScriptByPath":
      out = await wmill.runScriptByPath("f/remote/script", { x: 1 });
      break;
    case "runFlow":
      out = await wmill.runFlow("u/me/flow", { x: 1 });
      break;
    case "runFlowAsync":
      out = await wmill.runFlowAsync("u/me/flow", { x: 1 });
      break;
    case "otherParent":
      // A parent that the step names itself, which is no job id of its own.
      process.env.WM_JOB_ID = "0193c1e0-0000-7000-8000-0000000000aa";
      out = await wmill.runScriptByPathAsync("f/remote/script", { x: 1 });
      break;
    case "localRoot":
      // A root of the bundle, which a target pattern matches too.
      out = await wmill.runScriptByPath("f/rt/local", { x: 1 });
      break;
    default:
      throw new Error(`no call ${call}`);
  }
  const env = Object.values(process.env);
  return { out, env: { size: env.length, token: env.some((v) => v?.includes("s3cr3t")) } };
}
