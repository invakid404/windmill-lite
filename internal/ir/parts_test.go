package ir

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// partsContract is a contract with two parts: ingest, which provides a
// site, lists a host-provided module and uses the plugin's part ingest, and
// notify, which uses no plugin.
const partsContract = `
plugin: f/app/plugin.ts
parts:
  ingest:
    roots: [{flow: f/app/ingest}, {script: f/app/common}]
    provided:
      - selector: {flow: f/app/ingest, module: fetch}
        provider: fetchRecords
        mandatory: true
    host_modules: [f/app/scope.ts]
    plugin_part: ingest
  notify:
    roots: [{flow: f/app/notify}, {script: f/app/common}]
`

// TestParseContractParts reads a contract with parts, in YAML and in its
// JSON form, and gives each part's own contract.
func TestParseContractParts(t *testing.T) {
	want := &Contract{
		Plugin: "f/app/plugin.ts",
		Parts: map[string]Part{
			"ingest": {
				Roots:       []Root{{Flow: "f/app/ingest"}, {Script: "f/app/common"}},
				Provided:    []ProvidedSite{{Selector: Selector{Flow: "f/app/ingest", Module: new("fetch")}, Provider: "fetchRecords", Mandatory: true}},
				HostModules: []string{"f/app/scope.ts"},
				PluginPart:  "ingest",
			},
			"notify": {Roots: []Root{{Flow: "f/app/notify"}, {Script: "f/app/common"}}},
		},
	}
	got, err := ParseContract([]byte(partsContract))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseContract = %+v\nwant %+v", got, want)
	}
	js, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(js, &top); err != nil {
		t.Fatal(err)
	}
	if _, ok := top["roots"]; ok {
		t.Errorf("the JSON form of a contract with parts has top-level roots: %s", js)
	}
	back, err := ParseContract(js)
	if err != nil || !reflect.DeepEqual(back, want) {
		t.Errorf("ParseContract(%s) = %+v, %v", js, back, err)
	}
	if names := got.PartNames(); !reflect.DeepEqual(names, []string{"ingest", "notify"}) {
		t.Errorf("PartNames = %v", names)
	}
	ingest := got.Part("ingest")
	if !reflect.DeepEqual(ingest, &Contract{Roots: want.Parts["ingest"].Roots, Provided: want.Parts["ingest"].Provided,
		HostModules: want.Parts["ingest"].HostModules, Plugin: "f/app/plugin.ts"}) {
		t.Errorf("Part(ingest) = %+v", ingest)
	}
	if notify := got.Part("notify"); notify.Plugin != "" || len(notify.HostModules) != 0 || len(notify.Provided) != 0 {
		t.Errorf("Part(notify) = %+v: a part without plugin_part gets no plugin", notify)
	}
	if got.Part("other") != nil {
		t.Error("Part(other) is not nil")
	}
	for _, p := range got.PartNames() {
		if err := got.Part(p).Validate(); err != nil {
			t.Errorf("Part(%s).Validate() = %v", p, err)
		}
	}
	// A contract without parts has none.
	plain, err := ParseContract([]byte("roots: [{flow: f/a}]\n"))
	if err != nil || plain.Parts != nil || plain.PartNames() != nil {
		t.Errorf("a contract without parts: %+v, %v", plain, err)
	}
}

// TestParseContractPartsErrors checks the refusals of a contract with
// parts, each an invalid_contract error that names the field.
func TestParseContractPartsErrors(t *testing.T) {
	part := "    roots: [{flow: f/a}]\n"
	for _, c := range []struct{ src, want string }{
		{"roots: [{flow: f/a}]\nparts:\n  a:\n" + part, "roots: a contract with parts lists its roots in each part"},
		{"provided: []\nparts:\n  a:\n" + part, "provided: a contract with parts lists its provided in each part"},
		{"host_modules: [f/m.ts]\nparts:\n  a:\n" + part, "host_modules: a contract with parts lists its host_modules in each part"},
		{"parts: {}\n", "parts: at least one part is required"},
		{"parts: [a]\n", "parts: expected an object of parts by name"},
		{"parts:\n  A:\n" + part, `parts: "A" is not a part name`},
		{"parts:\n  -a:\n" + part, `parts: "-a" is not a part name`},
		{"parts:\n  a/b:\n" + part, `parts: "a/b" is not a part name`},
		{"parts:\n  " + strings.Repeat("a", MaxPartName+1) + ":\n" + part, "is not a part name"},
		{"parts:\n  a: {}\n", "parts.a.roots: expected a list"},
		{"parts:\n  a:\n    roots: []\n", "parts.a.roots: at least one root is required"},
		{"parts:\n  a:\n    roots: [{flow: f/a}, {flow: f/a}]\n", "parts.a.roots[1]: flow f/a is listed twice"},
		{"parts:\n  a:\n" + part + "    plugin: f/p.ts\n", `parts.a: unknown key "plugin"`},
		{"parts:\n  a:\n" + part + "    plugin_part: x\n", "parts.a.plugin_part: the contract names no plugin"},
		{"plugin: f/p.ts\nparts:\n  a:\n" + part + "    plugin_part: ''\n", "parts.a.plugin_part: empty name"},
		{"plugin: f/p.ts\nparts:\n  a:\n" + part + "    plugin_part: X\n", `parts.a.plugin_part: "X" is not a part name`},
		{"plugin: f/p.ts\nparts:\n  a:\n" + part, "plugin: no part uses it"},
		{"plugin: f/p.ts\nparts:\n  a:\n" + part + "    plugin_part: a\n  b:\n" + part + "    host_modules: [f/p.ts]\n",
			"parts.b.host_modules: f/p.ts is the plugin too"},
		{"parts:\n  a:\n" + part + "    provided:\n      - selector: {flow: f/a, module: m}\n        provider: p\n",
			"parts.a.provided[0]: a provided site must be mandatory"},
		{"parts:\n  a:\n" + part + "    host_modules: [m, m]\n", "parts.a.host_modules[1]: m is listed twice"},
	} {
		_, err := ParseContract([]byte(c.src))
		var e *Error
		if !errors.As(err, &e) || e.Kind != ErrContract || !strings.Contains(err.Error(), c.want) {
			t.Errorf("ParseContract(%q) = %v; want an %s error containing %q", c.src, err, ErrContract, c.want)
		}
	}
	// A Go-built contract is checked as a parsed one is.
	for _, c := range []struct {
		contract *Contract
		want     string
	}{
		{&Contract{Parts: map[string]Part{}}, "at least one part"},
		{&Contract{Roots: []Root{{Flow: "f/a"}}, Parts: map[string]Part{"a": {Roots: []Root{{Flow: "f/a"}}}}}, "lists its roots in each part"},
		{&Contract{Parts: map[string]Part{"A": {Roots: []Root{{Flow: "f/a"}}}}}, "is not a part name"},
		{&Contract{Plugin: "f/p.ts", Parts: map[string]Part{"a": {Roots: []Root{{Flow: "f/a"}}, PluginPart: "a b"}}}, "is not a part name"},
	} {
		err := c.contract.Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Validate(%+v) = %v; want an error containing %q", c.contract, err, c.want)
		}
	}
}

// TestValidPartName checks the names of parts.
func TestValidPartName(t *testing.T) {
	for _, n := range []string{"a", "0", "ingest", "ingest-2", "a_b", strings.Repeat("z", MaxPartName)} {
		if !ValidPartName(n) {
			t.Errorf("ValidPartName(%q) = false", n)
		}
	}
	for _, n := range []string{"", "A", "-a", "_a", "a b", "a/b", "a.b", "é", strings.Repeat("z", MaxPartName+1)} {
		if ValidPartName(n) {
			t.Errorf("ValidPartName(%q) = true", n)
		}
	}
}

// TestCompileRefusesParts: Compile takes one part at a time, and each
// part's contract compiles to a program of its own roots, provided sites
// and host-provided modules.
func TestCompileRefusesParts(t *testing.T) {
	files := map[string]string{
		"wmill.yaml":      wmill,
		"f/app/common.ts": RET1,
		// The provided site's target, f/app/missing, is not in the folder:
		// the walk stops at the site.
		"f/app/ingest.flow/flow.yaml": `{"summary":"i","value":{"modules":[{"id":"fetch","value":{"type":"script","path":"f/app/missing"}},{"id":"b","value":{"type":"script","path":"f/app/common"}}]}}`,
		"f/app/notify.flow/flow.yaml": `{"summary":"n","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/app/common"}}]}}`,
		"f/app/scope.ts":              "export const scope = 1;\n",
		"f/app/plugin.ts":             "export default { parts: {} };\n",
	}
	c, err := ParseContract([]byte(partsContract))
	if err != nil {
		t.Fatal(err)
	}
	f := openFolder(t, files)
	if _, err := Compile(f, c, Options{}); err == nil || !strings.Contains(err.Error(), "compiles one part at a time") {
		t.Fatalf("Compile(contract with parts) = %v", err)
	}
	ingest, err := Compile(f, c.Part("ingest"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	notify, err := Compile(f, c.Part("notify"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := ingest.Roots.Flows; !reflect.DeepEqual(got, []string{"f/app/ingest"}) {
		t.Errorf("ingest's flows = %v", got)
	}
	if got := notify.Roots.Flows; !reflect.DeepEqual(got, []string{"f/app/notify"}) {
		t.Errorf("notify's flows = %v", got)
	}
	if _, ok := notify.Flows["f/app/ingest"]; ok {
		t.Error("notify's program holds the flow of another part")
	}
	if m := ingest.Flows["f/app/ingest"].Modules[0]; m.Kind != KindProvided {
		t.Errorf("ingest's fetch is %s, want provided", m.Kind)
	}
	if !reflect.DeepEqual(ingest.Contract.HostModules, []string{"f/app/scope.ts"}) || ingest.Contract.Plugin != "f/app/plugin.ts" {
		t.Errorf("ingest's contract = %+v", ingest.Contract)
	}
	if len(notify.Contract.HostModules) != 0 || notify.Contract.Plugin != "" {
		t.Errorf("notify's contract = %+v", notify.Contract)
	}
	if _, ok := ingest.Scripts["f/app/common"]; !ok {
		t.Error("ingest's program lacks the shared script")
	}
	if _, ok := notify.Scripts["f/app/common"]; !ok {
		t.Error("notify's program lacks the shared script")
	}
}
