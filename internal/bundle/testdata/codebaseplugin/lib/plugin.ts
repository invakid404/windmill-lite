// A host plugin outside the sync folder, in the codebases entry ../lib. It
// imports the shared module and the host-provided module through the
// tsconfig.json path alias @lib, and reads the entry's define and, from
// the working directory, the entry's asset.
import { readFileSync } from "node:fs";
import { label } from "@lib/format";
import { byRun } from "@lib/scope";
import { flow } from "../windmill/f/app/names.ts";

declare const PLUGIN_MARK: string;

// Read when the plugin loads.
const asset = readFileSync("plugin/mark.txt", "utf8").trim();

export const plugin = {
  around: [
    {
      selector: { flow, module: "a" },
      fn: async (c: { run: string; args: Record<string, unknown> }, next: () => Promise<unknown>) => {
        byRun.set(c.run, label("outside", String(c.args.tag), PLUGIN_MARK, asset));
        await next();
      },
    },
  ],
};

export default plugin;

// The plugin's own module: a process loads it from the bundle's plugins/,
// not from the working directory.
export const url = import.meta.url;
