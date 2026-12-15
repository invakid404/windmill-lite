// Package facade is the platform facade of ADR 0007: the Go router behind
// the stock client's platform calls, attributed to the invocation that
// made each one, over the harness's intercepted fetch in warm and
// host-mode processes and over loopback TCP in fresh ones, with Windmill's
// status codes and text/plain error bodies, the 501 policy for the routes
// windmill-lite does not serve, the resource and variable reads, and the
// job registry's lookups, flow user state, the object store and dispatch.
package facade

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/invakid404/windmill-lite/internal/harness"
	"github.com/invakid404/windmill-lite/internal/platform"
)

// Policy is what becomes of a step that made an unsupported call
// (ADR 0007, WA-41).
type Policy string

const (
	// PolicyFail, the default: a step that settles with any recorded 501
	// fails with UnsupportedPlatformCall, whatever its own outcome.
	PolicyFail Policy = "fail"
	// PolicyObserve leaves the stock clients' behaviour standing (a 501
	// alone does not fail every helper, WA-V5), for oracle comparison.
	PolicyObserve Policy = "observe"
)

// UnsupportedPrefix begins the body of every 501 the facade answers:
// "Not implemented in windmill-lite: <METHOD> <route template>" (WA-41).
const UnsupportedPrefix = "Not implemented in windmill-lite: "

// UnknownToken is the body of the 401 for a call that names no live
// invocation (ADR 0007, transports).
const UnknownToken = "Not authorized: unknown windmill-lite invocation token"

// Unauthorized is the body of the 401 Windmill answers, before the
// handler runs, to an authenticated route called with a token that is not
// valid for the workspace its path names (WA-4, WA-42).
const Unauthorized = "Not authorized: Unauthorized"

// Caller is the invocation a call is attributed to.
type Caller struct {
	// ID is the invocation's id; Run the run it belongs to.
	ID  string
	Run string
	// Env is the invocation's job environment as the step received it
	// (ADR 0007, job identity), after host changes (H12).
	Env map[string]string
	// Platform, when set, is the platform services of a run that chose
	// its own providers (H13, engine.Invocation.Platform), which the
	// resource and variable routes answer the invocation from; nil means
	// Config.Platform. The other routes always answer from Config.Platform,
	// whose job registry, flow user state, object store and dispatcher
	// such services share.
	Platform *platform.Services
	// Host is the identity of the invocation's run as the job registry
	// holds it (platform.Job.Host), which is not the step's environment: a
	// host's InvocationEnv hook may change that. Its Workspace scopes the job routes'
	// lookups (scoped), and a run the invocation dispatches takes it.
	Host platform.Host

	// ctx is the invocation's context, which ends with the step's timeout,
	// its run's cancellation and its run's end, and when the step returns;
	// nil for an invocation registered without one (Register). A call
	// forwarded to a real Windmill ends with it (within).
	ctx context.Context
	// mutated marks the invocation's run as one that may have made a write
	// (engine.Invocation.Mutated); nil for none.
	mutated func()
}

// within returns ctx, the context of one of c's calls, ended also when c's
// invocation ends, and the function that releases it. A call that the
// facade forwards to a real Windmill takes it, so that its request is
// cancelled with the step that made it. It carries the invocation's
// deadline when that comes first, and it is already ended when the
// invocation is, so that nothing is sent for a step that has ended.
func (c *Caller) within(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.ctx == nil {
		return context.WithCancel(ctx)
	}
	var release context.CancelFunc = func() {}
	if d, ok := c.ctx.Deadline(); ok {
		if own, set := ctx.Deadline(); !set || d.Before(own) {
			ctx, release = context.WithDeadlineCause(ctx, d, context.DeadlineExceeded)
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	if c.ctx.Err() != nil {
		// AfterFunc would cancel on a goroutine of its own, later.
		cancel(context.Cause(c.ctx))
	}
	stop := context.AfterFunc(c.ctx, func() { cancel(context.Cause(c.ctx)) })
	return ctx, func() {
		stop()
		cancel(nil)
		release()
	}
}

// Call is one platform call, attributed to its caller.
type Call struct {
	Caller *Caller
	// Route is the API operation the call matched, and Params its path
	// parameters, unescaped.
	Route  *Route
	Params map[string]string
	Method string
	// Path is the request's path, escaped as sent; Query its query, and
	// RawQuery the query string as sent.
	Path     string
	Query    url.Values
	RawQuery string
	Headers  map[string]string
	Body     []byte
}

// Reply is the answer to a call. Status is a final HTTP status.
type Reply struct {
	Status  int
	Headers map[string]string
	Body    []byte
	// Warning, when set, is not sent: the call's record carries it, for the
	// run's trace (a failure of the resource store, WA-13).
	Warning string
	// forwarded marks the answer of a real Windmill, which the facade
	// passes on unchanged: its 501, if any, is Windmill's, not an
	// unsupported call of windmill-lite's.
	forwarded bool
}

// Handler answers the calls of one operation. It runs on a goroutine of
// its own and may block; ctx ends when the call's transport gives up.
type Handler func(ctx context.Context, c *Call) Reply

// Record is one call as the facade recorded it: against its invocation,
// or, when it could be attributed to none, as a stray call.
type Record struct {
	// Inv is the invocation the call was attributed to, "" for a stray.
	Inv string
	// Method, Path (escaped, as sent), Query (encoded, as sent) and Body
	// are the request (WA-30/a compares these); Headers its headers, keys
	// in lower case.
	Method  string
	Path    string
	Query   string
	Headers map[string]string
	Body    []byte
	// Route names the matched route ("GET /w/{ws}/jobs_u/get/{id}"), or
	// is "" when none matched.
	Route string
	// Status is the answer's status, 0 while the call is being answered.
	Status int
	// Unsupported marks a call answered 501, and Message is that answer's
	// text, which the 501 policy's error quotes for the first such call:
	// "Not implemented in windmill-lite: <METHOD> <route template>", or a
	// handler's own, such as a refused dispatch's "dispatch target not in
	// bundle: <path>".
	Unsupported bool
	Message     string
	// Warning is what the answer asked the run's trace to warn of, such as a
	// failure of the resource store; "" for none.
	Warning string
	// Registration identifies the registration that admitted the call:
	// RegistrationKey of its WM_TOKEN, "" for a stray. An invocation id can
	// be registered again once its registration has ended (a root script
	// run again with its id), so an answer delivered late tells its own
	// registration's calls from the next one's by this key, never by Inv.
	Registration string
}

// RegistrationKey is the key of a registration whose job token is token,
// as Record.Registration gives it: an opaque digest, so that this field
// never holds the token itself. The record's Headers are the request's as
// sent, an Authorization header with its bearer token included.
func RegistrationKey(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("windmill-lite registration\x00" + token))
	return hex.EncodeToString(sum[:12])
}

// name is how a 501 names the call: its route, or, when no route of the
// API matched, its method and path as sent (without /api), so that the 501
// is as loud as any other.
func (r *Record) name() string {
	if r.Route != "" {
		return r.Route
	}
	return r.Method + " " + strings.TrimPrefix(r.Path, "/api")
}

// Config configures a Facade.
type Config struct {
	// Policy is the 501 policy; empty means PolicyFail.
	Policy Policy
	// MaxBody bounds a TCP request's body; zero means 512 MiB, the
	// protocol's largest message (ADR 0004).
	MaxBody int64
	// MaxReplyBody bounds a reply's body: a handler's reply with a longer
	// one answers a 502 in its place, which names the route and both
	// sizes, since a reply that does not fit in a message of the harness
	// protocol is never sent and the step would wait for it. Zero means
	// the most that a message of the protocol's default size carries
	// (harness.MaxPlatformBody).
	MaxReplyBody int64
	// Recorded, if not nil, receives each invocation's calls when its
	// record is released (Session.Release): after it settled and its
	// outcome was decided.
	Recorded func(inv string, calls []Record)
	// Answered, if not nil, receives each call of a registered invocation
	// once its answer is decided (its status set), in the order the facade
	// answers them, outside the facade's lock. Unlike Recorded, it sees the
	// calls of an invocation that is abandoned and never released.
	Answered func(inv string, call Record)
	// Platform holds the services the facade's routes answer from: the
	// resources, variables and secrets, and the job registry, flow user
	// state, object store and dispatcher. The engine that runs the steps
	// takes the same *Services, so that the runs it registers are the ones
	// the facade looks up. nil means empty services of the facade's own,
	// each field at its default (platform.Services): no resource or
	// variable is found, the registry knows only the facade's invocations,
	// an object call answers 500, and no dispatch target is in the bundle.
	Platform *platform.Services
	// ResultPollsForAllJobs makes the result polls (GET
	// jobs_u/completed/get_result_maybe/{id} and get_result/{id}) answer
	// for every job of a live run that the job read answers for, as
	// Windmill does, and not only for the runs that the dispatcher started.
	// Off, the default, a job of windmill-lite's that the dispatcher did
	// not start answers 501.
	ResultPollsForAllJobs bool
}

// Facade is the platform facade: its routes and handlers, the registry of
// the invocations calls are attributed to, and its two transports. It is
// safe for concurrent use.
type Facade struct {
	policy   Policy
	maxBody  int64
	maxReply int64
	recorded func(string, []Record)
	answered func(string, Record)
	platform *platform.Services
	allPolls bool
	routes   *routeTable
	handlers map[string]Handler
	warm     *reservation
	tcp      *listener

	mu     sync.Mutex
	invs   map[string]*entry
	tokens map[string]*tokenUse
	stray  []*Record
}

// tokenUse is who a token names: the one live registration that carries
// it, or none (e nil) once a second has carried it while the first was
// live, until every registration that carried it has ended.
type tokenUse struct {
	e    *entry
	live int
}

// entry is one registered invocation.
type entry struct {
	caller Caller
	token  string
	calls  []*Record
	ended  bool
	// endJob ends the invocation's job in the job registry.
	endJob func()
	// inflight counts the calls being answered; idle is closed and
	// replaced when it drops to zero.
	inflight int
	idle     chan struct{}
}

// New returns a facade with its two loopback origins: one where nothing
// listens, for warm and host-mode processes, whose fetches the harness
// intercepts, and one that listens, for fresh processes. Close releases
// them.
func New(cfg Config) (*Facade, error) {
	f := &Facade{
		policy:   cfg.Policy,
		maxBody:  cfg.MaxBody,
		maxReply: cfg.MaxReplyBody,
		recorded: cfg.Recorded,
		answered: cfg.Answered,
		platform: cfg.Platform,
		allPolls: cfg.ResultPollsForAllJobs,
		routes:   defaultRoutes,
		handlers: map[string]Handler{},
		invs:     map[string]*entry{},
		tokens:   map[string]*tokenUse{},
	}
	if f.policy == "" {
		f.policy = PolicyFail
	}
	if f.maxBody == 0 {
		f.maxBody = 512 << 20
	}
	if f.maxReply <= 0 {
		f.maxReply = harness.MaxPlatformBody(0)
	}
	if f.platform == nil {
		f.platform = &platform.Services{}
	}
	f.serveJobs()
	f.serveProviders()
	f.serveResourceWrites()
	f.serveDispatch()
	f.serveObjects()
	var err error
	if f.warm, err = reserve(); err != nil {
		return nil, err
	}
	if f.tcp, err = listen(f); err != nil {
		f.warm.close()
		return nil, err
	}
	return f, nil
}

// Close releases the facade's origins: the listening one stops serving.
func (f *Facade) Close() error {
	f.warm.close()
	return f.tcp.close()
}

// Policy returns the facade's 501 policy.
func (f *Facade) Policy() Policy { return f.policy }

// WarmOrigin is the origin for warm and host-mode processes: a loopback
// port that the facade holds but where nothing listens, so the kernel
// refuses every connection to it, and the only way to reach the facade is
// a fetch the harness intercepts (ADR 0007, ADR 0001 §5a).
func (f *Facade) WarmOrigin() string { return f.warm.origin }

// FreshOrigin is the origin for fresh processes: a loopback port where the
// facade listens, and attributes each call by the token it carries.
func (f *Facade) FreshOrigin() string { return f.tcp.origin }

// Handle registers the handler of an operation, by its operationId in the
// API's schema. A call to an operation with no handler answers 501.
// Handlers are registered before any process reaches the facade: Handle is
// not safe for concurrent use with calls.
func (f *Facade) Handle(operation string, h Handler) {
	if _, ok := f.routes.byOp[operation]; !ok {
		panic("facade: no operation " + operation)
	}
	f.handlers[operation] = h
}

// Session is one invocation's registration with the facade.
type Session struct {
	f *Facade
	e *entry
}

// Register makes an invocation known to the facade before it runs, so
// that its calls are attributed to it: by its id on the intercepted path,
// and by its token (WM_TOKEN in env) over TCP. A token that two live
// invocations carry names neither, and goes on naming none until every
// registration that carried it has ended; a later one is then its sole
// owner. Executor registers each invocation it runs. The invocation is a
// script job of the job registry (D3) until it ends: its job id is
// WM_JOB_ID (id when unset), its root WM_ROOT_JOB_ID, and the flow scopes
// it runs in become known with it, held by run, whose view renders its
// record (WA-19).
func (f *Facade) Register(id, run string, env map[string]string) *Session {
	return f.register(id, run, env, nil, nil, nil, nil)
}

// register is Register for an invocation whose run chose its own platform
// services, p (Caller.Platform), or none, and whose run has the identity
// host (Caller.Host), when the invocation names it. ctx is the
// invocation's context and mutated its run's mark of a write, each nil
// for none (Caller). The caller takes host
// from its invocation, never from a lookup by its job id, which an
// InvocationEnv hook may change and another live invocation may share. Its
// job registers with host, and a job of an invocation that names no host
// takes its run's. A job id that a job of another workspace holds, which
// only such a hook can give it, leaves that job alone: the invocation's job
// registers under the invocation's own id instead.
func (f *Facade) register(id, run string, env map[string]string, p *platform.Services, host *platform.Host, ctx context.Context, mutated func()) *Session {
	e := &entry{caller: Caller{ID: id, Run: run, Env: env, Platform: p, ctx: ctx, mutated: mutated}, token: env["WM_TOKEN"], idle: make(chan struct{})}
	var registered platform.Host
	if host != nil {
		e.caller.Host, registered = *host, *host
	}
	job := env["WM_JOB_ID"]
	if job == "" {
		job = id
	}
	jobs := f.platform.JobRegistry()
	j := platform.Job{ID: job, Kind: platform.JobScript, Root: env["WM_ROOT_JOB_ID"], Path: env["WM_JOB_PATH"], Env: env, Run: run, Host: registered}
	end, ok := platform.BeginExclusive(jobs, j)
	if !ok && job != id {
		j.ID = id
		end, ok = platform.BeginExclusive(jobs, j)
	}
	if !ok {
		end = func() {}
	}
	e.endJob = end
	f.mu.Lock()
	f.invs[id] = e
	if e.token != "" {
		if u := f.tokens[e.token]; u != nil {
			u.e = nil
			u.live++
		} else {
			f.tokens[e.token] = &tokenUse{e: e, live: 1}
		}
	}
	f.mu.Unlock()
	return &Session{f: f, e: e}
}

// End ends the invocation's registration when it has settled: a later call
// with its token, or attributed to it by id, answers 401. Its record stays
// until Release.
func (s *Session) End() {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.e.ended {
		return
	}
	s.e.ended = true
	s.e.endJob()
	if u := f.tokens[s.e.token]; s.e.token != "" && u != nil {
		if u.live--; u.live == 0 {
			delete(f.tokens, s.e.token)
		} else if u.e == s.e {
			u.e = nil
		}
	}
}

// Release drops the invocation's record, after handing it to the
// facade's Recorded callback, once. It ends the registration too.
func (s *Session) Release() {
	s.End()
	f := s.f
	f.mu.Lock()
	if f.invs[s.e.caller.ID] != s.e {
		f.mu.Unlock()
		return
	}
	delete(f.invs, s.e.caller.ID)
	calls := copyRecords(s.e.calls)
	f.mu.Unlock()
	if f.recorded != nil {
		f.recorded(s.e.caller.ID, calls)
	}
}

// Calls returns the calls recorded against the invocation so far, in the
// order the facade accepted them.
func (s *Session) Calls() []Record {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	return copyRecords(s.e.calls)
}

// Unsupported waits until no call of the invocation is being answered, or
// ctx ends, and returns the names of its unsupported calls, in order:
// "<METHOD> <route template>" as the 501 named each.
func (s *Session) Unsupported(ctx context.Context) []string {
	names, _ := s.unsupported(ctx)
	return names
}

// unsupported is Unsupported, with the message of the first unsupported
// call.
func (s *Session) unsupported(ctx context.Context) (names []string, message string) {
	f, e := s.f, s.e
	for {
		f.mu.Lock()
		if e.inflight == 0 || ctx.Err() != nil {
			for _, r := range e.calls {
				if r.Unsupported {
					if names == nil {
						message = r.Message
					}
					names = append(names, r.name())
				}
			}
			f.mu.Unlock()
			return names, message
		}
		idle := e.idle
		f.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
		}
	}
}

// Stray returns the latest calls that could be attributed to no
// invocation (an unknown or ended token, an unknown invocation id), at
// most maxStray of them. Each was answered 401.
func (f *Facade) Stray() []Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copyRecords(f.stray)
}

// maxStray bounds the stray calls a facade keeps.
const maxStray = 256

func copyRecords(rs []*Record) []Record {
	out := make([]Record, len(rs))
	for i, r := range rs {
		out[i] = *r
		out[i].Headers = cloneMap(r.Headers)
		out[i].Body = slices.Clone(r.Body)
	}
	return out
}

func cloneMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// request is a call as a transport received it, before attribution.
type request struct {
	method, url string
	headers     map[string]string
	body        []byte
}

// accept attributes and records a call without blocking, and returns the
// function that answers it. byID names the invocation the harness
// attributed an intercepted call to; otherwise the call is attributed by
// its bearer token. The decision that a call is unsupported is made here,
// in the transport's order, so that the 501 policy sees every call that
// arrived before its invocation's outcome. Both transports answer through
// it, so they give a client the same reply: without a body where the
// request's method or the reply's status forbids one (bodyless).
func (f *Facade) accept(req request, byID string, intercepted bool) func(context.Context) Reply {
	serve := f.route(req, byID, intercepted)
	return func(ctx context.Context) Reply {
		rep := serve(ctx)
		if bodyless(req.method, rep.Status) {
			rep.Body = nil
		}
		return rep
	}
}

// bodyless reports whether a reply to method with status carries no body:
// the answer to HEAD, and a null-body status of the Fetch standard (204,
// 205, 304), which a Response cannot be built with a body for.
func bodyless(method string, status int) bool {
	return method == "HEAD" || status == 204 || status == 205 || status == 304
}

// route is accept without the body rule.
func (f *Facade) route(req request, byID string, intercepted bool) func(context.Context) Reply {
	u, err := url.Parse(req.url)
	if err != nil {
		u = &url.URL{Path: req.url}
	}
	rec := &Record{Method: req.method, Path: u.EscapedPath(), Query: u.RawQuery, Headers: cloneMap(req.headers), Body: req.body}
	f.mu.Lock()
	var e *entry
	if intercepted {
		e = f.invs[byID]
	} else if tok, ok := bearer(req.headers["authorization"]); ok && f.tokens[tok] != nil {
		e = f.tokens[tok].e
	}
	if e == nil || e.ended {
		rec.Status = 401
		if f.stray = append(f.stray, rec); len(f.stray) > maxStray {
			f.stray = f.stray[len(f.stray)-maxStray:]
		}
		f.mu.Unlock()
		return fixed(text(401, UnknownToken))
	}
	rec.Inv, rec.Registration = e.caller.ID, RegistrationKey(e.token)
	e.calls = append(e.calls, rec)
	call := &Call{Caller: &e.caller, Method: req.method, Path: rec.Path, Query: u.Query(), RawQuery: u.RawQuery, Headers: rec.Headers, Body: req.body}
	api, isAPI := strings.CutPrefix(rec.Path, "/api/")
	var h Handler
	if isAPI {
		if r, params, ok := f.routes.match(req.method, "/"+api); ok {
			call.Route, call.Params, rec.Route = r, params, r.Name()
			h = f.handlers[r.Operation]
		}
	}
	if call.Route != nil && authenticated(call.Route) && !ownWorkspace(call) {
		rec.Status = 401
		answered := f.answer(rec)
		f.mu.Unlock()
		answered()
		return fixed(text(401, Unauthorized))
	}
	if h == nil {
		rec.Status, rec.Unsupported, rec.Message = 501, true, UnsupportedPrefix+rec.name()
		answered := f.answer(rec)
		f.mu.Unlock()
		answered()
		return fixed(text(501, rec.Message))
	}
	e.inflight++
	f.mu.Unlock()
	return func(ctx context.Context) (rep Reply) {
		// However the handler ends, its answer is the reply both transports
		// send and the record keeps, and the call stops counting as in
		// flight: a handler that panics or answers a status no response can
		// carry gets a 502 in its place, so one bad handler neither fails
		// the harness nor holds its invocation's outcome until the step's
		// context ends.
		defer func() {
			if p := recover(); p != nil {
				rep = Error{Variant: "BadGateway", Message: fmt.Sprintf("windmill-lite: the handler of %s failed: %v", call.Route.Name(), p)}.Reply()
			} else if rep.Status < 200 || rep.Status > 599 {
				rep = Error{Variant: "BadGateway", Message: fmt.Sprintf("windmill-lite: the handler of %s answered status %d", call.Route.Name(), rep.Status)}.Reply()
			} else if int64(len(rep.Body)) > f.maxReply {
				// Such as a resource whose interpolation repeats a large
				// value: every read fits, and the answer does not.
				rep = Error{Variant: "BadGateway", Message: fmt.Sprintf("windmill-lite: the answer to %s has %d bytes, over the %d that a step's reply carries", call.Route.Name(), len(rep.Body), f.maxReply)}.Reply()
			}
			f.mu.Lock()
			rec.Status = rep.Status
			rec.Warning = rep.Warning
			rec.Unsupported = rep.Status == 501 && !rep.forwarded
			if rec.Unsupported {
				rec.Message = unsupportedMessage(rec, rep)
			}
			if e.inflight--; e.inflight == 0 {
				close(e.idle)
				e.idle = make(chan struct{})
			}
			answered := f.answer(rec)
			f.mu.Unlock()
			answered()
		}()
		// The call's record carries a store failure; the run's own report
		// of one is for reads no call records.
		return h(platform.WithoutStoreFailureReport(ctx), call)
	}
}

// authenticated reports whether the API authenticates the caller of the
// route by its token, so that the token must be valid for the workspace
// the path names (WA-4): every route of a workspace (/w/{workspace}/…)
// but those of an unauthenticated group, whose segment after the
// workspace ends in _u. The reference names jobs_u, whose routes check no
// token and in which the path's workspace only scopes the job lookup; the
// API's other such group, apps_u (the routes of public apps), has no
// handler, so its calls keep their 501 whatever the workspace.
func authenticated(r *Route) bool {
	return len(r.segs) > 2 && r.segs[0] == "w" && r.segs[1] == "{workspace}" && !strings.HasSuffix(r.segs[2], "_u")
}

// ownWorkspace reports whether the workspace in c's path is its caller's,
// for which the caller's token is valid (WA-4), or c's path names none.
// The caller's workspace is its run's configured one (Caller.Host), and
// without one its WM_WORKSPACE, which an InvocationEnv hook may change.
// Such a hook then changes the workspace of a run without a configured
// one, as it always did, but not that of a run with one. A caller with
// neither is taken to be of every workspace.
func ownWorkspace(c *Call) bool {
	ws, ok := c.Params["workspace"]
	own := callerWorkspace(c)
	return !ok || own == "" || ws == own
}

// callerWorkspace is the workspace of c's caller (ownWorkspace), or "" for
// a caller of every workspace.
func callerWorkspace(c *Call) string {
	if c.Caller == nil {
		return ""
	}
	return cmp.Or(c.Caller.Host.Workspace, c.Caller.Env["WM_WORKSPACE"])
}

// answer returns the call to Answered for a record whose answer is
// decided, which the caller makes after releasing mu. Called with mu held,
// so the copy is consistent.
func (f *Facade) answer(rec *Record) func() {
	if f.answered == nil {
		return func() {}
	}
	c := copyRecords([]*Record{rec})[0]
	return func() { f.answered(c.Inv, c) }
}

// unsupportedMessage is what the 501 policy quotes of a handler's 501: its
// text/plain body, or the route's name when it has none.
func unsupportedMessage(rec *Record, rep Reply) string {
	if strings.HasPrefix(rep.Headers["content-type"], "text/plain") && len(rep.Body) > 0 {
		return string(rep.Body)
	}
	return UnsupportedPrefix + rec.name()
}

func bearer(h string) (string, bool) {
	tok, ok := strings.CutPrefix(h, "Bearer ")
	return strings.TrimSpace(tok), ok && strings.TrimSpace(tok) != ""
}

func fixed(r Reply) func(context.Context) Reply {
	return func(context.Context) Reply { return r }
}

func text(status int, body string) Reply {
	return Reply{Status: status, Headers: map[string]string{"content-type": "text/plain"}, Body: []byte(body)}
}
