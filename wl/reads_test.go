package wl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// readsToken is the token of TestRemoteReads's stand-in.
const readsToken = "wm-reads-s3cr3t"

// readsStandIn stands in for a real Windmill's reads, in the workspace
// acme: the resource f/app/db, whose value refers to the secret f/app/pw,
// the variables f/app/pw and f/app/plain, each as the API's record, a
// listing, and the exists checks, true for f/app/db alone; anything else
// is a 404. It records each request.
func readsStandIn(t *testing.T) (*httptest.Server, func() []remoteRequest) {
	var mu sync.Mutex
	var seen []remoteRequest
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, remoteRequest{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Body: string(body), Auth: r.Header.Get("Authorization")})
		mu.Unlock()
		reply := func(body string) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, body)
		}
		route, ok := strings.CutPrefix(r.URL.Path, "/api/w/acme/")
		switch {
		case !ok || r.Method != "GET":
		case route == "resources/get/f/app/db":
			reply(`{"workspace_id":"acme","path":"f/app/db","resource_type":"postgresql","value":{"host":"db.remote","password":"$var:f/app/pw"},"is_oauth":false}`)
			return
		case route == "variables/get/f/app/pw":
			reply(`{"workspace_id":"acme","path":"f/app/pw","value":"pw-remote","is_secret":true}`)
			return
		case route == "variables/get/f/app/plain":
			reply(`{"workspace_id":"acme","path":"f/app/plain","value":"from the real Windmill","is_secret":false}`)
			return
		case route == "resources/list":
			reply(`[{"path":"f/app/db","resource_type":"postgresql"}]`)
			return
		case strings.HasPrefix(route, "resources/exists/"), strings.HasPrefix(route, "variables/exists/"):
			reply(strconv.FormatBool(route == "resources/exists/f/app/db"))
			return
		}
		w.WriteHeader(404)
		io.WriteString(w, "Not found: nothing there")
	}))
	t.Cleanup(s.Close)
	return s, func() []remoteRequest {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

// readsRun is what testdata/reads's flow f/rd/main returns.
type readsRun struct {
	Client struct {
		Arg, First, Again struct{ Host, Password string }
		Plain, Pw         string
		Env               stepEnv
	}
	Stock struct {
		List         json.RawMessage
		Fresh        json.RawMessage
		HeldRemotely string
	}
	Raw, List, Exists, NoVariable, Update struct {
		Status int
		Body   string
	}
}

// TestRemoteReads is the acceptance test of RemoteWindmill.Reads, on the
// pinned Bun 1.4.3 with the stock windmill-client@1.862.0, in warm and
// fresh mode. A loopback server stands in for the real Windmill, in the
// identity's workspace. The flow f/rd/main of testdata/reads reads through
// the stock client, a worker's $res: argument and a native step's fetch:
//
//   - The interpolated read, the raw read and the $res: argument read the
//     real Windmill's record, interpolated by windmill-lite's own rules, its
//     $var: reference to a secret included.
//   - The sync folder's copies of f/app/db and f/app/plain, which the bundle
//     holds, are not read: a runtime without remote reads reads them.
//   - The listing goes with its query as the step sent it, and an exists
//     check of a path that no local source holds goes too; Windmill's answer
//     reaches the step unchanged. The stock client's own listing gets the
//     array, and its setState checks exists there: a path that no source
//     holds becomes a local state, which the step reads back, and the
//     update of one that only the real Windmill holds fails.
//   - An update of a variable that only the real Windmill holds is a local
//     404, and no write reaches the server.
//   - Each run makes one record lookup of each path on the server; the
//     next run makes its own.
//   - A host variable answers first, and its path is not read remotely.
//
// Each flow run's trace lists D26 and not D25. The token is in no step's
// environment, no run's result or trace, and no diagnostic line.
func TestRemoteReads(t *testing.T) {
	bun := bunOrSkip(t)
	client := windmillClientOrSkip(t)
	out, runtimeDir := buildClientBundle(t, bun, client, "reads", "f/rd/cb")
	server, take := readsStandIn(t)
	identity := Identity{Workspace: "acme"}
	run := func(t *testing.T, rt *Runtime) (readsRun, *Result) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res, err := rt.Run(ctx, "f/rd/main", json.RawMessage(`{}`), RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var got readsRun
		if res.Status != StatusSuccess || json.Unmarshal(res.Result, &got) != nil {
			t.Fatalf("the run ended %s: %s", res.Status, res.Result)
		}
		return got, res
	}
	for _, mode := range []string{ModuleStateWarm, ModuleStateFresh} {
		t.Run(mode, func(t *testing.T) {
			var diag lockedBuffer
			rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, ModuleState: mode, Diagnostics: &diag, Identity: identity,
				RemoteWindmill: &RemoteWindmill{URL: server.URL, Token: readsToken, Reads: true}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			for i := range 2 {
				take()
				got, res := run(t, rt)
				c := got.Client
				db := struct{ Host, Password string }{"db.remote", "pw-remote"}
				if c.First != db || c.Again != db || c.Arg.Host != "db.remote" || c.Plain != "from the real Windmill" || c.Pw != "pw-remote" {
					t.Errorf("run %d: the stock client and the argument read %+v", i, c)
				}
				if got.Raw.Status != 200 || got.Raw.Body != `{"host":"db.remote","password":"$var:f/app/pw"}` {
					t.Errorf("run %d: the raw read %+v", i, got.Raw)
				}
				if got.List.Status != 200 || got.List.Body != `[{"path":"f/app/db","resource_type":"postgresql"}]` || got.Exists.Body != "true" || got.NoVariable.Body != "false" {
					t.Errorf("run %d: the listing %+v, the exists checks %+v and %+v", i, got.List, got.Exists, got.NoVariable)
				}
				if got.Update.Status != 404 {
					t.Errorf("run %d: the update of a remote variable %+v, want a local 404", i, got.Update)
				}
				if ok, err := jsonEqual(got.Stock.List, json.RawMessage(`[{"path":"f/app/db","resource_type":"postgresql"}]`)); err != nil || !ok || string(got.Stock.Fresh) != "1" || got.Stock.HeldRemotely == "no error" {
					t.Errorf("run %d: the stock client's listing and states %+v", i, got.Stock)
				}
				counts := map[string]int{}
				for _, r := range take() {
					if r.Auth != "Bearer "+readsToken || r.Method != "GET" || r.Body != "" {
						t.Errorf("run %d: the server saw %+v", i, r)
					}
					// The stock client's listing spells its query in its
					// own order.
					q, _ := url.ParseQuery(r.Query)
					counts[r.Path+"?"+q.Encode()]++
				}
				want := map[string]int{
					"/api/w/acme/resources/get/f/app/db?":                                   1,
					"/api/w/acme/variables/get/f/app/pw?":                                   1,
					"/api/w/acme/variables/get/f/app/plain?":                                1,
					"/api/w/acme/resources/list?page=2&per_page=1&resource_type=postgresql": 2,
					"/api/w/acme/resources/exists/f/app/db?":                                2,
					"/api/w/acme/variables/exists/f/app/none?":                              1,
				}
				if i == 0 {
					// The state that the first run creates is local from
					// then on.
					want["/api/w/acme/resources/exists/f/app/fresh?"] = 1
				}
				if len(counts) != len(want) {
					t.Errorf("run %d: the server saw %v, want %v", i, counts, want)
				}
				for k, n := range want {
					if counts[k] != n {
						t.Errorf("run %d: the server saw %s %d times, want %d", i, k, counts[k], n)
					}
				}
				if res.Trace == nil || !slices.Contains(res.Trace.Deviations, "D26") || slices.Contains(res.Trace.Deviations, "D25") {
					t.Errorf("run %d: the deviations %v, want D26 and not D25", i, res.Trace.Deviations)
				}
				if bytes.Contains(resultText(t, res), []byte(readsToken)) || c.Env.Size == 0 || c.Env.Token {
					t.Errorf("run %d: the run's result or trace holds the token, or a step's environment %+v", i, c.Env)
				}
			}
			if strings.Contains(diag.String(), readsToken) {
				t.Errorf("a diagnostic line holds the token")
			}
		})
	}

	// A host variable answers first: its path never reaches the server.
	t.Run("host variable", func(t *testing.T) {
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Identity: identity,
			Variables:      map[string]Variable{"f/app/plain": {Value: "from the host"}},
			RemoteWindmill: &RemoteWindmill{URL: server.URL, Token: readsToken, Reads: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		take()
		if got, _ := run(t, rt); got.Client.Plain != "from the host" {
			t.Errorf("the variable read %q", got.Client.Plain)
		}
		for _, r := range take() {
			if strings.Contains(r.Path, "f/app/plain") {
				t.Errorf("the server saw %+v", r)
			}
		}
	})

	// Without remote reads, the bundle's copies answer and nothing is sent;
	// the secret, which no bundle holds, is the host's. The listing is not
	// served, so the flow fails on it.
	t.Run("no reads", func(t *testing.T) {
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Identity: identity,
			Variables: map[string]Variable{"f/app/pw": {Value: "pw-host", Secret: true}}})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		take()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res, err := rt.Run(ctx, "f/rd/cb/read", json.RawMessage(`{"db":null}`), RunOptions{Kind: KindScript})
		var got struct {
			First struct{ Host, Password string }
			Plain string
		}
		if err != nil || res.Status != StatusSuccess || json.Unmarshal(res.Result, &got) != nil || got.First.Host != "db.bundle" || got.Plain != "from the bundle" {
			t.Errorf("the reads without remote reads: %v %+v", err, res)
		}
		res, err = rt.Run(ctx, "f/rd/main", json.RawMessage(`{}`), RunOptions{})
		if err != nil || res.Status != StatusFailure || !strings.Contains(string(res.Result), "GET /w/{ws}/resources/list") {
			t.Errorf("the listing without remote reads: %v %+v", err, res)
		}
		if seen := take(); len(seen) != 0 {
			t.Errorf("the server saw %+v", seen)
		}
	})
}

// scopeStandIn stands in for a real Windmill in every workspace: the
// resource f/app/db, whose host names the workspace and how many times it
// was read there (db.<workspace>.<n>), and whose password refers to the
// secret f/app/pw, pw-<workspace>; and the variable f/app/plain. count
// gives how many times a route was read in a workspace.
func scopeStandIn(t *testing.T) (*httptest.Server, func(ws, route string) int) {
	var mu sync.Mutex
	reads := map[string]int{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, route, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/w/"), "/")
		mu.Lock()
		reads[ws+" "+route]++
		n := reads[ws+" "+route]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch route {
		case "resources/get/f/app/db":
			fmt.Fprintf(w, `{"workspace_id":%q,"path":"f/app/db","resource_type":"postgresql","value":{"host":"db.%s.%d","password":"$var:f/app/pw"},"is_oauth":false}`, ws, ws, n)
		case "variables/get/f/app/pw":
			fmt.Fprintf(w, `{"workspace_id":%q,"path":"f/app/pw","value":"pw-%s","is_secret":true}`, ws, ws)
		case "variables/get/f/app/plain":
			fmt.Fprintf(w, `{"workspace_id":%q,"path":"f/app/plain","value":"plain-%s","is_secret":false}`, ws, ws)
		default:
			w.WriteHeader(404)
			io.WriteString(w, "Not found: nothing there")
		}
	}))
	t.Cleanup(s.Close)
	return s, func(ws, route string) int {
		mu.Lock()
		defer mu.Unlock()
		return reads[ws+" "+route]
	}
}

// TestRemoteReadsScope checks what a run reads from the real Windmill and
// what it shows of it, on the pinned Bun 1.4.3 with the stock
// windmill-client@1.862.0, in warm mode. A loopback server stands in for
// the real Windmill in every workspace (scopeStandIn). The flow f/rd/scope
// reads f/app/db as an argument in a step, in a run of f/rd/quiet that a
// step dispatches locally, and in a step again.
//
//   - A host plugin that answers f/app/db answers it for the flow's steps,
//     for the dispatched run, for a flow that a step dispatches (f/rd/nested
//     runs f/rd/one) and for f/rd/quiet run as a root script: the server is
//     never asked. Its failure latches the root script.
//   - With Options.ReadCache, a flow that a step dispatches has a read cache
//     of its own: its argument and its two reads of f/app/db get one
//     answer of a plugin that answers anew each time.
//   - Each run keeps its own records: the dispatched run reads f/app/db
//     anew, and the parent's later step reads the parent's record.
//   - The secret that f/app/db's value refers to is masked in the trace,
//     its resolved arguments included, and in the records that hooks get,
//     though no step returns it; a root script's error that quotes it is
//     masked too, and so is one that flow_env reads (f/rd/env).
//   - The error of a script or a flow that a step dispatches, which quotes
//     the secret that only that run read, reaches the dispatching step
//     masked: what waitJob throws, its result and a script job's record
//     (f/rd/cb/childfail).
//   - The result cache keeps no result that holds such a secret
//     (f/rd/cached): the next run, and a run of another runtime that shares
//     the cache, run that step again, while the cache answers the step
//     whose result holds none.
//   - Runs of two configured workspaces that overlap each read in their
//     own. A run whose InvocationEnv hook sets WM_WORKSPACE, with none
//     configured, makes its step's calls there, the record's references
//     included, while the worker resolves its arguments in the run's
//     workspace.
func TestRemoteReadsScope(t *testing.T) {
	bun := bunOrSkip(t)
	client := windmillClientOrSkip(t)
	out, runtimeDir := buildClientBundle(t, bun, client, "reads", "f/rd/cb")
	server, count := scopeStandIn(t)
	reads := &RemoteWindmill{URL: server.URL, Token: readsToken, Reads: true}
	run := func(t *testing.T, rt *Runtime, path, args string, opts RunOptions) *Result {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res, err := rt.Run(ctx, path, json.RawMessage(args), opts)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	hosts := func(t *testing.T, res *Result) []string {
		t.Helper()
		var got struct{ Hosts []string }
		if res.Status != StatusSuccess || json.Unmarshal(res.Result, &got) != nil {
			t.Fatalf("the run ended %s: %s", res.Status, res.Result)
		}
		return got.Hosts
	}

	t.Run("plugin", func(t *testing.T) {
		plugin := filepath.Join(t.TempDir(), "plugin.ts")
		src := `export default {
  resource(path: string) {
    if (path === "f/app/boom") throw new Error("the plugin failed");
    if (path === "f/app/db") return { type: "postgresql", value: { host: "db.plugin", password: "pw-plugin" } };
  },
};
`
		if err := os.WriteFile(plugin, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Plugin: plugin, RemoteWindmill: reads})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		if got := hosts(t, run(t, rt, "f/rd/scope", `{}`, RunOptions{})); !slices.Equal(got, []string{"db.plugin", "db.plugin", "db.plugin"}) {
			t.Errorf("the flow, its dispatched run and its last step read %q", got)
		}
		if got := hosts(t, run(t, rt, "f/rd/quiet", `{"db":"$res:f/app/db"}`, RunOptions{Kind: KindScript})); !slices.Equal(got, []string{"db.plugin"}) {
			t.Errorf("the root script read %q", got)
		}
		res := run(t, rt, "f/rd/nested", `{}`, RunOptions{})
		var nested readsRun
		if res.Status != StatusSuccess || json.Unmarshal(res.Result, &nested.Client) != nil {
			t.Fatalf("the flow that dispatches a flow ended %s: %s", res.Status, res.Result)
		}
		if g := nested.Client; g.Arg.Host != "db.plugin" || g.First.Host != "db.plugin" || g.Again.Host != "db.plugin" {
			t.Errorf("the dispatched flow read %+v, %+v and %+v", g.Arg, g.First, g.Again)
		}
		if n := count("windmill-lite", "resources/get/f/app/db"); n != 0 {
			t.Errorf("the server was asked for f/app/db %d times", n)
		}
		// The plugin's failure latches the root script, as it latches a
		// flow run.
		if res := run(t, rt, "f/rd/quiet", `{"db":"$res:f/app/boom"}`, RunOptions{Kind: KindScript}); res.Status != StatusLatched {
			t.Errorf("the root script whose provider failed ended %s: %s", res.Status, res.Result)
		}
	})

	t.Run("a dispatched flow's read cache", func(t *testing.T) {
		plugin := filepath.Join(t.TempDir(), "plugin.ts")
		src := `export default {
  resource(path: string) {
    if (path === "f/app/db") return { type: "postgresql", value: { host: "db." + crypto.randomUUID(), password: "pw-plugin" } };
  },
};
`
		if err := os.WriteFile(plugin, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, Plugin: plugin, ReadCache: true, RemoteWindmill: reads})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		res := run(t, rt, "f/rd/nested", `{}`, RunOptions{})
		var nested readsRun
		if res.Status != StatusSuccess || json.Unmarshal(res.Result, &nested.Client) != nil {
			t.Fatalf("the flow that dispatches a flow ended %s: %s", res.Status, res.Result)
		}
		if g := nested.Client; g.Arg.Host == "" || g.First != g.Arg || g.Again != g.Arg {
			t.Errorf("the dispatched flow read %+v, %+v and %+v, want one answer", g.Arg, g.First, g.Again)
		}
	})

	rt, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, RemoteWindmill: reads})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	t.Run("runs and secrets", func(t *testing.T) {
		var mu sync.Mutex
		var records []byte
		hooks := &Hooks{OnModuleEnd: func(_ context.Context, _ RunHandle, _ Site, rec StepRecord) error {
			b, _ := json.Marshal(recordJSON(rec))
			mu.Lock()
			records = append(records, b...)
			mu.Unlock()
			return nil
		}}
		res := run(t, rt, "f/rd/scope", `{}`, RunOptions{Hooks: hooks})
		if got := hosts(t, res); !slices.Equal(got, []string{"db.windmill-lite.1", "db.windmill-lite.2", "db.windmill-lite.1"}) {
			t.Errorf("the flow, its dispatched run and its last step read %q", got)
		}
		if n := count("windmill-lite", "resources/get/f/app/db"); n != 2 {
			t.Errorf("the server was asked for f/app/db %d times, want 2: the flow and the run it dispatched", n)
		}
		b := resultText(t, res)
		if bytes.Contains(b, []byte("pw-windmill-lite")) || !bytes.Contains(b, []byte(`"password":"[secret]"`)) {
			t.Errorf("the run's result and trace: %s", b)
		}
		mu.Lock()
		if bytes.Contains(records, []byte("pw-windmill-lite")) || !bytes.Contains(records, []byte("[secret]")) {
			t.Errorf("the records that the hook got: %s", records)
		}
		mu.Unlock()
		res = run(t, rt, "f/rd/quiet", `{"db":"$res:f/app/db","fail":true}`, RunOptions{Kind: KindScript})
		if res.Status != StatusFailure || bytes.Contains(res.Result, []byte("pw-windmill-lite")) || !bytes.Contains(res.Result, []byte("[secret]")) {
			t.Errorf("the root script's error: %s %s", res.Status, res.Result)
		}
	})

	t.Run("flow_env", func(t *testing.T) {
		res := run(t, rt, "f/rd/env", `{}`, RunOptions{Identity: Identity{Workspace: "ws-env"}})
		if got := hosts(t, res); !slices.Equal(got, []string{"env"}) {
			t.Errorf("the step read %q", got)
		}
		if b := resultText(t, res); bytes.Contains(b, []byte("pw-ws-env")) || !bytes.Contains(b, []byte(`"password":"[secret]"`)) {
			t.Errorf("the run's result and trace: %s", b)
		}
	})

	t.Run("a dispatched run's error", func(t *testing.T) {
		for _, c := range []struct{ kind, args, ws string }{
			{"script", `{}`, "ws-child"},
			{"flow", `{"flow":true}`, "ws-childflow"},
		} {
			res := run(t, rt, "f/rd/cb/childfail", c.args, RunOptions{Kind: KindScript, Identity: Identity{Workspace: c.ws}})
			var got struct{ Waited, Job, Result string }
			if res.Status != StatusSuccess || json.Unmarshal(res.Result, &got) != nil {
				t.Fatalf("%s: the run ended %s: %s", c.kind, res.Status, res.Result)
			}
			for what, text := range map[string]string{"what waitJob threw": got.Waited, "the job's record": got.Job, "the job's result": got.Result} {
				if c.kind == "flow" && what == "the job's record" {
					continue
				}
				if strings.Contains(text, "pw-"+c.ws) || !strings.Contains(text, "[secret]") {
					t.Errorf("%s: %s: %s", c.kind, what, text)
				}
			}
			if b := resultText(t, res); bytes.Contains(b, []byte("pw-"+c.ws)) {
				t.Errorf("%s: the run's result and trace: %s", c.kind, b)
			}
			if n := count(c.ws, "variables/get/f/app/pw"); n != 1 {
				t.Errorf("%s: the server was asked for f/app/pw %d times, want 1: by the dispatched run alone", c.kind, n)
			}
		}
	})

	t.Run("result cache", func(t *testing.T) {
		cached := func(t *testing.T, rt *Runtime, ws string) (host string, b []byte) {
			t.Helper()
			res := run(t, rt, "f/rd/cached", `{}`, RunOptions{Identity: Identity{Workspace: ws}})
			var got struct{ Host string }
			if res.Status != StatusSuccess || json.Unmarshal(res.Result, &got) != nil {
				t.Fatalf("the run ended %s: %s", res.Status, res.Result)
			}
			return got.Host, resultText(t, res)
		}
		// Two runs of one runtime, with its own cache: the second runs the
		// step whose result holds the secret again, and masks it, and gets
		// the other step's result from the cache.
		first, _ := cached(t, rt, "ws-cache")
		again, b := cached(t, rt, "ws-cache")
		if first != "db.ws-cache.1" || again != first {
			t.Errorf("the runs got the hosts %q and %q, want db.ws-cache.1 twice", first, again)
		}
		if bytes.Contains(b, []byte("pw-ws-cache")) || !bytes.Contains(b, []byte("[secret]")) {
			t.Errorf("the second run's trace: %s", b)
		}
		if n := count("ws-cache", "resources/get/f/app/db"); n != 2 {
			t.Errorf("the server was asked for f/app/db %d times, want 2: once in each run", n)
		}
		// Two runtimes that share a host's cache.
		shared := &countingCache{ResultCache: platform.NewMemoryResults()}
		var hosts []string
		for i := range 2 {
			other, err := Open(out, Options{Bun: bun, HarnessRuntime: runtimeDir, RemoteWindmill: reads, Results: shared})
			if err != nil {
				t.Fatal(err)
			}
			h, b := cached(t, other, "ws-shared")
			other.Close()
			hosts = append(hosts, h)
			if bytes.Contains(b, []byte("pw-ws-shared")) || !bytes.Contains(b, []byte("[secret]")) {
				t.Errorf("run %d's trace: %s", i, b)
			}
		}
		shared.mu.Lock()
		defer shared.mu.Unlock()
		if !slices.Equal(hosts, []string{"db.ws-shared.1", "db.ws-shared.1"}) || shared.puts != 1 || bytes.Contains(shared.values, []byte("pw-ws-shared")) {
			t.Errorf("the runtimes got the hosts %q; the cache stored %d results: %s", hosts, shared.puts, shared.values)
		}
	})

	t.Run("workspaces", func(t *testing.T) {
		hook := &Hooks{InvocationEnv: func(_ context.Context, _ RunHandle, _ Site, env map[string]string) error {
			env["WM_WORKSPACE"] = "hooked"
			return nil
		}}
		cases := []struct {
			name          string
			opts          RunOptions
			arg, call, pw string
		}{
			{"ws-c", RunOptions{Identity: Identity{Workspace: "ws-c"}}, "db.ws-c.", "db.ws-c.", "pw-ws-c"},
			{"ws-d", RunOptions{Identity: Identity{Workspace: "ws-d"}}, "db.ws-d.", "db.ws-d.", "pw-ws-d"},
			{"hooked", RunOptions{Hooks: hook}, "db.windmill-lite.", "db.hooked.", "pw-hooked"},
			{"default", RunOptions{}, "db.windmill-lite.", "db.windmill-lite.", "pw-windmill-lite"},
		}
		var wg sync.WaitGroup
		for _, c := range cases {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				res, err := rt.Run(ctx, "f/rd/one", json.RawMessage(`{}`), c.opts)
				var got readsRun
				if err != nil || res.Status != StatusSuccess || json.Unmarshal(res.Result, &got.Client) != nil {
					t.Errorf("%s: %v %+v", c.name, err, res)
					return
				}
				g := got.Client
				if !strings.HasPrefix(g.Arg.Host, c.arg) || !strings.HasPrefix(g.First.Host, c.call) || g.Again != g.First || g.Pw != c.pw || g.First.Password != c.pw {
					t.Errorf("%s: the argument read %+v, the calls %+v and %+v, the secret %q", c.name, g.Arg, g.First, g.Again, g.Pw)
				}
			}()
		}
		wg.Wait()
	})
}
