package bundle

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// codebasePluginFiles reads the synthetic fixture testdata/codebaseplugin,
// by its paths: a sync root windmill/ whose one codebases entry, ../lib,
// selects every script of the folder, with a define and an asset of its
// own; a tsconfig.json above both whose path alias @lib names lib/; in
// lib/ the host-provided module scope.ts, the shared module format.ts,
// which no contract lists, and the host plugin plugin.ts; in the folder
// the codebase step f/app/step, the flows f/app/flow and f/app/idle, and
// the host plugin f/app/hooks.ts, a codebase script with its metadata
// and lock files. Both plugins import f/app/names.ts. Each plugin's around
// wrapper of f/app/flow's step puts a value for the run into scope.ts,
// built from format.ts, the define and the asset, which it reads from the
// working directory.
func codebasePluginFiles(t testing.TB) map[string]string {
	t.Helper()
	root := filepath.Join("testdata", "codebaseplugin")
	files := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// codebasePlugins are the fixture's two host plugins that esbuild builds:
// a codebase script of the folder, and a file of the codebase entry outside
// it, by their key, the file the manifest gives each, their source in the
// fixture and the label their wrapper puts in.
var codebasePlugins = []struct{ key, file, source, label string }{
	{"f/app/hooks.ts", "plugins/f/app/hooks.mjs", "windmill/f/app/hooks.ts", "inside"},
	{"../lib/plugin.ts", "plugins/outside/1/lib/plugin.ts.mjs", "lib/plugin.ts", "outside"},
}

// pluginDriver imports a bundled host plugin and calls its around wrapper
// for one run, as a harness does, then reads the run's value from the
// instance of ../lib/scope.ts that the registry holds.
const pluginDriver = `export async function wrap(module: string, run: string, tag: string) {
  const ns = await import(module);
  let next = false;
  await ns.default.around[0].fn({ run, args: { tag } }, async () => { next = true; });
  const registered = (globalThis as any)[Symbol.for("windmill-lite.hostModules")].get("../lib/scope.ts");
  return { exports: Object.keys(ns).sort(), same: ns.default === ns.plugin, url: ns.url ?? null, next, value: registered.byRun.get(run) ?? null };
}
`

// TestBuildCodebasePlugin builds the fixture with each of its plugins, a
// codebase script and a file outside the folder, for the flow f/app/idle,
// which runs no codebase step. esbuild bundles the plugin into plugins/
// with its codebase entry's settings: the manifest records it with its
// digest, its sources (what its bundle read from the folder, a codebase
// script's own source, metadata and lock, and the file of an asset that
// the entry names by its absolute path in the folder, but no file outside
// the folder), esbuild's version and its entry's assets, and Verify
// accepts the bundle. The module is an ES module that keeps its default
// and plugin exports, and its import.meta.url names the module itself.
// Run with the bundle's copy of the listed module registered, in a working
// directory that holds the assets, its wrapper puts the run's value, made
// with the alias, the define and the asset, into the registered instance.
// The same folder built again gives the same bundle digest; with only the
// plugin's source changed, the module and the bundle digests change and
// every other source keeps its digest.
func TestBuildCodebasePlugin(t *testing.T) {
	bun := bunPath(t)
	for _, pl := range codebasePlugins {
		t.Run(pl.label, func(t *testing.T) {
			contract := "roots: [{flow: f/app/idle}]\nhost_modules: [../lib/scope.ts]\nplugin: " + pl.key + "\n"
			config := func(files map[string]string) Config {
				root := filepath.Join(writeFolder(t, files), "windmill")
				// The second asset names its file by its absolute path, which
				// only the written folder has.
				wmill := filepath.Join(root, "wmill.yaml")
				b, err := os.ReadFile(wmill)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(wmill, []byte(strings.ReplaceAll(string(b), "$ROOT", filepath.ToSlash(root))), 0o644); err != nil {
					t.Fatal(err)
				}
				return Config{
					Folder: root, Contract: []byte(contract), EngineVersion: fixtureEngine,
					Bun: bun, Helper: repoPath(t, "harnesses/bun/build/main.ts"), HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
					Out: filepath.Join(t.TempDir(), "bundle"), Work: t.TempDir(),
				}
			}
			files := codebasePluginFiles(t)
			// A second asset of the entry, named by the absolute path of a file
			// of the folder: that file is a source of the bundle, and the
			// first asset's, outside the folder, is not.
			wmill := strings.Replace(files["windmill/wmill.yaml"], "        to: plugin/mark.txt\n",
				"        to: plugin/mark.txt\n      - from: \"$ROOT/f/app/note.txt\"\n        to: plugin/note.txt\n", 1)
			if wmill == files["windmill/wmill.yaml"] {
				t.Fatal("the fixture's wmill.yaml has no asset to plugin/mark.txt")
			}
			files["windmill/wmill.yaml"] = wmill
			files["windmill/f/app/note.txt"] = "a note of the plugin's entry\n"
			cfg := config(files)
			res := build(t, cfg)
			m := res.Manifest
			if m.Plugin == nil || m.Plugin.Key != pl.key || m.Plugin.File != pl.file {
				t.Fatalf("manifest plugin %+v, want key %s and file %s", m.Plugin, pl.key, pl.file)
			}
			if m.Files[pl.file] == "" {
				t.Errorf("the manifest's files have no digest of %s: %q", pl.file, sortedKeys(m.Files))
			}
			if m.Files["assets/plugin/mark.txt"] == "" || m.Files["assets/plugin/note.txt"] == "" {
				t.Errorf("the bundle lacks the plugin's assets: files %q", sortedKeys(m.Files))
			}
			if m.Sources["f/app/note.txt"] == "" {
				t.Errorf("sources %q lack f/app/note.txt, the source of the plugin's asset in the folder", sortedKeys(m.Sources))
			}
			if m.Bundlers.Esbuild != EsbuildVersion {
				t.Errorf("bundlers %+v, want esbuild %s", m.Bundlers, EsbuildVersion)
			}
			if m.Sources["f/app/names.ts"] == "" {
				t.Errorf("sources %q lack f/app/names.ts, which the plugin's bundle read", sortedKeys(m.Sources))
			}
			if inside := !strings.HasPrefix(pl.key, "../"); inside && (m.Sources[pl.key] == "" || m.Sources["f/app/hooks.script.yaml"] == "" ||
				m.Sources["f/app/hooks.script.lock"] == "") {
				t.Errorf("sources %q lack the plugin's own source %s, its metadata or its lock", sortedKeys(m.Sources), pl.key)
			}
			for p := range m.Sources {
				if strings.HasPrefix(p, "../") {
					t.Errorf("sources hold %s, a file outside the folder", p)
				}
			}
			if _, err := Verify(cfg.Out, VerifyOptions{Digest: res.Digest}); err != nil {
				t.Fatalf("Verify of the built bundle: %v", err)
			}

			driver := filepath.Join(t.TempDir(), "driver.ts")
			if err := os.WriteFile(driver, []byte(pluginDriver), 0o644); err != nil {
				t.Fatal(err)
			}
			copyFile := filepath.Join(cfg.Out, "scripts", "bun", "provided", "outside", "1", "lib", "scope.ts.mjs")
			got := mustRegister(t, runModulesAt(t, bun, filepath.Join(cfg.Out, "assets"), nil, [][2]string{{"../lib/scope.ts", copyFile}},
				[]call{{Module: driver, Export: "wrap", Args: []any{filepath.Join(cfg.Out, filepath.FromSlash(pl.file)), "run-1", "t1"}}}))
			var ran struct {
				URL *string `json:"url"`
			}
			if got[0].Error == nil {
				if err := json.Unmarshal(got[0].Result, &ran); err != nil {
					t.Fatal(err)
				}
			}
			// import.meta.url names the plugin's own module, which an ES
			// module keeps and a CommonJS one would leave empty.
			if ran.URL == nil || !strings.HasSuffix(*ran.URL, "/"+pl.file) {
				t.Errorf("the plugin's import.meta.url is %v, want its module, %s", ran.URL, pl.file)
			}
			want := `{"exports":["default","plugin","url"],"same":true,"url":` + jsonString(deref(ran.URL)) + `,"next":true,"value":"` + pl.label + `:t1:from-define:from-asset"}`
			if got[0].Error != nil || !jsonEqual(t, got[0].Result, json.RawMessage(want)) {
				t.Errorf("the bundled plugin: %s (error %q), want %s", got[0].Result, deref(got[0].Error), want)
			}

			// Another plugin source, another bundle digest. Both builds read
			// the one folder, into fresh outputs: the same folder gives the
			// same digest, and then only the plugin's file changes.
			again := cfg
			again.Out, again.Work = filepath.Join(t.TempDir(), "bundle"), t.TempDir()
			if d := build(t, again).Digest; d != res.Digest {
				t.Fatalf("the same folder built again gave the bundle digest %s, want %s", d, res.Digest)
			}
			changed := strings.Replace(files[pl.source], `label("`+pl.label+`"`, `label("other"`, 1)
			if changed == files[pl.source] {
				t.Fatalf("%s has no label(%q", pl.source, pl.label)
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(cfg.Folder), filepath.FromSlash(pl.source)), []byte(changed), 0o644); err != nil {
				t.Fatal(err)
			}
			second := cfg
			second.Out, second.Work = filepath.Join(t.TempDir(), "bundle"), t.TempDir()
			res2 := build(t, second)
			for p, d := range m.Sources {
				if p != pl.key && res2.Manifest.Sources[p] != d {
					t.Errorf("the second build's source %s changed (%s, was %s); only the plugin's file should", p, res2.Manifest.Sources[p], d)
				}
			}
			if len(res2.Manifest.Sources) != len(m.Sources) {
				t.Errorf("the second build has the sources %q, the first %q", sortedKeys(res2.Manifest.Sources), sortedKeys(m.Sources))
			}
			if res2.Digest == res.Digest || res2.Manifest.Files[pl.file] == m.Files[pl.file] {
				t.Errorf("a changed plugin kept its digests: module %s, bundle %s", res2.Manifest.Files[pl.file], res2.Digest)
			}
		})
	}
}

// TestBuildCodebasePluginExternalListed builds each plugin of the fixture
// with an external rule of its entry that catches its import of the listed
// module ../lib/scope.ts: the alias as written, a wildcard over it, and
// the module's file by its path. The import still resolves to the
// module's shim: run with the bundle's copy of the module registered, the
// plugin's wrapper puts the run's value into the registered instance. A
// plugin that kept the import external would import the module from its
// own file and fail, or reach an instance of its own.
func TestBuildCodebasePluginExternalListed(t *testing.T) {
	bun := bunPath(t)
	driver := filepath.Join(t.TempDir(), "driver.ts")
	if err := os.WriteFile(driver, []byte(pluginDriver), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"@lib/scope", "@lib/sc*", "../lib/scope.ts"} {
		for _, pl := range codebasePlugins {
			t.Run(rule+"/"+pl.label, func(t *testing.T) {
				files := codebasePluginFiles(t)
				wmill := strings.Replace(files["windmill/wmill.yaml"], "    define:\n",
					"    external:\n      - "+jsonString(rule)+"\n    define:\n", 1)
				if wmill == files["windmill/wmill.yaml"] {
					t.Fatal("the fixture's wmill.yaml has no define")
				}
				files["windmill/wmill.yaml"] = wmill
				cfg := Config{
					Folder: filepath.Join(writeFolder(t, files), "windmill"), EngineVersion: fixtureEngine,
					Contract: []byte("roots: [{flow: f/app/idle}]\nhost_modules: [../lib/scope.ts]\nplugin: " + pl.key + "\n"),
					Bun:      bun, Helper: repoPath(t, "harnesses/bun/build/main.ts"), HarnessRuntime: repoPath(t, "harnesses/bun/runtime"),
					Out: filepath.Join(t.TempDir(), "bundle"), Work: t.TempDir(),
				}
				build(t, cfg)
				copyFile := filepath.Join(cfg.Out, "scripts", "bun", "provided", "outside", "1", "lib", "scope.ts.mjs")
				got := mustRegister(t, runModulesAt(t, bun, filepath.Join(cfg.Out, "assets"), nil, [][2]string{{"../lib/scope.ts", copyFile}},
					[]call{{Module: driver, Export: "wrap", Args: []any{filepath.Join(cfg.Out, filepath.FromSlash(pl.file)), "run-1", "t1"}}}))
				var ran struct {
					Value *string `json:"value"`
				}
				if got[0].Error == nil {
					if err := json.Unmarshal(got[0].Result, &ran); err != nil {
						t.Fatal(err)
					}
				}
				want := pl.label + ":t1:from-define:from-asset"
				if got[0].Error != nil || ran.Value == nil || *ran.Value != want {
					t.Errorf("the registered instance holds %v (error %q), want %q", ran.Value, deref(got[0].Error), want)
				}
			})
		}
	}
}

// TestBuildCodebasePluginAssetCollision: the plugin's entry and a codebase
// script's entry that both extract an asset to one path with different
// content collide, as two codebase scripts' entries do. With the same
// content, the bundle holds the one asset, and the files of the folder
// that both entries read it from are both sources.
func TestBuildCodebasePluginAssetCollision(t *testing.T) {
	bun := bunPath(t)
	files := codebasePluginFiles(t)
	// A second codebases entry, for f/cb, whose step extracts its own file
	// to the plugin's asset path.
	files["windmill/wmill.yaml"] = strings.Replace(files["windmill/wmill.yaml"], "codebases:\n",
		"codebases:\n  - relative_path: f/cb\n    includes:\n      - f/cb/**\n    assets:\n      - from: f/cb/mark.txt\n        to: plugin/mark.txt\n", 1)
	files["windmill/f/cb/read.ts"] = "export async function main() { return 1; }\n"
	// The plugin's entry reads its asset from a file of the folder.
	wmill := strings.Replace(files["windmill/wmill.yaml"], "from: ../lib/mark.txt", "from: f/app/mark.txt", 1)
	if wmill == files["windmill/wmill.yaml"] {
		t.Fatal("the fixture's wmill.yaml has no asset from ../lib/mark.txt")
	}
	files["windmill/wmill.yaml"] = wmill
	files["windmill/f/app/mark.txt"] = files["lib/mark.txt"]
	contract := []byte("roots: [{script: f/cb/read}]\nplugin: ../lib/plugin.ts\n")
	for name, c := range map[string]struct {
		mark    string
		problem bool
	}{
		"different": {"another mark\n", true},
		"same":      {files["lib/mark.txt"], false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{
				Folder: filepath.Join(writeFolder(t, withFile(files, "windmill/f/cb/mark.txt", c.mark)), "windmill"), Contract: contract,
				EngineVersion: fixtureEngine, Bun: bun, Helper: repoPath(t, "harnesses/bun/build/main.ts"),
				HarnessRuntime: repoPath(t, "harnesses/bun/runtime"), Out: filepath.Join(t.TempDir(), "bundle"), Work: t.TempDir(),
			}
			res, err := Build(t.Context(), cfg)
			if !c.problem {
				if err != nil {
					t.Fatalf("Build: %v", err)
				}
				if res.Manifest.Files["assets/plugin/mark.txt"] == "" {
					t.Errorf("files %q lack the shared asset", sortedKeys(res.Manifest.Files))
				}
				if res.Manifest.Sources["f/app/mark.txt"] == "" || res.Manifest.Sources["f/cb/mark.txt"] == "" {
					t.Errorf("sources %q lack f/app/mark.txt or f/cb/mark.txt, the files of the shared asset", sortedKeys(res.Manifest.Sources))
				}
				return
			}
			var be *BuildError
			if !errors.As(err, &be) || len(be.Problems) != 1 {
				t.Fatalf("Build: %v", err)
			}
			p := be.Problems[0]
			if p.Item != "plugin ../lib/plugin.ts" || p.Kind != ProblemAssetCollision || !strings.Contains(p.Message, `the asset "plugin/mark.txt" of script f/cb/read`) {
				t.Errorf("problem %+v", p)
			}
		})
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
