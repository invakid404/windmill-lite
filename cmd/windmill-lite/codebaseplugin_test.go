package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/invakid404/windmill-lite/internal/bundle"
)

// codebasePluginFixture copies the synthetic fixture of internal/bundle,
// testdata/codebaseplugin, into a new directory and returns that directory.
// Its sync root is windmill/, whose one codebases entry, ../lib, selects
// every script of the folder. lib/scope.ts is the host-provided module
// whose per-run map the host plugins fill, f/app/hooks.ts (a codebase
// script) and ../lib/plugin.ts (a file outside the folder) are the
// plugins, and the codebase step of f/app/flow returns what it reads from
// that map for its run.
func codebasePluginFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("..", "..", "internal", "bundle", "testdata", "codebaseplugin"))); err != nil {
		t.Fatal(err)
	}
	return dir
}

// codebasePlugins are the fixture's host plugins that esbuild builds, with
// the label that each one's around wrapper puts in.
var codebasePlugins = []struct{ key, label string }{
	{"f/app/hooks.ts", "inside"},
	{"../lib/plugin.ts", "outside"},
}

// codebasePluginContract is the host contract of the fixture's flow, with
// the plugin key.
func codebasePluginContract(key string) string {
	return "roots: [{flow: f/app/flow}]\nhost_modules: [../lib/scope.ts]\nplugin: " + key + "\n"
}

// TestRunCodebasePlugin builds the fixture with each of its plugins that
// esbuild builds, a codebase script and a file outside the folder, and
// runs its flow as the command line does. The step returns the value that
// the bundle's plugin put into the host-provided module for the run, made
// with the codebase entry's path alias, define and asset: the plugin's
// hooks ran, and shared the step's instance of the module.
func TestRunCodebasePlugin(t *testing.T) {
	bun := bunForTest(t)
	helper := filepath.Join("..", "..", "harnesses", "bun", "build", "main.ts")
	runtime := filepath.Join("..", "..", "harnesses", "bun", "runtime")
	for _, pl := range codebasePlugins {
		t.Run(pl.label, func(t *testing.T) {
			dir := codebasePluginFixture(t)
			contract := filepath.Join(t.TempDir(), "contract.yaml")
			if err := os.WriteFile(contract, []byte(codebasePluginContract(pl.key)), 0o644); err != nil {
				t.Fatal(err)
			}
			b := filepath.Join(t.TempDir(), "b.wlb")
			var stdout, stderr bytes.Buffer
			if code := run([]string{"build", filepath.Join(dir, "windmill"), "-o", b, "-contract", contract, "-bun", bun, "-helper", helper}, &stdout, &stderr); code != 0 {
				t.Fatalf("build exit code %d: %s", code, stderr.String())
			}
			stdout.Reset()
			stderr.Reset()
			code := run([]string{"run", "f/app/flow", "--bundle", b, "--args", `{"tag":"cli"}`, "-bun", bun, "-harness-runtime", runtime}, &stdout, &stderr)
			var out runOutput
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || code != 0 {
				t.Fatalf("exit code %d, stdout %s, stderr %s", code, stdout.String(), stderr.String())
			}
			want := fmt.Sprintf(`{"tag":"cli","seen":"%s:cli:from-define:from-asset"}`, pl.label)
			if ok, err := jsonEqualText(out.Result, []byte(want)); out.Status != "success" || err != nil || !ok {
				t.Fatalf("%s %s, want success with %s", out.Status, out.Result, want)
			}
		})
	}
}

// TestHostBundledCodebasePlugin runs in host mode, through the Bun host
// SDK's connect() with no plugin option, a bundle whose plugin esbuild
// built: a codebase script, or a file outside the folder. The host gives
// its own instance of the host-provided module ../lib/scope.ts, and
// connect() loads the bundle's plugin. In 16 concurrent runs, the
// plugin's around wrapper puts the run's value into the module, the step
// reads it, and the host's own code reads it from its instance: one
// instance in the host, the plugin and the step.
func TestHostBundledCodebasePlugin(t *testing.T) {
	bun := bunForTest(t)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, pl := range codebasePlugins {
		t.Run(pl.label, func(t *testing.T) {
			dir := codebasePluginFixture(t)
			out := filepath.Join(t.TempDir(), "bundle")
			if _, err := bundle.Build(context.Background(), bundle.Config{
				Folder: filepath.Join(dir, "windmill"), Contract: []byte(codebasePluginContract(pl.key)),
				EngineVersion: resolveVersion(), Bun: bun, Helper: filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
				HarnessRuntime: filepath.Join(repo, "harnesses", "bun", "runtime"), Out: out, Work: filepath.Join(t.TempDir(), "work"),
			}); err != nil {
				t.Fatal(err)
			}
			var report []struct {
				Status string
				Result struct {
					Tag  string
					Seen *string
				}
				Host *string
			}
			runPluginHost(t, bun, &report, "WL_SCENARIO=host-module", "WL_BUNDLE="+out, "WL_SCOPE="+filepath.Join(dir, "lib", "scope.ts"))
			if len(report) != 16 {
				t.Fatalf("%d runs reported, want 16", len(report))
			}
			for i, r := range report {
				want := fmt.Sprintf("%s:run-%d:from-define:from-asset", pl.label, i)
				if r.Status != "success" || r.Result.Tag != fmt.Sprint("run-", i) || r.Result.Seen == nil || *r.Result.Seen != want || r.Host == nil || *r.Host != want {
					t.Errorf("run %d: status %s, tag %s, the step read %v and the host %v, want %q in both", i, r.Status, r.Result.Tag, r.Result.Seen, r.Host, want)
				}
			}
		})
	}
}
