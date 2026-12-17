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
)

// partsFiles is a folder whose host contract (partsContract) splits it into
// three parts, with one host plugin of two parts:
//
//   - ingest runs f/app/ingest. Its site fetch is provided by the plugin
//     part ingest's provider fetchRecords; its step b reads the
//     host-provided module f/app/ctx.ts, which only ingest lists and which
//     marks its process when it loads. The plugin part ingest, when its
//     function runs, records itself, wraps globalThis.fetch and imports
//     f/app/ingest_setup.ts with import(), which marks the process too.
//   - notify runs f/app/notify, with the plugin part notify, which records
//     itself and nothing else.
//   - report runs f/app/report, whose site total a Go provider answers,
//     and uses no plugin.
//
// The plugin module's top level records "module" in every process that
// loads it. Each part's around wrapper of the script f/app/probe records
// its part, and each part's onRunEnd warns with its own code. The probe,
// the last step of each flow, returns what its process holds: so a run
// shows what loaded in the process that serves its part.
var partsFiles = map[string]string{
	"wmill.yaml":            "defaultTs: bun\n",
	"f/app/ctx.ts":          "(globalThis as any).wlCtxLoaded = true;\nexport const ctx = { part: \"ingest\" };\n",
	"f/app/read.ts":         "import { ctx } from \"./ctx.ts\";\nexport async function main() {\n  return ctx.part;\n}\n",
	"f/app/ingest_setup.ts": "(globalThis as any).wlIngestSetup = true;\nexport const ready = true;\n",
	"f/app/probe.ts": `export async function main(records: any = null, read: any = null) {
  const g = globalThis as any;
  return {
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
    ingest: async () => {
      g.wlPluginLoads.push("ingest");
      const inner = globalThis.fetch;
      globalThis.fetch = Object.assign((...a: Parameters<typeof fetch>) => inner(...a), { wlPart: "ingest" }) as typeof fetch;
      await import("./ingest_setup.ts");
      return {
        around: around("ingest"),
        providers: { fetchRecords: () => ({ result: { records: 3 } }) },
        onRunEnd: () => [{ code: "ingest_end", message: "the part ingest's hook" }],
      };
    },
    notify: () => {
      g.wlPluginLoads.push("notify");
      return {
        around: around("notify"),
        onRunEnd: () => [{ code: "notify_end", message: "the part notify's hook" }],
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
    plugin_part: ingest
  notify:
    roots: [{flow: f/app/notify}]
    plugin_part: notify
  report:
    roots: [{flow: f/app/report}]
    provided:
      - selector: {flow: f/app/report, module: total}
        provider: countRecords
        mandatory: true
`

// probe is what f/app/probe returns.
type probe struct {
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
// of another part's: ingest's plugin part, provider, around wrapper, fetch
// wrapper and the module it imports, and its host-provided module, run in
// ingest's process alone; notify's process runs notify's part of the
// plugin alone; and report's process never loads the plugin. A run of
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
			probe{Loads: []string{"module", "ingest"}, Setup: &yes, Ctx: true, Fetch: str("ingest"), Around: str("ingest"), Records: json.RawMessage(`{"records":3}`), Read: str("ingest")},
			[]string{"ingest_end"}, "f/app/notify"},
		{"notify", "f/app/notify", nil,
			probe{Loads: []string{"module", "notify"}, Around: str("notify"), Records: json.RawMessage("null")},
			[]string{"notify_end"}, "f/app/ingest"},
		{"report", "f/app/report", map[string]Provider{"countRecords": countRecords},
			probe{Loads: []string{}, Records: json.RawMessage(`{"n":7}`)},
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
	if err := open(Options{Part: "report", ModuleState: ModuleStateFresh, Providers: map[string]Provider{"countRecords": countRecords}}); err != nil {
		t.Errorf("report in fresh mode: %v", err)
	}

	// A plugin part that the plugin does not define fails Open, which
	// loads the plugin, naming the plugin's parts.
	missing, missingRuntime := buildContractBundle(t, bun, partsFiles, strings.Replace(partsContract, "plugin_part: notify", "plugin_part: summary", 1))
	rt, err = Open(missing, Options{Bun: bun, HarnessRuntime: missingRuntime, Part: "notify", Diagnostics: &strings.Builder{}})
	if err == nil {
		rt.Close()
		t.Error("a plugin part that the plugin does not define opened")
	} else if !strings.Contains(err.Error(), `defines no part "summary"; its parts are ingest, notify`) {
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
