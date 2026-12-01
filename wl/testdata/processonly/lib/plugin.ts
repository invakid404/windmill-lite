// The bundle's host plugin, a file of the codebase entry ../lib. It reads
// the process's environment when it loads, outside every invocation, and
// prints its WM_TOKEN there, which the engine masks as a secret; its
// resource hook answers f/app/remote through the host-provided module's
// client; its around wrapper for f/app/outside calls next() from the
// process scope that it captured at load.
import { createHash } from "node:crypto";
import { resource } from "@lib/platform";

const hash = (v: string | undefined) => (v === undefined ? null : createHash("sha256").update(v).digest("hex"));

// What the plugin read as it loaded; the token as its SHA-256.
const atLoad = {
  base: process.env.BASE_INTERNAL_URL ?? null,
  workspace: process.env.WM_WORKSPACE ?? null,
  token: hash(process.env.WM_TOKEN),
};

console.error("the plugin loaded with " + (process.env.WM_TOKEN ?? "no token"));

const outside = (globalThis as any)[Symbol.for("windmill-lite.processScope")].capture();

export default {
  around: [
    {
      selector: { flow: "f/app/outside", module: "a" },
      fn: (_c: unknown, next: () => Promise<unknown>) => outside(() => next()),
    },
  ],
  resource: async (path: string) => (path === "f/app/remote" ? { type: "object", value: await resource(path) } : undefined),
  onRunEnd: () => [{ code: "plugin_at_load", message: JSON.stringify(atLoad) }],
};
