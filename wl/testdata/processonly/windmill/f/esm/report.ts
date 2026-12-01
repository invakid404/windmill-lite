// A codebase step built as an ES module: it reports what it sees
// (lib/report.ts), import.meta.env included.
import { report } from "@lib/report";

export async function main() {
  return await report();
}
