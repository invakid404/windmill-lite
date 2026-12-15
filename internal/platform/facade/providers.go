package facade

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// The resource and variable reads of ADR 0007's services, which the
// facade answers from Config.Platform: the three resource-read contracts
// of [WA-40] kept apart, with Windmill's statuses and bodies ([WA-10] to
// [WA-12], [WA-42]); and the update of a variable's value ([WA-11]), when the
// variable service takes writes. Creating a variable is not served, and
// answers 501; the resource writes of state are resources.go's.
//
// With remote reads (platform.Services.RemoteReads), a read of a path that
// no local source holds goes to the real Windmill, inside the services.
// The exists checks of such a path, and the resource listing, are sent
// there as the step made them, and answered with Windmill's answer
// unchanged; without remote reads the listing answers 501. The writes never
// go there.
//
// [WA-40]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-40
// [WA-10]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-10
// [WA-12]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-12
// [WA-42]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-42
// [WA-11]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-11
func (f *Facade) serveProviders() {
	f.Handle("getResourceValueInterpolated", f.resourceInterpolated)
	f.Handle("getResourceValue", f.resourceRaw)
	f.Handle("existsResource", f.resourceExists)
	f.Handle("listResource", f.resourceList)
	f.Handle("getVariableValue", f.variableValue)
	f.Handle("existsVariable", f.variableExists)
	f.Handle("updateVariable", f.variableUpdate)
}

// resourceInterpolated answers GET /w/{ws}/resources/get_value_interpolated/{path}
// ([WA-12]): contract (b). Without job_id, as the stock clients call it,
// $WM_* strings stay literal. A job_id that is not a UUID is refused
// before the read, whatever the value holds, as Windmill's web framework
// refuses the query string (queryUUID). With a UUID, the job is looked up
// in the job registry only when the walk meets a $WM_* string, as
// Windmill looks it up, and those strings are then its stored fields
// (platform.ReadJobEnv): a value without one reads as if no job_id had
// been sent. The job must be live and of the path's workspace, else the
// read answers 404 `Not found: Job not found at name <id>`; a live flow
// job, whose job variables the registry does not keep, answers 501.
// allow_cache is ignored: windmill-lite caches nothing ([WA-12], caching).
//
// [WA-12]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-12
func (f *Facade) resourceInterpolated(ctx context.Context, c *Call) Reply {
	id, refused := queryUUID(c, "job_id")
	if refused != nil {
		return *refused
	}
	ctx, done := reading(ctx, c, f.providers(c))
	defer done()
	var job platform.JobLookup
	if id != "" {
		job = func() (map[string]string, error) {
			return f.platform.ReadJobEnvIn(id, c.Params["workspace"], callerScope(c))
		}
	}
	body, err := f.providers(c).InterpolatedResourceOf(ctx, c.Params["path"], job)
	if errors.Is(err, platform.ErrNoJobVariables) {
		return text(501, UnsupportedPrefix+c.Route.Name()+" with the job_id of a flow job")
	}
	return answer(body, err)
}

// resourceRaw answers GET /w/{ws}/resources/get_value/{path}: contract
// (a), nothing resolved.
func (f *Facade) resourceRaw(ctx context.Context, c *Call) Reply {
	s := f.providers(c)
	ctx, done := reading(ctx, c, s)
	defer done()
	body, err := s.RawResource(ctx, c.Params["path"])
	return answer(body, err)
}

// resourceExists answers GET /w/{ws}/resources/exists/{path}: true when a
// local source holds the path; else, with remote reads, the real
// Windmill's answer.
func (f *Facade) resourceExists(ctx context.Context, c *Call) Reply {
	s := f.providers(c)
	ctx, done := reading(ctx, c, s)
	defer done()
	ok, err := s.ResourceExists(ctx, c.Params["path"])
	if err == nil && !ok {
		if rep, sent := forwardRead(ctx, c, s); sent {
			return rep
		}
	}
	return answer(boolJSON(ok), err)
}

// resourceList answers GET /w/{ws}/resources/list, with its query, such as
// resource_type, page and per_page, from the real Windmill, unchanged.
// windmill-lite lists no resource itself: without remote reads it answers
// 501.
func (f *Facade) resourceList(ctx context.Context, c *Call) Reply {
	s := f.providers(c)
	ctx, done := reading(ctx, c, s)
	defer done()
	if rep, sent := forwardRead(ctx, c, s); sent {
		return rep
	}
	return unsupported(c)
}

// forwardRead sends c's own path and query to the real Windmill of s's
// remote reads, and returns the reply to the step: Windmill's answer, or
// the error of a request that got none. It returns false, with nothing
// sent, when s has no remote reads.
func forwardRead(ctx context.Context, c *Call, s *platform.Services) (Reply, bool) {
	fw, err := s.ForwardRead(ctx, c.Path, c.RawQuery)
	switch {
	case err != nil:
		return answer(nil, err), true
	case fw == nil:
		return Reply{}, false
	}
	return forwardedReply(fw), true
}

// reading returns the context of a read of c that may go to the real
// Windmill of s's remote reads: ctx, which then also ends with c's
// invocation (Caller.within). Each such read, and each that its
// interpolation makes, goes there in c's workspace: its caller's, which
// the facade checked c's path against (ownWorkspace), else the one c's
// path names, as the listing and the exists checks that go there do
// (platform.WithReadWorkspace).
func reading(ctx context.Context, c *Call, s *platform.Services) (context.Context, func()) {
	if s == nil || s.RemoteReads == nil {
		return ctx, func() {}
	}
	ctx = platform.WithReadWorkspace(ctx, cmp.Or(callerWorkspace(c), c.Params["workspace"]))
	return c.Caller.within(ctx)
}

// variableValue answers GET /w/{ws}/variables/get_value/{path} (WA-11):
// the value as a JSON string, a secret's plaintext through Secrets and
// the value resolvers.
func (f *Facade) variableValue(ctx context.Context, c *Call) Reply {
	s := f.providers(c)
	ctx, done := reading(ctx, c, s)
	defer done()
	v, err := s.VariableValue(ctx, c.Params["path"])
	if err != nil {
		return answer(nil, err)
	}
	return answer(platform.JSONString(v), nil)
}

// variableUpdate answers POST /w/{ws}/variables/update/{path} ([WA-11]).
// Its body is the API's EditVariable, checked as Windmill's web framework
// checks a JSON body (jsonBody), then as an object: a body that parses
// but is not one answers 422 `Failed to deserialize the JSON body into
// the target type: <message>`, whose message is windmill-lite's. Of the
// body, the value and is_secret are applied (platform.Services.UpdateVariable,
// which gives a missing variable's 404 and the refusal of a secrecy
// change without a value); description is not kept, since the services
// hold none. A rename (a path other than the route's) and a value already
// encrypted (already_encrypted=true) are not served, and nor is any
// update when the variable service is read-only: each answers 501.
//
// The answer is Windmill's: 200, text/plain; charset=utf-8,
// `variable <path> updated (npath: "<path>")`, the parenthesis naming the
// path after the update, quoted with " and \ escaped. The stock clients
// never show it to a script: TS setVariable asks variables/exists first,
// then updates or creates, and resolves to undefined.
//
// [WA-11]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-11
func (f *Facade) variableUpdate(ctx context.Context, c *Call) Reply {
	path := c.Params["path"]
	if refused := jsonBody(c); refused != nil {
		return *refused
	}
	var edit struct {
		Path     *string `json:"path"`
		Value    *string `json:"value"`
		IsSecret *bool   `json:"is_secret"`
	}
	if !bytes.HasPrefix(bytes.TrimLeft(c.Body, " \t\r\n"), []byte("{")) || json.Unmarshal(c.Body, &edit) != nil {
		return plainText(422, "Failed to deserialize the JSON body into the target type: windmill-lite: the body is not an EditVariable object")
	}
	if c.Query.Get("already_encrypted") == "true" || edit.Path != nil && *edit.Path != path {
		return text(501, UnsupportedPrefix+c.Route.Name())
	}
	switch err := f.providers(c).UpdateVariable(ctx, path, edit.Value, edit.IsSecret); {
	case errors.Is(err, platform.ErrReadOnlyVariables):
		return text(501, UnsupportedPrefix+c.Route.Name())
	case err != nil:
		return answer(nil, err)
	}
	return plainText(200, "variable "+path+" updated (npath: "+quotePath(path)+")")
}

// quotePath quotes a variable's path as an update's answer names it: in
// double quotes, with " and \ escaped by a backslash.
func quotePath(p string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p) + `"`
}

// variableExists answers GET /w/{ws}/variables/exists/{path}, as
// resourceExists.
func (f *Facade) variableExists(ctx context.Context, c *Call) Reply {
	s := f.providers(c)
	ctx, done := reading(ctx, c, s)
	defer done()
	ok, err := s.VariableExists(ctx, c.Params["path"])
	if err == nil && !ok {
		if rep, sent := forwardRead(ctx, c, s); sent {
			return rep
		}
	}
	return answer(boolJSON(ok), err)
}

func boolJSON(b bool) []byte {
	out, _ := json.Marshal(b)
	return out
}

// providers is the services the resource and variable routes answer c
// from: those its caller's run chose (H13), or the facade's.
func (f *Facade) providers(c *Call) *platform.Services {
	if c.Caller != nil && c.Caller.Platform != nil {
		return c.Caller.Platform
	}
	return f.platform
}

// answer is a read's reply: the JSON body, or the error as the API
// renders it (WA-42). A failure of the resource store also asks the run's
// trace to warn of it (Reply.Warning).
func answer(body []byte, err error) Reply {
	var pe *platform.Error
	switch {
	case errors.As(err, &pe):
		rep := Error(*pe).Reply()
		if pe.StoreFailure {
			rep.Warning = pe.Body()
		}
		// A real Windmill's own error answer is passed on as it came.
		rep.forwarded = pe.Upstream
		return rep
	case err != nil:
		return Error{Variant: "InternalErr", Message: err.Error()}.Reply()
	}
	return Reply{Status: 200, Headers: map[string]string{"content-type": "application/json"}, Body: body}
}
