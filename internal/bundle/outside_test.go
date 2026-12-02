package bundle

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// outsideFiles is a synthetic folder: a codebase entry
// whose relative_path, ../lib, lies outside the sync root (WR-49) holds a
// module with an AsyncLocalStorage store, which a codebase script imports
// from outside the folder (WR-47). Paths are from the directory above the
// sync root, windmill/.
var outsideFiles = map[string]string{
	"lib/ctx.ts": "import { AsyncLocalStorage } from \"node:async_hooks\";\n" +
		"export const store = new AsyncLocalStorage<{ tenant: string }>();\n",
	"windmill/wmill.yaml": "defaultTs: bun\nincludes: [\"f/**\"]\ncodebases:\n" +
		"  - relative_path: ../lib\n    includes: [\"f/cb/**\"]\n",
	"windmill/f/cb/read.ts": "import { store } from \"../../../lib/ctx.ts\";\n" +
		"export async function main() { return store.getStore() ?? null; }\n",
}

// A host contract can list a module outside the folder that a codebase
// script imports, by its path relative to the sync root: the build writes
// its copy and shim as for a module inside it, and the script then reads
// whichever instance is registered under that key: the host's own in host
// mode, whose scope the host entered, or the bundled copy elsewhere.
func TestBuildOutsideHostModule(t *testing.T) {
	bun := bunPath(t)
	dir := writeFolder(t, outsideFiles)
	cfg := Config{
		Folder:         filepath.Join(dir, "windmill"),
		Contract:       []byte("roots:\n  - {script: f/cb/read}\nhost_modules: [../lib/ctx.ts]\n"),
		EngineVersion:  fixtureEngine,
		Bun:            bun,
		Helper:         repoPath(t, "harnesses/bun/build/main.ts"),
		HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
		Out:            filepath.Join(t.TempDir(), "bundle"),
		Work:           t.TempDir(),
	}
	res := build(t, cfg)
	want := []HostModuleEntry{{Key: "../lib/ctx.ts", ID: "outside/1/lib/ctx.ts"}}
	if !slices.Equal(res.Manifest.HostModules, want) {
		t.Fatalf("manifest host modules %+v, want %+v", res.Manifest.HostModules, want)
	}
	copyFile := filepath.Join(cfg.Out, "scripts", "bun", "provided", "outside", "1", "lib", "ctx.ts.mjs")
	for _, p := range []string{"scripts/bun/provided/outside/1/lib/ctx.ts.mjs", "scripts/bun/provided/shims/outside/1/lib/ctx.ts.mjs"} {
		if _, ok := res.Manifest.Files[p]; !ok {
			t.Errorf("the manifest lists no %s", p)
		}
	}
	if _, err := Verify(cfg.Out, VerifyOptions{Digest: res.Digest}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(cfg.Out, "scripts", "bun", "f", "cb", "read.meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta ScriptMeta
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(meta.HostModules, []string{"../lib/ctx.ts"}) {
		t.Fatalf("f/cb/read uses host modules %q", meta.HostModules)
	}

	// The host's own instance: the module as the host's program imports
	// it, and a call that enters its scope around the step.
	host := filepath.Join(t.TempDir(), "host.ts")
	if err := os.WriteFile(host, []byte("import { store } from "+jsonString(filepath.Join(dir, "lib", "ctx.ts"))+";\n"+
		"export { store };\n"+
		"export async function inScope(module: string) {\n"+
		"  const step = await import(module);\n"+
		"  return store.run({ tenant: \"t1\" }, () => step.main());\n"+
		"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	step := filepath.Join(cfg.Out, "scripts", "bun", "f", "cb", "read.cjs")
	calls := []call{{Module: host, Export: "inScope", Args: []any{step}}, {Module: step, Export: "main"}}
	got := runModules(t, bun, nil, [][2]string{{"../lib/ctx.ts", host}}, calls)
	for i, w := range []string{`{"tenant":"t1"}`, `null`} {
		if got[i].Error != nil || !jsonEqual(t, got[i].Result, json.RawMessage(w)) {
			t.Errorf("host instance, call %d: %s (error %v), want %s", i, got[i].Result, got[i].Error, w)
		}
	}
	// The bundled copy, as a harness registers it without a host: another
	// instance, which the host's scope does not reach.
	got = runModules(t, bun, nil, [][2]string{{"../lib/ctx.ts", copyFile}}, calls[:1])
	if got[0].Error != nil || !jsonEqual(t, got[0].Result, json.RawMessage(`null`)) {
		t.Errorf("bundled copy: %s (error %v), want null", got[0].Result, got[0].Error)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestOutsideID(t *testing.T) {
	for rel, want := range map[string]string{
		"../lib/ctx.ts":          "outside/1/lib/ctx.ts",
		"../../shared/a/b.ts":    "outside/2/shared/a/b.ts",
		"../f/cb/same-as-inside": "outside/1/f/cb/same-as-inside",
	} {
		if got := OutsideID(rel); got != want {
			t.Errorf("OutsideID(%q) = %q, want %q", rel, got, want)
		}
	}
}

// TestBuildOutsideHostModuleSources checks that a file of the folder that
// only an outside module's copy reads is a source of the bundle, as a
// codebase script's inputs are (ADR 0010, the manifest's sources): it is
// listed, and an edit that leaves the copy's bytes alone (a comment) still
// changes the digest.
func TestBuildOutsideHostModuleSources(t *testing.T) {
	bun := bunPath(t)
	dir := writeFolder(t, map[string]string{
		"lib/ctx.ts":                "export { store } from \"../windmill/helpers/value.ts\";\n",
		"windmill/helpers/value.ts": "export const store = 42;\n",
		"windmill/wmill.yaml":       outsideFiles["windmill/wmill.yaml"],
		"windmill/f/cb/read.ts":     "import { store } from \"../../../lib/ctx.ts\";\nexport function main() { return store; }\n",
	})
	rebuild := func() *Result {
		return build(t, Config{
			Folder:         filepath.Join(dir, "windmill"),
			Contract:       []byte("roots:\n  - {script: f/cb/read}\nhost_modules: [../lib/ctx.ts]\n"),
			EngineVersion:  fixtureEngine,
			Bun:            bun,
			Helper:         repoPath(t, "harnesses/bun/build/main.ts"),
			HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
			Out:            filepath.Join(t.TempDir(), "bundle"),
			Work:           t.TempDir(),
		})
	}
	first := rebuild()
	if _, ok := first.Manifest.Sources["helpers/value.ts"]; !ok {
		t.Fatalf("sources %q lack helpers/value.ts", sortedKeys(first.Manifest.Sources))
	}
	value := filepath.Join(dir, "windmill", "helpers", "value.ts")
	if err := os.WriteFile(value, []byte("// the value\nexport const store = 42;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := rebuild()
	copyFile := "scripts/bun/provided/outside/1/lib/ctx.ts.mjs"
	if first.Manifest.Files[copyFile] != second.Manifest.Files[copyFile] {
		t.Fatalf("the comment changed the copy: %s, then %s", first.Manifest.Files[copyFile], second.Manifest.Files[copyFile])
	}
	if first.Digest == second.Digest {
		t.Fatal("editing a source of the outside module's copy left the digest alone")
	}
}

// tieEntry is a codebases entry of wmill.yaml: its relative_path rel, the
// lines more (includes, excludes, assets), and the define ENTRY, a string
// that names the entry.
func tieEntry(rel, name, more string) string {
	return "  - relative_path: " + rel + "\n" + more + "    define:\n      ENTRY: '\"" + name + "\"'\n"
}

// carveOut is an entry for the scripts of f/cb/big only, with an asset of
// its own, which a folder lists before its catch-all entry, since a script
// takes the first entry that selects it.
func carveOut(rel string) string {
	return tieEntry(rel, "carve-out", "    includes: [\"f/cb/big/**\"]\n"+
		"    assets:\n      - from: ../lib/big.txt\n        to: big/big.txt\n")
}

// TestOutsideEntryTie builds a host-provided module and a host plugin in
// lib/core/, outside the folder, for a root that no carve-out selects.
// Several codebases entries hold them: a carve-out, with a define and an
// asset of its own, and others. The module's copy and the plugin each
// return the define that they were built with. When entries tie at the
// deepest relative_path, that is the first catch-all among them (no
// includes, or an includes glob `**`, and no excludes), or the first of
// them when none is one. A deeper entry wins over a shallower catch-all,
// in either order, a carve-out at the filesystem root's child over a
// catch-all at the root included. The bundle carries the carve-out's
// asset only when the plugin took the carve-out's settings.
func TestOutsideEntryTie(t *testing.T) {
	bun := bunPath(t)
	for _, c := range []struct{ name, entries, want string }{
		{"catch-all without includes", carveOut("../lib") + tieEntry("../lib", "catch-all", ""), "catch-all"},
		{"catch-all with includes **", carveOut("../lib") + tieEntry("../lib", "catch-all", "    includes: [\"f/**\", \"**\"]\n"), "catch-all"},
		{"catch-all with empty excludes", carveOut("../lib") + tieEntry("../lib", "catch-all", "    excludes: []\n"), "catch-all"},
		{"catch-all spelled otherwise", carveOut("../lib") + tieEntry("../lib/core/../", "catch-all", ""), "catch-all"},
		{"first of two catch-alls", carveOut("../lib") + tieEntry("../lib", "catch-all", "") + tieEntry("../lib", "second", ""), "catch-all"},
		{"catch-all first", tieEntry("../lib", "catch-all", "") + carveOut("../lib"), "catch-all"},
		{"no catch-all", carveOut("../lib") + tieEntry("../lib", "scripts", "    includes: [\"f/**\"]\n"), "carve-out"},
		{"excludes", carveOut("../lib") + tieEntry("../lib", "scripts", "    excludes: [\"f/cb/big/**\"]\n"), "carve-out"},
		{"empty includes", carveOut("../lib") + tieEntry("../lib", "nothing", "    includes: []\n"), "carve-out"},
		{"deeper carve-out first", carveOut("../lib/core") + tieEntry("../lib", "catch-all", ""), "carve-out"},
		{"deeper carve-out last", tieEntry("../lib", "catch-all", "") + carveOut("../lib/core"), "carve-out"},
		// $FS is the filesystem root and $TOP its child that holds the
		// folder: the child is the deeper, though its path has as many
		// separators as the root's.
		{"carve-out at the root's child first", carveOut("$TOP") + tieEntry("$FS", "catch-all", ""), "carve-out"},
		{"carve-out at the root's child last", tieEntry("$FS", "catch-all", "") + carveOut("$TOP"), "carve-out"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFolder(t, map[string]string{
				"lib/core/mark.ts":      "declare const ENTRY: string;\nexport function entry() { return ENTRY; }\n",
				"lib/core/plugin.ts":    "declare const ENTRY: string;\nexport function entry() { return ENTRY; }\nexport default { onRunEnd: async () => [] };\n",
				"lib/big.txt":           "an asset of the carve-out's scripts\n",
				"windmill/f/cb/read.ts": "export async function main() { return null; }\n",
			})
			root := filepath.Join(dir, "windmill")
			fs := filepath.VolumeName(root) + string(filepath.Separator)
			top := fs + strings.SplitN(strings.TrimPrefix(root, fs), string(filepath.Separator), 2)[0]
			entries := c.entries
			for k, d := range map[string]string{"$FS": fs, "$TOP": top} {
				rel, err := filepath.Rel(root, d)
				if err != nil {
					t.Fatal(err)
				}
				entries = strings.ReplaceAll(entries, k, filepath.ToSlash(rel))
			}
			wmill := "defaultTs: bun\nincludes: [\"f/**\"]\ncodebases:\n" + entries
			if err := os.WriteFile(filepath.Join(root, "wmill.yaml"), []byte(wmill), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := Config{
				Folder:         root,
				Contract:       []byte("roots: [{script: f/cb/read}]\nhost_modules: [../lib/core/mark.ts]\nplugin: ../lib/core/plugin.ts\n"),
				EngineVersion:  fixtureEngine,
				Bun:            bun,
				Helper:         repoPath(t, "harnesses/bun/build/main.ts"),
				HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
				Out:            filepath.Join(t.TempDir(), "bundle"),
				Work:           t.TempDir(),
			}
			m := build(t, cfg).Manifest
			if m.Plugin == nil || m.Plugin.File != "plugins/outside/1/lib/core/plugin.ts.mjs" {
				t.Fatalf("manifest plugin %+v, want plugins/outside/1/lib/core/plugin.ts.mjs", m.Plugin)
			}
			got := runModules(t, bun, nil, nil, []call{
				{Module: filepath.Join(cfg.Out, "scripts", "bun", "provided", "outside", "1", "lib", "core", "mark.ts.mjs"), Export: "entry"},
				{Module: filepath.Join(cfg.Out, filepath.FromSlash(m.Plugin.File)), Export: "entry"},
			})
			for i, what := range []string{"the module's copy", "the plugin"} {
				if got[i].Error != nil || !jsonEqual(t, got[i].Result, json.RawMessage(jsonString(c.want))) {
					t.Errorf("%s was built with the entry %s (error %v), want %s", what, got[i].Result, deref(got[i].Error), c.want)
				}
			}
			if _, ok := m.Files["assets/big/big.txt"]; ok != (c.want == "carve-out") {
				t.Errorf("the bundle has the carve-out's asset: %v, want %v (files %q)", ok, c.want == "carve-out", sortedKeys(m.Files))
			}
		})
	}
}

// TestLoaderFor checks that loaderFor picks a file's loader as esbuild
// 0.28.2 does (WR-47): the longest suffix of its name that starts at a
// dot, over esbuild's own loaders with the entry's loader map on top, or
// with the CLI's ".node" default when the entry has no map; a name
// without a dot takes the loader of the empty suffix. The D12
// codebase-outside-compound cases check the same picks against esbuild's
// builds.
func TestLoaderFor(t *testing.T) {
	for _, c := range []struct {
		loader map[string]string
		file   string
		want   string
	}{
		{nil, "../lib/ctx.ts", "ts"},
		{nil, "../lib/ctx.tsx", "tsx"},
		{nil, "../lib/ctx.mts", "ts"},
		{nil, "../lib/ctx.module.ts", "ts"},
		{nil, "../lib/style.module.css", "local-css"},
		{nil, "../lib/notes.txt", "text"},
		{nil, "../lib/ctx", "js"},
		{nil, "../lib/addon.node", "file"},
		{nil, "../lib/ctx.unknown", ""},
		{map[string]string{".module.ts": "tsx"}, "../lib/ctx.module.ts", "tsx"},
		{map[string]string{".ts": "ts", ".module.ts": "tsx"}, "../lib/ctx.module.ts", "tsx"},
		{map[string]string{".ts": "tsx", ".module.ts": "ts"}, "../lib/ctx.module.ts", "ts"},
		{map[string]string{".source.txt": "ts"}, "../lib/ctx.source.txt", "ts"},
		{map[string]string{".module.ts": "text"}, "../lib/ctx.module.ts", "text"},
		{map[string]string{".module.ts": "text"}, "../lib/ctx.ts", "ts"},
		{map[string]string{".css": "text"}, "../lib/style.module.css", "local-css"},
		{map[string]string{".js": "jsx"}, "../lib/view.js", "jsx"},
		{map[string]string{".module.ts": "default"}, "../lib/ctx.module.ts", ""},
		{map[string]string{".js": "jsx"}, "../lib/addon.node", ""},
		{map[string]string{".js": "jsx"}, "../lib/ctx", "js"},
		{nil, "../lib/.hidden.ts", "ts"},
	} {
		s := &CodebaseSettings{Loader: c.loader}
		if got := s.loaderFor(c.file); got != c.want {
			t.Errorf("loader %v, file %s: %q, want %q", c.loader, c.file, got, c.want)
		}
	}
}

// TestBuildOutsideHostModuleSymlink checks two host-provided modules whose
// keys name one file, the second through a symbolic link: esbuild builds
// them as one module of their group, so the registry holds one instance
// under both keys, as a host's module graph, which follows the link, does.
// The step reads the registry itself, since its imports of both files
// resolve to one shim whatever the registry holds.
func TestBuildOutsideHostModuleSymlink(t *testing.T) {
	bun := bunPath(t)
	dir := writeFolder(t, map[string]string{
		"lib/real.ts": "export const state = { id: Math.random() };\n",
		"windmill/wmill.yaml": "defaultTs: bun\nincludes: [\"f/**\"]\ncodebases:\n" +
			"  - relative_path: ../lib\n    includes: [\"f/cb/**\"]\n",
		"windmill/f/cb/s.ts": "import { state } from \"../../../lib/real.ts\";\n" +
			"export function main() {\n" +
			"  const reg = globalThis[Symbol.for(\"windmill-lite.hostModules\")];\n" +
			"  const a = reg.get(\"../lib/real.ts\"), b = reg.get(\"../lib/alias.ts\");\n" +
			"  return [a.state === b.state, a.state === state, typeof a.state.id];\n" +
			"}\n",
	})
	if err := os.Symlink("real.ts", filepath.Join(dir, "lib", "alias.ts")); err != nil {
		t.Skipf("no symbolic link: %v", err)
	}
	cfg := Config{
		Folder:         filepath.Join(dir, "windmill"),
		Contract:       []byte("roots:\n  - {script: f/cb/s}\nhost_modules: [../lib/real.ts, ../lib/alias.ts]\n"),
		EngineVersion:  fixtureEngine,
		Bun:            bun,
		Helper:         repoPath(t, "harnesses/bun/build/main.ts"),
		HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
		Out:            filepath.Join(t.TempDir(), "bundle"),
		Work:           t.TempDir(),
	}
	res := build(t, cfg)
	var register, host [][2]string
	for _, h := range res.Manifest.HostModules {
		register = append(register, [2]string{h.Key, filepath.Join(cfg.Out, "scripts", "bun", "provided", filepath.FromSlash(h.ID)+".mjs")})
		host = append(host, [2]string{h.Key, filepath.Join(cfg.Folder, filepath.FromSlash(h.Key))})
	}
	if len(register) != 2 {
		t.Fatalf("manifest host modules %+v, want two", res.Manifest.HostModules)
	}
	step := filepath.Join(cfg.Out, "scripts", "bun", "f", "cb", "s.cjs")
	for _, r := range []struct {
		name     string
		register [][2]string
	}{{"copies", register}, {"host", host}} {
		got := runModules(t, bun, nil, r.register, []call{{Module: step, Export: "main"}})
		if got[0].Error != nil || !jsonEqual(t, got[0].Result, json.RawMessage(`[true, true, "number"]`)) {
			t.Errorf("%s: %s (error %v), want [true, true, \"number\"]", r.name, got[0].Result, got[0].Error)
		}
	}
}

// groupDriver registers a bundle's copies with the harness runtime's own
// registerHostModules, from the bundle's manifest, and describes what the
// registry holds for key: its shape, its names, and a binding that the
// module reassigns, read before and after.
const groupDriver = `import { readFileSync } from "node:fs";
import { HOST_MODULES, registerHostModules } from %s;
export async function check(bundle: string, key: string) {
  await registerHostModules(bundle, JSON.parse(readFileSync(bundle + "/manifest.json", "utf8")));
  const e = (globalThis as any)[HOST_MODULES].get(key);
  const before = e.mode;
  e.configure?.("set");
  const own = await import(import.meta.url);
  return [Object.prototype.toString.call(e), Object.getPrototypeOf(e) === Object.getPrototypeOf(own), Object.isExtensible(e), Object.keys(e), before, e.mode];
}
`

// TestGroupCopyRegistration registers the copies of a group that esbuild
// built with the harness runtime's registerHostModules, on the bundle's
// manifest: the registry holds a view of each module shaped as its
// namespace would be (the prototype of Bun's namespace objects, the tag,
// sorted names, closed), whose reads follow a binding that the module
// reassigns. The module that a cycle through top-level await keeps out of
// the group is a bundle of its own, registered by its namespace, with the
// same shape. A module without import or export statements, which esbuild
// loads as CommonJS in the group's module, has no names, as its namespace
// has none.
func TestGroupCopyRegistration(t *testing.T) {
	bun := bunPath(t)
	reassign := "let mode = 'unset';\nexport function configure(m: string) { mode = m; }\nexport const zeta = 1;\nexport { mode };\n"
	dir := writeFolder(t, map[string]string{
		"lib/a.ts":    reassign,
		"lib/b.ts":    "import './c.ts';\n" + reassign,
		"lib/c.ts":    "import './d.ts';\nexport const c = 1;\n",
		"lib/d.ts":    "await Promise.resolve();\nimport './c.ts';\nexport const d = 1;\n",
		"lib/side.ts": "globalThis.sideRan = true;\n",
		"windmill/wmill.yaml": "defaultTs: bun\nincludes: [\"f/**\"]\ncodebases:\n" +
			"  - relative_path: ../lib\n    includes: [\"f/cb/**\"]\n",
		"windmill/f/cb/s.ts": "import { mode } from \"../../../lib/a.ts\";\nexport function main() { return mode; }\n",
	})
	cfg := Config{
		Folder:         filepath.Join(dir, "windmill"),
		Contract:       []byte("roots:\n  - {script: f/cb/s}\nhost_modules: [../lib/a.ts, ../lib/b.ts, ../lib/side.ts]\n"),
		EngineVersion:  fixtureEngine,
		Bun:            bun,
		Helper:         repoPath(t, "harnesses/bun/build/main.ts"),
		HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
		Out:            filepath.Join(t.TempDir(), "bundle"),
		Work:           t.TempDir(),
	}
	res := build(t, cfg)
	if len(res.Warnings) != 1 || !strings.HasPrefix(res.Warnings[0], WarningHostModulesUnshared+": ") || !strings.Contains(res.Warnings[0], "../lib/b.ts") {
		t.Fatalf("warnings %q, want one %s naming ../lib/b.ts", res.Warnings, WarningHostModulesUnshared)
	}
	if _, ok := res.Manifest.Files["scripts/bun/provided/groups/0.mjs"]; !ok {
		t.Errorf("the bundle has no group module: %q", sortedKeys(res.Manifest.Files))
	}
	driver := filepath.Join(t.TempDir(), "driver.ts")
	if err := os.WriteFile(driver, []byte(fmt.Sprintf(groupDriver, jsonString(repoPath(t, "harnesses/bun/runtime/runtime.ts")))), 0o644); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"../lib/a.ts":    `["[object Module]", true, false, ["configure", "mode", "zeta"], "unset", "set"]`,
		"../lib/b.ts":    `["[object Module]", true, false, ["configure", "mode", "zeta"], "unset", "set"]`,
		"../lib/side.ts": `["[object Module]", true, false, [], null, null]`,
	} {
		got := runModules(t, bun, nil, nil, []call{{Module: driver, Export: "check", Args: []any{cfg.Out, key}}})
		if got[0].Error != nil || !jsonEqual(t, got[0].Result, json.RawMessage(want)) {
			t.Errorf("%s: %s (error %v), want %s", key, got[0].Result, deref(got[0].Error), want)
		}
	}
}
