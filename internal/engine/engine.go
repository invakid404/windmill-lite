package engine

import (
	"bytes"
	"cmp"
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/invakid404/windmill-lite/internal/expr"
	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/internal/jsonval"
	"github.com/invakid404/windmill-lite/internal/platform"
)

// Engine runs the flows of one compiled program (ir.Program, ADR 0002): the
// flow interpreter of ADR 0003, containers and subflows included. It runs a
// flow's top-level modules in sequence, through Windmill's decision list
// (FX-2): input transforms and the argument pipeline (FX-7, ADR 0005), the
// results routes of expressions (FX-10, JE-18), skip_if (FX-17), mock
// (FX-18), identity (FX-16), stop_after_if and its stops (FX-19, FX-21),
// sleep (FX-23), the step timeout (FX-24, FX-25), retry and retry_if (FX-26
// to FX-29), continue_on_error (FX-30), the failure module and recovery
// (FX-31 to FX-33), chaining errors (FX-15), the final result (FX-36), the
// cancellation outcome (FX-38), the monitor of flows that hang between
// steps (JE-2), and the host hooks with their precedence (ADR 0008).
// A construct that the engine does not run, such as a preprocessor module,
// is refused when the engine opens, with ErrUnsupported, never midway
// through a run (ADR 0001 §3's rule); a few settings, such as a flow's
// metadata timeout and a loop's squash, are accepted and ignored.
//
// An Engine is safe for concurrent use. Its runs share the program, the
// expression pipeline, the step executor (unless RunRequest.Exec gives a
// run its own), the platform services (unless RunRequest.Platform does)
// and the result cache; each run has its own trace, latch and scheduling
// state.
type Engine struct {
	prog   *ir.Program
	bundle string
	part   string // Config.Part
	exec   StepExecutor
	eval   expr.Evaluator
	host   platform.Host
	cap    time.Duration
	// transition is the longest a flow may spend between two jobs
	// evaluating expressions before the monitor cancels it (JE-2); zero
	// disables the monitor.
	transition time.Duration
	// platform is the platform providers the run reads.
	platform *platform.Services
	// results is the result cache of cache_ttl: the platform's, or
	// the engine's own when it has none.
	results platform.ResultCache
	// moduleState is the module-state mode every invocation runs in;
	// sharedCode says that they run shared-layout modules (ADR 0013).
	moduleState ModuleState
	sharedCode  bool
	// provide answers the named host-provided sites.
	provide ProvideFunc
	// runServices is Config.RunServices.
	runServices func(id string, flow bool) (*platform.Services, func(context.Context, Run))
	// cacheable is Config.Cacheable.
	cacheable func(p *platform.Services, stored json.RawMessage) bool
	// maskDispatched is Config.MaskDispatched.
	maskDispatched func(p *platform.Services, result jsonval.Value, errors []string) jsonval.Value
	// refuseRefs is Config.RefuseComputedReferences.
	refuseRefs bool
}

// Config configures an Engine.
type Config struct {
	// Program is the compiled program; its expressions are compiled
	// (ir.Version 2). Bundle is the bundle's digest, recorded in every
	// trace.
	Program *ir.Program
	Bundle  string
	// Part is the part of a bundle with parts that Program is (ADR 0014);
	// "" for a bundle without parts. The result cache's keys hold it, so
	// that an entry of one part never answers another part's job in a
	// store that their runtimes share; the keys of a bundle without parts
	// are as they were.
	Part string
	// Exec runs the steps unless a run names its own.
	Exec StepExecutor
	// JS is the engine the program's expressions run on, when no shortcut
	// answers them; New compiles their programs on it (expr.Pipeline).
	JS expr.Engine
	// Workspace is WM_WORKSPACE; empty means Host's, else "windmill-lite".
	Workspace string
	// Host is the rest of the job environment's host configuration
	// (WM_EMAIL, WM_USERNAME, WM_PERMISSIONED_AS, WM_BASE_URL); zero fields
	// take platform.DefaultHost's.
	Host platform.Host
	// InstanceTimeout is the instance's maximum job duration (WR-37); zero
	// means Windmill's self-hosted default of 604800 s.
	InstanceTimeout time.Duration
	// TransitionTimeout is Windmill's FLOW_ZOMBIE_TRANSITION_TIMEOUT: the
	// longest a flow may spend evaluating expressions between two jobs
	// before the run is canceled by "monitor", as Windmill's monitor of
	// flows that hang between steps cancels them (JE-2). Zero means
	// Windmill's default of 60 s; a negative value disables the monitor, as
	// DISABLE_ZOMBIE_JOBS_MONITORING does.
	TransitionTimeout time.Duration
	// Platform holds the platform services runs use (ADR 0007): the
	// resources, variables and secrets read through a leaf's argument
	// resolution, flow_env and the expression helpers, and the job registry
	// each run is registered with and the flow user state flow_user_state()
	// reads. nil means none: a resource or variable read is a not-found,
	// flow_user_state() gives null, and no run is registered. A host gives
	// the facade the same services. Its result cache holds the results of
	// the jobs that run with a cache_ttl (FX-40); with no services, the
	// engine keeps one of its own.
	Platform *platform.Services
	// ModuleState is the module-state mode the engine's invocations run in
	// (ADR 0006), which its Exec must serve: ModuleStateWarm, the default,
	// or ModuleStateFresh.
	ModuleState ModuleState
	// SharedCode says that its invocations run the shared-layout modules of
	// a bundle built with shared code (ADR 0013): only in warm mode, since
	// fresh runs the per-script bundles. Each run's trace records it and
	// lists the deviation of shared code.
	SharedCode bool
	// Provide answers the program's named host-provided sites (ADR 0002,
	// ADR 0008): called at a provided site's launch, in place of the job
	// its target would have run, with the site's stored arguments and the
	// name of the provider its contract entry gives. It returns the
	// site's outcome and true, or false to decline, which latches the run
	// with ErrProviderDeclined; an error latches the run with it. A
	// static provided site needs no Provide. nil answers every named
	// site by declining.
	Provide ProvideFunc
	// RunServices, when not nil, gives the platform services of the run
	// id that a step dispatched locally, a flow's when flow is set, and a
	// callback for its request's Started (RunRequest.Started,
	// ScriptRequest.Started), which may be nil: the runtime's own
	// providers for the run, which no run-specific provider of its parent
	// reaches. nil services leave the run Platform's.
	RunServices func(id string, flow bool) (*platform.Services, func(context.Context, Run))
	// Cacheable, when not nil, says whether a job's result may go into the
	// result cache (FX-40): p is the services of the run that produced it,
	// and stored the result as the cache would keep it. A result that it
	// refuses is not stored, and the job runs again next time. wl refuses
	// one that holds a secret that the run read from a real Windmill,
	// which a later run that the cache answers would not know to mask. nil
	// stores every result.
	Cacheable func(p *platform.Services, stored json.RawMessage) bool
	// MaskDispatched, when not nil, masks the result of a run that a step
	// dispatched locally before the dispatching run sees it, through its
	// result polls and job reads: p is the dispatched run's services, and
	// errors the JSON pointers of the parts of result that are errors, ""
	// for the whole result. wl masks there the secrets that the dispatched
	// run read from a real Windmill, which the dispatching run does not
	// know. nil leaves the result as it is.
	MaskDispatched func(p *platform.Services, result jsonval.Value, errors []string) jsonval.Value
	// QuickJSOnly turns off the expression pipeline's Go evaluator of
	// templates, arithmetic, comparisons and predicates over JSON values
	// (ADR 0003): every expression that the shortcuts and the member paths
	// do not answer then runs on JS. The
	// evaluator answers only what QuickJS would answer the same way; this is
	// a safety valve. Off by default.
	QuickJSOnly bool
	// RefuseComputedReferences turns on the reference rule of Windmill
	// 1.901.0 and later, measured on 1.917.0 ([JE-53]): a step input or a
	// for loop's iterator that an expression computes fails when it holds
	// a $res:, $var:, $jsonvar:, $encrypted: or $WM_ reference that is
	// neither written in the expression ([JE-54]) nor a string of the
	// flow's input. The failure takes the route of a failed input
	// transform or of a failed iterator. Off by default, as at the pinned
	// Windmill 1.862.0, which resolves such a reference at the leaf step
	// ([JE-41]). Each flow run of an engine with it on lists deviation D27
	// in its trace.
	//
	// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
	// [JE-54]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-54
	// [JE-41]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-41
	RefuseComputedReferences bool
}

// ProvideFunc is Config.Provide.
type ProvideFunc func(ctx context.Context, r Run, s Site, provider string, args jsonval.Value) (StepOutcome, bool, error)

// ErrProviderDeclined is the latch of a run whose mandatory host-provided
// site's provider declined (ADR 0008, provider_declined): a mandatory
// provider cannot decline, so the run fails closed.
var ErrProviderDeclined = errors.New("provider_declined")

// ErrPinnedProcessLost is the latch of a pinned run whose process ended
// while the run was live (ADR 0004 §Pooling, ADR 0008 H5,
// pinned_process_lost): its per-run state lived there, so its next
// invocation or host call latches the run instead of moving it. An
// executor returns it, not dispatched, and the engine latches the run with
// it.
var ErrPinnedProcessLost = errors.New("pinned_process_lost")

// ErrUnsupported marks a program that uses a feature the engine does not
// run, such as a preprocessor module or a container as the failure module.
var ErrUnsupported = errors.New("not supported by the engine yet")

// New opens a program: it checks that every flow stays within what the
// engine runs, and compiles every expression's program on cfg.JS
// (ADR 0003: bytecode once per bundle, never per run).
func New(cfg Config) (*Engine, error) {
	if cfg.Program == nil {
		return nil, errors.New("engine: no program")
	}
	if cfg.JS == nil {
		return nil, errors.New("engine: no expression engine")
	}
	e := &Engine{prog: cfg.Program, bundle: cfg.Bundle, part: cfg.Part, exec: cfg.Exec, host: cfg.Host, cap: cfg.InstanceTimeout, platform: cfg.Platform,
		results: resultCache(cfg.Platform), moduleState: cfg.ModuleState, provide: cfg.Provide, runServices: cfg.RunServices,
		cacheable: cfg.Cacheable, maskDispatched: cfg.MaskDispatched, refuseRefs: cfg.RefuseComputedReferences}
	switch e.moduleState {
	case "":
		e.moduleState = ModuleStateWarm
	case ModuleStateWarm, ModuleStateFresh:
	default:
		return nil, fmt.Errorf("engine: module state %q is not warm or fresh", cfg.ModuleState)
	}
	if cfg.SharedCode && e.moduleState != ModuleStateWarm {
		return nil, errors.New("engine: shared code runs in warm mode only")
	}
	e.sharedCode = cfg.SharedCode
	if cfg.Workspace != "" {
		e.host.Workspace = cfg.Workspace
	}
	if e.cap == 0 {
		e.cap = 604800 * time.Second
	}
	for _, path := range cfg.Program.Roots.Scripts {
		if err := supportedRootScript(cfg.Program.Scripts[path]); err != nil {
			return nil, fmt.Errorf("engine: script %s: %w", path, err)
		}
	}
	switch t := cfg.TransitionTimeout; {
	case t == 0:
		e.transition = 60 * time.Second
	case t > 0:
		e.transition = t
	}
	var exprs []*expr.Expr
	for _, path := range sortedKeys(cfg.Program.Flows) {
		f := cfg.Program.Flows[path]
		if err := supported(f, cfg.Program.Scripts); err != nil {
			return nil, fmt.Errorf("engine: flow %s: %w", path, err)
		}
		walk(flowModules(f), func(m *ir.Module) {
			if m.SkipIf != nil {
				exprs = append(exprs, m.SkipIf)
			}
			if m.StopAfterIf != nil {
				exprs = append(exprs, m.StopAfterIf.Expr)
			}
			if m.StopAfterAllItersIf != nil {
				exprs = append(exprs, m.StopAfterAllItersIf.Expr)
			}
			for _, t := range []*ir.Transform{m.Sleep, m.Timeout} {
				if t != nil && t.Expr != nil {
					exprs = append(exprs, t.Expr)
				}
			}
			if m.Retry != nil && m.Retry.RetryIf != nil {
				exprs = append(exprs, m.Retry.RetryIf)
			}
			if m.Leaf != nil || m.Subflow != nil {
				for _, in := range inputsOf(m) {
					if in.Transform.Expr != nil {
						exprs = append(exprs, in.Transform.Expr)
					}
				}
			}
			if l := m.ForLoop; l != nil {
				if l.Iterator.Expr != nil {
					exprs = append(exprs, l.Iterator.Expr)
				}
				if l.Parallelism != nil && l.Parallelism.Expr != nil {
					exprs = append(exprs, l.Parallelism.Expr)
				}
			}
			if b := m.BranchOne; b != nil {
				for _, br := range b.Branches {
					exprs = append(exprs, br.Expr)
				}
			}
		})
	}
	for _, x := range exprs {
		if x.Mode == 0 {
			return nil, fmt.Errorf("engine: an expression at a %s site is not compiled (ir.json version 1?)", x.Site)
		}
	}
	p := expr.NewPipeline(cfg.JS)
	if cfg.QuickJSOnly {
		p.SetQuickJSOnly(true)
	}
	p.Prepare(exprs...)
	e.eval = p
	return e, nil
}

// walk calls fn for every module of ms, a container's body modules after
// the container.
func walk(ms []*ir.Module, fn func(*ir.Module)) {
	for _, m := range ms {
		fn(m)
		for _, body := range bodies(m) {
			walk(body, fn)
		}
	}
}

// bodies returns the module lists of a container: a loop's body, a
// branchone's branches then its default, a branchall's branches.
func bodies(m *ir.Module) [][]*ir.Module {
	switch {
	case m.ForLoop != nil:
		return [][]*ir.Module{m.ForLoop.Modules}
	case m.WhileLoop != nil:
		return [][]*ir.Module{m.WhileLoop.Modules}
	case m.BranchOne != nil:
		var out [][]*ir.Module
		for _, br := range m.BranchOne.Branches {
			out = append(out, br.Modules)
		}
		return append(out, m.BranchOne.Default)
	case m.BranchAll != nil:
		var out [][]*ir.Module
		for _, br := range m.BranchAll.Branches {
			out = append(out, br.Modules)
		}
		return out
	}
	return nil
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

// flowModules returns f's top-level modules and then its failure module,
// when it has one: every module the engine may start.
func flowModules(f *ir.Flow) []*ir.Module {
	if f.FailureModule == nil {
		return f.Modules
	}
	return append(slices.Clip(f.Modules), f.FailureModule)
}

// supported checks that f uses only what the engine runs, scripts being
// the program's inventory. Each refusal names the feature. A flow's
// metadata timeout (OF-16) is accepted and enforces nothing; its
// value.timeout is the flow's wall-clock limit, which the run enforces
// (FX-52). Waits and retries run on every module, containers and their
// bodies included.
func supported(f *ir.Flow, scripts map[string]*ir.Script) error {
	switch {
	case f.PreprocessorModule != nil:
		return unsupported("a preprocessor module")
	case f.SkipExpr != nil:
		return unsupported("a flow skip_expr")
	}
	// Windmill accepts a container as the failure module, but advances it
	// with bookkeeping written for list positions: a sequential loop or
	// branchall runs its first child only, a parallel one hangs until the
	// server's monitor cancels the flow after 60 s, and a body that starts
	// no child, or a body that always fails, can keep the flow from ever
	// completing. windmill-lite refuses the flow when it opens it rather
	// than reproduce those outcomes (the engine package's README gives the
	// finding).
	if f.FailureModule != nil && isContainer(f.FailureModule.Kind) {
		return unsupported("a %s as the failure module (CF-31)", f.FailureModule.Kind)
	}
	for _, m := range flowModules(f) {
		if err := supportedModule(m, scripts); err != nil {
			if m == f.FailureModule {
				return fmt.Errorf("failure module %q: %w", m.ID, err)
			}
			return fmt.Errorf("module %q: %w", m.ID, err)
		}
	}
	return nil
}

// supportedList checks the modules of a container's body.
func supportedList(ms []*ir.Module, scripts map[string]*ir.Script) error {
	for _, m := range ms {
		if err := supportedModule(m, scripts); err != nil {
			return fmt.Errorf("module %q: %w", m.ID, err)
		}
	}
	return nil
}

// isContainer reports whether modules of kind k run their bodies as
// containers (CF-1): for and while loops, branchone and branchall.
func isContainer(k ir.Kind) bool {
	return k == ir.KindForLoop || k == ir.KindWhileLoop || k == ir.KindBranchOne || k == ir.KindBranchAll
}

func supportedModule(m *ir.Module, scripts map[string]*ir.Script) error {
	switch m.Kind {
	case ir.KindScript, ir.KindRawScript:
		l := m.Leaf
		if l == nil {
			return fmt.Errorf("a %s module with no leaf", m.Kind)
		}
		if l.Harness != ir.ClassBun || (l.Boundary != ir.BoundaryBun && l.Boundary != ir.BoundaryNative) {
			return unsupported("a %s step in the %s boundary", l.Harness, l.Boundary)
		}
	case ir.KindIdentity:
	case ir.KindSubflow:
		if m.Subflow == nil {
			return errors.New("a flow module with no subflow")
		}
	case ir.KindForLoop:
		if err := supportedLoop(m.ForLoop, scripts); err != nil {
			return err
		}
	case ir.KindWhileLoop:
		if m.WhileLoop == nil {
			return errors.New("a whileloopflow module with no loop")
		}
		if err := supportedList(m.WhileLoop.Modules, scripts); err != nil {
			return err
		}
	case ir.KindBranchOne, ir.KindBranchAll:
		if m.Kind == ir.KindBranchOne && m.BranchOne == nil || m.Kind == ir.KindBranchAll && m.BranchAll == nil {
			return fmt.Errorf("a %s module with no branches", m.Kind)
		}
		for _, body := range bodies(m) {
			if err := supportedList(body, scripts); err != nil {
				return err
			}
		}
	case ir.KindProvided:
		// A host-provided site (ADR 0002): its target is opaque; the
		// provider answers its launch.
		if p := m.Provided; p == nil || (p.Static == nil) == (p.Provider == "") {
			return errors.New("a provided module with neither a static value nor a provider")
		}
	default:
		return unsupported("a %s module", m.Kind)
	}
	switch {
	case m.Sleep != nil && m.Sleep.Type == ir.AI:
		return unsupported("an ai sleep (later)")
	case m.Timeout != nil && m.Timeout.Type == ir.AI:
		return unsupported("an ai timeout (later)")
	}
	if t := m.Timeout; t != nil && t.Type == ir.Static {
		if _, err := staticTimeout(t.Value); err != nil {
			return err
		}
	}
	return nil
}

// supportedRootScript checks a script root, which the default dispatcher
// runs as a script job (RunScript): a Bun step in either boundary.
func supportedRootScript(s *ir.Script) error {
	switch {
	case s == nil:
		return errors.New("not in the program's inventory")
	case s.Harness != ir.ClassBun || (s.Boundary != ir.BoundaryBun && s.Boundary != ir.BoundaryNative):
		return unsupported("a %s script in the %s boundary", s.Harness, s.Boundary)
	}
	return nil
}

// supportedLoop checks a for loop: its body. Every field it has runs: an
// ai iterator fails the loop with CF-2's text, and an ai parallelism holds
// every iteration (CF-7/e).
func supportedLoop(l *ir.ForLoop, scripts map[string]*ir.Script) error {
	if l == nil {
		return errors.New("a forloopflow module with no loop")
	}
	return supportedList(l.Modules, scripts)
}

// staticTimeout reads a static step timeout: seconds, or nil for none.
// The decoder admits only an i32 or null (OF-V2); a value of 0 or less is
// unset, so it is none too (FX-24, 1.768.0).
func staticTimeout(raw []byte) (*int64, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return nil, nil
	}
	secs, err := strconv.ParseInt(string(t), 10, 32)
	if err != nil {
		return nil, fmt.Errorf("engine: timeout %s is not an i32", t)
	}
	return positive(secs), nil
}

// positive is secs when it is above 0, else nil: a timeout of 0 or less is
// unset, whether a module's (FX-24), a script's own or a flow's (FX-52).
func positive(secs int64) *int64 {
	if secs <= 0 {
		return nil
	}
	return &secs
}

// scriptTimeout is a script's own timeout metadata in seconds, or nil when
// it has none: a stored value of 0 or less counts as none (FX-24).
func scriptTimeout(s *ir.Script) *int64 {
	if s == nil || s.Metadata == nil || s.Metadata.Timeout == nil {
		return nil
	}
	return positive(int64(*s.Metadata.Timeout))
}

// jobTimeout is the timeout a script job runs under, given its custom
// timeout in seconds or nil, and whether it is the instance maximum (FX-24):
// a custom timeout strictly below the maximum is used as it is; none, or
// one at or above the maximum, gives the maximum.
func (e *Engine) jobTimeout(secs *int64) (time.Duration, bool) {
	if secs != nil {
		if d := time.Duration(*secs) * time.Second; d < e.cap {
			return d, false
		}
	}
	return e.cap, true
}

// RunRequest is one run of a flow.
type RunRequest struct {
	// ID is the run's id, which steps see as WM_FLOW_JOB_ID; empty means a
	// new UUID. In host mode it is the id of the host's run frame, so that
	// the host can re-enter the scope it captured (H11).
	ID string
	// Path is the flow's path in the program; Args is the flow input, a
	// JSON object.
	Path string
	Args jsonval.Value
	// Hooks are the run's hooks; nil means NoHooks.
	Hooks Hooks
	// Exec runs the run's steps; nil means Config.Exec. In host mode it is
	// the host's connection.
	Exec StepExecutor
	// ParentJob and RootJob are the parent_job and root_job of a dispatch
	// tracked in its parent (WA-15), "" when absent, and ParentPath the
	// parent job's runnable path. As the oracle recorded for a flow that
	// runFlow dispatched (fixture client-api/dispatch, run identity), the
	// effective root of the run's jobs is then the first of RootJob,
	// ParentJob and the run that is set, so they share that run's flow
	// user state, and RootJob, when set, is the innermost scope of the
	// run's own steps; the run's own job has ParentJob for its parent.
	ParentJob, RootJob, ParentPath string
	// Seed seeds the run's shuffles of unspecified orders: the top-level
	// keys of the flow input and of every argument map, and the order input
	// transforms are evaluated in (ADR 0001 §2, FX-42, JE-V5), and the
	// retry jitter when Jitter is nil. Zero means a random seed.
	Seed uint64
	// Clock is the run's clock (H10), through which every sleep and retry
	// delay waits; nil means RealClock. A run whose clock is not RealClock,
	// such as a *RecordClock, records H10 among its trace's deviations.
	Clock Clock
	// Jitter is the run's retry-jitter source (H10, FX-26); nil draws from
	// a source seeded with Seed.
	Jitter Jitter
	// Platform, when set, is the platform services the run reads its
	// providers from in place of Config.Platform's (H13): the resources,
	// variables, secrets and value resolvers its argument resolution,
	// flow_env and expression helpers read, and which its invocations carry
	// to the facade (Invocation.Platform), so that its steps' API reads
	// answer from them too. It must share Config.Platform's job registry,
	// flow user state, object store, dispatcher and result cache
	// (platform.Services.WithProviders), so that the run stays one of the
	// runtime's. The runs the dispatcher starts read Config.Platform's.
	Platform *platform.Services
	// PreWriteDeadline is the run's pre-write deadline (H4): when it passes
	// before the run's first write-capable module launched (H3), the run
	// ends canceled, as at its hard deadline, the context's. Zero means
	// none.
	PreWriteDeadline time.Time
	// Around, when set, gives the around wrappers of a host plugin that
	// apply at a leaf's site (ADR 0008 H1), which the engine puts on the
	// leaf's invocation (Invocation.Around); the harness runs the step
	// inside them. It is called once per invocation, from the goroutine
	// that launches it.
	Around func(Site) []int
	// Host is the run's own identity: each field it sets replaces
	// Config.Host's, for the environment of the run's jobs and their
	// registration (platform.Job.Host); zero means Config.Host. A run of
	// one runtime can so be in a workspace of its own (ADR 0007).
	Host platform.Host
	// Started, when not nil, is called once the run exists, before it
	// starts anything, with the run's context and handle:
	// what serves the run outside its hooks, such as its own platform
	// providers, latches it through the handle (H5) and holds its
	// settlement through the context (HoldSettlement). The context ends
	// when the run's outcome is decided.
	Started func(ctx context.Context, r Run)
	// Deviations are the deviations of ADR 0001 that a runtime setting of
	// the host turns on for the run, such as D21's read cache, which the
	// trace lists among its own.
	Deviations []string
	// Limits are the run's own limits (ADR 0004 §Pooling); zero sets none.
	Limits RunLimits

	// dispatched says that a step dispatched the run locally (Dispatcher):
	// the errors in its jobs' records and polls are masked by
	// Config.MaskDispatched (runView).
	dispatched bool
}

// RunLimits are a run's own limits (ADR 0004 §Pooling). A zero field sets
// no limit.
type RunLimits struct {
	// MaxInFlight bounds the run's invocations in flight at once, so its
	// parallel branches and iterations wait for a slot, as jobs waiting in
	// the queue, before their arguments resolve and their timeouts start.
	// It is deviation D15 (ADR 0001), which the run's trace then lists. A
	// script run has one invocation, so it does not apply there.
	MaxInFlight int
	// MaxHeldBytes bounds the bytes of the stored values that the engine
	// holds for the run: its arguments and the stored result of each of
	// its jobs, a cached root's included, counted at their stored size as
	// they are stored, and not returned while the run lasts. Once they
	// pass it, the run latches ErrRunMemoryLimit (H5).
	MaxHeldBytes int64
	// Bytes is the run's byte budget, which its steps draw on with
	// wl.reserve(bytes) (Invocation.Budget), wherever they run: a
	// reservation past it throws in the step, and each returns when the
	// invocation that made it settles.
	Bytes int64
	// ByteTotal, when set, is the runtime's total, which every run's
	// reservations share: a reservation must fit it too.
	ByteTotal *ByteTotal
}

// ErrRunMemoryLimit is the latch of a run whose stored values passed its
// RunLimits.MaxHeldBytes (ADR 0004 §Pooling, ADR 0008 H5,
// run_memory_limit).
var ErrRunMemoryLimit = errors.New("run_memory_limit")

// ErrPreWriteDeadline is the cause of a run's context when its pre-write
// deadline passed before its first write (H4). It wraps
// context.DeadlineExceeded.
var ErrPreWriteDeadline = fmt.Errorf("engine: the run's pre-write deadline passed before its first write: %w", context.DeadlineExceeded)

// The causes of a canceled run (Trace.CancelCause, ADR 0004 §Cancellation
// and deadlines). Each keeps Windmill's status, canceled, and the run's
// result: a flow's Canceled error (FX-38), or a root script's stored failure
// value, such as the killed job's error when the cancellation stopped its
// job. The cause only says what ended the run.
const (
	// CauseDeadline: the run's hard deadline, its context's, passed.
	CauseDeadline = "deadline"
	// CausePreWriteDeadline: its pre-write deadline passed before its
	// first write was approved (H4, ErrPreWriteDeadline).
	CausePreWriteDeadline = "pre_write_deadline"
	// CauseCanceled: any other end of its context, such as a host's
	// cancellation or the end of the call that carried the run.
	CauseCanceled = "canceled"
	// CauseClosing: the runtime that ran it closed (Closing).
	CauseClosing = "closing"
	// CauseFlowTimeout: the flow's own wall-clock limit (FX-52), while the
	// run's context still ran.
	CauseFlowTimeout = "flow_timeout"
)

// Closing is the cause with which a runtime that closes cancels its runs in
// flight: the cancellation's error (a flow's Canceled error, a killed script
// job's) names the reason "the runtime is closing" and the canceler
// "windmill-lite" (FX-38), and their cause is CauseClosing.
var Closing = &Cancellation{Reason: "the runtime is closing", Canceler: "windmill-lite"}

// CancelCauseOf returns the cause of a run canceled when its context ctx
// ended: CausePreWriteDeadline for ErrPreWriteDeadline, CauseClosing for
// Closing, CauseDeadline for a deadline that passed, and CauseCanceled for
// any other cause, a *Cancellation included.
func CancelCauseOf(ctx context.Context) string {
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, ErrPreWriteDeadline):
		return CausePreWriteDeadline
	case errors.Is(cause, Closing):
		return CauseClosing
	case errors.Is(cause, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return CauseDeadline
	}
	return CauseCanceled
}

// Run runs a flow to its end and returns its trace. ctx is the run's
// cancellation and deadline (H4): a run whose ctx ends finishes canceled,
// with the Canceled error of FX-38 as its result, which names the reason
// and the canceler when ctx's cause is a *Cancellation. An error means the
// run could not start: an unknown flow, arguments that are not a JSON
// object or that the job API could not store, or no step executor.
func (e *Engine) Run(ctx context.Context, req RunRequest) (*Trace, error) {
	if err := e.CheckTarget(req.Path, false); err != nil {
		return nil, err
	}
	f := e.prog.Flows[req.Path]
	if args := bytes.TrimSpace(req.Args.Producer()); len(args) == 0 || args[0] != '{' {
		return nil, errors.New("engine: the arguments of a flow run are a JSON object")
	}
	// The job API stores the flow input as jsonb before anything reads it
	// (JE-44): flow_input and the first step's previous_result are a
	// compact object the worker writes from the stored arguments, its
	// top-level keys in an unspecified order (FX-42 item 1, ADR 0005) and
	// each member in jsonb's printed form (JE-44's table of texts). The push
	// removes every NUL escape first, so the run starts with the arguments
	// without them (FX-48 case 3).
	stored, err := argsWithoutNUL(req.Args).Stored()
	if err != nil {
		return nil, fmt.Errorf("engine: the arguments cannot be stored: %w", err)
	}
	hooks := req.Hooks
	if hooks == nil {
		hooks = NoHooks{}
	}
	exec := req.Exec
	if exec == nil {
		exec = e.exec
	}
	if exec == nil && e.hasLeaf(f, map[string]bool{}) {
		return nil, errors.New("engine: no step executor for the run")
	}
	id := req.ID
	if id == "" {
		id = newUUID()
	}
	seed := req.Seed
	if seed == 0 {
		var b [8]byte
		_, _ = cryptoRead(b[:])
		seed = binary.LittleEndian.Uint64(b[:])
	}
	clock := req.Clock
	if clock == nil {
		clock = RealClock{}
	}
	jitter := req.Jitter
	if jitter == nil {
		jitter = SeededJitter(seed ^ 0xa0761d6478bd642f)
	}
	// The run's own context: the monitor of JE-2 and the pre-write
	// deadline (H4) cancel it with their causes, as a host's cancellation
	// would.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r := newRun(e, f, id, hooks, exec, rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), clock, jitter, cancel)
	r.host = e.host.Override(req.Host)
	ctx = context.WithValue(ctx, settlementKey{}, r.settle)
	r.around = req.Around
	r.limit(req.Limits)
	r.holdBytes(len(stored))
	if req.Platform != nil {
		r.platform, r.own = req.Platform, true
	}
	r.dispatched = req.dispatched
	r.rootID = cmp.Or(req.RootJob, req.ParentJob, id)
	r.root.scope = cmp.Or(req.RootJob, id)
	r.root.input = jsonval.FromProducer(flowInputText(stored, r.root.rng))
	r.root.envSrc = flowEnv(f)
	r.trace.Deviations = append(r.trace.Deviations, req.Deviations...)
	if req.Limits.MaxInFlight > 0 && !slices.Contains(r.trace.Deviations, "D15") {
		r.trace.Deviations = append(r.trace.Deviations, "D15")
	}
	if _, real := clock.(RealClock); !real {
		r.trace.Deviations = append(r.trace.Deviations, "H10")
	}
	if !req.PreWriteDeadline.IsZero() {
		// H4: a deadline that has passed cancels the run before it starts;
		// a later one expires on time, unless the first write disarmed it
		// first (run.disarmPreWrite).
		r.preWriteAt = req.PreWriteDeadline
		if !time.Now().Before(r.preWriteAt) {
			r.expirePreWrite()
		} else {
			t := time.AfterFunc(time.Until(r.preWriteAt), func() { r.expirePreWrite() })
			defer t.Stop()
		}
	}
	// The flow job's reserved variables, which flow_env's resolution reads
	// (JE-38), a subflow's included: a top-level flow, with no parent, its
	// own effective root, at the flow's path; or a dispatched one's, with
	// the links its dispatch sent.
	r.flowJobEnv = platform.Identity{JobID: id, FlowJobID: req.ParentJob, RootFlowJobID: req.RootJob, RootJobID: r.rootID, FlowPath: req.ParentPath, JobPath: f.Path, Token: platform.NewToken(), Start: clock.Now()}.Env(r.host)
	// The run is a flow job of the job registry while it runs, in its
	// effective root's tree, so that its steps' root lookups, reads with
	// a job id, job reads and flow user state find it (ADR 0007, D3,
	// WA-14, WA-19); its user state is discarded when its tree is, and the
	// registry's reference to the run with it.
	// An id that a job of another workspace holds refuses the run, before
	// it starts (ADR 0007, a workspace per run), and so do services that
	// cannot keep workspaces apart.
	if err := e.admits(r.host, req.Platform); err != nil {
		return nil, err
	}
	endJob, ok := platform.BeginExclusive(e.platform.JobRegistry(), platform.Job{ID: id, Kind: platform.JobFlow, Root: r.rootID, Path: f.Path, Run: id, View: runView{r}, Host: r.host})
	if !ok {
		return nil, heldElsewhere(id)
	}
	if req.Started != nil {
		req.Started(ctx, r)
	}
	r.run(ctx)
	r.mu.Lock()
	r.rootEnd = &flowEnd{status: r.trace.Status, result: r.trace.Result}
	r.mu.Unlock()
	endJob()
	// H9: OnRunEnd sees the outcome first; its warnings are part of the
	// returned trace and of the one OnRunSettled receives, possibly at once
	// from End when no invocation was abandoned.
	t := r.snapshot()
	w := hooks.OnRunEnd(ctx, t)
	r.mu.Lock()
	r.trace.Warnings = append(r.trace.Warnings, w...)
	r.mu.Unlock()
	t.Warnings = append(t.Warnings, w...)
	r.settle.End()
	return t, nil
}

// Cancellation is the cause a host cancels a run with (H4,
// context.WithCancelCause): who canceled it and why, as Windmill's cancel
// records them (FX-38). An empty field takes Windmill's default, "no reason
// given" for the reason and "unknown" for the canceler, as does a run whose
// context ends with any other cause.
type Cancellation struct {
	Reason   string
	Canceler string
}

func (c *Cancellation) Error() string {
	return fmt.Sprintf("engine: run canceled by %s: %s", c.Canceler, c.Reason)
}

// cancellationOf returns the reason and the canceler of a run whose ctx has
// ended, with Windmill's defaults (FX-38).
func cancellationOf(ctx context.Context) (reason, canceler string) {
	reason, canceler = "no reason given", "unknown"
	var c *Cancellation
	if errors.As(context.Cause(ctx), &c) {
		if c.Reason != "" {
			reason = c.Reason
		}
		if c.Canceler != "" {
			canceler = c.Canceler
		}
	}
	return reason, canceler
}

// flowEnv is the flow's flow_env as an object in its stored form: the flow
// value is stored as jsonb, so its keys come in jsonb's order (JE-38,
// ADR 0005), or the zero Value when the flow has none, where expressions
// see {} (JE-10). Its $var: and $res: references are resolved on every
// transition, into the frame that starts a module (run.resolveEnv).
func flowEnv(f *ir.Flow) jsonval.Value {
	if len(f.FlowEnv) == 0 {
		return jsonval.Value{}
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, v := range f.FlowEnv {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(jsonString(v.Name))
		b.WriteByte(':')
		b.Write(v.Value)
	}
	b.WriteByte('}')
	v := jsonval.FromProducer(b.Bytes())
	if s, err := v.Stored(); err == nil {
		return jsonval.FromProducer(s)
	}
	return v
}

// hasLeaf reports whether a step may run anywhere in f, the subflows it
// calls by path included; seen holds the flows already visited.
func (e *Engine) hasLeaf(f *ir.Flow, seen map[string]bool) bool {
	seen[f.Path] = true
	found := false
	walk(flowModules(f), func(m *ir.Module) {
		switch {
		case found:
		case m.Leaf != nil:
			found = true
		case m.Subflow != nil && !seen[m.Subflow.Path]:
			if sub := e.prog.Flows[m.Subflow.Path]; sub != nil {
				found = e.hasLeaf(sub, seen)
			}
		}
	})
	return found
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// cryptoRead fills b from the system's random source.
var cryptoRead = crand.Read

// newUUID returns a random (version 4) UUID: windmill-lite's job ids (D3).
func newUUID() string {
	var b [16]byte
	_, _ = cryptoRead(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ErrNoTarget marks the error of Run and RunScript for a path that names
// no flow, or no root script, of the program: errors.Is reports it, and the
// error's text names the path.
var ErrNoTarget = errors.New("engine: no such target in the program")

// CheckTarget returns the error of Run for path, or of RunScript with
// script set, when path names no target that they run, so that a caller
// can refuse a run before it prepares anything of it; nil otherwise. A
// flow of the program is a target, and a script is one as a root. Of a
// part of a bundle with parts (Config.Part, ADR 0014), a flow is a target
// only as a root of the part: a flow that a root reaches runs inside a run
// of that root, and never as a run of its own.
func (e *Engine) CheckTarget(path string, script bool) error {
	return CheckProgramTarget(e.prog, e.part, path, script)
}

// CheckProgramTarget is CheckTarget for an engine of prog, the program of
// the part part ("" for a bundle without parts), before any engine is
// made: a one-shot command checks its target so before it starts the
// runtime that would run it.
func CheckProgramTarget(prog *ir.Program, part, path string, script bool) error {
	if script {
		if s := prog.Scripts[path]; s == nil || s.Kind != ir.PathScript || !slices.Contains(prog.Roots.Scripts, path) {
			return noTarget(fmt.Sprintf("engine: no script root %q in the program", path))
		}
		return nil
	}
	if prog.Flows[path] == nil || part != "" && !slices.Contains(prog.Roots.Flows, path) {
		return noTarget(fmt.Sprintf("engine: no flow %q in the program", path))
	}
	return nil
}

// noTarget is an ErrNoTarget error with its own text.
type noTarget string

func (e noTarget) Error() string        { return string(e) }
func (e noTarget) Is(target error) bool { return target == ErrNoTarget }

// heldElsewhere is the error of a run whose id a job of another workspace
// holds in the job registry, live or ended (platform.BeginExclusive).
func heldElsewhere(id string) error {
	return fmt.Errorf("engine: the job id %s is held by a job of another workspace", id)
}

// admits refuses a run of host's identity, with its own services p (nil for
// the engine's), in a workspace other than the engine's configured one
// (Config.Host, Config.Workspace) when the engine's services, or the run's,
// keep jobs or flow user state in a host's registry or store
// (platform.Services.OwnsJobs): only their own keep workspaces apart, which
// a run in another workspace than the engine's needs. A run in the engine's
// own workspace is admitted whatever its services, as it always was, and so
// is every run of an engine with no services, which registers no job.
func (e *Engine) admits(host platform.Host, p *platform.Services) error {
	ws := host.EffectiveWorkspace()
	if ws == e.host.EffectiveWorkspace() || e.platform == nil {
		return nil
	}
	if !e.platform.OwnsJobs() || p != nil && !p.OwnsJobs() {
		return fmt.Errorf("engine: a run in workspace %q, not the engine's %q, needs the services' own job registry and flow user state store", ws, e.host.EffectiveWorkspace())
	}
	return nil
}
