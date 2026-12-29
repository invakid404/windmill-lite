package remote

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/harness"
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
	Method, Path, RawPath, RawQuery, Auth, Type, Body, Proto string
	Query                                                    url.Values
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
		s.seen = append(s.seen, seen{Method: r.Method, Path: r.URL.Path, RawPath: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery, Auth: r.Header.Get("Authorization"), Type: r.Header.Get("Content-Type"), Body: string(b), Proto: r.Proto, Query: r.URL.Query()})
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
	// The parameters that the local dispatch reads go as the step sent
	// them, but for the links to its own jobs, in whatever spelling of
	// their UUID. Any other parameter, such as a retry policy, is dropped,
	// as the local dispatch ignores it.
	upper := strings.ToUpper(stepJob)
	bare := strings.ReplaceAll(stepRun, "-", "")
	for _, c := range []struct{ query, want string }{
		{"tag=&scheduled_in_secs=0", "tag=&scheduled_in_secs=0"},
		{"scheduled_in_secs=007&tag=a%20b&tag=c", "scheduled_in_secs=007&tag=a%20b&tag=c"},
		{"parent_job=" + upper + "&root_job=%7B" + stepRun + "%7D&x=1", ""},
		{"retry=%7B%7D&tag=a&invisible_to_owner=true&scheduled_in_secs=3&skip_preprocessor=1&tag=b", "tag=a&scheduled_in_secs=3&tag=b"},
		{"Tag=x&tag%5B%5D=y&%74ag=z&memory_id=m", "%74ag=z"},
		{"parent_job=" + bare + "&root_job=%7B" + bare + "%7D", "root_job=%7B" + bare + "%7D"},
		{"parent_job=urn:uuid:" + stepRun + "&root_job=" + other, "root_job=" + other},
		{"parent_job=" + topJob, "parent_job=" + topJob},
	} {
		if _, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws", Query: c.query}); err != nil {
			t.Fatal(err)
		}
		if r := s.take()[0]; r.RawQuery != c.want {
			t.Errorf("the query ?%s went as ?%s, want ?%s", c.query, r.RawQuery, c.want)
		}
	}
	// Without the step's query, a link to its job in another spelling is
	// still its own.
	if _, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws", ParentJob: upper, RootJob: "{" + stepRun + "}"}); err != nil {
		t.Fatal(err)
	}
	if r := s.take()[0]; r.RawQuery != "" {
		t.Errorf("the step's own links went as ?%s", r.RawQuery)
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
// within the timeout. Through a supplied client, Mutated is called before
// the client has the request, and every failure is a 504. A request is
// sent once. No error names the token or the URL's path, which the
// dispatcher built.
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

	// The step's call has ended already: nothing is sent.
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	_, err, mutated = run(d(hang.URL, 0), ctx)
	check("an ended call", err, 503, "remote windmill unavailable: ")
	if mutated != 0 || hits.Load() != 1 {
		t.Errorf("an ended call: Mutated called %d times, the server hit %d times; want 0 and 1", mutated, hits.Load())
	}

	// A supplied transport that would send it whatever its context is
	// never called.
	var calls atomic.Int32
	u, _ := CheckURL(hang.URL)
	counted := New(Config{URL: u, Token: token, Targets: []string{"*"}, Client: &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return http.DefaultTransport.RoundTrip(r.WithContext(context.Background()))
	})}})
	t.Cleanup(counted.Close)
	_, err, mutated = run(counted, ctx)
	check("an ended call, a supplied client", err, 503, "remote windmill unavailable: ")
	if mutated != 0 || calls.Load() != 0 || hits.Load() != 1 {
		t.Errorf("an ended call, a supplied client: Mutated %d, the transport called %d times, the server hit %d times", mutated, calls.Load(), hits.Load())
	}

	// The server takes part of the body and closes the connection: the
	// write fails part way, and the request may have been acted on.
	partial, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	go func() {
		for {
			conn, err := partial.Accept()
			if err != nil {
				return
			}
			io.ReadFull(conn, make([]byte, 4096))
			conn.(*net.TCPConn).SetLinger(0)
			conn.Close()
		}
	}()
	var pm atomic.Int32
	big := []byte(`{"x":"` + strings.Repeat("a", 8<<20) + `"}`)
	_, err = d("http://"+partial.Addr().String(), 0).Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/remote/" + token, Args: big, Caller: caller, Workspace: "ws", Mutated: func() { pm.Add(1) }})
	check("a partial write", err, 504, "remote windmill: dispatch outcome unknown: ")
	if pm.Load() != 1 {
		t.Errorf("a partial write: Mutated called %d times, want 1", pm.Load())
	}

	// A supplied client may send the request as soon as it has it, so
	// Mutated is called before, once, and any failure is a 504, a failure
	// to connect included: a transport may report one after it has sent
	// the request, as one that tries again would.
	for _, c := range []struct {
		name string
		err  error
	}{
		{"an opaque transport's failure", errors.New("the stream was reset")},
		{"an opaque transport's timeout", context.DeadlineExceeded},
		{"an opaque transport's refused dial", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}},
		{"an opaque transport's unknown name", fmt.Errorf("lookup: %w", &net.DNSError{Err: "no such host", Name: "windmill.invalid"})},
	} {
		var calls, before atomic.Int32
		var m *atomic.Int32
		opaque := New(Config{URL: u, Token: token, Targets: []string{"*"}, Client: &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			before.Store(m.Load())
			return nil, c.err
		})}})
		var mutated atomic.Int32
		m = &mutated
		_, err := opaque.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/remote/" + token, Caller: caller, Workspace: "ws", Mutated: func() { mutated.Add(1) }})
		check(c.name, err, 504, "remote windmill: dispatch outcome unknown: ")
		if mutated.Load() != 1 || before.Load() != 1 || calls.Load() != 1 {
			t.Errorf("%s: Mutated called %d times, %d before the transport had the request; the transport called %d times; want 1, 1, 1", c.name, mutated.Load(), before.Load(), calls.Load())
		}
	}
	// Go's own transport, supplied, may hand the request to a transport of
	// a scheme registered with RegisterProtocol, which reports nothing: it
	// is a supplied client too. So is one with no server at all.
	var registered atomic.Int32
	viaProtocol := &http.Transport{}
	viaProtocol.RegisterProtocol("http", roundTripper(func(r *http.Request) (*http.Response, error) {
		registered.Add(1)
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}))
	for _, c := range []struct {
		name string
		x    *Dispatcher
	}{
		{"a supplied Go transport with a registered protocol", New(Config{URL: u, Token: token, Targets: []string{"*"}, Client: &http.Client{Transport: viaProtocol}})},
		{"a supplied Go transport with no server", New(Config{URL: closed, Token: token, Targets: []string{"*"}, Client: &http.Client{Transport: &http.Transport{}}})},
	} {
		_, err, mutated = run(c.x, context.Background())
		check(c.name, err, 504, "remote windmill: dispatch outcome unknown: ")
		if mutated != 1 {
			t.Errorf("%s: Mutated called %d times, want 1", c.name, mutated)
		}
	}
	if registered.Load() != 1 {
		t.Errorf("the registered protocol's transport was called %d times, want 1", registered.Load())
	}
	// An answer through a supplied client calls Mutated once.
	answering := New(Config{URL: u, Token: token, Targets: []string{"*"}, Client: &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("0193c1e0-0000-7000-8000-000000000001")), Request: r}, nil
	})}})
	if _, err, mutated = run(answering, context.Background()); err != nil || mutated != 1 {
		t.Errorf("an answer through a supplied client: %v, Mutated called %d times, want 1", err, mutated)
	}

	// The token in a server's error text, which a transport error could
	// quote, is masked too.
	if err := d(closed, 0).failure(503, "remote windmill unavailable: x", context.Background(), fmt.Errorf("refused %s", token)); strings.Contains(err.Error(), token) {
		t.Errorf("the error %q holds the token", err)
	}
}

// No answer that holds the token reaches a step, as it is or inside a
// JSON string, in the body or the content type, of a dispatch or a
// forwarded read: it is a 502 that names the route, with the token
// masked; the request was sent, so a dispatch's run is marked.
func TestTokenInAnswer(t *testing.T) {
	s := newStandIn(t)
	d := dispatcher(t, s.URL, "*")
	jsonToken := `wm-s3cr3t\/to\"ken`
	d2 := New(Config{URL: d.base, Token: `wm-s3cr3t/to"ken`, Targets: []string{"*"}})
	t.Cleanup(d2.Close)
	for _, c := range []struct {
		name  string
		d     *Dispatcher
		ctype string
		body  string
	}{
		{"the body", d, "text/plain", "echo: " + token},
		{"the content type", d, "text/plain; x=" + token, "fine"},
		{"a JSON string", d2, "application/json", `{"auth":"Bearer ` + jsonToken + `"}`},
		{"a JSON string with an escape", d, "application/json", `{"auth":"Bearer \u0077m-s3cr3t-tok\u0065n"}`},
		{"a JSON key", d, "text/plain", `[{"wm-s3cr3t\u002dtoken":1}]`},
		{"JSON inside a JSON string", d, "application/json", `{"error":"{\"request\":{\"auth\":\"\\u0077m-s3cr3t-token\"}}"}`},
		{"a second JSON value", d, "application/json", `{"ok":true} "wm\u002ds3cr3t-token"`},
	} {
		s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", c.ctype)
			w.WriteHeader(201)
			io.WriteString(w, c.body)
		})
		var mutated atomic.Int32
		fw, err := c.d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/remote/" + token, Caller: caller, Workspace: "ws", Mutated: func() { mutated.Add(1) }})
		var pe *platform.Error
		if fw != nil || !errors.As(err, &pe) || pe.Status != 502 || pe.Message != c.d.mask("remote windmill: the answer to jobs/run/p/f/remote/"+token+" holds the token, which no step may see") || strings.Contains(pe.Message, c.d.token) || mutated.Load() != 1 {
			t.Errorf("%s: %+v %v, Mutated %d", c.name, fw, err, mutated.Load())
		}
		id := strings.ToLower(newJob)
		c.d.remember(jobKey{scopeKey{"ws", "scope"}, id})
		fw, err = c.d.Forward(context.Background(), id, "ws", "scope", "/api/w/ws/jobs_u/get/"+id, "")
		if fw != nil || !errors.As(err, &pe) || pe.Status != 502 || strings.Contains(pe.Message, token) {
			t.Errorf("%s, a forwarded read: %+v %v", c.name, fw, err)
		}
	}
	// An error answer is checked as a success is, and JSON that holds no
	// token, or text that only looks like an escape of it, comes through.
	for _, c := range []struct {
		status int
		body   string
		ok     bool
	}{
		{400, `{"error":"bad token \u0077m-s3cr3t-token"}`, false},
		{500, `{"error":"bad request","detail":"{\"a\":1}"}`, true},
		{201, `"0193c1e0-0000-7000-8000-00000000f00d"`, true},
		{400, `not JSON: \u0077m-s3cr3t-token`, true},
	} {
		s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		})
		fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws"})
		if got := err == nil && fw.Status == c.status && string(fw.Body) == c.body; got != c.ok {
			t.Errorf("%d %s: %+v %v; want it through %t", c.status, c.body, fw, err, c.ok)
		}
	}
}

// An answer whose body a step's reply cannot carry is a 502 that it can;
// one of the limit itself comes through. The limit is, by default, the
// largest body that a reply carries in a message of the harness protocol.
func TestAnswerLimit(t *testing.T) {
	s := newStandIn(t)
	u, _ := CheckURL(s.URL)
	d := New(Config{URL: u, Token: token, Targets: []string{"*"}, MaxAnswer: 1000})
	t.Cleanup(d.Close)
	for _, n := range []int{1000, 1001} {
		s.setAnswer(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201); w.Write(make([]byte, n)) })
		fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws"})
		var pe *platform.Error
		switch {
		case n == 1000 && (err != nil || len(fw.Body) != n):
			t.Errorf("an answer of the limit: %v", err)
		case n == 1001 && (!errors.As(err, &pe) || pe.Status != 502 || pe.Message != "remote windmill: the answer to jobs/run/p/f/a exceeds 1000 bytes, the most that a step's reply carries"):
			t.Errorf("an answer past the limit: %+v %v", fw, err)
		}
	}
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", strings.Repeat("t", maxContentType+1))
		w.WriteHeader(201)
	})
	if _, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws"}); err == nil {
		t.Errorf("a content type past %d bytes came through", maxContentType)
	}
	// The error names the route with the token masked.
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201); w.Write(make([]byte, 1001)) })
	_, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/" + token, Caller: caller, Workspace: "ws"})
	if err == nil || err.Error() != "remote windmill: the answer to jobs/run/p/f/[token] exceeds 1000 bytes, the most that a step's reply carries" {
		t.Errorf("an answer past the limit, to a route that holds the token: %v", err)
	}
	if def := New(Config{URL: u, Token: token}); def.maxAnswer != harness.MaxPlatformBody(0) {
		t.Errorf("the default limit %d, want %d", def.maxAnswer, harness.MaxPlatformBody(0))
	}
}

// roundTripper is a function as a transport.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// replaying is a transport that sends a request again whenever it can
// rewind its body, as Go's HTTP/2 transport does after a refused stream.
type replaying struct{ next http.RoundTripper }

func (r replaying) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(req)
	if err != nil || req.GetBody == nil {
		return resp, err
	}
	resp.Body.Close()
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	again := req.Clone(req.Context())
	again.Body = body
	return r.next.RoundTrip(again)
}

// A dispatch is sent once: a supplied transport that would replay it
// cannot, a supplied HTTP/2 client sends it once whole, and the
// dispatcher's own client speaks HTTP/1.1 even to a server that offers
// HTTP/2.
func TestSingleAttempt(t *testing.T) {
	s := newStandIn(t)
	u, _ := CheckURL(s.URL)
	d := New(Config{URL: u, Token: token, Targets: []string{"*"}, Client: &http.Client{Transport: replaying{http.DefaultTransport}}})
	t.Cleanup(d.Close)
	if _, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Args: []byte(`{"x":1}`), Caller: caller, Workspace: "ws"}); err != nil {
		t.Fatal(err)
	}
	if got := s.take(); len(got) != 1 {
		t.Errorf("a replaying transport sent the dispatch %d times", len(got))
	}

	var seenProto []string
	var mu sync.Mutex
	h2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenProto = append(seenProto, r.Proto+" "+string(b))
		mu.Unlock()
		w.WriteHeader(201)
		io.WriteString(w, newJob)
	}))
	h2.EnableHTTP2 = true
	h2.StartTLS()
	defer h2.Close()
	hu, _ := CheckURL(h2.URL)
	supplied := New(Config{URL: hu, Token: token, Targets: []string{"*"}, Client: h2.Client()})
	t.Cleanup(supplied.Close)
	if _, err := supplied.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Args: []byte(`{"x":2}`), Caller: caller, Workspace: "ws"}); err != nil {
		t.Fatal(err)
	}
	own := New(Config{URL: hu, Token: token, Targets: []string{"*"}})
	t.Cleanup(own.Close)
	// Trust the server's certificate, as the dispatcher's own client
	// would a real one's, and offer what it offers: no protocol by name.
	own.own.TLSClientConfig = h2.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	own.own.TLSClientConfig.NextProtos = nil
	if _, err := own.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Args: []byte(`{"x":3}`), Caller: caller, Workspace: "ws"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{`HTTP/2.0 {"x":2}`, `HTTP/1.1 {"x":3}`}; !slices.Equal(seenProto, want) {
		t.Errorf("the server saw %q, want %q", seenProto, want)
	}
}

// h2cRefusing serves HTTP/2 without TLS (prior knowledge) and refuses the
// first stream of each connection with REFUSED_STREAM, a refusal after
// which an HTTP/2 client may send a request again; it answers 200 to any
// later stream. heads counts the requests, the HEADERS frames, it got.
func h2cRefusing(t *testing.T) (addr string, heads *atomic.Int32) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	heads = &atomic.Int32{}
	frame := func(w io.Writer, typ, flags byte, stream uint32, payload []byte) {
		h := make([]byte, 9)
		h[0], h[1], h[2] = byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
		h[3], h[4] = typ, flags
		binary.BigEndian.PutUint32(h[5:], stream)
		w.Write(append(h, payload...))
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				if _, err := io.ReadFull(r, make([]byte, 24)); err != nil { // the client preface
					return
				}
				frame(conn, 0x4, 0, 0, nil) // SETTINGS
				first := true
				for {
					h := make([]byte, 9)
					if _, err := io.ReadFull(r, h); err != nil {
						return
					}
					payload := make([]byte, int(h[0])<<16|int(h[1])<<8|int(h[2]))
					if _, err := io.ReadFull(r, payload); err != nil {
						return
					}
					stream := binary.BigEndian.Uint32(h[5:]) &^ (1 << 31)
					switch {
					case h[3] == 0x4 && h[4]&0x1 == 0: // SETTINGS, not an ACK
						frame(conn, 0x4, 0x1, 0, nil)
					case h[3] == 0x1: // HEADERS
						heads.Add(1)
						if first {
							first = false
							frame(conn, 0x3, 0, stream, []byte{0, 0, 0, 0x7}) // RST_STREAM REFUSED_STREAM
						} else {
							frame(conn, 0x1, 0x5, stream, []byte{0x88}) // :status 200, END_HEADERS|END_STREAM
						}
					}
				}
			}()
		}
	}()
	return l.Addr().String(), heads
}

// A dispatch without a body is sent once too, over a supplied HTTP/2
// client: after a refused stream, Go's HTTP/2 transport sends again a
// request whose body is nil, as the control shows, and the dispatcher's
// empty body, which it cannot rewind, keeps it from doing so. The refusal
// comes after the request went out, so the outcome is unknown.
func TestSingleAttemptRefusedStream(t *testing.T) {
	h2c := func() *http.Transport {
		tr := &http.Transport{Protocols: new(http.Protocols)}
		tr.Protocols.SetUnencryptedHTTP2(true)
		t.Cleanup(tr.CloseIdleConnections)
		return tr
	}
	addr, heads := h2cRefusing(t)
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/control", nil)
	resp, err := (&http.Client{Transport: h2c()}).Do(req)
	if err != nil || resp.StatusCode != 200 || heads.Load() != 2 {
		t.Fatalf("the control: %v %v, %d requests; want a 200 after one refusal", resp, err, heads.Load())
	}
	resp.Body.Close()

	heads.Store(0)
	var mutated atomic.Int32
	d := New(Config{URL: "http://" + addr, Token: token, Targets: []string{"*"}, Client: &http.Client{Transport: h2c()}})
	fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws", Mutated: func() { mutated.Add(1) }})
	var pe *platform.Error
	if fw != nil || !errors.As(err, &pe) || pe.Status != 504 || heads.Load() != 1 || mutated.Load() != 1 {
		t.Errorf("a bodyless dispatch: %+v %v, %d requests, Mutated %d; want one request and a 504", fw, err, heads.Load(), mutated.Load())
	}
}

// The dispatcher's own client does not take its settings from
// http.DefaultTransport, which a program may have replaced with a
// transport of another type.
func TestReplacedDefaultTransport(t *testing.T) {
	saved := http.DefaultTransport
	http.DefaultTransport = replaying{saved}
	defer func() { http.DefaultTransport = saved }()
	s := newStandIn(t)
	d := dispatcher(t, s.URL, "*")
	if _, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws"}); err != nil {
		t.Fatal(err)
	}
	if got := s.take(); len(got) != 1 {
		t.Errorf("the stand-in saw %d requests", len(got))
	}
}

func TestHasVersionNumber(t *testing.T) {
	for _, s := range []string{
		"CE v1.2.3", "EE v1.2.3-rc.1", "1.2.3", "v0.0.0", "CE 1.2.3+001",
		"EE 1.2.3-0.01a.rc-1+build.007",
	} {
		if !HasVersionNumber(s) {
			t.Errorf("rejected version %q", s)
		}
	}
	for _, s := range []string{
		"", "CE", "EE", `<meta charset="utf-8" content="initial-scale=1.0">`,
		"Error 503", "503", "2026-12-29", "CE v1.2.3+.",
		"Error 1.2.3", "CE  v1.2.3", "v1.2", "1.2.3.4", "1.02.3",
		"1.2.3-rc.01", "1.2.3-rc..1", "1.2.3+build.", "1.2.3+\xff",
	} {
		if HasVersionNumber(s) {
			t.Errorf("accepted unusable reply %q", s)
		}
	}
}

func TestServerVersionProbe(t *testing.T) {
	const version = "EE v1.2.3"
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"true", 200, "true\n"},
		{"false", 200, "false"},
		{"extra", 200, "true private"},
		{"oversized", 200, "true" + strings.Repeat(" ", 4093)},
		{"other success", 201, "true"},
		{"redirect", 307, "true"},
		{"transport", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deadline time.Time
			calls := 0
			client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("expected authenticated GET")
				}
				until, ok := r.Context().Deadline()
				if !ok || time.Until(until) > time.Second {
					t.Error("missing request bound")
				}
				if calls == 1 {
					deadline = until
					if r.URL.Path != "/base/api/version" {
						t.Errorf("version path: %s", r.URL.Path)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("EE"))}, nil
				}
				if !until.Equal(deadline) || r.URL.EscapedPath() != "/base/api/w/demo%20ws/variables/exists/f/demo/a%23b" {
					t.Errorf("wrong deadline or path: %v %s", until, r.URL.EscapedPath())
				}
				if tc.status == 0 {
					return nil, errors.New("private " + token)
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"/redirect"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			d := New(Config{URL: "https://example.invalid/base", Client: client, Timeout: time.Second, Token: token,
				Reads: true, Workspace: "demo ws", ServerVersion: version,
				Guard: &Guard{Versions: []string{version}, Variables: []string{"f/demo/a#b", "f/demo/v"}}})
			defer d.Close()
			stated, err := d.CheckVersion(t.Context())
			if calls != 2 {
				t.Fatalf("got %d requests", calls)
			}
			if tc.name == "true" {
				if stated != version || err != nil {
					t.Fatal(stated, err)
				}
			} else if stated != "" || err == nil || err.Error() != "remote windmill: workspace token check failed: expected 200 true from the first listed path's exists route" {
				t.Fatalf("unexpected result: %q, %v", stated, err)
			}
		})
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
	guarded := New(Config{URL: s.URL + "/base", Token: token, Guard: &Guard{Versions: []string{"CE v1.2.3"}}})
	defer guarded.Close()
	if _, err := guarded.CheckVersion(t.Context()); err == nil || errors.Is(err, ErrUnlistedVersion) {
		t.Fatalf("redirected version check: %v", err)
	}
	if got := s.take(); len(got) != 2 || got[1].Path != "/base/api/version" || got[1].Auth != "Bearer "+token {
		t.Error("version check did not use the configured address and bearer token")
	}
	if got := elsewhere.take(); len(got) != 0 {
		t.Errorf("the redirect's location saw %d requests", len(got))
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

	// An answer that is not 2xx, or not a job id, is not remembered; a
	// 201 with a job id, in the same scope, is.
	scope := platform.Host{}.EffectiveWorkspace()
	for _, a := range []struct {
		status int
		body   string
		kept   bool
	}{{400, "00000000-0000-4000-8000-0000000000b1", false}, {201, "00000000-0000-4000-8000-0000000000b2 and more", false}, {201, "00000000-0000-4000-8000-0000000000b3", true}} {
		s.setAnswer(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(a.status); io.WriteString(w, a.body) })
		fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws"})
		if err != nil || fw == nil || fw.Status != a.status || string(fw.Body) != a.body {
			t.Fatalf("the dispatch answered %d %q: %+v %v", a.status, a.body, fw, err)
		}
		bid := a.body[:36]
		s.setAnswer(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{}") })
		fw, err = d.Forward(context.Background(), bid, "ws", scope, "/api/w/ws/jobs_u/completed/get_result_maybe/"+bid, "")
		if err != nil || (fw != nil) != a.kept {
			t.Errorf("after a %d %q, the poll of %s: %+v %v; want forwarded %t", a.status, a.body, bid, fw, err, a.kept)
		}
	}
	s.take()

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

}

// The dispatcher keeps the latest MaxJobs jobs of each workspace scope:
// one scope's dispatches never push out another's, the same id in two
// scopes is two jobs, and MaxJobsTotal bounds all of them, the oldest of
// all going first.
func TestRetention(t *testing.T) {
	jobID := func(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", i) }
	key := func(scope string, i int) jobKey { return jobKey{scopeKey{"ws", scope}, jobID(i)} }
	held := func(d *Dispatcher, k jobKey) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, ok := d.jobs[k]
		return ok
	}
	count := func(d *Dispatcher) (jobs, all, scopes int) {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.jobs), d.all.Len(), len(d.scopes)
	}

	d := dispatcher(t, "http://127.0.0.1:1", "*")
	d.remember(key("quiet", 0))
	d.remember(key("busy", 0)) // the same id, another scope
	for i := 1; i <= MaxJobs; i++ {
		d.remember(key("busy", i))
	}
	if !held(d, key("quiet", 0)) {
		t.Errorf("a busy scope pushed out another scope's job")
	}
	if held(d, key("busy", 0)) || !held(d, key("busy", 1)) || !held(d, key("busy", MaxJobs)) {
		t.Errorf("the busy scope does not hold its latest %d", MaxJobs)
	}
	d.remember(key("busy", 1)) // again: it stays where it is
	if n, all, scopes := count(d); n != MaxJobs+1 || all != n || scopes != 2 {
		t.Errorf("%d jobs, %d in all, %d scopes; want %d, %d, 2", n, all, scopes, MaxJobs+1, MaxJobs+1)
	}

	// Across scopes, the total holds: the oldest of all goes first.
	d = dispatcher(t, "http://127.0.0.1:1", "*")
	for i := 0; i < MaxJobsTotal; i++ {
		d.remember(key(fmt.Sprint("s", i%32), i))
	}
	d.remember(key("late", 0))
	if held(d, key("s0", 0)) || !held(d, key("s1", 1)) || !held(d, key("late", 0)) {
		t.Errorf("past MaxJobsTotal, the oldest of all did not go")
	}
	if n, all, _ := count(d); n != MaxJobsTotal || all != n {
		t.Errorf("%d jobs, %d in all; want %d", n, all, MaxJobsTotal)
	}

	// Dispatches and forwards from many scopes at once.
	s := newStandIn(t)
	d = dispatcher(t, s.URL, "*")
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			host := platform.Host{Workspace: fmt.Sprint("scope-", g)}
			for i := 0; i < 20; i++ {
				fw, err := d.Dispatch(context.Background(), platform.Dispatch{Kind: platform.DispatchScript, Target: "f/a", Caller: caller, Workspace: "ws", Host: host})
				if err != nil || fw.Status != 201 {
					t.Errorf("a dispatch: %+v %v", fw, err)
					return
				}
				id := strings.ToLower(newJob)
				if _, err := d.Forward(context.Background(), id, "ws", host.Workspace, "/api/w/ws/jobs_u/get/"+id, ""); err != nil {
					t.Errorf("a forward: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if n, all, scopes := count(d); n != 8 || all != 8 || scopes != 8 {
		t.Errorf("%d jobs, %d in all, %d scopes; want 8 of each", n, all, scopes)
	}
}
