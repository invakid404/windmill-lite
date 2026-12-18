package wl

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/internal/platform"
)

// partsFiles is a folder whose host contract (partsContract) splits it into
// three parts, with one host plugin of the two parts pull and push, which
// the contract's parts name otherwise:
//
//   - ingest runs f/app/ingest, with the plugin part pull. Its site fetch
//     is provided by pull's provider fetchRecords; its step b reads the
//     host-provided module f/app/ctx.ts, which only ingest lists and which
//     marks its process when it loads. The plugin part pull, when its
//     function runs, records itself, wraps globalThis.fetch and imports
//     f/app/ingest_setup.ts with import(), which marks the process too.
//   - notify runs f/app/notify, with the plugin part push, which records
//     itself and nothing else.
//   - report runs f/app/report, whose site total a Go provider answers,
//     and uses no plugin.
//
// The plugin module's top level records "module" in every process that
// loads it. Each plugin part's around wrapper of the script f/app/probe
// records the plugin part, and each one's onRunEnd warns with its own
// code. The probe, the last step of each flow, returns what its process
// holds, and how many times the process has run it: so a run shows what
// loaded in the process that serves its part.
var partsFiles = map[string]string{
	"wmill.yaml":            "defaultTs: bun\n",
	"f/app/ctx.ts":          "(globalThis as any).wlCtxLoaded = true;\nexport const ctx = { part: \"ingest\" };\n",
	"f/app/read.ts":         "import { ctx } from \"./ctx.ts\";\nexport async function main() {\n  return ctx.part;\n}\n",
	"f/app/ingest_setup.ts": "(globalThis as any).wlIngestSetup = true;\nexport const ready = true;\n",
	"f/app/probe.ts": `export async function main(records: any = null, read: any = null) {
  const g = globalThis as any;
  return {
    runs: (g.wlProbeRuns = (g.wlProbeRuns ?? 0) + 1),
    loads: g.wlPluginLoads ?? [],
    setup: g.wlIngestSetup ?? null,
    ctx: g.wlCtxLoaded ?? false,
    fetch: (globalThis.fetch as any).wlPart ?? null,
    around: g.wlAround ?? null,
    records,
    read,
  };
}
`,
	"f/app/plugin.ts": `const g = globalThis as any;
(g.wlPluginLoads ??= []).push("module");
function around(part: string) {
  return [{ selector: { script: "f/app/probe" }, fn: async (_c: unknown, next: () => Promise<unknown>) => {
    g.wlAround = part;
    await next();
  } }];
}
export default {
  parts: {
    pull: async () => {
      g.wlPluginLoads.push("pull");
      const inner = globalThis.fetch;
      globalThis.fetch = Object.assign((...a: Parameters<typeof fetch>) => inner(...a), { wlPart: "pull" }) as typeof fetch;
      await import("./ingest_setup.ts");
      return {
        around: around("pull"),
        providers: { fetchRecords: () => ({ result: { records: 3 } }) },
        onRunEnd: () => [{ code: "pull_end", message: "the plugin part pull's hook" }],
      };
    },
    push: () => {
      g.wlPluginLoads.push("push");
      return {
        around: around("push"),
        onRunEnd: () => [{ code: "push_end", message: "the plugin part push's hook" }],
      };
    },
  },
};
`,
	"f/app/ingest.flow/flow.yaml": `{"summary":"i","value":{"modules":[` +
		`{"id":"fetch","value":{"type":"script","path":"f/app/remote"}},` +
		`{"id":"b","value":{"type":"script","path":"f/app/read"}},` +
		`{"id":"a","value":{"type":"script","path":"f/app/probe","input_transforms":{` +
		`"records":{"type":"javascript","expr":"results.fetch"},"read":{"type":"javascript","expr":"results.b"}}}}]}}`,
	"f/app/notify.flow/flow.yaml": `{"summary":"n","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/app/probe"}}]}}`,
	"f/app/report.flow/flow.yaml": `{"summary":"r","value":{"modules":[` +
		`{"id":"total","value":{"type":"script","path":"f/app/count"}},` +
		`{"id":"a","value":{"type":"script","path":"f/app/probe","input_transforms":{"records":{"type":"javascript","expr":"results.total"}}}}]}}`,
}

const partsContract = `plugin: f/app/plugin.ts
parts:
  ingest:
    roots: [{flow: f/app/ingest}]
    provided:
      - selector: {flow: f/app/ingest, module: fetch}
        provider: fetchRecords
        mandatory: true
    host_modules: [f/app/ctx.ts]
    plugin_part: pull
  notify:
    roots: [{flow: f/app/notify}]
    plugin_part: push
  report:
    roots: [{flow: f/app/report}]
    provided:
      - selector: {flow: f/app/report, module: total}
        provider: countRecords
        mandatory: true
`

// probe is what f/app/probe returns.
type probe struct {
	Runs    int             `json:"runs"`
	Loads   []string        `json:"loads"`
	Setup   *bool           `json:"setup"`
	Ctx     bool            `json:"ctx"`
	Fetch   *string         `json:"fetch"`
	Around  *string         `json:"around"`
	Records json.RawMessage `json:"records"`
	Read    *string         `json:"read"`
}

// countRecords is the report part's Go provider.
func countRecords(context.Context, Call) (Outcome, bool, error) {
	return Outcome{Result: json.RawMessage(`{"n":7}`)}, true, nil
}

// TestOpenParts opens each part of one bundle in a runtime of its own and
// runs its root. Each part's processes load what the part uses and nothing
// of another part's: ingest's plugin part pull, with its provider, around
// wrapper, fetch wrapper and the module it imports, and its host-provided
// module, run in ingest's process alone; notify's process runs the plugin
// part push alone; and report's process never loads the plugin. A run of
// another part's root is refused as a path that names no root.
func TestOpenParts(t *testing.T) {
	bun := bunOrSkip(t)
	out, runtimeDir := buildContractBundle(t, bun, partsFiles, partsContract)
	str := func(s string) *string { return &s }
	yes := true
	for _, c := range []struct {
		part      string
		flow      string
		providers map[string]Provider
		want      probe
		warnings  []string
		other     string
	}{
		{"ingest", "f/app/ingest", nil,
			probe{Runs: 1, Loads: []string{"module", "pull"}, Setup: &yes, Ctx: true, Fetch: str("pull"), Around: str("pull"), Records: json.RawMessage(`{"records":3}`), Read: str("ingest")},
			[]string{"pull_end"}, "f/app/notify"},
		{"notify", "f/app/notify", nil,
			probe{Runs: 1, Loads: []string{"module", "push"}, Around: str("push"), Records: json.RawMessage("null")},
			[]string{"push_end"}, "f/app/ingest"},
		{"report", "f/app/report", map[string]Provider{"countRecords": countRecords},
			probe{Runs: 1, Loads: []string{}, Records: json.RawMessage(`{"n":7}`)},
			nil, "f/app/notify"},
	} {
		t.Run(c.part, func(t *testing.T) {
			rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Part: c.part, Providers: c.providers})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			res, err := rt.Run(context.Background(), c.flow, json.RawMessage(`{}`), RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != StatusSuccess {
				t.Fatalf("status %s: %s", res.Status, res.Result)
			}
			var got probe
			if err := json.Unmarshal(res.Result, &got); err != nil {
				t.Fatalf("%v: %s", err, res.Result)
			}
			if string(got.Records) == "" {
				got.Records = json.RawMessage("null")
			}
			got.Records = compact(t, got.Records)
			c.want.Records = compact(t, c.want.Records)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("the probe of %s = %s\nwant %+v", c.part, res.Result, c.want)
			}
			var codes []string
			for _, w := range res.Warnings {
				codes = append(codes, w.Code)
			}
			if !slices.Equal(codes, c.warnings) {
				t.Errorf("warnings = %v, want %v", codes, c.warnings)
			}
			info := rt.BuildInfo()
			if info.Part != c.part {
				t.Errorf("BuildInfo().Part = %q", info.Part)
			}
			if slices.Contains(info.Deviations, "D12") != (c.part == "ingest") {
				t.Errorf("BuildInfo().Deviations = %v: only ingest lists a host-provided module", info.Deviations)
			}
			// A root of another part is refused as a path that names no root.
			_, otherErr := rt.Run(context.Background(), c.other, json.RawMessage(`{}`), RunOptions{})
			_, noneErr := rt.Run(context.Background(), "f/app/none", json.RawMessage(`{}`), RunOptions{})
			if otherErr == nil || noneErr == nil || strings.ReplaceAll(otherErr.Error(), c.other, "f/app/none") != noneErr.Error() {
				t.Errorf("a run of %s = %v; a run of f/app/none = %v", c.other, otherErr, noneErr)
			}
		})
	}
}

// compact is a JSON text without insignificant space.
func compact(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestOpenPartRefusals checks every refusal of a part's selection and the
// checks that apply per part: the part a bundle with parts needs, an
// unknown part, a part of a bundle without parts, a plugin part that the
// plugin does not define, a host plugin given beside the part's own, a
// provider both in Options.Providers and the plugin's part, and a
// provider that neither has. A part that uses no plugin takes a host's
// plugin, and a plugin of parts is refused where no part is selected.
func TestOpenPartRefusals(t *testing.T) {
	bun := bunOrSkip(t)
	out, runtimeDir := buildContractBundle(t, bun, partsFiles, partsContract)
	open := func(o Options) error {
		o.Bun, o.HarnessRuntime = bun, runtimeDir
		rt, err := Open(out, o)
		if err == nil {
			rt.Close()
		}
		return err
	}
	for _, c := range []struct {
		name string
		opts Options
		is   error
		want string
	}{
		{"no part", Options{}, ErrPart, "wl: Options.Part: bundle: the bundle has the parts ingest, notify, report, and none is selected"},
		{"an unknown part", Options{Part: "other"}, ErrPart, `wl: Options.Part: bundle: the bundle has no part "other"; its parts are ingest, notify, report`},
		{"a plugin beside the part's", Options{Part: "ingest", Plugin: filepath.Join(t.TempDir(), "p.ts")}, nil,
			"wl: the part ingest uses the bundle's own host plugin, f/app/plugin.ts, and Options.Plugin names another; give one of them"},
		{"a provider in both", Options{Part: "ingest", Providers: map[string]Provider{"fetchRecords": countRecords}}, nil,
			`wl: the provider "fetchRecords" is both in Options.Providers and the host plugin's`},
		{"a provider in neither", Options{Part: "report"}, ErrMissingProvider, `names the provider "countRecords"`},
		{"a fresh part with a plugin", Options{Part: "notify", ModuleState: ModuleStateFresh}, nil, "a host plugin needs warm harness processes"},
	} {
		err := open(c.opts)
		if err == nil || (c.is != nil && !errors.Is(err, c.is)) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Open = %v, want an error containing %q", c.name, err, c.want)
		}
	}
	// A part that uses no plugin of the bundle's takes the host's own, which
	// answers its provider, and runs fresh without one.
	host := filepath.Join(t.TempDir(), "host.ts")
	if err := os.WriteFile(host, []byte(`export default { providers: { countRecords: () => ({ result: { n: 8 } }) } };`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Part: "report", Plugin: host})
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.Run(context.Background(), "f/app/report", json.RawMessage(`{}`), RunOptions{})
	rt.Close()
	if err != nil || res.Status != StatusSuccess || !strings.Contains(string(compact(t, res.Result)), `"records":{"n":8}`) {
		t.Errorf("report with the host's plugin: %+v, %v", res, err)
	}
	// In fresh mode, a step's process of a part without a plugin loads
	// none.
	rt, err = Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Part: "report", ModuleState: ModuleStateFresh, Providers: map[string]Provider{"countRecords": countRecords}})
	if err != nil {
		t.Fatal(err)
	}
	res, err = rt.Run(context.Background(), "f/app/report", json.RawMessage(`{}`), RunOptions{})
	rt.Close()
	if err != nil || res.Status != StatusSuccess || !strings.Contains(string(compact(t, res.Result)), `"loads":[]`) || !strings.Contains(string(compact(t, res.Result)), `"records":{"n":7}`) {
		t.Errorf("report in fresh mode: %+v, %v", res, err)
	}

	// A plugin part that the plugin does not define fails Open, which
	// loads the plugin, naming the plugin's parts.
	missing, missingRuntime := buildContractBundle(t, bun, partsFiles, strings.Replace(partsContract, "plugin_part: push", "plugin_part: summary", 1))
	rt, err = Open(missing, Options{Bun: bun, HarnessRuntime: missingRuntime, Part: "notify", Diagnostics: &strings.Builder{}})
	if err == nil {
		rt.Close()
		t.Error("a plugin part that the plugin does not define opened")
	} else if !strings.Contains(err.Error(), `defines no part "summary"; its parts are pull, push`) {
		t.Errorf("a plugin part that the plugin does not define: %v", err)
	}

	// A bundle without parts refuses a part, and a plugin of parts that no
	// part selects.
	plain, plainRuntime := buildContractBundle(t, bun, partsFiles, "roots: [{flow: f/app/notify}]\n")
	rt, err = Open(plain, Options{Bun: bun, HarnessRuntime: plainRuntime, Part: "notify"})
	if err == nil {
		rt.Close()
	}
	if !errors.Is(err, ErrPart) || !strings.Contains(err.Error(), `wl: Options.Part: bundle: the part "notify" is selected, and the bundle has no parts`) {
		t.Errorf("a part of a bundle without parts: %v", err)
	}
	parted := filepath.Join(t.TempDir(), "parted.ts")
	if err := os.WriteFile(parted, []byte(`export default { parts: { a: () => ({}) } };`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt, err = Open(plain, Options{Bun: bun, HarnessRuntime: plainRuntime, Plugin: parted, Diagnostics: &strings.Builder{}})
	if err == nil {
		rt.Close()
		t.Error("a plugin of parts opened without a part")
	} else if !strings.Contains(err.Error(), "defines the parts a, and none is selected") {
		t.Errorf("a plugin of parts without a part: %v", err)
	}
}

// TestOpenPartRefusesHostWithoutParts: in host mode, a bundle with parts
// is refused, before the handshake and with the host told why, to a host
// that does not serve parts (Host.Parts), as a host SDK of an earlier
// release, which loads the bundle's plugin for any part, does not.
func TestOpenPartRefusesHostWithoutParts(t *testing.T) {
	bun := bunOrSkip(t)
	out, _ := buildContractBundle(t, bun, partsFiles, partsContract)
	want := "wl: the bundle has parts, and the host does not serve bundles with parts (Host.Parts, the host command's -host-parts): use a host SDK that does"
	for _, part := range []string{"report", "notify"} {
		work := t.TempDir()
		_, err, _, w := openHost(t, out, Options{Host: &Host{Workdir: work}, Part: part, EngineVersion: Version()}, work)
		if err == nil || err.Error() != want || w.Reject == nil || !strings.Contains(w.Reject.Message, want) {
			t.Errorf("the part %s for a host without parts: %v, welcome %+v", part, err, w.Reject)
		}
	}
	// A host that serves parts gets past it, to its hello, which names no
	// part here.
	work := t.TempDir()
	_, err, _, _ := openHost(t, out, Options{Host: &Host{Workdir: work, Parts: true}, Part: "report", EngineVersion: Version()}, work)
	if err == nil || !strings.Contains(err.Error(), `bundle_mismatch: the harness serves the part "" of the bundle, and the engine the part "report"`) {
		t.Errorf("the part report for a host with parts: %v", err)
	}
}

// countingBun returns a command that runs bun, and the file in which it
// writes a line each time it starts a harness process (main.ts): a test
// reads it to count the processes that a runtime started.
func countingBun(t *testing.T, bun string) (wrapper, starts string) {
	t.Helper()
	dir := t.TempDir()
	starts = filepath.Join(dir, "starts")
	wrapper = filepath.Join(dir, "bun")
	script := "#!/bin/sh\ncase \"$*\" in *main.ts*) echo start >> '" + starts + "';; esac\nexec '" + bun + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper, starts
}

// started is how many harness processes countingBun's command started.
func started(t *testing.T, starts string) int {
	t.Helper()
	data, err := os.ReadFile(starts)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "start")
}

// TestOpenPartRefusesBeforeStart: Open refuses, before it starts any
// process, Options.Plugin that is the bundle's own plugin for a part that
// uses none of it: by its path, a path through a directory that does not
// exist, which the harness would load clean, a link to it or a copy of its
// bytes. It refuses one that it cannot read, and a part whose program
// file holds another part's program, with the manifest's digests made to
// match, so that the bundle verifies.
func TestOpenPartRefusesBeforeStart(t *testing.T) {
	bun := bunOrSkip(t)
	out, runtimeDir := buildContractBundle(t, bun, partsFiles, partsContract)
	wrapper, starts := countingBun(t, bun)
	own := filepath.Join(out, "plugins", "f", "app", "plugin.mjs")
	link := filepath.Join(t.TempDir(), "plugin.mjs")
	if err := os.Symlink(own, link); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(own)
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "copy.mjs")
	if err := os.WriteFile(copied, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// Not filepath.Join, which would clean it.
	uncleaned := out + "/plugins/f/app/missing/../plugin.mjs"
	for _, plugin := range []string{own, uncleaned, link, copied} {
		rt, err := Open(out, Options{Bun: wrapper, HarnessRuntime: runtimeDir, Part: "report", Plugin: plugin, Providers: map[string]Provider{"countRecords": countRecords}})
		if err == nil {
			rt.Close()
		}
		if err == nil || err.Error() != "wl: Options.Plugin is the bundle's own host plugin, f/app/plugin.ts, which the part report does not use: give a plugin of the host's own" {
			t.Errorf("Options.Plugin %s: %v", plugin, err)
		}
	}
	gone := filepath.Join(t.TempDir(), "gone.mjs")
	rt, err := Open(out, Options{Bun: wrapper, HarnessRuntime: runtimeDir, Part: "report", Plugin: gone, Providers: map[string]Provider{"countRecords": countRecords}})
	if err == nil {
		rt.Close()
	}
	if want := "wl: Options.Plugin " + gone + " cannot be checked against the bundle's own host plugin, which the part report does not use: "; err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("Options.Plugin %s: %v", gone, err)
	}

	// The programs of ingest and notify swapped, and the manifest's
	// digests with them.
	swapped := filepath.Join(t.TempDir(), "swapped")
	if err := os.CopyFS(swapped, os.DirFS(out)); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(swapped, "parts", "ingest", "ir.json"), filepath.Join(swapped, "parts", "notify", "ir.json")
	ingest, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	notify, err := os.ReadFile(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, notify, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, ingest, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(swapped, bundle.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := bundle.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	m.Files["parts/ingest/ir.json"], m.Files["parts/notify/ir.json"] = m.Files["parts/notify/ir.json"], m.Files["parts/ingest/ir.json"]
	if raw, err = m.Canonical(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(swapped, bundle.ManifestFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Verify(swapped, bundle.VerifyOptions{}); err != nil {
		t.Fatalf("the swapped bundle does not verify: %v", err)
	}
	rt, err = Open(swapped, Options{Bun: wrapper, HarnessRuntime: runtimeDir, Part: "ingest"})
	if err == nil {
		rt.Close()
	}
	if err == nil || err.Error() != "wl: bundle: parts/ingest/ir.json is not the program of the part ingest: its contract is not the part's" {
		t.Errorf("a part with another part's program: %v", err)
	}
	if n := started(t, starts); n != 0 {
		t.Errorf("the refused runtimes started %d harness processes", n)
	}
}

// TestOpenPartRefusesRuntimeWithoutParts: a bundle with parts built for,
// and opened with, a harness runtime whose capabilities.json does not
// list parts, as one of an earlier release, is refused before any process
// starts. Such a runtime would load every part's host-provided modules,
// such as ingest's f/app/ctx.ts, in notify's process before its hello.
func TestOpenPartRefusesRuntimeWithoutParts(t *testing.T) {
	bun := bunOrSkip(t)
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(t.TempDir(), "runtime")
	if err := os.CopyFS(old, os.DirFS(filepath.Join(repo, "harnesses", "bun", "runtime"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(old, "capabilities.json")); err != nil {
		t.Fatal(err)
	}
	out := buildContractBundleWith(t, bun, partsFiles, partsContract, old)
	wrapper, starts := countingBun(t, bun)
	for _, part := range []string{"ingest", "notify"} {
		rt, err := Open(out, Options{Bun: wrapper, HarnessRuntime: old, Part: part})
		if err == nil {
			rt.Close()
		}
		want := "wl: the harness runtime " + old + " does not serve bundles with parts: its capabilities.json does not list parts; build the bundle with a harness runtime that does"
		if err == nil || err.Error() != want {
			t.Errorf("part %s: %v", part, err)
		}
	}
	if n := started(t, starts); n != 0 {
		t.Errorf("the refused runtimes started %d harness processes", n)
	}
}

// TestOpenPartsRecycle: a process that the pool recycles is replaced by
// one of the same part, which loads the part's plugin part and modules
// again, and nothing of another part's.
func TestOpenPartsRecycle(t *testing.T) {
	bun := bunOrSkip(t)
	out, runtimeDir := buildContractBundle(t, bun, partsFiles, partsContract)
	// f/app/ingest runs two scripts, so its process trips the trigger at
	// its second, which still runs there, and each run is a new process's.
	rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Part: "ingest", Pool: PoolOptions{Recycle: RecycleTriggers{Modules: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	for i := range 3 {
		res, err := rt.Run(context.Background(), "f/app/ingest", json.RawMessage(`{}`), RunOptions{})
		if err != nil || res.Status != StatusSuccess {
			t.Fatalf("run %d: %+v, %v", i, res, err)
		}
		var got probe
		if err := json.Unmarshal(res.Result, &got); err != nil {
			t.Fatal(err)
		}
		if got.Runs != 1 || !slices.Equal(got.Loads, []string{"module", "pull"}) || got.Around == nil || *got.Around != "pull" || !got.Ctx {
			t.Errorf("run %d: the probe = %s, want a new process's of the part ingest", i, res.Result)
		}
	}
}

// TestPartRootsAndCache: of a part, a run starts only at one of its roots,
// though its program holds a flow that a root calls, which runs inside
// that root's run; a bundle without parts runs such a flow as before. The
// result cache that two parts' runtimes share keeps each part's entries
// apart, and one part's runtimes share theirs.
func TestPartRootsAndCache(t *testing.T) {
	bun := bunOrSkip(t)
	files := map[string]string{
		"wmill.yaml":                 "defaultTs: bun\n",
		"f/app/outer.flow/flow.yaml": `{"summary":"o","value":{"modules":[{"id":"call","value":{"type":"flow","path":"f/app/inner","input_transforms":{}}}]}}`,
		"f/app/inner.flow/flow.yaml": `{"summary":"i","value":{"modules":[{"id":"a","value":{"type":"rawscript","language":"bun",` +
			`"content":"export async function main() { return \"inner\" }","input_transforms":{}}}]}}`,
		"f/app/cached.flow/flow.yaml": `{"summary":"c","value":{"modules":[{"id":"a","cache_ttl":600,"value":{"type":"rawscript","language":"bun",` +
			`"content":"export async function main() { return Math.random() }","input_transforms":{}}}]}}`,
	}
	out, runtimeDir := buildContractBundle(t, bun, files, `parts:
  outer:
    roots: [{flow: f/app/outer}, {flow: f/app/cached}]
  inner:
    roots: [{flow: f/app/inner}, {flow: f/app/cached}]
`)
	cache := &countingCache{ResultCache: platform.NewMemoryResults()}
	run := func(part, flow string) (*Result, error) {
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Part: part, Results: cache})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		return rt.Run(context.Background(), flow, json.RawMessage(`{}`), RunOptions{})
	}
	res, err := run("outer", "f/app/outer")
	if err != nil || res.Status != StatusSuccess || string(res.Result) != `"inner"` {
		t.Errorf("outer's root, which calls f/app/inner: %+v, %v", res, err)
	}
	_, innerErr := run("outer", "f/app/inner")
	_, noneErr := run("outer", "f/app/none")
	if innerErr == nil || noneErr == nil || strings.ReplaceAll(innerErr.Error(), "f/app/inner", "f/app/none") != noneErr.Error() {
		t.Errorf("a run of f/app/inner in the part outer: %v; of f/app/none: %v", innerErr, noneErr)
	}
	plain, plainRuntime := buildContractBundle(t, bun, files, "roots: [{flow: f/app/outer}]\n")
	rt, err := Open(plain, Options{Bun: bun, HarnessRuntime: plainRuntime})
	if err != nil {
		t.Fatal(err)
	}
	res, err = rt.Run(context.Background(), "f/app/inner", json.RawMessage(`{}`), RunOptions{})
	rt.Close()
	if err != nil || res.Status != StatusSuccess {
		t.Errorf("f/app/inner of a bundle without parts: %+v, %v", res, err)
	}

	var results []string
	for _, part := range []string{"outer", "inner", "outer"} {
		res, err := run(part, "f/app/cached")
		if err != nil || res.Status != StatusSuccess {
			t.Fatalf("%s: %+v, %v", part, res, err)
		}
		results = append(results, string(res.Result))
	}
	if results[0] == results[1] || results[0] != results[2] || cache.puts != 2 {
		t.Errorf("results %q with %d stores: want inner's own result, and outer's from the cache", results, cache.puts)
	}
}
