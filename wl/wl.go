// Package wl is windmill-lite's engine API (ADR 0009): the only exported
// engine package. Open loads a bundle (ADR 0010) into a Runtime, which runs
// its flows and scripts by path (Runtime.Run), reports what it is
// (Runtime.BuildInfo) and drains its harness pools (Runtime.Close). Every
// adapter (go-plugin, plain gRPC, HTTP, the Bun host SDK, the CLI's
// `windmill-lite run`) is a transport over these calls.
package wl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/invakid404/windmill-lite/internal/bundle"
	"github.com/invakid404/windmill-lite/internal/engine"
	"github.com/invakid404/windmill-lite/internal/expr/quickjs"
	"github.com/invakid404/windmill-lite/internal/harness"
	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/internal/platform"
	"github.com/invakid404/windmill-lite/internal/platform/facade"
	"github.com/invakid404/windmill-lite/internal/platform/remote"
)

// Module states (ADR 0006), for Options.ModuleState.
const (
	// ModuleStateWarm keeps one module instance per script in a pool of
	// long-lived harness processes (deviations D1, D2, D9 to D11).
	ModuleStateWarm = string(engine.ModuleStateWarm)
	// ModuleStateFresh runs each step in a harness process of its own, as
	// Windmill's worker runs each job.
	ModuleStateFresh = string(engine.ModuleStateFresh)
)

// Options configure Open. The zero value of every field but HarnessRuntime
// is a default, so a new field does not break a host; HarnessRuntime is
// needed when the bundle has a step to run, outside host mode. The hooks,
// the per-run providers and the pre-write deadline of a flow run come with
// that run (RunOptions), and every run's hard deadline is its context's.
// Host mode is Host, and the go-plugin adapter, which is not built yet, is
// planned as a runtime over the same calls.
type Options struct {
	// Bun is the Bun executable that harness processes run on; it must be
	// the pinned Bun 1.4.3, which the harness's handshake checks. Empty
	// means "bun" on PATH.
	Bun string
	// HarnessRuntime is the directory of the Bun harness runtime
	// (harnesses/bun/runtime) that the bundle was built for: its tree
	// digest must be the one the manifest records (ADR 0010, drift guard
	// 2). It is needed only when the bundle has a step to run.
	HarnessRuntime string
	// DataDir is the directory the runtime writes into: an archive's
	// extracted bundle, the object store, the harness processes' working
	// directories. Empty means a temporary directory that Close removes.
	DataDir string
	// ModuleState overrides the bundle's module-state mode (ADR 0006):
	// ModuleStateWarm or ModuleStateFresh; empty keeps the manifest's.
	ModuleState string
	// Digest, when set, is the bundle digest the bundle must have.
	Digest string
	// EngineVersion is the runtime's own engine version, which must be the
	// one that built the bundle (ADR 0010); empty means Version().
	EngineVersion string
	// Resources and Variables are the host's platform data (ADR 0007):
	// they replace the bundle's data/ at the same path. Secrets are never
	// in a bundle, so a host passes them here (a Variable with Secret).
	Resources map[string]Resource
	Variables map[string]Variable
	// Results is the result cache that keeps the results of the jobs that
	// run with a cache_ttl (FX-40), which a host can share
	// between runtimes; nil means one in memory for the runtime's runs
	// (D4).
	Results ResultCache
	// ResourceStore keeps the resources that steps write through the job
	// API: the state that the stock client's setState writes (WA-13),
	// which reads find after the bundle's and the host's resources. nil
	// means a new memory store for the runtime, whose entries Close loses
	// and no other runtime sees (deviation D24 of ADR 0001); a host can
	// share one store between its runtimes, a memory store
	// (NewMemoryResourceStore) or its own implementation. Every run of a
	// runtime whose store is a memory store lists D24 in its trace.
	ResourceStore ResourceStore
	// Diagnostics receives the harness processes' output that no step
	// owns, the engine's diagnostics about them and a notice when Open
	// relies on RemoteWindmill.ServerVersion; nil means os.Stderr.
	// With a Pool that is not zero, several processes can write at once,
	// so the runtime serializes its writes, still calling the writer's
	// WriteString when it has one. With Pool.Recycle.UnsettledRun or
	// HeldAge set, the pool's own lines are best effort and can be written
	// after Open has failed or Close has returned. Two runtimes do not
	// serialize their writes with each other, so a writer that a later
	// runtime shares, as on a retry, must then be safe for concurrent use.
	Diagnostics io.Writer
	// ExpressionSlots is the number of evaluation slots of the runtime's
	// expression engine; zero means its default (ADR 0003).
	ExpressionSlots int
	// QuickJSOnly evaluates every expression that the shortcuts and the
	// member paths do not answer in QuickJS, turning off the Go evaluator of
	// templates, arithmetic, comparisons and predicates over JSON values
	// (jsExpr; ADR 0003, engine.Config.QuickJSOnly). The
	// evaluator answers only what QuickJS would answer the same way, so
	// nothing observable changes; this is a safety valve. Off by default.
	QuickJSOnly bool
	// RefuseComputedReferences turns on the reference rule of Windmill
	// 1.901.0 and later, measured on Windmill 1.917.0 ([JE-53]). A step
	// input or a for loop's iterator that an expression computes then
	// fails when it holds a $res:, $var:, $jsonvar:, $encrypted: or $WM_
	// reference that is neither written in that expression ([JE-54]) nor
	// a string value of the flow's input. The step fails before its script
	// starts, as when its input transform fails, so a retry runs the
	// script with empty arguments. Off by default, which is the behaviour
	// of the pinned Windmill 1.862.0 and of every release before 1.901.0:
	// the leaf step resolves the reference ([JE-41]). A host that targets
	// Windmill 1.901.0 or later turns it on to fail such flows locally as
	// they fail there. Every flow run of the runtime lists deviation D27
	// in its trace.
	//
	// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
	// [JE-54]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-54
	// [JE-41]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-41
	RefuseComputedReferences bool
	// Providers are the named providers of the bundle's host-provided
	// sites (ADR 0002, ADR 0008), by the names the host contract gives
	// them. Open fails with ErrMissingProvider when the contract names one
	// that is not here; a static provided site needs none.
	Providers map[string]Provider
	// Plugin, when set, is the path of a host plugin module (ADR 0008,
	// harnesses/bun/runtime/plugin.ts) that every warm harness process
	// loads: TypeScript hooks and providers for the runtime's runs, which
	// the engine calls over host_call, and around wrappers, which the
	// harness runs around a step in its own process. Open starts the first
	// process to read the plugin's declaration, and fails when the
	// declaration is not usable (a malformed or ambiguous selector, a
	// provider the host contract names that neither Providers nor the
	// plugin has). A fresh runtime takes none: its processes live for one
	// step. In host mode the plugin is the host's. A bundle built with a
	// plugin (its host contract's plugin field) loads that plugin the same
	// way when Plugin is empty, and Open refuses a runtime given both. Of a
	// bundle with parts, the processes load the part of the bundle's
	// plugin that the selected part uses (Part), and only that part; a
	// part that uses none loads no plugin of the bundle's, and may take
	// this one, which is then a plugin without parts.
	Plugin string
	// PluginTimeout bounds each host_call: a hook whose reply does not come
	// within it fails with ErrHostCallTimeout, which latches the run. Zero
	// means DefaultPluginTimeout.
	PluginTimeout time.Duration
	// ReadCache, when true, gives each flow run a read cache (deviation D21
	// of ADR 0001), a flow that a step dispatches locally included, but no
	// script run: the run reads each resource and variable from its
	// providers once, at its first use, and answers every later read of it
	// from that answer, its steps' $res: and $var: arguments, flow_env and
	// their reads through the job API alike. Windmill reads them again for
	// each job and each call, so a value that changes during a run reaches
	// its later steps there, and here only the next run. The values are
	// held as stored, so $WM_* strings still resolve for each job, and a
	// variable a step updates is read again. Off by default; the trace of
	// a run with it lists D21.
	ReadCache bool
	// Identity is the job identity of the runtime's jobs (ADR 0007, job
	// identity): the workspace they run in, the user they run as and the
	// instance's public URL, which every job's environment carries. Each
	// empty field takes windmill-lite's placeholder, such as the
	// workspace windmill-lite. The workspace is also the one the facade
	// accepts in a call's path, and the resource store's key. A run may
	// set its own (RunOptions.Identity).
	Identity Identity
	// Pool sets the pool of a warm runtime's harness processes (ADR 0004
	// §Pooling): its size, the cap per process, the lag threshold, the
	// recycle triggers, the bound on live processes and a warm start. Its
	// zero value is one process with no cap, which starts on the first
	// step, or in Open to read a host plugin's declaration. A fresh
	// runtime, which starts a process for each step, and host mode, whose
	// one process is the host, refuse a Pool that is not zero.
	Pool PoolOptions
	// Limits are the limits that the runtime's runs share (ADR 0004
	// §Pooling); the zero value sets none. A run's own are
	// RunOptions.Limits.
	Limits RuntimeLimits
	// ForeignWindmillOrigins are the origins of real Windmill instances
	// that steps call through their own client, such as
	// "https://windmill.example.com" (ADR 0007, async dispatch).
	// windmill-lite's job ids name no job there. So on a step's request
	// to one of these origins under /api/w/{workspace}/jobs/run/, where
	// the stock clients dispatch a script or a flow, the harness's fetch
	// view removes each parent_job and root_job query parameter whose
	// value is one of the invocation's own job ids: its WM_JOB_ID or
	// WM_ROOT_FLOW_JOB_ID as the engine set them, the values that the stock
	// clients send. Every other part of the request stays as it was, a link
	// whose value is neither of the two included. A request
	// to another origin, or one that the fetch view does not see, from a
	// child process or a socket that the step opens, keeps its links.
	// Each value is an http or https origin. Open refuses one with user
	// information, a query, a fragment or a path other than "/", or whose
	// host the harness's URL parser refuses or reads as another (an IPv4
	// address it reads as the WHATWG URL Standard does), naming its
	// position, never the value. A host outside ASCII goes to the harness
	// whole, which maps it as that parser does, and leaves out one the
	// parser refuses, since no request can go to it. Empty, the default,
	// names none. In host mode they apply to the host's steps.
	ForeignWindmillOrigins []string
	// ResultPollsForAllJobs makes a step's result polls (getResultMaybe
	// and getResult, which waitJob uses) answer for every job of a live
	// run that its job read answers for, as Windmill answers them: a
	// completed job with its success and its whole result in jsonb's text
	// output, a job still running with the unfinished answer. Of the jobs
	// that no step dispatched, one that the job read does not serve, such
	// as a canceled job, and one of a run that has ended, whose record
	// windmill-lite does not keep, still answer 501; a dispatched run's
	// polls keep the dispatcher's answers. Off, the default, the polls
	// answer only for the runs that steps dispatched, and a job of the
	// runtime's that no step dispatched answers 501. In host mode it
	// applies to the host's steps.
	ResultPollsForAllJobs bool
	// RemoteWindmill, when set, is a real Windmill on which the runtime
	// starts the jobs that steps dispatch to targets outside the bundle
	// (ADR 0007, remote dispatch). The bundle decides first: a root of the
	// bundle always runs in the runtime. A target that is not one goes to
	// the real Windmill when one of RemoteWindmill.DispatchTargets matches
	// it, and keeps the 501 of a target not in the bundle otherwise.
	//
	// The runtime sends the request with RemoteWindmill.Token, which no
	// step sees, removes from it the step's own job ids, which name no job
	// there, and passes Windmill's answer to the step unchanged: a job id,
	// or Windmill's own error. It sends each request at most once. A
	// request that was never sent answers 503, and one that may have been
	// sent without a whole answer 504, outcome unknown; an answer that holds
	// the token, or that a step's reply cannot carry, 502. A flow run
	// reports MayHaveMutated once a request may have been sent, and a
	// script run Started. The job reads and result polls of a job that the
	// runtime started there, which it remembers for the latest 4,096 of each
	// workspace scope, go to the same Windmill. A job dispatched without a
	// link left is a root of its own there, and the runtime never cancels
	// it, a deviation (D25 of ADR 0001) that each flow run's trace lists.
	//
	// With RemoteWindmill.Reads, the runtime also reads there each
	// resource and variable that no local source holds (ADR 0007, remote
	// reads), and the bundle's own resources and variables are not read at
	// all. The local sources answer first: a run's own providers, the host
	// plugin, Options.Resources and Options.Variables, and, for a resource,
	// the resource store's entries that steps wrote, in every run: a flow
	// run, a script run and a run that a step dispatches locally. Each run
	// keeps one successful record lookup of each path there, found or
	// missing, a deviation (D26 of ADR 0001) that each flow run's trace
	// lists. A run masks the secret values that it read there, as it masks
	// the secret HarnessEnv entries. Writes stay local.
	// RemoteWindmill.Guard can restrict these reads and require a
	// validated remote version for reads and starts. Jobs the dispatcher
	// remembers can still be polled after a failed version check.
	//
	// Open refuses, naming the field and never a value: a URL that is not
	// http or https, or that has user information, a query or a fragment;
	// an empty token, or one with a control character; neither a target
	// pattern nor reads, or a pattern that RemoteWindmill.DispatchTargets
	// refuses, or that names a root of the bundle as a whole path; a
	// negative timeout. In host mode it applies to the host's steps. nil,
	// the default, sends nothing to a real Windmill.
	RemoteWindmill *RemoteWindmill
	// HarnessEnv are environment variables, by name, that every harness
	// process the runtime spawns starts with, beside its base environment
	// (the base variables of a Bun job, and BASE_URL): a host's settings
	// and secrets, which step code and a host plugin read as process
	// variables. A step reads its invocation's own variables first: the
	// reserved WM_* variables, its script's own envs and what a plugin's
	// invocationEnv sets. A native step reads none of them: its
	// process.env is built from its base URLs and its invocation's own
	// variables, never from the process environment. The engine masks the
	// value of a Secret entry in the text it passes on (EnvValue).
	//
	// A ProcessOnly entry is the process's alone: code outside every
	// invocation reads it, such as a host plugin and a host-provided
	// module's copy as they load, and every invocation's view of the
	// environment hides it, unless the invocation has a value of its own
	// for the name (EnvValue).
	//
	// Open refuses, naming the entry and never a value: a name that starts
	// with WM_ (the reserved variables, set for each invocation); BASE_URL
	// and BASE_INTERNAL_URL (the platform facade's origin); a name of the
	// base environment (PATH, HOME, TZ, FORCE_COLOR, DO_NOT_TRACK,
	// BUN_INSTALL_CACHE_DIR, BUN_RUNTIME_TRANSPILER_CACHE_PATH, NODE_PATH),
	// which takes its values from the engine's own environment; an empty
	// name, a name with "=" or a NUL byte, and a value with a NUL byte; an
	// entry with both Value and ValueEnv, and one whose ValueEnv is not
	// set. A ProcessOnly entry may have a name that starts with WM_, and
	// BASE_INTERNAL_URL; the rest holds for it. A fresh runtime's processes
	// take them too. Host mode, which spawns no harness process, refuses
	// them, a ProcessOnly entry too. Empty, the default, adds none.
	HarnessEnv map[string]EnvValue
	// HarnessHelloTimeout bounds how long the engine waits for the hello of
	// each harness process that it spawns, from the process's start. The
	// harness says hello once it has loaded the bundle's copies of its
	// host-provided modules and the host plugin, so a bundle whose modules
	// take long to load, such as many large ones on a busy machine, needs
	// a longer bound. A process whose hello does not come in time is
	// killed, and its start fails with an error that names this setting.
	// It bounds every process that the runtime spawns: the pool's, a fresh
	// runtime's process for each step, and each replacement. Zero means
	// DefaultHarnessHelloTimeout. Open refuses a negative value, and host
	// mode, which spawns no harness process, refuses one that is not zero.
	HarnessHelloTimeout time.Duration
	// Part selects the part of a bundle with parts (ADR 0014) that the
	// runtime opens: the part's roots are the runtime's roots, its provided
	// sites, host-provided modules and part of the bundle's host plugin
	// are the runtime's, and a run of a root of another part is refused as
	// a path that names no root. A bundle with parts needs a part; Open
	// refuses a bundle with parts and no Part, a Part that the bundle does
	// not have, and a Part for a bundle without parts, with an ErrPart
	// error that names the bundle's parts. Empty, the default, selects no
	// part.
	Part string
	// Host, when set, opens the runtime in host mode (ADR 0004 host mode,
	// ADR 0009): its steps run in the host process that started it, which
	// submits the runs. The bundle must then be a directory, which the
	// host loads too; steps run warm (ADR 0006), so ModuleState may only
	// be warm; HarnessRuntime and Bun are not used, since the host is the
	// harness. Open completes the handshake with the host before it
	// returns, and refuses the host, with the reason, when it fails.
	Host *Host
}

// DefaultHarnessHelloTimeout is how long the engine waits for a spawned
// harness process's hello unless Options.HarnessHelloTimeout says
// otherwise.
const DefaultHarnessHelloTimeout = harness.DefaultHandshakeTimeout

// harnessHelloSetting is the name that the error of a spawned process
// whose hello does not come in time gives the setting that raises the
// bound.
const harnessHelloSetting = "Options.HarnessHelloTimeout"

// harnessHelloTimeout is the bound on the hello of each harness process
// that a runtime opened with opts spawns.
func harnessHelloTimeout(opts Options) time.Duration {
	if opts.HarnessHelloTimeout == 0 {
		return DefaultHarnessHelloTimeout
	}
	return opts.HarnessHelloTimeout
}

// EnvValue is the value of an environment variable of the runtime's
// harness processes (Options.HarnessEnv): Value, or, when ValueEnv is set,
// the value of the variable of that name in the engine's own environment,
// which Open reads once, however many entries name it. Value is then empty.
//
// Secret marks a secret. The engine then replaces each occurrence of the
// value with "[secret]", also quoted or percent-encoded, in what it passes
// on besides the host's data in a run's requested result (Result.Result):
// the harness processes' output lines, which go to Diagnostics and into
// the errors that quote them, a run's warnings, its latched error and the
// errors of the host plugin, the errors in a requested result where its
// trace places them, the trace's copies of step arguments, results, late
// output and platform calls, and the trace and records that hooks get. A host's result cache
// (Options.Results) stores no step result that holds one. Steps and hooks
// get their inputs and answers as written.
//
// ProcessOnly makes the variable the harness process's alone. Code outside
// every invocation reads it: a host plugin, a host-provided module's copy
// that the bundle registers when the process starts, and what either runs
// outside a run's steps, such as a plugin's hooks other than an around
// wrapper, which runs inside its step's invocation. Each invocation's view
// of the environment hides it, on every path that the view covers: a read,
// a test of its presence, an enumeration, and the environment of a child
// process or a worker that the invocation starts without one of its own. A
// name that the invocation sets itself, such as the engine's WM_TOKEN and
// WM_WORKSPACE for every invocation, reads as the invocation's value. Code
// that runs outside every invocation can still read it, and so can a step
// that reads the process's environment by another way than the view, such
// as /proc/self/environ on Linux. Such an entry may also be named
// BASE_INTERNAL_URL or start with WM_ (Options.HarnessEnv): a host-provided
// module that wraps a platform client reads its load-time configuration
// from them, and reaches the real platform, while each step's own client
// keeps the platform facade. With such an entry, every harness process
// starts with --process-only, and the engine refuses one whose hello does
// not offer the process_only capability: a harness runtime of an earlier
// release, which a bundle may be built with, would hide nothing. Open
// fails with the refusal when it starts a harness process, as for a host
// plugin's declaration, and so does each run that such a process would
// serve.
type EnvValue struct {
	Value       string
	ValueEnv    string
	Secret      bool
	ProcessOnly bool
}

// lookupEnv reads a variable of the engine's environment for a ValueEnv
// reference. Tests replace it.
var lookupEnv = os.LookupEnv

// harnessEnv returns the entries of env as NAME=value, sorted by name, with
// the values of the secret entries and the names of the process-only ones,
// sorted, or the error that refuses one. Each variable that a ValueEnv
// names is read once, however many entries name it, so they all get one
// value. The error names the entry, never a value.
func harnessEnv(env map[string]EnvValue) (entries, secrets, processOnly []string, err error) {
	// A refusal masks the secret values known when it comes: every literal
	// one, and each that a reference gave before it.
	// A reference that a secret entry names is a secret however an entry
	// first reads it: its value joins known on that first read.
	known := []string{}
	secretRefs := map[string]bool{}
	for _, v := range env {
		if v.Secret && v.Value != "" {
			known = append(known, v.Value)
		}
		if v.Secret && v.ValueEnv != "" {
			secretRefs[v.ValueEnv] = true
		}
	}
	defer func() {
		if err != nil {
			err = harness.NewSecrets(known).MaskErr(err)
		}
	}()
	read := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		v := env[name]
		value := v.Value
		if v.ValueEnv != "" {
			if v.Value != "" {
				return nil, nil, nil, fmt.Errorf("wl: Options.HarnessEnv[%q]: Value and ValueEnv are exclusive", name)
			}
			var ok bool
			if value, ok = read[v.ValueEnv]; !ok {
				if value, ok = lookupEnv(v.ValueEnv); !ok {
					return nil, nil, nil, fmt.Errorf("wl: Options.HarnessEnv[%q].ValueEnv: the environment variable %q is not set", name, v.ValueEnv)
				}
				read[v.ValueEnv] = value
				if secretRefs[v.ValueEnv] {
					known = append(known, value)
				}
			}
		}
		check := harness.CheckEnv
		if v.ProcessOnly {
			check = harness.CheckProcessOnlyEnv
		}
		if err := check(name, value); err != nil {
			return nil, nil, nil, fmt.Errorf("wl: Options.HarnessEnv[%q]: %w", name, err)
		}
		entries = append(entries, name+"="+value)
		if v.Secret {
			secrets = append(secrets, value)
		}
		if v.ProcessOnly {
			processOnly = append(processOnly, name)
		}
	}
	return entries, secrets, processOnly, nil
}

// RuntimeLimits are the limits that a runtime's runs share (ADR 0004
// §Pooling). A zero field sets no limit; Open refuses a negative one.
type RuntimeLimits struct {
	// Bytes is a total of bytes that every run's reservations share: a
	// step's wl.reserve(bytes) must fit both its run's byte budget
	// (RunLimits.Bytes), when it has one, and this total, wherever the
	// step runs. Runs that steps dispatch share it too.
	Bytes int64
}

// PoolOptions set the pool of a warm runtime's harness processes (ADR 0004
// §Pooling). The zero value of each field is its default.
type PoolOptions struct {
	// Min is how many processes the pool keeps serving, and Max how many
	// may serve; zero means one each. A process that is tainted (an
	// abandoned step of its own still runs), or that leaves for a recycle
	// trigger, does not count toward Max.
	Min, Max int
	// Cap bounds the steps in flight in each process; zero means no cap.
	// A cap is one of the named deviations of ADR 0001: steps that wait
	// on each other can then wait until their timeout. So the trace that
	// Run returns for each flow run lists it, as "D15".
	Cap int
	// LagThreshold is the event-loop lag past which a process counts as
	// busy with a CPU-bound step: new steps go to another process, which
	// the pool starts if it is below Max. Zero means 250 ms; a negative
	// value turns lag routing off.
	LagThreshold time.Duration
	// RecycleTimeout bounds the drain of a process that leaves the pool,
	// after its last step in flight, before it is killed; zero means 5 s.
	RecycleTimeout time.Duration
	// Recycle are the triggers that replace a process that is still
	// serving; zero values turn them off.
	Recycle RecycleTriggers
	// MaxLive bounds the processes alive at once, each counted from its
	// start until its exit: serving, starting, tainted, leaving or
	// draining. Zero means no bound. Open refuses a bound below Max.
	MaxLive int
	// WarmStart makes Open start Min processes, and return once Min
	// serve, their handshakes done, instead of starting them on the first
	// step. A bundle with no step has no pool, so nothing starts.
	WarmStart bool
	// PinRuns pins every run of the runtime, those that steps dispatch
	// included, as RunOptions.Pin pins one.
	PinRuns bool
}

// RecycleTriggers say when the pool replaces a process that is still
// serving. A process trips a trigger when its heartbeats report a resident
// set of RSS bytes or more Samples times in a row, once it has run steps
// of more than Modules distinct scripts, whose modules it keeps loaded,
// when a host plugin hook of an ended run has held that run unsettled for
// UnsettledRun, or when its host plugin reports a resource held for
// HeldAge after its run ended.
// It then takes no new steps, a replacement starts beside it outside Max,
// and it leaves once no step is in flight in it and the runs pinned to it
// have ended. One process leaves for a trigger at a time; another that
// trips meanwhile keeps serving until the first has exited. A threshold is
// sampled at each heartbeat and does not cap.
type RecycleTriggers struct {
	// RSS is the resident set size, in bytes, that trips the trigger; zero
	// turns it off.
	RSS int64
	// Samples is how many heartbeats in a row must reach RSS; zero means 2.
	Samples int
	// Modules is how many distinct scripts a process may run; the first
	// step of one more still runs there. Zero turns it off.
	Modules int
	// UnsettledRun is how long after a run has ended a host plugin hook of
	// that run, which the runtime stopped waiting for, may still run in a
	// process and hold the run unsettled. While the run runs, the hook does
	// not count, and neither does onRunSettled, whose run has settled.
	// Zero turns it off.
	UnsettledRun time.Duration
	// HeldAge is the age, which the host plugin reports at each heartbeat
	// (heldAge in harnesses/bun/README.md "Host plugins"), of the oldest
	// resource it still holds after that resource's run ended, that trips
	// the trigger. A plugin that reports nothing never trips it. Zero turns
	// it off.
	HeldAge time.Duration
}

// harnessConfig is the pool's configuration in internal/harness, without
// its key and process template.
func (o PoolOptions) harnessConfig() harness.PoolConfig {
	return harness.PoolConfig{
		Min: o.Min, Max: o.Max, Cap: o.Cap, LagThreshold: o.LagThreshold, RecycleTimeout: o.RecycleTimeout, MaxLive: o.MaxLive,
		Recycle: harness.RecycleTriggers{
			RSS: o.Recycle.RSS, Samples: o.Recycle.Samples, Modules: o.Recycle.Modules,
			UnsettledRun: o.Recycle.UnsettledRun, HeldAge: o.Recycle.HeldAge,
		},
	}
}

// Resource is a resource: its resource type, and its value as JSON, whose
// $var: and $res: references are resolved when it is read (WA-12). A host
// provides resources as Resource (Options.Resources, RunPlatform), and a
// ResourceStore keeps the entries steps write as Resource.
type Resource = platform.Resource

// Variable is a variable the host provides. A secret's Value is its
// plaintext, unless Ciphertext says it is Windmill ciphertext under the
// workspace key, which windmill-lite never decrypts (JE-43): reading it
// then fails as Windmill fails a secret it cannot decrypt (WA-11).
type Variable struct {
	Value      string
	Secret     bool
	Ciphertext bool
}

// ResourceStore is the store of the resources that steps write (WA-13): the
// interface every store implements, memory or a host's own, whose contract
// its doc comment states and the contract suite wl/storetest checks.
type ResourceStore = platform.ResourceStore

// MemoryResourceStore is the resource store that keeps its entries in
// memory, the default (deviation D24 of ADR 0001).
type MemoryResourceStore = platform.MemoryResourceStore

// NewMemoryResourceStore returns an empty memory store, which a host can
// pass as Options.ResourceStore to several runtimes so that they share it.
func NewMemoryResourceStore() *MemoryResourceStore { return platform.NewMemoryResourceStore() }

// ResultCache is a store of cached job results (ADR 0007): the engine
// computes the keys, the expiries and the bytes it stores, and a store
// keeps opaque bytes until their expiry, compared with the time a Get is
// given, never its own clock.
type ResultCache = platform.ResultCache

// ErrUnsupported marks a bundle that uses a feature the engine does not
// run; the error names the feature.
var ErrUnsupported = engine.ErrUnsupported

// ErrEngineVersion marks a bundle that another engine version built.
var ErrEngineVersion = errors.New("wl: the bundle was built by another engine version")

// ErrPart marks Open's refusal of Options.Part (ADR 0014): a bundle with
// parts and no part selected, a part that the bundle does not have, or a
// part selected for a bundle without parts. The error names the bundle's
// parts. errors.Is reports it.
var ErrPart = bundle.ErrPart

// ErrClosed is Run's error once Close has begun.
var ErrClosed = errors.New("wl: the runtime is closed")

// Identity is a job identity (ADR 0007, job identity): what a job's
// environment carries of its instance and user rather than of its run.
// Each field names the job variable it sets. Its JSON form, which host
// mode's run frame and `windmill-lite host -identity` take, uses the
// field names in snake case (DecodeIdentity).
type Identity struct {
	// Workspace is WM_WORKSPACE and WM_ROOT_WORKSPACE. A job is in its
	// run's workspace: the facade finds the jobs of another workspace's
	// runs as unknown ids, and keys the resource store's entries under it.
	Workspace string `json:"workspace,omitempty"`
	// Username is WM_USERNAME; Email is WM_EMAIL and WM_END_USER_EMAIL.
	Username string `json:"username,omitempty"`
	Email    string `json:"email,omitempty"`
	// PermissionedAs is WM_PERMISSIONED_AS, u/<user> or g/<group>; empty
	// means u/<Username>.
	PermissionedAs string `json:"permissioned_as,omitempty"`
	// BaseURL is WM_BASE_URL, the instance's public URL, which the stock
	// client uses for the links it builds, never for its calls.
	BaseURL string `json:"base_url,omitempty"`
	// WorkerGroup is WM_WORKER_GROUP.
	WorkerGroup string `json:"worker_group,omitempty"`
}

// DecodeIdentity decodes an identity from its JSON form: exactly one JSON
// object, and nothing after it but white space, whose keys are workspace,
// username, email, permissioned_as, base_url and worker_group, spelled
// exactly so, each optional and each a string. Another key (a spelling in
// another case included), a value that is not a string (null included),
// a text that is not an object (null included) and a second value are
// errors.
func DecodeIdentity(data []byte) (Identity, error) {
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&fields); err != nil {
		return Identity{}, fmt.Errorf("wl: identity: %w", err)
	}
	if fields == nil {
		return Identity{}, errors.New("wl: identity: not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return Identity{}, errors.New("wl: identity: more than one JSON value")
	}
	var id Identity
	dst := map[string]*string{
		"workspace": &id.Workspace, "username": &id.Username, "email": &id.Email,
		"permissioned_as": &id.PermissionedAs, "base_url": &id.BaseURL, "worker_group": &id.WorkerGroup,
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		p, ok := dst[k]
		if !ok {
			return Identity{}, fmt.Errorf("wl: identity: unknown field %q", k)
		}
		v := bytes.TrimSpace(fields[k])
		if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, p) != nil {
			return Identity{}, fmt.Errorf("wl: identity: field %q is not a string", k)
		}
	}
	return id, nil
}

// host is the identity as the engine's host configuration.
func (i Identity) host() platform.Host {
	return platform.Host{Workspace: i.Workspace, Username: i.Username, Email: i.Email, PermissionedAs: i.PermissionedAs, BaseURL: i.BaseURL, WorkerGroup: i.WorkerGroup}
}

// closing is the cause Close cancels the runs in flight with (FX-38), which
// gives them the cause CauseClosing.
var closing = engine.Closing

// Runtime is an opened bundle. It is safe for concurrent use.
type Runtime struct {
	dir       string // the bundle directory
	data      string // the data directory
	ownData   bool
	extracted string // the directory an archive was extracted into, if any
	digest    string
	manifest  *bundle.Manifest
	state     engine.ModuleState
	version   string
	eng       *engine.Engine
	js        *quickjs.Engine
	fac       *facade.Facade
	pool      *harness.Pool

	// poolFailure is the function that each failed start of a pool
	// process is reported to (wlext.OnPoolStartFailure); nil while none is
	// set.
	poolFailure atomic.Pointer[func(error)]

	// part is Options.Part, the part of a bundle with parts that the
	// runtime opened (ADR 0014), and partEntry its manifest entry; ""
	// and nil for a bundle without parts. pluginPart is the part of the
	// bundle's plugin that its processes load, "" for none.
	part       string
	partEntry  *bundle.PartEntry
	pluginPart string

	host      *harness.Process // host mode's connection (Options.Host)
	hostProc  atomic.Pointer[harness.Process]
	exec      *recorder
	prog      *ir.Program
	store     *platform.Store
	services  *platform.Services
	dispatch  *engine.Dispatcher
	readCache bool     // Options.ReadCache
	identity  Identity // Options.Identity
	capped    bool     // Options.Pool.Cap is set: each flow run's trace lists "D15"
	pinRuns   bool     // Options.Pool.PinRuns
	// byteTotal is Options.Limits.Bytes, nil for none.
	byteTotal *engine.ByteTotal
	// foreign is Options.ForeignWindmillOrigins as the welcomes carry
	// them (foreignOrigins).
	foreign []string
	// remote is the remote dispatcher of Options.RemoteWindmill, nil
	// without it: each flow run's trace then lists D25.
	remote        *remote.Dispatcher
	remoteFailure chan error
	// harnessEnv is Options.HarnessEnv as its processes' NAME=value
	// entries (harnessEnv), nil for none, harnessSecrets the values of its
	// secret entries, which secrets masks (nil for none), and
	// harnessProcessOnly the names of its process-only entries, sorted,
	// which every welcome names (nil for none).
	harnessEnv         []string
	harnessSecrets     []string
	harnessProcessOnly []string
	secrets            *harness.Secrets
	// secretValues are the values that secrets masks: the secret entries'
	// and the remote token, to which a run adds its own (runSecrets).
	secretValues []string
	// memoryStore says that the runtime's resource store keeps its entries
	// in memory, which its runs' traces list as D24.
	memoryStore bool
	// ownStore is the resource store that Open made, which Close releases;
	// nil when the host gave one, which is the host's to keep.
	ownStore *platform.MemoryResourceStore

	// plugin is the host plugin, once its harness declared it;
	// providers are the Go host's and the plugin's named providers, and
	// goProviders the Go host's alone.
	plugin      atomic.Pointer[plugin]
	providers   atomic.Pointer[map[string]Provider]
	goProviders map[string]Provider

	// pluginTimeout and pluginDiag are Options.PluginTimeout and the
	// diagnostic line function of Options.Diagnostics, which a run's hooks
	// on a host's connection use (internal/wlext).
	pluginTimeout time.Duration
	pluginDiag    func(string)

	// mu guards closed: once Close begins, Run admits no run. active counts
	// the runs admitted, which stop's cancellation ends.
	mu         sync.Mutex
	closed     bool
	active     sync.WaitGroup
	stop       context.Context
	cancelStop context.CancelCauseFunc
	closeOnce  sync.Once
	closeErr   error
}

// admit admits a run unless Close has begun; an admitted run calls
// active.Done when it ends.
func (rt *Runtime) admit() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closed {
		return false
	}
	rt.active.Add(1)
	return true
}

// version is set at link time with
// -ldflags "-X github.com/invakid404/windmill-lite/wl.version=<version>".
var version string

// modulePath is this module's import path.
const modulePath = "github.com/invakid404/windmill-lite"

// Version is the engine's version: the one set at link time, else the
// version of this module in the program's build information (the main
// module's, or a dependency's in a host's program), else "(devel)".
func Version() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Path == modulePath && info.Main.Version != "" {
			return info.Main.Version
		}
		for _, d := range info.Deps {
			if d.Path == modulePath && d.Version != "" {
				return d.Version
			}
		}
	}
	return "(devel)"
}

// Open opens a bundle, a directory or a .wlb archive (ADR 0009, ADR 0010):
// it verifies every file against the manifest (and opts.Digest), checks
// that the runtime's engine version built it and, when it has steps, that
// opts.HarnessRuntime is the harness runtime it was built for, reads the
// compiled program and data/, and opens the engine. An archive is
// extracted into the data directory first. Harness processes start on
// the first step (a fresh runtime starts one per step), and a bundle with
// no step starts none. In a warm runtime, Open starts them earlier in two
// cases: a host plugin (Options.Plugin) makes it start the pool's minimum
// and wait for the first, to read the plugin's declaration, and a warm
// start (Options.Pool.WarmStart) makes it wait until the minimum serve.
//
// The runtime owns its platform services (ADR 0007): the bundle's
// resources and variables with the host's, which a step can update through
// the job API (WA-11), the job registry and flow user state, an object
// store under the data directory, and the default dispatcher over the
// bundle's program. The facade serves them to its steps.
func Open(path string, opts Options) (_ *Runtime, err error) {
	rt := &Runtime{version: opts.EngineVersion, readCache: opts.ReadCache, identity: opts.Identity, capped: opts.Pool.Cap > 0, pinRuns: opts.Pool.PinRuns}
	if opts.Diagnostics != nil && opts.Pool != (PoolOptions{}) {
		// The harness processes, the pool and the host plugin's calls write
		// to it from goroutines of their own, and the pool settings let
		// several processes live at once. Without them the writer is called
		// as it always has been.
		opts.Diagnostics = &lockedWriter{w: opts.Diagnostics}
	}
	rt.stop, rt.cancelStop = context.WithCancelCause(context.Background())
	if rt.version == "" {
		rt.version = Version()
	}
	attached := false // the handshake with the host was made, or tried
	defer func() {
		if err != nil {
			// The error can quote what a harness process was started with or
			// wrote, after words of its own: masked as a whole.
			err = maskError(rt.secrets, err)
			if opts.Host != nil && opts.Host.Conn != nil && !attached {
				// The host greets an engine that cannot serve it: it is
				// told why.
				refuseHost(opts.Host, rt.version, opts.Diagnostics, err)
			}
			rt.Close()
		}
	}()
	if opts.Host != nil {
		if opts.Host.Conn == nil || opts.Host.Workdir == "" {
			return nil, errors.New("wl: host mode needs Host.Conn and Host.Workdir")
		}
		// Refused before any check that quotes an option, which a secret
		// entry's value could be part of.
		if len(opts.HarnessEnv) > 0 {
			return nil, errors.New("wl: host mode spawns no harness process, since the host is its one harness process: Options.HarnessEnv must be empty")
		}
		if opts.ModuleState != "" && opts.ModuleState != ModuleStateWarm {
			return nil, fmt.Errorf("wl: host mode runs warm (ADR 0006), not %s", opts.ModuleState)
		}
		if opts.Pool != (PoolOptions{}) {
			return nil, errors.New("wl: host mode has no harness pool, since the host is its one harness process: Options.Pool must be zero")
		}
		if opts.HarnessHelloTimeout != 0 {
			return nil, errors.New("wl: host mode spawns no harness process, since the host is its one harness process: Options.HarnessHelloTimeout must be zero")
		}
	}
	if opts.HarnessHelloTimeout < 0 {
		return nil, fmt.Errorf("wl: Options.HarnessHelloTimeout is %s: a bound is not negative", opts.HarnessHelloTimeout)
	}
	if rt.foreign, err = foreignOrigins(opts.ForeignWindmillOrigins); err != nil {
		return nil, err
	}
	var remoteConfig *remote.Config
	if opts.RemoteWindmill != nil {
		c, err := checkRemote(opts.RemoteWindmill, opts.Identity.Workspace)
		if err != nil {
			return nil, err
		}
		remoteConfig = &c
	}
	// Its refusal masks the secret values known when it comes; every later
	// error is masked by the deferred masking above.
	if rt.harnessEnv, rt.harnessSecrets, rt.harnessProcessOnly, err = harnessEnv(opts.HarnessEnv); err != nil {
		return nil, err
	}
	secrets := rt.harnessSecrets
	if remoteConfig != nil {
		// The token is masked wherever the runtime passes text on, as a
		// secret entry's value is, should any text ever hold it.
		secrets = append(slices.Clone(secrets), remoteConfig.Token)
	}
	rt.secretValues, rt.secrets = secrets, harness.NewSecrets(secrets)
	// Harness processes run in directories of their own, so every path
	// they see is absolute.
	if path, err = filepath.Abs(path); err != nil {
		return nil, err
	}
	if opts.DataDir != "" {
		if opts.DataDir, err = filepath.Abs(opts.DataDir); err != nil {
			return nil, err
		}
	}
	if rt.data = opts.DataDir; rt.data == "" {
		if rt.data, err = os.MkdirTemp("", "wl-"); err != nil {
			return nil, err
		}
		rt.ownData = true
	} else if err := os.MkdirAll(rt.data, 0o755); err != nil {
		return nil, err
	}

	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var v *bundle.Verification
	if fi.IsDir() {
		rt.dir = path
		v, err = bundle.Verify(path, bundle.VerifyOptions{Digest: opts.Digest})
	} else if opts.Host != nil {
		return nil, fmt.Errorf("wl: host mode opens a bundle directory, which the host loads too, not the archive %s", path)
	} else {
		// Each runtime extracts into a directory of its own, which Close
		// removes, so a data directory a host keeps (its object store)
		// opens again, however the last open ended.
		if rt.extracted, err = os.MkdirTemp(rt.data, "bundle-"); err != nil {
			return nil, err
		}
		if err := os.Chmod(rt.extracted, 0o755); err != nil {
			return nil, err
		}
		rt.dir = rt.extracted
		v, err = bundle.Extract(path, rt.dir, bundle.VerifyOptions{Digest: opts.Digest})
	}
	if err != nil {
		return nil, err
	}
	rt.digest, rt.manifest = v.Digest, v.Manifest
	if got := rt.manifest.Engine.Version; got != rt.version {
		return nil, fmt.Errorf("%w: engine %s built it, and this runtime is %s", ErrEngineVersion, got, rt.version)
	}
	if rt.manifest.Parts != nil && opts.Host != nil && !opts.Host.Parts {
		return nil, errors.New("wl: the bundle has parts, and the host does not serve bundles with parts (Host.Parts, the host command's -host-parts): use a host SDK that does")
	}
	// The program of the part the host selects (ADR 0014), or of the
	// bundle without parts.
	file, part, err := rt.manifest.Program(opts.Part)
	if err != nil {
		return nil, fmt.Errorf("wl: Options.Part: %w", err)
	}
	rt.part = opts.Part
	bundlePlugin := rt.manifest.Plugin
	if part != nil {
		rt.partEntry = part
		if bundlePlugin != nil && part.PluginPart == "" {
			// The part uses no plugin, so its processes load none of the
			// bundle's.
			bundlePlugin = nil
		}
	}
	prog, err := readProgram(filepath.Join(rt.dir, filepath.FromSlash(file)))
	if err != nil {
		return nil, err
	}
	// The program of a part is that part's: another part's program, under
	// its digest, verifies too.
	if err := rt.manifest.CheckProgram(opts.Part, prog); err != nil {
		return nil, fmt.Errorf("wl: %w", err)
	}
	rt.prog = prog
	if opts.Plugin != "" && opts.Host == nil {
		// One absolute path, clean, which the check below reads and the
		// harness loads, whatever the working directory becomes.
		abs, err := filepath.Abs(opts.Plugin)
		if err != nil {
			return nil, fmt.Errorf("wl: Options.Plugin: %w", err)
		}
		opts.Plugin = abs
	}
	if part != nil && part.PluginPart == "" && rt.manifest.Plugin != nil && opts.Plugin != "" && opts.Host == nil {
		// The part uses none of the bundle's plugin, so its processes never
		// load that module, under any path: its top level would run before
		// the plugin of parts is refused.
		if err := notBundlePlugin(opts.Plugin, rt.dir, rt.manifest, opts.Part); err != nil {
			return nil, err
		}
	}
	if remoteConfig != nil {
		if err := checkRemoteRoots(*remoteConfig, prog); err != nil {
			return nil, err
		}
	}
	rt.goProviders = maps.Clone(opts.Providers)
	rt.pluginTimeout, rt.pluginDiag = opts.PluginTimeout, rt.diagLine(opts.Diagnostics)
	providers := maps.Clone(opts.Providers)
	rt.providers.Store(&providers)
	switch {
	case opts.Plugin != "" && opts.Host != nil:
		return nil, errors.New("wl: in host mode the host plugin is the host's, not Options.Plugin")
	case opts.Host == nil && bundlePlugin != nil:
		// The bundle's own host plugin (ADR 0004, host plugins) loads as
		// the module that Options.Plugin names does, and a runtime given
		// both refuses to open. In host mode the plugin is the host's: the
		// Bun host SDK loads the bundle's. Of a bundle with parts, the
		// processes take the part of it that the selected part uses.
		if opts.Plugin != "" {
			if part != nil {
				return nil, fmt.Errorf("wl: the part %s uses the bundle's own host plugin, %s, and Options.Plugin names another; give one of them", opts.Part, bundlePlugin.Key)
			}
			return nil, fmt.Errorf("wl: the bundle has its own host plugin, %s, and Options.Plugin names another; give one of them", bundlePlugin.Key)
		}
		opts.Plugin = filepath.Join(rt.dir, filepath.FromSlash(bundlePlugin.File))
		if part != nil {
			rt.pluginPart = part.PluginPart
		}
	case opts.Plugin == "" && opts.Host == nil:
		// A plugin's providers count too, once it has declared them.
		if err := checkProviders(prog, opts.Providers); err != nil {
			return nil, err
		}
	}
	rt.state = rt.manifest.ModuleState
	if opts.ModuleState != "" {
		rt.state = engine.ModuleState(opts.ModuleState)
	}
	if opts.Host != nil {
		// Steps run in the host, which keeps their modules (ADR 0006).
		rt.state = engine.ModuleStateWarm
	}
	if rt.state != engine.ModuleStateWarm && rt.state != engine.ModuleStateFresh {
		return nil, fmt.Errorf("wl: module state %q is neither warm nor fresh", rt.state)
	}
	if opts.Plugin != "" && rt.state == engine.ModuleStateFresh {
		return nil, errors.New("wl: a host plugin needs warm harness processes: a fresh process lives for one step (Options.Plugin or the bundle's plugin)")
	}
	switch {
	case opts.Limits.Bytes < 0:
		return nil, fmt.Errorf("wl: Options.Limits.Bytes is %d: a total is not negative", opts.Limits.Bytes)
	case opts.Limits.Bytes > 0:
		rt.byteTotal = engine.NewByteTotal(opts.Limits.Bytes)
	}
	if opts.Pool != (PoolOptions{}) {
		if rt.state == engine.ModuleStateFresh {
			return nil, errors.New("wl: a fresh runtime starts a harness process for each step and has no pool to set: Options.Pool must be zero")
		}
		if err := opts.Pool.harnessConfig().CheckSettings(); err != nil {
			return nil, fmt.Errorf("wl: Options.Pool: %w", err)
		}
	}

	store := platform.NewStore()
	if remoteConfig == nil || !remoteConfig.Reads {
		// With remote reads, the real Windmill answers for the bundle's
		// copy of the sync folder's resources and variables.
		if store, err = platform.LoadData(os.DirFS(rt.dir)); err != nil {
			return nil, err
		}
	}
	for p, r := range opts.Resources {
		if err := store.SetResource(p, platform.Resource{Type: r.Type, Value: r.Value}); err != nil {
			return nil, err
		}
	}
	for p, v := range opts.Variables {
		store.SetVariable(p, platform.Variable{Value: v.Value, IsSecret: v.Secret, Encrypted: v.Ciphertext})
	}
	objects, err := platform.NewDirObjects(filepath.Join(rt.data, "objects"))
	if err != nil {
		return nil, err
	}
	rt.store = store
	resourceStore := opts.ResourceStore
	if resourceStore == nil {
		rt.ownStore = platform.NewMemoryResourceStore()
		resourceStore = rt.ownStore
	}
	_, rt.memoryStore = resourceStore.(*platform.MemoryResourceStore)
	results := opts.Results
	if results != nil && rt.secrets != nil {
		// A result that holds a secret stays out of a cache that other
		// runtimes, with other secrets or none, may read.
		results = secretResults{ResultCache: results, secrets: rt.secrets}
	}
	rt.services = &platform.Services{Resources: store, Variables: store, Objects: objects, Results: results, ResourceStore: resourceStore, Workspace: opts.Identity.Workspace}
	if remoteConfig != nil && remoteConfig.Guard != nil {
		if err := checkGuard(*remoteConfig, prog, rt.services); err != nil {
			return nil, err
		}
	}
	rt.exec = &recorder{runs: map[string]*callLog{}, invs: map[string]invocation{}}
	if rt.fac, err = facade.New(facade.Config{Platform: rt.services, Answered: rt.exec.answered, Recorded: rt.exec.released, ResultPollsForAllJobs: opts.ResultPollsForAllJobs}); err != nil {
		return nil, err
	}

	var inner engine.StepExecutor = noHarness{}
	switch {
	case opts.Host != nil:
		inner = hostExec{proc: &rt.hostProc}
	case len(prog.Scripts) > 0 || opts.Plugin != "":
		// A plugin runs in the harness processes, so a bundle with no
		// step but a plugin has them too.
		if rt.pool, err = rt.harness(opts); err != nil {
			return nil, err
		}
		inner = rt.pool
	}
	rt.exec.inner = rt.fac.Executor(inner)
	if rt.js, err = quickjs.New(quickjs.Options{Slots: opts.ExpressionSlots}); err != nil {
		return nil, err
	}
	if rt.eng, err = engine.New(engine.Config{Program: prog, Bundle: rt.digest, Part: rt.part, ModuleState: rt.state, SharedCode: rt.sharedCode(), Exec: rt.exec, JS: rt.js, Platform: rt.services, Provide: rt.provide, QuickJSOnly: opts.QuickJSOnly, RefuseComputedReferences: opts.RefuseComputedReferences, Host: opts.Identity.host(), RunServices: rt.dispatchedServices,
		Cacheable: cacheable, MaskDispatched: maskDispatched}); err != nil {
		return nil, err
	}
	// The default dispatcher runs the bundle's roots as runs of their own
	// through the facade, so their calls are attributed; it is in the
	// services before any run starts.
	rt.dispatch = engine.NewDispatcher(rt.eng, rt.fac.Executor(inner))
	// A run that a step dispatches is a run of the runtime too: it takes
	// the runtime's pinning and its byte total, with no limits of its own.
	rt.dispatch.SetRuns(func(ctx context.Context, id string) (context.Context, engine.RunLimits, func(), func(), error) {
		// Called before the dispatcher returns the run's id, so that a
		// pin is the run's before anyone can take the id.
		p, settled, ended, err := rt.pin(id, false, nil)
		if err != nil {
			return nil, engine.RunLimits{}, nil, nil, err
		}
		return harness.WithPin(ctx, p), engine.RunLimits{ByteTotal: rt.byteTotal}, ended, settled, nil
	})
	rt.services.Dispatcher = rt.dispatch
	if remoteConfig != nil {
		// The targets that the bundle refuses go to the real Windmill that
		// the host names, in the services before any run starts.
		rt.remote = remote.New(*remoteConfig)
		if remoteConfig.Guard != nil {
			statedVersion, err := rt.startVersionChecks(time.Minute, 5*time.Second)
			if err != nil {
				return nil, err
			}
			if statedVersion != "" {
				rt.diagLine(opts.Diagnostics)("The operator states Windmill's version as " + statedVersion + "; windmill-lite did not observe it.")
			}
		}
		rt.services.Remote = rt.remote
		if remoteConfig.Reads {
			// So are the reads that no local source answers; each run
			// reads through services of its own (ownServices).
			rt.services.RemoteReads = rt.remote
		}
	}
	if opts.Plugin != "" {
		if err := rt.loadPlugin(opts); err != nil {
			return nil, err
		}
	}
	if opts.Pool.WarmStart && rt.pool != nil {
		// Each start is bounded by the handshake's timeout.
		if err := rt.pool.Start(context.Background()); err != nil {
			return nil, fmt.Errorf("wl: the warm start of the harness pool: %w", err)
		}
	}
	if opts.Host != nil {
		attached = true
		if err := rt.attachHost(opts.Host, opts.Diagnostics, opts); err != nil {
			return nil, err
		}
	}
	return rt, nil
}

// servesParts checks, before any process of a bundle with parts starts,
// that the harness runtime serves parts: its capabilities.json, a JSON
// array of strings, lists "parts". A runtime of an earlier release has no
// such file. It would load every part's host-provided modules before its
// hello, which the handshake refuses only then.
func servesParts(runtimeDir string) error {
	var caps []string
	data, err := os.ReadFile(filepath.Join(runtimeDir, "capabilities.json"))
	if err == nil {
		err = json.Unmarshal(data, &caps)
	}
	if err != nil || !slices.Contains(caps, "parts") {
		return fmt.Errorf("wl: the harness runtime %s does not serve bundles with parts: its capabilities.json does not list parts; build the bundle with a harness runtime that does", runtimeDir)
	}
	return nil
}

// harness checks the harness runtime against the manifest and makes the
// pool of Bun harness processes, in the runtime's module state.
func (rt *Runtime) harness(opts Options) (*harness.Pool, error) {
	if opts.HarnessRuntime == "" {
		return nil, errors.New("wl: the bundle has steps to run, and no harness runtime was given (Options.HarnessRuntime)")
	}
	runtimeDir, err := filepath.Abs(opts.HarnessRuntime)
	if err != nil {
		return nil, err
	}
	got, err := bundle.TreeDigest(runtimeDir)
	if err != nil {
		return nil, fmt.Errorf("wl: the harness runtime: %w", err)
	}
	if want := rt.manifest.HarnessRuntimes[string(ir.ClassBun)]; got != want {
		return nil, fmt.Errorf("wl: the harness runtime %s has digest %s, and the bundle was built for %s", runtimeDir, got, want)
	}
	if rt.manifest.Parts != nil {
		if err := servesParts(runtimeDir); err != nil {
			return nil, err
		}
	}
	bun := opts.Bun
	if bun == "" {
		bun = "bun"
	} else if strings.ContainsRune(bun, filepath.Separator) {
		if bun, err = filepath.Abs(bun); err != nil {
			return nil, err
		}
	}
	work := filepath.Join(rt.data, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		return nil, err
	}
	path, args := harness.BunCommand(bun, filepath.Join(runtimeDir, "main.ts"), rt.dir)
	if len(rt.harnessProcessOnly) > 0 {
		// The runtime then offers the process_only capability, which the
		// handshake requires; one that predates it ignores the flag and is
		// refused.
		args = append(args, "--process-only")
	}
	if rt.part != "" {
		// The process registers the part's host-provided modules only.
		args = append(args, "--part", rt.part)
	}
	if opts.Plugin != "" {
		extra, err := pluginArgs(opts.Plugin)
		if err != nil {
			return nil, err
		}
		args = append(args, extra...)
		if rt.pluginPart != "" {
			// The process calls this part of the plugin alone.
			args = append(args, "--plugin-part", rt.pluginPart)
		}
	}
	cfg := opts.Pool.harnessConfig()
	cfg.OnStartFailure = func(err error) {
		if f := rt.poolFailure.Load(); f != nil {
			(*f)(err)
		}
	}
	cfg.Key = harness.Key{Class: string(ir.ClassBun), Runtime: harness.PinnedBun, Deps: rt.digest, ModuleState: rt.state}
	cfg.Process = harness.ProcessConfig{
		Path: path, Args: args, WorkRoot: work, Kind: string(ir.ClassBun), Runtime: harness.PinnedBun,
		Bundle: rt.digest, Part: rt.part, EngineVersion: rt.version, ExtraEnv: rt.harnessEnv, ProcessOnlyEnv: rt.harnessProcessOnly, Secrets: rt.harnessSecrets,
		Diagnostics: opts.Diagnostics, Facade: rt.PlatformOrigin(), Platform: rt.fac.Platform(),
		ForeignWindmillOrigins: rt.foreign,
		// The pool spawns every process from this template: its own, a
		// fresh runtime's for each step, and each replacement.
		HandshakeTimeout: harnessHelloTimeout(opts), HandshakeTimeoutSetting: harnessHelloSetting,
	}
	return harness.NewPool(cfg)
}

// notBundlePlugin refuses Options.Plugin, file, an absolute and clean
// path, when it is the bundle's own host plugin module, for a part that
// uses none of it: the same file, through a link or not, or a file of the
// same bytes. It also refuses a file that it cannot read, since it cannot
// tell then which module the harness would load.
func notBundlePlugin(file, dir string, m *bundle.Manifest, part string) error {
	given, err := os.Stat(file)
	var data []byte
	if err == nil {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return fmt.Errorf("wl: Options.Plugin %s cannot be checked against the bundle's own host plugin, which the part %s does not use: %w", file, part, err)
	}
	own, err := os.Stat(filepath.Join(dir, filepath.FromSlash(m.Plugin.File)))
	if err == nil && os.SameFile(given, own) || bundle.Digest(data) == m.Files[m.Plugin.File] {
		return fmt.Errorf("wl: Options.Plugin is the bundle's own host plugin, %s, which the part %s does not use: give a plugin of the host's own", m.Plugin.Key, part)
	}
	return nil
}

// readProgram reads ir.json, the compiled program, which must be of the
// IR version this engine reads.
func readProgram(path string) (*ir.Program, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var prog ir.Program
	if err := json.Unmarshal(data, &prog); err != nil {
		return nil, fmt.Errorf("wl: ir.json: %w", err)
	}
	if prog.Version != ir.Version {
		return nil, fmt.Errorf("wl: ir.json is of IR version %d, and this engine reads %d", prog.Version, ir.Version)
	}
	return &prog, nil
}

// lockedWriter serializes the writes to a host's diagnostics writer.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// WriteString passes the text on as io.WriteString does, so the host's
// own WriteString is still the one called.
func (l *lockedWriter) WriteString(s string) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return io.WriteString(l.w, s)
}

// noHarness is the executor of a bundle with no step: nothing reaches it.
type noHarness struct{}

func (noHarness) Execute(_ context.Context, inv engine.Invocation) (engine.StepOutcome, error) {
	if inv.Report != nil {
		inv.Report.Settled(engine.SettleNotStarted)
	}
	return engine.StepOutcome{}, errors.New("wl: the bundle has no harness for script " + inv.Script)
}

// BuildInfo is what a runtime is (ADR 0009): the bundle it opened and the
// engine that runs it.
type BuildInfo struct {
	// BundleDigest is the digest of the bundle's manifest (ADR 0010).
	BundleDigest string
	// EngineVersion is the runtime's engine version, which built the bundle.
	EngineVersion string
	// BunVersion is the Bun that built the scripts and that the harness
	// runs on; EsbuildVersion the esbuild of its codebase scripts, if any.
	BunVersion     string
	EsbuildVersion string
	// HarnessRuntimes are, by harness class, the digests of the harness
	// runtimes the bundle was built for.
	HarnessRuntimes map[string]string
	// ModuleState is the mode the runtime runs steps in, the manifest's
	// unless Options overrode it; SharedCode says that its steps run the
	// shared-layout modules of a bundle built with shared code (ADR 0013),
	// in warm mode.
	ModuleState string
	SharedCode  bool
	// Contract is the host contract the bundle was compiled against, as
	// the manifest holds it (JSON): of a bundle with parts, the whole
	// contract, every part included.
	Contract json.RawMessage
	// Part is the part of a bundle with parts that the runtime opened
	// (Options.Part, ADR 0014); empty for a bundle without parts.
	Part string
	// Deviations are the deviations of ADR 0001 in effect for the bundle:
	// those its manifest lists, or of a bundle with parts those it lists
	// for the part, with the module state's in place of the manifest's
	// mode's when Options overrode it (ADR 0006); those that depend on a
	// run-time setting are each run's trace's.
	Deviations []string
	// NonconformantRuntime says that the bundle was built on a Bun other
	// than the pin.
	NonconformantRuntime bool
}

// BuildInfo reports the bundle the runtime opened and the engine that runs
// it.
func (rt *Runtime) BuildInfo() BuildInfo {
	contract, _ := json.Marshal(rt.manifest.Contract)
	runtimes := make(map[string]string, len(rt.manifest.HarnessRuntimes))
	for k, v := range rt.manifest.HarnessRuntimes {
		runtimes[k] = v
	}
	deviations := rt.manifest.Deviations
	if rt.partEntry != nil {
		deviations = rt.partEntry.Deviations
	}
	return BuildInfo{
		BundleDigest:         rt.digest,
		EngineVersion:        rt.version,
		BunVersion:           rt.manifest.Bundlers.Bun,
		EsbuildVersion:       rt.manifest.Bundlers.Esbuild,
		HarnessRuntimes:      runtimes,
		ModuleState:          string(rt.state),
		SharedCode:           rt.sharedCode(),
		Contract:             contract,
		Part:                 rt.part,
		Deviations:           bundle.ModeDeviations(deviations, rt.state, rt.manifest.SharedCode),
		NonconformantRuntime: rt.manifest.NonconformantRuntime,
	}
}

// ProcessHealth is one harness process of the runtime's warm pool, as
// Processes reports it.
type ProcessHealth struct {
	// PID is the process's id.
	PID int
	// Serving is set while the pool's ordinary routing may give the
	// process new work: the steps of runs that are not pinned, and new
	// pins. It is unset while an abandoned step of its own still runs,
	// while the pool has more processes than it needs, and while the
	// process leaves for a recycle trigger. A process whose abandoned
	// steps have all ended serves again only if the pool is short of its
	// maximum without it; otherwise it drains. A live run pinned to the
	// process keeps starting steps there whatever Serving says. So an unset
	// Serving promises neither that no more steps start there nor that the
	// process exits soon.
	Serving bool
	// Recycle names the recycle trigger that the process tripped
	// (PoolOptions.Recycle): "rss", "modules", "unsettled_run" or
	// "held_age"; empty while it has tripped none. A tripped process stays
	// so. It stops serving at once, or once another process that leaves
	// for a trigger has gone, and exits once nothing is in flight in it and
	// no live run is pinned to it.
	Recycle string
	// HeldAge is what its host plugin last reported (heldAge): the age of
	// the oldest resource that the plugin still holds after that
	// resource's run ended; zero for none.
	HeldAge time.Duration
}

// Processes returns a snapshot of the runtime's warm pool: each harness
// process, from its admission until its exit is observed, and the recycle
// trigger it tripped. A runtime with no warm pool returns none: a fresh
// runtime, host mode, or a bundle with no Bun step.
func (rt *Runtime) Processes() []ProcessHealth {
	if rt.pool == nil {
		return nil
	}
	stats := rt.pool.Stats()
	out := make([]ProcessHealth, 0, len(stats))
	for _, s := range stats {
		h := ProcessHealth{PID: s.PID, Serving: s.Serving, Recycle: s.Recycle}
		if s.Health != nil {
			h.HeldAge = time.Duration(s.Health.HeldAgeMS) * time.Millisecond
		}
		out = append(out, h)
	}
	return out
}

// PlatformOrigin is the origin at which the runtime's steps reach its
// platform facade: what a step reads as BASE_URL, and a native step as
// BASE_INTERNAL_URL too (WA-2, WR-45). A warm or host-mode process reaches
// it through its intercepted fetch, at an origin where nothing listens; a
// fresh one over loopback TCP.
func (rt *Runtime) PlatformOrigin() string {
	if rt.state == engine.ModuleStateFresh {
		return rt.fac.FreshOrigin()
	}
	return rt.fac.WarmOrigin()
}

// sharedCode reports whether the runtime's steps run shared-layout modules
// (ADR 0013): the bundle has shared code, and steps run warm.
func (rt *Runtime) sharedCode() bool {
	return rt.manifest.SharedCode && rt.state == engine.ModuleStateWarm
}

// closeTimeout bounds the drain of the runs in flight, the dispatcher's
// runs and the harness pool at Close.
const closeTimeout = 10 * time.Second

// Close stops the runtime: Run admits no more runs, the runs in flight and
// the dispatcher's are canceled (the reason "the runtime is closing", by
// "windmill-lite") and waited for, then the harness pool (a warm process
// is drained), the facade and the expression engine are closed, and the
// directory an archive was extracted into, and the data directory when
// Open made it, are removed. All of it is bounded by 10 s; a run still in
// flight then makes Close return an error. Close is idempotent.
func (rt *Runtime) Close() (err error) {
	// The error can quote what a harness process wrote: masked as a whole.
	defer func() { err = maskError(rt.secrets, err) }()
	rt.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		rt.mu.Lock()
		rt.closed = true
		rt.mu.Unlock()
		// From here on, a failed start of a pool process finds no function
		// to report to; one that had already taken it may still call it
		// (wlext.OnPoolStartFailure).
		rt.poolFailure.Store(nil)
		rt.cancelStop(closing)
		var errs []error
		if rt.dispatch != nil {
			rt.dispatch.Close(ctx)
		}
		drained := make(chan struct{})
		go func() {
			rt.active.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("wl: runs still in flight %s after Close canceled them", closeTimeout))
		}
		if rt.pool != nil {
			errs = append(errs, rt.pool.Close(ctx))
		}
		if rt.host != nil {
			// The host's connection ends, and with it host mode.
			rt.host.Kill()
			select {
			case <-rt.host.Done():
			case <-ctx.Done():
			}
		}
		if rt.fac != nil {
			errs = append(errs, rt.fac.Close())
		}
		if rt.remote != nil {
			rt.remote.Close()
		}
		if rt.ownStore != nil {
			// A closed runtime would otherwise keep the entries for as long
			// as the host keeps the runtime. Runs that outlived Close's
			// timeout may still read the store: the release takes the
			// store's lock, and their later reads fail as an outage, never
			// as a missing entry.
			platform.ReleaseMemoryResourceStore(rt.ownStore)
		}
		if rt.js != nil {
			errs = append(errs, rt.js.Close())
		}
		if rt.extracted != "" {
			errs = append(errs, os.RemoveAll(rt.extracted))
		}
		if rt.ownData && rt.data != "" {
			errs = append(errs, os.RemoveAll(rt.data))
		}
		rt.closeErr = errors.Join(errs...)
	})
	return rt.closeErr
}
