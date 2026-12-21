// Posts what it received to the effect sink, so that a start is visible, and returns it.
export async function main(x: any) {
  const res = await fetch(process.env.WL_EFFECT_SINK!, {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ root: process.env.WM_ROOT_JOB_ID, job: process.env.WM_JOB_ID, step: "echo", x }),
  });
  if (!res.ok) throw new Error(`sink: ${res.status}`);
  return { got: x };
}
