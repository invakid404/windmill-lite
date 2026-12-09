package wl

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// slowLoadFiles is a folder whose host-provided module f/hello/slow.ts
// waits 1.5 s at its top level, so a harness process, which loads the
// bundle's copy of the module before it says hello, says hello no sooner
// than that after its start. The flow f/hello/flow runs one step that
// imports the module and returns what it exports.
var slowLoadFiles = map[string]string{
	"wmill.yaml":      "defaultTs: bun\n",
	"f/hello/slow.ts": "await Bun.sleep(1500);\nexport const loaded = \"slow module loaded\";\n",
	"f/hello/step.ts": `import { loaded } from "./slow.ts";
export async function main() {
  return loaded;
}
`,
	"f/hello/flow.flow/flow.yaml": `{"summary":"h","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/hello/step","input_transforms":{}}}]}}`,
}

const slowLoadContract = "roots: [{flow: f/hello/flow}]\nhost_modules: [f/hello/slow.ts]\n"

// TestHarnessHelloTimeout runs the bundle of slowLoadFiles. With
// Options.HarnessHelloTimeout shorter than the module's load, the start of
// a harness process fails with the error that names the setting: in a warm
// runtime, the pool's warm start fails Open; in a fresh runtime, the run
// fails before its step reaches a process. With a bound longer than the
// load, the process starts and the run succeeds, in both module states.
func TestHarnessHelloTimeout(t *testing.T) {
	bun := bunOrSkip(t)
	out, runtimeDir := buildContractBundle(t, bun, slowLoadFiles, slowLoadContract)
	const short, long = 300 * time.Millisecond, time.Minute
	const refusal = "harness sent no hello within 300ms; Options.HarnessHelloTimeout raises this bound"
	succeeds := func(t *testing.T, rt *Runtime) {
		t.Helper()
		res, err := rt.Run(context.Background(), "f/hello/flow", nil, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != StatusSuccess || string(res.Result) != `"slow module loaded"` {
			t.Fatalf("the run: %s %s, want success with the module's export", res.Status, res.Result)
		}
	}

	t.Run("warm, too short", func(t *testing.T) {
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, HarnessHelloTimeout: short, Pool: PoolOptions{WarmStart: true}})
		if err == nil {
			rt.Close()
			t.Fatal("Open succeeded with a warm start whose process cannot say hello in time")
		}
		if !strings.Contains(err.Error(), refusal) {
			t.Fatalf("Open: %v; want %q", err, refusal)
		}
	})
	t.Run("warm, long enough", func(t *testing.T) {
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, HarnessHelloTimeout: long, Pool: PoolOptions{WarmStart: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		succeeds(t, rt)
	})
	t.Run("fresh, too short", func(t *testing.T) {
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, ModuleState: ModuleStateFresh, HarnessHelloTimeout: short})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		res, err := rt.Run(context.Background(), "f/hello/flow", nil, RunOptions{})
		text := fmt.Sprint(err)
		if res != nil {
			text += " " + string(res.Result)
		}
		if res != nil && res.Status == StatusSuccess || !strings.Contains(text, refusal) {
			t.Fatalf("the run: %+v, %v; want it to fail with %q", res, err, refusal)
		}
		if res != nil && res.Started {
			t.Error("the step reached a harness process")
		}
	})
	t.Run("fresh, long enough", func(t *testing.T) {
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, ModuleState: ModuleStateFresh, HarnessHelloTimeout: long})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		succeeds(t, rt)
	})
}

// TestHarnessHelloTimeoutPlugin opens the bundle of slowLoadFiles with a
// host plugin, whose declaration Open reads from the pool's first harness
// process, which it starts. With Options.HarnessHelloTimeout shorter than
// the module's load, Open fails with the error that names the setting.
// With a bound of a minute and a plugin that waits 9 s at its top level,
// the process says hello later than DefaultHarnessHelloTimeout, about
// 10.5 s after its start, and Open still succeeds: the setting alone
// bounds that start. That case takes about 11 s.
func TestHarnessHelloTimeoutPlugin(t *testing.T) {
	bun := bunOrSkip(t)
	out, runtimeDir := buildContractBundle(t, bun, slowLoadFiles, slowLoadContract)
	plugin := func(t *testing.T, src string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "plugin.ts")
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("too short", func(t *testing.T) {
		const refusal = "harness sent no hello within 300ms; Options.HarnessHelloTimeout raises this bound"
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Plugin: plugin(t, "export default {};\n"), HarnessHelloTimeout: 300 * time.Millisecond})
		if err == nil {
			rt.Close()
			t.Fatal("Open succeeded with a host plugin whose process cannot say hello in time")
		}
		if !strings.Contains(err.Error(), refusal) {
			t.Fatalf("Open: %v; want %q", err, refusal)
		}
	})
	t.Run("later than the default bound", func(t *testing.T) {
		start := time.Now()
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Plugin: plugin(t, "await Bun.sleep(9000);\nexport default {};\n"), HarnessHelloTimeout: time.Minute})
		took := time.Since(start)
		if err != nil {
			t.Fatalf("Open, after %s: %v", took, err)
		}
		defer rt.Close()
		if took <= DefaultHarnessHelloTimeout {
			t.Fatalf("Open took %s, no longer than DefaultHarnessHelloTimeout: the case needs a later hello", took)
		}
		t.Logf("Open took %s", took)
		res, err := rt.Run(context.Background(), "f/hello/flow", nil, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != StatusSuccess || string(res.Result) != `"slow module loaded"` {
			t.Fatalf("the run: %s %s, want success with the module's export", res.Status, res.Result)
		}
	})
}

// TestHarnessHelloTimeoutSettings checks the setting without Bun: zero is
// DefaultHarnessHelloTimeout, 10 s, and any other bound is itself; the
// wait for a host plugin's first process is the bound plus
// pluginStartGrace, and the longest time.Duration for a bound too large to
// add to; Open refuses a negative bound, and host mode, which spawns no
// harness process, refuses any bound.
func TestHarnessHelloTimeoutSettings(t *testing.T) {
	if DefaultHarnessHelloTimeout != 10*time.Second {
		t.Errorf("DefaultHarnessHelloTimeout is %s, want 10s", DefaultHarnessHelloTimeout)
	}
	for _, c := range []struct{ set, want time.Duration }{
		{0, DefaultHarnessHelloTimeout},
		{90 * time.Second, 90 * time.Second},
		{time.Millisecond, time.Millisecond},
	} {
		if got := harnessHelloTimeout(Options{HarnessHelloTimeout: c.set}); got != c.want {
			t.Errorf("HarnessHelloTimeout %s: the bound is %s, want %s", c.set, got, c.want)
		}
	}
	for _, c := range []struct{ set, want time.Duration }{
		{0, DefaultHarnessHelloTimeout + pluginStartGrace},
		{90 * time.Second, 90*time.Second + pluginStartGrace},
		{math.MaxInt64 - pluginStartGrace, math.MaxInt64},
		{math.MaxInt64 - pluginStartGrace + 1, math.MaxInt64},
		{math.MaxInt64, math.MaxInt64},
	} {
		if got := pluginStartWait(Options{HarnessHelloTimeout: c.set}); got != c.want {
			t.Errorf("HarnessHelloTimeout %s: the wait for a host plugin's first process is %s, want %s", c.set, got, c.want)
		}
	}

	dir := writeTestBundle(t, "test-engine", nil, nil)
	if _, err := Open(dir, Options{EngineVersion: "test-engine", HarnessHelloTimeout: -time.Second}); err == nil ||
		err.Error() != "wl: Options.HarnessHelloTimeout is -1s: a bound is not negative" {
		t.Errorf("a negative bound: %v; want it refused", err)
	}
	work := t.TempDir()
	_, err, _, w := openHost(t, dir, Options{Host: &Host{Workdir: work}, HarnessHelloTimeout: time.Minute}, work)
	const hostText = "wl: host mode spawns no harness process, since the host is its one harness process: Options.HarnessHelloTimeout must be zero"
	if err == nil || err.Error() != hostText || w.Reject == nil {
		t.Errorf("host mode with a bound: %v, welcome %+v; want %q", err, w, hostText)
	}
}
