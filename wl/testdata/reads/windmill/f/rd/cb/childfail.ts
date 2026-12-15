// Runs the root script f/rd/quiet with fail, or with flow the flow
// f/rd/fails, through the stock client, which windmill-lite dispatches
// locally: the dispatched run resolves its $res:f/app/db argument itself
// and fails with an error that names the password. This step never reads
// f/app/db. It returns what waitJob threw, the job's result as the job API
// answers it, and a script job's record, which a flow job has no more once
// its run has ended. This directory is a codebase, so the build inlines the
// client from its node_modules, which the tests copy in.
import * as wmill from "windmill-client";

export async function main(flow = false) {
  const id = flow
    ? await wmill.runFlowAsync("f/rd/fails", {})
    : await wmill.runScriptByPathAsync("f/rd/quiet", { db: "$res:f/app/db", fail: true });
  let waited = "";
  try {
    await wmill.waitJob(id);
  } catch (e) {
    waited = String((e as Error).message);
  }
  const env = process.env;
  const base = `${env.BASE_URL}/api/w/${env.WM_WORKSPACE}`;
  const auth = { Authorization: `Bearer ${env.WM_TOKEN}` };
  const job = flow ? "" : await (await fetch(`${base}/jobs_u/get/${id}`, { headers: auth })).text();
  const result = await (await fetch(`${base}/jobs_u/completed/get_result/${id}`, { headers: auth })).text();
  return { waited, job, result };
}
