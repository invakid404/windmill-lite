package bundle

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/invakid404/windmill-lite/internal/ir"
)

// partsManifest is testManifest as a bundle with two parts: ingest, which
// lists the host-provided module f/a/ctx.ts and uses the plugin's part
// ingest, and notify, which lists f/a/base.ts and uses no plugin.
func partsManifest() *Manifest {
	m := testManifest()
	m.Contract = ir.Contract{Plugin: "f/a/plugin.ts", Parts: map[string]ir.Part{
		"ingest": {Roots: []ir.Root{{Flow: "f/a/ingest"}}, HostModules: []string{"f/a/ctx.ts"}, PluginPart: "ingest"},
		"notify": {Roots: []ir.Root{{Flow: "f/a/notify"}, {Script: "f/a/send"}}, HostModules: []string{"f/a/base.ts"}},
	}}
	m.HostModules = []HostModuleEntry{{Key: "f/a/base.ts", ID: "f/a/base"}, {Key: "f/a/ctx.ts", ID: "f/a/ctx"}}
	m.Plugin = &PluginEntry{Key: "f/a/plugin.ts", File: "plugins/f/a/plugin.mjs"}
	m.Parts = map[string]PartEntry{
		"ingest": {HostModules: []string{"f/a/ctx.ts"}, PluginPart: "ingest", Deviations: []string{"D3"}},
		"notify": {HostModules: []string{"f/a/base.ts"}, Deviations: []string{"D3"}},
	}
	for _, f := range []string{"parts/ingest/ir.json", "parts/notify/ir.json", "scripts/bun/provided/f/a/base.mjs",
		"scripts/bun/provided/f/a/ctx.mjs", "plugins/f/a/plugin.mjs"} {
		m.Files[f] = Digest(nil)
	}
	return m
}

// TestManifestProgram checks the selection of a part: the program a
// runtime opens, and each refusal, an ErrPart error that names the parts.
func TestManifestProgram(t *testing.T) {
	plain := testManifest()
	if file, e, err := plain.Program(""); file != ProgramFile || e != nil || err != nil {
		t.Errorf("Program(\"\") of a bundle without parts = %q, %v, %v", file, e, err)
	}
	if _, _, err := plain.Program("ingest"); !errors.Is(err, ErrPart) || !strings.Contains(err.Error(), `the part "ingest" is selected, and the bundle has no parts`) {
		t.Errorf("Program(ingest) of a bundle without parts = %v", err)
	}
	m := partsManifest()
	file, e, err := m.Program("ingest")
	if err != nil || file != "parts/ingest/ir.json" || e == nil || e.PluginPart != "ingest" {
		t.Errorf("Program(ingest) = %q, %+v, %v", file, e, err)
	}
	for part, want := range map[string]string{
		"":      "the bundle has the parts ingest, notify, and none is selected",
		"other": `the bundle has no part "other"; its parts are ingest, notify`,
	} {
		if _, _, err := m.Program(part); !errors.Is(err, ErrPart) || !strings.Contains(err.Error(), want) {
			t.Errorf("Program(%q) = %v, want %q", part, err, want)
		}
	}
	if got := m.PartNames(); !slices.Equal(got, []string{"ingest", "notify"}) {
		t.Errorf("PartNames = %v", got)
	}
}

// TestParseManifestParts checks the manifest of a bundle with parts: a
// good one parses, and every inconsistency of its parts is refused.
func TestParseManifestParts(t *testing.T) {
	good, err := partsManifest().Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ParseManifest(good); err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	edit := func(f func(*Manifest)) []byte {
		m := partsManifest()
		f(m)
		b, err := m.Canonical()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// raw edits good's parts as JSON values and canonicalizes the result:
	// a manifest that a decoder of the manifest's fields could read.
	raw := func(f func(parts map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(good, &m); err != nil {
			t.Fatal(err)
		}
		f(m["parts"].(map[string]any))
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if b, err = Canonicalize(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	entry := func(parts map[string]any, name string) map[string]any { return parts[name].(map[string]any) }
	for name, c := range map[string]struct {
		data []byte
		want string
	}{
		"a contract with parts, without the manifest's": {edit(func(m *Manifest) { m.Parts = nil }), "its contract has parts, and it lists none"},
		"no parts": {func() []byte {
			// An empty parts object, which a manifest written by the build
			// never has.
			var raw map[string]any
			if err := json.Unmarshal(good, &raw); err != nil {
				t.Fatal(err)
			}
			raw["parts"] = map[string]any{}
			b, err := json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			if b, err = Canonicalize(b); err != nil {
				t.Fatal(err)
			}
			return b
		}(), "it lists no parts"},
		"parts the contract does not": {edit(func(m *Manifest) { delete(m.Parts, "notify") }), "it lists the parts ingest, and its contract ingest, notify"},
		"a part without its program":  {edit(func(m *Manifest) { delete(m.Files, "parts/notify/ir.json") }), `the part "notify" without its program parts/notify/ir.json`},
		"a field name in another case": {raw(func(p map[string]any) {
			e := entry(p, "ingest")
			e["PLUGIN_PART"] = e["plugin_part"]
			delete(e, "plugin_part")
		}), "it is not the encoding of a manifest's fields"},
		"a null part":                  {raw(func(p map[string]any) { p["notify"] = nil }), "it is not the encoding of a manifest's fields"},
		"a part's null modules":        {raw(func(p map[string]any) { entry(p, "notify")["host_modules"] = nil }), `the part "notify" lists its host_modules or its deviations as null`},
		"a part's modules of a string": {raw(func(p map[string]any) { entry(p, "notify")["host_modules"] = "f/a/base.ts" }), "cannot unmarshal"},
		"a contract that is not a contract": {edit(func(m *Manifest) {
			m.Contract.Plugin = "f/a/other.ts"
			m.Parts["ingest"] = PartEntry{HostModules: []string{"f/a/ctx.ts"}, Deviations: []string{}}
			m.Contract.Parts["ingest"] = ir.Part{Roots: []ir.Root{{Flow: "f/a/ingest"}}, HostModules: []string{"f/a/ctx.ts"}}
		}), "its contract: "},
		"a plugin that is not the contract's": {edit(func(m *Manifest) { m.Plugin.Key = "f/a/other.ts" }), `its contract names the host plugin "f/a/plugin.ts", and it does not list that plugin`},
		"a plugin of a contract without one": {edit(func(m *Manifest) {
			m.Contract.Plugin = ""
			m.Contract.Parts["ingest"] = ir.Part{Roots: []ir.Root{{Flow: "f/a/ingest"}}, HostModules: []string{"f/a/ctx.ts"}}
			m.Parts["ingest"] = PartEntry{HostModules: []string{"f/a/ctx.ts"}, Deviations: []string{}}
		}), `it lists the host plugin "f/a/plugin.ts", and its contract names none`},
		"a module twice by key": {edit(func(m *Manifest) {
			m.HostModules = append(m.HostModules, HostModuleEntry{Key: "f/a/ctx.ts", ID: "f/a/ctx2"})
			m.Files["scripts/bun/provided/f/a/ctx2.mjs"] = Digest(nil)
		}), `it lists the host-provided module "f/a/ctx.ts" (f/a/ctx2) twice`},
		"a module twice by ID": {edit(func(m *Manifest) {
			m.HostModules = append(m.HostModules, HostModuleEntry{Key: "f/a/other.ts", ID: "f/a/ctx"})
		}), `it lists the host-provided module "f/a/other.ts" (f/a/ctx) twice`},
		// The two modules' IDs swapped: notify's key would load ingest's
		// copy. Both IDs are unique and both files are listed.
		"the modules' IDs swapped": {edit(func(m *Manifest) {
			m.HostModules[0].ID, m.HostModules[1].ID = m.HostModules[1].ID, m.HostModules[0].ID
		}), `it lists the host-provided module "f/a/base.ts" with the ID "f/a/ctx", and its ID is "f/a/base"`},
		"a module outside the folder with another ID": {edit(func(m *Manifest) {
			m.HostModules = append(m.HostModules, HostModuleEntry{Key: "../lib/x.ts", ID: "outside/2/lib/x.ts"})
			m.Files["scripts/bun/provided/outside/2/lib/x.ts.mjs"] = Digest(nil)
		}), `it lists the host-provided module "../lib/x.ts" with the ID "outside/2/lib/x.ts", and its ID is "outside/1/lib/x.ts"`},
		"a module that no part lists": {edit(func(m *Manifest) {
			m.HostModules = append(m.HostModules, HostModuleEntry{Key: "f/a/extra.ts", ID: "f/a/extra"})
			m.Files["scripts/bun/provided/f/a/extra.mjs"] = Digest(nil)
		}), `it lists the host-provided module "f/a/extra.ts", which no part lists`},
		"a part's modules that are not its contract's": {edit(func(m *Manifest) {
			e := m.Parts["notify"]
			e.HostModules = []string{"f/a/ctx.ts"}
			m.Parts["notify"] = e
		}), `the part "notify" lists the host-provided modules f/a/ctx.ts, and its contract f/a/base.ts`},
		"a part's unknown module": {edit(func(m *Manifest) {
			e := m.Parts["notify"]
			e.HostModules = []string{"f/a/other.ts"}
			m.Parts["notify"] = e
		}), `lists the host-provided module "f/a/other.ts"`},
		"a part's modules out of order": {edit(func(m *Manifest) {
			e := m.Parts["ingest"]
			e.HostModules = []string{"f/a/ctx.ts", "f/a/base.ts"}
			m.Parts["ingest"] = e
		}), `lists the host-provided module "f/a/base.ts"`},
		"a plugin part without a plugin": {edit(func(m *Manifest) { m.Plugin = nil }), `its contract names the host plugin "f/a/plugin.ts", and it does not list that plugin`},
		"a plugin part the contract does not name": {edit(func(m *Manifest) {
			e := m.Parts["notify"]
			e.PluginPart = "notify"
			m.Parts["notify"] = e
		}), `the part "notify" names the plugin's part "notify", and its contract ""`},
		"a part and ir.json": {edit(func(m *Manifest) { m.Files["ir.json"] = Digest(nil) }), "it lists parts and ir.json"},
		"a part that is not a part name": {edit(func(m *Manifest) {
			m.Parts["Big"] = PartEntry{HostModules: []string{}, Deviations: []string{}}
			m.Contract.Parts["Big"] = ir.Part{Roots: []ir.Root{{Flow: "f/a/x"}}}
			m.Files["parts/Big/ir.json"] = Digest(nil)
		}), `its contract: `},
		"parts without a contract's": {func() []byte {
			b, err := (func() *Manifest {
				m := testManifest()
				m.Parts = map[string]PartEntry{"a": {HostModules: []string{}, Deviations: []string{}}}
				m.Files["parts/a/ir.json"] = Digest(nil)
				return m
			})().Canonical()
			if err != nil {
				t.Fatal(err)
			}
			return b
		}(), "it lists parts, and its contract has none"},
	} {
		_, _, err := ParseManifest(c.data)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: ParseManifest = %v, want an error containing %q", name, err, c.want)
		}
	}
}

// TestCheckProgram: a part's program must be that part's, by its contract
// and its roots, whatever file holds it; a bundle without parts is not
// checked.
func TestCheckProgram(t *testing.T) {
	m := partsManifest()
	program := func(part string) *ir.Program {
		c := m.Contract.Part(part)
		p := &ir.Program{Version: ir.Version, Contract: *c}
		p.Roots.Flows, p.Roots.Scripts = []string{}, []string{}
		for _, r := range c.Roots {
			if r.Flow != "" {
				p.Roots.Flows = append(p.Roots.Flows, r.Flow)
			} else {
				p.Roots.Scripts = append(p.Roots.Scripts, r.Script)
			}
		}
		return p
	}
	for _, part := range []string{"ingest", "notify"} {
		if err := m.CheckProgram(part, program(part)); err != nil {
			t.Errorf("CheckProgram(%s) of its own program: %v", part, err)
		}
	}
	// The other part's program, as two swapped files would give it.
	if err := m.CheckProgram("ingest", program("notify")); err == nil || !strings.Contains(err.Error(), "parts/ingest/ir.json is not the program of the part ingest: its contract is not the part's") {
		t.Errorf("CheckProgram(ingest) of notify's program: %v", err)
	}
	// The part's contract, and other roots.
	p := program("notify")
	p.Roots.Scripts = nil
	p.Roots.Flows = append(p.Roots.Flows, "f/a/send")
	if err := m.CheckProgram("notify", p); err == nil || !strings.Contains(err.Error(), "its roots are not the part's") {
		t.Errorf("CheckProgram(notify) with other roots: %v", err)
	}
	if err := m.CheckProgram("other", program("ingest")); !errors.Is(err, ErrPart) {
		t.Errorf("CheckProgram(other): %v", err)
	}
	if err := testManifest().CheckProgram("", &ir.Program{}); err != nil {
		t.Errorf("CheckProgram of a bundle without parts: %v", err)
	}
}

// partsFolder is a sync folder for a contract with parts. The flow
// f/app/ingest reads the host-provided module f/app/scope.ts through the
// script f/app/read, and both flows call the script f/app/common. The
// plugin f/app/plugin.ts defines the parts ingest and notify.
var partsFolder = map[string]string{
	"wmill.yaml":      "defaultTs: bun\n",
	"f/app/scope.ts":  "export const scope = { name: \"ingest\" };\n",
	"f/app/read.ts":   "import { scope } from \"./scope.ts\";\nexport async function main() { return scope.name; }\n",
	"f/app/common.ts": "export async function main(x: number) { return x + 1; }\n",
	"f/app/plugin.ts": `export default {
  parts: {
    ingest: () => ({ onRunEnd: () => [] }),
    notify: async () => ({ onRunEnd: () => [] }),
  },
};
`,
	"f/app/ingest.flow/flow.yaml": `{"summary":"i","value":{"modules":[` +
		`{"id":"a","value":{"type":"script","path":"f/app/read"}},` +
		`{"id":"b","value":{"type":"script","path":"f/app/common","input_transforms":{"x":{"type":"static","value":1}}}}]}}`,
	"f/app/notify.flow/flow.yaml": `{"summary":"n","value":{"modules":[` +
		`{"id":"c","value":{"type":"script","path":"f/app/common","input_transforms":{"x":{"type":"static","value":2}}}}]}}`,
}

const partsBuildContract = `plugin: f/app/plugin.ts
parts:
  ingest:
    roots: [{flow: f/app/ingest}]
    host_modules: [f/app/scope.ts]
    plugin_part: ingest
  notify:
    roots: [{flow: f/app/notify}]
`

func partsConfig(t *testing.T, bun string, files map[string]string, contract string) Config {
	t.Helper()
	return Config{
		Folder: writeFolder(t, files), Contract: []byte(contract), EngineVersion: fixtureEngine,
		Bun: bun, Helper: repoPath(t, "harnesses/bun/build/main.ts"), HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
		Out: filepath.Join(t.TempDir(), "bundle"), Work: t.TempDir(),
	}
}

// TestBuildParts builds a contract with parts into one bundle: each part's
// program is its own, with its own roots, and the script that both parts
// call, the host-provided module and the plugin are each stored once. The
// manifest records each part's modules, plugin part and deviations, and
// the bundle verifies.
func TestBuildParts(t *testing.T) {
	bun := bunPath(t)
	cfg := partsConfig(t, bun, partsFolder, partsBuildContract)
	res := build(t, cfg)
	if res.Program != nil || len(res.Parts) != 2 {
		t.Fatalf("Result: Program %v, Parts %v", res.Program, sortedKeys(res.Parts))
	}
	m := res.Manifest
	if _, ok := m.Files[ProgramFile]; ok {
		t.Error("a bundle with parts has ir.json")
	}
	var common []string
	for f := range m.Files {
		if strings.HasPrefix(f, "scripts/bun/f/app/common.") {
			common = append(common, f)
		}
	}
	slices.Sort(common)
	if !slices.Equal(common, []string{"scripts/bun/f/app/common.meta.json", "scripts/bun/f/app/common.mjs"}) {
		t.Errorf("the shared script's files = %v, want one module and its metadata", common)
	}
	for _, f := range []string{"parts/ingest/ir.json", "parts/notify/ir.json", "scripts/bun/f/app/read.mjs",
		"scripts/bun/provided/f/app/scope.mjs", "plugins/f/app/plugin.mjs"} {
		if _, ok := m.Files[f]; !ok {
			t.Errorf("the bundle lacks %s", f)
		}
	}
	if m.Plugin == nil || m.Plugin.Key != "f/app/plugin.ts" {
		t.Errorf("plugin = %+v", m.Plugin)
	}
	if len(m.HostModules) != 1 || m.HostModules[0].Key != "f/app/scope.ts" {
		t.Errorf("host_modules = %+v", m.HostModules)
	}
	ingest, notify := m.Parts["ingest"], m.Parts["notify"]
	if !slices.Equal(ingest.HostModules, []string{"f/app/scope.ts"}) || ingest.PluginPart != "ingest" || !slices.Contains(ingest.Deviations, "D12") {
		t.Errorf("parts.ingest = %+v", ingest)
	}
	if len(notify.HostModules) != 0 || notify.PluginPart != "" || slices.Contains(notify.Deviations, "D12") {
		t.Errorf("parts.notify = %+v", notify)
	}
	if !slices.Contains(m.Deviations, "D12") {
		t.Errorf("deviations = %v: the bundle has the deviations of every part", m.Deviations)
	}
	if !slices.Equal(m.Contract.PartNames(), []string{"ingest", "notify"}) {
		t.Errorf("the manifest's contract = %+v", m.Contract)
	}
	v, err := Verify(cfg.Out, VerifyOptions{Digest: res.Digest})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	for part, want := range map[string][]string{"ingest": {"f/app/ingest"}, "notify": {"f/app/notify"}} {
		file, _, err := v.Manifest.Program(part)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(cfg.Out, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		var prog ir.Program
		if err := json.Unmarshal(data, &prog); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(prog.Roots.Flows, want) || len(prog.Flows) != 1 {
			t.Errorf("%s's program: roots %v, flows %v", part, prog.Roots.Flows, sortedKeys(prog.Flows))
		}
		if _, ok := prog.Scripts["f/app/common"]; !ok {
			t.Errorf("%s's program lacks the shared script", part)
		}
	}
}

// TestBuildPartsRefusesUnlistedModules: a part's processes register only
// the part's host-provided modules, so the build refuses a part that
// reaches a script, or lists a module, that imports a module that the part
// does not list.
func TestBuildPartsRefusesUnlistedModules(t *testing.T) {
	bun := bunPath(t)
	files := maps.Clone(partsFolder)
	files["f/app/base.ts"] = "export const base = 1;\n"
	files["f/app/scope.ts"] = "import { base } from \"./base.ts\";\nexport const scope = { name: \"ingest\", base };\n"
	contract := `plugin: f/app/plugin.ts
parts:
  ingest:
    roots: [{flow: f/app/ingest}]
    host_modules: [f/app/base.ts, f/app/scope.ts]
    plugin_part: ingest
  notify:
    roots: [{flow: f/app/notify}, {script: f/app/read}]
    host_modules: [f/app/scope.ts]
`
	cfg := partsConfig(t, bun, files, contract)
	_, err := Build(context.Background(), cfg)
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("Build: %v", err)
	}
	var got []string
	for _, p := range be.Problems {
		if p.Kind != ProblemPartHostModule {
			t.Errorf("problem %+v", p)
			continue
		}
		got = append(got, p.Item+": "+p.Message)
	}
	// The script's bundle takes scope.ts through its shim and never
	// imports base.ts itself, so only the module is refused.
	want := []string{"host module f/app/scope.ts: the part notify lists this module, which imports the host-provided module f/app/base.ts, " +
		"and the part does not list it: add it to the part's host_modules"}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q\nwant %q", got, want)
	}
	if _, err := os.Stat(cfg.Out); err == nil {
		t.Errorf("a refused build wrote %s", cfg.Out)
	}
	// A part that reaches a script that imports a module it does not list
	// at all.
	cfg = partsConfig(t, bun, partsFolder, `parts:
  ingest:
    roots: [{flow: f/app/ingest}]
    host_modules: [f/app/scope.ts]
  notify:
    roots: [{flow: f/app/notify}, {script: f/app/read}]
`)
	_, err = Build(context.Background(), cfg)
	if !errors.As(err, &be) || len(be.Problems) != 1 || be.Problems[0].Item != "script f/app/read" || be.Problems[0].Kind != ProblemPartHostModule ||
		!strings.Contains(be.Problems[0].Message, "the part notify reaches this script, which imports the host-provided module f/app/scope.ts") {
		t.Errorf("Build = %v", err)
	}
}

// TestBuildPartsCompileErrors: each part compiles alone, and the
// compiler's errors name their part, before any bundling.
func TestBuildPartsCompileErrors(t *testing.T) {
	cfg := Config{
		Folder: writeFolder(t, partsFolder), EngineVersion: fixtureEngine, Bun: "/nonexistent/bun", Helper: "/nonexistent/main.ts",
		HarnessRuntime: "/nonexistent/runtime", Out: filepath.Join(t.TempDir(), "bundle"),
		Contract: []byte("parts:\n  ingest:\n    roots: [{flow: f/app/ingest}]\n    host_modules: [f/app/scope.ts]\n  notify:\n    roots: [{flow: f/app/missing}]\n"),
	}
	_, err := Build(context.Background(), cfg)
	var ie *ir.Error
	if !errors.As(err, &ie) || ie.Kind != ir.ErrLoad || !strings.HasPrefix(err.Error(), "part notify: ") {
		t.Fatalf("Build: %v", err)
	}
	if strings.Contains(err.Error(), "part ingest") {
		t.Errorf("Build: %v: the part ingest compiles", err)
	}
	if _, err := os.Stat(cfg.Out); err == nil {
		t.Errorf("a refused build wrote %s", cfg.Out)
	}
}

// TestBuildPartsRefusesPluginImports: a bundle with parts keeps its
// plugin's module to the plugin, so the build refuses a script that is the
// module, and a script or host-provided module that imports it, directly
// or through another module: its copy would run the plugin's top level in
// the processes of a part that selects another plugin part, or none.
func TestBuildPartsRefusesPluginImports(t *testing.T) {
	bun := bunPath(t)
	files := maps.Clone(partsFolder)
	files["f/app/plugin.ts"] = partsFolder["f/app/plugin.ts"] + "export async function main() { return 1; }\n"
	files["f/app/helper.ts"] = "import plugin from \"./plugin.ts\";\nexport const helper = plugin;\n"
	files["f/app/direct.ts"] = "import plugin from \"./plugin.ts\";\nexport async function main() { return typeof plugin; }\n"
	files["f/app/via.ts"] = "import { helper } from \"./helper.ts\";\nexport async function main() { return typeof helper; }\n"
	files["f/app/scope.ts"] = "import plugin from \"./plugin.ts\";\nexport const scope = { name: \"ingest\", plugin };\n"
	cfg := partsConfig(t, bun, files, `plugin: f/app/plugin.ts
parts:
  ingest:
    roots: [{flow: f/app/ingest}]
    host_modules: [f/app/scope.ts]
    plugin_part: ingest
  notify:
    roots: [{flow: f/app/notify}, {script: f/app/direct}, {script: f/app/via}, {script: f/app/plugin}]
`)
	_, err := Build(context.Background(), cfg)
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("Build: %v", err)
	}
	var got []string
	for _, p := range be.Problems {
		if p.Kind != ProblemPartPlugin {
			t.Errorf("problem %+v", p)
			continue
		}
		got = append(got, p.Item+": "+p.Message)
	}
	tail := " the host plugin's module f/app/plugin.ts: a part's processes load that module only as its plugin, so move what is shared into a module of its own"
	want := []string{
		"host module f/app/scope.ts: the bundle has parts, and this module imports" + tail,
		"script f/app/direct: the bundle has parts, and this script imports" + tail,
		"script f/app/plugin: the bundle has parts, and this script is" + tail,
		"script f/app/via: the bundle has parts, and this script imports" + tail,
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q\nwant %q", got, want)
	}
	// The same folder without parts builds: the rule is the parts'.
	plain := partsConfig(t, bun, files, `plugin: f/app/plugin.ts
roots: [{flow: f/app/notify}, {script: f/app/direct}, {script: f/app/via}]
`)
	if _, err := Build(context.Background(), plain); err != nil {
		t.Errorf("Build without parts: %v", err)
	}
}

// TestBuildPartsRefusesPluginAliases refuses the host plugin's module
// under another name: a symbolic link to it that the other part imports,
// another that it lists as a host-provided module, and a hard link to it
// that is a root script and that a script imports. Each is the module's
// file, so its copy would run the plugin's top level in the other part.
func TestBuildPartsRefusesPluginAliases(t *testing.T) {
	bun := bunPath(t)
	files := maps.Clone(partsFolder)
	files["f/app/plugin.ts"] = partsFolder["f/app/plugin.ts"] + "export async function main() { return 1; }\n"
	files["f/app/uselink.ts"] = "import plugin from \"./linked.ts\";\nexport async function main() { return typeof plugin; }\n"
	files["f/app/usehard.ts"] = "import plugin from \"./hard.ts\";\nexport async function main() { return typeof plugin; }\n"
	cfg := partsConfig(t, bun, files, `plugin: f/app/plugin.ts
parts:
  ingest:
    roots: [{flow: f/app/ingest}]
    host_modules: [f/app/scope.ts]
    plugin_part: ingest
  notify:
    roots: [{flow: f/app/notify}, {script: f/app/uselink}, {script: f/app/usehard}, {script: f/app/hard}]
    host_modules: [f/app/listed.ts]
`)
	app := filepath.Join(cfg.Folder, "f", "app")
	for _, name := range []string{"linked.ts", "listed.ts"} {
		if err := os.Symlink("plugin.ts", filepath.Join(app, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(app, "plugin.ts"), filepath.Join(app, "hard.ts")); err != nil {
		t.Fatal(err)
	}
	_, err := Build(context.Background(), cfg)
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("Build: %v", err)
	}
	var got []string
	for _, p := range be.Problems {
		if p.Kind != ProblemPartPlugin {
			t.Errorf("problem %+v", p)
			continue
		}
		got = append(got, p.Item+": "+p.Message)
	}
	tail := " the host plugin's module f/app/plugin.ts: a part's processes load that module only as its plugin, so move what is shared into a module of its own"
	want := []string{
		"host module f/app/listed.ts: the bundle has parts, and this module is" + tail,
		"script f/app/hard: the bundle has parts, and this script is" + tail,
		"script f/app/usehard: the bundle has parts, and this script imports" + tail,
		"script f/app/uselink: the bundle has parts, and this script imports" + tail,
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q\nwant %q", got, want)
	}
	if _, err := os.Stat(cfg.Out); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused build wrote %s: %v", cfg.Out, err)
	}
}

// TestBuildPartsRefusesPackagedPlugin refuses the host plugin's module
// where it lives under node_modules outside the folder, and esbuild builds
// the copies that import it: a codebase script of the other part that
// imports it, and a host-provided module outside the folder that the other
// part lists and that imports it. Each copy would run the plugin's top
// level in the other part's processes.
func TestBuildPartsRefusesPackagedPlugin(t *testing.T) {
	bun := bunPath(t)
	dir := writeFolder(t, map[string]string{
		"lib/node_modules/demo/hooks.mjs": "globalThis.hooksLoaded = true;\n" +
			"export const tag = \"hooks\";\n" +
			"export default { parts: { ingest: () => ({ onRunEnd: () => [] }) } };\n",
		"lib/helper.ts": "import { tag } from \"./node_modules/demo/hooks.mjs\";\nexport const helper = tag;\n",
		"windmill/wmill.yaml": "defaultTs: bun\nincludes: [\"f/**\"]\ncodebases:\n" +
			"  - relative_path: ../lib\n    includes: [\"f/cb/**\"]\n",
		"windmill/f/cb/plain.ts": "export async function main() { return 1; }\n",
		"windmill/f/cb/use.ts": "import { tag } from \"../../../lib/node_modules/demo/hooks.mjs\";\n" +
			"export async function main() { return tag; }\n",
	})
	cfg := partsConfig(t, bun, nil, `plugin: ../lib/node_modules/demo/hooks.mjs
parts:
  ingest:
    roots: [{script: f/cb/plain}]
    plugin_part: ingest
  notify:
    roots: [{script: f/cb/use}]
    host_modules: [../lib/helper.ts]
`)
	cfg.Folder = filepath.Join(dir, "windmill")
	_, err := Build(context.Background(), cfg)
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("Build: %v", err)
	}
	var got []string
	for _, p := range be.Problems {
		if p.Kind != ProblemPartPlugin {
			t.Errorf("problem %+v", p)
			continue
		}
		got = append(got, p.Item+": "+p.Message)
	}
	tail := " the host plugin's module ../lib/node_modules/demo/hooks.mjs: a part's processes load that module only as its plugin, so move what is shared into a module of its own"
	want := []string{
		"host module ../lib/helper.ts: the bundle has parts, and this copy includes" + tail,
		"script f/cb/use: the bundle has parts, and this copy includes" + tail,
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q\nwant %q", got, want)
	}
	if _, err := os.Stat(cfg.Out); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused build wrote %s: %v", cfg.Out, err)
	}
}
