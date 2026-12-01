package wl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/bundle"
)

// The process-only tests run testdata/processonly, a synthetic sync root:
// lib/ is a codebase entry outside the folder windmill/, which holds the
// host-provided module lib/platform.ts, a wrapper of the stock
// windmill-client that the host contract lists, the bundle's host plugin
// lib/plugin.ts, and lib/report.ts, which the reporting steps inline. The
// steps under windmill/f/ say what each one shows. The tests copy
// WL_WINDMILL_CLIENT's node_modules to the root, from which every file of
// the fixture resolves the client, so each bundle inlines its own copy.

// processOnlyRoots are the flows of the fixture, each of one step: the
// reporting step in a CommonJS and in an ES module bundle, the step that
// the plugin's around wrapper runs from a process scope, the steps of a
// top-level await, a lazy import and a timer set at load, and a native
// step.
const processOnlyRoots = `roots:
  - flow: f/app/report
  - flow: f/app/outside
  - flow: f/esm/report
  - flow: f/esm/tla
  - flow: f/app/lazy
  - flow: f/app/timer
  - flow: f/native/read
  - flow: f/native/readts
  - flow: f/bun/read
host_modules: [../lib/platform.ts]
`

// buildProcessOnlyBundle builds testdata/processonly with the host
// contract processOnlyRoots: with the plugin ../lib/plugin.ts, or without
// it and with shared code (ADR 0013), whose fresh processes run the
// per-script bundles.
func buildProcessOnlyBundle(t *testing.T, bun, client string, plugin bool) (out, runtimeDir string) {
	t.Helper()
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata", "processonly"))); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(root, "node_modules"), os.DirFS(filepath.Join(client, "node_modules"))); err != nil {
		t.Fatal(err)
	}
	contract := processOnlyRoots
	if plugin {
		contract += "plugin: ../lib/plugin.ts\n"
	}
	runtimeDir = filepath.Join(repo, "harnesses", "bun", "runtime")
	out = filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder:         filepath.Join(root, "windmill"),
		Contract:       []byte(contract),
		SharedCode:     !plugin,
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

// platformStandIn is a loopback HTTP server that stands in for the real
// Windmill that a host-provided module's client reaches, and records every
// request: a dispatch of f/remote/job answers platformJob, a read of the
// resource f/app/remote answers platformResource, and anything else 404.
type platformStandIn struct {
	*httptest.Server
	mu   sync.Mutex
	seen []platformRequest
}

// platformRequest is a request as the stand-in received it.
type platformRequest struct {
	Method, Path, Authorization string
	Query                       url.Values
}

const (
	platformJob      = "0193c1e0-0000-7000-8000-0000000000d1"
	platformResource = `{"from":"the real platform"}`
)

func newPlatformStandIn(t *testing.T) *platformStandIn {
	s := &platformStandIn{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, platformRequest{Method: r.Method, Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), Query: r.URL.Query()})
		s.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs/run/p/f/remote/job"):
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, platformJob)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/resources/get_value_interpolated/f/app/remote"):
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, platformResource)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"not found"}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// take returns the requests seen since the last take, and forgets them.
func (s *platformStandIn) take() []platformRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := s.seen
	s.seen = nil
	return seen
}

// processOnlySetup is what a process-only test configures: the token's
// synthetic value, and the workspaces of the process and of the
// invocations.
type processOnlySetup struct {
	configured, processWorkspace, workspace, plain string
}

// checkRequests checks that the stand-in saw exactly the requests of the
// host-provided module's client: with resource, the plugin's read of
// f/app/remote under the process's workspace, then, with dispatch, the
// step's dispatch of f/remote/job under its invocation's workspace,
// without the invocation's own job ids; each with the configured token.
// The step's own client made none.
func (c processOnlySetup) checkRequests(t *testing.T, seen []platformRequest, resource, dispatch bool) {
	t.Helper()
	var want []string
	if resource {
		want = append(want, "GET /api/w/"+c.processWorkspace+"/resources/get_value_interpolated/f/app/remote")
	}
	if dispatch {
		want = append(want, "POST /api/w/"+c.workspace+"/jobs/run/p/f/remote/job")
	}
	got := make([]string, len(seen))
	for i, r := range seen {
		got[i] = r.Method + " " + r.Path
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the stand-in saw %q, want %q: a request of the step's own client reached it, or one of the host-provided module's did not", got, want)
	}
	for _, r := range seen {
		if r.Authorization != "Bearer "+c.configured {
			t.Errorf("%s %s: Authorization %s, want the configured token", r.Method, r.Path, shownBearer(r.Authorization, c.configured))
		}
		if r.Query.Has("parent_job") || r.Query.Has("root_job") {
			t.Errorf("%s %s: parent_job %q, root_job %q; want neither, which name no job there", r.Method, r.Path, r.Query.Get("parent_job"), r.Query.Get("root_job"))
		}
	}
}

// shownBearer is an Authorization header as a failure shows it: whether it
// holds the configured token, never another token.
func shownBearer(h, configured string) string {
	if h == "Bearer "+configured {
		return "with the configured token"
	}
	if h == "" {
		return "absent"
	}
	return "with another token"
}

// reportSeen is what lib/report.ts returns.
type reportSeen struct {
	Loaded struct {
		Base  string
		Token *string
	}
	InProcess                            map[string]map[string]any
	Started                              map[string]map[string]*string
	OwnVariable, OwnResource, Dispatched struct {
		Ok    json.RawMessage
		Error string
	}
}

// checkView checks one path's SHA-256s of the reported names: no
// BASE_INTERNAL_URL; the invocation's own WM_TOKEN, which token gives,
// never the configured one; the invocation's workspace; the ordinary
// entry's value.
func (c processOnlySetup) checkView(t *testing.T, path string, got map[string]*string, configured string) {
	t.Helper()
	want := map[string]*string{
		"BASE_INTERNAL_URL": nil,
		"WM_TOKEN":          &configured,
		"WM_WORKSPACE":      ptrTo(sha256Hex(c.workspace)),
		"WL_TEST_PLAIN":     ptrTo(sha256Hex(c.plain)),
	}
	for n, w := range want {
		g := got[n]
		if (g == nil) != (w == nil) || g != nil && *g != *w {
			what := "a value"
			switch {
			case g == nil:
				what = "none"
			case *g == sha256Hex(c.configured):
				what = "the configured token"
			case *g == sha256Hex(c.processWorkspace):
				what = "the process's workspace"
			}
			t.Errorf("%s: %s shows %s, want %s", path, n, what, map[bool]string{true: "none", false: "the invocation's own value"}[w == nil])
		}
	}
}

// checkNodeWorker checks what a worker_threads Worker got, which the
// runtime does not wrap. Started without an environment, it copies the
// variables that the process's environment object holds, as without
// process-only entries: none of the process-only names, which the welcome
// claimed, so neither the process's values nor the invocation's own, and
// the ordinary entry. Given process.env, it gets what the invocation's view
// enumerates, which never holds the process's value of a process-only name.
func (c processOnlySetup) checkNodeWorker(t *testing.T, path string, got map[string]*string, given bool) {
	t.Helper()
	for _, n := range []string{"BASE_INTERNAL_URL", "WM_TOKEN", "WM_WORKSPACE"} {
		g := got[n]
		switch {
		case g == nil:
		case *g == sha256Hex(c.configured), *g == sha256Hex(c.processWorkspace):
			t.Errorf("%s: %s shows the process's value", path, n)
		case !given || n == "BASE_INTERNAL_URL":
			t.Errorf("%s: %s shows a value, want none", path, n)
		}
	}
	if g := got["WL_TEST_PLAIN"]; !given && (g == nil || *g != sha256Hex(c.plain)) {
		t.Errorf("%s: WL_TEST_PLAIN shows %s, want the ordinary entry's value", path, shown(g))
	}
}

func ptrTo(s string) *string { return &s }

// checkReport checks a reporting step's report: every path of its process
// hides BASE_INTERNAL_URL and shows the invocation's own WM_TOKEN and
// WM_WORKSPACE and the ordinary entry, and so does every child process and
// web Worker it started without an environment of its own; a worker_threads
// Worker shows no process's value (checkNodeWorker); its own client took
// the platform facade and the invocation's token at load and reads the
// runtime's variable there; the host-provided module's client dispatched
// to the stand-in. With resource, the step read f/app/remote through the
// facade, which the plugin's resource hook answered from the stand-in.
func (c processOnlySetup) checkReport(t *testing.T, facade string, rep reportSeen, esm, resource bool) {
	t.Helper()
	configured := ""
	if g := rep.InProcess["get"]["WM_TOKEN"]; g != nil {
		configured, _ = g.(string)
	}
	if configured == "" || configured == sha256Hex(c.configured) {
		t.Fatalf("the step's process.env.WM_TOKEN is none or the configured token, not its invocation's")
	}
	paths := []string{"get", "descriptor", "spread", "json", "bunEnv", "globalBunEnv", "nodeProcessEnv"}
	if esm {
		paths = append(paths, "importMetaEnv")
	}
	for _, p := range paths {
		m, ok := rep.InProcess[p]
		if !ok {
			t.Errorf("the report has no %s", p)
			continue
		}
		got := map[string]*string{}
		for n, v := range m {
			if s, ok := v.(string); ok {
				got[n] = &s
			}
		}
		c.checkView(t, p, got, configured)
	}
	for _, p := range []string{"in", "inBunEnv", "keys", "ownNames"} {
		if len(rep.InProcess[p]) != 4 {
			t.Errorf("the report's %s has %d names, want 4", p, len(rep.InProcess[p]))
		}
		for n, v := range rep.InProcess[p] {
			if want := n != "BASE_INTERNAL_URL"; v != want {
				t.Errorf("%s: %s is %v, want %v", p, n, v, want)
			}
		}
	}
	for _, p := range []string{"execFileSync", "execSync", "spawnSync", "execFile", "exec", "spawn", "fork", "bunSpawn", "bunSpawnSync", "bunShell", "webWorker", "webWorkerPrototype", "earlyWebWorker"} {
		m, ok := rep.Started[p]
		if !ok {
			t.Errorf("the report has nothing that %s started", p)
			continue
		}
		c.checkView(t, "started by "+p, m, configured)
	}
	for _, p := range []string{"nodeWorker", "nodeWorkerPrototype", "earlyNodeWorker", "nodeWorkerProcessEnv"} {
		m, ok := rep.Started[p]
		if !ok {
			t.Errorf("the report has nothing that %s started", p)
			continue
		}
		c.checkNodeWorker(t, "started by "+p, m, p == "nodeWorkerProcessEnv")
	}
	if rep.Loaded.Base != facade+"/api" || rep.Loaded.Token == nil || *rep.Loaded.Token != configured {
		t.Errorf("the step's own client took %s at load, with its invocation's token %t; want the facade, %s/api, and its invocation's token", rep.Loaded.Base, rep.Loaded.Token != nil && *rep.Loaded.Token == configured, facade)
	}
	if string(rep.OwnVariable.Ok) != `"from-the-runtime"` {
		t.Errorf("the step's own client read the variable %s (%s), want the runtime's value through the facade", rep.OwnVariable.Ok, rep.OwnVariable.Error)
	}
	if resource {
		if ok, err := jsonEqual(rep.OwnResource.Ok, json.RawMessage(platformResource)); err != nil || !ok {
			t.Errorf("the step read the resource %s (%s), want the stand-in's value through the plugin's hook", rep.OwnResource.Ok, rep.OwnResource.Error)
		}
	} else if rep.OwnResource.Error == "" {
		t.Errorf("the step read the resource %s, want an error: no plugin answers it", rep.OwnResource.Ok)
	}
	if string(rep.Dispatched.Ok) != fmt.Sprintf("%q", platformJob) {
		t.Errorf("the host-provided module dispatched %s (%s), want the stand-in's job", rep.Dispatched.Ok, rep.Dispatched.Error)
	}
}

// clientSeen is what the steps of a top-level await, a lazy import and a
// timer report of their own client.
type clientSeen struct {
	Client struct {
		Base  string
		Token *string
	}
	Variable struct {
		Ok    json.RawMessage
		Error string
	}
}

// checkClient checks that a step's own client took the facade, and a token
// that is not the configured one, and, when it read the variable, read the
// runtime's value there.
func (c processOnlySetup) checkClient(t *testing.T, facade string, s clientSeen, read bool) {
	t.Helper()
	if s.Client.Base != facade+"/api" || s.Client.Token == nil || *s.Client.Token == sha256Hex(c.configured) {
		t.Errorf("the step's own client took %s, with the configured token %t; want the facade, %s/api, and its invocation's token", s.Client.Base, s.Client.Token != nil && *s.Client.Token == sha256Hex(c.configured), facade)
	}
	if read && string(s.Variable.Ok) != `"from-the-runtime"` {
		t.Errorf("the step's own client read the variable %s (%s), want the runtime's value through the facade", s.Variable.Ok, s.Variable.Error)
	}
}

// TestHarnessEnvProcessOnly checks process-only entries of
// Options.HarnessEnv on the pinned Bun 1.4.3 with the stock
// windmill-client@1.862.0. The runtime's harness processes start with
// BASE_INTERNAL_URL, the origin of a loopback server that stands in for the
// real Windmill, the synthetic WM_TOKEN that ValueEnv names, as a secret,
// and WM_WORKSPACE, all process-only, beside two ordinary entries; the
// runtime's identity gives its invocations another workspace, and
// ForeignWindmillOrigins names the stand-in.
//
//   - The host-provided module's client, which the process registers at its
//     start, reaches the stand-in with the configured token: a step's
//     dispatch through it, under the invocation's workspace and without the
//     invocation's job ids, and the plugin's resource hook, outside every
//     invocation, under the process's workspace.
//   - The plugin reads all three at load.
//   - Every path by which a step reads the environment hides
//     BASE_INTERNAL_URL and shows its invocation's own WM_TOKEN and
//     WM_WORKSPACE, never the process's, and the ordinary entry: process.env
//     by read, descriptor, spread and JSON, the presence tests and
//     enumeration, Bun.env and import.meta.env as the build rewrites them,
//     the bun module's env and the global Bun's env, which it does not,
//     node:process; and the environment of a child process from each
//     node:child_process function, Bun.spawn, Bun.spawnSync and Bun.$, and
//     of a web Worker, started without one.
//   - A worker_threads Worker, which the runtime does not wrap, gets none of
//     the three when started without an environment, and the ordinary
//     entry, as without process-only entries; given process.env, none of
//     the process's values.
//   - The step's own client takes the platform facade at load and reads the
//     runtime's variable there; the stand-in sees none of its requests.
//   - A native step reads the facade's origin as BASE_INTERNAL_URL, and
//     none of the entries. Its realm's web classes inherit as in V8, as
//     without process-only entries.
//   - The token is in no line of the diagnostics, and in no result, trace
//     or warning: the line that the plugin prints with it holds the mask.
//
// It runs in a warm runtime, which loads the plugin, and a fresh one, which
// takes none; its processes still register the host-provided module. The
// warm runtime also runs the paths by which a step's code could run
// outside its invocation, each of which keeps the names hidden and the
// step's own client on the facade: (a) an around wrapper that calls next()
// from a process scope it captured at load; (b) a module whose top-level
// await is pending when it starts, and which points its client after it;
// (c) a step of a bundle built with shared code, whose client is a module
// of its closure, in a warm runtime of its own; (d) a client that the step
// imports lazily; (e) a timer that the step's module sets at load, which
// fires after the invocation settled.
func TestHarnessEnvProcessOnly(t *testing.T) {
	bun := bunOrSkip(t)
	client := windmillClientOrSkip(t)
	standIn := newPlatformStandIn(t)
	// The reference and its synthetic value, declared apart: on one line,
	// the secret scan's generic rule reads the pair as a key.
	const ref = "WL_TEST_PLATFORM_TOKEN_REF"
	const configured = "synthetic-platform-value-5d0b"
	t.Setenv(ref, configured)
	c := processOnlySetup{configured: configured, processWorkspace: "platform-workspace", workspace: "app-workspace", plain: "a plain setting"}
	timers := t.TempDir()
	options := func(mode string, diag io.Writer) Options {
		return Options{
			ModuleState: mode, Diagnostics: diag,
			Identity:               Identity{Workspace: c.workspace},
			ForeignWindmillOrigins: []string{standIn.URL},
			Variables:              map[string]Variable{"f/app/setting": {Value: "from-the-runtime"}},
			HarnessEnv: map[string]EnvValue{
				"BASE_INTERNAL_URL": {Value: standIn.URL, ProcessOnly: true},
				"WM_TOKEN":          {ValueEnv: ref, Secret: true, ProcessOnly: true},
				"WM_WORKSPACE":      {Value: c.processWorkspace, ProcessOnly: true},
				"WL_TEST_PLAIN":     {Value: c.plain},
				"WL_TEST_DIR":       {Value: timers},
			},
		}
	}
	run := func(t *testing.T, rt *Runtime, flow string, into any) *Result {
		t.Helper()
		standIn.take()
		res, err := rt.Run(context.Background(), flow, json.RawMessage(`{}`), RunOptions{})
		if err != nil || res.Status != StatusSuccess {
			t.Fatalf("%s: %+v %v", flow, res, err)
		}
		if err := json.Unmarshal(res.Result, into); err != nil {
			t.Fatalf("%s: %s: %v", flow, res.Result, err)
		}
		trace, err := json.Marshal(traceJSON(res.Trace))
		if err != nil {
			t.Fatal(err)
		}
		warnings, _ := json.Marshal(res.Warnings)
		for what, text := range map[string]string{"result": string(res.Result), "trace": string(trace), "warnings": string(warnings)} {
			if strings.Contains(text, configured) {
				t.Errorf("%s: the %s holds the token", flow, what)
			}
		}
		return res
	}
	// native runs the native steps, the //native one and the nativets one.
	native := func(t *testing.T, rt *Runtime) {
		for _, flow := range []string{"f/native/read", "f/native/readts"} {
			var got map[string]*string
			run(t, rt, flow, &got)
			if standIn.take() != nil {
				t.Errorf("%s: a native step's run reached the stand-in", flow)
			}
			facade := rt.PlatformOrigin()
			for n, want := range map[string]*string{"BASE_INTERNAL_URL": &facade, "BASE_URL": &facade, "WM_WORKSPACE": &c.workspace, "WL_TEST_PLAIN": nil} {
				if g := got[n]; (g == nil) != (want == nil) || g != nil && *g != *want {
					t.Errorf("%s: the native step's %s: %s, want %s", flow, n, shown(g), shown(want))
				}
			}
			if g := got["WM_TOKEN"]; g == nil || *g == sha256Hex(configured) {
				t.Errorf("%s: the native step's WM_TOKEN is none or the configured token, not its invocation's", flow)
			}
			if g := got["notInheriting"]; g == nil || *g != "" {
				t.Errorf("%s: the native step's realm has web classes that do not inherit as in V8, as a realm without process-only variables does: %s", flow, shown(g))
			}
		}
	}

	out, runtimeDir := buildProcessOnlyBundle(t, bun, client, true)
	shared, _ := buildProcessOnlyBundle(t, bun, client, false)
	var m bundle.Manifest
	if b, err := os.ReadFile(filepath.Join(shared, "manifest.json")); err != nil || json.Unmarshal(b, &m) != nil || !m.SharedCode || len(m.Closures) == 0 {
		t.Fatalf("the shared-code bundle's manifest: shared code %t, closures %q (%v)", m.SharedCode, m.Closures, err)
	}

	t.Run("warm", func(t *testing.T) {
		diag := &syncBuf{}
		opts := options(ModuleStateWarm, diag)
		opts.Bun, opts.HarnessRuntime = bun, runtimeDir
		rt, err := Open(out, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			rt.Close()
			if strings.Contains(diag.String(), configured) || !strings.Contains(diag.String(), "the plugin loaded with [secret]") {
				t.Error("the diagnostics hold the token, or not the masked line that the plugin printed with it")
			}
		}()
		facade := rt.PlatformOrigin()
		for _, flow := range []string{"f/app/report", "f/esm/report"} {
			t.Run(flow, func(t *testing.T) {
				var rep reportSeen
				res := run(t, rt, flow, &rep)
				c.checkRequests(t, standIn.take(), true, true)
				c.checkReport(t, facade, rep, flow == "f/esm/report", true)
				var atLoad string
				for _, w := range res.Warnings {
					if w.Code == "plugin_at_load" {
						atLoad = w.Message
					}
				}
				want, _ := json.Marshal(map[string]string{"base": standIn.URL, "workspace": c.processWorkspace, "token": sha256Hex(configured)})
				if ok, err := jsonEqual(json.RawMessage(atLoad), want); err != nil || !ok {
					t.Errorf("the plugin read at load %s, want the three entries: %s", atLoad, want)
				}
			})
		}
		t.Run("f/bun/read", func(t *testing.T) {
			var got map[string]map[string]*string
			run(t, rt, "f/bun/read", &got)
			c.checkRequests(t, standIn.take(), false, false)
			tok := got["get"]["WM_TOKEN"]
			if tok == nil || *tok == sha256Hex(configured) {
				t.Fatalf("the step's process.env.WM_TOKEN is none or the configured token, not its invocation's")
			}
			for _, p := range []string{"bunModuleEnv", "bunEnv", "importMetaEnv", "get"} {
				c.checkView(t, p, got[p], *tok)
			}
		})
		t.Run("native", func(t *testing.T) { native(t, rt) })
		t.Run("outside an invocation", func(t *testing.T) {
			t.Run("a: next() from a process scope", func(t *testing.T) {
				var rep reportSeen
				run(t, rt, "f/app/outside", &rep)
				c.checkRequests(t, standIn.take(), true, true)
				c.checkReport(t, facade, rep, false, true)
			})
			t.Run("b: a top-level await", func(t *testing.T) {
				var got struct {
					AfterAwait struct {
						Internal, Workspace, Token *string
					}
					clientSeen
				}
				run(t, rt, "f/esm/tla", &got)
				c.checkRequests(t, standIn.take(), false, false)
				a := got.AfterAwait
				if a.Internal != nil || a.Workspace == nil || *a.Workspace != c.workspace || a.Token == nil || *a.Token == sha256Hex(configured) {
					t.Errorf("after its top-level await the module read BASE_INTERNAL_URL %s, WM_WORKSPACE %s, the configured token %t; want none, the invocation's, false",
						shown(a.Internal), shown(a.Workspace), a.Token != nil && *a.Token == sha256Hex(configured))
				}
				c.checkClient(t, facade, got.clientSeen, true)
			})
			t.Run("d: a lazy import", func(t *testing.T) {
				var got clientSeen
				run(t, rt, "f/app/lazy", &got)
				c.checkRequests(t, standIn.take(), false, false)
				c.checkClient(t, facade, got, true)
			})
			t.Run("e: a timer set at load", func(t *testing.T) {
				var step struct {
					PID        int
					Job, Token *string
				}
				run(t, rt, "f/app/timer", &step)
				// The run has returned, so its invocation has settled: only
				// now may the step's interval read the environment.
				file := filepath.Join(timers, fmt.Sprintf("timer-%d.json", step.PID))
				if _, err := os.Stat(file); err == nil {
					t.Fatal("the timer wrote before its gate opened")
				}
				if err := os.WriteFile(filepath.Join(timers, fmt.Sprintf("gate-%d", step.PID)), nil, 0o644); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(30 * time.Second)
				var b []byte
				for {
					var err error
					if b, err = os.ReadFile(file); err == nil && json.Valid(b) || time.Now().After(deadline) {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				var got struct {
					Internal, Workspace, Job, Token *string
					clientSeen
				}
				if err := json.Unmarshal(b, &got); err != nil {
					t.Fatalf("the timer wrote %q: %v", b, err)
				}
				if standIn.take() != nil {
					t.Error("the timer's client reached the stand-in")
				}
				if step.Job == nil || step.Token == nil || *step.Token == sha256Hex(configured) {
					t.Fatalf("the step's own WM_JOB_ID %s, WM_TOKEN the configured one %t", shown(step.Job), step.Token != nil && *step.Token == sha256Hex(configured))
				}
				// The loading invocation's own values, after it settled.
				if got.Internal != nil || got.Workspace == nil || *got.Workspace != c.workspace || got.Job == nil || *got.Job != *step.Job || got.Token == nil || *got.Token != *step.Token {
					t.Errorf("the timer read BASE_INTERNAL_URL %s, WM_WORKSPACE %s, WM_JOB_ID %s, the loading invocation's token %t; want none and the loading invocation's values",
						shown(got.Internal), shown(got.Workspace), shown(got.Job), got.Token != nil && *got.Token == *step.Token)
				}
				c.checkClient(t, facade, got.clientSeen, false)
				if got.Client.Token == nil || *got.Client.Token != *step.Token {
					t.Error("the timer's client did not take the loading invocation's token")
				}
			})
		})
	})

	// The bundle built with shared code: a warm runtime runs the step from
	// its shared-layout module, whose dependencies, its client among them,
	// are modules of its group's closure (c); a fresh one runs the
	// per-script bundles. Neither loads a plugin.
	for _, mode := range []string{ModuleStateWarm, ModuleStateFresh} {
		name := "fresh"
		if mode == ModuleStateWarm {
			name = "warm with shared code (c)"
		}
		t.Run(name, func(t *testing.T) {
			diag := &syncBuf{}
			opts := options(mode, diag)
			opts.Bun, opts.HarnessRuntime = bun, runtimeDir
			rt, err := Open(shared, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				rt.Close()
				if strings.Contains(diag.String(), configured) {
					t.Error("the diagnostics hold the token")
				}
			}()
			var rep reportSeen
			run(t, rt, "f/app/report", &rep)
			c.checkRequests(t, standIn.take(), false, true)
			c.checkReport(t, rt.PlatformOrigin(), rep, false, false)
			if mode == ModuleStateFresh {
				native(t, rt)
			}
		})
	}
}

// TestHarnessEnvProcessOnlyRefusals checks the names rule of a process-only
// entry through Open: BASE_URL is refused with a text of its own, and every
// name of the base environment, a malformed name and a value with a NUL
// byte with the texts of an ordinary entry; each refusal names the entry
// and never the value. Without ProcessOnly, a WM_ name and
// BASE_INTERNAL_URL are still refused with today's texts. Host mode
// refuses a process-only entry as it refuses every entry, with its text.
func TestHarnessEnvProcessOnlyRefusals(t *testing.T) {
	dir := writeTestBundle(t, "test-engine", nil, nil)
	const value = "synthetic-process-only-value-a7f3"
	refusal := func(name string, v EnvValue) string {
		t.Helper()
		_, err := Open(dir, Options{EngineVersion: "test-engine", HarnessEnv: map[string]EnvValue{name: v}})
		if err == nil {
			t.Fatalf("an entry named %q (%+v) was accepted", name, v)
		}
		if strings.Contains(err.Error(), value) {
			t.Errorf("the refusal of %q holds the value: %v", name, err)
		}
		return err.Error()
	}
	if got, want := refusal("BASE_URL", EnvValue{Value: value, ProcessOnly: true}), `wl: Options.HarnessEnv["BASE_URL"]: the engine gives steps, and the processes of a fresh runtime, the platform facade's origin as BASE_URL`; got != want {
		t.Errorf("a process-only BASE_URL: %q, want %q", got, want)
	}
	for _, c := range []struct{ name, value string }{
		{"PATH", value}, {"HOME", value}, {"TZ", value}, {"FORCE_COLOR", value}, {"DO_NOT_TRACK", value},
		{"BUN_INSTALL_CACHE_DIR", value}, {"BUN_RUNTIME_TRANSPILER_CACHE_PATH", value}, {"NODE_PATH", value},
		{"", value}, {"A=B", value}, {"A\x00B", value}, {"WM_TOKEN", "x\x00" + value}, {"BASE_INTERNAL_URL", "x\x00" + value},
	} {
		got := refusal(c.name, EnvValue{Value: c.value, ProcessOnly: true})
		if want := refusal(c.name, EnvValue{Value: c.value}); c.name != "WM_TOKEN" && c.name != "BASE_INTERNAL_URL" && got != want {
			t.Errorf("a process-only %q: %q, want an ordinary entry's %q", c.name, got, want)
		}
		if !strings.HasPrefix(got, fmt.Sprintf("wl: Options.HarnessEnv[%q]: ", c.name)) {
			t.Errorf("a process-only %q: %q, want a refusal naming the entry", c.name, got)
		}
		if c.name == "WM_TOKEN" || c.name == "BASE_INTERNAL_URL" {
			if !strings.HasSuffix(got, ": the value holds a NUL byte") {
				t.Errorf("a process-only %q with a NUL byte in its value: %q, want the ordinary text", c.name, got)
			}
		}
	}
	for name, want := range map[string]string{
		"WM_TOKEN":          "WM_ variables are the job's reserved variables, which the engine sets for each invocation",
		"WM_WORKSPACE":      "WM_ variables are the job's reserved variables, which the engine sets for each invocation",
		"BASE_INTERNAL_URL": "the engine gives steps the platform facade's origin as BASE_URL, and the stock client would prefer BASE_INTERNAL_URL to it",
	} {
		if got := refusal(name, EnvValue{Value: value}); got != fmt.Sprintf("wl: Options.HarnessEnv[%q]: %s", name, want) {
			t.Errorf("an ordinary %q: %q, want today's refusal", name, got)
		}
	}
	work := t.TempDir()
	_, err, _, w := openHost(t, dir, Options{Host: &Host{Workdir: work}, HarnessEnv: map[string]EnvValue{"WM_TOKEN": {Value: value, Secret: true, ProcessOnly: true}}}, work)
	const hostText = "wl: host mode spawns no harness process, since the host is its one harness process: Options.HarnessEnv must be empty"
	if err == nil || err.Error() != hostText || w.Reject == nil || strings.Contains(w.Reject.Message, value) {
		t.Errorf("host mode with a process-only entry: %v, welcome %+v; want %q, with no value", err, w, hostText)
	}
}

// runtimeWithoutProcessOnly copies the harness runtime at runtimeDir to a
// new directory whose main.ts drops --process-only from its arguments
// before it runs the runtime's own: a runtime that hides process-only
// variables but never offers the process_only capability, as a runtime that
// predates them does not.
func runtimeWithoutProcessOnly(t *testing.T, runtimeDir string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "runtime")
	if err := os.CopyFS(dir, os.DirFS(runtimeDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "main.ts"), filepath.Join(dir, "offering-main.ts")); err != nil {
		t.Fatal(err)
	}
	wrapper := `const at = process.argv.indexOf("--process-only");
if (at >= 0) process.argv.splice(at, 1);
await import("./offering-main.ts");
`
	if err := os.WriteFile(filepath.Join(dir, "main.ts"), []byte(wrapper), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestHarnessEnvProcessOnlyNeedsTheCapability checks that the engine refuses
// a harness process that has process-only entries and whose hello does not
// offer the process_only capability, as a runtime that predates them would
// not, which would show them to every step. With a runtime that never offers
// it, built into the bundle as the bundle's own runtime, each run of a warm
// and of a fresh runtime with a process-only entry fails with
// harness_mismatch, which says why: at the first spawn and at the next. The
// same runtime with ordinary entries only serves runs as before, and the
// runtime itself, which offers the capability, serves runs with the
// process-only entry and hides it.
func TestHarnessEnvProcessOnlyNeedsTheCapability(t *testing.T) {
	bun := bunOrSkip(t)
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	stale := runtimeWithoutProcessOnly(t, filepath.Join(repo, "harnesses", "bun", "runtime"))
	folder := t.TempDir()
	for p, s := range harnessEnvFiles {
		f := filepath.Join(folder, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder: folder, EngineVersion: Version(), Bun: bun,
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: stale, Out: out, Work: filepath.Join(t.TempDir(), "work"),
	}); err != nil {
		t.Fatal(err)
	}
	const refusal = "harness_mismatch: a harness spawned with process-only environment variables must offer the process_only capability"
	names := map[string]any{"names": []string{"WL_TEST_HIDDEN", "WL_TEST_PLAIN"}, "hashed": []string{}}
	for _, mode := range []string{ModuleStateWarm, ModuleStateFresh} {
		t.Run(mode, func(t *testing.T) {
			rt, err := Open(out, Options{Bun: bun, HarnessRuntime: stale, ModuleState: mode, HarnessEnv: map[string]EnvValue{
				"WL_TEST_HIDDEN": {Value: "a process-only setting", ProcessOnly: true},
				"WL_TEST_PLAIN":  {Value: "a plain setting"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			for i := range 2 {
				data, _ := json.Marshal(names)
				res, err := rt.Run(context.Background(), "f/t/env", data, RunOptions{Kind: KindScript})
				text := fmt.Sprint(err)
				if res != nil {
					text += " " + string(res.Result)
				}
				if res != nil && res.Status == StatusSuccess || !strings.Contains(text, refusal) {
					t.Fatalf("run %d with a process-only entry on a runtime without the capability: %+v, %v; want it refused with %q", i+1, res, err, refusal)
				}
				if res != nil && res.Started {
					t.Errorf("run %d: the script was sent to a harness process", i+1)
				}
				t.Logf("run %d: %s", i+1, text)
			}

			plain, err := Open(out, Options{Bun: bun, HarnessRuntime: stale, ModuleState: mode, HarnessEnv: map[string]EnvValue{"WL_TEST_PLAIN": {Value: "a plain setting"}}})
			if err != nil {
				t.Fatal(err)
			}
			defer plain.Close()
			if got := readEnv(t, plain, []string{"WL_TEST_PLAIN"}, []string{}); got["WL_TEST_PLAIN"] == nil || *got["WL_TEST_PLAIN"] != "a plain setting" {
				t.Errorf("the same runtime with ordinary entries only: the step read %s, want the entry", shown(got["WL_TEST_PLAIN"]))
			}
		})
	}
	bun2, current, runtimeDir := harnessEnvBundle(t)
	rt, err := Open(current, Options{Bun: bun2, HarnessRuntime: runtimeDir, HarnessEnv: map[string]EnvValue{
		"WL_TEST_HIDDEN": {Value: "a process-only setting", ProcessOnly: true},
		"WL_TEST_PLAIN":  {Value: "a plain setting"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	got := readEnv(t, rt, []string{"WL_TEST_HIDDEN", "WL_TEST_PLAIN"}, []string{})
	if got["WL_TEST_HIDDEN"] != nil || got["WL_TEST_PLAIN"] == nil || *got["WL_TEST_PLAIN"] != "a plain setting" {
		t.Errorf("the runtime that offers the capability: the step read %s and %s, want none and the plain entry", shown(got["WL_TEST_HIDDEN"]), shown(got["WL_TEST_PLAIN"]))
	}
}
