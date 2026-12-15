//native
// Dispatches target through the job API of windmill-lite with the native
// realm's fetch, as the stock client does, with the step's own job ids as
// the links, a tag and a schedule, and its body as written here. When the
// answer is 2xx, it reads the job through each job route. It returns what
// each call answered, and what its environment shows (env): how many
// entries it has, and whether any value holds s3cr3t, a part of every
// test's token, which no step may see.
export async function main(target: string) {
  const e = process.env;
  const base = `${e.BASE_URL}/api/w/${e.WM_WORKSPACE}`;
  const auth = { Authorization: `Bearer ${e.WM_TOKEN}` };
  const r = await fetch(`${base}/jobs/run/p/${target}?parent_job=${e.WM_JOB_ID}&root_job=${e.WM_ROOT_FLOW_JOB_ID}&tag=t2&scheduled_in_secs=3`, {
    method: "POST",
    headers: { ...auth, "Content-Type": "application/json" },
    body: '{ "x": 1 }',
  });
  const id = await r.text();
  const reads: Record<string, unknown> = {};
  if (r.ok) {
    for (const route of [
      "jobs_u/completed/get_result_maybe/ID?get_started=true",
      "jobs_u/completed/get_result/ID",
      "jobs_u/get/ID",
      "jobs_u/get_args/ID",
      "jobs_u/get_root_job_id/ID",
    ]) {
      const g = await fetch(`${base}/${route.replace("ID", id)}`, { headers: auth });
      reads[route] = { status: g.status, type: g.headers.get("content-type"), body: await g.text() };
    }
  }
  return {
    out: { status: r.status, type: r.headers.get("content-type"), body: id, reads },
    env: { size: Object.keys(e).length, token: Object.values(e).some((v) => v?.includes("s3cr3t")) },
  };
}
