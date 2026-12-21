package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/internal/conformance"
	"github.com/invakid404/windmill-lite/internal/engine"
	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/internal/jsonval"
	"github.com/invakid404/windmill-lite/wl"
	"github.com/invakid404/windmill-lite/wl/redisstore"
)

// runRun is `windmill-lite run <path> --bundle <b> --args <json|@file>`
// (ADR 0009): it opens the bundle with wl, runs the flow or script at
// path, and prints the outcome as JSON on stdout. It exits 0 when the run
// succeeded or was skipped, 1 when it failed or was canceled or could not
// start, and 2 on a usage error. SIGINT and SIGTERM cancel the run.
func runRun(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("run", stderr)
	bundlePath := fs.String("bundle", "", "the `bundle` to run: a directory, or a .wlb archive")
	argText := fs.String("args", "{}", "the run's arguments: a JSON object, or @`file` holding one")
	kind := fs.String("kind", wl.KindFlow, "what path names: flow or script")
	id := fs.String("id", "", "the run's job `id` (default: a new UUID)")
	bun := fs.String("bun", envOr("WL_BUN", "bun"), "the Bun `executable`, which must be Bun 1.4.3 (default $WL_BUN, or bun)")
	runtime := fs.String("harness-runtime", os.Getenv("WL_HARNESS_RUNTIME"), "the Bun harness runtime `directory` the bundle was built for (default $WL_HARNESS_RUNTIME)")
	mode := fs.String("module-state", "", "the module-state `mode`, warm or fresh (default: the bundle's)")
	hello := fs.Duration("harness-hello-timeout", 0, "how long the engine waits for each harness process's hello, which comes once the bundle's host-provided modules and host plugin have loaded (default 10s)")
	data := fs.String("data", "", "the data `directory` the runtime writes into (default: a temporary one, removed afterwards)")
	digest := fs.String("digest", "", "the bundle `digest` the bundle must have")
	part := partFlag(fs, "the `part` of a bundle with parts to open, which a bundle with parts needs, given once (ADR 0014)")
	variables := fs.String("variables", "", "a JSON `file` of host variables, keyed by path, as in a bundle's data/variables.json; secrets go here")
	resources := fs.String("resources", "", "a JSON `file` of host resources, keyed by path, as in a bundle's data/resources.json")
	trace := fs.Bool("trace", false, "print the run's steps and platform calls with the outcome")
	quickJSOnly := fs.Bool("quickjs-only", false, "evaluate every expression the shortcuts and member paths do not answer in QuickJS, without the Go evaluator (ADR 0003)")
	refuseRefs := fs.Bool("refuse-computed-references", false, "refuse, as Windmill 1.901.0 and later do, a computed step input or iterator that holds a reference neither written in its expression nor passed as a flow input (deviation D27 of ADR 0001)")
	cpuprofile := fs.String("cpuprofile", "", "write a CPU profile of the engine to `file`, for go tool pprof")
	identity := identityFlag(fs)
	remote := defineRemoteFlags(fs)
	store := storeFlags(fs)
	pos, ok := parse(fs, args)
	if !ok {
		return 2
	}
	if len(pos) != 1 || *bundlePath == "" {
		fmt.Fprintln(stderr, "usage: windmill-lite run <path> --bundle <bundle> [--args <json|@file>] [-cpuprofile <file>] [flags]")
		return 2
	}
	if *hello < 0 {
		fmt.Fprintf(stderr, "windmill-lite run: -harness-hello-timeout is %s: a bound is not negative\n", *hello)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "windmill-lite run: %v\n", err)
		return 1
	}
	// The token is read first, and unset, whatever fails after.
	remoteWindmill, err := remote.options()
	if err != nil {
		return fail(err)
	}
	stopProfile, err := startCPUProfile(*cpuprofile, stderr)
	if err != nil {
		return fail(err)
	}
	defer stopProfile()
	input, err := argsOf(*argText)
	if err != nil {
		return fail(err)
	}
	opts := wl.Options{
		Bun:            *bun,
		HarnessRuntime: *runtime,
		DataDir:        *data,
		ModuleState:    *mode,
		Digest:         *digest,
		Part:           *part,
		EngineVersion:  resolveVersion(),
		Diagnostics:    stderr,
		QuickJSOnly:    *quickJSOnly,
		// D27, off by default.
		RefuseComputedReferences: *refuseRefs,
		// 0 is the default, as in wl.
		HarnessHelloTimeout: *hello,
		RemoteWindmill:      remoteWindmill,
	}
	if opts.Variables, err = hostVariables(*variables); err != nil {
		return fail(err)
	}
	if opts.Resources, err = hostResources(*resources); err != nil {
		return fail(err)
	}
	if opts.Identity, err = readIdentity(*identity); err != nil {
		return fail(err)
	}
	resourceStore, closeStore, err := store.open(stderr)
	if err != nil {
		return fail(err)
	}
	// Deferred first, so it runs after the runtime's Close.
	defer closeStore()
	opts.ResourceStore = resourceStore
	// For a part, Open starts the part's plugin, so a kind that the run
	// would refuse is refused before it, with the run's error. So is a
	// target that is not one of the part's roots; the run is then of the
	// bundle checked, by its digest. Without a part, the run refuses a kind
	// after Open, as it always has.
	if *part != "" && *kind != "" && *kind != wl.KindFlow && *kind != wl.KindScript {
		return fail(fmt.Errorf("wl: run kind %q is neither %s nor %s", *kind, wl.KindFlow, wl.KindScript))
	}
	if opts.Digest, err = checkPartTarget(*bundlePath, opts.Digest, *part, *kind, pos[0]); err != nil {
		return fail(err)
	}
	rt, err := wl.Open(*bundlePath, opts)
	if err != nil {
		return fail(err)
	}
	defer rt.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := rt.Run(ctx, pos[0], input, wl.RunOptions{Kind: *kind, ID: *id})
	if err != nil {
		return fail(err)
	}
	// A script's writes cannot be seen: it may have made some once its
	// invocation was sent, as the host's run result says too.
	out := runOutput{ID: res.ID, Status: res.Status, Result: res.Result, MayHaveMutated: res.MayHaveMutated || res.Started, Warnings: []runWarning{}}
	for _, w := range res.Warnings {
		out.Warnings = append(out.Warnings, runWarning{Code: w.Code, Message: w.Message})
	}
	if *trace && res.Trace != nil {
		out.Trace = traceOf(res.Trace)
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return fail(err)
	}
	if res.Status == wl.StatusSuccess || res.Status == wl.StatusSkipped {
		return 0
	}
	return 1
}

// storeOptions are the resource store's flags of run and host.
type storeOptions struct {
	kind, prefix  *string
	allowEviction *bool
}

// storeFlags defines the resource store's flags on fs.
func storeFlags(fs *flag.FlagSet) storeOptions {
	return storeOptions{
		kind: fs.String("resource-store", "memory", "the `store` of the resources steps write, the state of the stock client's setState: "+
			"memory, kept for the run (run) or the connection (host), as deviation D24 of ADR 0001 says; or redis, on the Redis that $WL_REDIS_URL names"),
		prefix:        fs.String("redis-prefix", redisstore.DefaultPrefix, "the `prefix` of the Redis store's keys, so deployments can share one Redis: one or more characters without a colon, then a colon"),
		allowEviction: fs.Bool("redis-allow-eviction", false, "start on a Redis whose maxmemory-policy is allkeys-*, which can evict the store's entries"),
	}
}

// redisURLEnv names the environment variable that holds the Redis URL. It
// is never a flag: a command line shows in ps, and the URL holds the
// password.
const redisURLEnv = "WL_REDIS_URL"

// open returns the resource store the flags name and the function that
// closes it. The Redis store's warnings go to stderr.
func (o storeOptions) open(stderr io.Writer) (wl.ResourceStore, func(), error) {
	switch *o.kind {
	case "memory":
		return wl.NewMemoryResourceStore(), func() {}, nil
	case "redis":
		url := os.Getenv(redisURLEnv)
		if url == "" {
			return nil, nil, fmt.Errorf("-resource-store redis: %s is not set; it holds the Redis URL, which no flag takes", redisURLEnv)
		}
		// No child process inherits the URL.
		os.Unsetenv(redisURLEnv)
		s, err := redisstore.New(context.Background(), redisstore.Options{
			URL: url, Prefix: *o.prefix, AllowEviction: *o.allowEviction,
			Warn: func(m string) { fmt.Fprintln(stderr, "windmill-lite:", m) },
		})
		if err != nil {
			return nil, nil, fmt.Errorf("-resource-store redis: %w", err)
		}
		return s, func() { s.Close() }, nil
	default:
		return nil, nil, fmt.Errorf("-resource-store %q: the resource store must be memory or redis", *o.kind)
	}
}

// argsOf reads --args: a JSON object, or @file holding one.
func argsOf(text string) (json.RawMessage, error) {
	if name, ok := strings.CutPrefix(text, "@"); ok {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		text = string(data)
	}
	if !json.Valid([]byte(text)) {
		return nil, fmt.Errorf("--args is not JSON")
	}
	return json.RawMessage(text), nil
}

// hostVariables reads a variables file: {path: {value, is_secret,
// encrypted}}, an encrypted value being Windmill ciphertext (JE-43).
func hostVariables(name string) (map[string]wl.Variable, error) {
	if name == "" {
		return nil, nil
	}
	var in map[string]struct {
		Value     string `json:"value"`
		IsSecret  bool   `json:"is_secret"`
		Encrypted bool   `json:"encrypted"`
	}
	if err := readJSON(name, &in); err != nil {
		return nil, err
	}
	out := make(map[string]wl.Variable, len(in))
	for p, v := range in {
		out[p] = wl.Variable{Value: v.Value, Secret: v.IsSecret, Ciphertext: v.Encrypted}
	}
	return out, nil
}

// hostResources reads a resources file: {path: {resource_type, value}}.
func hostResources(name string) (map[string]wl.Resource, error) {
	if name == "" {
		return nil, nil
	}
	var in map[string]struct {
		ResourceType string          `json:"resource_type"`
		Value        json.RawMessage `json:"value"`
	}
	if err := readJSON(name, &in); err != nil {
		return nil, err
	}
	out := make(map[string]wl.Resource, len(in))
	for p, r := range in {
		out[p] = wl.Resource{Type: r.ResourceType, Value: r.Value}
	}
	return out, nil
}

func readJSON(name string, v any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// identityFlag defines -identity, the job identity of run and host.
func identityFlag(fs *flag.FlagSet) *string {
	return fs.String("identity", "", "a JSON `file` of the runtime's job identity: workspace, username, email, permissioned_as, base_url, worker_group, each optional")
}

// readIdentity reads the -identity file at path; the zero identity, the
// defaults, without one.
func readIdentity(path string) (wl.Identity, error) {
	if path == "" {
		return wl.Identity{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return wl.Identity{}, err
	}
	return wl.DecodeIdentity(data)
}

// runOutput is what `run` prints. Its trace is a summary for debugging, not
// the trace's wire form, which belongs to the host adapters (ADR 0009).
type runOutput struct {
	ID             string          `json:"id"`
	Status         string          `json:"status"`
	Result         json.RawMessage `json:"result"`
	MayHaveMutated bool            `json:"may_have_mutated"`
	Warnings       []runWarning    `json:"warnings"`
	Trace          *runTrace       `json:"trace,omitempty"`
}

type runWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type runTrace struct {
	ModuleState   string        `json:"module_state"`
	Steps         []runStep     `json:"steps"`
	PlatformCalls []runPlatform `json:"platform_calls"`
}

type runStep struct {
	Site       conformance.SitePath     `json:"site"`
	Attempt    int                      `json:"attempt,omitempty"`
	Superseded bool                     `json:"superseded,omitempty"`
	Job        string                   `json:"job,omitempty"`
	Status     conformance.StepStatus   `json:"status"`
	Module     conformance.ModuleStatus `json:"module"`
	Skipped    bool                     `json:"skipped,omitempty"`
	Result     *jsonval.Value           `json:"result,omitempty"`
}

type runPlatform struct {
	Site    conformance.SitePath `json:"site"`
	Job     string               `json:"job"`
	Method  string               `json:"method"`
	Path    string               `json:"path"`
	Route   string               `json:"route"`
	Status  int                  `json:"status"`
	Message string               `json:"message,omitempty"`
}

func traceOf(tr *wl.Trace) *runTrace {
	out := &runTrace{ModuleState: string(tr.ModuleState), Steps: []runStep{}, PlatformCalls: []runPlatform{}}
	for _, s := range tr.Steps {
		st := runStep{Site: s.Site, Attempt: s.Attempt, Superseded: s.Superseded, Job: s.Job, Status: s.Status, Module: s.Module, Skipped: s.Skipped}
		if !s.Result.IsZero() {
			st.Result = &s.Result
		}
		out.Steps = append(out.Steps, st)
	}
	for _, c := range tr.PlatformCalls {
		out.PlatformCalls = append(out.PlatformCalls, runPlatform{Site: c.Site, Job: c.Job, Method: c.Method, Path: c.Path, Route: c.Route, Status: c.Status, Message: c.Message})
	}
	return out
}

// checkDir makes the directory into which checkPartTarget extracts an
// archive. Tests replace it.
var checkDir = func() (string, error) { return os.MkdirTemp("", "wl-check-") }

// checkPartTarget refuses, for the part part of a bundle with parts, a run
// of target that is not one of the part's roots, with the error that the
// run would get (engine.ErrNoTarget), before wl.Open starts any process:
// Open loads the part's plugin, whose setup a refused run must not cause.
// It verifies the bundle at artifact, a directory or an archive, which it
// extracts into a directory of its own and removes, and returns the
// bundle's digest, for Open to require (Options.Digest), so that the
// bundle run is the bundle checked. Any failure of the check refuses the
// run, since the target is unchecked then. kind is a run's kind, which
// the caller has checked. Without a part, it returns digest unchanged.
func checkPartTarget(artifact, digest, part, kind, target string) (string, error) {
	if part == "" {
		return digest, nil
	}
	dir := artifact
	var v *bundle.Verification
	fi, err := os.Stat(artifact)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		v, err = bundle.Verify(artifact, bundle.VerifyOptions{Digest: digest})
	} else {
		if dir, err = checkDir(); err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		v, err = bundle.Extract(artifact, dir, bundle.VerifyOptions{Digest: digest})
	}
	if err != nil {
		return "", err
	}
	file, _, err := v.Manifest.Program(part)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
	if err != nil {
		return "", err
	}
	var prog ir.Program
	if err := json.Unmarshal(data, &prog); err != nil {
		return "", fmt.Errorf("bundle: %s: %w", file, err)
	}
	if err := v.Manifest.CheckProgram(part, &prog); err != nil {
		return "", err
	}
	if err := engine.CheckProgramTarget(&prog, part, target, kind == wl.KindScript); err != nil {
		return "", err
	}
	return v.Digest, nil
}
