// Developer checks of registerHostModules (runtime/runtime.ts), which
// registers a bundle's copies of its host-provided modules in a harness
// that the engine spawned. The gates are the D12 build cases
// (conformance/build/d12.json), whose runner registers copies the same way.

import { afterAll, expect, test } from "bun:test";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { COPY_EXPORTS, HOST_MODULES, registerHostModules } from "../runtime/runtime.ts";

const dir = mkdtempSync(join(tmpdir(), "wl-hostmodules-"));
afterAll(() => rmSync(dir, { recursive: true, force: true }));
function file(name: string, source: string) {
  const path = join(dir, name);
  mkdirSync(join(path, ".."), { recursive: true });
  writeFileSync(path, source);
}

test("a copy's namespace is registered, or the view that it exports under COPY_EXPORTS as its one export, whose reads follow the module", async () => {
  // A copy that is the module itself, as the Bun build makes one.
  file("scripts/bun/provided/f/a/plain.mjs", `export const tag = "plain";\n`);
  // A copy that loads its module from a group's module, as esbuild's
  // groups are built: the module reassigns a binding after it loads.
  file(
    "scripts/bun/provided/groups/0.mjs",
    `let mode = "unset";\nconst exportsOf = {};\nObject.defineProperty(exportsOf, "mode", { get: () => mode, enumerable: true });\n` +
      `Object.defineProperty(exportsOf, "configure", { get: () => (m) => { mode = m; }, enumerable: true });\n` +
      `export const m0 = async () => exportsOf;\n`,
  );
  file(
    "scripts/bun/provided/outside/1/lib/g.ts.mjs",
    `import { m0 as load } from "../../../groups/0.mjs";\nconst found = await load();\nexport { found as ${JSON.stringify(COPY_EXPORTS)} };\n`,
  );
  // A copy whose module exports that name beside others, as a copy built
  // alone can: it is registered by its namespace.
  file(
    "scripts/bun/provided/outside/1/lib/named.ts.mjs",
    `const v = { tag: "named" };\nexport { v as ${JSON.stringify(COPY_EXPORTS)} };\nexport const other = 1;\n`,
  );
  const registry = new Map<string, Record<string, unknown>>();
  (globalThis as Record<symbol, unknown>)[HOST_MODULES] = registry;
  try {
    await registerHostModules(dir, {
      host_modules: [
        { key: "f/a/plain.ts", id: "f/a/plain" },
        { key: "../lib/g.ts", id: "outside/1/lib/g.ts" },
        { key: "../lib/named.ts", id: "outside/1/lib/named.ts" },
      ],
    });
    const named = registry.get("../lib/named.ts")!;
    expect(named.other).toBe(1);
    expect((named[COPY_EXPORTS] as { tag: string }).tag).toBe("named");
    expect(registry.get("f/a/plain.ts")?.tag).toBe("plain");
    const g = registry.get("../lib/g.ts")!;
    expect(COPY_EXPORTS in g).toBe(false);
    expect(g.mode).toBe("unset");
    (g.configure as (m: string) => void)("set");
    expect(g.mode).toBe("set");
  } finally {
    delete (globalThis as Record<symbol, unknown>)[HOST_MODULES];
  }
});
