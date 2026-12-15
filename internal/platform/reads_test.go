package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/invakid404/windmill-lite/internal/jsonval"
)

// fakeRemote stands in for a real Windmill's reads: it holds resources and
// variables by workspace and path, counts the reads of each, and fails
// every read with fail when it is set.
type fakeRemote struct {
	mu        sync.Mutex
	resources map[string]Resource
	variables map[string]Variable
	reads     map[string]int
	forwarded []string
	fail      error
	// gate, when set, holds each read until it is closed, after the read
	// is counted.
	gate chan struct{}
}

func newFakeRemote() *fakeRemote {
	return &fakeRemote{resources: map[string]Resource{}, variables: map[string]Variable{}, reads: map[string]int{}}
}

func (r *fakeRemote) count(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads[key]
}

func (r *fakeRemote) Resource(_ context.Context, workspace, path string) (Resource, bool, error) {
	r.mu.Lock()
	r.reads["res:"+workspace+"/"+path]++
	gate := r.gate
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return Resource{}, false, r.fail
	}
	v, ok := r.resources[workspace+"/"+path]
	return v, ok, nil
}

func (r *fakeRemote) Variable(_ context.Context, workspace, path string) (Variable, bool, error) {
	r.mu.Lock()
	r.reads["var:"+workspace+"/"+path]++
	gate := r.gate
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return Variable{}, false, r.fail
	}
	v, ok := r.variables[workspace+"/"+path]
	return v, ok, nil
}

func (r *fakeRemote) ForwardRead(_ context.Context, path, query string) (*Forwarded, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forwarded = append(r.forwarded, path+"?"+query)
	return &Forwarded{Status: 200, ContentType: "application/json", Body: []byte("[]")}, nil
}

// The remote reads answer what no local source holds: the providers and
// the resource store answer first, and the real Windmill's records are
// interpolated as a local value is, in the services' workspace. A run's
// services look each path up there once, and these services at each read.
func TestRemoteReads(t *testing.T) {
	ctx := context.Background()
	r := newFakeRemote()
	r.resources["ws/f/app/db"] = Resource{Type: "postgresql", Value: json.RawMessage(`{"host":"db","password":"$var:f/app/pw","tls":"$res:f/app/tls"}`)}
	r.resources["ws/f/app/tls"] = Resource{Type: "c_tls", Value: json.RawMessage(`{"mode":"require"}`)}
	r.resources["ws/f/app/local"] = Resource{Type: "remote", Value: json.RawMessage(`{"from":"remote"}`)}
	r.variables["ws/f/app/pw"] = Variable{Value: "s3cret", IsSecret: true}
	r.variables["ws/f/app/plain"] = Variable{Value: "plain"}
	local := NewStore()
	if err := local.SetResource("f/app/local", Resource{Type: "local", Value: json.RawMessage(`{"from":"local"}`)}); err != nil {
		t.Fatal(err)
	}
	stored := NewMemoryResourceStore()
	if _, err := stored.Create(ctx, "ws", "f/app/state", Resource{Type: "state", Value: json.RawMessage(`1`)}); err != nil {
		t.Fatal(err)
	}
	base := &Services{Resources: local, Variables: local, ResourceStore: stored, Workspace: "ws", RemoteReads: r}

	// The interpolated read, contract (b).
	got, err := base.InterpolatedResource(ctx, "f/app/db", nil)
	var value map[string]any
	if err != nil || json.Unmarshal(got, &value) != nil || value["password"] != "s3cret" || value["host"] != "db" || value["tls"].(map[string]any)["mode"] != "require" {
		t.Errorf("the interpolated read: %s %v", got, err)
	}
	// The raw read, contract (a): the value as stored.
	if got, err := base.RawResource(ctx, "f/app/db"); err != nil || !strings.Contains(string(got), `"$var:f/app/pw"`) {
		t.Errorf("the raw read: %s %v", got, err)
	}
	// A worker's $res: argument, contract (c).
	args, err := base.ResolveArgs(ctx, jsonval.FromProducer([]byte(`{"db":"$res:f/app/db","pw":"$var:f/app/pw"}`)), nil, nil)
	if err != nil || !strings.Contains(args.String(), `"pw":"s3cret"`) || !strings.Contains(args.String(), `"host":"db"`) {
		t.Errorf("the worker's arguments: %s %v", args, err)
	}
	// A secret stays a secret: its value is the plaintext.
	if v, ok, err := base.variable(ctx, "f/app/pw"); err != nil || !ok || !v.IsSecret || v.Value != "s3cret" {
		t.Errorf("the secret: %+v %t %v", v, ok, err)
	}
	// The local sources first: a provider's resource, and a stored one.
	if got, err := base.RawResource(ctx, "f/app/local"); err != nil || string(got) != `{"from":"local"}` {
		t.Errorf("a provider's resource: %s %v", got, err)
	}
	if got, err := base.RawResource(ctx, "f/app/state"); err != nil || string(got) != `1` {
		t.Errorf("a stored resource: %s %v", got, err)
	}
	if n := r.count("res:ws/f/app/local") + r.count("res:ws/f/app/state"); n != 0 {
		t.Errorf("a local path was read remotely %d times", n)
	}
	// A path that neither holds is not found.
	if _, err := base.RawResource(ctx, "f/app/none"); err == nil {
		t.Errorf("a missing resource was found")
	}
	// The exists checks read the local sources alone: the facade sends
	// them to the real Windmill.
	if ok, err := base.ResourceExists(ctx, "f/app/db"); ok || err != nil {
		t.Errorf("exists of a remote resource, locally: %t %v", ok, err)
	}
	if ok, err := base.VariableExists(ctx, "f/app/pw"); ok || err != nil {
		t.Errorf("exists of a remote variable, locally: %t %v", ok, err)
	}

	// These services read at each read; a run's look each path up once,
	// found or not, nested reads included.
	keys := []string{"res:ws/f/app/db", "res:ws/f/app/tls", "var:ws/f/app/pw", "var:ws/f/app/plain", "res:ws/f/app/none"}
	counts := func() map[string]int {
		m := map[string]int{}
		for _, k := range keys {
			m[k] = r.count(k)
		}
		return m
	}
	before := counts()
	base.RawResource(ctx, "f/app/db")
	base.RawResource(ctx, "f/app/db")
	if n := r.count("res:ws/f/app/db") - before["res:ws/f/app/db"]; n != 2 {
		t.Errorf("the runtime's services read a path %d times for two reads", n)
	}
	before = counts()
	run := base.WithProviders(Providers{})
	for range 3 {
		if _, err := run.InterpolatedResource(ctx, "f/app/db", nil); err != nil {
			t.Fatal(err)
		}
		run.VariableValue(ctx, "f/app/plain")
		run.VariableValue(ctx, "f/app/pw")
		run.RawResource(ctx, "f/app/none")
	}
	for _, k := range keys {
		if n := r.count(k) - before[k]; n != 1 {
			t.Errorf("a run read %s %d times, want 1", k, n)
		}
	}
	before = counts()
	other := base.WithProviders(Providers{})
	other.RawResource(ctx, "f/app/db")
	if n := r.count("res:ws/f/app/db") - before["res:ws/f/app/db"]; n != 1 {
		t.Errorf("another run read the path %d times, want 1: runs share no reads", n)
	}
	// The listing and the exists routes go through as they are.
	if fw, err := run.ForwardRead(ctx, "/api/w/ws/resources/list", "page=2"); err != nil || fw.Status != 200 {
		t.Errorf("a forwarded read: %+v %v", fw, err)
	}
	if fw, err := (&Services{}).ForwardRead(ctx, "/api/w/ws/resources/list", ""); fw != nil || err != nil {
		t.Errorf("without remote reads: %+v %v", fw, err)
	}
}

// A real Windmill's error is the step's answer as it is, and one that
// never came is no missing value: a worker's $res: and $var: arguments
// fail with it, not as "not found". An error is not kept: the next read
// asks again.
func TestRemoteReadErrors(t *testing.T) {
	ctx := context.Background()
	r := newFakeRemote()
	r.resources["ws/f/a"] = Resource{Type: "t", Value: json.RawMessage(`{"x":1}`)}
	s := (&Services{Workspace: "ws", RemoteReads: r}).WithProviders(Providers{})

	r.fail = &Error{Variant: "Generic", Status: 401, Message: "Unauthorized"}
	_, err := s.RawResource(ctx, "f/a")
	var pe *Error
	if !errors.As(err, &pe) || pe.Status != 401 || pe.Message != "Unauthorized" {
		t.Errorf("Windmill's 401: %v", err)
	}
	if _, err := s.VariableValue(ctx, "f/v"); !errors.As(err, &pe) || pe.Status != 401 {
		t.Errorf("Windmill's 401 on a variable: %v", err)
	}

	down := &Error{Variant: "Generic", Status: 503, Message: "remote windmill unavailable: resources/get/f/a: refused", Unanswered: true}
	r.fail = down
	for _, arg := range []string{`"$res:f/a"`, `"$var:f/v"`, `"$jsonvar:f/v"`} {
		_, err := s.ResolveArgs(ctx, jsonval.FromProducer([]byte(`{"a":`+arg+`}`)), nil, nil)
		if !errors.As(err, &pe) || pe.Status != 503 || pe.Message != down.Message {
			t.Errorf("%s with Windmill down: %v", arg, err)
		}
	}
	r.fail = nil
	if got, err := s.RawResource(ctx, "f/a"); err != nil || string(got) != `{"x":1}` {
		t.Errorf("after the error, the read: %s %v", got, err)
	}
}

// A platform call's reads go to the real Windmill in its workspace
// (WithReadWorkspace), nested ones included, and a run keeps each record
// under its workspace: the same path in two workspaces is two records. A
// read without one goes in the services' workspace. The resource store
// keeps the services' workspace.
func TestRemoteReadWorkspace(t *testing.T) {
	r := newFakeRemote()
	for _, ws := range []string{"ws", "hooked"} {
		r.resources[ws+"/f/app/db"] = Resource{Type: "t", Value: json.RawMessage(`{"pw":"$var:f/app/pw"}`)}
		r.variables[ws+"/f/app/pw"] = Variable{Value: "pw-" + ws}
	}
	run := (&Services{Workspace: "ws", RemoteReads: r}).WithProviders(Providers{})
	hooked := WithReadWorkspace(context.Background(), "hooked")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, want := context.Background(), `{"pw":"pw-ws"}`
			if i%2 == 1 {
				ctx, want = hooked, `{"pw":"pw-hooked"}`
			}
			if got, err := run.InterpolatedResource(ctx, "f/app/db", nil); err != nil || string(got) != want {
				t.Errorf("read %d: %s %v, want %s", i, got, err, want)
			}
		}()
	}
	wg.Wait()
	for _, k := range []string{"res:ws/f/app/db", "var:ws/f/app/pw", "res:hooked/f/app/db", "var:hooked/f/app/pw"} {
		if n := r.count(k); n != 1 {
			t.Errorf("%s read %d times, want 1", k, n)
		}
	}
	if got := WithReadWorkspace(hooked, ""); got != hooked {
		t.Errorf("an empty workspace changed the context")
	}
}

// Reads of one path that overlap share one request: a run's readers that
// come while the first read waits for its answer get that answer.
func TestRemoteReadsShareRequest(t *testing.T) {
	r := newFakeRemote()
	r.variables["ws/f/app/v"] = Variable{Value: "v"}
	r.gate = make(chan struct{})
	run := (&Services{Workspace: "ws", RemoteReads: r}).WithProviders(Providers{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := run.VariableValue(context.Background(), "f/app/v"); err != nil || v != "v" {
				t.Errorf("a read: %q %v", v, err)
			}
		}()
	}
	for r.count("var:ws/f/app/v") == 0 {
		runtime.Gosched()
	}
	close(r.gate)
	wg.Wait()
	if n := r.count("var:ws/f/app/v"); n != 1 {
		t.Errorf("16 overlapping reads made %d requests, want 1", n)
	}
}

// RemoteSecrets gives the plaintext of each secret variable that the run
// read remotely, once each, and nothing of a variable that is not secret
// or of services that keep no reads.
func TestRemoteSecrets(t *testing.T) {
	ctx := context.Background()
	r := newFakeRemote()
	r.resources["ws/f/app/db"] = Resource{Type: "t", Value: json.RawMessage(`{"pw":"$var:f/app/pw"}`)}
	r.variables["ws/f/app/pw"] = Variable{Value: "pw-remote", IsSecret: true}
	r.variables["ws/f/app/plain"] = Variable{Value: "plain"}
	base := &Services{Workspace: "ws", RemoteReads: r}
	run := base.WithProviders(Providers{})
	if got := run.RemoteSecrets(); got != nil {
		t.Errorf("before any read: %q", got)
	}
	for range 2 {
		if _, err := run.ResolveArgs(ctx, jsonval.FromProducer([]byte(`{"db":"$res:f/app/db","p":"$var:f/app/plain"}`)), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := run.RemoteSecrets(); len(got) != 1 || got[0] != "pw-remote" {
		t.Errorf("after the reads: %q", got)
	}
	base.VariableValue(ctx, "f/app/pw")
	if got := base.RemoteSecrets(); got != nil {
		t.Errorf("services that keep no reads: %q", got)
	}
	if got := (*Services)(nil).RemoteSecrets(); got != nil {
		t.Errorf("nil services: %q", got)
	}
}

// An update of a variable's secrecy alone checks the local variable: one
// that only the real Windmill holds is a 404, whatever the secrecy and
// whether the real Windmill answers, and nothing is read there.
func TestUpdateVariableReadsNoRemote(t *testing.T) {
	ctx := context.Background()
	r := newFakeRemote()
	r.variables["ws/f/app/v"] = Variable{Value: "v", IsSecret: true}
	local := NewStore()
	local.SetVariable("f/app/mine", Variable{Value: "m"})
	run := (&Services{Variables: local, Workspace: "ws", RemoteReads: r}).WithProviders(Providers{})
	for _, down := range []bool{false, true} {
		r.fail = nil
		if down {
			r.fail = &Error{Variant: "Generic", Status: 503, Message: "remote windmill unavailable", Unanswered: true}
		}
		for _, secret := range []bool{false, true} {
			var pe *Error
			err := run.UpdateVariable(ctx, "f/app/v", nil, &secret)
			if !errors.As(err, &pe) || pe.HTTPStatus() != 404 {
				t.Errorf("down %t, is_secret %t: %v, want a 404", down, secret, err)
			}
		}
		yes := true
		if err := run.UpdateVariable(ctx, "f/app/mine", nil, &yes); !errors.As(err, new(*Error)) {
			t.Errorf("down %t, a local variable's secrecy alone: %v, want the 400", down, err)
		}
	}
	if n := r.count("var:ws/f/app/v") + r.count("var:ws/f/app/mine"); n != 0 {
		t.Errorf("the updates read the real Windmill %d times", n)
	}
}

// A run that read a path remotely reads the resource store first at its
// next read: a state that a step wrote there since answers.
func TestRemoteReadAfterStateWrite(t *testing.T) {
	ctx := context.Background()
	r := newFakeRemote()
	r.resources["ws/f/app/s"] = Resource{Type: "state", Value: json.RawMessage(`"remote"`)}
	stored := NewMemoryResourceStore()
	run := (&Services{ResourceStore: stored, Workspace: "ws", RemoteReads: r}).WithProviders(Providers{})
	if got, err := run.RawResource(ctx, "f/app/s"); err != nil || string(got) != `"remote"` {
		t.Fatalf("the first read: %s %v", got, err)
	}
	if err := run.CreateStateResource(ctx, "f/app/s", json.RawMessage(`"local"`)); err != nil {
		t.Fatal(err)
	}
	if got, err := run.RawResource(ctx, "f/app/s"); err != nil || string(got) != `"local"` {
		t.Errorf("the read after the write: %s %v", got, err)
	}
}

// A remote graph of resources and variables reads as the same graph held
// locally: interpolation, nested references, $jsonvar:, a cycle, and the
// secrecy that flow_env's entries take.
func TestRemoteReadsMatchLocal(t *testing.T) {
	ctx := context.Background()
	resources := map[string]Resource{
		"f/g/db":    {Type: "pg", Value: json.RawMessage(`{"host":"h","pw":"$var:f/g/pw","cfg":"$res:f/g/cfg","js":"$jsonvar:f/g/json"}`)},
		"f/g/cfg":   {Type: "c", Value: json.RawMessage(`{"mode":"$var:f/g/plain","n":[1,"$var:f/g/pw"]}`)},
		"f/g/loop":  {Type: "c", Value: json.RawMessage(`{"next":"$res:f/g/loop2"}`)},
		"f/g/loop2": {Type: "c", Value: json.RawMessage(`{"next":"$res:f/g/loop"}`)},
	}
	variables := map[string]Variable{
		"f/g/pw":    {Value: "pw", IsSecret: true},
		"f/g/plain": {Value: "p"},
		"f/g/json":  {Value: `{"a":[1,2],"b":"$var:f/g/pw"}`, IsSecret: true},
	}
	local := NewStore()
	r := newFakeRemote()
	for p, v := range resources {
		if err := local.SetResource(p, v); err != nil {
			t.Fatal(err)
		}
		r.resources["ws/"+p] = v
	}
	for p, v := range variables {
		local.SetVariable(p, v)
		r.variables["ws/"+p] = v
	}
	sides := map[string]*Services{
		"local":  {Resources: local, Variables: local, Workspace: "ws"},
		"remote": (&Services{Workspace: "ws", RemoteReads: r}).WithProviders(Providers{}),
	}
	read := func(s *Services) []string {
		var out []string
		add := func(b []byte, err error) { out = append(out, fmt.Sprintf("%s %v", b, err)) }
		add(s.InterpolatedResource(ctx, "f/g/db", nil))
		add(s.RawResource(ctx, "f/g/db"))
		add(s.InterpolatedResource(ctx, "f/g/loop", nil))
		args, err := s.ResolveArgs(ctx, jsonval.FromProducer([]byte(`{"db":"$res:f/g/db","j":"$jsonvar:f/g/json","v":"$var:f/g/plain","none":"$var:f/g/none"}`)), nil, nil)
		add([]byte(args.String()), err)
		v, err := s.VariableValue(ctx, "f/g/json")
		add([]byte(v), err)
		for _, entry := range []string{`"$var:f/g/pw"`, `"$jsonvar:f/g/json"`, `"$var:f/g/plain"`, `"$res:f/g/db"`, `"$var:f/g/none"`} {
			secret, err := s.SecretEntry(ctx, []byte(entry))
			add([]byte(fmt.Sprint(secret)), err)
		}
		return out
	}
	l, rm := read(sides["local"]), read(sides["remote"])
	if len(l) != len(rm) {
		t.Fatalf("local %q, remote %q", l, rm)
	}
	for i := range l {
		if l[i] != rm[i] {
			t.Errorf("read %d: local %s, remote %s", i, l[i], rm[i])
		}
	}
	// The reads themselves: the secret interpolated, the cycle refused,
	// and the entries that reference a secret variable secret.
	if !strings.Contains(l[0], `"pw":"pw"`) || !strings.Contains(l[2], "circular") || strings.Join(l[5:], ",") != "true <nil>,true <nil>,false <nil>,false <nil>,false <nil>" {
		t.Errorf("the reads: %q", l)
	}
}
