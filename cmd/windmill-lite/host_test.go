package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/internal/conformance"
	"github.com/invakid404/windmill-lite/internal/harness"
	"github.com/invakid404/windmill-lite/internal/jsonval"
)

// These tests run host mode end to end (ADR 0004 host mode, ADR 0009): a
// Bun host compiled with `bun build --compile` (testdata/host/host.ts)
// embeds the host SDK of harnesses/bun/host and starts this package's test
// binary as its engine, `windmill-lite host`, on a bundle that
// bundle.Build builds from the synthetic sync folder testdata/hostfolder
// and its host contract. A supervisor that only restarts the host when it
// exits stands in for the host's own, as ADR 0004's validation asks. They
// need the pinned Bun (WL_BUN) and the build helper's dependencies;
// without WL_BUN they skip, unless WL_REQUIRE_BUN is set.

// TestMain lets the test binary serve as the engine: the SDK starts it
// with the host command, and WL_TEST_ENGINE, which the supervisor sets,
// reaches it through the host's environment.
func TestMain(m *testing.M) {
	if sock := os.Getenv(benchProxyEnv); sock != "" {
		os.Exit(benchProxy(sock))
	}
	if os.Getenv(embStoreEnv) != "" {
		os.Exit(benchStore())
	}
	if v := os.Getenv("WL_TEST_FAKE_ENGINE"); v != "" {
		os.Exit(fakeEngine(v))
	}
	if os.Getenv("WL_TEST_ENGINE") == "1" {
		// A stamped engine, as a release's -X main.version makes it
		// (TestHostVersionPairing).
		if v := os.Getenv("WL_TEST_ENGINE_VERSION"); v != "" {
			version = v
		}
		installPluginTestHooks()
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	code := m.Run()
	cleanupPluginTests()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	if memHostBin != "" {
		os.RemoveAll(filepath.Dir(memHostBin))
	}
	if benchDir != "" {
		os.RemoveAll(benchDir)
	}
	if embDir != "" {
		os.RemoveAll(embDir)
	}
	os.Exit(code)
}

var (
	buildOnce  sync.Once
	buildDir   string
	hostBin    string
	hostBundle string
	buildErr   error
)

// compiledHost builds the test host once per test binary.
func compiledHost(t *testing.T) string {
	t.Helper()
	bun := os.Getenv("WL_BUN")
	if bun == "" {
		if os.Getenv("WL_REQUIRE_BUN") != "" {
			t.Fatal("WL_REQUIRE_BUN is set but WL_BUN is not")
		}
		t.Skip("WL_BUN is not set; it names the pinned Bun 1.4.3")
	}
	buildOnce.Do(func() {
		buildDir, buildErr = os.MkdirTemp("", "wl-host-")
		if buildErr != nil {
			return
		}
		hostBin = filepath.Join(buildDir, "testhost")
		cmd := exec.Command(bun, "build", "--compile", "testdata/host/host.ts", "--outfile", hostBin)
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("bun build --compile: %v\n%s", err, out)
			return
		}
		hostBundle, buildErr = buildHostBundle(bun, filepath.Join(buildDir, "bundle"))
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return hostBin
}

// buildHostBundle builds testdata/hostfolder with its host contract into
// out, for this binary's engine version.
func buildHostBundle(bun, out string) (string, error) {
	return buildHostBundleFor(bun, out, resolveVersion())
}

// buildHostBundleFor is buildHostBundle for an engine of version v.
func buildHostBundleFor(bun, out, v string) (string, error) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		return "", err
	}
	contract, err := os.ReadFile("testdata/hostfolder/contract.yaml")
	if err != nil {
		return "", err
	}
	_, err = bundle.Build(context.Background(), bundle.Config{
		Folder:         "testdata/hostfolder",
		Contract:       contract,
		EngineVersion:  v,
		Bun:            bun,
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: filepath.Join(repo, "harnesses", "bun", "runtime"),
		Out:            out,
		Work:           filepath.Join(filepath.Dir(out), "work"),
	})
	if err != nil {
		return "", fmt.Errorf("bundle.Build: %w", err)
	}
	return out, nil
}

// supervisor runs the host and starts a new generation whenever the
// current one exits. It never restarts a host for any other reason.
type supervisor struct {
	t      *testing.T
	argv   []string
	dir    string
	sock   string
	env    []string
	client *http.Client

	mu      sync.Mutex
	gens    []*generation
	stopped bool
	ready   chan *generation
}

type generation struct {
	n   int
	cmd *exec.Cmd
	pid int
	// stderr is a file, shared with the engine, which inherits it: a pipe
	// would make Wait wait for the engine's exit too, and the engine, a
	// race-detector test binary, sleeps a second at exit.
	stderr  *os.File
	exited  chan struct{}
	state   *os.ProcessState
	exitAt  time.Time
	started time.Time
}

// supervise runs the compiled host on the host bundle, with env added to
// its environment.
func supervise(t *testing.T, killAfterMS int, env ...string) *supervisor {
	t.Helper()
	return superviseHost(t, []string{compiledHost(t)}, hostBundle, killAfterMS, env...)
}

// superviseHost is supervise for the host that argv starts, on bundle.
func superviseHost(t *testing.T, argv []string, bundle string, killAfterMS int, env ...string) *supervisor {
	t.Helper()
	engineBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A short directory: Unix socket paths are limited to about 100 bytes.
	dir, err := os.MkdirTemp("", "wl-h-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s := &supervisor{
		t: t, argv: argv, dir: dir, sock: filepath.Join(dir, "host.sock"), ready: make(chan *generation, 4),
		env: append(append(os.Environ(), "WL_TEST_ENGINE=1", "WL_ENGINE="+engineBin, "WL_BUNDLE="+bundle,
			fmt.Sprintf("WL_KILL_AFTER_MS=%d", killAfterMS)), env...),
	}
	s.env = append(s.env, "WL_HOST_SOCKET="+s.sock)
	s.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", s.sock)
		},
		DisableKeepAlives: true,
	}}
	s.start()
	t.Cleanup(s.stop)
	s.waitReady(0)
	return s
}

func (s *supervisor) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	os.Remove(s.sock)
	g := &generation{n: len(s.gens), exited: make(chan struct{}), started: time.Now()}
	f, err := os.Create(filepath.Join(s.dir, fmt.Sprintf("host-%d.stderr", g.n)))
	if err != nil {
		s.t.Fatal(err)
	}
	g.stderr = f
	g.cmd = exec.Command(s.argv[0], s.argv[1:]...)
	g.cmd.Dir = s.dir
	g.cmd.Env = s.env
	g.cmd.Stderr = f
	out, err := g.cmd.StdoutPipe()
	if err != nil {
		s.t.Fatal(err)
	}
	if err := g.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	g.pid = g.cmd.Process.Pid
	s.gens = append(s.gens, g)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "ready ") {
				s.ready <- g
			}
		}
	}()
	go func() {
		g.cmd.Wait()
		g.state, g.exitAt = g.cmd.ProcessState, time.Now()
		g.stderr.Close() // the engine keeps its own descriptor
		close(g.exited)
		// The supervisor's one rule: restart on exit.
		s.start()
	}()
}

func (s *supervisor) waitReady(n int) *generation {
	s.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case g := <-s.ready:
			if g.n == n {
				return g
			}
		case <-deadline:
			s.t.Fatalf("host generation %d did not get ready; stderr:\n%s", n, s.gen(len(s.gens)-1).log())
		}
	}
}

// log returns what the generation and its engine wrote to stderr so far.
func (g *generation) log() string {
	b, _ := os.ReadFile(g.stderr.Name())
	return string(b)
}

func (s *supervisor) gen(n int) *generation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gens[n]
}

func (s *supervisor) generations() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.gens)
}

func (s *supervisor) stop() {
	s.mu.Lock()
	s.stopped = true
	gens := s.gens
	s.mu.Unlock()
	for _, g := range gens {
		g.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-g.exited:
		case <-time.After(5 * time.Second):
			g.cmd.Process.Kill()
			<-g.exited
		}
	}
	if s.t.Failed() {
		for _, g := range gens {
			s.t.Logf("host generation %d stderr:\n%s", g.n, g.log())
		}
	}
}

type runResult struct {
	ID             string          `json:"id"`
	Status         string          `json:"status"`
	Result         json.RawMessage `json:"result"`
	MayHaveMutated bool            `json:"mayHaveMutated"`
	Warnings       []runWarning    `json:"warnings"`
	// Refused is the code of the HostError of a run that did not start.
	Refused string `json:"refused"`
	// Latched is the error a latched run latched.
	Latched string `json:"latched"`
	// Deviations are the run's run-time deviations (H7, H10).
	Deviations []string `json:"deviations"`
	// CancelCause is why a canceled run was canceled.
	CancelCause string `json:"cancelCause"`
	// DoneAt and SettledAt are, for /settle, when the outcome came and
	// when the run settled, in milliseconds after it was submitted.
	DoneAt    float64 `json:"doneAt"`
	SettledAt float64 `json:"settledAt"`
	// SettledTenant is, for /settle, the tenant onSettled read from the
	// host's scope.
	SettledTenant *string `json:"settledTenant"`
	// Released and Leases are, for /lease, how many leases onSettled
	// released and the run's leases of the host's pool, timed in
	// milliseconds after the run was submitted.
	Released int `json:"released"`
	Leases   []struct {
		Released     bool    `json:"released"`
		UsedReleased bool    `json:"usedReleased"`
		LastUse      float64 `json:"lastUse"`
		ReleasedAt   float64 `json:"releasedAt"`
	} `json:"leases"`
}

// run submits a run of the flow at path through the host, as one of its
// callers, in its tenant scope.
func (s *supervisor) run(path, tenant string, args any, intercept map[string]any) (runResult, error) {
	return s.post("/run", map[string]any{"path": path, "tenant": tenant, "args": args, "intercept": intercept})
}

// post sends a run's body to one of the host's endpoints.
func (s *supervisor) post(endpoint string, run map[string]any) (runResult, error) {
	body, _ := json.Marshal(run)
	resp, err := s.client.Post("http://host"+endpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		return runResult{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return runResult{}, err
	}
	if resp.StatusCode != 200 {
		return runResult{}, fmt.Errorf("host answered %d: %s", resp.StatusCode, b)
	}
	var r runResult
	err = json.Unmarshal(b, &r)
	return r, err
}

type hostHealth struct {
	InFlight          int     `json:"in_flight"`
	Abandoned         int     `json:"abandoned"`
	Errors            int     `json:"errors"`
	OldestAbandonedMS int     `json:"oldest_abandoned_ms"`
	Modules           int     `json:"modules"`
	Runs              int     `json:"runs"`
	Draining          bool    `json:"draining"`
	Recycle           *string `json:"recycle"`
	Recycled          *string `json:"recycled"`
}

func (s *supervisor) health(t *testing.T) hostHealth {
	t.Helper()
	var h hostHealth
	s.getJSON(t, "/health", &h)
	return h
}

func (s *supervisor) getJSON(t *testing.T, path string, v any) {
	t.Helper()
	resp, err := s.client.Get("http://host" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

// TestHostArgsFileReaders checks that no script that can read args.json
// loses it in host mode (ADR 0004 host mode item 7): a step that reads it
// through a host-provided module, whose host instance the build cannot
// read, and a step that reads it by a file name it builds at run time,
// which no search for the name finds, each read their own arguments back.
func TestHostArgsFileReaders(t *testing.T) {
	s := supervise(t, 30000)
	for _, flow := range []string{"f/host/args_host", "f/host/args_built"} {
		r, err := s.run(flow, "tenant-a", map[string]any{"p": map[string]any{"id": 7}}, nil)
		if err != nil || r.Status != "success" || string(r.Result) != `{"p":{"id":7},"file":{"id":7}}` {
			t.Fatalf("%s: %+v, %v", flow, r, err)
		}
	}
}

// TestHostScopesThroughAHostProvidedModule is the AsyncLocalStorage test of
// a host-provided module in a compiled host (ADR 0008 H11, ADR 0010, D12),
// on a built bundle. Sixteen concurrent runs, each submitted inside its own
// tenant scope; the step reads the scope through the host-provided module,
// by the shim the build generated, before and after awaits. The second step
// reads it through a separately bundled copy of the same module and sees
// nothing: the shim and the host's registration are what make it work.
func TestHostScopesThroughAHostProvidedModule(t *testing.T) {
	s := supervise(t, 30000)
	type res struct {
		i int
		r runResult
		e error
	}
	results := make(chan res, 16)
	for i := range 16 {
		go func() {
			r, err := s.run("f/host/scope", fmt.Sprintf("tenant-%d", i), map[string]any{"delay": (i * 5) % 16}, nil)
			results <- res{i, r, err}
		}()
	}
	shim, copies := 0, 0
	jobs, runs := map[string]bool{}, map[string]bool{}
	for range 16 {
		r := <-results
		if r.e != nil || r.r.Status != "success" {
			t.Fatalf("run %d: %+v, %v", r.i, r.r, r.e)
		}
		var got struct {
			Shim struct {
				Tenant, Before, Job, Run string
			}
			Copy *string
		}
		if err := json.Unmarshal(r.r.Result, &got); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("tenant-%d", r.i)
		if got.Shim.Tenant == want && got.Shim.Before == want {
			shim++
		}
		if got.Copy != nil {
			copies++
		}
		jobs[got.Shim.Job], runs[got.Shim.Run] = true, true
	}
	t.Logf("H11 in a compiled host on Bun 1.4.3: through the host-provided module %d/16; through a bundled copy %d/16 (expected 0)", shim, copies)
	if shim != 16 || copies != 0 || len(jobs) != 16 || len(runs) != 16 {
		t.Fatalf("shim %d/16, copy %d/16, %d job ids, %d run ids", shim, copies, len(jobs), len(runs))
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// TestHostScopesThroughACodebaseScript checks that an esbuild CommonJS
// codebase script that imports a host-provided module reads the host's
// store (ADR 0012), on the pinned Bun, in host mode on wl and a built
// bundle. The script, testdata/hostfolder/f/hostcb/cb_scope.ts, is the
// CommonJS codebase script of the folder, its import of f/host/scopes.ts
// resolved to the module's generated shim. Sixteen concurrent runs, each
// submitted inside its own tenant scope, read the host's scope through it
// before and after awaits, on Bun's CommonJS loader (D13).
func TestHostScopesThroughACodebaseScript(t *testing.T) {
	s := supervise(t, 30000)
	type res struct {
		i int
		r runResult
		e error
	}
	results := make(chan res, 16)
	for i := range 16 {
		go func() {
			r, err := s.run("f/host/cb_scope", fmt.Sprintf("tenant-%d", i), map[string]any{"delay": (i * 5) % 16}, nil)
			results <- res{i, r, err}
		}()
	}
	read := 0
	jobs, runs := map[string]bool{}, map[string]bool{}
	for range 16 {
		r := <-results
		if r.e != nil || r.r.Status != "success" {
			t.Fatalf("run %d: %+v, %v", r.i, r.r, r.e)
		}
		var got struct {
			Tenant, Before, Job, Run string
			BunEnv, CommonJS         bool
		}
		if err := json.Unmarshal(r.r.Result, &got); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("tenant-%d", r.i)
		if got.Tenant == want && got.Before == want && got.BunEnv && got.CommonJS {
			read++
		}
		jobs[got.Job], runs[got.Run] = true, true
	}
	t.Logf("C2b in a compiled host on Bun 1.4.3: an esbuild CommonJS codebase script read the host's store through the host-provided module %d/16", read)
	if read != 16 || len(jobs) != 16 || len(runs) != 16 {
		t.Fatalf("read %d/16, %d job ids, %d run ids", read, len(jobs), len(runs))
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// TestHostScopesThroughAnOutsideModule runs in host mode a codebase script
// that imports a host-provided module outside the sync folder
// (testdata/hostlib/tenant.ts, in the codebases entry ../hostlib), which
// the host contract lists by its path from the sync root. The host
// registers its own instance under that key, and sixteen concurrent runs,
// each submitted inside its own tenant scope of the module, read it before
// and after awaits.
func TestHostScopesThroughAnOutsideModule(t *testing.T) {
	s := supervise(t, 30000)
	type res struct {
		i int
		r runResult
		e error
	}
	results := make(chan res, 16)
	for i := range 16 {
		go func() {
			r, err := s.run("f/host/outside", fmt.Sprintf("tenant-%d", i), map[string]any{"delay": (i * 5) % 16}, nil)
			results <- res{i, r, err}
		}()
	}
	read := 0
	for range 16 {
		r := <-results
		if r.e != nil || r.r.Status != "success" {
			t.Fatalf("run %d: %+v, %v", r.i, r.r, r.e)
		}
		var got struct{ Tenant, Before string }
		if err := json.Unmarshal(r.r.Result, &got); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("tenant-%d", r.i); got.Tenant == want && got.Before == want {
			read++
		}
	}
	t.Logf("F3h in a compiled host on Bun 1.4.3: a codebase script read the host's store through a host-provided module outside the folder %d/16", read)
	if read != 16 {
		t.Fatalf("read %d/16", read)
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// A host lists two modules whose cycle closes only through an import()
// inside a function (f/host/lazy/a.ts imports f/host/lazy/b.ts while it
// loads, and f/host/lazy/b.ts imports it back from a function), which the
// build orders by load-time imports only (ADR 0010).
//
// A script that reads both through their shims gets ["ab", "ab"] from the
// host's instances, and each module loaded once in the process. The step
// bundle inlines neither, and the lazy import in the host's instance of
// f/host/lazy/b.ts finds the host's instance of f/host/lazy/a.ts.
func TestHostLazyImportCycle(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.post("/run", map[string]any{"path": "f/host/lazy_cycle", "kind": "script"})
	if err != nil || r.Status != "success" {
		t.Fatalf("%+v, %v", r, err)
	}
	var got []any
	if err := json.Unmarshal(r.Result, &got); err != nil {
		t.Fatal(err)
	}
	want := []any{"ab", "ab", map[string]any{"a": 1.0, "b": 1.0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("result %s, want %v", r.Result, want)
	}
}

// TestHostSurvivesADetachedRejection checks that one detached rejection
// does not end the host (ADR 0004, the shared-process failure model, item
// 1). The step returns, the host lives on and serves the next run, and the
// error is counted in health.
func TestHostSurvivesADetachedRejection(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.run("f/host/reject", "t", map[string]any{}, nil)
	if err != nil || r.Status != "success" || string(r.Result) != `"survived"` {
		t.Fatalf("%+v, %v", r, err)
	}
	r, err = s.run("f/host/echo", "t", map[string]any{"x": 1}, nil)
	if err != nil || r.Status != "success" {
		t.Fatalf("the next run: %+v, %v", r, err)
	}
	if h := s.health(t); h.Errors != 1 || h.InFlight != 0 {
		t.Fatalf("health %+v; want the one unattributed error", h)
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
	if !strings.Contains(s.gen(0).log(), "unhandledRejection that no invocation owns: Error: detached rejection") {
		t.Fatalf("stderr:\n%s", s.gen(0).log())
	}
}

// TestHostNeverSettlingStep is the never-settling-step test of ADR 0004
// (host mode, validation). Two concurrent runs, one of whose steps never
// settles: after that step's timeout, the other run's next step completes,
// a new run afterwards succeeds, and health reports one abandoned
// invocation. The host is never restarted (host mode item 1: no taint, no
// recycle).
func TestHostNeverSettlingStep(t *testing.T) {
	s := supervise(t, 30000)
	type res struct {
		r  runResult
		e  error
		at time.Time
	}
	never, other := make(chan res, 1), make(chan res, 1)
	start := time.Now()
	go func() {
		r, err := s.run("f/host/timeout", "a", map[string]any{}, nil)
		never <- res{r, err, time.Now()}
	}()
	go func() {
		// Its first step waits well past the other step's timeout of 1 s.
		r, err := s.run("f/host/two", "b", map[string]any{"ms": 2500}, nil)
		other <- res{r, err, time.Now()}
	}()
	n, o := <-never, <-other
	const timeoutText = "{\"error\":{\"name\":\"ExecutionErr\",\"message\":\"execution error:\\njob process terminated due to timeout: `bun run` exceeded the 1s custom timeout set on the script or flow step\",\"step_id\":\"a\"}}"
	if n.e != nil || n.r.Status != "failure" || string(n.r.Result) != timeoutText {
		t.Fatalf("the never-settling run: %+v, %v", n.r, n.e)
	}
	if d := n.at.Sub(start); d < 900*time.Millisecond || d > 3*time.Second {
		t.Fatalf("the timeout fired after %v", d)
	}
	if o.e != nil || o.r.Status != "success" || string(o.r.Result) != `{"after":2500}` || !o.at.After(n.at) {
		t.Fatalf("the other run: %+v, %v, done %v after the timeout", o.r, o.e, o.at.Sub(n.at))
	}
	r, err := s.run("f/host/echo", "c", map[string]any{"x": "new"}, nil)
	if err != nil || r.Status != "success" || string(r.Result) != `{"x":"new"}` {
		t.Fatalf("a new run: %+v, %v", r, err)
	}
	h := s.health(t)
	if h.Abandoned != 1 || h.InFlight != 0 || h.OldestAbandonedMS <= 0 || h.Runs != 0 {
		t.Fatalf("health %+v; want one abandoned invocation", h)
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// TestHostChildUnderBackpressure checks WR-55 in host mode under
// backpressure: a step backs up the host's socket to the engine with a
// large log, starts a child and blocks the host's event loop. The child's
// group still reaches the engine, on the host's child channel, written
// synchronously, so the step's timeout kills the child although the host
// can neither handle the cancel nor write its socket, and long before the
// watchdog would end the host.
func TestHostChildUnderBackpressure(t *testing.T) {
	// spec: WR-55, WR-37
	s := supervise(t, 30000)
	pidFile := filepath.Join(s.dir, "pid")
	go s.run("f/host/stall", "a", map[string]any{"pidFile": pidFile}, nil)
	var pid int
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(pidFile); err == nil && len(bytes.TrimSpace(b)) > 0 {
			if _, err := fmt.Sscan(string(b), &pid); err == nil && pid > 1 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the step did not start its child")
		}
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	ended := func() bool {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return true
		}
		// A killed child of the blocked host stays unreaped. Its state is
		// field 3 of /proc/<pid>/stat, after the command name's last ')',
		// where there is a /proc, so a slim Linux image without ps can run
		// this; ps elsewhere.
		if st, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			i := bytes.LastIndexByte(st, ')')
			return i >= 0 && i+2 < len(st) && st[i+2] == 'Z'
		}
		out, err := exec.Command("ps", "-o", "stat=", "-p", fmt.Sprint(pid)).Output()
		return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
	}
	for deadline := time.Now().Add(10 * time.Second); !ended(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the child outlived its step's timeout")
		}
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted, %d generations: the timeout, not the host's end, was to kill the child", g)
	}
	select {
	case <-s.gen(0).exited:
		t.Fatal("the host ended: the timeout was to kill the child while the host still ran")
	default:
	}
}

// TestHostWatchdog is the watchdog test of ADR 0004 (host mode item 4,
// validation): a step that spins forever, with a second run active. The
// engine kills the host within watchdog.killAfter plus one second, naming
// the runs in flight on its stderr; the second run's caller sees the host's
// exit; a run on the restarted host succeeds.
func TestHostWatchdog(t *testing.T) {
	const killAfter = time.Second
	s := supervise(t, int(killAfter/time.Millisecond))
	first := s.gen(0)
	other := make(chan error, 1)
	go func() {
		_, err := s.run("f/host/two", "b", map[string]any{"ms": 20000}, nil)
		other <- err
	}()
	// The second run's step must be in flight before the spin blocks the
	// host.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if h := s.health(t); h.InFlight == 1 && h.Runs == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the second run's step is not in flight: %+v", s.health(t))
		}
	}
	sent := time.Now()
	spun := make(chan error, 1)
	go func() {
		_, err := s.run("f/host/spin", "a", map[string]any{}, nil)
		spun <- err
	}()
	select {
	case <-first.exited:
	case <-time.After(killAfter + 5*time.Second):
		t.Fatal("the host was not killed")
	}
	if d := first.exitAt.Sub(sent); d > killAfter+time.Second {
		t.Fatalf("killed %v after the spinning run was sent; want within killAfter + 1 s", d)
	}
	if ws, ok := first.state.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("the host ended with %v, not SIGKILL", first.state)
	}
	if err := <-other; err == nil {
		t.Fatal("the second run's caller did not see the host's exit")
	}
	if err := <-spun; err == nil {
		t.Fatal("the spinning run's caller did not see the host's exit")
	}
	line := ""
	for _, l := range strings.Split(first.log(), "\n") {
		if strings.Contains(l, "watchdog: no frame from the host") {
			line = l
		}
	}
	// The run list ends where the invocations begin; it must name two
	// distinct runs.
	uuid := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`)
	_, runs, _ := strings.Cut(line, "in-flight runs:")
	runs, _, _ = strings.Cut(runs, "; invocations:")
	distinct := map[string]bool{}
	for _, id := range uuid.FindAllString(runs, -1) {
		distinct[id] = true
	}
	if !strings.Contains(line, fmt.Sprintf("sending SIGKILL to the host, pid %d", first.pid)) || len(distinct) != 2 {
		t.Fatalf("the engine's diagnostic line names the host and both runs; got %q", line)
	}
	s.waitReady(1)
	r, err := s.run("f/host/echo", "c", map[string]any{"x": 2}, nil)
	if err != nil || r.Status != "success" || string(r.Result) != `{"x":2}` {
		t.Fatalf("a run on the restarted host: %+v, %v", r, err)
	}
	t.Logf("watchdog: the host was killed %v after the spinning run was sent (killAfter %v)", first.exitAt.Sub(sent).Round(time.Millisecond), killAfter)
}

// TestHostWatchdogFiniteCPU runs case watchdog/finite-cpu of ADR 0004 in
// host mode: a step computes synchronously for 2 s and returns, with
// watchdog.killAfter 1 s and a step timeout of 10 s. The engine kills the
// host after about 1 s, and its in-flight runs end with it, a second run's
// included; a run on the restarted host succeeds. With the watchdog
// disabled (killAfter 0), the step completes with its result, on the first
// generation.
func TestHostWatchdogFiniteCPU(t *testing.T) {
	t.Run("killAfter 1 s", func(t *testing.T) {
		const killAfter = time.Second
		s := supervise(t, int(killAfter/time.Millisecond))
		first := s.gen(0)
		other := make(chan error, 1)
		go func() {
			_, err := s.run("f/host/two", "b", map[string]any{"ms": 20000}, nil)
			other <- err
		}()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if h := s.health(t); h.InFlight == 1 && h.Runs == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the second run's step is not in flight: %+v", s.health(t))
			}
		}
		sent := time.Now()
		if r, err := s.run("f/host/compute", "a", map[string]any{"ms": 2000}, nil); err == nil {
			t.Fatalf("the computing run's caller got %+v, not the host's exit", r)
		}
		<-first.exited
		if d := first.exitAt.Sub(sent); d < killAfter || d > killAfter+time.Second {
			t.Fatalf("killed %v after the computing run was sent; want about killAfter (%v), within a second of it", d, killAfter)
		}
		if ws, ok := first.state.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
			t.Fatalf("the host ended with %v, not SIGKILL", first.state)
		}
		if err := <-other; err == nil {
			t.Fatal("the second run's caller did not see the host's exit")
		}
		s.waitReady(1)
		r, err := s.run("f/host/echo", "c", map[string]any{"x": 3}, nil)
		if err != nil || r.Status != "success" || string(r.Result) != `{"x":3}` {
			t.Fatalf("a run on the restarted host: %+v, %v", r, err)
		}
	})
	t.Run("watchdog disabled", func(t *testing.T) {
		s := supervise(t, 0)
		r, err := s.run("f/host/compute", "a", map[string]any{"ms": 2000}, nil)
		if err != nil || r.Status != "success" || string(r.Result) != `{"ms":2000,"computed":true}` {
			t.Fatalf("%+v, %v; want the step's result", r, err)
		}
		if g := s.generations(); g != 1 {
			t.Fatalf("the host was restarted: %d generations", g)
		}
	})
}

// The SDK's readCache option reaches the engine (`host -read-cache`):
// a run on a host connected with it lists deviation D21, the read cache,
// among its deviations, and one on a host without it does not.
// TestReadCacheHostCalls shows what the cache does.
func TestHostReadCacheOption(t *testing.T) {
	for _, on := range []bool{true, false} {
		env := "WL_READ_CACHE=0"
		if on {
			env = "WL_READ_CACHE=1"
		}
		s := supervise(t, 30000, env)
		r, err := s.run("f/host/echo", "a", map[string]any{"x": 1}, nil)
		if err != nil || r.Status != "success" {
			t.Fatalf("%+v, %v", r, err)
		}
		if got := slices.Contains(r.Deviations, "D21"); got != on {
			t.Fatalf("readCache %t: the run's deviations %v", on, r.Deviations)
		}
	}
}

// The SDK's refuseComputedReferences option reaches the engine (`host
// -refuse-computed-references`): a run on a host connected with it lists
// deviation D27, the reference rule, among its deviations, and one on a
// host without it does not; f/host/refs's computed reference reaches its
// step without it, and is refused with it.
func TestHostRefuseComputedReferencesOption(t *testing.T) {
	for _, on := range []bool{true, false} {
		env := "WL_REFUSE_COMPUTED_REFERENCES=0"
		if on {
			env = "WL_REFUSE_COMPUTED_REFERENCES=1"
		}
		s := supervise(t, 30000, env)
		r, err := s.run("f/host/echo", "a", map[string]any{"x": 1}, nil)
		if err != nil || r.Status != "success" {
			t.Fatalf("%+v, %v", r, err)
		}
		if got := slices.Contains(r.Deviations, "D27"); got != on {
			t.Fatalf("refuseComputedReferences %t: the run's deviations %v", on, r.Deviations)
		}
		// f/host/refs computes a reference: off, its step gets it as
		// written (JE-42); on, the step is refused before it starts.
		r, err = s.run("f/host/refs", "a", map[string]any{}, nil)
		switch {
		case err != nil:
			t.Fatal(err)
		case !on && (r.Status != "success" || string(r.Result) != `{"x":"$WM_NOPE"}`):
			t.Fatalf("off: f/host/refs %s %s", r.Status, r.Result)
		case on && (r.Status != "failure" || !strings.Contains(string(r.Result), "the expression produced `$WM_NOPE`")):
			t.Fatalf("on: f/host/refs %s %s", r.Status, r.Result)
		}
	}
}

// TestHostResourceStoreOption: the SDK's resourceStore of kind memory
// reaches the engine's -resource-store, and the host's runs list D24 (ADR
// 0001), as they do with the option left out, memory being the default.
func TestHostResourceStoreOption(t *testing.T) {
	for _, env := range []string{"WL_RESOURCE_STORE=memory", "WL_RESOURCE_STORE="} {
		s := supervise(t, 30000, env)
		r, err := s.run("f/host/echo", "a", map[string]any{"x": 1}, nil)
		if err != nil || r.Status != "success" {
			t.Fatalf("%s: %+v, %v", env, r, err)
		}
		if !slices.Contains(r.Deviations, "D24") {
			t.Fatalf("%s: the run's deviations %v, want D24 among them", env, r.Deviations)
		}
	}
}

// H1's no-code form through host mode: the run frame carries a static
// stand-in for module b, whose script would throw.
func TestHostStaticIntercept(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.run("f/host/intercept", "t", map[string]any{"x": 7}, map[string]any{"b": map[string]any{"stood": "in"}})
	if err != nil || r.Status != "success" || string(r.Result) != `{"from_b":{"stood":"in"}}` {
		t.Fatalf("%+v, %v", r, err)
	}
}

// TestHostCPUProfile checks that `windmill-lite host -cpuprofile <file>`,
// which the SDK passes among its engine flags, writes the engine's CPU
// profile once the host's connection ends, on the real topology.
func TestHostCPUProfile(t *testing.T) {
	prof := filepath.Join(t.TempDir(), "engine.pprof")
	s := supervise(t, 30000, "WL_ENGINE_FLAGS=-cpuprofile "+prof)
	for i := range 20 {
		if r, err := s.run("f/host/echo", "a", map[string]any{"x": i}, nil); err != nil || r.Status != "success" {
			t.Fatalf("%+v, %v", r, err)
		}
	}
	if err := checkCPUProfile(prof); err == nil {
		t.Fatal("the profile was complete while the host was connected")
	}
	// The host exits; its engine sees the connection end and stops.
	s.stop()
	var err error
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err = checkCPUProfile(prof); err == nil {
			return
		}
	}
	t.Fatalf("no CPU profile after the host exited: %v", err)
}

// TestHostStepLatency gives a per-step latency figure in host mode: a
// one-step flow run by the compiled host, timed around host.run. Report
// only.
func TestHostStepLatency(t *testing.T) {
	s := supervise(t, 30000)
	var p struct {
		N     int   `json:"n"`
		P50US int64 `json:"p50_us"`
		P95US int64 `json:"p95_us"`
		P99US int64 `json:"p99_us"`
	}
	s.getJSON(t, "/bench?n=300", &p)
	if p.N != 300 {
		t.Fatalf("bench %+v", p)
	}
	t.Logf("per-step latency in host mode, one-step flow in a compiled Bun 1.4.3 host, %d sequential runs: p50 %dµs, p95 %dµs, p99 %dµs", p.N, p.P50US, p.P95US, p.P99US)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestHostCodebaseAsset checks that a codebase script reads its extracted
// asset in host mode (ADR 0012). The host SDK extracts the bundle's assets
// into the host's working directory before any step loads (ADR 0009, D10),
// where Windmill unpacks a codebase entry's assets beside its bundle
// (WR-49, WR-50): the script reads its asset by a relative path and beside
// its own module, and reads the arguments file the engine wrote there
// (WR-5).
func TestHostCodebaseAsset(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.run("f/host/cb_asset", "t", map[string]any{"tag": "asset"}, nil)
	if err != nil || r.Status != "success" {
		t.Fatalf("%+v, %v", r, err)
	}
	var got struct {
		Relative, Beside, Tag string
		Args                  map[string]any
	}
	if err := json.Unmarshal(r.Result, &got); err != nil {
		t.Fatal(err)
	}
	const want = "hello from an extracted asset"
	if got.Relative != want || got.Beside != want || got.Tag != "asset" || got.Args["tag"] != "asset" {
		t.Fatalf("the codebase script read %+v", got)
	}
	if b, err := os.ReadFile(filepath.Join(s.dir, "data", "greeting.txt")); err != nil || strings.TrimSpace(string(b)) != want {
		t.Fatalf("the asset in the host's working directory: %q, %v", b, err)
	}
	t.Logf("F3a: a codebase script read its extracted asset in host mode: %q", got.Relative)
}

// TestHostWorkdirRefusedBySDK runs the workdir_not_writable and
// workdir_mismatch cases end to end through the host SDK, which refuses
// before it starts the engine (ADR 0004, the shared-process failure model,
// item 5): a host that passes another directory than its own, and one whose
// working directory it cannot write.
func TestHostWorkdirRefusedBySDK(t *testing.T) {
	bin := compiledHost(t)
	engineBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, code string
		readOnly   bool
	}{
		{"another directory", "workdir_mismatch", false},
		{"read-only", "workdir_not_writable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.readOnly && os.Geteuid() == 0 {
				t.Skip("root writes through any mode")
			}
			cwd, other := t.TempDir(), t.TempDir()
			passed := other
			if tc.readOnly {
				passed = cwd
				if err := os.Chmod(cwd, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(cwd, 0o755) })
			}
			cmd := exec.Command(bin)
			cmd.Dir = cwd
			cmd.Env = append(os.Environ(), "WL_TEST_ENGINE=1", "WL_ENGINE="+engineBin, "WL_BUNDLE="+hostBundle,
				"WL_HOST_SOCKET="+filepath.Join(other, "host.sock"), "WL_WORKDIR="+passed)
			out, err := cmd.Output()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 3 || !strings.HasPrefix(string(out), "refused "+tc.code+" ") {
				t.Fatalf("the host: %v, stdout %q; want it refused with %s", err, out, tc.code)
			}
		})
	}
}

// TestHostWorkdirRefusedByEngine checks the same rule from the engine's
// side: `windmill-lite host` checks the directory it was passed against the
// workdir of the host's hello, and refuses the host in the handshake, so
// that a host that does not use the SDK is held to the same rule
// (harness.CheckWorkdir). The test plays the host itself: it starts the
// engine as its child with a socketpair as file descriptor 3 and greets it.
// An engine that cannot open the bundle, or read its -identity file as an
// identity, refuses the host too, with its reason, as does one whose
// -foreign-windmill origin wl refuses. No refusal and no line of the
// engine's output holds the marker of a refused value.
func TestHostWorkdirRefusedByEngine(t *testing.T) {
	compiledHost(t) // builds the bundle
	manifest, err := os.ReadFile(filepath.Join(hostBundle, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifest)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	identityDir := t.TempDir()
	identity := func(name, text string) []string {
		p := filepath.Join(identityDir, name)
		if text != "" {
			if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return []string{"-identity", p}
	}
	for _, tc := range []struct {
		name     string
		readOnly bool
		other    bool
		flags    []string
		code     string
		plugin   string // the host plugin declaration of the hello
		redisURL string // the engine's WL_REDIS_URL
	}{
		{"its own working directory", false, false, nil, "", "", ""},
		{"another directory", false, true, nil, harness.RejectWorkdirMismatch, "", ""},
		{"read-only", true, false, nil, harness.RejectWorkdirNotWritable, "", ""},
		{"a bundle that does not open", false, false, []string{"-digest", "sha256:0000"}, harness.RejectEngine, "", ""},
		{"a resource store that is not memory or redis", false, false, []string{"-resource-store", "bogus"}, harness.RejectEngine, "", ""},
		{"a Redis store without WL_REDIS_URL", false, false, []string{"-resource-store", "redis"}, harness.RejectEngine, "", ""},
		{"a Redis URL that does not parse", false, false, []string{"-resource-store", "redis"}, harness.RejectEngine, "", "redis://127.0.0.1:26379/0?master_name=m&addr=user:s3cr3t-marker@host2"},
		{"an unreachable Redis", false, false, []string{"-resource-store", "redis"}, harness.RejectEngine, "", "redis://user:s3cr3t-marker@127.0.0.1:1/0"},
		{"an unreachable Sentinel", false, false, []string{"-resource-store", "redis"}, harness.RejectEngine, "", "redis://user:s3cr3t-marker@127.0.0.1:1/0?master_name=main&password=s3cr3t-marker"},
		{"a URL as the master's name", false, false, []string{"-resource-store", "redis"}, harness.RejectEngine, "", "redis://127.0.0.1:1/0?master_name=redis://user:s3cr3t-marker@host2:6379"},
		{"the password as the master's name", false, false, []string{"-resource-store", "redis"}, harness.RejectEngine, "", "redis://user:s3cr3t-marker@127.0.0.1:1/0?master_name=s3cr3t-marker"},
		{"an origin of a real Windmill with user information", false, false, []string{"-foreign-windmill", "https://user:s3cr3t-marker@windmill.example.com"}, harness.RejectEngine, "", ""},
		{"an origin of a real Windmill with a query", false, false, []string{"-foreign-windmill", "https://windmill.example.com/?token=s3cr3t-marker"}, harness.RejectEngine, "", ""},
		{"an origin of a real Windmill whose host the harness refuses", false, false, []string{"-foreign-windmill", "http://999.999.999.999"}, harness.RejectEngine, "", ""},
		{"an origin of a real Windmill with an empty fragment", false, false, []string{"-foreign-windmill", "https://windmill.example.com/#"}, harness.RejectEngine, "", ""},
		{"a host plugin with a malformed selector", false, false, nil, harness.RejectPlugin, `{"intercept":[{"selector":{"flow":"f/host/echo"}}]}`, ""},
		{"a usable host plugin", false, false, nil, "", `{"halt_before":[{"flow":"f/host/echo","module":"a"}]}`, ""},
		{"an identity file that does not open", false, false, identity("missing.json", ""), harness.RejectEngine, "", ""},
		{"an identity file of null", false, false, identity("null.json", "null"), harness.RejectEngine, "", ""},
		{"an identity file with a second value", false, false, identity("second.json", `{"workspace":"ws"}}`), harness.RejectEngine, "", ""},
		{"an identity file with a null field", false, false, identity("null-field.json", `{"workspace":null}`), harness.RejectEngine, "", ""},
		{"an identity file with a key in another case", false, false, identity("case.json", `{"Workspace":"ws"}`), harness.RejectEngine, "", ""},
		{"a usable identity file", false, false, identity("usable.json", `{"workspace":"ws"}`), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.readOnly && os.Geteuid() == 0 {
				t.Skip("root writes through any mode")
			}
			workdir, hostCwd := t.TempDir(), ""
			hostCwd = workdir
			if tc.other {
				hostCwd = t.TempDir()
			}
			if tc.readOnly {
				if err := os.Chmod(workdir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(workdir, 0o755) })
			}
			syscall.ForkLock.RLock()
			fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
			if err == nil {
				syscall.CloseOnExec(fds[0])
				syscall.CloseOnExec(fds[1])
			}
			syscall.ForkLock.RUnlock()
			if err != nil {
				t.Fatal(err)
			}
			f, theirs := os.NewFile(uintptr(fds[0]), "host"), os.NewFile(uintptr(fds[1]), "engine")
			mine, err := net.FileConn(f)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			defer mine.Close()
			engineBin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(engineBin, append([]string{"host", "--bundle", hostBundle, "--workdir", workdir, "--kill-after", "0"}, tc.flags...)...)
			cmd.Env = append(os.Environ(), "WL_TEST_ENGINE=1", "WL_REDIS_URL="+tc.redisURL)
			cmd.ExtraFiles = []*os.File{theirs}
			var stderr syncBuffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			theirs.Close()
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			hello := harness.Hello{Proto: harness.ProtocolVersion, Harness: harness.HarnessInfo{Kind: "bun", Version: "dev"}, Runtime: harness.PinnedBun,
				Caps: harness.Caps{Fetch: true, Native: true, Host: true}, Bundle: digest, PID: os.Getpid(), Workdir: hostCwd}
			if tc.plugin != "" {
				hello.Plugin = jsonval.FromProducer([]byte(tc.plugin))
			}
			payload, err := harness.Encode(hello)
			if err != nil {
				t.Fatal(err)
			}
			frame := binary.BigEndian.AppendUint32(nil, uint32(len(payload)))
			if _, err := mine.Write(append(frame, payload...)); err != nil {
				t.Fatal(err)
			}
			mine.SetReadDeadline(time.Now().Add(20 * time.Second))
			var head [4]byte
			if _, err := io.ReadFull(mine, head[:]); err != nil {
				select {
				case <-exited:
				case <-time.After(5 * time.Second):
				}
				t.Fatalf("no welcome: %v; stderr:\n%s", err, stderr.String())
			}
			body := make([]byte, binary.BigEndian.Uint32(head[:]))
			if _, err := io.ReadFull(mine, body); err != nil {
				t.Fatal(err)
			}
			m, err := harness.Decode(body)
			if err != nil {
				t.Fatal(err)
			}
			w, ok := m.(harness.Welcome)
			if !ok {
				t.Fatalf("got %T; want the welcome", m)
			}
			mine.Close()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				cmd.Process.Kill()
				t.Fatal("the engine did not exit once the host's connection ended")
			}
			if tc.code == "" {
				if w.Config == nil || w.Config.ModuleState != "warm" || w.Config.Facade == "" {
					t.Fatalf("welcome %+v; stderr:\n%s", w, stderr.String())
				}
				return
			}
			if w.Reject == nil || w.Reject.Code != tc.code {
				t.Fatalf("welcome %+v; want a reject with %s; stderr:\n%s", w, tc.code, stderr.String())
			}
			if strings.Contains(w.Reject.Message, "s3cr3t-marker") || strings.Contains(stderr.String(), "s3cr3t-marker") {
				t.Fatal("the refusal or the engine's output holds the marker of a refused value")
			}
			t.Logf("refused: %s: %s", w.Reject.Code, w.Reject.Message)
		})
	}
}

// ADR 0004 host mode item 3: drain(timeout) refuses new runs, in the SDK
// and in the engine, and waits for the run in flight, which completes; the
// engine says bye once it has ended, and the host lives on.
func TestHostDrain(t *testing.T) {
	s := supervise(t, 30000)
	long := make(chan runResult, 1)
	go func() {
		r, _ := s.run("f/host/two", "a", map[string]any{"ms": 1500}, nil)
		long <- r
	}()
	for deadline := time.Now().Add(10 * time.Second); s.health(t).Runs != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the long run did not start")
		}
	}
	type drained struct {
		MS     float64    `json:"ms"`
		Health hostHealth `json:"health"`
	}
	done := make(chan drained, 1)
	go func() {
		var d drained
		s.getJSON(t, "/drain?ms=20000", &d)
		done <- d
	}()
	time.Sleep(100 * time.Millisecond)
	if r, err := s.run("f/host/echo", "b", map[string]any{"x": 1}, nil); err != nil || r.Refused != "draining" {
		t.Fatalf("a run during the drain: %+v, %v; want it refused, draining", r, err)
	}
	d := <-done
	if r := <-long; r.Status != "success" || string(r.Result) != `{"after":1500}` {
		t.Fatalf("the run in flight: %+v", r)
	}
	if d.MS < 900 || d.MS > 10000 || d.Health.Runs != 0 || !d.Health.Draining {
		t.Fatalf("drain %+v; want it to wait for the run in flight", d)
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// TestHostDrainAfterALargeOutcome checks, end to end, that a drain that
// starts while a run whose outcome is larger than one frame is in flight
// ends only after that run's caller has its whole outcome; the engine's
// bye waits for it.
func TestHostDrainAfterALargeOutcome(t *testing.T) {
	s := supervise(t, 30000)
	const size = 3 << 20
	var got struct {
		Order  []string   `json:"order"`
		Status string     `json:"status"`
		Length int        `json:"length"`
		Health hostHealth `json:"health"`
	}
	body, _ := json.Marshal(map[string]any{"path": "f/host/big", "tenant": "t", "args": map[string]any{"ms": 1000, "size": size}})
	resp, err := s.client.Post("http://host/drainorder?after=300", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "success" || got.Length != size || len(got.Order) != 2 || got.Order[0] != "run" || got.Order[1] != "drain" || got.Health.Runs != 0 {
		t.Fatalf("drain with a large outcome in flight: %+v", got)
	}
}

// onRunSettled across the connection (ADR 0004 host mode item 5, H9): a
// step's timeout abandons it while it runs on, so its run's outcome comes
// at about 1 s, and the run settles only when the abandoned step has ended,
// at about 1.5 s; the host hears both, in that order.
func TestHostRunSettled(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.post("/settle", map[string]any{"path": "f/host/linger", "tenant": "linger", "args": map[string]any{"ms": 1500}})
	if err != nil || r.Status != "failure" {
		t.Fatalf("%+v, %v", r, err)
	}
	if r.DoneAt < 900 || r.DoneAt > 1450 || r.SettledAt < 1450 || r.SettledAt > 5000 {
		t.Fatalf("the outcome at %.0f ms, settled at %.0f ms; want about 1000 and 1500", r.DoneAt, r.SettledAt)
	}
	// onSettled runs in the run's own scope (H11), after a timeout
	// abandoned its step and its outcome went out.
	if r.SettledTenant == nil || *r.SettledTenant != "linger" {
		t.Fatalf("onSettled read the tenant %v; want the run's, linger", r.SettledTenant)
	}
	t.Logf("onRunSettled: the outcome at %.0f ms, settled at %.0f ms", r.DoneAt, r.SettledAt)
	// A run that abandoned nothing settles with its outcome.
	r, err = s.post("/settle", map[string]any{"path": "f/host/echo", "tenant": "echo", "args": map[string]any{"x": 1}})
	if err != nil || r.Status != "success" || r.SettledAt < 0 || r.SettledTenant == nil || *r.SettledTenant != "echo" {
		t.Fatalf("%+v, %v", r, err)
	}
}

// TestHostResourceRelease is the resource-release test of ADR 0004 (host
// mode item 5): a resource that an abandoned invocation holds is not
// released before onRunSettled. A step takes a lease of the host's pool (a
// host-provided module) for its run's tenant and uses it every 10 ms for
// 1.5 s, while its timeout of 1 s abandons it; the host releases the run's
// leases at its onSettled. The outcome comes at about 1 s, the step goes on
// using the lease, and the run settles, and the lease is released, only
// after the step's last use: the step never sees it released.
func TestHostResourceRelease(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.post("/lease", map[string]any{"path": "f/host/lease", "tenant": "lease", "args": map[string]any{"ms": 1500}})
	if err != nil || r.Status != "failure" {
		t.Fatalf("%+v, %v; want the step's timeout", r, err)
	}
	if r.DoneAt < 900 || r.DoneAt > 1450 || r.SettledAt < 1450 {
		t.Fatalf("the outcome at %.0f ms, settled at %.0f ms; want about 1000, then after the step's 1500", r.DoneAt, r.SettledAt)
	}
	if r.Released != 1 || len(r.Leases) != 1 {
		t.Fatalf("released %d, leases %+v; want the step's one lease released at onSettled", r.Released, r.Leases)
	}
	l := r.Leases[0]
	if !l.Released || l.UsedReleased || l.LastUse < 1450 || l.ReleasedAt < l.LastUse {
		t.Fatalf("lease %+v: the abandoned step used it until about 1500 ms, and it must be released only after that", l)
	}
	t.Logf("resource release: the outcome at %.0f ms, the lease's last use at %.0f ms, released at %.0f ms", r.DoneAt, l.LastUse, l.ReleasedAt)
}

// A deadline that has already passed, which the host SDK sends as 0 for a
// negative rest, ends that run alone, canceled with its cause: the hard
// deadline for a flow and for a root script, the pre-write deadline for a
// flow whose step is write-capable. The host stays up, its connection
// serves the next run, and the host is never restarted.
func TestHostPassedDeadline(t *testing.T) {
	s := supervise(t, 30000)
	write := []map[string]any{{"flow": "f/host/echo", "module": "a"}}
	for _, tc := range []struct {
		name  string
		body  map[string]any
		cause string
	}{
		{"a flow's hard deadline", map[string]any{"path": "f/host/echo", "args": map[string]any{"x": 1}, "deadlineMs": -5}, "deadline"},
		{"a root script's hard deadline", map[string]any{"path": "f/host/sleep", "kind": "script", "args": map[string]any{"ms": 5}, "deadlineMs": 0}, "deadline"},
		{"a flow's pre-write deadline", map[string]any{"path": "f/host/echo", "args": map[string]any{"x": 1}, "writeCapable": write, "preWriteDeadlineMs": -5}, "pre_write_deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := s.post("/run", tc.body)
			if err != nil || r.Status != "canceled" || r.CancelCause != tc.cause || r.MayHaveMutated {
				t.Fatalf("%+v, %v; want canceled, cause %s, no write", r, err, tc.cause)
			}
			r, err = s.post("/run", map[string]any{"path": "f/host/echo", "args": map[string]any{"x": 2}, "writeCapable": write})
			if err != nil || r.Status != "success" || string(r.Result) != `{"x":2}` || r.CancelCause != "" || !r.MayHaveMutated {
				t.Fatalf("the next run: %+v, %v; want success, {\"x\":2}", r, err)
			}
		})
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// A root script's run in host mode that ends on its own, before a
// deadline far in the future, is not canceled and names no cause: a failure
// the engine finds before the step (an entrypoint that is not a name), and
// one of the step (an entrypoint the script does not export). Its deadline
// passing is a cancellation, with the cause deadline and the killed job's
// error, and so is the host's cancellation of a run with no deadline, with
// the cause canceled. A script that fails before its job, its deadline
// having passed, is canceled too, and keeps that failure as its result.
func TestHostScriptOutcomeWithDeadline(t *testing.T) {
	s := supervise(t, 30000)
	const killed = "cancelled by unknown (reason: no reason given)"
	for _, tc := range []struct {
		name   string
		body   map[string]any
		status string
		cause  string
		// message is a text that the result's error message contains.
		message string
	}{
		{"an entrypoint that is not a name", map[string]any{"args": map[string]any{"ms": 5, "_ENTRYPOINT_OVERRIDE": "1x"}, "deadlineMs": 30000}, "failure", "", "Invalid entrypoint override"},
		{"an entrypoint the script does not export", map[string]any{"args": map[string]any{"ms": 5, "_ENTRYPOINT_OVERRIDE": "nosuch"}, "deadlineMs": 30000}, "failure", "", "nosuch function is missing"},
		{"a step that outlives the deadline", map[string]any{"args": map[string]any{"ms": 5000}, "deadlineMs": 200}, "canceled", "deadline", killed},
		{"the host's cancellation, with no deadline", map[string]any{"args": map[string]any{"ms": 5000}, "abortAfterMs": 200}, "canceled", "canceled", killed},
		{"an entrypoint that is not a name, past the deadline", map[string]any{"args": map[string]any{"ms": 5, "_ENTRYPOINT_OVERRIDE": "1x"}, "deadlineMs": 0}, "canceled", "deadline", "Invalid entrypoint override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"path": "f/host/sleep", "kind": "script"}
			maps.Copy(body, tc.body)
			r, err := s.post("/run", body)
			if err != nil || r.Status != tc.status || r.CancelCause != tc.cause {
				t.Fatalf("%+v, %v; want %s, cause %q", r, err, tc.status, tc.cause)
			}
			var res struct {
				Error struct{ Name, Message string } `json:"error"`
			}
			if json.Unmarshal(r.Result, &res) != nil || !strings.Contains(res.Error.Message, tc.message) || (tc.message == killed) != (res.Error.Name == "ExecutionErr" && strings.Contains(res.Error.Message, killed)) {
				t.Fatalf("result %s; want an error whose message contains %q", r.Result, tc.message)
			}
		})
	}
}

// A host's connect identity reaches the engine (`windmill-lite host
// -identity`) and every job's environment; a run's own identity, in its run
// frame, replaces the fields it sets for that run; and an identity field
// that is not a string refuses the run, and the next run on the same host
// succeeds.
func TestHostIdentity(t *testing.T) {
	s := supervise(t, 30000, `WL_IDENTITY={"workspace":"ws-host","username":"host-user"}`)
	for _, tc := range []struct {
		name     string
		identity any
		want     string
		refused  string
	}{
		{"connect's identity", nil, `{"workspace":"ws-host","username":"host-user","email":"windmill-lite@localhost"}`, ""},
		{"a run's identity", map[string]any{"workspace": "ws-run", "email": "run@example.test"}, `{"workspace":"ws-run","username":"host-user","email":"run@example.test"}`, ""},
		{"an identity field that is not a string", map[string]any{"workspace": 1}, "", "refused"},
		{"a run after the refused one", map[string]any{"workspace": "ws-after"}, `{"workspace":"ws-after","username":"host-user","email":"windmill-lite@localhost"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"path": "f/host/identity", "args": map[string]any{}}
			if tc.identity != nil {
				body["identity"] = tc.identity
			}
			r, err := s.post("/run", body)
			if tc.refused != "" {
				if err != nil || r.Refused != tc.refused {
					t.Fatalf("%+v, %v; want refused %s", r, err, tc.refused)
				}
				return
			}
			if err != nil || r.Status != "success" {
				t.Fatalf("%+v, %v", r, err)
			}
			if ok, err := jsonEqualText(r.Result, []byte(tc.want)); err != nil || !ok {
				t.Fatalf("the step's identity %s, want %s", r.Result, tc.want)
			}
		})
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// jsonEqualText reports whether two JSON texts hold equal values.
func jsonEqualText(a, b []byte) (bool, error) {
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, &y); err != nil {
		return false, err
	}
	return reflect.DeepEqual(x, y), nil
}

// A host runs a root script as a script job (WA-4), and gets a run that
// does not start refused, with its reason.
func TestHostScriptRun(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.post("/run", map[string]any{"path": "f/host/sleep", "kind": "script", "args": map[string]any{"ms": 5}})
	if err != nil || r.Status != "success" || string(r.Result) != "5" || r.ID == "" {
		t.Fatalf("%+v, %v", r, err)
	}
	r, err = s.run("f/host/no_such_flow", "t", map[string]any{}, nil)
	if err != nil || r.Refused != "refused" {
		t.Fatalf("%+v, %v; want it refused", r, err)
	}
}

// Host mode serves the platform facade (ADR 0007): a step reads a variable
// of the bundle through the job API at the BASE_URL its invocation
// carries, as a warm process's steps do.
func TestHostFacade(t *testing.T) {
	s := supervise(t, 30000)
	r, err := s.run("f/host/variable", "t", map[string]any{}, nil)
	if err != nil || r.Status != "success" {
		t.Fatalf("%+v, %v", r, err)
	}
	var got struct {
		Status int
		Value  string
		Base   string
	}
	if err := json.Unmarshal(r.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != 200 || got.Value != "hello from the bundle" || !strings.HasPrefix(got.Base, "http://127.0.0.1:") {
		t.Fatalf("the step read %+v", got)
	}
}

// A recycle trigger (the modules one) trips once more script modules are
// loaded than the host allows: health reports it and onRecycle hears it,
// and the host decides what to do (here, nothing: it lives on).
func TestHostRecycleModules(t *testing.T) {
	s := supervise(t, 30000, "WL_RECYCLE_MODULES=1")
	if r, err := s.run("f/host/echo", "t", map[string]any{"x": 1}, nil); err != nil || r.Status != "success" {
		t.Fatalf("%+v, %v", r, err)
	}
	if h := s.health(t); h.Modules != 1 || h.Recycle != nil {
		t.Fatalf("health %+v after one module", h)
	}
	if r, err := s.run("f/host/two", "t", map[string]any{"ms": 1}, nil); err != nil || r.Status != "success" {
		t.Fatalf("%+v, %v", r, err)
	}
	// The trigger is checked at every heartbeat (a second by default).
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		h := s.health(t)
		if h.Recycle != nil && *h.Recycle == "modules" && h.Recycled != nil && *h.Recycled == "modules" && h.Modules == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("health %+v; want the modules trigger", h)
		}
	}
}

// TestHostRecycleRetired checks the retired-entry recycle trigger (ADR
// 0004 host mode item 3): with a cap of two, health reports no trigger
// after two entries retired, and after a third it reports the "retired"
// trigger, which onRecycle hears too. The host decides what a trigger
// means, so it still serves a run.
func TestHostRecycleRetired(t *testing.T) {
	s := supervise(t, 30000, "WL_RECYCLE_RETIRED=2")
	retire := func() {
		t.Helper()
		resp, err := s.client.Get("http://host/retire")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	retire()
	retire()
	// The trigger is checked at every heartbeat (a second by default).
	time.Sleep(1500 * time.Millisecond)
	if h := s.health(t); h.Recycle != nil {
		t.Fatalf("health %+v at the maximum; want no trigger", h)
	}
	retire()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		h := s.health(t)
		if h.Recycle != nil && *h.Recycle == "retired" && h.Recycled != nil && *h.Recycled == "retired" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("health %+v; want the retired trigger", h)
		}
	}
	if r, err := s.run("f/host/echo", "t", map[string]any{"x": 1}, nil); err != nil || r.Status != "success" {
		t.Fatalf("%+v, %v: the host decides what a trigger means; it lives on", r, err)
	}
}

// TestHostPluginCases runs in host mode the plugin cases of
// conformance/plugins/hooks.yaml that host mode can run (all but those
// with a pool of their own), answered by the host's own TypeScript
// plugin (the host SDK's plugin option): its hooks and providers over
// host_call, its around wrappers in the harness. Every case gives
// its expected status, result, latched error, log and warnings, as through
// wl in warm processes; and every hook runs in the scope of the run it
// serves (H11), which the host's onRunEnd reports as the tenant it reads.
func TestHostPluginCases(t *testing.T) {
	compiledHost(t)
	f, err := conformance.LoadPluginFile("../../conformance/plugins/hooks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bundleDir := buildPluginBundle(t, f)
	var cases []map[string]any
	for _, c := range f.Cases {
		cases = append(cases, map[string]any{"flow": c.FlowPath(), "plugin": c.Plugin})
	}
	casesFile := filepath.Join(t.TempDir(), "cases.json")
	b, _ := json.Marshal(cases)
	if err := os.WriteFile(casesFile, b, 0o644); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "settled.jsonl")
	runHostPluginCases(t, f, report, true, "WL_BUNDLE="+bundleDir, "WL_PLUGIN_CASES="+casesFile, "WL_PLUGIN_REPORT="+report)
}

// TestHostBundledPluginCases runs the plugin cases in host mode as
// TestHostPluginCases does, with the case plugin built into the bundle
// (the host contract's plugin field) and no plugin option: the host SDK
// loads the bundle's plugin. Every case gives its expected outcome, and
// every run settles through the plugin's onRunSettled.
func TestHostBundledPluginCases(t *testing.T) {
	compiledHost(t)
	f, err := conformance.LoadPluginFile("../../conformance/plugins/hooks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("../../harnesses/bun/test/caseplugin.ts")
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "settled.jsonl")
	files, contract, err := f.BundledPlugin(src, report)
	if err != nil {
		t.Fatal(err)
	}
	runHostPluginCases(t, f, report, false, "WL_BUNDLE="+buildPluginBundleWith(t, f, files, contract))
}

// fetchWrapPlugin is a bundled plugin that wraps the global fetch when it
// loads: every request through the wrapper carries the header
// x-plugin-wrap: 1.
const fetchWrapPlugin = "const inner = globalThis.fetch;\n" +
	"globalThis.fetch = Object.assign((input: RequestInfo | URL, init?: RequestInit) => {\n" +
	"  const req = new Request(input, init);\n  req.headers.set(\"x-plugin-wrap\", \"1\");\n  return inner(req);\n}, inner);\n" +
	"export default {};\n"

// pluginHostBundle builds, with the Bun at bun, a bundle of the flows
// f/app/plain_flow and f/app/native_flow, whose steps, an ordinary and a
// native one, fetch their url input and return the response's text, and
// f/app/facade_flow, whose step reads the variable f/app/greeting through
// the platform facade. With a plugin source, the host contract names it as
// f/app/plugin.ts, the bundle's own plugin.
func pluginHostBundle(t *testing.T, bun, plugin string) string {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	files := map[string]string{
		"wmill.yaml":      "defaultTs: bun\n",
		"f/app/plain.ts":  "export async function main(url: string) { return await (await fetch(url)).text(); }\n",
		"f/app/native.ts": "//native\nexport async function main(url: string) { return await (await fetch(url)).text(); }\n",
		"f/app/facade.ts": "export async function main() {\n" +
			"  const r = await fetch(`${process.env.BASE_URL}/api/w/${process.env.WM_WORKSPACE}/variables/get_value/f/app/greeting`, " +
			"{ headers: { Authorization: `Bearer ${process.env.WM_TOKEN}` } });\n" +
			"  return { status: r.status, value: await r.json() };\n}\n",
		"f/app/greeting.variable.yaml":     "value: hello from the bundle\nis_secret: false\ndescription: A synthetic variable that the facade step reads\n",
		"f/app/facade_flow.flow/flow.yaml": `{"summary":"f","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/app/facade","input_transforms":{}}}]}}`,
		// A step that returns what it reads as wl.run.data, and a flow that
		// a plugin may answer instead.
		"f/app/data.ts":                  "export async function main() {\n  const d = (globalThis as any).wl.run.data;\n  return d === undefined ? \"undefined\" : d;\n}\n",
		"f/app/data_flow.flow/flow.yaml": `{"summary":"f","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/app/data","input_transforms":{}}}]}}`,
		"f/app/nest_flow.flow/flow.yaml": `{"summary":"f","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/app/data","input_transforms":{}}}]}}`,
	}
	contract := "roots: [{flow: f/app/plain_flow}, {flow: f/app/native_flow}, {flow: f/app/facade_flow}, {flow: f/app/data_flow}, {flow: f/app/nest_flow}]\n"
	if plugin != "" {
		files["f/app/plugin.ts"] = plugin
		contract += "plugin: f/app/plugin.ts\n"
	}
	for _, s := range []string{"plain", "native"} {
		files["f/app/"+s+"_flow.flow/flow.yaml"] = `{"summary":"f","value":{"modules":[{"id":"a","value":{"type":"script","path":"f/app/` + s +
			`","input_transforms":{"url":{"type":"javascript","expr":"flow_input.url"}}}}]}}`
	}
	for p, src := range files {
		full := filepath.Join(folder, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder: folder, Contract: []byte(contract), EngineVersion: resolveVersion(), Bun: bun,
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: filepath.Join(repo, "harnesses", "bun", "runtime"),
		Out:            out, Work: filepath.Join(t.TempDir(), "work"),
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// headerServer is a loopback server that answers with the request's header
// x-plugin-wrap.
func headerServer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Header.Get("x-plugin-wrap"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runPluginHost runs testdata/pluginhost/host.ts on Bun, with this test
// binary as its engine and env added to its environment, and decodes the
// JSON line it prints into report.
func runPluginHost(t *testing.T, bun string, report any, env ...string) {
	t.Helper()
	script, err := filepath.Abs("testdata/pluginhost/host.ts")
	if err != nil {
		t.Fatal(err)
	}
	engineBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bun, "run", script)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append(os.Environ(), "WL_TEST_ENGINE=1", "WL_ENGINE="+engineBin), env...)
	// A file, not a pipe: the engine inherits it, and a pipe would make the
	// command wait for the engine's exit too.
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	out, err := cmd.Output()
	if err != nil {
		log, _ := os.ReadFile(stderr.Name())
		t.Fatalf("the host: %v\nstdout:\n%s\nstderr:\n%s", err, out, log)
	}
	if err := json.Unmarshal(out, report); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// TestHostBundledPluginFetchOrder: the host SDK loads the bundle's own
// plugin as a spawned harness process loads one, after the runtime has
// installed its fetch view and the native realms have taken the web APIs.
// A fetch wrapper that the plugin installs at load reaches the ordinary
// step, and not the native one; a loopback server reports the header the
// wrapper sets.
func TestHostBundledPluginFetchOrder(t *testing.T) {
	compiledHost(t)
	srv := headerServer(t)
	s := supervise(t, 30000, "WL_BUNDLE="+pluginHostBundle(t, bunForTest(t), fetchWrapPlugin))
	for _, c := range []struct{ flow, want string }{
		{"f/app/plain_flow", `"1"`},
		{"f/app/native_flow", `""`},
	} {
		r, err := s.post("/run", map[string]any{"path": c.flow, "tenant": "t", "args": map[string]any{"url": srv.URL}})
		if err != nil || r.Refused != "" {
			t.Fatalf("%s: %+v, %v", c.flow, r, err)
		}
		if r.Status != "success" || string(r.Result) != c.want {
			t.Errorf("%s: %s %s, want the header x-plugin-wrap %s", c.flow, r.Status, r.Result, c.want)
		}
	}
}

// runDataPlugin is a host plugin whose around wrapper of f/app/plain_flow
// records what it reads as wl.run.data in globalThis.wlRunData, by run, and
// whose intercept hook answers f/app/facade_flow with what it reads. Its
// intercept hook of f/app/nest_flow submits a run of f/app/data_flow
// through the host (globalThis.wlHost), whose unwrapped step returns what
// it reads, and answers with what the hook, that step and the nested run's
// onSettled read.
const runDataPlugin = "const seen = ((globalThis as any).wlRunData ??= new Map());\n" +
	"const read = () => (globalThis as any).wl.run.data ?? \"undefined\";\n" +
	"export default {\n" +
	"  around: [{ selector: { flow: \"f/app/plain_flow\", module: \"a\" }, fn: async (c: { run: string }, next: () => Promise<unknown>) => {\n" +
	"    seen.set(c.run, read());\n" +
	"    await next();\n" +
	"  } }],\n" +
	"  intercept: [\n" +
	"    { selector: { flow: \"f/app/facade_flow\", module: \"a\" }, fn: () => ({ result: read() }) },\n" +
	"    { selector: { flow: \"f/app/nest_flow\", module: \"a\" }, fn: async () => {\n" +
	"      let onSettled: unknown = \"not called\";\n" +
	"      let settled!: () => void;\n" +
	"      const done = new Promise<void>((r) => (settled = r));\n" +
	"      const r = await (globalThis as any).wlHost.run(\"f/app/data_flow\", {}, { onSettled: () => { onSettled = read(); settled(); } });\n" +
	"      await done;\n" +
	"      return { result: { hook: read(), step: r.result, onSettled } };\n" +
	"    } },\n" +
	"  ],\n" +
	"};\n"

// TestHostRunData: in host mode, the data a host gives in its run options
// reaches the host's bundled plugin as wl.run.data. Of three concurrent
// runs, the around wrapper of each reads its own run's data, or undefined
// for the run without; an intercept hook reads its run's data. A run that
// a plugin hook submits through the host is not the hook's run: its
// unwrapped step and its onSettled read undefined, and the hook still
// reads its own run's data. Once every run has settled, the host holds no
// run's data.
func TestHostRunData(t *testing.T) {
	bun := bunForTest(t)
	srv := headerServer(t)
	var r struct {
		Around   []json.RawMessage
		Statuses []string
		Hook     json.RawMessage
		Nest     json.RawMessage
		Held     *int
	}
	runPluginHost(t, bun, &r, "WL_SCENARIO=run-data", "WL_URL="+srv.URL, "WL_BUNDLE="+pluginHostBundle(t, bun, runDataPlugin))
	want := []string{`{"tenant":"a"}`, `{"tenant":"b"}`, `"undefined"`}
	if len(r.Around) != len(want) {
		t.Fatalf("around wrappers read %s, want %v", r.Around, want)
	}
	for i, w := range want {
		if string(r.Around[i]) != w {
			t.Errorf("run %d: the around wrapper read %s, want %s", i, r.Around[i], w)
		}
	}
	if want := `{"hook":{"tenant":"d"},"step":"undefined","onSettled":"undefined"}`; !jsonValueIs(r.Nest, want) {
		t.Errorf("the nested run: %s, want %s", r.Nest, want)
	}
	if string(r.Hook) != `{"tenant":"c"}` {
		t.Errorf("the intercept hook read %s, want {\"tenant\":\"c\"}", r.Hook)
	}
	for i, s := range r.Statuses {
		if s != "success" {
			t.Errorf("run %d: status %s", i, s)
		}
	}
	if r.Held == nil || *r.Held != 0 {
		t.Errorf("once every run has settled, the host holds %v runs' data, want 0", r.Held)
	}
}

// jsonValueIs reports whether got is the JSON value that want spells.
func jsonValueIs(got json.RawMessage, want string) bool {
	var a, b any
	return json.Unmarshal(got, &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
}

// reconnectReport is what the reconnect scenario prints: each flow's
// result, the header its request carried, on each connection.
type reconnectReport struct{ Plain, Native, PlainAgain, NativeAgain json.RawMessage }

// TestHostReconnectKeepsNativeFetch: a host process that connects on a
// bundle whose plugin wraps the global fetch at load, closes, and connects
// again on a bundle with no plugin gives its native steps the runtime's
// fetch view on both connections, never the wrapper that the first
// connection's plugin left on globalThis. That wrapper stays for the rest
// of the process, so the second connection's ordinary step still goes
// through it.
func TestHostReconnectKeepsNativeFetch(t *testing.T) {
	bun := bunForTest(t)
	srv := headerServer(t)
	var r reconnectReport
	runPluginHost(t, bun, &r, "WL_SCENARIO=reconnect", "WL_URL="+srv.URL,
		"WL_BUNDLE="+pluginHostBundle(t, bun, fetchWrapPlugin), "WL_BUNDLE2="+pluginHostBundle(t, bun, ""))
	if string(r.Plain) != `"1"` || string(r.Native) != `""` {
		t.Errorf("first connection: plain %s, native %s; want the header on the ordinary step only", r.Plain, r.Native)
	}
	if string(r.NativeAgain) != `""` || string(r.PlainAgain) != `"1"` {
		t.Errorf("second connection: plain %s, native %s; want the plugin's wrapper on the ordinary step only", r.PlainAgain, r.NativeAgain)
	}
}

// TestHostReconnectKeepsHostFetch: in a host process that loads no bundled
// plugin, each connection's native steps take globalThis.fetch as it is
// when the connection's runtime is made, as before bundled plugins
// existed. A wrapper that the host installs between two connections, on
// bundles with no plugin, reaches the second connection's native step as
// well as its ordinary one.
func TestHostReconnectKeepsHostFetch(t *testing.T) {
	bun := bunForTest(t)
	srv := headerServer(t)
	plain := pluginHostBundle(t, bun, "")
	var r reconnectReport
	runPluginHost(t, bun, &r, "WL_SCENARIO=reconnect", "WL_URL="+srv.URL, "WL_HOST_WRAP=1", "WL_BUNDLE="+plain, "WL_BUNDLE2="+plain)
	if string(r.Plain) != `""` || string(r.Native) != `""` {
		t.Errorf("first connection: plain %s, native %s; want no header before the host wraps fetch", r.Plain, r.Native)
	}
	if string(r.PlainAgain) != `"host"` || string(r.NativeAgain) != `"host"` {
		t.Errorf("second connection: plain %s, native %s; want the host's wrapper on both", r.PlainAgain, r.NativeAgain)
	}
}

// TestHostVerifiesBundleBeforePlugin: the host SDK has the engine check
// the whole bundle (host -check-bundle), with the host command's own flags,
// engineFlags included, before it evaluates the bundle's own plugin, whose
// top level writes a marker file. On the bundle as built, connect()
// resolves and the marker appears: with no pin, with a matching one, and
// with an empty -digest=, which the host command reads as no pin. With a
// pin that the bundle does not match, also one after a -data whose value
// is "--", and once another file of the bundle changes with the plugin
// itself untouched, connect() rejects with bundle and the plugin never
// runs.
func TestHostVerifiesBundleBeforePlugin(t *testing.T) {
	bun := bunForTest(t)
	marker := filepath.Join(t.TempDir(), "plugin-ran")
	dir := pluginHostBundle(t, bun, fmt.Sprintf("require(\"node:fs\").writeFileSync(%q, \"ran\");\nexport default {};\n", marker))
	manifest, err := os.ReadFile(filepath.Join(dir, bundle.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		Connected     bool
		Code, Message string
	}
	connect := func(env ...string) outcome {
		var r outcome
		runPluginHost(t, bun, &r, append([]string{"WL_SCENARIO=connect", "WL_BUNDLE=" + dir}, env...)...)
		return r
	}
	ran := func() bool {
		_, err := os.Stat(marker)
		if err == nil {
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
		}
		return err == nil
	}
	for _, flags := range []string{"", "WL_ENGINE_FLAGS=-digest " + bundle.Digest(manifest), "WL_ENGINE_FLAGS=-digest="} {
		if r := connect(flags); !r.Connected || !ran() {
			t.Fatalf("connect on the bundle as built (%q): %+v; want connected, and the plugin run", flags, r)
		}
	}
	zero := "sha256:" + strings.Repeat("0", 64)
	for _, flags := range []string{"WL_ENGINE_FLAGS=-digest " + zero, "WL_ENGINE_FLAGS=-data -- -digest " + zero} {
		if r := connect(flags); r.Connected || r.Code != "bundle" || !strings.Contains(r.Message, "want "+zero) || ran() {
			t.Errorf("connect with a pin the bundle does not match (%q): %+v; want a HostError bundle naming the pin, and no plugin run", flags, r)
		}
	}
	step := filepath.Join(dir, "scripts", "bun", "f", "app", "plain.mjs")
	data, err := os.ReadFile(step)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(step, append(data, []byte("\n// changed\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := connect(); r.Connected || r.Code != "bundle" || !strings.Contains(r.Message, "check refused the bundle") || ran() {
		t.Errorf("connect on the changed bundle: %+v; want a HostError bundle from the engine's check, and no plugin run", r)
	}
}

// TestHostCheckBundle: host -check-bundle reads the host command's flags,
// checks the bundle and exits without connecting. It exits 0 when the
// bundle is a directory, verifies against its manifest and any -digest pin,
// has the digest given, and this engine built it; else 1, naming why. An
// empty -digest= pins nothing, and a -data whose value is "--" leaves a
// later -digest in force. An archive of the same bundle verifies, but host
// mode never opens one, so it is refused.
func TestHostCheckBundle(t *testing.T) {
	bun := bunForTest(t)
	dir := pluginHostBundle(t, bun, "")
	manifest, err := os.ReadFile(filepath.Join(dir, bundle.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	d, zero := bundle.Digest(manifest), "sha256:"+strings.Repeat("0", 64)
	base := []string{"host", "--bundle", dir, "--workdir", t.TempDir()}
	for _, c := range []struct {
		flags []string
		code  int
		says  string
	}{
		{[]string{"-check-bundle", d}, 0, ""},
		{[]string{"-check-bundle", d, "-digest", d}, 0, ""},
		{[]string{"-check-bundle", d, "-digest="}, 0, ""},
		{[]string{"-check-bundle", d, "-data", "--", "-digest", zero}, 1, "want " + zero},
		{[]string{"-check-bundle", zero}, 1, "not " + zero},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(append(slices.Clone(base), c.flags...), &stdout, &stderr); code != c.code || !strings.Contains(stderr.String(), c.says) {
			t.Errorf("%v: exit %d, stderr %q; want %d, saying %q", c.flags, code, stderr.String(), c.code, c.says)
		}
	}
	// Host mode never opens an archive, though it verifies.
	archive := filepath.Join(t.TempDir(), "bundle.wlb")
	if err := bundle.WriteArchiveFile(dir, archive); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"host", "--bundle", archive, "--workdir", t.TempDir(), "-check-bundle", d}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "host mode opens a bundle directory") {
		t.Errorf("an archive: exit %d, stderr %q; want 1", code, stderr.String())
	}
	// An engine of another version would not open the bundle.
	saved := version
	version = "v9.9.9"
	defer func() { version = saved }()
	stdout.Reset()
	stderr.Reset()
	if code := run(append(slices.Clone(base), "-check-bundle", d), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "this engine is v9.9.9") {
		t.Errorf("another engine version: exit %d, stderr %q; want 1", code, stderr.String())
	}
}

// TestHostOverlappingPluginStarts: of two connect() calls in one host
// process that overlap, at one bundle path, with different plugin bytes,
// the later is refused before it publishes any process-wide state, and the
// earlier keeps serving: its step completes a platform call afterwards
// (testdata/pluginhost/host.ts, overlap). Wrappers around the real engine
// time the overlap. A's check puts release B's manifest and plugin into
// the bundle, waits until B has run its own check or has been refused, and
// puts release A back. B's check, if B gets that far, waits until A's
// plugin has run, so B would make its runtime after A's.
func TestHostOverlappingPluginStarts(t *testing.T) {
	bun := bunForTest(t)
	plugin := func(name string) string {
		return fmt.Sprintf("require(\"node:fs\").writeFileSync(process.env.WL_SIG + %q, \"ran\");\nexport default {};\n", "/"+name+"-loaded")
	}
	a, b := pluginHostBundle(t, bun, plugin("a")), pluginHostBundle(t, bun, plugin("b"))
	sig := t.TempDir()
	var r struct {
		B struct {
			Connected     bool
			Code, Message string
		}
		Facade struct {
			Status string
			Result json.RawMessage
		}
	}
	runPluginHost(t, bun, &r, "WL_SCENARIO=overlap", "WL_BUNDLE="+a, "WL_RELEASE_B="+b, "WL_SIG="+sig)
	if r.B.Connected || r.B.Code != "bundle" || !strings.Contains(r.B.Message, "with other contents") {
		t.Errorf("the overlapping connect: %+v; want a HostError bundle", r.B)
	}
	var got struct {
		Status int
		Value  string
	}
	if err := json.Unmarshal(r.Facade.Result, &got); err != nil || r.Facade.Status != "success" || got.Status != 200 || got.Value != "hello from the bundle" {
		t.Errorf("the earlier connection's platform call after the refusal: %s %s; want success, the variable read through its facade", r.Facade.Status, r.Facade.Result)
	}
	if _, err := os.Stat(filepath.Join(sig, "a-loaded")); err != nil {
		t.Errorf("the earlier connection's plugin did not run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sig, "b-loaded")); err == nil {
		t.Error("the refused connection's plugin ran")
	}
}

// TestHostRefusesStalePluginRelease: a host process that connects on one
// release of a bundle, closes, and connects again after a second release,
// with another plugin, replaced the bundle at the same path. Bun would give
// back the first release's plugin module for the same path, so the second
// connect() rejects with bundle, asking for a restart, rather than running
// the first release's hooks against the second bundle.
func TestHostRefusesStalePluginRelease(t *testing.T) {
	bun := bunForTest(t)
	release := func(name string) string {
		return pluginHostBundle(t, bun, fmt.Sprintf("export default { onRunEnd: async () => [{ code: \"release\", message: %q }] };\n", name))
	}
	a, b := release("a"), release("b")
	var r struct {
		First  []struct{ Code, Message string }
		Second struct {
			Code, Message string
			Warnings      []struct{ Code, Message string }
		}
	}
	runPluginHost(t, bun, &r, "WL_SCENARIO=releases", "WL_RELEASE_A="+a, "WL_RELEASE_B="+b, "WL_DIR="+filepath.Join(t.TempDir(), "current"))
	if !slices.Contains(r.First, struct{ Code, Message string }{"release", "a"}) {
		t.Errorf("first release: warnings %+v, want release a's onRunEnd", r.First)
	}
	if r.Second.Code != "bundle" || !strings.Contains(r.Second.Message, "restart the host") || len(r.Second.Warnings) > 0 {
		t.Errorf("second release at the same path: %+v, want a HostError bundle asking for a restart", r.Second)
	}
}

// runHostPluginCases runs the plugin cases that host mode can run
// (PluginCase.RunsHost: every case but those with a pool of their own)
// through a compiled host started with env, whose plugin reports its
// onRunSettled to report.
// scoped, the host's plugin also reports, in the warning plugin_scope, the
// tenant its onRunEnd runs in, which must be the run's (H11).
func runHostPluginCases(t *testing.T, f *conformance.PluginFile, report string, scoped bool, env ...string) {
	t.Helper()
	s := supervise(t, 30000, append(env, fmt.Sprintf("WL_ENGINE_FLAGS=-plugin-timeout %dms", f.TimeoutMS))...)
	var runs []string
	for _, c := range f.Cases {
		if !c.RunsHost() {
			// A host is one process: a case with a pool of its own runs
			// only in warm processes (go test ./wl).
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			// A case's later runs share the host's one connection with its
			// first: a run's own hooks are that run's alone.
			for i, cr := range append([]conformance.PluginThen{{Run: c.Run, Expect: c.Expect}}, c.Then...) {
				tenant := fmt.Sprintf("tenant-%s-%d", c.ID, i)
				r, err := s.post("/run", caseRunBody(c, cr.Run, tenant))
				if err != nil || r.Refused != "" {
					t.Fatalf("run %d: %+v, %v", i, r, err)
				}
				runs = append(runs, r.ID)
				o := conformance.PluginOutcome{Status: r.Status, MayHaveMutated: r.MayHaveMutated, Result: r.Result, Latched: r.Latched, Deviations: r.Deviations, CancelCause: r.CancelCause}
				scope := ""
				for _, w := range r.Warnings {
					o.Warnings = append(o.Warnings, struct{ Code, Message string }{w.Code, w.Message})
					if w.Code == "plugin_scope" {
						scope = w.Message
					}
				}
				if d := cr.Expect.Check(o); len(d) > 0 {
					t.Fatalf("%s, run %d:\n  %s", c.Title, i, strings.Join(d, "\n  "))
				}
				if scoped && scope != tenant {
					t.Fatalf("run %d: the plugin's onRunEnd ran in the scope of tenant %q, want the run's, %q", i, scope, tenant)
				}
			}
		})
	}
	// H9's onRunSettled through the host's plugin: every case's run
	// settles, and none while one of its hooks still ran in the host, a
	// hook the engine stopped waiting for included: run_settled, and the
	// host's release of the run's resources, wait for it.
	var settled, early []string
	var err error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if settled, early, err = conformance.ReadSettlement(report); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(runs, func(r string) bool { return !slices.Contains(settled, r) }) {
			break
		}
	}
	for _, r := range runs {
		if !slices.Contains(settled, r) {
			t.Errorf("the host plugin's onRunSettled never heard of run %s", r)
		}
	}
	if len(early) > 0 {
		t.Errorf("runs %q settled while one of their hooks still ran in the host", early)
	}
	// The step API's signal in host mode: run_deadline's step waits for
	// wl.signal() alone, so its run settles only once the deadline the run
	// frame carried has aborted it.
	for _, c := range f.Cases {
		if c.ID != "run_deadline" {
			continue
		}
		r, err := s.post("/settle?wait=10000", caseRunBody(c, c.Run, "t"))
		if err != nil || r.Status != "canceled" || r.SettledAt < 0 {
			t.Fatalf("%+v, %v: want canceled, then settled once wl.signal() aborted", r, err)
		}
	}
	if g := s.generations(); g != 1 {
		t.Fatalf("the host was restarted: %d generations", g)
	}
}

// A host-mode host halts one run, not every run on its connection: a Bun
// host (testdata/halthost/host.ts) runs the two-step flow f/repro/prefix
// of testdata/haltfolder twice on one connection, the first time with
// haltAfter check in the run's own options, the second without, and counts
// the modules that end in each with its plugin's onModuleEnd. The first
// run ends halted after one module, the second succeeds with result write
// after two. A run whose halt option the engine finds malformed, or that
// is not a list, is refused with a HostError refused, and the connection
// still serves the next run.
func TestHostRunHalts(t *testing.T) {
	bun := bunForTest(t)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	contract, err := os.ReadFile("testdata/haltfolder/contract.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder: "testdata/haltfolder", Contract: contract, EngineVersion: resolveVersion(), Bun: bun,
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: filepath.Join(repo, "harnesses", "bun", "runtime"),
		Out:            bundleDir, Work: filepath.Join(t.TempDir(), "work"),
	}); err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("testdata/halthost/host.ts")
	if err != nil {
		t.Fatal(err)
	}
	engineBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bun, "run", script)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "WL_TEST_ENGINE=1", "WL_ENGINE="+engineBin, "WL_BUNDLE="+bundleDir)
	// A file, not a pipe: the engine inherits it, and a pipe would make the
	// command wait for the engine's exit too.
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	out, err := cmd.Output()
	if err != nil {
		log, _ := os.ReadFile(stderr.Name())
		t.Fatalf("the host: %v\nstdout:\n%s\nstderr:\n%s", err, out, log)
	}
	type outcome struct {
		Status  string          `json:"status"`
		Result  json.RawMessage `json:"result"`
		Ended   int             `json:"ended"`
		Refused string          `json:"refused"`
		Message string          `json:"message"`
	}
	var r struct {
		Halted, Whole, Malformed, NotAList, After outcome
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if r.Halted.Status != "halted" || r.Halted.Ended != 1 {
		t.Errorf("the run with haltAfter check: %+v; want halted with 1 module ended", r.Halted)
	}
	if r.Whole.Status != "success" || string(r.Whole.Result) != `"write"` || r.Whole.Ended != 2 {
		t.Errorf("the run without halts: %+v; want success, result write, 2 modules ended", r.Whole)
	}
	if r.Malformed.Refused != "refused" || !strings.Contains(r.Malformed.Message, "the run's haltAfter[0]") {
		t.Errorf("a run with a malformed haltAfter: %+v; want refused, naming haltAfter[0]", r.Malformed)
	}
	if r.NotAList.Refused != "refused" || !strings.Contains(r.NotAList.Message, "the run's haltBefore is not a list of selectors") {
		t.Errorf("a run whose haltBefore is not a list: %+v; want refused", r.NotAList)
	}
	if r.After.Status != "success" || r.After.Ended != 2 {
		t.Errorf("the run after the refusals: %+v; want success with 2 modules ended", r.After)
	}
}

// caseRunBody is one of a plugin case's runs, r, as the host submits it:
// in tenant's scope, with the run's own hooks and budgets in its run
// options, which the host SDK carries in the run frame.
func caseRunBody(c conformance.PluginCase, r conformance.PluginRun, tenant string) map[string]any {
	body := map[string]any{"path": c.FlowPath(), "tenant": tenant, "args": map[string]any{}}
	for option, modules := range map[string][]string{"writeCapable": r.WriteCapable, "haltBefore": r.HaltBefore, "haltAfter": r.HaltAfter} {
		if len(modules) == 0 {
			continue
		}
		var sels []map[string]any
		for _, m := range modules {
			sels = append(sels, map[string]any{"flow": c.FlowPath(), "module": m})
		}
		body[option] = sels
	}
	if len(r.FatalErrorNames) > 0 {
		body["fatalErrorNames"] = r.FatalErrorNames
	}
	if r.DeadlineMS != nil {
		body["deadlineMs"] = *r.DeadlineMS
	}
	if r.PreWriteDeadlineMS != nil {
		body["preWriteDeadlineMs"] = *r.PreWriteDeadlineMS
	}
	if r.Clock != "" {
		body["clock"] = r.Clock
	}
	return body
}

// buildPluginBundle builds the plugin cases' folder and contract into a
// bundle, for this binary's engine version.
func buildPluginBundle(t *testing.T, f *conformance.PluginFile) string {
	t.Helper()
	return buildPluginBundleWith(t, f, nil, f.Contract())
}

// buildPluginBundleWith builds the plugin cases' folder, with the files
// extra, into a bundle of the host contract contract.
func buildPluginBundleWith(t *testing.T, f *conformance.PluginFile, extra map[string]string, contract []byte) string {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if err := f.WriteFolder(folder); err != nil {
		t.Fatal(err)
	}
	for p, src := range extra {
		full := filepath.Join(folder, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "bundle")
	if _, err := bundle.Build(context.Background(), bundle.Config{
		Folder: folder, Contract: contract, EngineVersion: resolveVersion(), Bun: os.Getenv("WL_BUN"),
		Helper:         filepath.Join(repo, "harnesses", "bun", "build", "main.ts"),
		HarnessRuntime: filepath.Join(repo, "harnesses", "bun", "runtime"),
		Out:            out, Work: filepath.Join(t.TempDir(), "work"),
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestHostVersionPairing checks the SDK–engine version pairing (ADR 0009):
// a host takes the SDK of its engine's release. A host whose SDK is stamped
// with another release than its engine (bun run --define WL_RELEASE, as a
// release stamps it; the engine's version as -X main.version sets it) is
// refused in the handshake with version_mismatch, and its connect rejects
// with that code; one stamped with the engine's release is welcomed and
// runs.
func TestHostVersionPairing(t *testing.T) {
	compiledHost(t)
	bun := os.Getenv("WL_BUN")
	const release = "v9.9.9"
	bundleDir, err := buildHostBundleFor(bun, filepath.Join(t.TempDir(), "bundle"), release)
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("testdata/host/host.ts")
	if err != nil {
		t.Fatal(err)
	}
	stamped := func(v string) []string {
		return []string{bun, "run", "--define", fmt.Sprintf("WL_RELEASE=%q", v), script}
	}
	engine := "WL_TEST_ENGINE_VERSION=" + release

	t.Run("another release is refused", func(t *testing.T) {
		engineBin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		dir, err := os.MkdirTemp("", "wl-h-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		argv := stamped("v9.9.8")
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "WL_TEST_ENGINE=1", engine, "WL_ENGINE="+engineBin, "WL_BUNDLE="+bundleDir, "WL_HOST_SOCKET="+filepath.Join(dir, "host.sock"))
		out, err := cmd.Output()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 3 || !strings.HasPrefix(string(out), "refused version_mismatch ") || !strings.Contains(string(out), "v9.9.8") {
			t.Fatalf("%v: %q; want the host refused with version_mismatch", err, out)
		}
	})

	t.Run("an engine of another release that does not check is refused by the SDK", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "wl-h-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		engineBin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		argv := stamped(release)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "WL_TEST_FAKE_ENGINE=v9.9.7", "WL_ENGINE="+engineBin, "WL_BUNDLE="+bundleDir, "WL_HOST_SOCKET="+filepath.Join(dir, "host.sock"))
		out, err := cmd.Output()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 3 || !strings.HasPrefix(string(out), "refused version_mismatch ") || !strings.Contains(string(out), "v9.9.7") {
			t.Fatalf("%v: %q; want the SDK to refuse the engine with version_mismatch", err, out)
		}
	})

	t.Run("the engine's release is welcomed", func(t *testing.T) {
		s := superviseHost(t, stamped(release), bundleDir, 30000, engine)
		r, err := s.run("f/host/echo", "t", map[string]any{"x": 1}, nil)
		if err != nil || r.Status != "success" {
			t.Fatalf("%+v, %v", r, err)
		}
	})
}

// fakeEngine is an engine of release version that does not check the
// host's SDK version, as an engine from before the pairing does: it
// answers the host's hello with a welcome, and waits for the host to go
// (TestHostVersionPairing).
func fakeEngine(version string) int {
	conn, err := harness.HostConn()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer conn.Close()
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return 1
	}
	payload := make([]byte, binary.BigEndian.Uint32(hdr[:]))
	if _, err := io.ReadFull(conn, payload); err != nil {
		return 1
	}
	m, err := harness.Decode(payload)
	hello, ok := m.(harness.Hello)
	if err != nil || !ok {
		return 1
	}
	w, err := harness.Encode(harness.Welcome{Proto: harness.ProtocolVersion, Engine: version, Bundle: hello.Bundle,
		Config: &harness.WelcomeConfig{ModuleState: "warm", HeartbeatMS: 1000, MaxMessage: harness.DefaultMaxMessage}})
	if err != nil {
		return 1
	}
	if _, err := conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(w))), w...)); err != nil {
		return 1
	}
	_, _ = io.Copy(io.Discard, conn)
	return 0
}
