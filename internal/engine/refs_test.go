package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/conformance"
	"github.com/invakid404/windmill-lite/internal/jsonval"
	"github.com/invakid404/windmill-lite/internal/platform"
	"github.com/invakid404/windmill-lite/internal/racebuild"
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
// Windmill 1.917.0 (checkRefEvidence); a policy case, windmill-lite's
// own choice, names none.
func TestReferenceCases(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(refsDir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no reference cases under %s (%v)", refsDir, err)
	}
	total := 0
	fixtures := map[string]*conformance.Fixture{}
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
				checkRefEvidence(t, id, c, fixtures)
			}
		}
	}
	if total < 90 {
		t.Fatalf("only %d reference cases", total)
	}
}

// checkRefEvidence checks c against the run it names, which
// conformance.LoadFixture loads (fixtures caches them by directory): the
// run's flow holds c's expression as written; the run has an expect and a
// recording, and the recording meets the expect; and the recorded
// observation refuses c's reference, in the structured error of a step or
// of the run, or refuses nothing when c passes.
func checkRefEvidence(t *testing.T, id string, c refCase, fixtures map[string]*conformance.Fixture) {
	t.Helper()
	i := strings.LastIndexByte(c.Run, '/')
	if i < 0 {
		t.Errorf("%s: run %q is not <fixture>/<run>", id, c.Run)
		return
	}
	dir := filepath.Join(flowsDir, c.Run[:i])
	f, ok := fixtures[dir]
	if !ok {
		var err error
		if f, err = conformance.LoadFixture(dir); err != nil {
			t.Errorf("%s: %v", id, err)
			return
		}
		fixtures[dir] = f
	}
	var run *conformance.Run
	for k := range f.Runs {
		if f.Runs[k].Name == c.Run[i+1:] {
			run = &f.Runs[k]
		}
	}
	switch {
	case run == nil:
		t.Errorf("%s: fixture %s has no run %s", id, c.Run[:i], c.Run[i+1:])
		return
	case run.Expect == nil || run.Recorded == nil:
		t.Errorf("%s: run %s needs an expect and a recording", id, c.Run)
		return
	}
	flow, err := os.ReadFile(filepath.Join(dir, conformance.SyncTreeDir, filepath.FromSlash(run.Target)+".flow", "flow.yaml"))
	if err != nil {
		t.Errorf("%s: %v", id, err)
		return
	}
	j, err := conformance.YAMLToJSON(flow)
	if err != nil {
		t.Errorf("%s: %v", id, err)
		return
	}
	if !slices.Contains(exprTexts(j), c.Expr) {
		t.Errorf("%s: the flow of run %s has no expression %s", id, c.Run, c.Expr)
	}
	opts := f.Compare.Options()
	opts.WithRecording = true
	diffs, err := conformance.Compare(run.Recorded.Observation, *run.Expect, opts)
	if err != nil {
		t.Errorf("%s: %v", id, err)
	}
	for _, d := range diffs {
		t.Errorf("%s: run %s's recording does not meet its expect: %s", id, c.Run, d)
	}
	refused := recordedRefusals(run.Recorded.Observation)
	switch {
	case c.Passes && len(refused) > 0:
		t.Errorf("%s: the case passes, but run %s's recording refuses %q", id, c.Run, refused)
	case c.Refuses != nil && !slices.Contains(refused, *c.Refuses):
		t.Errorf("%s: run %s's recording refuses %q, not %q", id, c.Run, refused, *c.Refuses)
	}
}

// exprTexts returns the text of every "expr" member of the JSON text, at
// any depth: a flow's javascript transforms, iterators and predicates.
func exprTexts(text []byte) []string {
	var v any
	if json.Unmarshal(text, &v) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, m := range v {
				if s, ok := m.(string); ok && k == "expr" {
					out = append(out, s)
				}
				walk(m)
			}
		case []any:
			for _, m := range v {
				walk(m)
			}
		}
	}
	walk(v)
	return out
}

// recordedRefusals returns the references that an observation's errors
// refuse: the reference that each message of an error object, the run's
// result or a step's, names as "the expression produced `<ref>`, which is
// neither written ...".
func recordedRefusals(o conformance.Observation) []string {
	const lead, tail = "the expression produced `", "`, which is neither written"
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if e, ok := v["error"].(map[string]any); ok {
				if msg, ok := e["message"].(string); ok {
					if i := strings.Index(msg, lead); i >= 0 {
						if j := strings.Index(msg[i+len(lead):], tail); j >= 0 {
							out = append(out, msg[i+len(lead):i+len(lead)+j])
						}
					}
				}
			}
			for _, m := range v {
				walk(m)
			}
		case []any:
			for _, m := range v {
				walk(m)
			}
		}
	}
	results := []json.RawMessage{o.Result}
	for _, st := range o.Steps {
		results = append(results, st.Result)
	}
	for _, r := range results {
		var v any
		if json.Unmarshal(r, &v) == nil {
			walk(v)
		}
	}
	return out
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
	return openRefsWith(t, flows, exec, on, nil)
}

// openRefsWith is openRefs with the platform services p.
func openRefsWith(t *testing.T, flows map[string]string, exec StepExecutor, on bool, p *platform.Services) *Engine {
	t.Helper()
	e, err := New(Config{Program: compileFlows(t, flows), Bundle: "sha256:test", Exec: exec, JS: jsEng, RefuseComputedReferences: on, Platform: p})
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

// JE-53/s, windmill-lite's choice: the rule runs right after the
// iterator's evaluation, so an iterator that gives a reference string is
// refused for its reference, not reported as giving no array. With the
// rule off the same loop fails for giving no array.
func TestRefuseComputedReferencesIteratorString(t *testing.T) {
	const ref = "$res:f/x/y"
	body := []string{mod("b", "echo", inputs("x", static(`1`)), "")}
	fields := `"iterator":` + js(`"$" + "res:f/x/y"`) + `,"parallel":false,"skip_failures":false`
	flows := map[string]string{"f/t/main": flowOf(mod("a", "echo", "", ""), loopOf("l", body, fields, ""))}
	refused, _ := json.Marshal((&refusedRef{step: "l", site: "iterator", ref: ref}).Error())
	for _, on := range []bool{true, false} {
		s := &scripts{}
		tr, err := openRefs(t, flows, s, on).Run(context.Background(), RunRequest{Path: "f/t/main", Args: jsonval.FromProducer([]byte(`{}`)), Seed: 1})
		if err != nil {
			t.Fatal(err)
		}
		result := string(tr.Result.Producer())
		want := "Expected an array value in the iterator expression"
		if on {
			want = string(refused[1 : len(refused)-1])
		}
		if tr.Status != conformance.RunFailure || !strings.Contains(result, want) || !slices.Equal(s.calls(), []string{"m:a"}) {
			t.Errorf("on %t: status %s, calls %v, result %.300s; want %q", on, tr.Status, s.calls(), result, want)
		}
	}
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
	// The loop's own record is windmill-lite's for a canceled while loop
	// (CF-28), with or without the rule: failure, where Windmill keeps the
	// module in_progress and its job canceled. So no recording of this
	// run can compare (JE-53/q).
	if w := at(t, tr, "m:w"); w.Status != conformance.StepFailure || w.Module != conformance.ModuleFailure {
		t.Fatalf("the loop's record: status %s, module %s", w.Status, w.Module)
	}
	for _, p := range []string{"m:w/i:0/m:b", "m:w/i:3/m:b"} {
		sameJSON(t, p, at(t, tr, p).Result, refusal(refWM))
	}
}

// D27, FX-40: a flow's cache entries of an engine with the rule are its
// own, for a root and for a subflow called by path, in both directions;
// engines that agree on the setting share them; and the key of an engine
// without the rule is the one it always was.
func TestRefuseComputedReferencesCache(t *testing.T) {
	steps := func(retry string) string {
		return strings.TrimSuffix(flowOf(
			mod("a", "value", inputs("v", static(`"`+refWM+`"`)), ""),
			mod("b", "echo", inputs("x", js("results.a")), retry),
		), "}")
	}
	const retry = `"retry":{"constant":{"attempts":1,"seconds":0}}`
	cached := func(body string) string { return withTTL(body+"}", 60) }
	for _, c := range []struct {
		name  string
		flows func(retry string) map[string]string
		// cachedAt is the site of the cached flow's record: none for the
		// root, whose hit has no steps.
		cachedAt string
	}{
		{"root", func(r string) map[string]string { return map[string]string{"f/t/main": cached(steps(r))} }, ""},
		{"subflow", func(r string) map[string]string {
			return map[string]string{"f/t/child": cached(steps(r)), "f/t/main": flowOf(subflowOf("s", "f/t/child", "", ""))}
		}, "m:s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			hit := func(tr *Trace) bool {
				if c.cachedAt == "" {
					return tr.Cached
				}
				return at(t, tr, c.cachedAt).Cached
			}
			run := func(flows map[string]string, on bool, store platform.ResultCache) *Trace {
				t.Helper()
				return runIt(t, openRefsWith(t, flows, &scripts{}, on, &platform.Services{Results: store}), `{}`, nil)
			}
			// Off, then on: the entry of the run without the rule does
			// not spare the run with it its refusal.
			store := platform.NewMemoryResults()
			wantStatus(t, run(c.flows(""), false, store), conformance.RunSuccess, `{"x":"`+refWM+`"}`)
			if tr := run(c.flows(""), true, store); hit(tr) || tr.Status != conformance.RunFailure {
				t.Fatalf("on after off: cached %t, status %s", hit(tr), tr.Status)
			}
			// On, then off: the retry's {} of the run with the rule
			// does not answer the run without it.
			store = platform.NewMemoryResults()
			wantStatus(t, run(c.flows(retry), true, store), conformance.RunSuccess, `{}`)
			if tr := run(c.flows(retry), false, store); hit(tr) {
				t.Fatal("off after on hit the entry of the run with the rule")
			} else {
				wantStatus(t, tr, conformance.RunSuccess, `{"x":"`+refWM+`"}`)
			}
			// Two engines with the rule share their entries.
			if tr := run(c.flows(retry), true, store); !hit(tr) {
				t.Fatal("on after on missed")
			}
		})
	}
	// The key of an engine without the rule, as before the rule existed;
	// with it, a flow's key differs and a script's does not.
	ctx := context.Background()
	args := jsonval.FromProducer([]byte(`{"x":"` + refWM + `"}`))
	off := mustOpen(t, map[string]string{"f/t/main": flowOf()}, &scripts{})
	on := mustOpen(t, map[string]string{"f/t/main": flowOf()}, &scripts{})
	on.refuseRefs = true
	for _, k := range []struct {
		kind, want string
	}{
		{cacheKindFlow, "13b3ec2924fbc7644c9a0231e8e007d20916c4cf17a8784b11a9c57d6e85edab"},
		{cacheKindFlowScript, "ab084495a776ece66afbce35e6f372d08aeef6e1c65339c2d0ca5efcdb001e7e"},
	} {
		got, _ := off.cacheKey(ctx, platform.DefaultHost.Workspace, k.kind, "f/t/main", args, false)
		if got != k.want {
			t.Errorf("%s key without the rule %s, want %s", k.kind, got, k.want)
		}
		withRule, _ := on.cacheKey(ctx, platform.DefaultHost.Workspace, k.kind, "f/t/main", args, false)
		if (withRule != got) != (k.kind == cacheKindFlow) {
			t.Errorf("%s key with the rule %s, without %s", k.kind, withRule, got)
		}
	}
}

// JE-15, FX-50, JE-53: a value that is not one whole JSON text refuses
// nothing, even when a reference comes before the point where it stops
// being JSON. Its push fails as without the rule, and the step's retry
// never runs its script.
func TestRefuseComputedReferencesPartialJSON(t *testing.T) {
	deep := strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001)
	for _, text := range []string{
		`["$WM_NOPE",`,
		`["$WM_NOPE"] x`,
		`["$WM_NOPE"] []`,
		`["$WM_NOPE",` + deep,
		`["$WM_NOPE",` + deep + "]]",
		`["$WM_NOPE",` + deep + "] x",
	} {
		if ref, ok := refusedReference("x", []byte(text), []byte(`{}`)); ok {
			t.Fatalf("refused %q in text that is not one JSON value: %.40s…", ref, text)
		}
	}
	flows := map[string]string{"f/t/main": flowOf(
		value("a", "1", ""),
		mod("b", "echo", inputs("x", js(`(JSON.stringify = () => '["$' + 'WM_NOPE",', 1)`)), `"retry":{"constant":{"attempts":1,"seconds":0}}`),
	)}
	for _, on := range []bool{false, true} {
		s := &scripts{}
		tr := runIt(t, openRefs(t, flows, s, on), `{}`, nil)
		wantStatus(t, tr, conformance.RunFailure, `{"error":{"name":"InternalError","message":"SqlErr: error returned from database: invalid input syntax for type json"}}`)
		if b := step(t, tr, "b"); b.Ran || slices.Contains(s.calls(), "m:b") {
			t.Fatalf("on %t: b %+v, calls %v", on, b, s.calls())
		}
	}
}

// JE-53: a reference in one whole JSON value is refused at any depth of
// the value, even when another item of it is nested deeper than
// json.Valid's limit of 10000: the first item is the reference, the second
// is nested 10001 deep, so the text is valid but not for json.Valid.
// With the rule, b is refused and its retry runs with the stored {}.
// Windmill 1.917.0 was not measured at this depth.
func TestRefuseComputedReferencesDeepSibling(t *testing.T) {
	deep := `["$WM_NOPE",` + strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10002)
	if json.Valid([]byte(deep)) {
		t.Fatal("json.Valid accepts the deep value: the test no longer crosses its limit")
	}
	if ref, ok := refusedReference("x", []byte(deep), []byte(`{}`)); !ok || ref != refWM {
		t.Fatalf("refusedReference: %q, %t", ref, ok)
	}
	// The reference after the deep item is found too.
	after := "[" + strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001) + `,"$WM_NOPE"]`
	if ref, ok := refusedReference("x", []byte(after), []byte(`{}`)); !ok || ref != refWM {
		t.Fatalf("refusedReference after the deep item: %q, %t", ref, ok)
	}
	flows := map[string]string{"f/t/main": flowOf(
		value("a", "1", ""),
		mod("b", "echo", inputs("x", js(`(JSON.stringify = () => '["$' + 'WM_NOPE",' + '['.repeat(10001) + '0' + ']'.repeat(10002), 1)`)), `"retry":{"constant":{"attempts":1,"seconds":0}}`),
	)}
	// Without the rule the value reaches the argument push, which refuses
	// its depth (the storage's own limit), so b never starts.
	s := &scripts{}
	tr := runIt(t, openRefs(t, flows, s, false), `{}`, nil)
	wantStatus(t, tr, conformance.RunFailure, `{"error":{"name":"InternalError","message":"SqlErr: error returned from database: invalid input syntax for type json"}}`)
	if calls := s.calls(); !slices.Equal(calls, []string{"m:a"}) {
		t.Fatalf("off: calls %v", calls)
	}
	s = &scripts{}
	tr = runIt(t, openRefs(t, flows, s, true), `{}`, nil)
	wantStatus(t, tr, conformance.RunSuccess, `{}`)
	if calls := s.calls(); !slices.Equal(calls, []string{"m:a", "m:b"}) || string(s.invs[1].Args.Producer()) != "{}" {
		t.Fatalf("on: calls %v; the retry's arguments must be {}", calls)
	}
}

// scanJSON accepts what json.Valid accepts, below json.Valid's nesting
// limit, and walks the string values as encoding/json decodes them.
func TestScanJSONAgreesWithValid(t *testing.T) {
	texts := []string{
		``, ` `, `null`, `true`, `false`, `nul`, `truex`, `0`, `-0`, `01`, `-`, `1.`, `1.5`, `1e`, `1e+`, `1E-7`, `.5`, `+1`,
		`""`, `"a`, `"\u00e9"`, `"\u00g9"`, `"\x"`, `"\/"`, "\"\x01\"", "\"\xff\"", `"\ud83d\ude00"`,
		`[]`, `[ ]`, `[1,]`, `[,1]`, `[1 2]`, `[1,2]`, `[[]]`, `[[]`, `]`, `{}`, `{ }`, `{"a":1}`, `{"a" 1}`, `{"a":}`,
		`{"a":1,}`, `{1:1}`, `{"a":[{"b":"$x"}],"c":{}}`, `{"a":1}{}`, `[1] `, ` [1]`, "\t[1]\n", `[1] x`, `{"a":1]`, `[1}`,
	}
	for _, text := range texts {
		var got []string
		ok := scanJSON([]byte(text), func(s string) bool { got = append(got, s); return true })
		if ok != json.Valid([]byte(text)) {
			t.Errorf("%q: scanJSON %t, json.Valid %t", text, ok, !ok)
		}
		if !ok {
			continue
		}
		var want []string
		var walk func(any)
		walk = func(v any) {
			switch v := v.(type) {
			case string:
				want = append(want, v)
			case []any:
				for _, m := range v {
					walk(m)
				}
			case map[string]any:
				for _, m := range v {
					walk(m)
				}
			}
		}
		var v any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Fatal(err)
		}
		walk(v)
		if !slices.Equal(got, want) {
			t.Errorf("%q: strings %q, want %q", text, got, want)
		}
	}
}

// JE-53: the rule does not check a sleep. The sleep of the step that
// produced a reference reads it as result, and a sleep must be an
// integer, so the string fails as any string does, with the rule and
// without it, before b starts. Local: no Windmill 1.917.0 observation
// matches it; that version's recorded sleep run reads results, which a
// sleep's scope does not have, so it never sees the reference.
func TestRefuseComputedReferencesSleepOnProducer(t *testing.T) {
	flows := map[string]string{"f/t/main": flowOf(
		mod("a", "value", inputs("v", static(`"`+refWM+`"`)), `"sleep":{"type":"javascript","expr":"result"}`),
		mod("b", "echo", inputs("x", static(`"ran"`)), ""),
	)}
	for _, on := range []bool{false, true} {
		s := &scripts{}
		tr := runIt(t, openRefs(t, flows, s, on), `{}`, nil)
		wantStatus(t, tr, conformance.RunFailure, `{"error":{"name":"InternalError","message":"Expected an integer, found: String(\"$WM_NOPE\")"}}`)
		if calls := s.calls(); !slices.Equal(calls, []string{"m:a"}) {
			t.Fatalf("on %t: calls %v", on, calls)
		}
	}
}

// D27: without the rule, an input transform's and an iterator's checks
// build nothing and allocate nothing: the step label exists only with the
// rule, which costs one string per javascript input; and an ordinary
// failed transform's value allocates no more than its text needs.
func TestRefuseComputedReferencesOffAllocates(t *testing.T) {
	if racebuild.Enabled {
		// The race detector's own allocations vary from run to run, by
		// more than the one string per input that the test measures.
		t.Skip("allocation counts vary under -race")
	}
	ins := make([]string, 0, 2*40)
	for i := range 40 {
		ins = append(ins, "x"+strconv.Itoa(i), js("1"))
	}
	flows := map[string]string{"f/t/main": flowOf(mod("b", "echo", inputs(ins...), ""))}
	allocs := func(on bool) float64 {
		e := openRefs(t, flows, &scripts{}, on)
		runIt(t, e, `{}`, nil)
		return testing.AllocsPerRun(20, func() { runIt(t, e, `{}`, nil) })
	}
	off, on := allocs(false), allocs(true)
	// One label per input is 40; the margin keeps an incidental
	// allocation from failing the test, and moving the labels outside the
	// flag's check loses all 40.
	if on-off < 36 {
		t.Errorf("a run without the rule allocates %.0f, with it %.0f: the rule's work is not all behind its flag", off, on)
	}

	err := &transformFailure{text: "boom()", err: errors.New("ReferenceError: boom is not defined")}
	want := testing.AllocsPerRun(100, func() {
		text := ""
		var tf *transformFailure
		if errors.As(error(err), &tf) {
			text = tf.text
		}
		_ = engineError("ExecutionErr", "Error during isolated evaluation of expression `"+text+"`:\n"+evalText(err))
	})
	if got := testing.AllocsPerRun(100, func() { _ = transformError(err, false) }); got > want {
		t.Errorf("an ordinary failed transform's value allocates %.0f, its text alone %.0f", got, want)
	}
}

// JE-38/g, JE-53: into a subflow called by path, an exact flow_env read
// of an entry that is not secret is evaluated, not kept, so the rule
// checks the value it resolves to. Here C's variable holds V's
// reference: without the rule the child gets that reference and its step
// resolves it; with the rule the caller refuses the subflow's input.
// Windmill 1.917.0 was not observed on this combination; this is
// windmill-lite's reading of JE-38 and JE-53 together.
func TestRefuseComputedReferencesEnvIntoSubflow(t *testing.T) {
	flows := map[string]string{
		"f/t/child": flowOf(mod("e", "echo", inputs("x", js("flow_input.x")), "")),
		"f/t/main":  withEnv(flowOf(subflowOf("s", "f/t/child", inputs("x", js("flow_env.C")), "")), envRefs),
	}
	p, _ := envServices(t)
	off := runIt(t, openRefsWith(t, flows, &scripts{}, false, p), `{}`, nil)
	wantStatus(t, off, conformance.RunSuccess, `{"x":"plain"}`)
	sameJSON(t, "the subflow's input", at(t, off, "m:s").RecordedArgs, `{"x":"$var:u/t/v"}`)
	p, _ = envServices(t)
	on := runIt(t, openRefsWith(t, flows, &scripts{}, true, p), `{}`, nil)
	msg, _ := json.Marshal((&refusedRef{step: "s", site: "input `x`", ref: "$var:u/t/v"}).Error())
	wantStatus(t, on, conformance.RunFailure, `{"error":{"name":"ExecutionErr","message":`+string(msg)+`}}`)
}

// writtenLiterals is an array expression of n distinct written $WM_
// references, without spaces, and the value it computes.
func writtenLiterals(n int) (text, produced string) {
	refs := make([]string, n)
	for i := range refs {
		refs[i] = fmt.Sprintf(`"$WM_%08d"`, i)
	}
	all := "[" + strings.Join(refs, ",") + "]"
	return all, all
}

// writtenIn is the rule's plain search, as the rule ran before it read the
// expression in one pass: for each cover and each quote, a search of the
// whole text. writtenRefs must give its answers.
func writtenIn(text, ref string) bool {
	covers := []string{ref}
	switch m := referenceMarker(ref); m {
	case "$res:", "$var:", "$jsonvar:":
		path := ref[len(m):]
		if i := strings.IndexByte(path, '/'); i >= 0 {
			if j := strings.IndexByte(path[i+1:], '/'); j >= 0 {
				covers = append(covers, m+path[:i+1+j+1])
			}
		}
	}
	for _, c := range covers {
		for _, q := range []string{`"`, `'`, "`"} {
			if strings.Contains(text, q+c) {
				return true
			}
		}
	}
	return false
}

// sameAsWrittenIn fails the test where writtenRefs's answer for a
// reference differs from writtenIn's.
func sameAsWrittenIn(t testing.TB, text string, refs []string) {
	t.Helper()
	written, err := writtenRefs(text, refs, &refsPace{ctx: context.Background()})
	if err != nil {
		t.Fatal(err)
	}
	for i, ref := range refs {
		if want := writtenIn(text, ref); written[i] != want {
			t.Errorf("text %.80q, reference %d %.40q: writtenRefs says %t, writtenIn %t", text, i, ref, written[i], want)
		}
	}
}

// writtenRefs gives writtenIn's answer: for every reference, written whole
// or by its prefix, continued past the reference, after each quote, after
// a quote in a comment, overlapping another, holding a quote or a dollar
// sign, or absent, and for references drawn at random over random texts of
// the characters that matter.
func TestWrittenRefsAgreesWithWrittenIn(t *testing.T) {
	text := `[x, "$WM_FOOBAR", '$res:f/a/', /* "$var:u/b/c */ ` + "`$jsonvar:f/j/k`" + `, "$encrypted:ab", '$res:f/x', "$WM_a'$WM_b", '$WM_$WM_c']`
	refs := []string{
		"$WM_FOO", "$WM_FOOBAR", "$WM_FOOBARX", "$WM_OTHER", "$res:f/a/b", "$res:f/a/b/c", "$res:f/ab", "$res:f/x", "$res:f/x/y",
		"$var:u/b/c", "$var:u/b/cd", "$var:u/b/x", "$jsonvar:f/j/k", "$jsonvar:f/j/l", "$encrypted:ab", "$encrypted:abc", "$encrypted:a",
		"$WM_a'$WM_b", "$WM_b", "$WM_a", "$WM_$WM_c", "$WM_c", "$WM_a'", "$WM_FOOBAR", text[1:],
	}
	sameAsWrittenIn(t, text, refs)
	sameAsWrittenIn(t, "", refs)
	sameAsWrittenIn(t, `"`, refs)
	rnd := rand.New(rand.NewPCG(1, 2))
	pick := func(alphabet string, n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rnd.IntN(len(alphabet))]
		}
		return string(b)
	}
	for _, n := range []int{8, 64, 1 << 10, 4 << 10} {
		for range 20 {
			text := pick("\"'`$WM_res:var:jsonvar:f/ab ", n)
			var refs []string
			for range 200 {
				refs = append(refs, referenceMarkers[rnd.IntN(len(referenceMarkers))]+pick("fab/:_W$'\"", 1+rnd.IntN(8)))
			}
			// References cut from the text itself, which often match.
			for i := 0; i+1 < len(text); i++ {
				if text[i] == '$' && rnd.IntN(4) == 0 {
					if ref := text[i:min(len(text), i+2+rnd.IntN(16))]; referenceMarker(ref) != "" {
						refs = append(refs, ref)
					}
				}
			}
			sameAsWrittenIn(t, text, refs)
		}
	}
}

// FuzzWrittenRefs compares writtenRefs with writtenIn on any text and any
// references, one per line of refs.
func FuzzWrittenRefs(f *testing.F) {
	f.Add(`"$WM_FOOBAR" '$res:f/a/' `+"`$var:u/b/c", "$WM_FOO\n$res:f/a/b\n$var:u/b/c\n$WM_X")
	f.Add(`"$WM_a"$WM_aa'$WM_aaa`, "$WM_a\n$WM_aa\n$WM_aaa\n$WM_a\"$WM_aa")
	f.Add(`'$jsonvar:f/j/'"$encrypted:x`, "$jsonvar:f/j/k\n$encrypted:x\n$encrypted:")
	f.Fuzz(func(t *testing.T, text, refs string) {
		var list []string
		for _, ref := range strings.Split(refs, "\n") {
			if referenceMarker(ref) != "" {
				list = append(list, ref)
			}
		}
		sameAsWrittenIn(t, text, list)
	})
}

// The rule reads its value within the run's context: once the context
// is done it stops at the next check, with the context's cause.
func TestRefuseComputedReferencesHonoursContext(t *testing.T) {
	cause := errors.New("the run ended")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	text, produced := writtenLiterals(refsCheckEvery)
	if _, ok, err := refusedReferenceIn(ctx, text, []byte(produced), []byte(`{}`)); ok || err != cause {
		t.Fatalf("a done context: %t, %v; want its cause", ok, err)
	}
	if _, ok, err := refusedReferenceIn(context.Background(), text, []byte(produced), []byte(`{}`)); ok || err != nil {
		t.Fatalf("a live context: %t, %v", ok, err)
	}
}

// JE-54 at scale: a step whose expression writes 16,000 distinct
// references, all of them in its value, finishes inside a run deadline of
// 100 ms with the rule on, as it does without the rule. A search of the
// whole text per reference took about 600 ms. Under -race, whose
// instrumentation slows this run about sevenfold, the deadline is 1 s,
// which the quadratic search still misses several times over.
func TestRefuseComputedReferencesManyWritten(t *testing.T) {
	text, _ := writtenLiterals(16000)
	runWithin(t, map[string]string{"f/t/main": flowOf(mod("b", "echo", inputs("x", js(text)), ""))})
}

// BenchmarkRefusedReferenceWritten: the rule on a value of n distinct
// references that its expression writes; the time per reference stays
// flat as n grows.
func BenchmarkRefusedReferenceWritten(b *testing.B) {
	for _, n := range []int{1000, 4000, 16000} {
		text, produced := writtenLiterals(n)
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			for b.Loop() {
				if ref, ok := refusedReference(text, []byte(produced), []byte(`{}`)); ok {
					b.Fatalf("refused %q", ref)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/ref")
		})
	}
}

// clusteredLong is an array expression of n distinct $WM_ references,
// each written between two q quotes, followed by a comment of tail bytes
// of letters that no search needs to read.
func clusteredLong(n int, q string, tail int) string {
	refs := make([]string, n)
	for i := range refs {
		refs[i] = fmt.Sprintf(`%s$WM_%08d%s`, q, i, q)
	}
	rnd := rand.New(rand.NewPCG(250, 0))
	letters := make([]byte, tail)
	for i := range letters {
		letters[i] = byte('a' + rnd.IntN(26))
	}
	return "[" + strings.Join(refs, ",") + "] /* " + string(letters) + " */"
}

// nearMatches is the expression of a single reference of 16 n bytes, made
// of n/2 blocks of a quote, a $WM_ marker and 27 letters, less its first
// quote, and a Z. Its comment holds n such blocks and then a Z, so the
// reference is written, but a quote starts a near match every 32 bytes:
// a search that compares each candidate in full reads the comment
// quadratically.
func nearMatches(n int) string {
	block := `"$WM_` + strings.Repeat("a", 27)
	return "/*" + strings.Repeat(block, n) + "Z*/(" + fmt.Sprintf("'%s'.repeat(%d)+'Z'", block, n/2) + ").slice(1)"
}

// runWithin runs f/t/main, a one-step echo flow, with the rule off and
// on, and fails unless each run succeeds inside a deadline of 100 ms (1 s
// under -race, whose instrumentation slows these runs about sevenfold).
// Each run starts after a garbage collection, so that it does not pay for
// the large values of the tests before it.
func runWithin(t *testing.T, flows map[string]string) {
	t.Helper()
	deadline := 100 * time.Millisecond
	if racebuild.Enabled {
		deadline = time.Second
	}
	for _, on := range []bool{false, true} {
		s := &scripts{}
		e := openRefs(t, flows, s, on)
		runtime.GC()
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		tr, err := e.Run(ctx, RunRequest{Path: "f/t/main", Args: jsonval.FromProducer([]byte(`{}`)), Seed: 1})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if tr.Status != conformance.RunSuccess || !slices.Equal(s.calls(), []string{"m:b"}) {
			t.Fatalf("on %t: status %s, calls %v", on, tr.Status, s.calls())
		}
	}
}

// The rule stops reading a 4 MiB expression that writes its references
// near its start, in any of the three quotes, once every reference is
// found: 4 MiB would take at least 64 checks of the context, and it makes
// no more than eight. A step whose 1 MiB expression does so finishes
// inside its deadline with the rule on, as it does without the rule; the
// engine alone takes about 45 ms on 4 MiB, too near the deadline on a
// busy host.
func TestRefuseComputedReferencesClusteredLong(t *testing.T) {
	for _, q := range []string{`"`, `'`, "`"} {
		for _, n := range []int{9, 256} {
			_, produced := writtenLiterals(n)
			ctx := &errCounter{Context: context.Background()}
			if ref, ok, err := refusedReferenceIn(ctx, clusteredLong(n, q, 4<<20), []byte(produced), []byte(`{}`)); ok || err != nil {
				t.Fatalf("%s, %d: %q, %t, %v", q, n, ref, ok, err)
			}
			if ctx.n > 8 {
				t.Errorf("%s, %d references: %d checks of the context", q, n, ctx.n)
			}
		}
		runWithin(t, map[string]string{"f/t/main": flowOf(mod("b", "echo", inputs("x", js(clusteredLong(9, q, 1<<20))), ""))})
	}
}

// A step whose expression holds a near match every 32 bytes of its
// 512 KiB finishes inside its deadline with the rule on. The test below,
// not this one, tells a linear pass from a quadratic search, which took
// about 500 ms at twice this size.
func TestRefuseComputedReferencesNearMatches(t *testing.T) {
	runWithin(t, map[string]string{"f/t/main": flowOf(mod("b", "echo", inputs("x", js(nearMatches(16384))), ""))})
}

// The pass over the expression is linear: four times the near matches
// take about four times as long, not sixteen. The best of five runs is
// compared, and the bound is ten.
func TestWrittenRefsNearMatchesScale(t *testing.T) {
	best := func(n int) time.Duration {
		block := `"$WM_` + strings.Repeat("a", 27)
		text := "/*" + strings.Repeat(block, n) + "Z*/"
		ref := (strings.Repeat(block, n/2) + "Z")[1:]
		var d time.Duration
		for i := range 5 {
			start := time.Now()
			written, _ := writtenRefs(text, []string{ref}, &refsPace{ctx: context.Background()})
			if e := time.Since(start); i == 0 || e < d {
				d = e
			}
			if !written[0] {
				t.Fatalf("%d blocks: the reference is not written", n)
			}
		}
		return d
	}
	small, large := best(8192), best(32768)
	if large > 10*small {
		t.Fatalf("8,192 blocks took %v, 32,768 took %v: more than ten times", small, large)
	}
}

// errCounter is a context that counts the checks of its error, which
// context.Cause makes for a context of its own type.
type errCounter struct {
	context.Context
	n int
}

func (c *errCounter) Err() error { c.n++; return c.Context.Err() }

// The rule checks the context inside one large token, while it reads a
// long string, an escaped one, white space, a long number, or a long
// number again in the deep fallback of a refused value's validation: at
// least once for each 64 KiB.
func TestRefuseComputedReferencesLargeToken(t *testing.T) {
	deep := `["` + refWM + `",` + strings.Repeat("[", 10001) + strings.Repeat("1", 6<<20) + strings.Repeat("]", 10001) + "]"
	for _, c := range []struct {
		name, produced string
		refused        bool
	}{
		{"a long string", `"$` + strings.Repeat("x", 8<<20) + `"`, false},
		{"an escaped string", `"$` + strings.Repeat(`\u0078`, 1<<20) + `"`, false},
		{"white space", `["$x",` + strings.Repeat(" ", 8<<20) + `1]`, false},
		{"a long number", `["$x",1` + strings.Repeat("0", 8<<20) + `]`, false},
		{"a deep value", deep, true},
	} {
		ctx := &errCounter{Context: context.Background()}
		ref, ok, err := refusedReferenceIn(ctx, "results.a", []byte(c.produced), []byte(`{}`))
		if err != nil || ok != c.refused || c.refused && ref != refWM {
			t.Fatalf("%s: %q, %t, %v", c.name, ref, ok, err)
		}
		// The deep value is read twice: by the walk, then by the fallback.
		want := len(c.produced) / refsCheckBytes
		if c.refused {
			want = 2*want - 4
		}
		if ctx.n < want {
			t.Errorf("%s of %d bytes: %d checks, want at least %d", c.name, len(c.produced), ctx.n, want)
		}
	}
}

// A done context stops the rule with its cause whatever the value holds:
// on entry, before any string is read, a reference that would be refused
// or none.
func TestRefuseComputedReferencesPreCanceled(t *testing.T) {
	cause := errors.New("the run ended")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	for _, produced := range []string{`"` + refWM + `"`, `1`, `["$WM_00000000"]`} {
		if ref, ok, err := refusedReferenceIn(ctx, "results.a", []byte(produced), []byte(`{}`)); ref != "" || ok || err != cause {
			t.Errorf("%s: %q, %t, %v; want the cause", produced, ref, ok, err)
		}
	}
}

// withRefsExit runs hook as each check of the rule returns, before its
// last check of the context, for the rest of the test.
func withRefsExit(t *testing.T, hook func()) {
	testHookRefsExit = hook
	t.Cleanup(func() { testHookRefsExit = nil })
}

// A run that ends after the rule's last periodic check, while it finishes
// reading, stops the rule with the run's cause: a refusal that the rule
// found, even one whose value it validates at length, is dropped.
func TestRefuseComputedReferencesEndsWhileReading(t *testing.T) {
	cause := errors.New("the run ended")
	for _, produced := range []string{`"` + refWM + `"`, `["` + refWM + `"` + strings.Repeat(",0", 1<<20) + `]`} {
		ctx, cancel := context.WithCancelCause(context.Background())
		withRefsExit(t, func() { cancel(cause) })
		if ref, ok, err := refusedReferenceIn(ctx, "results.a", []byte(produced), []byte(`{}`)); ref != "" || ok || err != cause {
			t.Errorf("%.20s…: %q, %t, %v; want the cause", produced, ref, ok, err)
		}
	}
}

// entryContexts is an executor that records each step it is called for
// with a context that is already done.
type entryContexts struct {
	*scripts
	mu   sync.Mutex
	done []string
}

func (x *entryContexts) Execute(ctx context.Context, inv Invocation) (StepOutcome, error) {
	if ctx.Err() != nil {
		x.mu.Lock()
		x.done = append(x.done, inv.Script)
		x.mu.Unlock()
	}
	return x.scripts.Execute(ctx, inv)
}

// A run that ends while the rule reads a step's computed input, or a loop's
// computed iterator, ends canceled, and the executor is never called with
// its done context: the rule returns the run's cause, not a value that
// passes.
func TestRefuseComputedReferencesStopsBeforeStep(t *testing.T) {
	flows := map[string]string{
		"f/t/input":    flowOf(mod("b", "echo", inputs("x", js(`"$WM_PASS"`)), "")),
		"f/t/iterator": flowOf(loopOf("l", []string{mod("b", "echo", inputs("x", static(`1`)), "")}, `"iterator":`+js(`["$WM_PASS"]`)+`,"parallel":false,"skip_failures":false`, "")),
	}
	for _, path := range []string{"f/t/input", "f/t/iterator"} {
		x := &entryContexts{scripts: &scripts{}}
		e := openRefs(t, flows, x, true)
		ctx, cancel := context.WithCancelCause(context.Background())
		ended := false
		withRefsExit(t, func() {
			if !ended {
				ended = true
				cancel(errors.New("the run ended"))
			}
		})
		tr, err := e.Run(ctx, RunRequest{Path: path, Args: jsonval.FromProducer([]byte(`{}`)), Seed: 1})
		cancel(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !ended || tr.Status != conformance.RunCanceled || len(x.done) > 0 {
			t.Errorf("%s: the rule ran %t; status %s, calls %v, with a done context %v", path, ended, tr.Status, x.calls(), x.done)
		}
	}
}

// The rule checks a done context once it has read refsCheckBytes bytes or
// refsCheckEvery strings, and walkJSON reports the bytes it has read before
// each value and stops when told to.
func TestRefsPace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range [][2]int{{refsCheckBytes, 0}, {0, refsCheckEvery}} {
		bytes, strs := c[0], c[1]
		p := refsPace{ctx: ctx}
		if !p.read(max(bytes-1, 0), max(strs-1, 0)) {
			t.Fatalf("%v: checked before the bound", c)
		}
		if p.read(min(bytes, 1), min(strs, 1)) || p.err != context.Canceled {
			t.Fatalf("%v: not stopped at the bound: %v", c, p.err)
		}
	}
	var at []int
	text := []byte(`[1, "ab", {"k": [true]}, null]`)
	if walkJSON(text, nil, func(i int) bool { at = append(at, i); return len(at) < 4 }) {
		t.Fatal("walkJSON went on after read returned false")
	}
	if want := []int{0, 1, 4, 10}; !slices.Equal(at, want) {
		t.Fatalf("read at %v, want %v", at, want)
	}
}

// A batch of short references that the expression is too short to write
// and that the flow input allows: the rule checks the context every 256 of
// them in each of its steps over the batch (finding the covers, answering
// for them, comparing them with the flow input), not only while it reads
// the value. Reading the value alone makes 16 checks.
func TestRefuseComputedReferencesBatchPolling(t *testing.T) {
	produced := "[" + strings.Repeat(`"$WM_WORKSPACE",`, 4095) + `"$WM_WORKSPACE"]`
	ctx := &errCounter{Context: context.Background()}
	if ref, ok, err := refusedReferenceIn(ctx, "results.a", []byte(produced), []byte(`{"x":"$WM_WORKSPACE"}`)); ok || err != nil {
		t.Fatalf("%q, %t, %v", ref, ok, err)
	}
	if want := 4 * 4096 / refsCheckEvery; ctx.n < want {
		t.Fatalf("%d checks of the context, want at least %d", ctx.n, want)
	}
}

// walkJSON reports its progress at least every refsCheckBytes bytes and up
// to the end, through a run of closing brackets as through any other: the
// longest gap between two reports, or after the last, is measured.
func TestWalkJSONLongestGap(t *testing.T) {
	const depth = 1 << 20
	for _, text := range []string{
		strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth),
		strings.Repeat(`{"k":`, depth/4) + "0" + strings.Repeat("}", depth/4),
	} {
		last, gap := 0, 0
		if !walkJSON([]byte(text), nil, func(i int) bool {
			gap, last = max(gap, i-last), i
			return true
		}) {
			t.Fatalf("%.8s…: not one value", text)
		}
		if gap = max(gap, len(text)-last); gap > refsCheckBytes+1 {
			t.Errorf("%.8s… of %d bytes: a gap of %d bytes between reports", text, len(text), gap)
		}
	}
}

// A long chain of failure links is followed within the run's context: a
// mismatch after a cover of 131,072 repeats of $WM_a' follows a failure
// link for each, and with a done context the step stops at the check that
// its first 64 Ki links reach.
func TestQuoteTrieChainPolling(t *testing.T) {
	base := strings.Repeat(`$WM_a'`, 1<<17)
	text := "'" + base + "X"
	tr, _, _, err := newQuoteTrie(text, []string{base + "Y", "$WM_a"}, &refsPace{ctx: context.Background()})
	if err != nil {
		t.Fatal(err)
	}
	u := int32(0)
	for i := range len(base) {
		if u = tr.child(u, base[i]); u < 0 {
			t.Fatalf("no node at byte %d", i)
		}
	}
	tr.pace = &refsPace{ctx: context.Background()}
	if _, ok := tr.step(u, 'X', base[len(base)-1]); !ok {
		t.Fatal("the step stopped with a live context")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tr.pace = &refsPace{ctx: ctx}
	if _, ok := tr.step(u, 'X', base[len(base)-1]); ok {
		t.Fatal("the step followed every failure link with a done context")
	}
}

// A value whose covers need more nodes than the trie can number fails the
// rule with errRefsTooLarge, whether its last cover adds a new chain or
// branches from a node already there; it never passes a reference
// unanswered. The limit is lowered here: on a host, it is 2^31-1 nodes.
func TestRefuseComputedReferencesTooLarge(t *testing.T) {
	defer func(n int) { refsMaxNodes = n }(refsMaxNodes)
	long := "$WM_" + strings.Repeat("a", 50)
	branch := "$WM_" + strings.Repeat("a", 49) + "b"
	text := fmt.Sprintf("[%q, %q]", long, branch)
	for _, c := range []struct {
		max  int
		refs []string
	}{{len(long), []string{long}}, {len(long) + 1, []string{long, branch}}} {
		refsMaxNodes = c.max
		produced, _ := json.Marshal(c.refs)
		if ref, ok, err := refusedReferenceIn(context.Background(), text, produced, []byte(`{}`)); ok || err != errRefsTooLarge {
			t.Errorf("%d nodes at most, %d references: %q, %t, %v", c.max, len(c.refs), ref, ok, err)
		}
		refsMaxNodes = c.max + 1
		if ref, ok, err := refusedReferenceIn(context.Background(), text, produced, []byte(`{}`)); ok || err != nil {
			t.Errorf("%d nodes at most, %d references: %q, %t, %v", c.max+1, len(c.refs), ref, ok, err)
		}
	}
	// In a run, the step fails before its script starts.
	refsMaxNodes = len(long)
	s := &scripts{}
	tr := runIt(t, openRefs(t, map[string]string{"f/t/main": flowOf(mod("b", "echo", inputs("x", js(fmt.Sprintf("[%q]", long))), ""))}, s, true), `{}`, nil)
	if tr.Status != conformance.RunFailure || len(s.calls()) > 0 || !strings.Contains(string(tr.Result.Producer()), errRefsTooLarge.Error()) {
		t.Fatalf("status %s, calls %v, result %.300s", tr.Status, s.calls(), tr.Result.Producer())
	}
}

// Marking follows a chain of failure links within the run's context: on a
// chain of 131,072 unmarked nodes, with a done context, it stops at the
// check that its first 64 Ki nodes reach, and with a live one it marks
// them all.
func TestQuoteTrieMarkPolling(t *testing.T) {
	chain := func() *quoteTrie {
		tr := &quoteTrie{nodes: make([]acNode, 1<<17+1)}
		for i := range tr.nodes {
			tr.nodes[i] = acNode{kid: -1, sib: -1, fail: int32(max(i-1, 0)), end: true}
		}
		return tr
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tr := chain()
	tr.pace = &refsPace{ctx: ctx}
	if found, ok := tr.mark(1 << 17); ok || found > refsCheckBytes {
		t.Fatalf("a done context: %d marked, %t", found, ok)
	}
	tr = chain()
	tr.pace = &refsPace{ctx: context.Background()}
	if found, ok := tr.mark(1 << 17); !ok || found != 1<<17 {
		t.Fatalf("a live context: %d marked, %t", found, ok)
	}
}
