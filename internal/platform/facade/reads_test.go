package facade

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// fakeReads stands in for a real Windmill's reads: it holds resources and
// variables by path, in workspace ws, answers each forwarded read with
// true as JSON, and records what it got and whether its context had ended
// as each call began.
type fakeReads struct {
	mu        sync.Mutex
	resources map[string]platform.Resource
	variables map[string]platform.Variable
	// fail, when set, is the error of every record read.
	fail  error
	got   []string
	ended []bool
}

func (r *fakeReads) note(what string, ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, what)
	r.ended = append(r.ended, ctx.Err() != nil)
}

func (r *fakeReads) Resource(ctx context.Context, workspace, path string) (platform.Resource, bool, error) {
	r.note("resource "+workspace+" "+path, ctx)
	if r.fail != nil {
		return platform.Resource{}, false, r.fail
	}
	v, ok := r.resources[workspace+"/"+path]
	if !ok {
		v, ok = r.resources[path]
	}
	return v, ok, nil
}

func (r *fakeReads) Variable(ctx context.Context, workspace, path string) (platform.Variable, bool, error) {
	r.note("variable "+workspace+" "+path, ctx)
	if r.fail != nil {
		return platform.Variable{}, false, r.fail
	}
	v, ok := r.variables[workspace+"/"+path]
	if !ok {
		v, ok = r.variables[path]
	}
	return v, ok, nil
}

func (r *fakeReads) ForwardRead(ctx context.Context, path, query string) (*platform.Forwarded, error) {
	r.note("forward "+path+"?"+query, ctx)
	return &platform.Forwarded{Status: 200, ContentType: "application/json", Body: []byte("true")}, nil
}

func (r *fakeReads) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.got
	r.got, r.ended = nil, nil
	return out
}

// With remote reads, a read that no local source answers is the real
// Windmill's, interpolated as a local one is; the listing goes there with
// its query as sent, and so does an exists check of a path that no local
// source holds. Writes stay local. Without remote reads, the listing
// answers 501.
func TestRemoteReadRoutes(t *testing.T) {
	local := platform.NewStore()
	local.SetVariable("u/x/local", platform.Variable{Value: "here"})
	if err := local.SetResource("u/x/mine", platform.Resource{Type: "object", Value: json.RawMessage(`{"a":1}`)}); err != nil {
		t.Fatal(err)
	}
	remote := &fakeReads{
		resources: map[string]platform.Resource{"f/app/db": {Type: "postgresql", Value: json.RawMessage(`{"password":"$var:f/app/pw"}`)}},
		variables: map[string]platform.Variable{"f/app/pw": {Value: "s3cret", IsSecret: true}},
	}
	store := platform.NewMemoryResourceStore()
	f := newFacade(t, Config{Platform: &platform.Services{Resources: local, Variables: local, ResourceStore: store, Workspace: "ws", RemoteReads: remote}})
	f.Register("inv-a", "run-a", env("job-a", "root-a", "tok-a"))
	base := f.WarmOrigin() + "/api/w/ws/"
	for _, c := range []struct {
		path, body string
		status     int
		got        []string
	}{
		{"resources/get_value_interpolated/f/app/db", `{"password":"s3cret"}`, 200, []string{"resource ws f/app/db", "variable ws f/app/pw"}},
		{"resources/get_value/f/app/db", `{"password":"$var:f/app/pw"}`, 200, []string{"resource ws f/app/db"}},
		{"variables/get_value/f/app/pw", `"s3cret"`, 200, []string{"variable ws f/app/pw"}},
		{"variables/get_value/u/x/local", `"here"`, 200, nil},
		{"resources/get_value/u/x/mine", `{"a":1}`, 200, nil},
		{"resources/exists/u/x/mine", `true`, 200, nil},
		{"resources/exists/f/app/db", `true`, 200, []string{"forward /api/w/ws/resources/exists/f/app/db?"}},
		{"variables/exists/u/x/local", `true`, 200, nil},
		{"variables/exists/f/app/pw", `true`, 200, []string{"forward /api/w/ws/variables/exists/f/app/pw?"}},
		{"resources/list?per_page=2&page=1&resource_type=postgresql&resource_type=", `true`, 200, []string{"forward /api/w/ws/resources/list?per_page=2&page=1&resource_type=postgresql&resource_type="}},
	} {
		rep := intercept(f, "inv-a", "GET", base+c.path, nil, nil)
		if rep.Status != c.status || string(rep.Body) != c.body {
			t.Errorf("%s: %d %s, want %d %s", c.path, rep.Status, rep.Body, c.status, c.body)
		}
		if got := remote.take(); strings.Join(got, ";") != strings.Join(c.got, ";") {
			t.Errorf("%s: the real Windmill got %q, want %q", c.path, got, c.got)
		}
	}

	// Writes stay local, and read nothing there: a variable that only the
	// real Windmill holds is not found to update, its secrecy alone
	// included, and a state goes to the resource store.
	for _, body := range []string{`{"value":"new"}`, `{"is_secret":true}`, `{"is_secret":false}`} {
		rep := intercept(f, "inv-a", "POST", base+"variables/update/f/app/pw", map[string]string{"content-type": "application/json"}, []byte(body))
		if rep.Status != 404 {
			t.Errorf("an update %s of a remote variable: %d %s, want 404", body, rep.Status, rep.Body)
		}
	}
	rep := intercept(f, "inv-a", "POST", base+"resources/create", map[string]string{"content-type": "application/json"}, []byte(`{"path":"f/app/state","resource_type":"state","value":3}`))
	if rep.Status != 201 {
		t.Errorf("a state write: %d %s", rep.Status, rep.Body)
	}
	if r, ok, err := store.Get(context.Background(), "ws", "f/app/state"); err != nil || !ok || string(r.Value) != "3" {
		t.Errorf("the stored state: %+v %t %v", r, ok, err)
	}
	// A resource that only the real Windmill holds exists, as setState
	// checks first, but its update is a local 404.
	rep = intercept(f, "inv-a", "POST", base+"resources/update_value/f/app/db", map[string]string{"content-type": "application/json"}, []byte(`{"value":4}`))
	if rep.Status != 404 {
		t.Errorf("an update of a remote resource: %d %s, want 404", rep.Status, rep.Body)
	}
	if got := remote.take(); len(got) != 0 {
		t.Errorf("the writes reached the real Windmill: %q", got)
	}

	// A read of an invocation that has ended reaches the real Windmill
	// with its context ended, so nothing is sent.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := f.register("inv-b", "run-b", env("job-b", "root-b", "tok-b"), nil, nil, ctx, nil)
	defer s.End()
	intercept(f, "inv-b", "GET", base+"variables/get_value/f/app/pw", nil, nil)
	remote.mu.Lock()
	ended := append([]bool(nil), remote.ended...)
	remote.mu.Unlock()
	if len(ended) != 1 || !ended[0] {
		t.Errorf("a read after its invocation ended began with its context ended: %v", ended)
	}

	// Without remote reads, the listing is not served.
	plain := newFacade(t, Config{Platform: &platform.Services{Resources: local, Variables: local}})
	plain.Register("inv-c", "run-c", env("job-c", "root-c", "tok-c"))
	if rep := intercept(plain, "inv-c", "GET", plain.WarmOrigin()+"/api/w/ws/resources/list", nil, nil); rep.Status != 501 {
		t.Errorf("the listing without remote reads: %d %s", rep.Status, rep.Body)
	}
	if rep := intercept(plain, "inv-c", "GET", plain.WarmOrigin()+"/api/w/ws/resources/exists/f/app/db", nil, nil); rep.Status != 200 || string(rep.Body) != "false" {
		t.Errorf("exists without remote reads: %d %s", rep.Status, rep.Body)
	}
}

// A call's reads go to the real Windmill in its caller's workspace, which
// an InvocationEnv hook may have set (WM_WORKSPACE) for a run without a
// configured one: the record and the references it holds are read there,
// as the exists check and the listing go there. Two invocations of
// different workspaces that overlap each read their own.
func TestRemoteReadsHookedWorkspace(t *testing.T) {
	remote := &fakeReads{
		resources: map[string]platform.Resource{
			"ws/f/app/db":     {Type: "t", Value: json.RawMessage(`{"pw":"$var:f/app/pw"}`)},
			"hooked/f/app/db": {Type: "t", Value: json.RawMessage(`{"pw":"$var:f/app/pw"}`)},
		},
		variables: map[string]platform.Variable{
			"ws/f/app/pw":     {Value: "default"},
			"hooked/f/app/pw": {Value: "hooked"},
		},
	}
	f := newFacade(t, Config{Platform: &platform.Services{Workspace: "ws", RemoteReads: remote}})
	f.Register("inv-a", "run-a", env("job-a", "root-a", "tok-a"))
	hooked := env("job-b", "root-b", "tok-b")
	hooked["WM_WORKSPACE"] = "hooked"
	f.Register("inv-b", "run-b", hooked)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inv, ws, want := "inv-a", "ws", `{"pw":"default"}`
			if i%2 == 1 {
				inv, ws, want = "inv-b", "hooked", `{"pw":"hooked"}`
			}
			if rep := intercept(f, inv, "GET", f.WarmOrigin()+"/api/w/"+ws+"/resources/get_value_interpolated/f/app/db", nil, nil); rep.Status != 200 || string(rep.Body) != want {
				t.Errorf("%s: %d %s, want %s", inv, rep.Status, rep.Body, want)
			}
		}()
	}
	wg.Wait()
	for _, g := range remote.take() {
		if strings.Contains(g, " ws ") == strings.Contains(g, " hooked ") {
			t.Errorf("a read in neither or both workspaces: %q", g)
		}
	}
	// The hooked caller's other workspace is refused before any read.
	if rep := intercept(f, "inv-b", "GET", f.WarmOrigin()+"/api/w/ws/variables/get_value/f/app/pw", nil, nil); rep.Status != 401 {
		t.Errorf("the hooked caller through the default workspace: %d %s", rep.Status, rep.Body)
	}
	if got := remote.take(); len(got) != 0 {
		t.Errorf("a refused call read %q", got)
	}
}

// A real Windmill's 501 for a record is its answer, which the step gets
// and may handle: the call is not taken for one that windmill-lite does
// not serve. A route that windmill-lite does not serve still is.
func TestRemoteRead501(t *testing.T) {
	remote := &fakeReads{fail: &platform.Error{Variant: "Generic", Status: 501, Message: "Not implemented by the gateway", Upstream: true}}
	var mu sync.Mutex
	records := map[string]Record{}
	f := newFacade(t, Config{Platform: &platform.Services{Workspace: "ws", RemoteReads: remote}, Answered: func(_ string, r Record) {
		mu.Lock()
		defer mu.Unlock()
		records[r.Method+" "+r.Path] = r
	}})
	f.Register("inv-a", "run-a", env("job-a", "root-a", "tok-a"))
	base := f.WarmOrigin() + "/api/w/ws/"
	if rep := intercept(f, "inv-a", "GET", base+"variables/get_value/f/app/v", nil, nil); rep.Status != 501 || string(rep.Body) != "Not implemented by the gateway" {
		t.Errorf("the gateway's 501: %d %s", rep.Status, rep.Body)
	}
	if rep := intercept(f, "inv-a", "POST", base+"variables/create", map[string]string{"content-type": "application/json"}, []byte(`{}`)); rep.Status != 501 {
		t.Errorf("a route that windmill-lite does not serve: %d %s", rep.Status, rep.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if r := records["GET /api/w/ws/variables/get_value/f/app/v"]; r.Status != 501 || r.Unsupported {
		t.Errorf("the record of the gateway's 501: %+v, want it supported", r)
	}
	if r := records["POST /api/w/ws/variables/create"]; r.Status != 501 || !r.Unsupported {
		t.Errorf("the record of an unserved route: %+v, want it unsupported", r)
	}
}

// A reply longer than a step's reply carries (Config.MaxReplyBody) is a
// 502 that names the route and both sizes: a resource whose interpolation
// repeats a value can pass it though each record it read is small.
func TestReplyBound(t *testing.T) {
	big := strings.Repeat("x", 100)
	refs := map[string]string{}
	for i := range 8 {
		refs[fmt.Sprint("k", i)] = "$var:f/app/big"
	}
	value, _ := json.Marshal(refs)
	remote := &fakeReads{
		resources: map[string]platform.Resource{"f/app/many": {Type: "t", Value: value}},
		variables: map[string]platform.Variable{"f/app/big": {Value: big}},
	}
	f := newFacade(t, Config{MaxReplyBody: 500, Platform: &platform.Services{Workspace: "ws", RemoteReads: remote}})
	f.Register("inv-a", "run-a", env("job-a", "root-a", "tok-a"))
	base := f.WarmOrigin() + "/api/w/ws/resources/"
	rep := intercept(f, "inv-a", "GET", base+"get_value_interpolated/f/app/many", nil, nil)
	if rep.Status != 502 || !strings.Contains(string(rep.Body), "the answer to GET /w/{ws}/resources/get_value_interpolated/{path} has ") || !strings.Contains(string(rep.Body), "over the 500 that a step's reply carries") || len(rep.Body) > 500 {
		t.Errorf("the interpolated read: %d %s", rep.Status, rep.Body)
	}
	if rep := intercept(f, "inv-a", "GET", base+"get_value/f/app/many", nil, nil); rep.Status != 200 {
		t.Errorf("the raw read, which fits: %d %s", rep.Status, rep.Body)
	}
}
