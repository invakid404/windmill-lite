// Developer checks of registerHostModules (runtime/runtime.ts), which
// registers a bundle's copies of its host-provided modules in a harness
// that the engine spawned. The gates are the D12 build cases
// (conformance/build/d12.json), whose runner registers copies the same way.

import { afterAll, expect, test } from "bun:test";
import { existsSync, mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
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

test("of a bundle with parts, the process registers its part's modules alone, and refuses a missing, unknown or superfluous part", async () => {
  file("scripts/bun/provided/f/p/a.mjs", `globalThis.wlPartA = (globalThis.wlPartA ?? 0) + 1;\nexport const tag = "a";\n`);
  file("scripts/bun/provided/f/p/b.mjs", `globalThis.wlPartB = (globalThis.wlPartB ?? 0) + 1;\nexport const tag = "b";\n`);
  const manifest = {
    host_modules: [
      { key: "f/p/a.ts", id: "f/p/a" },
      { key: "f/p/b.ts", id: "f/p/b" },
    ],
    parts: { ingest: { host_modules: ["f/p/b.ts"] }, notify: { host_modules: [] } },
  };
  const g = globalThis as Record<symbol | string, unknown>;
  const registry = new Map<string, Record<string, unknown>>();
  g[HOST_MODULES] = registry;
  try {
    await registerHostModules(dir, manifest, "ingest");
    expect([...registry.keys()]).toEqual(["f/p/b.ts"]);
    expect(g.wlPartB).toBe(1);
    // The other part's module never loads in this process.
    expect(g.wlPartA).toBeUndefined();
    registry.clear();
    await registerHostModules(dir, manifest, "notify");
    expect(registry.size).toBe(0);
    // A bundle with parts and no host-provided modules at all.
    await registerHostModules(dir, { host_modules: null, parts: { notify: { host_modules: [] } } }, "notify");
    expect(registry.size).toBe(0);
    await expect(registerHostModules(dir, manifest)).rejects.toThrow("the bundle has the parts ingest, notify, and --part names none");
    await expect(registerHostModules(dir, manifest, "other")).rejects.toThrow('the bundle has no part "other"; its parts are ingest, notify');
    await expect(registerHostModules(dir, { host_modules: manifest.host_modules }, "ingest")).rejects.toThrow('the part "ingest" is selected, and the bundle has no parts');
    expect(g.wlPartA).toBeUndefined();
  } finally {
    delete g[HOST_MODULES];
    delete g.wlPartA;
    delete g.wlPartB;
  }
});

test("the harness refuses a plugin part that is not the selected part's, before it imports anything", () => {
  const bundle = join(dir, "plugin-part-bundle");
  mkdirSync(bundle, { recursive: true });
  writeFileSync(
    join(bundle, "manifest.json"),
    JSON.stringify({
      host_modules: [],
      files: {},
      parts: { a: { host_modules: [], plugin_part: "x", deviations: [] }, b: { host_modules: [], deviations: [] } },
    }),
  );
  const marker = join(dir, "plugin-part-marker");
  const plugin = join(dir, "plugin-part-plugin.ts");
  writeFileSync(plugin, `require("node:fs").writeFileSync(${JSON.stringify(marker)}, "loaded");\nexport default { parts: { x: () => ({}), y: () => ({}) } };\n`);
  for (const [args, says] of [
    [["--part", "a", "--plugin-part", "y"], "--plugin-part y is not the plugin part of the selected part a, which is x"],
    [["--part", "b", "--plugin-part", "x"], "--plugin-part x is not the plugin part of the selected part b, which is none"],
    [["--plugin-part", "x"], "--plugin-part x is not the plugin part of the selected part, which is none"],
  ] as const) {
    const p = Bun.spawnSync([process.execPath, join(import.meta.dir, "..", "runtime", "main.ts"), "--bundle", bundle, "--plugin", plugin, ...args], { stderr: "pipe" });
    expect(p.exitCode).toBe(4);
    expect(p.stderr.toString()).toContain(says);
  }
  expect(existsSync(marker)).toBe(false);
});

test("the harness refuses the bundle's own plugin without a plugin part, under any path, before it imports it", () => {
  const bundle = join(dir, "own-plugin-bundle");
  const marker = join(dir, "own-plugin-marker");
  const source = `require("node:fs").writeFileSync(${JSON.stringify(marker)}, "loaded");\nexport default { parts: { x: () => ({}) } };\n`;
  mkdirSync(join(bundle, "plugins", "f", "app"), { recursive: true });
  const own = join(bundle, "plugins", "f", "app", "plugin.mjs");
  writeFileSync(own, source);
  writeFileSync(
    join(bundle, "manifest.json"),
    JSON.stringify({
      host_modules: [],
      files: { "plugins/f/app/plugin.mjs": "sha256:" + new Bun.CryptoHasher("sha256").update(source).digest("hex") },
      plugin: { key: "f/app/plugin.ts", file: "plugins/f/app/plugin.mjs" },
      parts: { a: { host_modules: [], plugin_part: "x", deviations: [] }, b: { host_modules: [], deviations: [] } },
    }),
  );
  const link = join(dir, "own-plugin-link.mjs");
  symlinkSync(own, link);
  const copy = join(dir, "own-plugin-copy.mjs");
  writeFileSync(copy, source);
  for (const plugin of [own, link, copy]) {
    const p = Bun.spawnSync([process.execPath, join(import.meta.dir, "..", "runtime", "main.ts"), "--bundle", bundle, "--part", "b", "--plugin", plugin], { stderr: "pipe" });
    expect(p.exitCode).toBe(4);
    expect(p.stderr.toString()).toContain(`--plugin ${plugin} is the bundle's own host plugin, which the process loads only with --plugin-part`);
  }
  // A path that cannot be read is refused too: it cannot be checked.
  const uncleaned = bundle + "/plugins/f/app/missing/../plugin.mjs";
  const p = Bun.spawnSync([process.execPath, join(import.meta.dir, "..", "runtime", "main.ts"), "--bundle", bundle, "--part", "b", "--plugin", uncleaned], { stderr: "pipe" });
  expect(p.exitCode).toBe(4);
  expect(p.stderr.toString()).toContain(`cannot check the host plugin ${uncleaned} against the bundle's own`);
  expect(existsSync(marker)).toBe(false);
});
