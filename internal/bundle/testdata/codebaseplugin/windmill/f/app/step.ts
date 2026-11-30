// A codebase step that reads its run's value from the host-provided module.
import { byRun } from "@lib/scope";

export async function main(tag: string) {
  await new Promise((r) => setTimeout(r, 10));
  return { tag, seen: byRun.get(process.env.WM_FLOW_JOB_ID ?? "") ?? null };
}
