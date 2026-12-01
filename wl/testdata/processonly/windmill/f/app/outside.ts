// A codebase step that the host plugin's around wrapper runs by calling
// next() from the process scope that the plugin captured at load. It
// reports what it sees (lib/report.ts).
import { report } from "@lib/report";

export async function main() {
  return await report();
}
