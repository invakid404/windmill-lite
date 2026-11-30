package wl

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/invakid404/windmill-lite/internal/bundle"
)

// codebasePluginRoot copies the synthetic fixture of internal/bundle,
// testdata/codebaseplugin, into a new directory and returns its sync root,
// windmill/. Its one codebases entry, ../lib, selects every script of the
// folder, and lib/scope.ts is the host-provided module whose per-run map
// the host plugins fill (internal/bundle's codebasePluginFiles describes
// the rest).
func codebasePluginRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("..", "internal", "bundle", "testdata", "codebaseplugin"))); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "windmill")
}

// codebasePlugins are the fixture's host plugins that esbuild builds, a
// codebase script of the folder and a file of the codebase entry outside
// it, with the label that each one's around wrapper puts in.
var codebasePlugins = []struct{ key, label string }{
	{"f/app/hooks.ts", "inside"},
	{"../lib/plugin.ts", "outside"},
}

// TestBundledCodebasePluginSharesHostModule opens, with no Options.Plugin,
// a bundle whose host contract names a plugin that esbuild builds: a
// codebase script of the folder, or a file of the codebase entry outside
// it. The runtime loads the bundle's plugin, and its around wrapper and the
// codebase step share the instance of the host-provided module
// ../lib/scope.ts in each process. In 16 concurrent runs of f/app/flow,
// each step reads the value that the wrapper put into the module for its
// own run, made with the codebase entry's path alias, define and asset; a
// plugin with a copy of its own of the module would leave the step's
// empty.
func TestBundledCodebasePluginSharesHostModule(t *testing.T) {
	bun := bunOrSkip(t)
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := filepath.Join(repo, "harnesses", "bun", "runtime")
	for _, pl := range codebasePlugins {
		t.Run(pl.label, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "bundle")
			if _, err := bundle.Build(context.Background(), bundle.Config{
				Folder:   codebasePluginRoot(t),
				Contract: []byte("roots: [{flow: f/app/flow}]\nhost_modules: [../lib/scope.ts]\nplugin: " + pl.key + "\n"),
				Bun:      bun, EngineVersion: Version(), Helper: filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
				HarnessRuntime: runtimeDir, Out: out, Work: filepath.Join(t.TempDir(), "work"),
			}); err != nil {
				t.Fatal(err)
			}
			rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			const n = 16
			type result struct {
				Tag  string
				Seen *string
			}
			got := make([]result, n)
			errs := make([]error, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					args, _ := json.Marshal(map[string]string{"tag": fmt.Sprint("run-", i)})
					res, err := rt.Run(context.Background(), "f/app/flow", args, RunOptions{})
					if err == nil && res.Status != StatusSuccess {
						err = fmt.Errorf("status %s: %s", res.Status, res.Result)
					}
					if err == nil {
						err = json.Unmarshal(res.Result, &got[i])
					}
					errs[i] = err
				}()
			}
			wg.Wait()
			ok := 0
			for i := range n {
				want := fmt.Sprintf("%s:run-%d:from-define:from-asset", pl.label, i)
				switch {
				case errs[i] != nil:
					t.Errorf("run %d: %v", i, errs[i])
				case got[i].Seen == nil || *got[i].Seen != want:
					t.Errorf("run %d: the step read %v from the host-provided module, want %q", i, got[i].Seen, want)
				default:
					ok++
				}
			}
			t.Logf("%d of %d runs: the step read its own run's value, which the bundled %s plugin's around wrapper set", ok, n, pl.label)
		})
	}
}
