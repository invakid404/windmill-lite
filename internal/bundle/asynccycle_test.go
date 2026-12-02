package bundle

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
)

// TestTopLevelAwait pins how esbuild 0.28.2 tells a module that awaits at
// its top level: it refuses to emit it as CommonJS. An await inside a
// function is not one, and an import() that is not awaited is not either.
func TestTopLevelAwait(t *testing.T) {
	for src, want := range map[string]bool{
		"await Promise.resolve(); export const a = 1;":       true,
		"export const a = await Promise.resolve(1);":         true,
		"for await (const x of []) {} export {};":            true,
		"if (true) { await 1; } export {};":                  true,
		"const v = await import('./x'); export { v };":       true,
		"async function f() { await 1 } export const a = f;": false,
		"export const a = () => import('./x');":              false,
		"export const a = 1;":                                false,
		"const x = 1; module.exports = x;":                   false,
	} {
		if got := topLevelAwait(src, api.LoaderTS); got != want {
			t.Errorf("topLevelAwait(%q) = %v, want %v", src, got, want)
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
