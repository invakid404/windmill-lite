package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/invakid404/windmill-lite/internal/conformance"
	"github.com/invakid404/windmill-lite/internal/jsonval"
)

const (
	refsDir  = "../../conformance/refs"
	flowsDir = "../../conformance/flows"
	refRes   = "$res:f/wl_refs/r"
	// refWM is the reference of the engine tests: no platform resolves
	// it, and an argument whose only marker it is stays as written
	// (JE-42), so a step that gets it runs.
	refWM = "$WM_NOPE"
)

// refCase is a case of conformance/refs: an expression as written, the
// JSON text it produced, the flow input, and the rule's answer.
type refCase struct {
	Name, Spec, Provenance, Run, Note string
	Expr, Produced                    string
	FlowInput                         string  `json:"flow_input"`
	Refuses                           *string `json:"refuses"`
	Passes                            bool    `json:"passes"`
}

// TestReferenceCases runs every case of conformance/refs (JE-53, JE-54)
// on the rule itself, refusedReference, and checks each case's evidence:
// an observed case names the flow fixture run that recorded it on
// Windmill 1.917.0, whose expect must name the same refused reference, or
// none when the case passes; a policy case, windmill-lite's own choice,
// names none.
func TestReferenceCases(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(refsDir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no reference cases under %s (%v)", refsDir, err)
	}
	total := 0
	for _, file := range files {
		finding := strings.ToUpper(strings.TrimSuffix(filepath.Base(file), ".yaml"))
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		j, err := conformance.YAMLToJSON(data)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		var f struct{ Cases []refCase }
		dec := json.NewDecoder(bytes.NewReader(j))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil || len(f.Cases) == 0 {
			t.Fatalf("%s: %v, %d cases", file, err, len(f.Cases))
		}
		names := map[string]bool{}
		for _, c := range f.Cases {
			total++
			id := filepath.Base(file) + "/" + c.Name
			switch {
			case c.Name == "" || names[c.Name]:
				t.Errorf("%s: a case needs a name of its own", id)
			case !strings.HasPrefix(c.Spec, finding+"/"):
				t.Errorf("%s: spec %q is not a case of %s", id, c.Spec, finding)
			case (c.Refuses == nil) == !c.Passes:
				t.Errorf("%s: a case says exactly one of refuses and passes", id)
			case c.Provenance == "oracle-observed" && c.Run == "", c.Provenance == "policy" && c.Run != "":
				t.Errorf("%s: an observed case names its run, and a policy case none", id)
			case c.Provenance != "oracle-observed" && c.Provenance != "policy":
				t.Errorf("%s: provenance %q", id, c.Provenance)
			}
			names[c.Name] = true
			input := c.FlowInput
			if input == "" {
				input = "{}"
			}
			if !json.Valid([]byte(c.Produced)) || !json.Valid([]byte(input)) {
				t.Errorf("%s: produced %s or flow_input %s is not JSON", id, c.Produced, input)
				continue
			}
			ref, refused := refusedReference(c.Expr, []byte(c.Produced), []byte(input))
			switch {
			case c.Refuses != nil && (!refused || ref != *c.Refuses):
				t.Errorf("%s: %s produced %s: refused %q (%t), want %q", id, c.Expr, c.Produced, ref, refused, *c.Refuses)
			case c.Passes && refused:
				t.Errorf("%s: %s produced %s: refused %q, want it to pass", id, c.Expr, c.Produced, ref)
			}
			if c.Run != "" {
				checkRefEvidence(t, id, c)
			}
		}
	}
	if total < 90 {
		t.Fatalf("only %d reference cases", total)
	}
}

// checkRefEvidence checks that the run that c names agrees with it: its
// expect names c's refused reference, or no refusal when c passes.
func checkRefEvidence(t *testing.T, id string, c refCase) {
	t.Helper()
	i := strings.LastIndexByte(c.Run, '/')
	if i < 0 {
		t.Errorf("%s: run %q is not <fixture>/<run>", id, c.Run)
		return
	}
	data, err := os.ReadFile(filepath.Join(flowsDir, c.Run[:i], "runs", c.Run[i+1:]+".yaml"))
	if err != nil {
		t.Errorf("%s: %v", id, err)
		return
	}
	const produced = "the expression produced `"
	text := string(data)
	if c.Passes {
		if strings.Contains(text, produced) {
			t.Errorf("%s: the case passes, but run %s records a refusal", id, c.Run)
		}
		return
	}
	quoted, _ := json.Marshal(*c.Refuses)
	if !strings.Contains(text, produced+string(quoted[1:len(quoted)-1])+"`") {
		t.Errorf("%s: run %s does not record the refusal of %q", id, c.Run, *c.Refuses)
	}
}

// TestRefusedRefText checks the refusal's text for each kind of reference
// (JE-53/j): the ending names what to use instead.
func TestRefusedRefText(t *testing.T) {
	const lead = "Step `b`, input `x`: the expression produced `%s`, which is neither written in the expression nor passed as a flow input. References built at runtime are not resolved. Write it literally (at least up to its folder or user, as in `$res:f/folder/${...}`), pass it as a flow input, or "
	for _, c := range []struct{ ref, ending string }{
		{refRes, "fetch it in the script with `getResource(\"f/wl_refs/r\")` (TypeScript) or `wmill.get_resource(\"f/wl_refs/r\")` (Python)."},
		{"$res:", "fetch it in the script with `getResource(\"\")` (TypeScript) or `wmill.get_resource(\"\")` (Python)."},
		{"$var:f/wl_refs/v", "fetch it in the script with `getVariable(\"f/wl_refs/v\")` (TypeScript) or `wmill.get_variable(\"f/wl_refs/v\")` (Python)."},
		{"$jsonvar:f/wl_refs/j", "fetch it in the script with `getVariable(\"f/wl_refs/j\")` (TypeScript) or `wmill.get_variable(\"f/wl_refs/j\")` (Python)."},
		{"$WM_NOPE", "read the `WM_NOPE` environment variable in the script."},
		{"$encrypted:abcd", "pass the original value through unchanged."},
	} {
		got := (&refusedRef{step: "b", site: "input `x`", ref: c.ref}).Error()
		if want := strings.Replace(lead, "%s", c.ref, 1) + c.ending; got != want {
			t.Errorf("%s:\n got %s\nwant %s", c.ref, got, want)
		}
	}
}

// TestStringValues checks the walk the rule reads values with: string
// values at any depth, in the order of the text, never keys, and nothing
// after text that is not JSON.
func TestStringValues(t *testing.T) {
	for _, c := range []struct {
		text string
		want []string
	}{
		{`"a"`, []string{"a"}},
		{`{"k":"v","o":{"k2":["x",{"k3":"y"}],"n":1},"z":"w"}`, []string{"v", "x", "y", "w"}},
		{`[{"a":[]},{"b":{}},"c"]`, []string{"c"}},
		{`{"a":"\u0024res:x"}`, []string{"$res:x"}},
		{`["a",`, []string{"a"}},
		{`1`, nil},
	} {
		var got []string
		stringValues([]byte(c.text), func(s string) bool { got = append(got, s); return true })
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.text, got, c.want)
		}
	}
}

// refusal is the failure value of a refused input x of step b.
func refusal(ref string) string {
	msg, _ := json.Marshal((&refusedRef{step: "b", site: "input `x`", ref: ref}).Error())
	return `{"error":{"name":"ExecutionErr","message":` + string(msg) + `}}`
}

// openRefs opens flows with the reference rule on or off.
func openRefs(t *testing.T, flows map[string]string, exec StepExecutor, on bool) *Engine {
	t.Helper()
	e, err := New(Config{Program: compileFlows(t, flows), Bundle: "sha256:test", Exec: exec, JS: jsEng, RefuseComputedReferences: on})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// JE-53/a, JE-53/j, JE-41, D27: off, the default, a computed reference
// reaches the step as before; on, the step fails before its script
// starts, with the refusal and the arguments {}, and the run lists D27.
// A static reference, one in the flow input and a written one pass.
func TestRefuseComputedReferences(t *testing.T) {
	flows := map[string]string{
		"f/t/main":    flowOf(mod("a", "value", inputs("v", static(`"`+refWM+`"`)), ""), mod("b", "echo", inputs("x", js("results.a")), "")),
		"f/t/static":  flowOf(mod("b", "echo", inputs("x", static(`"`+refWM+`"`)), "")),
		"f/t/written": flowOf(mod("b", "echo", inputs("x", js(`"$WM_NOPE"`)), "")),
		"f/t/input":   flowOf(mod("b", "echo", inputs("x", js("[flow_input.r][0]")), "")),
	}
	for _, on := range []bool{false, true} {
		s := &scripts{}
		e := openRefs(t, flows, s, on)
		tr := runIt(t, e, `{}`, nil)
		if got := slices.Contains(tr.Deviations, "D27"); got != on {
			t.Fatalf("on %t: deviations %v", on, tr.Deviations)
		}
		if !on {
			wantStatus(t, tr, conformance.RunSuccess, `{"x":"`+refWM+`"}`)
			continue
		}
		wantStatus(t, tr, conformance.RunFailure, refusal(refWM))
		b := step(t, tr, "b")
		if !b.Ran || b.Status != conformance.StepFailure || string(b.RecordedArgs.Producer()) != "{}" {
			t.Fatalf("b %+v", b)
		}
		if calls := s.calls(); len(calls) != 1 {
			t.Fatalf("calls %v: b's script started", calls)
		}
		for _, path := range []string{"f/t/static", "f/t/written", "f/t/input"} {
			tr, err := e.Run(context.Background(), RunRequest{Path: path, Args: jsonval.FromProducer([]byte(`{"r":"` + refWM + `"}`)), Seed: 1})
			if err != nil {
				t.Fatal(err)
			}
			wantStatus(t, tr, conformance.RunSuccess, `{"x":"`+refWM+`"}`)
		}
	}
}

// JE-53/k: in a collapsed loop's body the refusal carries the collapsed
// prefix and names the loop.
func TestRefuseComputedReferencesCollapsed(t *testing.T) {
	e := openRefs(t, map[string]string{"f/t/main": flowOf(
		loopOf("l", []string{mod("b", "echo", inputs("x", js(`"$" + "WM_NOPE"`)), "")}, `"iterator":{"type":"static","value":[1]},"parallel":false,"skip_failures":false`, ""),
	)}, &loopSteps{}, true)
	tr := runIt(t, e, `{}`, nil)
	wantStatus(t, tr, conformance.RunFailure, "")
	msg, _ := json.Marshal("could not transform input using an expr: " + (&refusedRef{step: "l", site: "input `x`", ref: refWM}).Error())
	sameJSON(t, "the iteration", at(t, tr, "m:l/i:0/m:b").Result, `{"error":{"name":"ExecutionErr","message":`+string(msg)+`}}`)
}

// JE-53/l: a refused iterator fails the flow as a throwing one does: at a
// later transition with the chaining InternalError, at the root's first
// module with Anyhow, where the failure module runs.
func TestRefuseComputedReferencesIterator(t *testing.T) {
	body := []string{mod("b", "echo", inputs("x", js("flow_input.iter.value")), ""), mod("c", "echo", "", "")}
	fields := `"iterator":` + js(`["$" + "WM_NOPE"]`) + `,"parallel":false,"skip_failures":true`
	text := (&refusedRef{step: "l", site: "iterator", ref: refWM}).Error()
	later, _ := json.Marshal(text)
	e := openRefs(t, map[string]string{
		"f/t/main":  flowOf(mod("a", "echo", "", ""), loopOf("l", body, fields, `"continue_on_error":true`)),
		"f/t/first": `{"modules":[` + loopOf("l", body, fields, "") + `],"failure_module":` + mod("failure", "echo", inputs("e", js("error")), "") + `}`,
	}, &loopSteps{}, true)
	wantStatus(t, runIt(t, e, `{}`, nil), conformance.RunFailure, `{"error":{"name":"InternalError","message":`+string(later)+`}}`)
	tr, err := e.Run(context.Background(), RunRequest{Path: "f/t/first", Args: jsonval.FromProducer([]byte(`{}`)), Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := json.Marshal("Error: " + text)
	wantStatus(t, tr, conformance.RunFailure, `{"e":{"name":"Anyhow","message":`+string(first)+`}}`)
}

// JE-53/m: a retry of a refused step runs its script with the arguments
// it stored, {}, as for a transform that throws (JE-V2).
func TestRefuseComputedReferencesRetry(t *testing.T) {
	s := &scripts{}
	e := openRefs(t, map[string]string{"f/t/main": flowOf(
		mod("a", "value", inputs("v", static(`"`+refWM+`"`)), ""),
		mod("b", "echo", inputs("x", js("results.a")), `"retry":{"constant":{"attempts":1,"seconds":0}}`),
	)}, s, true)
	tr := runIt(t, e, `{}`, nil)
	wantStatus(t, tr, conformance.RunSuccess, `{}`)
	if calls := s.calls(); len(calls) != 2 {
		t.Fatalf("calls %v", calls)
	}
	if args := string(s.invs[1].Args.Producer()); args != "{}" {
		t.Fatalf("the retry's arguments %s", args)
	}
}

// cancelAfter runs scripts, and cancels the run once f/t/value has
// started n times.
type cancelAfter struct {
	scripts
	n      int
	cancel context.CancelCauseFunc
	once   sync.Once
}

func (c *cancelAfter) Execute(ctx context.Context, inv Invocation) (StepOutcome, error) {
	out, err := c.scripts.Execute(ctx, inv)
	c.mu.Lock()
	n := 0
	for _, i := range c.invs {
		if i.Script == "f/t/value" {
			n++
		}
	}
	c.mu.Unlock()
	if n >= c.n {
		c.once.Do(func() { c.cancel(&Cancellation{Reason: "r", Canceler: "u"}) })
	}
	return out, err
}

// JE-53/q: a while loop with skip_failures whose stop_after_if sits on a
// refused step never stops, because a failed step's stop_after_if is
// never evaluated; off, the same loop stops after its first iteration.
func TestRefuseComputedReferencesWhileNeverStops(t *testing.T) {
	flows := map[string]string{"f/t/main": flowOf(`{"id":"w","value":{"type":"whileloopflow","skip_failures":true,"modules":[` +
		mod("a", "value", inputs("v", static(`"`+refWM+`"`)), "") + "," +
		mod("b", "echo", inputs("x", js("results.a")), `"stop_after_if":{"expr":"true","skip_if_stopped":false}`) + `]}}`)}
	off := runIt(t, openRefs(t, flows, &scripts{}, false), `{}`, nil)
	wantStatus(t, off, conformance.RunSuccess, `[{"x":"`+refWM+`"}]`)

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	exec := &cancelAfter{n: 5, cancel: cancel}
	tr, err := openRefs(t, flows, exec, true).Run(ctx, RunRequest{Path: "f/t/main", Args: jsonval.FromProducer([]byte(`{}`)), Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Status != conformance.RunCanceled {
		t.Fatalf("status %s, want canceled after 5 iterations", tr.Status)
	}
	for _, p := range []string{"m:w/i:0/m:b", "m:w/i:3/m:b"} {
		sameJSON(t, p, at(t, tr, p).Result, refusal(refWM))
	}
}
