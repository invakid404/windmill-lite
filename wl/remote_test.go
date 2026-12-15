package wl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/internal/harness"
)

// remoteCases is testdata/remote/cases.json, whose note says what each
// field means.
type remoteCases struct {
	Targets    []string `json:"targets"`
	Token      string   `json:"token"`
	DispatchID string   `json:"dispatch_id"`
	Cases      []struct {
		Name, Flow string
		Args       json.RawMessage
		Requests   []remoteRequest
		Out        json.RawMessage
		Error      string
		Mutated    bool
	}
}

// remoteRequest is a request as the stand-in received it; Auth is its
// Authorization header.
type remoteRequest struct {
	Method, Path, Query, Body string
	Auth                      string `json:"-"`
}

func readRemoteCases(t *testing.T) remoteCases {
	t.Helper()
	var c remoteCases
	b, err := os.ReadFile(filepath.Join("testdata", "remote", "cases.json"))
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || len(c.Cases) == 0 {
		t.Fatalf("testdata/remote/cases.json: %v", err)
	}
	return c
}

// remoteStandIn is a loopback HTTP server that stands in for a real
// Windmill, as cases.json's note says, and records every request it serves.
type remoteStandIn struct {
	*httptest.Server
	mu   sync.Mutex
	seen []remoteRequest
}

func newRemoteStandIn(t *testing.T, c remoteCases) *remoteStandIn {
	s := &remoteStandIn{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, remoteRequest{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.Query().Encode(), Body: string(body), Auth: r.Header.Get("Authorization")})
		s.mu.Unlock()
		p := r.URL.Path
		reply := func(status int, ctype, body string) {
			w.Header().Set("Content-Type", ctype)
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
		switch {
		case r.Method == "POST" && strings.Contains(p, "/jobs/run/") && strings.HasSuffix(p, "/missing"):
			_, target, _ := strings.Cut(p, "/jobs/run/p/")
			reply(404, "text/plain; charset=utf-8", "Not found: no script at "+target)
		case r.Method == "POST" && strings.Contains(p, "/jobs/run/"):
			reply(201, "text/plain", c.DispatchID)
		case strings.Contains(p, "/jobs_u/completed/get_result_maybe/"):
			reply(200, "application/json", `{"started":true,"completed":true,"success":true,"result":"remote"}`)
		case strings.Contains(p, "/jobs_u/completed/get_result/"):
			reply(200, "application/json", `"remote"`)
		case strings.Contains(p, "/jobs_u/get/"):
			reply(200, "application/json", `{"id":"`+c.DispatchID+`","type":"CompletedJob","success":true}`)
		case strings.Contains(p, "/jobs_u/get_args/"):
			reply(200, "application/json", `{"x":1}`)
		case strings.Contains(p, "/jobs_u/get_root_job_id/"):
			reply(200, "application/json", `"`+c.DispatchID+`"`)
		default:
			reply(404, "text/plain", "not found")
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// take returns the requests seen since the last take, and forgets them.
func (s *remoteStandIn) take() []remoteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := s.seen
	s.seen = nil
	return seen
}

// buildRemoteBundle builds testdata/remote/windmill: the flow f/rt/client,
// whose step makes a call through the stock client of its codebase
// f/rt/cb, a copy of WL_WINDMILL_CLIENT's, and the flow f/rt/native, whose
// native step dispatches with fetch and reads the job it started; f/rt/local
// is a root script.
func buildRemoteBundle(t *testing.T, bun, client string) (out, runtimeDir string) {
	t.Helper()
	return buildClientBundle(t, bun, client, "remote", "f/rt/cb")
}

// buildClientBundle builds testdata/<fixture>/windmill for this engine
// version, with WL_WINDMILL_CLIENT's node_modules copied into the codebase
// at the slash-separated path codebase, from which the build inlines the
// stock client.
func buildClientBundle(t *testing.T, bun, client, fixture, codebase string) (out, runtimeDir string) {
	t.Helper()
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(t.TempDir(), "windmill")
	if err := os.CopyFS(folder, os.DirFS(filepath.Join("testdata", fixture, "windmill"))); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(folder, filepath.FromSlash(codebase), "node_modules"), os.DirFS(filepath.Join(client, "node_modules"))); err != nil {
		t.Fatal(err)
	}
	runtimeDir = filepath.Join(repo, "harnesses", "bun", "runtime")
	out = filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder:         folder,
		EngineVersion:  Version(),
		Bun:            bun,
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: runtimeDir,
		Out:            out,
		Work:           filepath.Join(t.TempDir(), "work"),
	}); err != nil {
		t.Fatal(err)
	}
	return out, runtimeDir
}

// TestRemoteWindmillOptions checks what Open refuses in
// Options.RemoteWindmill, naming the field and never the value: a URL that
// is not an http or https base URL, an empty token or one with a control
// character, no target, a pattern that is not one, or that names a root
// of the bundle as a whole path, and a negative timeout. A host gets
// engine_refused for it. A glob that matches a root, and "*", are
// accepted: they still apply to the targets that are not roots.
func TestRemoteWindmillOptions(t *testing.T) {
	dir := writeTestBundle(t, "test-engine", nil, nil)
	const marker = "s3cr3t-marker"
	ok := RemoteWindmill{URL: "https://windmill.example.com/", Token: "tok-" + marker, DispatchTargets: []string{"f/t/*", "*", "f/other/x"}, Timeout: time.Second}
	rt, err := Open(dir, Options{EngineVersion: "test-engine", RemoteWindmill: &ok})
	if err != nil {
		t.Fatal(err)
	}
	if rt.remote == nil || rt.services.Remote == nil {
		t.Fatal("the runtime has no remote dispatcher")
	}
	rt.Close()
	for _, c := range []struct {
		name  string
		edit  func(r *RemoteWindmill)
		field string
	}{
		{"no URL", func(r *RemoteWindmill) { r.URL = "" }, "RemoteWindmill.URL"},
		{"user information", func(r *RemoteWindmill) { r.URL = "https://u:" + marker + "@windmill.example.com" }, "RemoteWindmill.URL"},
		{"a query", func(r *RemoteWindmill) { r.URL = "https://windmill.example.com/?token=" + marker }, "RemoteWindmill.URL"},
		{"a fragment", func(r *RemoteWindmill) { r.URL = "https://windmill.example.com/#" + marker }, "RemoteWindmill.URL"},
		{"another scheme", func(r *RemoteWindmill) { r.URL = "ftp://" + marker + ".example" }, "RemoteWindmill.URL"},
		{"no host", func(r *RemoteWindmill) { r.URL = "https:///" + marker }, "RemoteWindmill.URL"},
		{"no token", func(r *RemoteWindmill) { r.Token = "" }, "RemoteWindmill.Token"},
		{"a control character", func(r *RemoteWindmill) { r.Token = marker + "\n" }, "RemoteWindmill.Token"},
		{"no target", func(r *RemoteWindmill) { r.DispatchTargets = nil }, "RemoteWindmill.DispatchTargets"},
		{"a bad pattern", func(r *RemoteWindmill) { r.DispatchTargets = []string{"*", "f/[" + marker + "]"} }, "RemoteWindmill.DispatchTargets[1]"},
		{"an empty pattern", func(r *RemoteWindmill) { r.DispatchTargets = []string{""} }, "RemoteWindmill.DispatchTargets[0]"},
		{"a leading slash", func(r *RemoteWindmill) { r.DispatchTargets = []string{"/f/" + marker} }, "RemoteWindmill.DispatchTargets[0]"},
		{"a root of the bundle", func(r *RemoteWindmill) { r.DispatchTargets = []string{"f/x/y", "f/t/echo"} }, "RemoteWindmill.DispatchTargets[1]"},
		{"a negative timeout", func(r *RemoteWindmill) { r.Timeout = -time.Second }, "RemoteWindmill.Timeout"},
	} {
		r := ok
		r.DispatchTargets = slices.Clone(ok.DispatchTargets)
		c.edit(&r)
		_, err := Open(dir, Options{EngineVersion: "test-engine", RemoteWindmill: &r})
		if err == nil || !strings.Contains(err.Error(), c.field) {
			t.Errorf("%s: Open returned %v, want a refusal that names %s", c.name, err, c.field)
		} else if strings.Contains(err.Error(), marker) {
			t.Errorf("%s: the refusal %q holds the value", c.name, err)
		}
	}
	work := t.TempDir()
	bad := ok
	bad.URL = "https://windmill.example.com/?token=" + marker
	_, err, _, w := openHost(t, dir, Options{Host: &Host{Workdir: work}, RemoteWindmill: &bad}, work)
	if err == nil || w.Reject == nil || w.Reject.Code != harness.RejectEngine || !strings.Contains(w.Reject.Message, "RemoteWindmill.URL") {
		t.Fatalf("a host with a bad URL: %v, welcome %+v; want engine_refused naming the field", err, w)
	}
	if strings.Contains(w.Reject.Message, marker) || strings.Contains(err.Error(), marker) {
		t.Fatalf("the host's refusal %q or Open's error holds the value", w.Reject.Message)
	}
}

// TestRemoteDispatch is the acceptance test of Options.RemoteWindmill, on
// the pinned Bun 1.4.3 with the stock windmill-client@1.862.0, in warm and
// fresh mode; host mode's is TestHostRemoteDispatch in cmd/windmill-lite. A
// loopback server stands in for the real Windmill. Each case of
// testdata/remote/cases.json runs a flow whose step dispatches through the
// stock client or a native step's fetch, and checks the requests that the
// server saw, what the step read and the run's MayHaveMutated:
//
//   - A target that a pattern matches is started on the server with the
//     step's body byte for byte, its tag and schedule, and the token; the
//     step's own job ids as parent_job and root_job are gone, and a parent
//     that the step names itself stays. The server's answer reaches the
//     step unchanged, an error answer included.
//   - The result polls and job reads of the job it started go to the
//     server, with the step's query, so that runScriptByPath and runFlow
//     return the server's result.
//   - A root of the bundle runs in the runtime though a pattern matches it,
//     and a target that no pattern matches keeps the 501 of a target not
//     in the bundle.
//
// Each run's trace lists D25. The token is in no step's environment, no
// run's result or trace, and no diagnostic line. Then, in warm mode: a
// server that does not listen answers 503 and leaves MayHaveMutated false;
// one that drops the connection after it read the request answers 504,
// outcome unknown, and sets it.
func TestRemoteDispatch(t *testing.T) {
	bun := bunOrSkip(t)
	client := windmillClientOrSkip(t)
	cases := readRemoteCases(t)
	out, runtimeDir := buildRemoteBundle(t, bun, client)
	server := newRemoteStandIn(t, cases)
	expand := func(s string) string { return strings.ReplaceAll(s, "{id}", cases.DispatchID) }
	for _, mode := range []string{ModuleStateWarm, ModuleStateFresh} {
		t.Run(mode, func(t *testing.T) {
			var diag lockedBuffer
			rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, ModuleState: mode, Diagnostics: &diag,
				RemoteWindmill: &RemoteWindmill{URL: server.URL, Token: cases.Token, DispatchTargets: cases.Targets}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			for _, c := range cases.Cases {
				t.Run(c.Name, func(t *testing.T) {
					server.take()
					// A bound, so that a poll the client repeats ends the run.
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					res, err := rt.Run(ctx, c.Flow, c.Args, RunOptions{})
					if err != nil {
						t.Fatal(err)
					}
					checkRemoteRun(t, cases, c.Error, c.Out, c.Mutated, res)
					seen := server.take()
					want := make([]remoteRequest, len(c.Requests))
					for i, r := range c.Requests {
						want[i] = remoteRequest{Method: r.Method, Path: expand(r.Path), Query: r.Query, Body: r.Body}
					}
					for i := range seen {
						if seen[i].Auth != "Bearer "+cases.Token {
							t.Errorf("request %d carries %q, not the token", i, seen[i].Auth)
						}
						seen[i].Auth = ""
					}
					if !slices.Equal(seen, want) {
						t.Errorf("the server saw\n%+v\nwant\n%+v", seen, want)
					}
				})
			}
			if strings.Contains(diag.String(), cases.Token) {
				t.Errorf("a diagnostic line holds the token")
			}
		})
	}

	// A Windmill that does not listen: the request is never written.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	l.Close()
	// One that reads the request and drops the connection.
	dropping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	}))
	defer dropping.Close()
	for _, c := range []struct {
		name, url string
		status    int
		text      string
		mutated   bool
	}{
		{"unavailable", closed, 503, "remote windmill unavailable: jobs/run/p/f/remote/script: ", false},
		{"outcome unknown", dropping.URL, 504, "remote windmill: dispatch outcome unknown: jobs/run/p/f/remote/script: ", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, ModuleState: ModuleStateWarm,
				RemoteWindmill: &RemoteWindmill{URL: c.url, Token: cases.Token, DispatchTargets: []string{"*"}}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			res, err := rt.Run(ctx, "f/rt/native", json.RawMessage(`{"target":"f/remote/script"}`), RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != StatusSuccess || res.MayHaveMutated != c.mutated {
				t.Fatalf("the run ended %s, MayHaveMutated %t: %s", res.Status, res.MayHaveMutated, res.Result)
			}
			var step struct {
				Out struct {
					Status int
					Body   string
				}
			}
			if err := json.Unmarshal(res.Result, &step); err != nil || step.Out.Status != c.status || !strings.HasPrefix(step.Out.Body, c.text) {
				t.Errorf("the step read %s, want %d %q", res.Result, c.status, c.text)
			}
			if bytes.Contains(resultText(t, res), []byte(cases.Token)) {
				t.Errorf("the run's result or trace holds the token")
			}
		})
	}

	// A host's client that has the dispatch and has not answered when the
	// run is canceled: the run that comes back may have mutated, though
	// the client has not returned yet.
	t.Run("canceled while a supplied client holds the dispatch", func(t *testing.T) {
		got, release := make(chan struct{}), make(chan struct{})
		var gotOnce, releaseOnce sync.Once
		client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			gotOnce.Do(func() { close(got) })
			<-release
			return nil, io.ErrUnexpectedEOF
		})}
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, ModuleState: ModuleStateWarm,
			RemoteWindmill: &RemoteWindmill{URL: closed, Token: cases.Token, DispatchTargets: []string{"*"}, HTTPClient: client}})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		defer releaseOnce.Do(func() { close(release) })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan *Result, 1)
		go func() {
			res, err := rt.Run(ctx, "f/rt/native", json.RawMessage(`{"target":"f/remote/script"}`), RunOptions{})
			if err != nil {
				t.Error(err)
			}
			done <- res
		}()
		select {
		case <-got:
		case <-time.After(time.Minute):
			t.Fatal("the client never got the dispatch")
		}
		cancel()
		var res *Result
		select {
		case res = <-done:
		case <-time.After(time.Minute):
			t.Fatal("the canceled run did not end while the client held the dispatch")
		}
		if res == nil || res.Status != StatusCanceled || !res.MayHaveMutated {
			t.Fatalf("the canceled run: %+v; want canceled, MayHaveMutated", res)
		}
		releaseOnce.Do(func() { close(release) })
	})
}

// transportFunc is a function as an HTTP transport.
type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// resultText is res as text for a test to search: its result, warnings,
// latched error, answer and trace (traceJSON), which json.Marshal of a
// Result cannot write.
func resultText(t *testing.T, res *Result) []byte {
	t.Helper()
	m := map[string]any{"id": res.ID, "status": res.Status, "result": res.Result, "warnings": res.Warnings, "answer": res.Answer}
	if res.Latched != nil {
		m["latched"] = res.Latched.Error()
	}
	if res.Trace != nil {
		m["trace"] = traceJSON(res.Trace)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// checkRemoteRun checks a run of a case of testdata/remote/cases.json: its
// status, the step's out or the failed step's error, MayHaveMutated, D25,
// and that neither the step's environment nor the run's result and trace
// hold the token.
func checkRemoteRun(t *testing.T, cases remoteCases, failure string, out json.RawMessage, mutated bool, res *Result) {
	t.Helper()
	if bytes.Contains(resultText(t, res), []byte(cases.Token)) {
		t.Errorf("the run's result or trace holds the token")
	}
	if res.Trace == nil || !slices.Contains(res.Trace.Deviations, "D25") {
		t.Errorf("the trace lists the deviations %v, without D25", res.Trace.Deviations)
	}
	if res.MayHaveMutated != mutated {
		t.Errorf("MayHaveMutated %t, want %t", res.MayHaveMutated, mutated)
	}
	if failure != "" {
		if res.Status != StatusFailure || !strings.Contains(string(res.Result), failure) {
			t.Errorf("the run ended %s: %s; want a failure with %q", res.Status, res.Result, failure)
		}
		return
	}
	if res.Status != StatusSuccess {
		t.Fatalf("the run ended %s: %s", res.Status, res.Result)
	}
	var step struct {
		Out json.RawMessage
		Env stepEnv
	}
	if err := json.Unmarshal(res.Result, &step); err != nil {
		t.Fatalf("the step's result %s: %v", res.Result, err)
	}
	want := json.RawMessage(strings.ReplaceAll(string(out), "{id}", cases.DispatchID))
	if ok, err := jsonEqual(step.Out, want); err != nil || !ok {
		t.Errorf("the step read %s, want %s", step.Out, want)
	}
	if step.Env.Size == 0 || step.Env.Token {
		t.Errorf("the step's environment %+v: empty, or a value holds the token", step.Env)
	}
}

// stepEnv is what a fixture's step reports of its environment, which it
// never returns: how many entries it has, and whether a value holds
// s3cr3t, a part of every test's token.
type stepEnv struct {
	Size  int
	Token bool
}

// lockedBuffer is a bytes.Buffer that is safe for concurrent writes, for
// Options.Diagnostics.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
