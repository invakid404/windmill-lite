package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/platform"
)

const (
	token   = "wm-s3cr3t-token"
	stepJob = "00000000-0000-4000-8000-0000000000a1"
	stepRun = "00000000-0000-4000-8000-0000000000a2"
	topJob  = "00000000-0000-4000-8000-0000000000a3"
	newJob  = "0193C1E0-0000-7000-8000-00000000F00D"
)

// seen is a request as the stand-in received it.
type seen struct {
	Method, Path, RawPath, Auth, Type, Body string
	Query                                   url.Values
}

// standIn stands in for a real Windmill: it records each request and
// answers with answer, a dispatch with newJob by default.
type standIn struct {
	*httptest.Server
	mu     sync.Mutex
	seen   []seen
	answer func(w http.ResponseWriter, r *http.Request)
}

func newStandIn(t *testing.T) *standIn {
	s := &standIn{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, seen{Method: r.Method, Path: r.URL.Path, RawPath: r.URL.EscapedPath(), Auth: r.Header.Get("Authorization"), Type: r.Header.Get("Content-Type"), Body: string(b), Query: r.URL.Query()})
		answer := s.answer
		s.mu.Unlock()
		if answer != nil {
			answer(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(201)
		io.WriteString(w, newJob)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *standIn) take() []seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.seen
	s.seen = nil
	return out
}

func (s *standIn) setAnswer(a func(w http.ResponseWriter, r *http.Request)) {
	s.mu.Lock()
	s.answer = a
	s.mu.Unlock()
}

// caller is the job variables of the dispatching step: its job, its
// run's root flow job, and the top of its run's tree.
var caller = map[string]string{"WM_JOB_ID": stepJob, "WM_ROOT_FLOW_JOB_ID": stepRun, "WM_ROOT_JOB_ID": topJob, "WM_TOKEN": "step-token"}

func dispatcher(t *testing.T, base string, targets ...string) *Dispatcher {
	t.Helper()
	u, reason := CheckURL(base)
	if reason != "" {
		t.Fatal(reason)
	}
	d := New(Config{URL: u, Token: token, Targets: targets})
	t.Cleanup(d.Close)
	return d
}

// A dispatch whose target a pattern matches is a POST to the real
// Windmill's run route of its kind, in the workspace of the step's path,
// with the step's arguments byte for byte, the token as the bearer token
// and the step's tag and scheduled_in_secs; its parent_job and root_job go
// unless their value is one of the step's own job ids (WM_JOB_ID,
// WM_ROOT_FLOW_JOB_ID). Windmill's answer comes back unchanged, whatever
// its status, and Mutated is called once.
func TestDispatchRequest(t *testing.T) {
	s := newStandIn(t)
	d := dispatcher(t, s.URL+"/", "*")
	other := "0193c1e0-0000-7000-8000-0000000000aa"
	args := []byte(`{ "x": 1,"y" :[ "ü" ] }`)
	for _, c := range []struct {
		name                string
		kind                platform.DispatchKind
		target              string
		parent, root        string
		path                string
		wantParent, wantTop string
	}{
		{"own ids", platform.DispatchScript, "f/remote/script", stepJob, stepRun, "/api/w/ws%201/jobs/run/p/f/remote/script", "", ""},
		{"a parent the step names", platform.DispatchFlow, "f/remote/flow", other, stepRun, "/api/w/ws%201/jobs/run/f/f/remote/flow", other, ""},
		{"the top of the step's run", platform.DispatchScript, "u/me/a b", topJob, stepRun, "/api/w/ws%201/jobs/run/p/u/me/a%20b", topJob, ""},
		{"a root that is not the step's", platform.DispatchHash, "abc123", "", other, "/api/w/ws%201/jobs/run/h/abc123", "", other},
		{"its job as root", platform.DispatchScript, "f/x?y", "", stepJob, "/api/w/ws%201/jobs/run/p/f/x%3Fy", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mutated atomic.Int32
			fw, err := d.Dispatch(context.Background(), platform.Dispatch{
				Kind: c.kind, Target: c.target, Args: args, ParentJob: c.parent, RootJob: c.root, Tag: "t1", ScheduledInSecs: 7,
				Caller: caller, Workspace: "ws 1", Mutated: func() { mutated.Add(1) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if fw.Status != 201 || fw.ContentType != "text/plain" || string(fw.Body) != newJob {
				t.Errorf("the answer %+v", fw)
			}
			if n := mutated.Load(); n != 1 {
				t.Errorf("Mutated called %d times, want 1", n)
			}
			got := s.take()
			if len(got) != 1 {
				t.Fatalf("the stand-in saw %+v", got)
			}
			r := got[0]
			if r.Method != "POST" || r.RawPath != c.path || r.Body != string(args) || r.Auth != "Bearer "+token || r.Type != "application/json" {
				t.Errorf("the request %+v, want POST %s", r, c.path)
			}
			want := url.Values{"tag": {"t1"}, "scheduled_in_secs": {"7"}}
			if c.wantParent != "" {
				want.Set("parent_job", c.wantParent)
			}
			if c.wantTop != "" {
				want.Set("root_job", c.wantTop)
			}
			if r.Query.Encode() != want.Encode() {
				t.Errorf("the query %s, want %s", r.Query.Encode(), want.Encode())
			}
		})
	}
	// No tag, no schedule: the query has neither.
	if _, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchFlow, Target: "f/a", Caller: caller, Workspace: "ws"}); err != nil {
		t.Fatal(err)
	}
	if r := s.take()[0]; len(r.Query) != 0 || r.Body != "" {
		t.Errorf("a bare dispatch sent the query %v and the body %q", r.Query, r.Body)
	}
	// Windmill's error answers come back as they are.
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(404)
		io.WriteString(w, "Not found: script not found at name f/remote/nope")
	})
	fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/remote/nope", Caller: caller, Workspace: "ws"})
	if err != nil || fw.Status != 404 || fw.ContentType != "text/plain; charset=utf-8" || string(fw.Body) != "Not found: script not found at name f/remote/nope" {
		t.Errorf("an error answer: %+v %v", fw, err)
	}
}

// The target patterns: "*" matches every target, a hash included; any
// other matches a script's or a flow's path, each "*" standing for any
// characters but "/", and never a hash. A target that no pattern matches
// gets nil, with nothing sent.
func TestTargets(t *testing.T) {
	for _, c := range []struct {
		pattern string
		kind    platform.DispatchKind
		target  string
		want    bool
	}{
		{"*", platform.DispatchScript, "f/a/b", true},
		{"*", platform.DispatchHash, "abc", true},
		{"f/jobs/*", platform.DispatchFlow, "f/jobs/x", true},
		{"f/jobs/*", platform.DispatchScript, "f/jobs/x/y", false},
		{"f/jobs/*", platform.DispatchScript, "f/jobs", false},
		{"f/*/run", platform.DispatchScript, "f/team/run", true},
		{"f/*/run", platform.DispatchScript, "f/team/run2", false},
		{"f/jobs/x", platform.DispatchScript, "f/jobs/x", true},
		{"f/jobs/x", platform.DispatchScript, "f/jobs/xy", false},
		{"f/jobs/x*", platform.DispatchScript, "f/jobs/xy", true},
		{"abc", platform.DispatchHash, "abc", false},
		{"*/*/*", platform.DispatchHash, "a/b/c", false},
	} {
		if got := Matches(c.pattern, c.kind, c.target); got != c.want {
			t.Errorf("Matches(%q, %s, %q) = %t", c.pattern, c.kind, c.target, got)
		}
	}
	s := newStandIn(t)
	d := dispatcher(t, s.URL, "f/remote/*", "u/me/one")
	for _, target := range []string{"f/local/x", "f/remote/x/y", "u/me/two"} {
		fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: target, Caller: caller, Workspace: "ws"})
		if fw != nil || err != nil {
			t.Errorf("%s: %+v %v, want nothing", target, fw, err)
		}
	}
	if fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchHash, Target: "abc", Caller: caller, Workspace: "ws"}); fw != nil || err != nil {
		t.Errorf("a hash without *: %+v %v", fw, err)
	}
	if got := s.take(); len(got) != 0 {
		t.Errorf("the stand-in saw %+v", got)
	}
	for _, target := range []string{"f/remote/x", "u/me/one"} {
		if fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchFlow, Target: target, Caller: caller, Workspace: "ws"}); err != nil || fw == nil || fw.Status != 201 {
			t.Errorf("%s: %+v %v", target, fw, err)
		}
	}
	if got := s.take(); len(got) != 2 {
		t.Errorf("the stand-in saw %+v", got)
	}
}

// CheckTarget refuses what is not a pattern, and CheckURL what is not a
// base URL, never repeating the value.
func TestChecks(t *testing.T) {
	for _, p := range []string{"*", "f/a/b", "f/a/*", "u/*/x*", "a"} {
		if r := CheckTarget(p); r != "" {
			t.Errorf("CheckTarget(%q): %s", p, r)
		}
	}
	for _, p := range []string{"", "/f/a", "f/a?", "f/[ab]", `f\a`, "f/a b", "f/\x01", "f/a]"} {
		if r := CheckTarget(p); r == "" {
			t.Errorf("CheckTarget(%q) accepts it", p)
		}
	}
	for in, want := range map[string]string{
		"https://windmill.example.com":  "https://windmill.example.com",
		"https://windmill.example.com/": "https://windmill.example.com",
		"http://127.0.0.1:8000":         "http://127.0.0.1:8000",
		"https://example.com/windmill/": "https://example.com/windmill",
		"https://example.com/a%20b":     "https://example.com/a%20b",
		"http://[::1]:8080/":            "http://[::1]:8080",
		"HTTPS://Windmill.Example.com/": "https://Windmill.Example.com",
	} {
		if got, r := CheckURL(in); got != want || r != "" {
			t.Errorf("CheckURL(%q) = %q, %q; want %q", in, got, r, want)
		}
	}
	const marker = "s3cr3t"
	for _, in := range []string{
		"", "windmill.example.com", "ftp://windmill.example.com", "https://", "https://:443", "https://u:" + marker + "@x.example",
		"https://x.example/?token=" + marker, "https://x.example/#" + marker, "https://x.example/?", "https://x.example#",
		"https://x.example:99999", "https://x.example/a b", "https://x.example/\x01", "mailto:" + marker, "https://x.example/\xff",
	} {
		if got, r := CheckURL(in); r == "" || got != "" {
			t.Errorf("CheckURL(%q) = %q, accepted", in, got)
		} else if strings.Contains(r, marker) {
			t.Errorf("CheckURL(%q): the reason %q holds the value", in, r)
		}
	}
}

// A request that was never written answers 503, and Mutated is not
// called; one that was written and got no answer answers 504, outcome
// unknown, and Mutated is called; so does one whose answer did not come
// within the timeout. A request is sent once. No error names the token or
// the URL's path, which the dispatcher built.
func TestDispatchFailures(t *testing.T) {
	d := func(base string, timeout time.Duration) *Dispatcher {
		u, _ := CheckURL(base)
		x := New(Config{URL: u, Token: token, Targets: []string{"*"}, Timeout: timeout})
		t.Cleanup(x.Close)
		return x
	}
	run := func(x *Dispatcher, ctx context.Context) (*platform.Forwarded, error, int32) {
		var mutated atomic.Int32
		fw, err := x.Dispatch(ctx, platform.Dispatch{Kind: platform.DispatchScript, Target: "f/remote/" + token, Caller: caller, Workspace: "ws", Mutated: func() { mutated.Add(1) }})
		return fw, err, mutated.Load()
	}
	check := func(what string, err error, status int, text string) {
		t.Helper()
		var pe *platform.Error
		if !errors.As(err, &pe) || pe.Status != status || pe.Variant != "Generic" || !strings.Contains(pe.Message, text) {
			t.Fatalf("%s: %v, want %d with %q", what, err, status, text)
		}
		if strings.Contains(pe.Message, token) {
			t.Errorf("%s: the error %q holds the token", what, pe.Message)
		}
		if !strings.Contains(pe.Message, "jobs/run/p/f/remote/[token]") {
			t.Errorf("%s: the error %q does not name the route", what, pe.Message)
		}
	}

	// Nothing listens: the request is never written.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	l.Close()
	fw, err, mutated := run(d(closed, 0), context.Background())
	check("no server", err, 503, "remote windmill unavailable: ")
	if fw != nil || mutated != 0 {
		t.Errorf("no server: %+v, Mutated called %d times", fw, mutated)
	}

	// The server reads the request and closes the connection unanswered.
	var hits atomic.Int32
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.ReadAll(r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer hang.Close()
	_, err, mutated = run(d(hang.URL, 0), context.Background())
	check("a dropped connection", err, 504, "remote windmill: dispatch outcome unknown: ")
	if mutated != 1 || hits.Load() != 1 {
		t.Errorf("a dropped connection: Mutated called %d times, the server hit %d times; want 1 and 1", mutated, hits.Load())
	}

	// The server answers after the timeout.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	_, err, mutated = run(d(slow.URL, 200*time.Millisecond), context.Background())
	check("a timeout", err, 504, "no answer within 200ms")
	if mutated != 1 {
		t.Errorf("a timeout: Mutated called %d times", mutated)
	}

	// The step's call ends first.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err, mutated = run(d(slow.URL, 0), ctx)
	check("the step's end", err, 504, "the step's call ended before the answer came")
	if mutated != 1 {
		t.Errorf("the step's end: Mutated called %d times", mutated)
	}

	// The token in a server's error text, which a transport error could
	// quote, is masked too.
	if err := d(closed, 0).failure(503, "remote windmill unavailable: x", context.Background(), fmt.Errorf("refused %s", token)); strings.Contains(err.Error(), token) {
		t.Errorf("the error %q holds the token", err)
	}
}

// A redirect is not followed: its answer goes to the step, and the
// location it names sees no request, so the token goes nowhere else.
func TestNoRedirect(t *testing.T) {
	elsewhere := newStandIn(t)
	s := newStandIn(t)
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	d := dispatcher(t, s.URL, "*")
	fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws"})
	if err != nil || fw.Status != 307 {
		t.Fatalf("%+v %v, want the 307", fw, err)
	}
	if got := elsewhere.take(); len(got) != 0 {
		t.Errorf("the redirect's location saw %+v", got)
	}
}

// Forward sends the job reads and result polls of a job that the
// dispatcher started, with the step's path and query and the token, in
// the workspace of its dispatch and for its dispatching run's scope; any
// other id, workspace or scope gets nil, with nothing sent. Only a 2xx
// answer's job id is remembered, and only the latest MaxJobs.
func TestForward(t *testing.T) {
	s := newStandIn(t)
	d := dispatcher(t, s.URL+"/base", "*")
	if _, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws", Host: platform.Host{Workspace: "scope-a"}}); err != nil {
		t.Fatal(err)
	}
	s.take()
	id := strings.ToLower(newJob)
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"completed":true,"result":"remote"}`)
	})
	path := "/api/w/ws/jobs_u/completed/get_result_maybe/" + id
	fw, err := d.Forward(context.Background(), id, "ws", "scope-a", path, "get_started=true")
	if err != nil || fw.Status != 200 || fw.ContentType != "application/json" || string(fw.Body) != `{"completed":true,"result":"remote"}` {
		t.Fatalf("the poll: %+v %v", fw, err)
	}
	got := s.take()
	if len(got) != 1 || got[0].Method != "GET" || got[0].Path != "/base"+path || got[0].Query.Get("get_started") != "true" || got[0].Auth != "Bearer "+token || got[0].Body != "" {
		t.Errorf("the forwarded poll %+v", got)
	}
	for _, c := range []struct{ id, ws, scope, path string }{
		{"00000000-0000-4000-8000-000000000000", "ws", "scope-a", path},
		{id, "other", "scope-a", "/api/w/other/jobs_u/completed/get_result_maybe/" + id},
		{id, "ws", "scope-b", path},
		{id, "ws", "", path},
		{id, "ws", "scope-a", "/elsewhere/" + id},
	} {
		if fw, err := d.Forward(context.Background(), c.id, c.ws, c.scope, c.path, ""); fw != nil || err != nil {
			t.Errorf("%+v: %+v %v, want nothing", c, fw, err)
		}
	}
	if got := s.take(); len(got) != 0 {
		t.Errorf("the stand-in saw %+v", got)
	}

	// An answer that is not 2xx, or not a job id, is not remembered.
	for _, a := range []struct {
		status int
		body   string
	}{{400, "00000000-0000-4000-8000-0000000000b1"}, {201, "not a job"}} {
		s.setAnswer(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(a.status); io.WriteString(w, a.body) })
		d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws"})
	}
	if fw, _ := d.Forward(context.Background(), "00000000-0000-4000-8000-0000000000b1", "ws", "", path, ""); fw != nil {
		t.Errorf("the id of a 400 answer was remembered")
	}

	// A failed forward is 503 or 504 like a dispatch's, but it never
	// mutates: it is a read.
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	})
	_, err = d.Forward(context.Background(), id, "ws", "scope-a", path, "")
	var pe *platform.Error
	if !errors.As(err, &pe) || pe.Status != 504 || !strings.HasPrefix(pe.Message, "remote windmill: no answer: jobs_u/completed/get_result_maybe/") {
		t.Errorf("a dropped poll: %v", err)
	}

	// The table keeps the latest MaxJobs.
	d2 := dispatcher(t, s.URL, "*")
	for i := 0; i <= MaxJobs; i++ {
		d2.remember(fmt.Sprintf("00000000-0000-4000-8000-%012x", i), job{workspace: "ws"})
	}
	d2.mu.Lock()
	n := len(d2.jobs)
	_, first := d2.jobs["00000000-0000-4000-8000-000000000000"]
	_, last := d2.jobs[fmt.Sprintf("00000000-0000-4000-8000-%012x", MaxJobs)]
	d2.mu.Unlock()
	if n != MaxJobs || first || !last {
		t.Errorf("the table holds %d jobs, the first %t, the last %t; want %d, false, true", n, first, last, MaxJobs)
	}
}
