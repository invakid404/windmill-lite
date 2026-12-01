//go:build unix

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/wl/plugin"
)

// processOnlyDir is wl's synthetic fixture of process-only harness_env
// entries: a sync root whose codebase entry lib/, outside the folder
// windmill/, holds a host-provided module that wraps the stock
// windmill-client, the bundle's host plugin, and the module that the
// reporting steps inline. wl's processonly_test.go describes it.
const processOnlyDir = "../../wl/testdata/processonly"

// buildProcessOnlyPluginBundle builds the fixture for this binary's engine
// version, with its plugin and the host-provided module lib/platform.ts,
// after copying the stock client's node_modules to the root, from which
// the build inlines it into each bundle.
func buildProcessOnlyPluginBundle(t *testing.T, bun, client string) string {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(processOnlyDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(root, "node_modules"), os.DirFS(filepath.Join(client, "node_modules"))); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder:         filepath.Join(root, "windmill"),
		Contract:       []byte("roots:\n  - flow: f/app/report\n  - flow: f/esm/report\n  - flow: f/bun/read\nhost_modules: [../lib/platform.ts]\nplugin: ../lib/plugin.ts\n"),
		EngineVersion:  resolveVersion(),
		Bun:            bun,
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: filepath.Join(repo, "harnesses", "bun", "runtime"),
		Out:            out,
		Work:           filepath.Join(t.TempDir(), "work"),
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// platformRequest is a request that the loopback stand-in for the real
// Windmill received.
type platformRequest struct {
	Method, Path, Authorization string
	Query                       url.Values
}

// newPlatformStandIn starts a loopback HTTP server that stands in for the
// real Windmill, and returns it with a function that returns the requests
// it saw since its last call: a dispatch of f/remote/job answers job, a
// read of the resource f/app/remote answers resource, and anything else
// 404.
func newPlatformStandIn(t *testing.T, job, resource string) (*httptest.Server, func() []platformRequest) {
	var mu sync.Mutex
	var seen []platformRequest
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen = append(seen, platformRequest{Method: r.Method, Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), Query: r.URL.Query()})
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs/run/p/f/remote/job"):
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, job)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/resources/get_value_interpolated/f/app/remote"):
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, resource)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"not found"}`)
		}
	}))
	t.Cleanup(s.Close)
	return s, func() []platformRequest {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

func sha256Text(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestPluginProcessOnlyEnv checks process-only harness_env entries through
// `windmill-lite plugin`, which the test launches with wl/plugin and calls
// through plugin.Client, on the pinned Bun 1.4.3 with the stock
// windmill-client@1.862.0. The configuration sets BASE_INTERNAL_URL, the
// origin of a loopback server that stands in for the real Windmill,
// WM_TOKEN from a synthetic secret that value_env names, and WM_WORKSPACE,
// all with "process_only": true, beside an ordinary entry; its identity
// gives the runs another workspace, and foreign_windmill_origins names the
// stand-in. The bundle's host-provided module wraps the stock client,
// which its copy points at the process's values when the harness process
// starts.
//
//  1. A step's dispatch through the host-provided module reaches the
//     stand-in with the configured token, under the invocation's
//     workspace, without parent_job or root_job.
//  2. The plugin's resource hook, called for a resource that the runtime
//     does not hold, reads it through the host-provided module from the
//     stand-in, under the process's workspace, with the token; the step
//     gets the value through the platform facade.
//  3. The step's own client reaches the facade, where it reads the
//     configuration's variable, and the stand-in saw no request of it.
//  4. The step sees none of the three names through any path that reads
//     the environment (wl's TestHarnessEnvProcessOnly lists them), except
//     WM_WORKSPACE and WM_TOKEN, which read as its invocation's own values,
//     never the process's; the ordinary entry reads as written.
//  5. The token is in no line of the engine's standard error, its build
//     information, or a run's result, trace or warnings: the line that the
//     plugin prints with it at load holds the mask.
func TestPluginProcessOnlyEnv(t *testing.T) {
	bun := absBun(t)
	client := os.Getenv("WL_WINDMILL_CLIENT")
	if client == "" {
		if os.Getenv("WL_REQUIRE_BUN") != "" {
			t.Fatal("WL_REQUIRE_BUN is set but WL_WINDMILL_CLIENT is not; it names a directory whose node_modules holds windmill-client@1.862.0")
		}
		t.Skip("WL_WINDMILL_CLIENT is not set")
	}
	const job = "0193c1e0-0000-7000-8000-0000000000e2"
	const resource = `{"from":"the real platform"}`
	standIn, take := newPlatformStandIn(t, job, resource)
	out := buildProcessOnlyPluginBundle(t, bun, client)
	// The reference and its synthetic value, declared apart: on one line,
	// the secret scan's generic rule reads the pair as a key.
	const ref = "WL_TEST_PLATFORM_TOKEN_REF"
	const configured = "synthetic-platform-value-e27c"
	const processWorkspace, workspace, plain = "platform-workspace", "app-workspace", "a plain setting"
	cfg := pluginConfigOf(t, bun, out)
	cfg["harness_env"] = map[string]any{
		"BASE_INTERNAL_URL": map[string]any{"value": standIn.URL, "process_only": true},
		"WM_TOKEN":          map[string]any{"value_env": ref, "is_secret": true, "process_only": true},
		"WM_WORKSPACE":      map[string]any{"value": processWorkspace, "process_only": true},
		"WL_TEST_PLAIN":     map[string]any{"value": plain, "process_only": false},
	}
	cfg["identity"] = map[string]any{"workspace": workspace}
	cfg["foreign_windmill_origins"] = []string{standIn.URL}
	cfg["variables"] = map[string]any{"f/app/setting": map[string]any{"value": "from-the-configuration"}}
	e := launchPlugin(t, cfg, ref+"="+configured)

	run := func(t *testing.T, path string, into any) *plugin.RunResult {
		t.Helper()
		take()
		res := e.mustRun(t, &plugin.RunRequest{Path: path})
		if res.GetStatus() != "success" {
			t.Fatalf("%s: %s %s", path, res.GetStatus(), res.GetResult())
		}
		if err := json.Unmarshal(res.GetResult(), into); err != nil {
			t.Fatalf("%s: %s: %v", path, res.GetResult(), err)
		}
		for what, text := range map[string][]byte{"result": res.GetResult(), "trace": res.GetTrace(), "warnings": res.GetWarnings(), "latched error": []byte(res.GetLatched())} {
			if strings.Contains(string(text), configured) {
				t.Errorf("%s: the %s holds the token", path, what)
			}
		}
		return res
	}
	// view checks one path's SHA-256s of the reported names (4).
	view := func(t *testing.T, path string, got map[string]any, own string) {
		t.Helper()
		want := map[string]any{"BASE_INTERNAL_URL": nil, "WM_TOKEN": own, "WM_WORKSPACE": sha256Text(workspace), "WL_TEST_PLAIN": sha256Text(plain)}
		for n, w := range want {
			if g := got[n]; g != w {
				what := fmt.Sprint(g != nil)
				switch g {
				case sha256Text(configured):
					what = "the configured token"
				case sha256Text(processWorkspace):
					what = "the process's workspace"
				case sha256Text(standIn.URL):
					what = "the stand-in's origin"
				}
				t.Errorf("%s: %s shows a value: %s; want %s", path, n, what, map[bool]string{true: "none", false: "the invocation's own value"}[w == nil])
			}
		}
	}
	for _, flow := range []string{"f/app/report", "f/esm/report"} {
		t.Run(flow, func(t *testing.T) {
			var rep struct {
				Loaded struct {
					Base  string
					Token *string
				}
				InProcess                            map[string]map[string]any
				Started                              map[string]map[string]any
				OwnVariable, OwnResource, Dispatched struct {
					Ok    json.RawMessage
					Error string
				}
			}
			res := run(t, flow, &rep)
			// (1), (2) and (3): the host-provided module's two requests, and
			// none of the step's own client.
			seen := take()
			var got []string
			for _, r := range seen {
				got = append(got, r.Method+" "+r.Path)
				if r.Authorization != "Bearer "+configured {
					t.Errorf("%s %s: not with the configured token", r.Method, r.Path)
				}
				if r.Query.Has("parent_job") || r.Query.Has("root_job") {
					t.Errorf("%s %s: parent_job %q, root_job %q; want neither", r.Method, r.Path, r.Query.Get("parent_job"), r.Query.Get("root_job"))
				}
			}
			want := []string{"GET /api/w/" + processWorkspace + "/resources/get_value_interpolated/f/app/remote", "POST /api/w/" + workspace + "/jobs/run/p/f/remote/job"}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("the stand-in saw %q, want %q", got, want)
			}
			if string(rep.Dispatched.Ok) != fmt.Sprintf("%q", job) {
				t.Errorf("the dispatch through the host-provided module: %s (%s), want the stand-in's job", rep.Dispatched.Ok, rep.Dispatched.Error)
			}
			var gotResource, wantResource any
			json.Unmarshal(rep.OwnResource.Ok, &gotResource)
			json.Unmarshal([]byte(resource), &wantResource)
			if fmt.Sprint(gotResource) != fmt.Sprint(wantResource) || gotResource == nil {
				t.Errorf("the step read the resource %s (%s), want the stand-in's value through the plugin's hook", rep.OwnResource.Ok, rep.OwnResource.Error)
			}
			if string(rep.OwnVariable.Ok) != `"from-the-configuration"` {
				t.Errorf("the step's own client read the variable %s (%s), want the configuration's value through the facade", rep.OwnVariable.Ok, rep.OwnVariable.Error)
			}
			if !strings.HasPrefix(rep.Loaded.Base, "http://127.0.0.1:") || strings.HasPrefix(rep.Loaded.Base, standIn.URL) {
				t.Errorf("the step's own client took %s at load, want the facade's loopback origin", rep.Loaded.Base)
			}
			// (4)
			own, _ := rep.InProcess["get"]["WM_TOKEN"].(string)
			if own == "" || own == sha256Text(configured) || rep.Loaded.Token == nil || *rep.Loaded.Token != own {
				t.Fatalf("the step's WM_TOKEN is none or the configured token, or its own client took another")
			}
			paths := []string{"get", "descriptor", "spread", "json", "bunEnv", "globalBunEnv", "nodeProcessEnv"}
			if flow == "f/esm/report" {
				paths = append(paths, "importMetaEnv")
			}
			for _, p := range paths {
				view(t, p, rep.InProcess[p], own)
			}
			for _, p := range []string{"in", "inBunEnv", "keys", "ownNames"} {
				if len(rep.InProcess[p]) != 4 {
					t.Errorf("the report's %s has %d names, want 4", p, len(rep.InProcess[p]))
				}
				for n, v := range rep.InProcess[p] {
					if v != (n != "BASE_INTERNAL_URL") {
						t.Errorf("%s: %s is %v", p, n, v)
					}
				}
			}
			for _, p := range []string{"execFileSync", "execSync", "spawnSync", "execFile", "exec", "spawn", "fork", "bunSpawn", "bunSpawnSync", "bunShell", "webWorker", "webWorkerPrototype", "earlyWebWorker"} {
				if m, ok := rep.Started[p]; !ok {
					t.Errorf("nothing that %s started", p)
				} else {
					view(t, "started by "+p, m, own)
				}
			}
			// A worker_threads Worker, which the runtime does not wrap: none
			// of the three without an environment, and the ordinary entry,
			// as without process-only entries; given process.env, none of
			// the process's values.
			for _, p := range []string{"nodeWorker", "nodeWorkerPrototype", "earlyNodeWorker", "nodeWorkerProcessEnv"} {
				m, ok := rep.Started[p]
				if !ok {
					t.Errorf("nothing that %s started", p)
					continue
				}
				given := p == "nodeWorkerProcessEnv"
				for _, n := range []string{"BASE_INTERNAL_URL", "WM_TOKEN", "WM_WORKSPACE"} {
					switch g := m[n]; {
					case g == nil:
					case g == sha256Text(configured), g == sha256Text(processWorkspace), g == sha256Text(standIn.URL):
						t.Errorf("started by %s: %s shows the process's value", p, n)
					case !given || n == "BASE_INTERNAL_URL":
						t.Errorf("started by %s: %s shows a value, want none", p, n)
					}
				}
				if !given && m["WL_TEST_PLAIN"] != sha256Text(plain) {
					t.Errorf("started by %s: WL_TEST_PLAIN shows %v, want the ordinary entry's value", p, m["WL_TEST_PLAIN"])
				}
			}
			var warnings []struct{ Code, Message string }
			json.Unmarshal(res.GetWarnings(), &warnings)
			var atLoad string
			for _, w := range warnings {
				if w.Code == "plugin_at_load" {
					atLoad = w.Message
				}
			}
			var gotLoad map[string]any
			json.Unmarshal([]byte(atLoad), &gotLoad)
			wantLoad := map[string]any{"base": standIn.URL, "token": sha256Text(configured), "workspace": processWorkspace}
			if fmt.Sprint(gotLoad) != fmt.Sprint(wantLoad) {
				t.Errorf("the plugin read at load %s, want the three entries", atLoad)
			}
		})
	}
	t.Run("f/bun/read", func(t *testing.T) {
		var got map[string]map[string]any
		run(t, "f/bun/read", &got)
		if s := take(); len(s) != 0 {
			t.Errorf("the stand-in saw %d requests, want none", len(s))
		}
		own, _ := got["get"]["WM_TOKEN"].(string)
		if own == "" || own == sha256Text(configured) {
			t.Fatalf("the step's WM_TOKEN is none or the configured token")
		}
		for _, p := range []string{"bunModuleEnv", "bunEnv", "importMetaEnv", "get"} {
			view(t, p, got[p], own)
		}
	})
	// (5)
	info, err := e.runner.BuildInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(info), configured) {
		t.Error("the build information holds the token")
	}
	if strings.Contains(e.stderr.String(), configured) || !strings.Contains(e.stderr.String(), "the plugin loaded with [secret]") {
		t.Error("the engine's standard error holds the token, or not the masked line that the plugin printed with it")
	}
}
