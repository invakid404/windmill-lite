package platform

import (
	"context"
	"encoding/json"
)

// DispatchKind is what a dispatch names its target by (WA-15): a script's
// path (`jobs/run/p`), a flow's path (`jobs/run/f`), or a script's hash
// (`jobs/run/h`).
type DispatchKind string

const (
	DispatchScript DispatchKind = "script"
	DispatchFlow   DispatchKind = "flow"
	DispatchHash   DispatchKind = "hash"
)

// Dispatch is one asynchronous run a step submits with runScript*Async,
// runFlowAsync or their synchronous forms (ADR 0007, WA-15).
type Dispatch struct {
	Kind DispatchKind
	// Target is the script's or the flow's path, or the script's hash.
	Target string
	// Args is the request's body, the run's arguments as JSON text.
	Args json.RawMessage
	// ParentJob and RootJob are the query's parent_job and root_job, ""
	// when absent; Tag its tag; ScheduledInSecs its scheduled_in_secs, 0
	// when absent.
	ParentJob, RootJob, Tag string
	ScheduledInSecs         int64
	// Caller is the job variables of the invocation that dispatched it.
	Caller map[string]string
	// Host is the identity of the dispatching invocation's run (Job.Host),
	// which the dispatched run takes: its workspace, as the user's.
	Host Host
	// Workspace is the workspace that the dispatch's path names,
	// /w/{workspace}/jobs/run/…, which the facade has checked is the
	// caller's own. A remote dispatcher starts the job in it.
	Workspace string
	// Query is the dispatch's query string as the step sent it, escaped.
	// A remote dispatcher forwards the parameters that the local dispatch
	// reads, tag, scheduled_in_secs, parent_job and root_job, each as
	// sent, an empty tag or a scheduled_in_secs of 0 included, but for a
	// link that names one of the step's own jobs.
	Query string
	// Mutated, when set, marks the dispatching invocation's run as one that
	// may have made a write outside windmill-lite. The facade sets it only
	// on a dispatch that it hands to the remote dispatcher, which calls it
	// once the request may have been sent, whatever comes back. A local
	// dispatch carries none, so it holds no reference to the run.
	Mutated func()
}

// JobResult is the state of a dispatched job, as getResultMaybe and
// waitJob read it (WA-V2): whether it has started, and once it has
// completed whether it succeeded and its result, as stored JSON text (a
// failed job's is its failure value, {"error": …}).
type JobResult struct {
	Started   bool
	Completed bool
	Success   bool
	Result    json.RawMessage
}

// Dispatcher is the dispatcher of ADR 0007: it starts the runs that steps
// dispatch, and answers the result polls for them. The default runs the
// target from the bundle as a separate run of the same runtime
// (engine.Dispatcher); a host's may route elsewhere.
type Dispatcher interface {
	// Dispatch starts the run and returns its job id, a UUID. A target
	// that is not a root of the bundle fails with *NotInBundleError,
	// which fails the dispatching step with UnsupportedPlatformCall
	// (ADR 0001 §5a).
	Dispatch(ctx context.Context, d Dispatch) (string, error)
	// Result returns the state of the job id names, and false when the
	// dispatcher did not start it, or started it for a dispatch whose
	// Host's effective workspace (Host.EffectiveWorkspace) is not
	// workspace: a caller of another workspace scope finds no such job.
	// A workspace of "" finds the job of any scope.
	Result(ctx context.Context, id, workspace string) (JobResult, bool, error)
}

// Forwarded is the answer of a real Windmill to a call that windmill-lite
// forwarded there (ADR 0007, remote dispatch): its status, its
// Content-Type ("" when it sent none) and its body, which the facade
// passes on to the step unchanged.
type Forwarded struct {
	Status      int
	ContentType string
	Body        []byte
}

// RemoteDispatcher starts on a real Windmill the dispatches whose target
// the host sends there, a target that is not a root of the bundle, and
// forwards the job reads and result polls of the jobs that it started
// there (ADR 0007, remote dispatch). The facade asks it only after the
// Dispatcher refused a target with *NotInBundleError, so the bundle
// decides first. It is safe for concurrent use.
type RemoteDispatcher interface {
	// Dispatch starts d on the real Windmill when the host sends d's target
	// there, and returns Windmill's answer, whatever its status. It returns
	// nil and no error, having sent nothing, for a target that the host does
	// not send there. An error is an answer that never came or that no
	// step may get, a *Error: 503 when nothing was sent, 504 when the
	// request may have been sent and no whole answer came, 502 for an
	// answer that holds the token or that a step's reply cannot carry.
	// d.Mutated is called once the request may have been sent.
	Dispatch(ctx context.Context, d Dispatch) (*Forwarded, error)
	// Forward sends a job read or result poll of the job id to the real
	// Windmill: a GET of path, the step's own path under /api, escaped, with
	// query, encoded. It does so only for an id that the dispatcher started
	// in workspace for a dispatch of workspace scope scope, and returns nil
	// and no error, having sent nothing, for any other. Its errors are
	// Dispatch's.
	Forward(ctx context.Context, id, workspace, scope, path, query string) (*Forwarded, error)
}

// NotInBundleError is a dispatch whose target is not a root of the bundle
// (ADR 0001 §5a, ADR 0002's host contract): the dispatching step fails
// with UnsupportedPlatformCall, `dispatch target not in bundle: <path>`.
type NotInBundleError struct {
	// Target is the path, or the hash, the dispatch named.
	Target string
}

func (e *NotInBundleError) Error() string { return "dispatch target not in bundle: " + e.Target }
