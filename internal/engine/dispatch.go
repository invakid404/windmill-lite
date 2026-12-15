package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/invakid404/windmill-lite/internal/conformance"
	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/internal/jsonval"
	"github.com/invakid404/windmill-lite/internal/platform"
)

// This file is the default dispatcher of ADR 0007: the runs a step
// dispatches with runScript*Async or runFlowAsync, which the engine runs
// from its own program as separate runs of the same runtime, and a root
// script's run as a script job.

// ScriptRequest is one run of a root script as a script job (WA-4): a job
// outside any flow, its own effective root unless the links of a dispatch
// tracked in its parent place it in another job's tree.
type ScriptRequest struct {
	// ID is the job's id, WM_JOB_ID; empty means a new UUID.
	ID string
	// Path is the script's path, a script root of the program; Args is its
	// argument object.
	Path string
	Args jsonval.Value
	// Exec runs the job; nil means Config.Exec.
	Exec StepExecutor
	// ParentJob and RootJob are the parent_job and root_job of a dispatch
	// tracked in its parent (WA-15), "" when absent, and ParentPath the
	// parent job's runnable path. As the oracle recorded for a script that
	// runScriptByPath dispatched (fixture client-api/dispatch, run
	// identity), the job's parent (WM_FLOW_JOB_ID) is then ParentJob, its
	// innermost scope (WM_ROOT_FLOW_JOB_ID) RootJob, its effective root the
	// first of RootJob, ParentJob and itself that is set, and its flow path
	// ParentPath, so its state path is <ParentPath>/nostep_user (WA-5).
	ParentJob, RootJob, ParentPath string
	// MaxHeldBytes bounds the bytes of the job's stored arguments and
	// result, at their stored size, as RunLimits.MaxHeldBytes bounds a flow
	// run's: arguments that pass it alone latch the job with
	// ErrRunMemoryLimit before it runs, and a result, a cached or generated
	// one included, that brings them past it latches it then. Zero sets no
	// bound.
	MaxHeldBytes int64
	// Bytes and ByteTotal are the job's byte budget and the runtime's
	// total, as RunLimits has them for a flow run.
	Bytes     int64
	ByteTotal *ByteTotal
	// Around, when set, gives a host plugin's around wrappers at the
	// script job's site, a site with no path whose Script is the script's
	// path (RunRequest.Around).
	Around func(Site) []int
	// Host is the job's own identity: each field it sets replaces
	// Config.Host's, for the job's environment and its registration
	// (platform.Job.Host); zero means Config.Host.
	Host platform.Host
	// Platform, when set, is the platform services of a job that chose
	// its own (RunRequest.Platform), which resolve its arguments and
	// which the facade answers its resource and variable reads from (as
	// Invocation.Platform); nil means Config.Platform.
	Platform *platform.Services
	// Started, when not nil, is called once the job exists, before its
	// arguments are resolved, with the job's context and a handle whose
	// Latch latches the job (ScriptResult.Latched), as RunRequest.Started
	// is called for a flow run.
	Started func(ctx context.Context, r Run)

	// dispatched says that a step dispatched the job locally (Dispatcher):
	// its failure's error is masked by Config.MaskDispatched in its result
	// and its job's record.
	dispatched bool
}

// scriptRun is a script job as RunRequest.Started's handle is a flow run:
// its Latch latches the job.
type scriptRun struct {
	id  string
	rep *scriptReporter
}

func (s scriptRun) ID() string      { return s.id }
func (s scriptRun) Latch(err error) { s.rep.latch.Set(err) }

// ScriptResult is how a script job ended: its stored result, or its
// failure value (Stored), in its stored form.
type ScriptResult struct {
	ID     string
	Failed bool
	Result jsonval.Value
	// Canceled marks a failed job that is stored canceled: a Bun job its
	// process timeout killed (FX-24 path 1, FX-25), or one the run's
	// cancellation killed (FX-38). A native job's timeout leaves it an
	// ordinary failed job. Its record is not served, as a canceled
	// step's is not (ADR 0007).
	Canceled bool
	// Latched, when not nil, is the error the job's step latched on its run
	// (H5): its own wl.latch, or an around wrapper's failure. A latched job
	// has failed, with no result.
	Latched error
}

// RunScript runs a root script of the program as a script job and returns
// how it ended: the job's arguments are stored and resolved as a flow
// step's are (JE-41, JE-42, WR-5), its job identity is a script job's at
// its path (WA-4, WA-5: no flow fields, its own effective root) or the
// one its parent links give it (ScriptRequest), and its timeout is the
// script's own or the instance's (WR-37); under the script's own
// cache_ttl, the result cache may answer it before it runs (FX-40). An
// error means it could not start: a path that is not a script root, or arguments that
// are not a JSON object or that the job API could not store.
func (e *Engine) RunScript(ctx context.Context, req ScriptRequest) (res ScriptResult, err error) {
	// The warnings that latch a run latch the job's (H5); the latch
	// outranks the job's outcome, as at a flow step's completion.
	rep := &scriptReporter{}
	defer func() {
		if l := rep.latch.Err(); l != nil && err == nil {
			res = ScriptResult{ID: res.ID, Failed: true, Latched: l}
		}
	}()
	s := e.prog.Scripts[req.Path]
	if s == nil || s.Kind != ir.PathScript || !slices.Contains(e.prog.Roots.Scripts, req.Path) {
		return ScriptResult{}, noTarget(fmt.Sprintf("engine: no script root %q in the program", req.Path))
	}
	if args := bytes.TrimSpace(req.Args.Producer()); len(args) == 0 || args[0] != '{' {
		return ScriptResult{}, errors.New("engine: the arguments of a script run are a JSON object")
	}
	// The push removes every NUL escape before it stores the arguments
	// (FX-48 case 3).
	stored, err := argsWithoutNUL(req.Args).Stored()
	if err != nil {
		return ScriptResult{}, fmt.Errorf("engine: the arguments cannot be stored: %w", err)
	}
	exec := req.Exec
	if exec == nil {
		exec = e.exec
	}
	if exec == nil {
		return ScriptResult{}, errors.New("engine: no step executor for the run")
	}
	id := req.ID
	if id == "" {
		id = newUUID()
	}
	args := jsonval.FromProducer(stored)
	boundary := Boundary(s.Boundary)
	ident := platform.Identity{JobID: id, RootJobID: id, JobPath: s.Path, Token: platform.NewToken(), Start: time.Now()}
	if req.ParentJob != "" || req.RootJob != "" {
		ident.FlowJobID, ident.RootFlowJobID, ident.FlowPath = req.ParentJob, req.RootJob, req.ParentPath
		ident.RootJobID = cmp.Or(req.RootJob, req.ParentJob, id)
	}
	host := e.host.Override(req.Host)
	env := ident.Env(host)
	reserved := maps.Clone(env)
	// The job is the run's own: its record (WA-19) shows it running, then
	// completed while its root lives, which outlives it when its dispatch
	// placed it in another run's tree.
	view := &scriptView{id: id, env: reserved, script: s, args: args}
	if err := e.admits(host, req.Platform); err != nil {
		return ScriptResult{}, err
	}
	endJob, ok := platform.BeginExclusive(e.platform.JobRegistry(), platform.Job{ID: id, Kind: platform.JobScript, Root: env["WM_ROOT_JOB_ID"], Path: s.Path, Env: env, Run: id, View: view, Host: host})
	if !ok {
		return ScriptResult{}, heldElsewhere(id)
	}
	defer endJob()
	defer func() {
		if req.dispatched && err == nil && res.Failed {
			res.Result = e.masked(req.Platform, res.Result, []string{""})
		}
		view.complete(res, err, rep.latch.Err() != nil)
	}()
	if req.Started != nil {
		req.Started(ctx, scriptRun{id: id, rep: rep})
	}
	if req.MaxHeldBytes > 0 {
		// The job's stored arguments alone may pass its limit, which then
		// latches it before anything runs; its stored result counts
		// however the job ends, a cached or generated one included.
		if int64(len(stored)) > req.MaxHeldBytes {
			rep.latch.Set(heldError(id, int64(len(stored)), req.MaxHeldBytes))
			return ScriptResult{ID: id, Failed: true}, nil
		}
		defer func() {
			if err == nil && rep.latch.Err() == nil && !res.Result.IsZero() {
				if held := int64(len(stored)) + int64(storedLen(res.Result)); held > req.MaxHeldBytes {
					rep.latch.Set(heldError(id, held, req.MaxHeldBytes))
				}
			}
		}()
	}
	// An envs entry the worker refuses fails the job once it is picked up,
	// after the result cache and the entrypoint's check (WR-22).
	envErr := addScriptEnvs(env, s, boundary)
	var around []int
	if req.Around != nil {
		around = req.Around(Site{Script: s.Path})
	}
	// FX-40: the script's own cache_ttl, under which the result cache may
	// answer the job before it runs, and keeps its result when it
	// succeeds with a positive TTL. A hit is still a job with its
	// identity, which the job registry knows as it knows one that ran
	// (registerHit); a run canceled before it completes is killed, as one
	// that ran is.
	var key string
	var ttl jobTTL
	if s.Metadata != nil {
		ttl = ttlOf(s.Metadata.CacheTTL)
	}
	if ttl.set {
		if k, ok := e.cacheKey(ctx, host.EffectiveWorkspace(), cacheKindScript, s.ID, args, false); ok {
			key = k
			if c, hit, err := e.cacheGet(ctx, key, time.Now()); err == nil && hit {
				if ctx.Err() != nil {
					reason, canceler := cancellationOf(ctx)
					return ScriptResult{ID: id, Failed: true, Canceled: true, Result: killedError("", reason, canceler)}, nil
				}
				e.registerHit(env, id, nil)
				return ScriptResult{ID: id, Result: c.value()}, nil
			}
		}
	}
	entry, _, err := Entrypoint(args)
	if errors.Is(err, ErrInvalidEntrypoint) {
		return ScriptResult{ID: id, Failed: true, Result: workerError("", "execution error:\nBad request: "+err.Error())}, nil
	}
	if err != nil {
		return ScriptResult{ID: id, Failed: true, Result: workerError("", err.Error())}, nil
	}
	if envErr != nil {
		return ScriptResult{ID: id, Failed: true, Result: workerError("", "execution error:\n"+envErr.Error())}, nil
	}
	services := e.platform
	if req.Platform != nil {
		services = req.Platform
	}
	resolved, err := services.ResolveArgs(ctx, args, reserved, platform.APIEnv(reserved))
	if err != nil {
		return ScriptResult{ID: id, Failed: true, Result: workerError("", "execution error:\n"+err.Error())}, nil
	}
	timeout, atMax := e.jobTimeout(scriptTimeout(s))
	stepCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := time.AfterFunc(timeout, func() { cancel(CancelTimeout) })
	defer t.Stop()
	inv := Invocation{
		ID:          id,
		Run:         id,
		Site:        conformance.SitePath{},
		Script:      s.ID,
		Entry:       entry,
		Args:        resolved,
		Env:         env,
		Boundary:    boundary,
		ModuleState: e.moduleState,
		Report:      rep,
		Around:      around,
		Platform:    req.Platform,
		Host:        host,
	}
	if a := newByteAccount(RunLimits{Bytes: req.Bytes, ByteTotal: req.ByteTotal}); a != nil {
		inv.Budget, inv.Report = a.draw(inv.Report)
	}
	out, err := exec.Execute(stepCtx, inv)
	switch {
	case errors.Is(err, ErrPinnedProcessLost):
		// The latch outranks the job's outcome, as a step's latch does.
		rep.latch.Set(err)
		return ScriptResult{ID: id, Failed: true}, nil
	case errors.Is(err, CancelTimeout):
		return ScriptResult{ID: id, Failed: true, Canceled: boundary != BoundaryNative, Result: TimeoutError(boundary, "", timeout, atMax)}, nil
	case err != nil && ctx.Err() != nil:
		reason, canceler := cancellationOf(ctx)
		return ScriptResult{ID: id, Failed: true, Canceled: true, Result: killedError("", reason, canceler)}, nil
	case err != nil:
		return ScriptResult{ID: id, Failed: true, Result: engineError("InternalErr", err.Error())}, nil
	}
	st := StoreOutcome(out, "")
	// FX-48 case 1, OR-27: the completion stores the result without its NUL
	// escapes, and every reader of the job's result reads it so.
	st.Value = st.Value.WithoutNUL()
	if _, err := st.Value.Stored(); err != nil {
		// FX-51 case 1: the completion insert refuses a value jsonb still
		// rejects, and the job fails with the storage error.
		return ScriptResult{ID: id, Failed: true, Result: engineError("InternalErr", databaseError(err).Error())}, nil
	}
	if req.MaxHeldBytes > 0 {
		// Latched before the cache could keep the result.
		if held := int64(len(stored)) + int64(storedLen(st.Value)); held > req.MaxHeldBytes {
			rep.latch.Set(heldError(id, held, req.MaxHeldBytes))
		}
	}
	if key != "" && ttl.stores() && !st.Failed && rep.latch.Err() == nil {
		// A store that fails leaves the job's result as it is: the
		// cache never fails a job.
		_ = e.cachePut(ctx, services, key, time.Now(), ttl.duration(), st.Value, st.Origin, nil)
	}
	return ScriptResult{ID: id, Failed: st.Failed, Result: st.Value}, nil
}

// Dispatcher is the default dispatcher of ADR 0007: it runs a dispatched
// target from the engine's program as a separate run of the same runtime,
// started at once, since no default cap delays it (D15), and answers the
// result polls for the runs it started (platform.Dispatcher). The target
// must be a root of the program (ADR 0002's host contract): a script root
// for jobs/run/p and a flow root for jobs/run/f; any other fails with
// *platform.NotInBundleError. A dispatched run is detached from the call
// that started it and from the run of the step that made it: it ends on
// its own, or when the dispatcher closes. Its record is kept while the
// root of the step that dispatched it lives in the job registry, so that
// the step's run can read its result however late. It is safe for
// concurrent use.
type Dispatcher struct {
	e      *Engine
	exec   StepExecutor
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	runs   map[string]*dispatched
	// active counts the runs in runs that have not ended; idle, when not
	// nil, closes when it reaches zero.
	active int
	idle   chan struct{}

	// prepare takes part in each run the dispatcher starts (SetRuns); nil
	// for none.
	prepare DispatchRun
}

// DispatchRun takes part in each run that a Dispatcher starts: it is
// called with the run's id when the run is dispatched, before Dispatch
// returns the id, so that the id is the run's own from the start, and
// returns the context the run runs in, the run's limits, and two
// functions, either of which may be nil: ended, called once the run has
// ended, and settled, called once it has settled, or at once for a run
// that did not start. Its error refuses the dispatch. Once Close has
// begun, Dispatch refuses a dispatch in one of two places, with the same
// error: at its admission, which calls none of these; or, for one admitted
// before, after DispatchRun has returned, which then calls ended and
// settled, since the run will not start. Such a DispatchRun may run while
// Close does, its context possibly canceled already. Close waits for it
// and for those calls only as long as the context given to Close allows.
// A host gives the runs it starts itself the same, such as their pin and
// the runtime's byte total (ADR 0004 §Pooling).
type DispatchRun func(ctx context.Context, id string) (_ context.Context, limits RunLimits, ended, settled func(), err error)

// SetRuns makes f take part in each run that the dispatcher starts. Call
// it before the dispatcher's first run.
func (x *Dispatcher) SetRuns(f DispatchRun) { x.prepare = f }

// errClosedDispatcher is Dispatch's refusal of a dispatch once Close has
// begun.
var errClosedDispatcher = errors.New("engine: the dispatcher is closed")

// preparedRun is what the host gives a dispatched run (DispatchRun).
type preparedRun struct {
	ctx            context.Context
	limits         RunLimits
	ended, settled func()
}

// prepared returns what x.prepare gives the run id, or what a run with no
// host part has.
func (x *Dispatcher) prepared(id string) (preparedRun, error) {
	if x.prepare == nil {
		return preparedRun{ctx: x.ctx}, nil
	}
	ctx, limits, ended, settled, err := x.prepare(x.ctx, id)
	if err != nil {
		return preparedRun{}, err
	}
	return preparedRun{ctx: ctx, limits: limits, ended: ended, settled: settled}, nil
}

// abandon ends and settles a prepared run that will not start.
func (p preparedRun) abandon() {
	if p.ended != nil {
		p.ended()
	}
	if p.settled != nil {
		p.settled()
	}
}

// onSettled is hooks that only learn of their run's settlement.
type onSettled struct {
	NoHooks
	f func()
}

func (h onSettled) OnRunSettled(*Trace) { h.f() }

// trackingExec counts each invocation of a script job in its settlement.
type trackingExec struct {
	inner  StepExecutor
	settle *RunSettlement
}

func (x trackingExec) Execute(ctx context.Context, inv Invocation) (StepOutcome, error) {
	inv.Report = x.settle.Track(inv.Report)
	return x.inner.Execute(ctx, inv)
}

// dispatched is the record of one dispatched run.
type dispatched struct {
	// owner is the effective root of the step that dispatched it, whose
	// life the record follows; workspace the workspace scope of its
	// dispatch (platform.Dispatch.Host), which a result poll must share.
	owner     string
	workspace string
	result    platform.JobResult
	done      bool
}

// NewDispatcher returns the dispatcher of e's program, whose runs go to
// exec (the facade's executor, so that their platform calls are
// attributed); nil means e's own executor. A host sets it as the
// services' Dispatcher before any run starts, and closes it when the
// runtime ends.
func NewDispatcher(e *Engine, exec StepExecutor) *Dispatcher {
	ctx, cancel := context.WithCancel(context.Background())
	return &Dispatcher{e: e, exec: exec, ctx: ctx, cancel: cancel, runs: map[string]*dispatched{}}
}

// Dispatch starts the run of d's target and returns its job id. The run
// request's arguments are refused as Windmill's run API refuses them,
// with no job created, which the API answers with HTTP 400 and the
// error's display as plain text: a top-level key that does not decode
// (requestKeysError), then a text jsonb refuses when the job is stored, an
// unpaired surrogate escape or a number beyond numeric's range, anywhere
// else (FX-51 cases 3 and 4), with the database error, SqlErr (FX-50;
// Windmill's location suffix is not written, D14). A NUL escape is removed
// before the job is stored, and refuses nothing (FX-48 case 3).
func (x *Dispatcher) Dispatch(_ context.Context, d platform.Dispatch) (string, error) {
	var roots []string
	switch d.Kind {
	case platform.DispatchScript:
		roots = x.e.prog.Roots.Scripts
	case platform.DispatchFlow:
		roots = x.e.prog.Roots.Flows
	}
	if !slices.Contains(roots, d.Target) {
		return "", &platform.NotInBundleError{Target: d.Target}
	}
	args := jsonval.FromProducer(d.Args)
	if len(bytes.TrimSpace(d.Args)) == 0 {
		args = jsonval.FromProducer([]byte("{}"))
	}
	if a := bytes.TrimSpace(args.Producer()); len(a) == 0 || a[0] != '{' {
		return "", &platform.Error{Variant: "BadRequest", Message: "windmill-lite: the arguments of a dispatched run are a JSON object"}
	}
	if err := requestKeysError(args.Producer()); err != nil {
		return "", err
	}
	// The push removes every NUL escape before it stores the job, so a
	// request that holds one is accepted and the run starts with the
	// arguments without them (FX-48 case 3, FX-48/d).
	args = argsWithoutNUL(args)
	if _, err := args.Stored(); errors.Is(err, jsonval.ErrSyntax) {
		return "", &platform.Error{Variant: "BadRequest", Message: "windmill-lite: the arguments of a dispatched run are not JSON: " + err.Error()}
	} else if err != nil {
		return "", &platform.Error{Variant: "SqlErr", Message: databaseError(err).Error()}
	}
	// The run's links are taken now, while the dispatching job is still
	// registered: the run may start after it has ended (a delay, or a
	// caller that returns at once).
	links := x.links(d)
	id := newUUID()
	// The dispatch is admitted, and holds a place in Close's wait from
	// here, before any host code runs: one refused here calls none.
	x.mu.Lock()
	if x.closed {
		x.mu.Unlock()
		return "", errClosedDispatcher
	}
	x.wg.Add(1)
	x.mu.Unlock()
	// The host takes part in the run before anyone knows its id, which is
	// so the run's own from the start, through a delayed start too. Its
	// code runs outside x.mu.
	prep, err := x.prepared(id)
	if err != nil {
		x.wg.Done()
		return "", fmt.Errorf("engine: the dispatched run cannot start: %w", err)
	}
	rec := &dispatched{owner: d.Caller["WM_ROOT_JOB_ID"], workspace: d.Host.EffectiveWorkspace()}
	x.mu.Lock()
	if x.closed {
		// Close began while the host prepared the run, which will not
		// start: its end and settlement calls come before this dispatch
		// gives back its place in Close's wait.
		x.mu.Unlock()
		prep.abandon()
		x.wg.Done()
		return "", errClosedDispatcher
	}
	x.sweep()
	x.runs[id] = rec
	x.active++
	x.mu.Unlock()
	// The worker takes over the dispatch's place in x.wg.
	go x.run(id, d, args, links, rec, prep)
	return id, nil
}

// requestKeysError is the refusal of a run request whose body has a
// top-level key the run API cannot decode (FX-51 rule 3): it decodes each
// key as a string, which validates its escapes, and keeps each value's
// text raw, so only a key's surrogate escape without its pair is refused
// before the job is stored, with Bad request: invalid json: <message> at
// line <l> column <c>, in Windmill's JSON library's words and position
// (FX-51 rule 5 gives the column rule): unexpected end of hex escape for
// a high surrogate not followed by an escape, lone leading surrogate in
// hex escape for a low one or for a high one followed by another escape
// that is not its low half. It is nil when every key decodes, and for a
// body that is not one JSON object, which the storage check refuses.
func requestKeysError(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	for dec.More() {
		from := int(dec.InputOffset())
		if _, err := dec.Token(); err != nil {
			return nil
		}
		to := int(dec.InputOffset())
		// Only white space and a comma come before the key's opening
		// quote.
		open := from + bytes.IndexByte(body[from:to], '"')
		if msg, at := surrogateError(body, open+1, to-1); msg != "" {
			line, start := 1, 0
			for i, c := range body[:at] {
				if c == '\n' {
					line, start = line+1, i+1
				}
			}
			return &platform.Error{Variant: "BadRequest", Message: fmt.Sprintf("invalid json: %s at line %d column %d", msg, line, at-start)}
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil
		}
	}
	return nil
}

// surrogateError scans the body of a valid JSON string, body[from:to],
// for its first surrogate escape without its pair, and returns the JSON
// library's message for it and the offset its reader stood at, which is
// one past the byte it failed on; "" when there is none.
func surrogateError(body []byte, from, to int) (string, int) {
	hex := func(at int) uint64 {
		if at+6 > to || body[at+1] != 'u' {
			return 0
		}
		n, _ := strconv.ParseUint(string(body[at+2:at+6]), 16, 16)
		return n
	}
	for i := from; i < to; i++ {
		if body[i] != '\\' {
			continue
		}
		n := hex(i)
		switch {
		case body[i+1] != 'u':
			i++
			continue
		case n >= 0xDC00 && n <= 0xDFFF:
			return "lone leading surrogate in hex escape", i + 6
		case n < 0xD800 || n > 0xDBFF:
			i += 5
			continue
		}
		next := i + 6
		switch {
		case next >= to || body[next] != '\\':
			return "unexpected end of hex escape", next + 1
		case body[next+1] != 'u':
			return "unexpected end of hex escape", next + 2
		}
		if low := hex(next); low < 0xDC00 || low > 0xDFFF {
			return "lone leading surrogate in hex escape", next + 6
		}
		i = next + 5
	}
	return "", 0
}

// run runs one dispatched target to its end.
func (x *Dispatcher) run(id string, d platform.Dispatch, args jsonval.Value, links parentLinks, rec *dispatched, prep preparedRun) {
	defer x.wg.Done()
	if d.ScheduledInSecs > 0 {
		t := time.NewTimer(time.Duration(d.ScheduledInSecs) * time.Second)
		select {
		case <-t.C:
		case <-x.ctx.Done():
			t.Stop()
		}
	}
	x.mu.Lock()
	rec.result.Started = true
	x.mu.Unlock()
	var res platform.JobResult
	if d.Kind == platform.DispatchFlow {
		res = x.runFlow(id, d.Target, args, links, d.Host, prep)
	} else {
		res = x.runScript(id, d.Target, args, links, d.Host, prep)
	}
	res.Started, res.Completed = true, true
	x.mu.Lock()
	rec.result, rec.done = res, true
	x.active--
	if x.active == 0 && x.idle != nil {
		close(x.idle)
		x.idle = nil
	}
	x.mu.Unlock()
}

// runFlow runs a dispatched flow, with the links its dispatch sent and its
// dispatching run's identity.
func (x *Dispatcher) runFlow(id, path string, args jsonval.Value, l parentLinks, host platform.Host, prep preparedRun) platform.JobResult {
	ctx, limits, ended, settled := prep.ctx, prep.limits, prep.ended, prep.settled
	services, started := x.services(id, host, true)
	req := RunRequest{ID: id, Path: path, Args: args, Exec: x.exec, ParentJob: l.job, RootJob: l.root, ParentPath: l.path, Host: host, Platform: services, Started: started, Limits: limits, dispatched: true}
	if settled != nil {
		req.Hooks = onSettled{f: settled}
	}
	t, err := x.e.Run(ctx, req)
	if ended != nil {
		ended()
	}
	if err != nil {
		if settled != nil {
			settled()
		}
		return platform.JobResult{Result: storedText(engineError("InternalErr", err.Error()))}
	}
	errs := t.ResultErrors
	if t.ResultOrigin != OriginNone {
		errs = []string{""}
	}
	return platform.JobResult{Success: t.Status == conformance.RunSuccess, Result: storedText(x.e.masked(services, t.Result, errs))}
}

// runScript runs a dispatched script, with the links its dispatch sent and
// its dispatching run's identity.
func (x *Dispatcher) runScript(id, path string, args jsonval.Value, l parentLinks, host platform.Host, prep preparedRun) platform.JobResult {
	ctx, limits, ended, settled := prep.ctx, prep.limits, prep.ended, prep.settled
	services, started := x.services(id, host, false)
	req := ScriptRequest{ID: id, Path: path, Args: args, Exec: x.exec, ParentJob: l.job, RootJob: l.root, ParentPath: l.path, Host: host, Platform: services, Started: started,
		MaxHeldBytes: limits.MaxHeldBytes, Bytes: limits.Bytes, ByteTotal: limits.ByteTotal, dispatched: true}
	var s *RunSettlement
	exec := req.Exec
	if exec == nil {
		exec = x.e.exec
	}
	if settled != nil && exec != nil {
		// A script job has its own one invocation, which settles it.
		// Without an executor, RunScript refuses the job, as it would
		// without the tracking.
		s = NewRunSettlement(settled)
		req.Exec = trackingExec{inner: exec, settle: s}
	}
	r, err := x.e.RunScript(ctx, req)
	if ended != nil {
		ended()
	}
	switch {
	case s != nil:
		s.End()
	case settled != nil:
		// A job that did not start never settles on its own.
		settled()
	}
	if err != nil {
		return platform.JobResult{Result: storedText(engineError("InternalErr", err.Error()))}
	}
	// RunScript masked a failure's error.
	return platform.JobResult{Success: !r.Failed, Result: storedText(r.Result)}
}

// masked is result, the result of a run or a job that a step dispatched
// locally, whose services are p, with Config.MaskDispatched applied to its
// errors, the parts of it that errs points at.
func (e *Engine) masked(p *platform.Services, result jsonval.Value, errs []string) jsonval.Value {
	if e.maskDispatched == nil || len(errs) == 0 || result.IsZero() {
		return result
	}
	return e.maskDispatched(p, result, errs)
}

// services is the platform services of the dispatched run id of host's
// identity, a flow's when flow is set, and the callback its request calls
// when it starts: those of Config.RunServices, else nil, the engine's,
// unless host sets a workspace other than theirs or the engine's have
// remote reads, which each run reads through its own services
// (platform.Services.WithProviders). A workspace other than the engine's
// keys the services' resource store entries under it.
func (x *Dispatcher) services(id string, host platform.Host, flow bool) (*platform.Services, func(context.Context, Run)) {
	var s *platform.Services
	var started func(context.Context, Run)
	if x.e.runServices != nil {
		s, started = x.e.runServices(id, flow)
	}
	other := host.Workspace != "" && (x.e.platform == nil || host.Workspace != x.e.platform.Workspace)
	if s == nil && (other || x.e.platform != nil && x.e.platform.RemoteReads != nil) {
		s = x.e.platform.WithProviders(platform.Providers{})
	}
	if other && s != nil {
		s.Workspace = host.Workspace
	}
	return s, started
}

// parentLinks are the links a dispatch tracked in its parent gives its
// run: the query's parent_job and root_job, and the parent job's runnable
// path, taken from the job registry when the dispatch is accepted.
type parentLinks struct{ job, root, path string }

// links snapshots d's links; the path is "" when d names no parent, or one
// the registry does not know, or knows in another workspace scope than
// d's (ADR 0007, a workspace per run), which is as unknown to it. The ids
// stay as d sent them, as an unknown id's do; the dispatched run's reads
// through them check the scope (helpers.FlowUserState, the facade).
func (x *Dispatcher) links(d platform.Dispatch) parentLinks {
	l := parentLinks{job: d.ParentJob, root: d.RootJob}
	if l.job != "" {
		j, _, ok := x.e.platform.JobRegistry().Job(l.job)
		if ok && x.e.platform.InScope(j, d.Host.EffectiveWorkspace()) {
			l.path = j.Path
		}
	}
	return l
}

// storedText is a result's stored form, as the completed job's row holds
// it, or null when it has none.
func storedText(v jsonval.Value) []byte {
	if v.IsZero() {
		return []byte("null")
	}
	s, err := v.Stored()
	if err != nil {
		return []byte("null")
	}
	return s
}

// Result returns the state of a run the dispatcher started for a dispatch
// of workspace scope workspace, the effective workspace of the dispatching
// run (platform.Host.EffectiveWorkspace), or of any scope for "".
func (x *Dispatcher) Result(_ context.Context, id, workspace string) (platform.JobResult, bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	rec := x.runs[id]
	if rec == nil || workspace != "" && rec.workspace != workspace {
		return platform.JobResult{}, false, nil
	}
	return rec.result, true, nil
}

// sweep forgets the completed runs whose dispatching step's root has
// ended, so that the records a long-lived runtime keeps are bounded by
// the work it still runs. Called with mu held.
func (x *Dispatcher) sweep() {
	jobs := x.e.platform.JobRegistry()
	for id, rec := range x.runs {
		if !rec.done {
			continue
		}
		if _, live, ok := jobs.Job(rec.owner); !ok || !live {
			delete(x.runs, id)
		}
	}
}

// InFlight reports whether a run that the dispatcher dispatched with the id
// has not ended: from before Dispatch returns its id, through a delayed
// start, until the run returns.
func (x *Dispatcher) InFlight(id string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	rec := x.runs[id]
	return rec != nil && !rec.done
}

// Idle returns a channel that is closed once no run that the dispatcher
// started is in flight, through a delayed start too: at once if none is.
// A run that one in flight dispatches before it ends keeps it open.
func (x *Dispatcher) Idle() <-chan struct{} {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.active == 0 {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	if x.idle == nil {
		x.idle = make(chan struct{})
	}
	return x.idle
}

// Close cancels the runs still going, as a canceled run is (FX-38), and
// waits until they have ended or ctx ends. A Dispatch after Close fails.
func (x *Dispatcher) Close(ctx context.Context) {
	x.mu.Lock()
	x.closed = true
	x.mu.Unlock()
	x.cancel()
	done := make(chan struct{})
	go func() {
		x.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
