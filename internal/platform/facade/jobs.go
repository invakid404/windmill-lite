package facade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// The job routes of ADR 0007's services: the root lookup and the job
// reads of a live run, from the job registry (D3, [WA-19]); flow user
// state ([WA-14]); and the result polls of the runs a step dispatched, or
// with Config.ResultPollsForAllJobs of every job of a live run ([WA-15],
// [WA-V2]). Each route's job id is a UUID path parameter, which
// Windmill's web framework refuses with a 400 of its own before the
// handler runs when it is not one (pathUUID).
//
// [WA-14]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-14
// [WA-15]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-15
// [WA-19]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-19
// [WA-V2]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-v2
func (f *Facade) serveJobs() {
	f.Handle("getRootJobId", f.rootJobID)
	f.Handle("getJob", f.getJob)
	f.Handle("getJobArgs", f.getJobArgs)
	f.Handle("getFlowUserState", f.getFlowUserState)
	f.Handle("setFlowUserState", f.setFlowUserState)
	f.Handle("getCompletedJobResultMaybe", f.resultMaybe)
	f.Handle("getCompletedJobResult", f.result)
	f.Handle("restartFlowAtStep", restartFlow)
}

// restartFlow answers restartFlowAtStep, POST
// /w/{ws}/jobs/restart/f/{id} ([JE-19], [OR-21]), as the CE image answers
// it: restarting a flow is an enterprise feature (EE), so every request,
// whatever its id and body, answers 400 `Bad request: Restarting a flow is
// a feature only available in enterprise version`, and nothing restarts.
//
// [JE-19]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-19
// [OR-21]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/oracle.md#or-21
func restartFlow(context.Context, *Call) Reply {
	return Error{Variant: "BadRequest", Message: "Restarting a flow is a feature only available in enterprise version"}.Reply()
}

// noRows is the database's text for a lookup that expected a row and
// found none, which the root lookup answers as SqlErr (WA-19).
const noRows = "no rows returned by a query that expected to return at least one row"

// rootJobID answers getRootJobId, GET /w/{ws}/jobs_u/get_root_job_id/{id}
// ([WA-8], [WA-14], [WA-19]): the effective root of a job ([WA-V1]), as a JSON
// string, from the job registry: a job of a run that is still running, a
// flow scope one of its jobs runs in, the run itself, or a job of a run
// that has ended, which the registry still knows (platform.Registry). An
// id with no job in the path's workspace (one the registry does not know
// of, or a job looked up in a workspace other than the caller's) answers
// as Windmill answers an id with no job row: 400 `SqlErr: no rows
// returned by a query that expected to return at least one row`, without
// Windmill's Rust location (D14). The route checks no token ([WA-4]).
//
// [WA-8]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-8
// [WA-14]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-14
// [WA-19]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-19
// [WA-V1]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-v1
// [WA-4]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-4
func (f *Facade) rootJobID(ctx context.Context, c *Call) Reply {
	id, refused := pathUUID(c, "id", "id")
	if refused != nil {
		return *refused
	}
	if rep, ok := f.forward(ctx, c, id); ok {
		return rep
	}
	if ownWorkspace(c) {
		if root, ok := f.platform.RootJobIn(id, callerScope(c)); ok {
			return jsonReply(200, jsonString(root))
		}
	}
	return Error{Variant: "SqlErr", Message: noRows}.Reply()
}

// getJob answers getJob, GET /w/{ws}/jobs_u/get/{id} ([WA-19]): the
// record of a job of a live run, which the run that holds it renders
// (platform.Services.GetJob), with the fields windmill-lite serves.
// no_logs and no_code change nothing, since windmill-lite serves neither
// the logs nor the code that they leave out. An id that names no job, and
// any job looked up in a workspace other than the caller's, answer
// Windmill's 404 `Not found: Job not found at name <id>`, without its
// Rust location (D14). A job of a run that has ended (D22), and a job in a
// state whose record windmill-lite does not reproduce, answer 501 with the
// reason after the route's name, which the 501 policy quotes when it
// fails the step. The route checks no token ([WA-4]).
//
// [WA-19]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-19
// [WA-4]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-4
func (f *Facade) getJob(ctx context.Context, c *Call) Reply {
	return f.jobRead(ctx, c, "Job not found at name ", f.platform.GetJobIn)
}

// getJobArgs answers getJobArgs, GET /w/{ws}/jobs_u/get_args/{id}
// ([WA-19]): the stored arguments of a job of a live run, in jsonb's text
// output, as a flow job's input for a flow job. An id that names no job,
// and any job looked up in a workspace other than the caller's, answer
// Windmill's 404 `Not found: Job Args not found at name <id>`, without its
// location (D14); a job of a run that has ended answers 501 (D22), as
// getJob does.
//
// [WA-19]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-19
func (f *Facade) getJobArgs(ctx context.Context, c *Call) Reply {
	return f.jobRead(ctx, c, "Job Args not found at name ", f.platform.GetJobArgsIn)
}

// jobRead answers a job read of a live run: the id checked as the web
// framework checks it, the real Windmill's answer for a job that the
// remote dispatcher started there (forward), the 404 whose text starts
// with notFound for a job of no run or of another workspace, the 501 of a
// job windmill-lite does not answer for, or read's answer, which checks
// the job's workspace scope on the registry entry that it answers from.
func (f *Facade) jobRead(ctx context.Context, c *Call, notFound string, read func(id, scope string) ([]byte, error)) Reply {
	id, refused := pathUUID(c, "id", "id")
	if refused != nil {
		return *refused
	}
	if rep, ok := f.forward(ctx, c, id); ok {
		return rep
	}
	if !ownWorkspace(c) {
		return Error{Variant: "NotFound", Message: notFound + id}.Reply()
	}
	body, err := read(id, callerScope(c))
	var ns *platform.NotServed
	switch {
	case errors.As(err, &ns):
		return text(501, UnsupportedPrefix+c.Route.Name()+": "+ns.Reason)
	case err != nil:
		return answer(nil, err)
	}
	return jsonReply(200, body)
}

// getFlowUserState answers GET /w/{ws}/jobs/flow/user_states/{id}/{key}
// (WA-14): the value stored at key for the flow job, JSON null when there
// is none, when the job is not a live flow job, and when it has ended.
func (f *Facade) getFlowUserState(ctx context.Context, c *Call) Reply {
	id, refused := pathUUID(c, "id", "job_id")
	if refused != nil {
		return *refused
	}
	v, err := f.platform.FlowUserStateIn(ctx, id, c.Params["key"], callerScope(c))
	return answer(v, err)
}

// setFlowUserState answers POST /w/{ws}/jobs/flow/user_states/{id}/{key}
// ([WA-14]): the body, any JSON, checked as the framework checks a JSON
// body (jsonBody) after the id, is stored at key for the flow job, and
// the answer is the text `Flow job state updated`, typed as a handler's
// text answer; a job that is not a live flow job answers 404 `Not found:
// Flow job not found`.
//
// [WA-14]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-14
func (f *Facade) setFlowUserState(ctx context.Context, c *Call) Reply {
	id, refused := pathUUID(c, "id", "job_id")
	if refused == nil {
		refused = jsonBody(c)
	}
	if refused != nil {
		return *refused
	}
	if err := f.platform.SetFlowUserStateIn(ctx, id, c.Params["key"], c.Body, callerScope(c)); err != nil {
		return answer(nil, err)
	}
	return plainText(200, "Flow job state updated")
}

// resultMaybe answers getCompletedJobResultMaybe, GET
// /w/{ws}/jobs_u/completed/get_result_maybe/{id}, which waitJob polls
// (WA-15, WA-V2), for the runs the dispatcher started: completed, with its
// success and result; or not, with started null unless get_started=true
// asks for it. A UUID that names no job, and any job looked up in a
// workspace other than the caller's, answer as Windmill does for an id
// with no job row (WA-V2/a, /b, /d). By default, a job of
// windmill-lite's that the dispatcher did not start answers 501. With
// Config.ResultPollsForAllJobs, such a job of a live run answers alike
// from the run that holds it (polled, platform.Services.ResultPoll), as
// the oracle recorded it (fixture conformance/flows/client-api/result-polls):
// its state is the one that the job read's record shows, and a completed
// job's result is its whole stored result in jsonb's text output, which
// the job read's record replaces with a placeholder once it is too large.
func (f *Facade) resultMaybe(ctx context.Context, c *Call) Reply {
	id, refused := pathUUID(c, "id", "id")
	if refused != nil {
		return *refused
	}
	var out struct {
		Started   *bool           `json:"started"`
		Success   *bool           `json:"success"`
		Completed bool            `json:"completed"`
		Result    json.RawMessage `json:"result"`
	}
	if rep, ok := f.forward(ctx, c, id); ok {
		return rep
	}
	out.Result = json.RawMessage("null")
	asked := c.Query.Get("get_started") == "true"
	r, ok, err := f.dispatched(ctx, c, id)
	record, classified := false, false
	if err == nil && !ok {
		if r, ok, classified, refused = f.polled(c, id); refused != nil {
			return *refused
		}
		record = ok
	}
	switch {
	case err != nil:
		return answer(nil, err)
	case record && r.Completed:
		// The run gives the whole stored result in jsonb's text output,
		// which the answer embeds as it is, as Windmill's does;
		// json.Marshal would compact it and escape <, > and &.
		return jsonReply(200, fmt.Appendf(nil, `{"started":true,"success":%t,"completed":true,"result":%s}`, r.Success, r.Result))
	case ok && r.Completed:
		started := true
		out.Started, out.Success, out.Completed, out.Result = &started, &r.Success, true, r.Result
	case ok:
		if asked {
			out.Started = &r.Started
		}
	default:
		if !classified && f.known(c, id) {
			return text(501, UnsupportedPrefix+c.Route.Name())
		}
		if asked {
			out.Started = new(bool)
		}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return answer(nil, err)
	}
	return jsonReply(200, body)
}

// result answers getCompletedJobResult, GET
// /w/{ws}/jobs_u/completed/get_result/{id} (WA-15, WA-19): the result of
// a run the dispatcher started, once it has completed, failed or not. One
// that has not completed, a UUID that names no job, and any job looked up
// in a workspace other than the caller's answer 404 `Not found: Completed
// Job not found at name <id>` (WA-15/e, WA-19/d), without Windmill's
// parenthesised Rust location (D14). A job of windmill-lite's that the
// dispatcher did not start answers 501 by default, as resultMaybe's does.
// With Config.ResultPollsForAllJobs such a job of a live run answers from
// the run that holds it: its whole stored result in jsonb's text output
// once it has completed, the 404 before.
func (f *Facade) result(ctx context.Context, c *Call) Reply {
	id, refused := pathUUID(c, "id", "id")
	if refused != nil {
		return *refused
	}
	if rep, ok := f.forward(ctx, c, id); ok {
		return rep
	}
	r, ok, err := f.dispatched(ctx, c, id)
	classified := false
	if err == nil && !ok {
		if r, ok, classified, refused = f.polled(c, id); refused != nil {
			return *refused
		}
	}
	switch {
	case err != nil:
		return answer(nil, err)
	case ok && r.Completed:
		return jsonReply(200, r.Result)
	case !ok && !classified && f.known(c, id):
		return text(501, UnsupportedPrefix+c.Route.Name())
	}
	return Error{Variant: "NotFound", Message: "Completed Job not found at name " + id}.Reply()
}

// forward answers a job read or result poll of a job that the remote
// dispatcher started on a real Windmill (platform.RemoteDispatcher) with
// that Windmill's answer, unchanged: the call goes there with the step's
// path and query, for a job started in the workspace of c's path by a run
// of the caller's workspace scope. It returns false, having sent nothing,
// for any other id, which the route then answers as it always does. The
// request ends when the step's invocation does.
func (f *Facade) forward(ctx context.Context, c *Call, id string) (Reply, bool) {
	r := f.platform.Remote
	if r == nil || !ownWorkspace(c) {
		return Reply{}, false
	}
	ctx, done := c.Caller.within(ctx)
	defer done()
	fw, err := r.Forward(ctx, id, c.Params["workspace"], callerScope(c), c.Path, c.Query.Encode())
	switch {
	case err != nil:
		return answer(nil, err), true
	case fw == nil:
		return Reply{}, false
	}
	return forwardedReply(fw), true
}

// dispatched returns the state of a run the dispatcher started, looked up
// in the workspace of c's path: a run in no other workspace than the
// caller's, dispatched by a run of the caller's workspace scope.
func (f *Facade) dispatched(ctx context.Context, c *Call, id string) (platform.JobResult, bool, error) {
	d := f.platform.Dispatcher
	if d == nil || !ownWorkspace(c) {
		return platform.JobResult{}, false, nil
	}
	return d.Result(ctx, id, callerScope(c))
}

// polled returns the state of a job of a live run for the result polls,
// with Config.ResultPollsForAllJobs set (platform.Services.ResultPollIn):
// classified is false when the option is off or the path's workspace is
// not the caller's, and ok is false when the registry does not know the
// job, or, with the services' own registry, knows it in another workspace
// than the caller's. A poll that classified the id answers from that one lookup alone,
// so the registry is not asked again. A job that the job read does not
// serve refuses the poll with that read's 501, the reason after the
// route's name: a job of a run that has ended (platform.ErrEndedRun), or
// one in a state whose record windmill-lite does not reproduce, such as a
// canceled job or a flow job that ended canceled.
func (f *Facade) polled(c *Call, id string) (r platform.JobResult, ok, classified bool, refused *Reply) {
	if !f.allPolls || !ownWorkspace(c) {
		return platform.JobResult{}, false, false, nil
	}
	r, ok, err := f.platform.ResultPollIn(id, callerScope(c))
	var ns *platform.NotServed
	switch {
	case errors.As(err, &ns):
		reply := text(501, UnsupportedPrefix+c.Route.Name()+": "+ns.Reason)
		return platform.JobResult{}, false, true, &reply
	case err != nil:
		reply := answer(nil, err)
		return platform.JobResult{}, false, true, &reply
	}
	return r, ok, true, nil
}

// known reports whether the job registry knows the job id names, looked
// up in the workspace of c's path, for a caller of the job's workspace
// scope.
func (f *Facade) known(c *Call, id string) bool {
	return ownWorkspace(c) && f.platform.KnownIn(id, callerScope(c))
}

// callerScope is the workspace scope of c's caller: the effective
// workspace of its run (Caller.Host). The job routes find only the jobs of
// runs of that scope, and answer for a job of another as for an unknown
// id, as Windmill answers for a job of another workspace ([WA-V2]).
// Without a configured workspace every job and caller has DefaultHost's,
// and the routes answer as for one workspace.
//
// [WA-V2]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-v2
func callerScope(c *Call) string {
	return c.Caller.Host.EffectiveWorkspace()
}

func jsonString(s string) []byte {
	b, _ := json.Marshal(s)
	return b
}

func jsonReply(status int, body []byte) Reply {
	return Reply{Status: status, Headers: map[string]string{"content-type": "application/json"}, Body: body}
}
