package bundle

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
)

// TestAsyncInits pins the form of esbuild 0.28.2's wrapped modules that
// asyncInits reads, on a real build shaped as a group's module (an entry
// that reaches each module through an import()): which modules it makes
// async. An await in dead code still makes its module async, as does a
// static import of an async module; a name with a colon or a quote is read
// as the metafile names the module. A future esbuild that prints wrappers
// otherwise fails here, not in a harness that waits for itself.
func TestAsyncInits(t *testing.T) {
	files := map[string]string{
		"lib/plain.ts":   "export const plain = 1;\n",
		"lib/iffalse.ts": "if (false) { await Promise.resolve(); }\nexport const v = 1;\n",
		"lib/and.ts":     "export const v = false && await 1;\n",
		"lib/env.ts":     "if (\"production\" !== \"production\") { await import('./plain.ts'); }\nexport const v = 1;\n",
		"lib/sl:ow.ts":   "export const v = await Promise.resolve(1);\n",
		"lib/imports.ts": "import { v } from './sl:ow.ts';\nexport const w = v;\n",
		"lib/f\"q.ts":    "export const q = 1;\n",
		"lib/uses.ts":    "import { q } from './f\"q.ts';\nexport const u = q;\n",
	}
	root := writeFolder(t, files)
	var entry strings.Builder
	for i, f := range []string{"plain", "iffalse", "and", "env", "imports", "uses"} {
		fmt.Fprintf(&entry, "export const m%d = () => import(\"./lib/%s.ts\");\n", i, f)
	}
	r := api.Build(api.BuildOptions{
		Stdin:         &api.StdinOptions{Contents: entry.String(), ResolveDir: root, Loader: api.LoaderJS},
		AbsWorkingDir: root, Bundle: true, Platform: api.PlatformNode, Format: api.FormatESModule, Target: api.ESNext,
		Outdir: "/", Write: false, Metafile: true, LogLevel: api.LogLevelSilent,
	})
	if len(r.Errors) > 0 {
		t.Fatal(esbuildMessages(r.Errors))
	}
	got, ok := asyncInits(r.OutputFiles[0].Contents)
	if !ok {
		t.Fatalf("asyncInits could not read the output:\n%s", r.OutputFiles[0].Contents)
	}
	want := map[string]bool{
		"lib/plain.ts": false, "lib/iffalse.ts": true, "lib/and.ts": true, "lib/env.ts": true,
		"lib/sl:ow.ts": true, "lib/imports.ts": true, "lib/f\"q.ts": false, "lib/uses.ts": false,
	}
	if !maps.Equal(got, want) {
		t.Errorf("asyncInits = %v, want %v\n%s", got, want, r.OutputFiles[0].Contents)
	}
	var mf struct {
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if err := json.Unmarshal([]byte(r.Metafile), &mf); err != nil {
		t.Fatal(err)
	}
	for n := range got {
		if _, ok := mf.Inputs[n]; !ok {
			t.Errorf("the wrapper %q names no input of the metafile %q", n, slices.Sorted(maps.Keys(mf.Inputs)))
		}
	}
	// It fails closed on the form: a call of the helper that it does not
	// match, a second definition of a helper, and a name that two wrappers
	// give.
	def := "var __esm = (fn, res, err) => function __init() {};\n"
	for what, text := range map[string]string{
		"a wrapper of another form": def + "var init_x = __esm({ async [\"x\"]() {} });\n",
		"two helpers":               def + "var __esm2 = (fn, res, err) => function __init() {};\n",
		"a name twice":              def + "var init_x = __esm({\n  \"x.ts\"() {}\n});\nvar init_y = __esm({\n  async \"x.ts\"() {}\n});\n",
	} {
		if _, ok := asyncInits([]byte(text)); ok {
			t.Errorf("asyncInits read %s", what)
		}
	}
	// A module that refers to a global __esm makes esbuild name its helper
	// __esm2; the wrappers are read under that name.
	files["lib/global.ts"] = "export const g = typeof __esm;\n"
	root = writeFolder(t, files)
	r = api.Build(api.BuildOptions{
		Stdin:         &api.StdinOptions{Contents: entry.String() + "export const mg = () => import(\"./lib/global.ts\");\n", ResolveDir: root, Loader: api.LoaderJS},
		AbsWorkingDir: root, Bundle: true, Platform: api.PlatformNode, Format: api.FormatESModule, Target: api.ESNext,
		Outdir: "/", Write: false, Metafile: true, LogLevel: api.LogLevelSilent,
	})
	if len(r.Errors) > 0 {
		t.Fatal(esbuildMessages(r.Errors))
	}
	if !bytes.Contains(r.OutputFiles[0].Contents, []byte("var __esm2 = (fn, res")) {
		t.Fatalf("esbuild no longer renames its helper:\n%s", r.OutputFiles[0].Contents)
	}
	got, ok = asyncInits(r.OutputFiles[0].Contents)
	want["lib/global.ts"] = false
	if !ok || !maps.Equal(got, want) {
		t.Errorf("with the helper renamed: asyncInits = %v, %v; want %v", got, ok, want)
	}
	for in, want := range map[string]string{`a\"b`: `a"b`, `\x41\u0042\u{43}`: "ABC", `c\\d`: `c\d`, `\'`: "'"} {
		if got, err := jsUnquote(in); err != nil || got != want {
			t.Errorf("jsUnquote(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// TestAsyncFormats pins what asyncCycles assumes of the metafile's format:
// esbuild 0.28.2 gives the format "esm" to every file that it can make
// async, so a file of the format "cjs" or of none, which asyncCycles never
// counts as doubt, is never async. Each file is reached both by an
// import(), as a group's module reaches its modules, and by an import
// statement: one that awaits only at its top level, in dead code, in a
// for await or an await using, whatever its extension (.cjs and .cts
// included), with module.exports, and a .js file of a package of the type
// commonjs, is "esm" and async, as is one that only a require() reaches.
// JSON, text, a plain script and CommonJS are not, nor CommonJS that
// requires an async file, whose function it calls without waiting.
func TestAsyncFormats(t *testing.T) {
	files := map[string]string{
		"lib/tla-only.ts":    "await Promise.resolve();\n",
		"lib/tla-dead.ts":    "if (false) { await 1; }\n",
		"lib/for-await.ts":   "for await (const x of []) {}\n",
		"lib/await-using.ts": "await using r = null;\n",
		"lib/tla.mjs":        "globalThis.q = await 1;\n",
		"lib/tla.mts":        "globalThis.q = await 1;\n",
		"lib/tla.cjs":        "globalThis.q = await 1;\n",
		"lib/tla.cts":        "globalThis.q = await 1;\n",
		"lib/exports-tla.js": "module.exports = await 1;\n",
		"lib/plain.mjs":      "globalThis.q = 1;\n",
		"lib/data.json":      "{\"v\": 1}\n",
		"lib/text.txt":       "text\n",
		"lib/plain.js":       "globalThis.p = 1;\n",
		"lib/cjs.js":         "module.exports = 1;\n",
		"lib/requires.js":    "module.exports = require('./tla-only.ts');\n",
		// Reached only by the require() of requires-only.js.
		"lib/only-required.ts": "await Promise.resolve();\nexport const r = 1;\n",
		"lib/requires-only.js": "module.exports = require('./only-required.ts');\n",
		// A .js file of a package of the type commonjs.
		"lib/commonjs/package.json": "{\"type\": \"commonjs\"}\n",
		"lib/commonjs/tla.js":       "globalThis.c = await 1;\n",
	}
	async := map[string]bool{
		"lib/tla-only.ts": true, "lib/tla-dead.ts": true, "lib/for-await.ts": true, "lib/await-using.ts": true,
		"lib/tla.mjs": true, "lib/tla.mts": true, "lib/tla.cjs": true, "lib/tla.cts": true, "lib/exports-tla.js": true,
		"lib/only-required.ts": true, "lib/commonjs/tla.js": true,
	}
	formats := map[string]string{
		"lib/plain.mjs": "esm", "lib/data.json": "", "lib/text.txt": "", "lib/plain.js": "", "lib/cjs.js": "cjs", "lib/requires.js": "cjs",
		"lib/requires-only.js": "cjs",
	}
	root := writeFolder(t, files)
	names := slices.Sorted(maps.Keys(async))
	names = slices.AppendSeq(names, maps.Keys(formats))
	slices.Sort(names)
	var lazy, static strings.Builder
	for i, n := range names {
		if n == "lib/only-required.ts" {
			continue
		}
		fmt.Fprintf(&lazy, "export const m%d = () => import(\"./%s\");\n", i, n)
		fmt.Fprintf(&static, "import \"./%s\";\n", strings.TrimPrefix(n, "lib/"))
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "all.ts"), []byte(static.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	for how, entry := range map[string]string{"import()": lazy.String(), "import": "export const all = () => import(\"./lib/all.ts\");\n"} {
		r := api.Build(api.BuildOptions{
			Stdin:         &api.StdinOptions{Contents: entry, ResolveDir: root, Loader: api.LoaderJS},
			AbsWorkingDir: root, Bundle: true, Platform: api.PlatformNode, Format: api.FormatESModule, Target: api.ESNext,
			Outdir: "/", Write: false, Metafile: true, LogLevel: api.LogLevelSilent, Loader: map[string]api.Loader{".txt": api.LoaderText},
		})
		if len(r.Errors) > 0 {
			t.Fatalf("%s: %s", how, esbuildMessages(r.Errors))
		}
		gr, err := readCycleGraph(root, json.RawMessage(r.Metafile))
		if err != nil {
			t.Fatal(err)
		}
		inits, ok := asyncInits(r.OutputFiles[0].Contents)
		if !ok {
			t.Fatalf("%s: asyncInits could not read the output:\n%s", how, r.OutputFiles[0].Contents)
		}
		for _, n := range names {
			f := gr.inputs[n].Format
			switch {
			case inits[n] != async[n]:
				t.Errorf("%s: %s: async %v, want %v", how, n, inits[n], async[n])
			case async[n] && f != "esm":
				t.Errorf("%s: %s is async, of the format %q", how, n, f)
			case !async[n] && f != formats[n]:
				t.Errorf("%s: %s: format %q, want %q", how, n, f, formats[n])
			}
		}
	}
}

// TestComponents checks the strongly connected components that
// asyncCycles reads cycles from: a cycle, a file that imports itself, and
// files on no cycle.
func TestComponents(t *testing.T) {
	edges := map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"b", "d"}, "d": {"d"}, "e": {"a"}}
	got := components([]string{"a", "b", "c", "d", "e"}, edges)
	var cycles [][]string
	for _, c := range got {
		if len(c) > 1 || slices.Contains(edges[c[0]], c[0]) {
			cycles = append(cycles, c)
		}
	}
	slices.SortFunc(cycles, func(x, y []string) int { return slices.Compare(x, y) })
	if want := [][]string{{"b", "c"}, {"d"}}; !slices.EqualFunc(cycles, want, slices.Equal) {
		t.Errorf("cycles %q, want %q", cycles, want)
	}
	if c := closure([]string{"e"}, edges); !slices.Equal(c, []string{"e", "a", "b", "c", "d"}) {
		t.Errorf("closure %q", c)
	}
}

// TestReadCycleGraph pins how esbuild 0.28.2 records the imports that the
// group's module holds, and how readCycleGraph reads them: an inject
// file's import, which esbuild marks external and names by its absolute
// path, in every module; the env rewrite's support module, injected from a
// plugin's namespace, which it names without the namespace; an import()
// that a plugin resolves into its namespace and that module's import of
// another there (a late shim and its CommonJS module); a require() of an
// ES module; and a TypeScript import that the module never uses, which
// esbuild elides and names by its specifier, and which adds no edge.
func TestReadCycleGraph(t *testing.T) {
	root := writeFolder(t, map[string]string{
		"lib/inj.ts": "export const injected = 'I';\n",
		"lib/x.ts": "import { y } from './y.ts';\ndeclare const injected: string;\nexport const xy = () => 'x' + y + injected;\n" +
			"export const lz = () => import('./z.ts');\nconst e = require('./e.ts');\nexport const ev = e.e;\n",
		"lib/y.ts": "import { xy } from './x.ts';\nexport const y = 'y';\n",
		"lib/z.ts": "export const z = 1;\n",
		"lib/e.ts": "export const e = 2;\n",
	})
	plugin := api.Plugin{Name: "test", Setup: func(b api.PluginBuild) {
		b.OnResolve(api.OnResolveOptions{Filter: `^windmill-lite:env$`}, func(api.OnResolveArgs) (api.OnResolveResult, error) {
			return api.OnResolveResult{Path: "env-x.mjs", Namespace: pluginNamespace}, nil
		})
		b.OnResolve(api.OnResolveOptions{Filter: `^\./z\.ts$`}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			if a.Kind != api.ResolveJSDynamicImport {
				return api.OnResolveResult{}, nil
			}
			return api.OnResolveResult{Path: "late-import/z", Namespace: pluginNamespace}, nil
		})
		b.OnResolve(api.OnResolveOptions{Filter: `^windmill-lite:late/`}, func(api.OnResolveArgs) (api.OnResolveResult, error) {
			return api.OnResolveResult{Path: "late/z", Namespace: pluginNamespace}, nil
		})
		b.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: pluginNamespace}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			text := "globalThis.__env = 1;\n"
			switch {
			case strings.HasPrefix(a.Path, "late-import/"):
				text = "export { z } from \"windmill-lite:late/z\";\n"
			case strings.HasPrefix(a.Path, "late/"):
				text = "Object.defineProperty(exports, \"z\", { get: () => 1 });\n"
			}
			return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
		})
	}}
	r := api.Build(api.BuildOptions{
		Stdin:         &api.StdinOptions{Contents: "export const m0 = () => import(\"./lib/x.ts\");\n", ResolveDir: root, Loader: api.LoaderJS},
		AbsWorkingDir: root, Bundle: true, Platform: api.PlatformNode, Format: api.FormatESModule, Target: api.ESNext,
		Outdir: "/", Write: false, Metafile: true, LogLevel: api.LogLevelSilent,
		Inject: []string{"windmill-lite:env", "lib/inj.ts"}, Plugins: []api.Plugin{plugin},
	})
	if len(r.Errors) > 0 {
		t.Fatal(esbuildMessages(r.Errors))
	}
	g, err := readCycleGraph(root, json.RawMessage(r.Metafile))
	if err != nil {
		t.Fatal(err)
	}
	env := pluginNamespace + ":env-x.mjs"
	for _, w := range []struct {
		from, to string
		static   bool
	}{
		{"lib/x.ts", "lib/y.ts", true},
		{"lib/x.ts", "lib/inj.ts", true},
		{"lib/y.ts", "lib/inj.ts", true},
		{"lib/x.ts", env, true},
		{"<stdin>", "lib/inj.ts", true},
		{"<stdin>", "lib/x.ts", false},
		{"lib/x.ts", pluginNamespace + ":late-import/z", false},
		{pluginNamespace + ":late-import/z", pluginNamespace + ":late/z", true},
		{"lib/x.ts", "lib/e.ts", false},
	} {
		if !slices.Contains(g.edges[w.from], w.to) || slices.Contains(g.static[w.from], w.to) != w.static {
			t.Errorf("%s → %s: edges %q, static %q; want an edge, static %v", w.from, w.to, g.edges[w.from], g.static[w.from], w.static)
		}
	}
	// y never uses its import of x: esbuild elides it.
	if slices.Contains(g.edges["lib/y.ts"], "lib/x.ts") {
		t.Errorf("y's elided import of x is an edge: %q", g.edges["lib/y.ts"])
	}
}
