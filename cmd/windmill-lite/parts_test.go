package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/status"

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/wl/plugin"
)

// partsFolder is a sync folder for partsContract, a host contract of three
// parts with one host plugin of the two parts pull and push, which the
// contract's parts name otherwise:
//
//   - ingest runs f/app/ingest, with the plugin part pull, whose provider
//     answers the site fetch; its step b reads the host-provided module
//     f/app/ctx.ts. The plugin part pull, when its function runs, records
//     itself, wraps globalThis.fetch and imports f/app/ingest_setup.ts,
//     which marks the process.
//   - notify runs f/app/notify, with the plugin part push, which records
//     itself, and then waits for globalThis.wlPushGate when a host set
//     one.
//   - report runs f/app/report, whose site total the provider countRecords
//     answers, and uses no plugin.
//
// The plugin module's top level records "module" in every process that
// loads it, and each plugin part's around wrapper of f/app/probe records
// the plugin part. The probe, the last step of each flow, returns what its
// process holds.
var partsFolder = map[string]string{
	"wmill.yaml":            "defaultTs: bun\n",
	"f/app/ctx.ts":          "(globalThis as any).wlCtxLoaded = true;\nexport const ctx = { part: \"ingest\" };\n",
	"f/app/read.ts":         "import { ctx } from \"./ctx.ts\";\nexport async function main() {\n  return ctx.part;\n}\n",
	"f/app/ingest_setup.ts": "(globalThis as any).wlIngestSetup = true;\nexport const ready = true;\n",
	"f/app/probe.ts": `export async function main(records: any = null, read: any = null) {
  const g = globalThis as any;
  return {
    loads: g.wlPluginLoads ?? [],
    setup: g.wlIngestSetup ?? null,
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
    push: async () => {
      g.wlPluginLoads.push("push");
      // A host may hold the part's setup on a gate of its own.
      await g.wlPushGate;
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

// writeTestFolder writes files into a new sync folder and returns it.
func writeTestFolder(t *testing.T, files map[string]string) string {
	t.Helper()
	folder := t.TempDir()
	for p, src := range files {
		full := filepath.Join(folder, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return folder
}

// partsBundle builds partsFolder with contract into a bundle directory for
// this binary's engine version.
func partsBundle(t *testing.T, bun, contract string) string {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder: writeTestFolder(t, partsFolder), Contract: []byte(contract), EngineVersion: resolveVersion(), Bun: bun,
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: filepath.Join(repo, "harnesses", "bun", "runtime"),
		Out:            out, Work: filepath.Join(t.TempDir(), "work"),
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// hostRefusal is a HostError as testdata/pluginhost/host.ts reports it.
type hostRefusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// TestHostParts runs each part of one bundle in a host process of its own
// (testdata/pluginhost/host.ts, parts). The process loads the part's own
// plugin part, with its provider, around wrapper, fetch wrapper and the
// module it imports, and nothing of another part's; a part that uses no
// plugin never loads the plugin module, and takes the host's plugin
// option. A run of another part's root is refused as one of a path that
// names no root, and a second connect() in the process takes the same part
// of the same bundle and no other.
func TestHostParts(t *testing.T) {
	bun := bunForTest(t)
	dir := partsBundle(t, bun, partsContract)
	type probe struct {
		Loads   []string        `json:"loads"`
		Setup   *bool           `json:"setup"`
		Fetch   *string         `json:"fetch"`
		Around  *string         `json:"around"`
		Records json.RawMessage `json:"records"`
		Read    *string         `json:"read"`
	}
	str := func(s string) *string { return &s }
	yes := true
	manifest, err := os.ReadFile(filepath.Join(dir, bundle.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	digest := bundle.Digest(manifest)
	served := func(part, plugin, other, otherPlugin string) *hostRefusal {
		return &hostRefusal{"options", "windmill-lite: options: this process serves the part " + part + " of the bundle " + digest + ", with " + plugin +
			", so it cannot serve the part " + other + " of the bundle " + digest + ", with " + otherPlugin + ": a process serves one part, so connect it from another process"}
	}
	for _, c := range []struct {
		part, flow, other, part2 string
		want                     probe
		warnings                 []string
		second                   *hostRefusal
	}{
		{"ingest", "f/app/ingest", "f/app/notify", "notify",
			probe{Loads: []string{"module", "pull"}, Setup: &yes, Fetch: str("pull"), Around: str("pull"), Records: json.RawMessage(`{"records":3}`), Read: str("host")},
			[]string{"pull_end"}, served("ingest", "the plugin part pull", "notify", "the plugin part push")},
		{"notify", "f/app/notify", "f/app/report", "notify",
			probe{Loads: []string{"module", "push"}, Around: str("push"), Records: json.RawMessage(`null`)},
			[]string{"push_end"}, nil},
		{"report", "f/app/report", "f/app/ingest", "ingest",
			probe{Loads: []string{}, Records: json.RawMessage(`{"n":7}`)},
			[]string{}, served("report", "no plugin part", "ingest", "the plugin part pull")},
	} {
		t.Run(c.part, func(t *testing.T) {
			var report struct {
				Status   string          `json:"status"`
				Result   json.RawMessage `json:"result"`
				Warnings []string        `json:"warnings"`
				Other    *hostRefusal    `json:"other"`
				None     *hostRefusal    `json:"none"`
				Second   *hostRefusal    `json:"second"`
			}
			runPluginHost(t, bun, &report, "WL_SCENARIO=parts", "WL_BUNDLE="+dir, "WL_PART="+c.part, "WL_FLOW="+c.flow,
				"WL_OTHER="+c.other, "WL_PART2="+c.part2)
			if report.Status != "success" {
				t.Fatalf("%s: %s %s", c.flow, report.Status, report.Result)
			}
			var got probe
			if err := json.Unmarshal(report.Result, &got); err != nil {
				t.Fatalf("%v: %s", err, report.Result)
			}
			got.Records, c.want.Records = compactJSON(t, got.Records), compactJSON(t, c.want.Records)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("the probe = %s\nwant %+v", report.Result, c.want)
			}
			if !slices.Equal(report.Warnings, c.warnings) {
				t.Errorf("warnings = %v, want %v", report.Warnings, c.warnings)
			}
			if report.Other == nil || report.None == nil || report.Other.Code != "refused" || report.Other.Code != report.None.Code ||
				strings.ReplaceAll(report.Other.Message, c.other, "f/app/none") != report.None.Message {
				t.Errorf("a run of %s: %+v; a run of f/app/none: %+v", c.other, report.Other, report.None)
			}
			if !reflect.DeepEqual(report.Second, c.second) {
				t.Errorf("a second connect() with the part %s: %+v, want %+v", c.part2, report.Second, c.second)
			}
		})
	}
}

// compactJSON is a JSON text without insignificant space.
func compactJSON(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return b.Bytes()
}

// TestHostPartRefusals checks each refusal of connect()'s part option
// (testdata/pluginhost/host.ts, part-refusals), all before the bundle's
// plugin loads: none for a bundle with parts, an unknown part, a part that
// is not a string, a plugin option beside the part's own plugin part, a
// part of a bundle without parts, engine flags that set the part, and a
// host-provided module that the part does not list.
func TestHostPartRefusals(t *testing.T) {
	bun := bunForTest(t)
	dir := partsBundle(t, bun, partsContract)
	plain := partsBundle(t, bun, "roots: [{flow: f/app/notify}]\n")
	var report struct {
		None, Unknown, Number, Plugin, Plain, Module hostRefusal
		Flags                                        []hostRefusal
		Loads                                        []string
	}
	runPluginHost(t, bun, &report, "WL_SCENARIO=part-refusals", "WL_BUNDLE="+dir, "WL_PLAIN="+plain)
	for name, c := range map[string]struct {
		got  hostRefusal
		want string
	}{
		"no part":         {report.None, "the bundle has the parts ingest, notify, report; the part option must name one"},
		"an unknown part": {report.Unknown, `the bundle has no part "other"; its parts are ingest, notify, report`},
		"a number":        {report.Number, "part is the name of a part of the bundle"},
		"a plugin option": {report.Plugin, "the part ingest uses the bundle's own host plugin, f/app/plugin.ts, and the plugin option gives another; give one of them"},
		"no parts":        {report.Plain, `the part option is "ingest", and the bundle has no parts`},
		"another module":  {report.Module, `hostModules has the module "f/app/ctx.ts", which the part notify does not list; its modules are none`},
	} {
		if c.got.Code != "options" || c.got.Message != "windmill-lite: options: "+c.want {
			t.Errorf("%s: %+v, want options %q", name, c.got, c.want)
		}
	}
	// The engine takes the part once: engine flags that set it again fail
	// its check of the bundle, before the plugin loads.
	if len(report.Flags) != 4 {
		t.Errorf("engine flags: %+v", report.Flags)
	}
	for i, got := range report.Flags {
		if got.Code != "rejected" || !strings.Contains(got.Message, `invalid value "notify" for flag -part: the part is selected once`) {
			t.Errorf("engine flags %d: %+v", i, got)
		}
	}
	if len(report.Loads) != 0 {
		t.Errorf("the plugin loaded: %v", report.Loads)
	}
}

// TestHostPartFlagValue: a bundle without parts connects with engine
// flags in which a value reads like -part, as -data's does in
// "-data -part": the engine reads it as that flag's value.
func TestHostPartFlagValue(t *testing.T) {
	bun := bunForTest(t)
	plain := partsBundle(t, bun, "roots: [{flow: f/app/notify}]\n")
	var report struct {
		Connected bool `json:"connected"`
		hostRefusal
	}
	runPluginHost(t, bun, &report, "WL_SCENARIO=connect", "WL_BUNDLE="+plain, "WL_ENGINE_FLAGS=-data -part")
	if !report.Connected {
		t.Errorf("connect: %+v", report)
	}
}

// TestHostPartDirs serves one part in one host process three times
// (testdata/pluginhost/host.ts, part-dirs). The first two connects start
// at once, while the part's setup is held on a gate: one through options
// whose bundle changes after its first read, which connect() reads once,
// and one from a second copy of the SDK on a copy of the bundle in another
// directory. Both take one load of the plugin part, pending until the gate
// opens, and a third connect() on the copy takes it too: the plugin module
// and its part's function run once in the process, while held and after.
func TestHostPartDirs(t *testing.T) {
	bun := bunForTest(t)
	dir := partsBundle(t, bun, partsContract)
	plain := partsBundle(t, bun, "roots: [{flow: f/app/notify}]\n")
	var report struct {
		Reads    int      `json:"reads"`
		Checks   int      `json:"checks"`
		Statuses []string `json:"statuses"`
		First    struct {
			Loads  []string `json:"loads"`
			Around *string  `json:"around"`
		} `json:"first"`
		Held  []string `json:"held"`
		Loads []string `json:"loads"`
	}
	runPluginHost(t, bun, &report, "WL_SCENARIO=part-dirs", "WL_BUNDLE="+dir, "WL_PLAIN="+plain)
	if report.Reads != 1 {
		t.Errorf("the bundle option was read %d times", report.Reads)
	}
	if report.Checks != 2 {
		t.Errorf("the engine checked the bundle %d times before the gate opened, want 2", report.Checks)
	}
	if !slices.Equal(report.Statuses, []string{"success", "success", "success"}) {
		t.Errorf("statuses %v", report.Statuses)
	}
	if !slices.Equal(report.First.Loads, []string{"module", "push"}) || report.First.Around == nil || *report.First.Around != "push" {
		t.Errorf("the first run: %+v", report.First)
	}
	if !slices.Equal(report.Held, []string{"module", "push"}) {
		t.Errorf("while the part's setup was held, the plugin module and its part ran %v", report.Held)
	}
	if !slices.Equal(report.Loads, []string{"module", "push"}) {
		t.Errorf("the plugin module and its part ran %v", report.Loads)
	}
}

// TestHostPartLegacyCheck: a host SDK of an earlier release checks a
// bundle with its own plugin with the engine, the part among its flags,
// and on success imports the plugin, whichever part it serves. The engine
// refuses its check, which has no -host-parts, so the plugin module never
// loads. With -host-parts, the same check passes and the import runs.
func TestHostPartLegacyCheck(t *testing.T) {
	bun := bunForTest(t)
	dir := partsBundle(t, bun, partsContract)
	type outcome struct {
		Code   int      `json:"code"`
		Stderr string   `json:"stderr"`
		Loads  []string `json:"loads"`
	}
	for _, part := range []string{"report", "notify"} {
		var got outcome
		runPluginHost(t, bun, &got, "WL_SCENARIO=legacy-check", "WL_BUNDLE="+dir, "WL_PART="+part)
		if got.Code != 1 || !strings.Contains(got.Stderr, "the bundle has parts, and the host does not serve bundles with parts (-host-parts)") || len(got.Loads) != 0 {
			t.Errorf("the part %s without -host-parts: %+v", part, got)
		}
	}
	var got outcome
	runPluginHost(t, bun, &got, "WL_SCENARIO=legacy-check", "WL_BUNDLE="+dir, "WL_PART=report", "WL_HOST_PARTS=1")
	if got.Code != 0 || !slices.Equal(got.Loads, []string{"module"}) {
		t.Errorf("the part report with -host-parts: %+v", got)
	}
}

// TestHostCheckBundleParts: host -check-bundle checks -part as wl.Open
// checks Options.Part, so the host SDK learns of a part that the engine
// refuses before it loads the bundle's plugin. For a bundle with parts it
// needs -host-parts, which a host SDK of an earlier release does not pass.
func TestHostCheckBundleParts(t *testing.T) {
	bun := bunForTest(t)
	dir := partsBundle(t, bun, partsContract)
	plain := partsBundle(t, bun, "roots: [{flow: f/app/notify}]\n")
	digest := func(dir string) string {
		manifest, err := os.ReadFile(filepath.Join(dir, bundle.ManifestFile))
		if err != nil {
			t.Fatal(err)
		}
		return bundle.Digest(manifest)
	}
	for _, c := range []struct {
		dir   string
		flags []string
		code  int
		says  string
	}{
		{dir, []string{"-host-parts", "-part", "ingest"}, 0, ""},
		{dir, []string{"-host-parts", "-part", "report"}, 0, ""},
		{dir, []string{"-host-parts"}, 1, "-part: bundle: the bundle has the parts ingest, notify, report, and none is selected"},
		{dir, []string{"-host-parts", "-part", "other"}, 1, `-part: bundle: the bundle has no part "other"; its parts are ingest, notify, report`},
		// A host that does not serve parts, with a part of the bundle's.
		{dir, []string{"-part", "report"}, 1, "the bundle has parts, and the host does not serve bundles with parts (-host-parts): use a host SDK that does"},
		{dir, []string{"-part", "ingest"}, 1, "(-host-parts)"},
		{plain, []string{"-part", "ingest"}, 1, `-part: bundle: the part "ingest" is selected, and the bundle has no parts`},
		{plain, nil, 0, ""},
		{plain, []string{"-host-parts"}, 0, ""},
	} {
		var stdout, stderr bytes.Buffer
		args := append([]string{"host", "--bundle", c.dir, "--workdir", t.TempDir(), "-check-bundle", digest(c.dir)}, c.flags...)
		if code := run(args, &stdout, &stderr); code != c.code || !strings.Contains(stderr.String(), c.says) {
			t.Errorf("%v: exit %d, stderr %q; want %d, saying %q", c.flags, code, stderr.String(), c.code, c.says)
		}
	}
}

// TestRunCommandParts: the run command opens the part that -part names,
// and refuses a bundle with parts without one, an unknown part, and a root
// of another part, as it refuses a path that names no root, before it
// starts any harness process.
func TestRunCommandParts(t *testing.T) {
	bun := bunForTest(t)
	dir := t.TempDir()
	folder := writeTestFolder(t, partsFolder)
	contract := filepath.Join(dir, "contract.yaml")
	if err := os.WriteFile(contract, []byte(partsContract), 0o644); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join("..", "..", "harnesses", "bun", "build", "main.ts")
	runtime := filepath.Join("..", "..", "harnesses", "bun", "runtime")
	b := filepath.Join(dir, "b.wlb")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"build", folder, "-contract", contract, "-o", b, "-bun", bun, "-helper", helper}, &stdout, &stderr); code != 0 {
		t.Fatalf("build exit code %d: %s", code, stderr.String())
	}
	runIt := func(flags ...string) (int, string, string) {
		stdout.Reset()
		stderr.Reset()
		args := append([]string{"run"}, append(flags, "--bundle", b, "-harness-runtime", runtime)...)
		if !slices.Contains(flags, "-bun") {
			args = append(args, "-bun", bun)
		}
		code := run(args, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	code, out, errOut := runIt("f/app/notify", "-part", "notify")
	var res runOutput
	if err := json.Unmarshal([]byte(out), &res); err != nil || code != 0 || res.Status != "success" ||
		!strings.Contains(string(compactJSON(t, res.Result)), `"loads":["module","push"]`) {
		t.Fatalf("-part notify: exit code %d, stdout %s, stderr %s", code, out, errOut)
	}
	// A command that counts the harness processes that it starts: a run of
	// a target that is not one of the part's roots starts none, so no
	// plugin part's setup runs for it.
	wrapper := filepath.Join(dir, "bun")
	starts := filepath.Join(dir, "starts")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\ncase \"$*\" in *main.ts*) echo start >> '"+starts+"';; esac\nexec '"+bun+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		flags []string
		says  string
	}{
		{[]string{"f/app/notify"}, "the bundle has the parts ingest, notify, report, and none is selected"},
		{[]string{"f/app/notify", "-part", "other"}, `the bundle has no part "other"; its parts are ingest, notify, report`},
		{[]string{"f/app/ingest", "-part", "notify"}, `engine: no flow "f/app/ingest" in the program`},
		{[]string{"f/app/none", "-part", "notify"}, `engine: no flow "f/app/none" in the program`},
		{[]string{"f/app/probe", "-part", "notify", "-kind", "script"}, `engine: no script root "f/app/probe" in the program`},
		{[]string{"f/app/notify", "-part", "notify", "-kind", "typo"}, `wl: run kind "typo" is neither flow nor script`},
		{[]string{"f/app/notify", "-part", "notify", "-part", "ingest"}, `invalid value "ingest" for flag -part: the part is selected once`},
	} {
		code, out, errOut := runIt(append(c.flags, "-bun", wrapper)...)
		if code == 0 || !strings.Contains(errOut, c.says) {
			t.Errorf("%v: exit code %d, stdout %s, stderr %q; want it to say %q", c.flags, code, out, errOut, c.says)
		}
	}
	// A check that fails, here because the archive does not extract into
	// a directory beneath a regular file, refuses the run, which Open
	// could still extract into the data directory.
	regular := filepath.Join(t.TempDir(), "regular")
	if err := os.WriteFile(regular, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	was := checkDir
	t.Cleanup(func() { checkDir = was })
	checkDir = func() (string, error) { return filepath.Join(regular, "check"), nil }
	code, out, errOut = runIt("f/app/ingest", "-part", "notify", "-bun", wrapper)
	checkDir = was
	if code == 0 || !strings.Contains(errOut, "not a directory") {
		t.Errorf("a check that fails: exit code %d, stdout %s, stderr %q", code, out, errOut)
	}
	if data, err := os.ReadFile(starts); err == nil {
		t.Errorf("the refused runs started harness processes: %q", data)
	}
	// The wrapper counts the processes of a run that starts.
	if code, out, errOut := runIt("f/app/notify", "-part", "notify", "-bun", wrapper); code != 0 {
		t.Fatalf("-part notify with the wrapper: exit code %d, stdout %s, stderr %s", code, out, errOut)
	}
	if data, err := os.ReadFile(starts); err != nil || !strings.Contains(string(data), "start") {
		t.Errorf("the wrapper counted no process of a run: %q, %v", data, err)
	}
	// Without a part, the run checks its kind where it always has, after
	// Open: the bundle's own refusal, here of its digest, comes first.
	plainContract := filepath.Join(dir, "plain.yaml")
	if err := os.WriteFile(plainContract, []byte("roots: [{flow: f/app/notify}]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pb := filepath.Join(dir, "plain.wlb")
	if code := run([]string{"build", folder, "-contract", plainContract, "-o", pb, "-bun", bun, "-helper", helper}, &stdout, &stderr); code != 0 {
		t.Fatalf("build exit code %d: %s", code, stderr.String())
	}
	zero := "sha256:" + strings.Repeat("0", 64)
	for _, c := range []struct {
		flags []string
		says  string
	}{
		{[]string{"-kind", "typo", "-digest", zero}, "want " + zero},
		{[]string{"-kind", "typo"}, `wl: run kind "typo" is neither flow nor script`},
	} {
		stdout.Reset()
		stderr.Reset()
		args := append([]string{"run", "f/app/notify", "--bundle", pb, "-harness-runtime", runtime, "-bun", bun}, c.flags...)
		if code := run(args, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), c.says) {
			t.Errorf("a bundle without parts, %v: exit code %d, stderr %q; want it to say %q", c.flags, code, stderr.String(), c.says)
		}
	}
}

// TestPluginConfigPart: the plugin command's configuration field part is
// the runtime's Options.Part.
func TestPluginConfigPart(t *testing.T) {
	for _, part := range []string{"", "ingest"} {
		raw := pluginConfigOf(t, "bun", "bundle")
		if part != "" {
			raw["part"] = part
		}
		data, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := decodePluginConfig(data)
		if err != nil {
			t.Fatal(err)
		}
		opts, closeStore, err := cfg.options(io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		closeStore()
		if opts.Part != part {
			t.Errorf("part %q: Options.Part %q", part, opts.Part)
		}
	}
}

// TestPluginPart runs a part through the go-plugin adapter (the plugin
// command), whose configuration's part selects it: the part's root runs
// with its own plugin part alone, and a root of another part is refused as
// a path that names no root.
func TestPluginPart(t *testing.T) {
	bun := absBun(t)
	dir := partsBundle(t, bun, partsContract)
	cfg := pluginConfigOf(t, bun, dir)
	cfg["part"] = "notify"
	e := launchPlugin(t, cfg)
	res := e.mustRun(t, &plugin.RunRequest{Kind: "flow", Path: "f/app/notify", Args: []byte(`{}`)})
	if res.GetStatus() != "success" || !strings.Contains(string(compactJSON(t, res.GetResult())), `"loads":["module","push"]`) ||
		!strings.Contains(string(compactJSON(t, res.GetResult())), `"around":"push"`) {
		t.Errorf("f/app/notify: status %q, result %s", res.GetStatus(), res.GetResult())
	}
	_, otherErr := e.run(&plugin.RunRequest{Kind: "flow", Path: "f/app/ingest", Args: []byte(`{}`)})
	_, noneErr := e.run(&plugin.RunRequest{Kind: "flow", Path: "f/app/none", Args: []byte(`{}`)})
	if otherErr == nil || noneErr == nil || status.Code(otherErr) != status.Code(noneErr) ||
		strings.ReplaceAll(status.Convert(otherErr).Message(), "f/app/ingest", "f/app/none") != status.Convert(noneErr).Message() {
		t.Errorf("a run of f/app/ingest: %v; of f/app/none: %v", otherErr, noneErr)
	}
}
