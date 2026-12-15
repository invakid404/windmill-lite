// Package remote is the remote dispatcher of ADR 0007: it starts on a real
// Windmill the jobs that steps dispatch to targets outside the bundle,
// when the host names those targets, and forwards the job reads and result
// polls of the jobs that it started there. It sends each request with the
// host's token, which no step sees, and never sends windmill-lite's own
// job ids as a job's links.
package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// DefaultTimeout bounds each request when Config.Timeout is zero.
const DefaultTimeout = 30 * time.Second

// MaxJobs is how many of the jobs that it started a Dispatcher remembers,
// the latest ones, for the job reads and result polls that it forwards.
const MaxJobs = 4096

// maxAnswer bounds the body of an answer that the dispatcher passes on:
// 512 MiB, the largest message of the harness protocol (ADR 0004).
const maxAnswer = 512 << 20

// Config configures a Dispatcher.
type Config struct {
	// URL is the base URL of the real Windmill, as CheckURL gives it: the
	// API is at URL + "/api".
	URL string
	// Token is the token of the requests, sent as a bearer token. It is
	// never in an error that the dispatcher returns.
	Token string
	// Targets are the dispatch targets that go to the real Windmill, each
	// one that CheckTarget accepts (Matches).
	Targets []string
	// Timeout bounds each request, from its start to the end of its
	// answer's body; zero means DefaultTimeout.
	Timeout time.Duration
	// Client, when set, sends the requests, such as one with a proxy or
	// its own TLS settings. The dispatcher uses a copy that never follows
	// a redirect. nil means a client of the dispatcher's own.
	Client *http.Client
}

// CheckURL returns the base URL of a real Windmill as Config.URL takes it,
// without a trailing slash, or the reason that it refuses u. It accepts an
// http or https URL with a host, and with a path prefix or none, such as
// https://windmill.example.com or https://example.com/windmill. It refuses
// one that is not valid UTF-8, holds a space or a control character, or has
// user information, a query or a fragment, an empty one included. The
// reason never repeats u, which can hold a secret in those parts.
func CheckURL(u string) (string, string) {
	switch {
	case u == "":
		return "", "it is empty"
	case !utf8.ValidString(u):
		return "", "it is not valid UTF-8"
	case strings.ContainsFunc(u, func(r rune) bool { return r <= ' ' || r >= 0x7f && r <= 0x9f }):
		return "", "it holds a space or a control character"
	case strings.Contains(u, "@"):
		return "", "it has user information"
	case strings.Contains(u, "?"):
		return "", "it has a query"
	case strings.Contains(u, "#"):
		return "", "it has a fragment"
	}
	p, err := url.Parse(u)
	switch {
	case err != nil:
		return "", "it is not a URL"
	case p.Scheme != "http" && p.Scheme != "https":
		return "", "its scheme is not http or https"
	case p.Opaque != "" || p.Hostname() == "":
		return "", "it has no host"
	}
	if port := p.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n > 65535 {
			return "", "its port is not a number up to 65535"
		}
	}
	return p.Scheme + "://" + p.Host + strings.TrimRight(p.EscapedPath(), "/"), ""
}

// CheckTarget returns the reason that it refuses a target pattern, or "".
// A pattern is "*", which matches every target, or a path such as
// f/folder/flow, in which each "*" stands for any characters other than
// "/" (Matches). It refuses an empty pattern, one that starts with "/",
// and one that holds a space, a control character, "?", "[", "]" or a
// backslash, which a later version may give a meaning.
func CheckTarget(p string) string {
	switch {
	case p == "":
		return "it is empty"
	case strings.ContainsFunc(p, func(r rune) bool { return r <= ' ' || r >= 0x7f && r <= 0x9f }):
		return "it holds a space or a control character"
	case strings.ContainsAny(p, `?[]\`):
		return `it holds "?", "[", "]" or a backslash, which a pattern does not take`
	case strings.HasPrefix(p, "/"):
		return `it starts with "/", and a path does not`
	}
	return ""
}

// Matches reports whether the target pattern p, which CheckTarget
// accepts, matches a dispatch of kind to target: "*" matches every target,
// a script's hash included; any other pattern matches a script's or a
// flow's path, never a hash, each of its "*" standing for any characters
// other than "/".
func Matches(p string, kind platform.DispatchKind, target string) bool {
	if p == "*" {
		return true
	}
	if kind == platform.DispatchHash {
		return false
	}
	ok, err := path.Match(p, target)
	return err == nil && ok
}

// Dispatcher is the remote dispatcher (platform.RemoteDispatcher). It is
// safe for concurrent use.
type Dispatcher struct {
	base    string
	token   string
	targets []string
	timeout time.Duration
	client  *http.Client
	// own is the transport of the dispatcher's own client, which Close
	// releases; nil with Config.Client.
	own *http.Transport

	mu sync.Mutex
	// jobs are the jobs that the dispatcher started, by id; order their
	// ids, oldest first from next on, at most MaxJobs.
	jobs  map[string]job
	order []string
	next  int
}

// job is a job that the dispatcher started: the workspace that its
// request named, and the workspace scope of the run that dispatched it.
type job struct{ workspace, scope string }

// New returns the dispatcher of c, whose fields its caller has checked.
func New(c Config) *Dispatcher {
	d := &Dispatcher{base: c.URL, token: c.Token, targets: append([]string(nil), c.Targets...), timeout: c.Timeout, jobs: map[string]job{}}
	if d.timeout <= 0 {
		d.timeout = DefaultTimeout
	}
	var client http.Client
	if c.Client != nil {
		client = *c.Client
	} else {
		d.own = http.DefaultTransport.(*http.Transport).Clone()
		client.Transport = d.own
	}
	// A redirect would carry the token to another location: its answer
	// goes to the step as it is.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	d.client = &client
	return d
}

// Close releases the idle connections of the dispatcher's own client.
func (d *Dispatcher) Close() {
	if d.own != nil {
		d.own.CloseIdleConnections()
	}
}

// Sends reports whether a dispatch of kind to target goes to the real
// Windmill: whether one of the dispatcher's target patterns matches it.
func (d *Dispatcher) Sends(kind platform.DispatchKind, target string) bool {
	for _, p := range d.targets {
		if Matches(p, kind, target) {
			return true
		}
	}
	return false
}

// kinds are the path segments of the run routes, by the kind of target.
var kinds = map[platform.DispatchKind]string{platform.DispatchScript: "p", platform.DispatchFlow: "f", platform.DispatchHash: "h"}

// Dispatch starts dx on the real Windmill when one of the dispatcher's
// target patterns matches it (platform.RemoteDispatcher), with a POST to
// /api/w/{workspace}/jobs/run/{p|f|h}/{target}:
//
//   - the body is dx.Args, byte for byte, as application/json;
//   - the query has the dispatch's tag and scheduled_in_secs, when it sent
//     them, and its parent_job and root_job, but for a value that is one
//     of the step's own job ids, its WM_JOB_ID or WM_ROOT_FLOW_JOB_ID:
//     those name no job there;
//   - the token goes as the bearer token, and the request follows no
//     redirect.
//
// It sends the request once: a run request is not idempotent, so a retry
// could start the job twice. Windmill's answer comes back whatever its
// status, and a job id that it answered with 2xx is remembered, for the
// job reads and result polls of the dispatching run's workspace scope
// (Forward). dx.Mutated is called once the request has been written, or
// once an answer has come.
func (d *Dispatcher) Dispatch(ctx context.Context, dx platform.Dispatch) (*platform.Forwarded, error) {
	if !d.Sends(dx.Kind, dx.Target) {
		return nil, nil
	}
	ws := dx.Workspace
	if ws == "" {
		ws = dx.Host.EffectiveWorkspace()
	}
	segs := strings.Split(dx.Target, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	route := "jobs/run/" + kinds[dx.Kind] + "/" + strings.Join(segs, "/")
	q := url.Values{}
	if dx.Tag != "" {
		q.Set("tag", dx.Tag)
	}
	if dx.ScheduledInSecs > 0 {
		q.Set("scheduled_in_secs", strconv.FormatInt(dx.ScheduledInSecs, 10))
	}
	own := func(id string) bool { return id == dx.Caller["WM_JOB_ID"] || id == dx.Caller["WM_ROOT_FLOW_JOB_ID"] }
	if dx.ParentJob != "" && !own(dx.ParentJob) {
		q.Set("parent_job", dx.ParentJob)
	}
	if dx.RootJob != "" && !own(dx.RootJob) {
		q.Set("root_job", dx.RootJob)
	}
	u := d.base + "/api/w/" + url.PathEscape(ws) + "/" + route
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	fw, err := d.send(ctx, http.MethodPost, u, dx.Args, route, "dispatch outcome unknown", dx.Mutated)
	if err != nil {
		return nil, err
	}
	if fw.Status >= 200 && fw.Status < 300 {
		if id, ok := canonicalUUID(strings.TrimSpace(string(fw.Body))); ok {
			d.remember(id, job{workspace: ws, scope: dx.Host.EffectiveWorkspace()})
		}
	}
	return fw, nil
}

// Forward sends a job read or result poll of a job that the dispatcher
// started (platform.RemoteDispatcher): a GET of the step's own path and
// query, with the token, when the dispatcher started id in workspace for
// a dispatch of scope. Windmill's answer comes back whatever its status.
// Any other id gets nil, with nothing sent.
func (d *Dispatcher) Forward(ctx context.Context, id, workspace, scope, path, query string) (*platform.Forwarded, error) {
	d.mu.Lock()
	j, ok := d.jobs[id]
	d.mu.Unlock()
	if !ok || j.workspace != workspace || j.scope != scope || !strings.HasPrefix(path, "/api/") {
		return nil, nil
	}
	u := d.base + path
	if query != "" {
		u += "?" + query
	}
	route := strings.TrimPrefix(path, "/api/w/"+url.PathEscape(workspace)+"/")
	return d.send(ctx, http.MethodGet, u, nil, route, "no answer", nil)
}

// send makes one request and reads its answer, within the dispatcher's
// timeout and ctx. Its errors are those of platform.RemoteDispatcher,
// which name route and why, never the token: 503 when the request was not
// written, 504 with unknown in the text when it was and no whole answer
// came, 502 for an answer beyond maxAnswer. wrote is called once the
// request has been written, or once an answer has come; nil for none.
func (d *Dispatcher) send(ctx context.Context, method, u string, body []byte, route, unknown string, wrote func()) (*platform.Forwarded, error) {
	errTimeout := fmt.Errorf("no answer within %s", d.timeout)
	ctx, cancel := context.WithTimeoutCause(ctx, d.timeout, errTimeout)
	defer cancel()
	var written atomic.Bool
	mark := func() {
		if written.CompareAndSwap(false, true) && wrote != nil {
			wrote()
		}
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) {
		if i.Err == nil {
			mark()
		}
	}})
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, d.failure(503, "remote windmill unavailable: "+route, ctx, err)
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		if written.Load() {
			return nil, d.failure(504, "remote windmill: "+unknown+": "+route, ctx, err)
		}
		return nil, d.failure(503, "remote windmill unavailable: "+route, ctx, err)
	}
	defer resp.Body.Close()
	mark()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	switch {
	case err != nil:
		return nil, d.failure(504, "remote windmill: "+unknown+": "+route, ctx, err)
	case len(b) > maxAnswer:
		return nil, &platform.Error{Variant: "Generic", Status: 502, Message: fmt.Sprintf("remote windmill: the answer to %s exceeds %d MiB", route, maxAnswer>>20)}
	}
	return &platform.Forwarded{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: b}, nil
}

// failure is the error of a request that got no answer: the text what,
// then why, with the token masked wherever it appears.
func (d *Dispatcher) failure(status int, what string, ctx context.Context, err error) error {
	why := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) {
		// Its URL is the dispatcher's own; the error after it says why.
		why = ue.Err.Error()
	}
	if ctx.Err() != nil {
		why = context.Cause(ctx).Error()
		if errors.Is(context.Cause(ctx), context.Canceled) {
			why = "the step's call ended before the answer came"
		}
	}
	msg := what + ": " + why
	if d.token != "" {
		msg = strings.ReplaceAll(msg, d.token, "[token]")
	}
	return &platform.Error{Variant: "Generic", Status: status, Message: msg}
}

// remember keeps the job id, forgetting the oldest once MaxJobs are kept.
func (d *Dispatcher) remember(id string, j job) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.jobs[id]; ok {
		d.jobs[id] = j
		return
	}
	if len(d.order) < MaxJobs {
		d.order = append(d.order, id)
	} else {
		delete(d.jobs, d.order[d.next])
		d.order[d.next] = id
		d.next = (d.next + 1) % MaxJobs
	}
	d.jobs[id] = j
}

// canonicalUUID returns s, a UUID in its hyphenated form, in lower case,
// the form of the ids in the facade's job routes; false when s is not one.
func canonicalUUID(s string) (string, bool) {
	if len(s) != 36 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return "", false
			}
		case '0' <= c && c <= '9', 'a' <= c && c <= 'f', 'A' <= c && c <= 'F':
		default:
			return "", false
		}
	}
	return strings.ToLower(s), true
}
