package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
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

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/wl/plugin"
)

func TestPluginRemoteGuard(t *testing.T) {
	dir := t.TempDir()
	program, err := (&ir.Program{Version: ir.Version, PermissionFields: []string{}}).MarshalIndent()
	if err != nil {
		t.Fatal(err)
	}
	m := bundle.Manifest{Format: bundle.FormatVersion, Engine: bundle.Engine{Version: resolveVersion()},
		ModuleState: "warm", Files: map[string]string{"ir.json": bundle.Digest(program)}}
	manifest, err := m.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"ir.json": program, bundle.ManifestFile: manifest} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/version" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("unexpected path or missing token on version probe")
		}
		io.WriteString(w, "CE v1.2.3")
	}))
	defer s.Close()
	const env = "EXAMPLE_TOKEN=synthetic"
	g := map[string]any{"resources": []string{"f/demo/r"}, "variables": []string{"f/demo/v"}, "versions": []string{"CE v1.2.2"}}
	remote := map[string]any{"url": s.URL, "token_env": "EXAMPLE_TOKEN", "reads": true, "guard": g}
	cfg := map[string]any{"bundle": dir, "remote_windmill": remote}
	if code, msg := startFails(t, cfg, env); code != 1 || !strings.Contains(msg, "/api/version") || strings.Contains(msg, "CE v1.2.3") || strings.Contains(msg, "synthetic") {
		t.Fatalf("unexpected start failure: %d %s", code, msg)
	}
	g["versions"] = []string{"CE v1.2.3"}
	launchPlugin(t, cfg, env)

	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("missing token")
		}
		switch r.URL.Path {
		case "/api/version":
			io.WriteString(w, "CE")
		case "/api/w/ws/resources/exists/f/demo/r":
			io.WriteString(w, "true")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer limited.Close()
	remote["url"] = limited.URL
	cfg["identity"] = map[string]string{"workspace": "ws"}
	if code, msg := startFails(t, cfg, env); code != 1 || !strings.Contains(msg, "remote_windmill.server_version") || strings.Contains(msg, "synthetic") {
		t.Fatalf("missing version: %d %s", code, msg)
	}
	remote["server_version"] = "CE v1.2.3"
	remote["reads"] = false
	if code, msg := startFails(t, cfg, env); code != 1 || !strings.Contains(msg, "RemoteWindmill.ServerVersion requires RemoteWindmill.Reads") {
		t.Fatalf("reads off: %d %s", code, msg)
	}
	remote["reads"] = true
	launchPlugin(t, cfg, env)
}

// remoteDir is the synthetic fixture of remote dispatch, which wl's
// TestRemoteDispatch runs in warm and fresh mode: its sync folder,
// windmill/, and its cases, cases.json, whose note says what each field
// means.
const remoteDir = "../../wl/testdata/remote"

type remoteCases struct {
	Targets    []string     `json:"targets"`
	Token      string       `json:"token"`
	DispatchID string       `json:"dispatch_id"`
	Cases      []remoteCase `json:"cases"`
}

type remoteCase struct {
	Name, Flow string
	Args       json.RawMessage
	Requests   []remoteRequest
	Out        json.RawMessage
	Error      string
	Mutated    bool
}

// remoteRequest is a request as the stand-in received it; Auth is its
// Authorization header.
type remoteRequest struct {
	Method, Path, Query, Body string
	Auth                      string `json:"-"`
}

// remoteStandIn is a loopback HTTP server that stands in for a real
// Windmill, as cases.json's note says, and records every request it
// serves.
type remoteStandIn struct {
	*httptest.Server
	mu   sync.Mutex
	seen []remoteRequest
}

func newRemoteStandIn(t *testing.T, id string) *remoteStandIn {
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
			reply(201, "text/plain", id)
		case strings.Contains(p, "/jobs_u/completed/get_result_maybe/"):
			reply(200, "application/json", `{"started":true,"completed":true,"success":true,"result":"remote"}`)
		case strings.Contains(p, "/jobs_u/completed/get_result/"):
			reply(200, "application/json", `"remote"`)
		case strings.Contains(p, "/jobs_u/get/"):
			reply(200, "application/json", `{"id":"`+id+`","type":"CompletedJob","success":true}`)
		case strings.Contains(p, "/jobs_u/get_args/"):
			reply(200, "application/json", `{"x":1}`)
		case strings.Contains(p, "/jobs_u/get_root_job_id/"):
			reply(200, "application/json", `"`+id+`"`)
		case r.Method == "GET" && strings.Contains(p, "/variables/get/f/app/"):
			ws, path, _ := strings.Cut(strings.TrimPrefix(p, "/api/w/"), "/variables/get/")
			reply(200, "application/json", fmt.Sprintf(`{"workspace_id":%q,"path":%q,"value":"from the real Windmill","is_secret":false}`, ws, path))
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

// checkSeen checks the requests that the stand-in saw against want, whose
// {id} stands for id, and that each carried token.
func checkSeen(t *testing.T, seen, want []remoteRequest, id, token string) {
	t.Helper()
	exp := make([]remoteRequest, len(want))
	for i, r := range want {
		exp[i] = remoteRequest{Method: r.Method, Path: strings.ReplaceAll(r.Path, "{id}", id), Query: r.Query, Body: r.Body}
	}
	for i := range seen {
		if seen[i].Auth != "Bearer "+token {
			t.Errorf("request %d carries %q, not the token", i, seen[i].Auth)
		}
		seen[i].Auth = ""
	}
	if !slices.Equal(seen, exp) {
		t.Errorf("the server saw\n%+v\nwant\n%+v", seen, exp)
	}
}

func readRemoteCases(t *testing.T) remoteCases {
	t.Helper()
	var c remoteCases
	b, err := os.ReadFile(filepath.Join(remoteDir, "cases.json"))
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || len(c.Cases) == 0 {
		t.Fatalf("%s/cases.json: %v", remoteDir, err)
	}
	return c
}

// windmillClient returns WL_WINDMILL_CLIENT; without it the test is
// skipped, unless WL_REQUIRE_BUN is set.
func windmillClient(t *testing.T) string {
	t.Helper()
	client := os.Getenv("WL_WINDMILL_CLIENT")
	if client == "" {
		if os.Getenv("WL_REQUIRE_BUN") != "" {
			t.Fatal("WL_REQUIRE_BUN is set but WL_WINDMILL_CLIENT is not; it names a directory whose node_modules holds windmill-client@1.862.0")
		}
		t.Skip("WL_WINDMILL_CLIENT is not set")
	}
	return client
}

// buildRemoteHostBundle builds the fixture's sync folder for this binary's
// engine version, with the stock client copied into its codebase's
// node_modules, from which the build inlines it.
func buildRemoteHostBundle(t *testing.T, bun, client string) string {
	t.Helper()
	return buildClientFixture(t, bun, client, remoteDir, "f/rt/cb")
}

// buildClientFixture builds the sync folder of the fixture at dir for this
// binary's engine version, with the stock client copied into the
// node_modules of the codebase at the slash-separated path codebase.
func buildClientFixture(t *testing.T, bun, client, dir, codebase string) string {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(t.TempDir(), "windmill")
	if err := os.CopyFS(folder, os.DirFS(filepath.Join(dir, "windmill"))); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(folder, filepath.FromSlash(codebase), "node_modules"), os.DirFS(filepath.Join(client, "node_modules"))); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder:         folder,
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

// TestHostRemoteReads is the host-mode acceptance test of remote reads: the
// compiled test host connects with the SDK's remoteWindmill and reads, and
// the flow f/rd/main of wl's fixture wl/testdata/reads reads through the
// stock client, a $res: argument and a native step's fetch. A stand-in for
// the real Windmill answers in the host identity's workspace: each path is
// read there once, with the token; the bundle's own copies are not read,
// the listing goes with its query, an update stays local; the stock
// client's listing and setState get the real answers' shapes; the run
// lists D26.
// It needs WL_BUN and WL_WINDMILL_CLIENT.
func TestHostRemoteReads(t *testing.T) {
	host := compiledHost(t)
	client := windmillClient(t)
	bundlePath := buildClientFixture(t, os.Getenv("WL_BUN"), client, "../../wl/testdata/reads", "f/rd/cb")
	const token = "wm-host-reads-s3cr3t"
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The stock client's listing spells its query in its own order.
		q, _ := url.ParseQuery(r.URL.RawQuery)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.EscapedPath()+"?"+q.Encode()+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch p := r.URL.Path; {
		case p == "/api/w/acme/resources/get/f/app/db":
			io.WriteString(w, `{"workspace_id":"acme","path":"f/app/db","resource_type":"postgresql","value":{"host":"db.remote","password":"$var:f/app/pw"},"is_oauth":false}`)
		case p == "/api/w/acme/variables/get/f/app/pw":
			io.WriteString(w, `{"workspace_id":"acme","path":"f/app/pw","value":"pw-remote","is_secret":true}`)
		case p == "/api/w/acme/variables/get/f/app/plain":
			io.WriteString(w, `{"workspace_id":"acme","path":"f/app/plain","value":"from the real Windmill","is_secret":false}`)
		case p == "/api/w/acme/resources/list":
			io.WriteString(w, `[{"path":"f/app/db","resource_type":"postgresql"}]`)
		case strings.HasPrefix(p, "/api/w/acme/resources/exists/"), strings.HasPrefix(p, "/api/w/acme/variables/exists/"):
			io.WriteString(w, strconv.FormatBool(p == "/api/w/acme/resources/exists/f/app/db"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	opt, _ := json.Marshal(map[string]any{"url": server.URL, "token": token, "reads": true})
	s := superviseHost(t, []string{host}, bundlePath, 30000, "WL_REMOTE_WINDMILL="+string(opt), `WL_IDENTITY={"workspace":"acme"}`)
	r, err := s.post("/run", map[string]any{"path": "f/rd/main", "args": map[string]any{}, "deadlineMs": 60000})
	if err != nil {
		t.Fatalf("%v\n%s", err, s.gen(0).log())
	}
	var got struct {
		Client struct {
			First struct{ Host, Password string }
			Plain string
			Env   struct {
				Size  int
				Token bool
			}
		}
		Stock struct {
			List         json.RawMessage
			Fresh        json.RawMessage
			HeldRemotely string
		}
		Raw, Update struct{ Status int }
	}
	if r.Status != "success" || json.Unmarshal(r.Result, &got) != nil {
		t.Fatalf("%+v\n%s", r, s.gen(0).log())
	}
	if got.Client.First.Host != "db.remote" || got.Client.First.Password != "pw-remote" || got.Client.Plain != "from the real Windmill" || got.Raw.Status != 200 || got.Update.Status != 404 {
		t.Errorf("the run read %s", r.Result)
	}
	// The stock client's own listing gets the array; its setState creates
	// a state that no source holds locally, and fails on one that only the
	// real Windmill holds.
	var list, wantList any
	json.Unmarshal(got.Stock.List, &list)
	json.Unmarshal([]byte(`[{"path":"f/app/db","resource_type":"postgresql"}]`), &wantList)
	if !jsonValuesEqual(list, wantList) || string(got.Stock.Fresh) != "1" || got.Stock.HeldRemotely == "no error" {
		t.Errorf("the stock client's listing and states %+v", got.Stock)
	}
	if !slices.Contains(r.Deviations, "D26") || slices.Contains(r.Deviations, "D25") {
		t.Errorf("the deviations %v, want D26 and not D25", r.Deviations)
	}
	if got.Client.Env.Size == 0 || got.Client.Env.Token || bytes.Contains(r.Result, []byte(token)) {
		t.Errorf("a step's environment %+v, or the result holds the token", got.Client.Env)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"GET /api/w/acme/resources/get/f/app/db? Bearer " + token,
		"GET /api/w/acme/resources/list?page=2&per_page=1&resource_type=postgresql Bearer " + token,
		"GET /api/w/acme/resources/list?page=2&per_page=1&resource_type=postgresql Bearer " + token,
		"GET /api/w/acme/resources/exists/f/app/db? Bearer " + token,
		"GET /api/w/acme/resources/exists/f/app/db? Bearer " + token,
		"GET /api/w/acme/resources/exists/f/app/fresh? Bearer " + token,
		"GET /api/w/acme/variables/exists/f/app/none? Bearer " + token,
		"GET /api/w/acme/variables/get/f/app/plain? Bearer " + token,
		"GET /api/w/acme/variables/get/f/app/pw? Bearer " + token,
	}
	slices.Sort(seen)
	slices.Sort(want)
	if !slices.Equal(seen, want) {
		t.Errorf("the stand-in saw\n%q\nwant\n%q", seen, want)
	}
}

// TestRemoteFlags checks the remote dispatch flags of run and host: the
// token comes from the environment variable that
// -remote-windmill-token-env names, WL_REMOTE_WINDMILL_TOKEN by default,
// which the engine reads once and unsets; a missing token, and a target or
// a timeout without -remote-windmill, are refused, and no refusal holds
// the token.
func TestRemoteFlags(t *testing.T) {
	parse := func(args ...string) *remoteFlags {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		r := defineRemoteFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return r
	}
	const token = "synthetic-remote-token-1"
	t.Setenv(remoteTokenEnv, token)
	got, err := parse("-remote-windmill", "https://windmill.example.com", "-remote-windmill-target", "f/a/*", "-remote-windmill-target", "u/me/x", "-remote-windmill-timeout", "5s").options()
	if err != nil || got.URL != "https://windmill.example.com" || got.Token != token || !slices.Equal(got.DispatchTargets, []string{"f/a/*", "u/me/x"}) || got.Timeout != 5*time.Second {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, set := os.LookupEnv(remoteTokenEnv); set {
		t.Errorf("%s is still set", remoteTokenEnv)
	}
	t.Setenv("WL_OTHER_TOKEN", token)
	if got, err := parse("-remote-windmill", "https://w.example", "-remote-windmill-target", "*", "-remote-windmill-token-env", "WL_OTHER_TOKEN").options(); err != nil || got.Token != token {
		t.Errorf("another variable: %+v, %v", got, err)
	}
	if _, set := os.LookupEnv("WL_OTHER_TOKEN"); set {
		t.Errorf("WL_OTHER_TOKEN is still set")
	}
	if got, err := parse().options(); got != nil || err != nil {
		t.Errorf("no flags: %+v, %v", got, err)
	}
	// Reads alone, without a target pattern.
	t.Setenv(remoteTokenEnv, token)
	if got, err := parse("-remote-windmill", "https://w.example", "-remote-windmill-reads").options(); err != nil || !got.Reads || len(got.DispatchTargets) != 0 || got.Token != token {
		t.Errorf("reads: %+v, %v", got, err)
	}
	for _, c := range []struct {
		args []string
		text string
	}{
		{[]string{"-remote-windmill", "https://w.example", "-remote-windmill-target", "*"}, remoteTokenEnv + " is not set"},
		{[]string{"-remote-windmill-target", "*"}, "need -remote-windmill"},
		{[]string{"-remote-windmill-timeout", "1s"}, "need -remote-windmill"},
		{[]string{"-remote-windmill-reads"}, "need -remote-windmill"},
		{[]string{"-remote-windmill", "https://w.example", "-remote-windmill-token-env", ""}, "-remote-windmill-token-env: empty"},
	} {
		if _, err := parse(c.args...).options(); err == nil || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%q: %v, want %q", c.args, err, c.text)
		}
	}
	// The run command reads the token before anything else, and wl's
	// refusal of the URL names the field, never the token or the URL.
	t.Setenv(remoteTokenEnv, token)
	var stdout, stderr bytes.Buffer
	const marker = "s3cr3t-marker"
	if code := run([]string{"run", "f/t/a", "--bundle", filepath.Join(t.TempDir(), "none"), "-remote-windmill", "https://x.example/?t=" + marker, "-remote-windmill-target", "*"}, &stdout, &stderr); code != 1 {
		t.Errorf("run with a missing bundle: exit %d, stderr %q", code, stderr.String())
	}
	if _, set := os.LookupEnv(remoteTokenEnv); set {
		t.Errorf("the run command left %s set", remoteTokenEnv)
	}
	if strings.Contains(stderr.String(), token) {
		t.Errorf("the run command's error %q holds the token", stderr.String())
	}
}

// TestRunRemoteWindmill runs the fixture's native step with the run
// command and the remote dispatch flags: the dispatch and the job reads
// reach the stand-in with the token from the environment, and the run's
// output holds no token. A target pattern that names a root of the bundle
// fails the command, naming its position. It needs WL_BUN and
// WL_WINDMILL_CLIENT, as wl's TestRemoteDispatch does.
func TestRunRemoteWindmill(t *testing.T) {
	bun := bunForTest(t)
	client := windmillClient(t)
	cases := readRemoteCases(t)
	out := buildRemoteHostBundle(t, bun, client)
	server := newRemoteStandIn(t, cases.DispatchID)
	runtime := filepath.Join("..", "..", "harnesses", "bun", "runtime")
	i := slices.IndexFunc(cases.Cases, func(c remoteCase) bool { return c.Name == "native fetch and the job reads" })
	if i < 0 {
		t.Fatal("cases.json has no case named native fetch and the job reads")
	}
	c := cases.Cases[i]
	// The run's identity names the real Windmill's workspace, where every
	// request goes.
	identity := filepath.Join(t.TempDir(), "identity.json")
	if err := os.WriteFile(identity, []byte(`{"workspace":"acme"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for j := range c.Requests {
		c.Requests[j].Path = strings.Replace(c.Requests[j].Path, "/api/w/windmill-lite/", "/api/w/acme/", 1)
	}
	t.Setenv(remoteTokenEnv, cases.Token)
	var stdout, stderr bytes.Buffer
	args := []string{"run", c.Flow, "--bundle", out, "--args", string(c.Args), "-bun", bun, "-harness-runtime", runtime, "-trace", "-identity", identity, "-remote-windmill", server.URL}
	for _, p := range cases.Targets {
		args = append(args, "-remote-windmill-target", p)
	}
	if code := run(args, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var res struct {
		Status         string
		Result         struct{ Out json.RawMessage }
		MayHaveMutated bool `json:"may_have_mutated"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || res.Status != "success" || !res.MayHaveMutated {
		t.Fatalf("the output %s: %v", stdout.String(), err)
	}
	var got, want any
	json.Unmarshal(res.Result.Out, &got)
	json.Unmarshal([]byte(strings.ReplaceAll(string(c.Out), "{id}", cases.DispatchID)), &want)
	if !jsonValuesEqual(got, want) {
		t.Errorf("the step read %s, want %s", res.Result.Out, c.Out)
	}
	checkSeen(t, server.take(), c.Requests, cases.DispatchID, cases.Token)
	if strings.Contains(stdout.String()+stderr.String(), cases.Token) {
		t.Errorf("the command's output holds the token")
	}

	// A root script that dispatches to the real Windmill may have made a
	// write there, which its run reports.
	stdout.Reset()
	stderr.Reset()
	t.Setenv(remoteTokenEnv, cases.Token)
	args = []string{"run", "f/rt/fetch", "-kind", "script", "--bundle", out, "--args", `{"target":"f/remote/script"}`, "-bun", bun, "-harness-runtime", runtime, "-identity", identity, "-remote-windmill", server.URL, "-remote-windmill-target", "f/remote/*"}
	if code := run(args, &stdout, &stderr); code != 0 {
		t.Fatalf("a root script: exit %d: %s", code, stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || res.Status != "success" || !res.MayHaveMutated {
		t.Errorf("a root script's dispatch: %s %v, want may_have_mutated", stdout.String(), err)
	}
	if seen := server.take(); len(seen) == 0 || seen[0].Path != "/api/w/acme/jobs/run/p/f/remote/script" {
		t.Errorf("a root script's dispatch went to %+v", seen)
	}

	t.Setenv(remoteTokenEnv, cases.Token)
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"run", "f/rt/native", "--bundle", out, "-bun", bun, "-harness-runtime", runtime, "-remote-windmill", server.URL, "-remote-windmill-target", "f/x/*", "-remote-windmill-target", "f/rt/local"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "RemoteWindmill.DispatchTargets[1]") {
		t.Errorf("a root as a target pattern: exit %d, stderr %q", code, stderr.String())
	}
}

// TestHostRemoteDispatch is the host-mode acceptance test of remote
// dispatch, on the real topology: the compiled test host connects with the
// SDK's remoteWindmill, which reaches the engine as the -remote-windmill
// flags and the token in its environment, and the host's steps, which run
// in the host, dispatch through the engine's facade. Each case of the
// fixture's cases.json runs as wl's TestRemoteDispatch runs it, and the
// run's deviations list D25. It needs WL_BUN and WL_WINDMILL_CLIENT.
func TestHostRemoteDispatch(t *testing.T) {
	host := compiledHost(t)
	client := windmillClient(t)
	cases := readRemoteCases(t)
	bundlePath := buildRemoteHostBundle(t, os.Getenv("WL_BUN"), client)
	server := newRemoteStandIn(t, cases.DispatchID)
	opt, _ := json.Marshal(map[string]any{"url": server.URL, "token": cases.Token, "dispatchTargets": cases.Targets})
	s := superviseHost(t, []string{host}, bundlePath, 30000, "WL_REMOTE_WINDMILL="+string(opt))
	for _, c := range cases.Cases {
		t.Run(c.Name, func(t *testing.T) {
			server.take()
			var args map[string]any
			json.Unmarshal(c.Args, &args)
			// A deadline, so that a poll the client repeats ends the run.
			r, err := s.post("/run", map[string]any{"path": c.Flow, "args": args, "deadlineMs": 60000})
			if err != nil {
				t.Fatalf("%v\n%s", err, s.gen(0).log())
			}
			if r.MayHaveMutated != c.Mutated || !slices.Contains(r.Deviations, "D25") {
				t.Errorf("mayHaveMutated %t, deviations %v; want %t and D25", r.MayHaveMutated, r.Deviations, c.Mutated)
			}
			if bytes.Contains(r.Result, []byte(cases.Token)) {
				t.Errorf("the run's result holds the token")
			}
			if c.Error != "" {
				if r.Status != "failure" || !strings.Contains(string(r.Result), c.Error) {
					t.Errorf("the run ended %s: %s; want a failure with %q", r.Status, r.Result, c.Error)
				}
			} else {
				var step struct {
					Out json.RawMessage
					Env struct {
						Size  int
						Token bool
					}
				}
				if r.Status != "success" || json.Unmarshal(r.Result, &step) != nil {
					t.Fatalf("%+v\n%s", r, s.gen(0).log())
				}
				var got, want any
				json.Unmarshal(step.Out, &got)
				json.Unmarshal([]byte(strings.ReplaceAll(string(c.Out), "{id}", cases.DispatchID)), &want)
				if !jsonValuesEqual(got, want) {
					t.Errorf("the step read %s, want %s", step.Out, c.Out)
				}
				// The stock client's step is an ordinary Bun step and the
				// other a native one: each reads the host's environment, and
				// reports only its size and whether a value holds s3cr3t, a
				// part of the token.
				if step.Env.Size == 0 || step.Env.Token {
					t.Errorf("the step's environment %+v: empty, or a value holds the token", step.Env)
				}
			}
			checkSeen(t, server.take(), c.Requests, cases.DispatchID, cases.Token)
		})
	}
	if strings.Contains(s.gen(0).log(), cases.Token) {
		t.Errorf("the host's and the engine's output holds the token")
	}
}

// TestPluginRemoteWindmill checks the configuration's remote_windmill (ADR
// 0009, the plugin command): its token comes from the variable of the
// engine's environment that token_env names, a step's dispatch of a target
// that the bundle refuses and a pattern matches reaches the stand-in with
// it, and one that no pattern matches keeps the 501 of a target not in the
// bundle. The configuration digest is the file's, so it covers every field
// and not the token's value; neither the build information nor the
// engine's standard error holds the token. A token written in the file,
// a missing field, an unknown one, and a pattern that names a root of the
// bundle refuse the start, and no refusal holds a value.
func TestPluginRemoteWindmill(t *testing.T) {
	bun, out := runOptionBundle(t)
	const env = "WL_TEST_REMOTE_TOKEN"
	const token = "synthetic-remote-token-9c1d"
	const id = "0193c1e0-0000-7000-8000-00000000f00d"
	server := newRemoteStandIn(t, id)
	cfg := pluginConfigOf(t, bun, out)
	cfg["remote_windmill"] = map[string]any{"url": server.URL, "token_env": env, "dispatch_targets": []string{"f/remote/*"}, "timeout_ms": 5000}
	data, err := os.ReadFile(writePluginConfig(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	e := launchPlugin(t, cfg, env+"="+token)
	res := e.mustRun(t, &plugin.RunRequest{Path: "f/opt/remote", Args: []byte(`{"path":"f/remote/x"}`)})
	if res.GetStatus() != "success" || string(res.GetResult()) != `{"body":"`+id+`","status":201}` || !res.GetMayHaveMutated() || !slices.Contains(res.GetDeviations(), "D25") {
		t.Errorf("a remote dispatch: %s %s, may_have_mutated %t, deviations %v", res.GetStatus(), res.GetResult(), res.GetMayHaveMutated(), res.GetDeviations())
	}
	checkSeen(t, server.take(), []remoteRequest{{Method: "POST", Path: "/api/w/windmill-lite/jobs/run/p/f/remote/x", Body: `{"x":1}`}}, id, token)
	res = e.mustRun(t, &plugin.RunRequest{Path: "f/opt/remote", Args: []byte(`{"path":"f/other/x"}`)})
	if res.GetStatus() != "failure" || !strings.Contains(string(res.GetResult()), "dispatch target not in bundle: f/other/x") || res.GetMayHaveMutated() {
		t.Errorf("a target that no pattern matches: %s %s, may_have_mutated %t", res.GetStatus(), res.GetResult(), res.GetMayHaveMutated())
	}
	if seen := server.take(); len(seen) != 0 {
		t.Errorf("the stand-in saw %+v", seen)
	}
	info, err := e.runner.BuildInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.GetConfigDigest() != hex.EncodeToString(sum[:]) || strings.Contains(fmt.Sprint(info), token) {
		t.Errorf("config_digest %s, want %x, without the token: %v", info.GetConfigDigest(), sum, info)
	}
	if strings.Contains(e.stderr.String(), token) {
		t.Errorf("the engine's standard error holds the token:\n%s", e.stderr)
	}
	other := launchPlugin(t, cfg, env+"=another-synthetic-token")
	if info2, err := other.runner.BuildInfo(context.Background()); err != nil || info2.GetConfigDigest() != info.GetConfigDigest() {
		t.Errorf("another token: config_digest %s (%v), want %s", info2.GetConfigDigest(), err, info.GetConfigDigest())
	}

	const inline = "synthetic-inline-secret-5e7f"
	for _, c := range []struct {
		field string
		r     map[string]any
		env   []string
	}{
		{"remote_windmill.token", map[string]any{"url": server.URL, "token": inline, "token_env": env, "dispatch_targets": []string{"*"}}, nil},
		{"remote_windmill.url", map[string]any{"token_env": env, "dispatch_targets": []string{"*"}}, nil},
		{"remote_windmill.token_env", map[string]any{"url": server.URL, "dispatch_targets": []string{"*"}}, nil},
		{"remote_windmill.dispatch_targets", map[string]any{"url": server.URL, "token_env": env}, nil},
		{"remote_windmill.timeout_ms", map[string]any{"url": server.URL, "token_env": env, "dispatch_targets": []string{"*"}, "timeout_ms": -1}, nil},
		{"remote_windmill.token_env", map[string]any{"url": server.URL, "token_env": env, "dispatch_targets": []string{"*"}}, []string{}},
	} {
		cfg := pluginConfigOf(t, bun, out)
		cfg["remote_windmill"] = c.r
		environ := []string{env + "=" + inline}
		if c.env != nil {
			environ = c.env
		}
		code, stderr := startRefused(t, cfg, environ...)
		if code != 1 || !strings.Contains(stderr, c.field+":") || strings.Contains(stderr, inline) {
			t.Errorf("%s: exit %d, stderr %q; want 1, naming the field and not the value", c.field, code, stderr)
		}
	}
	cfg = pluginConfigOf(t, bun, out)
	cfg["remote_windmill"] = map[string]any{"url": server.URL, "token_env": env, "dispatch_targets": []string{"*"}, "writes": true}
	if code, stderr := startRefused(t, cfg, env+"="+inline); code != 1 || !strings.Contains(stderr, "writes") {
		t.Errorf("an unknown field: exit %d, stderr %q", code, stderr)
	}

	// reads, without dispatch_targets: a variable that no local source
	// holds is the real Windmill's, and no dispatch goes there.
	cfg = pluginConfigOf(t, bun, out)
	cfg["remote_windmill"] = map[string]any{"url": server.URL, "token_env": env, "reads": true}
	reads := launchPlugin(t, cfg, env+"="+token)
	server.take()
	res = reads.mustRun(t, &plugin.RunRequest{Path: "f/opt/variable", Args: []byte(`{"path":"f/app/v"}`)})
	if res.GetStatus() != "success" || string(res.GetResult()) != `{"body":"\"from the real Windmill\"","status":200}` || !slices.Contains(res.GetDeviations(), "D26") || slices.Contains(res.GetDeviations(), "D25") {
		t.Errorf("a remote read: %s %s, deviations %v", res.GetStatus(), res.GetResult(), res.GetDeviations())
	}
	checkSeen(t, server.take(), []remoteRequest{{Method: "GET", Path: "/api/w/windmill-lite/variables/get/f/app/v"}}, id, token)
	res = reads.mustRun(t, &plugin.RunRequest{Path: "f/opt/remote", Args: []byte(`{"path":"f/remote/x"}`)})
	if res.GetStatus() != "failure" || !strings.Contains(string(res.GetResult()), "dispatch target not in bundle: f/remote/x") {
		t.Errorf("a dispatch with reads alone: %s %s", res.GetStatus(), res.GetResult())
	}
	if seen := server.take(); len(seen) != 0 {
		t.Errorf("the stand-in saw %+v", seen)
	}
	// wl.Open refuses these, so the start fails after go-plugin's handshake.
	for _, c := range []struct {
		field string
		r     map[string]any
	}{
		{"RemoteWindmill.DispatchTargets[1]", map[string]any{"url": server.URL, "token_env": env, "dispatch_targets": []string{"f/x/*", "f/opt/echo"}}},
		{"RemoteWindmill.URL", map[string]any{"url": server.URL + "/?t=" + inline, "token_env": env, "dispatch_targets": []string{"*"}}},
	} {
		cfg := pluginConfigOf(t, bun, out)
		cfg["remote_windmill"] = c.r
		if code, stderr := startFails(t, cfg, env+"="+inline); code != 1 || !strings.Contains(stderr, c.field) || strings.Contains(stderr, inline) {
			t.Errorf("%s: exit %d, stderr %q; want 1, naming the field and not the value", c.field, code, stderr)
		}
	}
}
