package wl

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// aroundContextFiles is the synthetic folder of TestAroundNextKeepsInvocation:
// two flows whose one step reports where its module evaluated and where its
// entrypoint ran. Each flow has a script of its own, so each module
// evaluates in the flow's first run.
var aroundContextFiles = map[string]string{
	"wmill.yaml":                   "defaultTs: bun\n",
	"f/ctx/outside.ts":             aroundContextStep,
	"f/ctx/inside.ts":              aroundContextStep,
	"f/ctx/outside.flow/flow.yaml": `{"summary":"t","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/ctx/outside","input_transforms":{}}}]}}`,
	"f/ctx/inside.flow/flow.yaml":  `{"summary":"t","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/ctx/inside","input_transforms":{}}}]}}`,
}

// aroundContextStep returns the WM_FLOW_JOB_ID that its module read when it
// evaluated and the one that its entrypoint reads, whether wl.signal() finds
// an open invocation, and what the plugin's store, which the plugin puts on
// globalThis, holds when the entrypoint runs.
const aroundContextStep = `const atLoad = process.env.WM_FLOW_JOB_ID ?? null;
export async function main() {
  let signal = "open";
  try {
    (globalThis as any).wl.signal();
  } catch {
    signal = "no invocation";
  }
  const store = (globalThis as any)[Symbol.for("wl-test.around-store")];
  return { atLoad, inMain: process.env.WM_FLOW_JOB_ID ?? null, signal, store: store?.getStore() ?? null };
}
`

// aroundContextPlugin wraps the step of f/ctx/outside with a wrapper that
// calls next() from the process scope it captured at load, inside a store
// of its own, and the step of f/ctx/inside with one that calls next() in its
// own context, inside that store.
const aroundContextPlugin = `import { AsyncLocalStorage } from "node:async_hooks";
const store = new AsyncLocalStorage<string>();
(globalThis as any)[Symbol.for("wl-test.around-store")] = store;
const outside = (globalThis as any)[Symbol.for("windmill-lite.processScope")].capture();
export default {
  around: [
    { selector: { flow: "f/ctx/outside", module: "a" }, fn: (_c: unknown, next: () => Promise<unknown>) => outside(() => store.run("set outside", next)) },
    { selector: { flow: "f/ctx/inside", module: "a" }, fn: (_c: unknown, next: () => Promise<unknown>) => store.run("set by the wrapper", next) },
  ],
};
`

// TestAroundNextKeepsInvocation checks that an around wrapper's next() runs
// the step in the context in which the runtime called the wrapper. A wrapper that calls next() from a process scope
// it captured at load still has the step's module evaluate, and its
// entrypoint run, inside the step's invocation: both read the run's
// WM_FLOW_JOB_ID, and wl.signal() finds the invocation; what the wrapper set
// in that foreign scope does not reach the step. A wrapper that calls next()
// in its own context is unchanged: the step also reads the store the wrapper
// set around the call.
func TestAroundNextKeepsInvocation(t *testing.T) {
	bun := bunOrSkip(t)
	out, runtimeDir := buildBunBundle(t, bun, aroundContextFiles)
	plugin := filepath.Join(t.TempDir(), "plugin.ts")
	if err := os.WriteFile(plugin, []byte(aroundContextPlugin), 0o644); err != nil {
		t.Fatal(err)
	}
	// A fresh runtime takes no host plugin, so only a warm one runs wrappers.
	rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Plugin: plugin})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	for _, c := range []struct{ flow, store string }{
		{"f/ctx/outside", ""},
		{"f/ctx/inside", "set by the wrapper"},
	} {
		res, err := rt.Run(context.Background(), c.flow, json.RawMessage(`{}`), RunOptions{})
		if err != nil || res.Status != StatusSuccess {
			t.Fatalf("%s: %+v %v", c.flow, res, err)
		}
		var got struct {
			AtLoad, InMain, Store *string
			Signal                string
		}
		if err := json.Unmarshal(res.Result, &got); err != nil {
			t.Fatalf("%s: %s: %v", c.flow, res.Result, err)
		}
		if got.AtLoad == nil || *got.AtLoad != res.ID || got.InMain == nil || *got.InMain != res.ID || got.Signal != "open" {
			t.Errorf("%s: the step's module read WM_FLOW_JOB_ID %s and its entrypoint %s, wl.signal() found %s; want the run's %q both times and an open invocation",
				c.flow, shown(got.AtLoad), shown(got.InMain), got.Signal, res.ID)
		}
		if want := c.store; (want == "") != (got.Store == nil) || got.Store != nil && *got.Store != want {
			t.Errorf("%s: the step read the wrapper's store %s, want %q", c.flow, shown(got.Store), want)
		}
	}
}
