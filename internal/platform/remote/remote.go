// Package remote is the remote dispatcher and the remote reads of ADR 0007.
// It starts on a real Windmill the jobs that steps dispatch to targets
// outside the bundle, when the host names those targets, and forwards the
// job reads and result polls of the jobs that it started there. When the
// host turns reads on, it also reads there the resources and variables that
// no local source holds, and sends the resource listing and the exists
// checks there. It sends each request with the host's token, which no step
// sees, never sends windmill-lite's own job ids as a job's links, and never
// writes a resource or a variable.
package remote

import (
	"bytes"
	"container/list"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/invakid404/windmill-lite/internal/harness"
	"github.com/invakid404/windmill-lite/internal/platform"
)

// DefaultTimeout bounds each request when Config.Timeout is zero.
const DefaultTimeout = 30 * time.Second

// MaxJobs is how many of the jobs that it started a Dispatcher remembers
// for each workspace scope, the latest ones, for the job reads and result
// polls that it forwards; MaxJobsTotal bounds them across every scope,
// where the oldest of all goes first.
const (
	MaxJobs      = 4096
	MaxJobsTotal = 16 * MaxJobs
)

// maxContentType bounds the content type of an answer that the dispatcher
// passes on, which travels in the step's reply beside the body.
const maxContentType = 4 << 10

// maxNestedJSON bounds how deep the token check reads JSON text that a
// string of an answer holds, such as an error that quotes a request.
const maxNestedJSON = 4

// runParams are the query parameters of a run request that go to the real
// Windmill, as the step sent them: those that the local dispatch reads.
var runParams = []string{"tag", "scheduled_in_secs", "parent_job", "root_job"}

// Config configures a Dispatcher.
type Config struct {
	// URL is the base URL of the real Windmill, as CheckURL gives it: the
	// API is at URL + "/api".
	URL string
	// Token is the token of the requests, sent as a bearer token. It is
	// never in an error that the dispatcher returns.
	Token string
	// Targets are the dispatch targets that go to the real Windmill, each
	// one that CheckTarget accepts (Matches); none sends no dispatch there.
	Targets []string
	// Reads turns the remote reads on: the Dispatcher then serves as the
	// services' RemoteReads (platform.RemoteReader).
	Reads bool
	// Guard limits reads and requires a validated version before use.
	Guard *Guard
	// ServerVersion is the operator's version for an edition-only reply.
	// Workspace selects the token check's workspace in that case.
	ServerVersion, Workspace string
	// Timeout bounds each request, from its start to the end of its
	// answer's body; zero means DefaultTimeout.
	Timeout time.Duration
	// Client, when set, sends the requests, such as one with a proxy or
	// its own TLS settings. The dispatcher uses a copy that never follows
	// a redirect. Its transport must not send a request again on its own:
	// the dispatcher gives every dispatch a body without GetBody, an empty
	// one included, so that Go's transports, HTTP/2 included, cannot replay
	// it, but a transport that buffers the body itself could.
	//
	// The dispatcher cannot tell when a supplied client sends a request:
	// its transport may hand it on, as an *http.Transport does for a
	// scheme registered with RegisterProtocol, and may send it before it
	// reports anything. So a dispatch through it may have been sent from
	// the moment the client has it: the dispatch's Mutated is called
	// before, and a failure is a 504. nil means a client of the
	// dispatcher's own, over HTTP/1.1, which sends each dispatch on a
	// connection of its own and says when it has one.
	Client *http.Client
	// MaxAnswer bounds the body of an answer that the dispatcher passes on
	// to a step; zero means the largest body that a step's reply carries
	// in a message of the harness protocol (harness.MaxPlatformBody).
	MaxAnswer int64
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

// Dispatcher is the remote dispatcher (platform.RemoteDispatcher), and,
// with Config.Reads, the remote reads (platform.RemoteReader). It is safe
// for concurrent use.
type Dispatcher struct {
	serverVersion, workspace string

	guard     *Guard
	versionOK atomic.Bool
	base      string
	token     string
	targets   []string
	timeout   time.Duration
	client    *http.Client
	// own is the transport of the dispatcher's own client, which Close
	// releases; nil with Config.Client.
	own       *http.Transport
	maxAnswer int64
	// tokenForms are the token and its forms inside a JSON string, which no
	// answer that reaches a step may hold; maskForms are those and its
	// escaped forms in a URL, which no error holds.
	tokenForms, maskForms []string

	mu sync.Mutex
	// jobs are the jobs that the dispatcher started, each in its scope's
	// list, oldest first, and in all, oldest first.
	jobs   map[jobKey]*remembered
	scopes map[scopeKey]*list.List
	all    *list.List
}

// scopeKey is the scope of a remembered job: the workspace that its
// request named, and the workspace scope of the run that dispatched it.
type scopeKey struct{ workspace, scope string }

// jobKey is a remembered job: its id in its scope.
type jobKey struct {
	scopeKey
	id string
}

// remembered is a job's place in its scope's list and in the list of all.
type remembered struct {
	inScope, inAll *list.Element
}

// New returns the dispatcher of c, whose fields its caller has checked.
func New(c Config) *Dispatcher {
	d := &Dispatcher{base: c.URL, token: c.Token, targets: append([]string(nil), c.Targets...), timeout: c.Timeout, maxAnswer: c.MaxAnswer,
		jobs: map[jobKey]*remembered{}, scopes: map[scopeKey]*list.List{}, all: list.New()}
	if g := c.Guard; g != nil {
		d.guard = &Guard{Resources: slices.Clone(g.Resources), Variables: slices.Clone(g.Variables), Versions: slices.Clone(g.Versions)}
		d.serverVersion, d.workspace = c.ServerVersion, c.Workspace
	}
	if d.timeout <= 0 {
		d.timeout = DefaultTimeout
	}
	if d.maxAnswer <= 0 {
		d.maxAnswer = harness.MaxPlatformBody(0)
	}
	if d.token != "" {
		inJSON := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(d.token)
		add := func(forms []string, fs ...string) []string {
			for _, f := range fs {
				if !slices.Contains(forms, f) {
					forms = append(forms, f)
				}
			}
			return forms
		}
		d.tokenForms = add(nil, d.token, inJSON, strings.ReplaceAll(inJSON, "/", `\/`))
		d.maskForms = add(slices.Clone(d.tokenForms), url.PathEscape(d.token), url.QueryEscape(d.token))
		// The longest first, so that no form is masked in part.
		slices.SortStableFunc(d.maskForms, func(a, b string) int { return len(b) - len(a) })
	}
	var client http.Client
	if c.Client != nil {
		client = *c.Client
	} else {
		d.own = ownTransport()
		client.Transport = d.own
	}
	// A redirect would carry the token to another location: its answer
	// goes to the step as it is.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	d.client = &client
	return d
}

// ownTransport is the transport of the dispatcher's own client, made here
// rather than cloned from http.DefaultTransport, which a program may have
// replaced: HTTP/1.1 only, whose transport never sends a request again on
// a connection of its own, with Go's usual proxy, dial and TLS settings.
func ownTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// Close releases the idle connections of the dispatcher's own client.
func (d *Dispatcher) Close() {
	if d.own != nil {
		d.own.CloseIdleConnections()
	}
}

// Dispatches reports whether any dispatch goes to the real Windmill: whether
// the dispatcher has a target pattern.
func (d *Dispatcher) Dispatches() bool { return len(d.targets) > 0 }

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
//   - the query has the dispatch's tag, scheduled_in_secs, parent_job and
//     root_job, as the step sent them, but for a link whose value is one of
//     the step's own job ids, its WM_JOB_ID or WM_ROOT_FLOW_JOB_ID: those
//     name no job there (runQuery);
//   - the token goes as the bearer token, and the request follows no
//     redirect.
//
// It sends the request once: a run request is not idempotent, so a retry
// could start the job twice. Windmill's answer comes back whatever its
// status, and a job id that it answered with 2xx is remembered, for the
// job reads and result polls of the dispatching run's workspace scope
// (Forward). dx.Mutated is called once, when the request may have been
// sent (send).
func (d *Dispatcher) Dispatch(ctx context.Context, dx platform.Dispatch) (*platform.Forwarded, error) {
	if !d.Sends(dx.Kind, dx.Target) {
		return nil, nil
	}
	ws := dx.Workspace
	if ws == "" {
		ws = dx.Host.EffectiveWorkspace()
	}
	route := "jobs/run/" + kinds[dx.Kind] + "/" + escapePath(dx.Target)
	own := func(id string) bool {
		return sameJob(id, dx.Caller["WM_JOB_ID"]) || sameJob(id, dx.Caller["WM_ROOT_FLOW_JOB_ID"])
	}
	u := d.base + "/api/w/" + url.PathEscape(ws) + "/" + route
	if q := runQuery(dx, own); q != "" {
		u += "?" + q
	}
	fw, err := d.send(ctx, http.MethodPost, u, dx.Args, route, "dispatch outcome unknown", dx.Mutated)
	if err != nil {
		return nil, err
	}
	if fw.Status >= 200 && fw.Status < 300 {
		if id, ok := canonicalUUID(strings.TrimSpace(string(fw.Body))); ok {
			d.remember(jobKey{scopeKey{ws, dx.Host.EffectiveWorkspace()}, id})
		}
	}
	return fw, nil
}

// runQuery is the query string of dx's request. From dx.Query, it keeps
// the parameters that the local dispatch reads (runParams), each in its
// place and spelling, repeats included, without a parent_job or a root_job
// that own says is one of the step's own jobs. Any other parameter is
// dropped, as the local dispatch ignores it. Without dx.Query, it is made
// from dx's fields: a tag that is not empty, a positive scheduled_in_secs,
// and the links that are not the step's own.
func runQuery(dx platform.Dispatch, own func(string) bool) string {
	link := func(key, value string) bool { return (key == "parent_job" || key == "root_job") && own(value) }
	if dx.Query != "" {
		var kept []string
		for _, pair := range strings.Split(dx.Query, "&") {
			k, v, _ := strings.Cut(pair, "=")
			key, kerr := url.QueryUnescape(k)
			value, verr := url.QueryUnescape(v)
			if kerr != nil || verr != nil || !slices.Contains(runParams, key) || link(key, value) {
				continue
			}
			kept = append(kept, pair)
		}
		return strings.Join(kept, "&")
	}
	q := url.Values{}
	if dx.Tag != "" {
		q.Set("tag", dx.Tag)
	}
	if dx.ScheduledInSecs > 0 {
		q.Set("scheduled_in_secs", strconv.FormatInt(dx.ScheduledInSecs, 10))
	}
	if dx.ParentJob != "" && !link("parent_job", dx.ParentJob) {
		q.Set("parent_job", dx.ParentJob)
	}
	if dx.RootJob != "" && !link("root_job", dx.RootJob) {
		q.Set("root_job", dx.RootJob)
	}
	return q.Encode()
}

// sameJob reports whether a link names the job whose id is own: the same
// UUID in any of its spellings (upper case, without hyphens, in braces or
// as a URN), or, for an id that is not a UUID, the same text. An empty own
// names no job.
func sameJob(link, own string) bool {
	if own == "" {
		return false
	}
	a, aok := uuidDigits(link)
	b, bok := uuidDigits(own)
	if aok && bok {
		return a == b
	}
	return link == own
}

// uuidDigits returns the 32 hex digits of a UUID in lower case, in the
// spellings that the facade takes as a job id: hyphenated in any case, 32
// digits without hyphens, or hyphenated in braces or after urn:uuid:.
func uuidDigits(s string) (string, bool) {
	simple := true
	switch {
	case len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}':
		s, simple = s[1:len(s)-1], false
	case strings.HasPrefix(s, "urn:uuid:"):
		s, simple = s[len("urn:uuid:"):], false
	}
	if len(s) == 36 {
		if c, ok := canonicalUUID(s); ok {
			return strings.ReplaceAll(c, "-", ""), true
		}
		return "", false
	}
	if !simple || len(s) != 32 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if !isHex(s[i]) {
			return "", false
		}
	}
	return strings.ToLower(s), true
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// Forward sends a job read or result poll of a job that the dispatcher
// started (platform.RemoteDispatcher): a GET of the step's own path and
// query, with the token, when the dispatcher started id in workspace for
// a dispatch of scope. Windmill's answer comes back whatever its status.
// Any other id gets nil, with nothing sent.
func (d *Dispatcher) Forward(ctx context.Context, id, workspace, scope, path, query string) (*platform.Forwarded, error) {
	d.mu.Lock()
	_, ok := d.jobs[jobKey{scopeKey{workspace, scope}, id}]
	d.mu.Unlock()
	if !ok || !strings.HasPrefix(path, "/api/") {
		return nil, nil
	}
	u := d.base + path
	if query != "" {
		u += "?" + query
	}
	route := strings.TrimPrefix(path, "/api/w/"+url.PathEscape(workspace)+"/")
	// A run can finish polling its own jobs even while the plugin drains.
	return d.sendRequest(ctx, http.MethodGet, u, nil, route, "no answer", nil)
}

// Only Forward, after looking up a remembered job, may skip this check.
func (d *Dispatcher) send(ctx context.Context, method, u string, body []byte, route, unknown string, wrote func()) (*platform.Forwarded, error) {
	if err := d.checkVersion(route); err != nil {
		return nil, err
	}
	return d.sendRequest(ctx, method, u, body, route, unknown, wrote)
}

// sendRequest makes one request and reads its answer, within the dispatcher's
// timeout and ctx. Its errors are those of platform.RemoteDispatcher,
// which name route and why, never the token: 503 when the request was
// never sent, 504 with unknown in the text when it may have been and no
// whole answer came, 502 for an answer that a step's reply cannot carry or
// that holds the token.
//
// With the dispatcher's own client, the request may have been sent once
// the client has a connection to the real Windmill: from then on, a write
// that fails part way, or an answer that never comes, leaves the outcome
// unknown, and wrote is called, once; nil for none. Before that, a context
// that has ended, a failed dial, a proxy or a TLS handshake that fails,
// nothing was sent. A supplied client may send the request as soon as it
// has it, and says nothing reliable of when (Config.Client), so wrote is
// called before the client gets it, and any failure is unknown. A POST
// goes on a connection of its own, never one that an earlier request left
// open, with a body that has no GetBody, an empty one included, so that no
// transport of Go's sends it again.
func (d *Dispatcher) sendRequest(ctx context.Context, method, u string, body []byte, route, unknown string, wrote func()) (*platform.Forwarded, error) {
	if err := ctx.Err(); err != nil {
		return nil, d.failure(503, "remote windmill unavailable: "+route, ctx, err)
	}
	errTimeout := fmt.Errorf("no answer within %s", d.timeout)
	ctx, cancel := context.WithTimeoutCause(ctx, d.timeout, errTimeout)
	defer cancel()
	var sent atomic.Bool
	mark := func() {
		if sent.CompareAndSwap(false, true) && wrote != nil {
			wrote()
		}
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { mark() }})
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, d.failure(503, "remote windmill unavailable: "+route, ctx, err)
	}
	if method == http.MethodPost {
		// No GetBody, even for an empty body, which a nil Body would let
		// Go's HTTP/2 transport send again after a refused stream: a
		// transport cannot replay what it has read.
		req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		req.Header.Set("Content-Type", "application/json")
		req.Close = true
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	if d.own == nil {
		// Marked before the client has it: once it does, the run may end
		// while the client is still sending.
		mark()
	}
	resp, err := d.client.Do(req)
	if err != nil {
		if sent.Load() {
			return nil, d.failure(504, "remote windmill: "+unknown+": "+route, ctx, err)
		}
		return nil, d.failure(503, "remote windmill unavailable: "+route, ctx, err)
	}
	defer resp.Body.Close()
	mark()
	b, err := io.ReadAll(io.LimitReader(resp.Body, d.maxAnswer+1))
	ctype := resp.Header.Get("Content-Type")
	switch {
	case err != nil:
		return nil, d.failure(504, "remote windmill: "+unknown+": "+route, ctx, err)
	case int64(len(b)) > d.maxAnswer || len(ctype) > maxContentType:
		return nil, d.badAnswer(route, fmt.Sprintf("exceeds %d bytes, the most that a step's reply carries", d.maxAnswer))
	case d.holdsToken(b) || d.holdsToken([]byte(ctype)):
		return nil, d.badAnswer(route, "holds the token, which no step may see")
	}
	return &platform.Forwarded{Status: resp.StatusCode, ContentType: ctype, Body: b}, nil
}

// badAnswer is the 502 of an answer that no step may get, marked
// Unanswered: the text names route and why, with the token masked.
func (d *Dispatcher) badAnswer(route, why string) *platform.Error {
	return &platform.Error{Variant: "Generic", Status: 502, Message: d.mask("remote windmill: the answer to " + route + " " + why), Unanswered: true}
}

// holdsToken reports whether b holds the token: in its bytes, as it is or
// as it reads inside a JSON string, or, when b is JSON text, in any of its
// strings once decoded, keys included, however they are escaped
// (jsonHoldsToken).
func (d *Dispatcher) holdsToken(b []byte) bool {
	if d.token == "" {
		return false
	}
	for _, f := range d.tokenForms {
		if bytes.Contains(b, []byte(f)) {
			return true
		}
	}
	return d.jsonHoldsToken(b, 0)
}

// jsonHoldsToken reads b as a stream of JSON values and reports whether a
// string among them, decoded, holds the token, or holds JSON text of its
// own that does, up to maxNestedJSON levels down. It reads one token at a
// time, so an answer's size does not multiply in memory. Text that is not
// JSON from its start holds no JSON string; the bytes up to the first
// error are read.
func (d *Dispatcher) jsonHoldsToken(b []byte, depth int) bool {
	b = bytes.TrimLeft(b, " \t\r\n")
	if depth > maxNestedJSON || len(b) == 0 || !strings.ContainsRune(`{["`, rune(b[0])) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if s, ok := tok.(string); ok && (strings.Contains(s, d.token) || d.jsonHoldsToken([]byte(s), depth+1)) {
			return true
		}
	}
}

// mask replaces the token wherever text holds it, as it is, inside a JSON
// string or escaped in a URL.
func (d *Dispatcher) mask(text string) string {
	for _, f := range d.maskForms {
		text = strings.ReplaceAll(text, f, "[token]")
	}
	return text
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
	msg := d.mask(what + ": " + why)
	return &platform.Error{Variant: "Generic", Status: status, Message: msg, Unanswered: true}
}

// Resource reads the resource at path in workspace on the real Windmill
// (platform.RemoteReader): a GET of /api/w/{workspace}/resources/get/{path},
// whose record gives the resource's type and its value as stored. A 404 is
// no resource there.
//
// The record is the API's Resource of path in workspace: its path must be
// path, its workspace_id missing, null or workspace, and its resource_type
// a string. Any other answer is a 502. The value may be missing or null,
// which is then a null value. No other field is checked, since
// windmill-lite reads none: Windmill CE answers is_oauth null for a
// resource that has no variable at its path, although the API's schema
// marks is_oauth as a required boolean.
func (d *Dispatcher) Resource(ctx context.Context, workspace, path string) (platform.Resource, bool, error) {
	if err := d.CheckRead("resources", path); err != nil {
		return platform.Resource{}, false, err
	}
	route := "resources/get/" + escapePath(path)
	b, err := d.read(ctx, workspace, route)
	if err != nil || b == nil {
		return platform.Resource{}, false, err
	}
	rec, ok := jsonObject(b)
	var typ string
	if !ok || !isString(rec["path"], path) || !absentOr(rec["workspace_id"], workspace) || !decodes(rec["resource_type"], &typ) {
		return platform.Resource{}, false, d.badAnswer(route, "is not the API's Resource record of "+path)
	}
	value := rec["value"]
	if value == nil {
		value = json.RawMessage("null")
	}
	return platform.Resource{Type: typ, Value: value}, true, nil
}

// Variable reads the variable at path in workspace on the real Windmill
// (platform.RemoteReader): a GET of /api/w/{workspace}/variables/get/{path},
// whose record gives its value, a secret's plaintext as Windmill decrypts
// it by default, and whether it is secret. A 404 is no variable there.
//
// The record is the API's ListableVariable of path in workspace: its path
// must be path, its workspace_id workspace, its is_secret a boolean and its
// value a string, which a read answers with. Any other answer is a 502. A
// missing or null is_secret is refused rather than read as false, since it
// decides whether the host masks the value. No other field is checked, as
// for a resource.
func (d *Dispatcher) Variable(ctx context.Context, workspace, path string) (platform.Variable, bool, error) {
	if err := d.CheckRead("variables", path); err != nil {
		return platform.Variable{}, false, err
	}
	route := "variables/get/" + escapePath(path)
	b, err := d.read(ctx, workspace, route)
	if err != nil || b == nil {
		return platform.Variable{}, false, err
	}
	rec, ok := jsonObject(b)
	var v platform.Variable
	if !ok || !isString(rec["path"], path) || !isString(rec["workspace_id"], workspace) || !decodes(rec["is_secret"], &v.IsSecret) || !decodes(rec["value"], &v.Value) {
		return platform.Variable{}, false, d.badAnswer(route, "is not the API's ListableVariable record of "+path)
	}
	return v, true, nil
}

// ForwardRead sends a GET of the step's own API path and query to the real
// Windmill, and returns its answer whatever its status
// (platform.RemoteReader). A path outside /api/ gets nil, with nothing
// sent.
func (d *Dispatcher) ForwardRead(ctx context.Context, path, query string) (*platform.Forwarded, error) {
	if d.guard != nil {
		// Only the two exists routes can name a single allowed path.
		parts := strings.SplitN(path, "/", 7)
		if len(parts) != 7 || !strings.HasPrefix(path, "/api/w/") || parts[3] == "" || parts[5] != "exists" {
			return nil, d.denied(path)
		}
		p, err := url.PathUnescape(parts[6])
		if err != nil {
			return nil, d.denied(path)
		}
		if err := d.CheckRead(parts[4], p); err != nil {
			return nil, err
		}
	}
	if !strings.HasPrefix(path, "/api/") {
		return nil, nil
	}
	u := d.base + path
	if query != "" {
		u += "?" + query
	}
	return d.send(ctx, http.MethodGet, u, nil, strings.TrimPrefix(path, "/api/"), "no answer", nil)
}

// read GETs route in workspace and returns the body of a 2xx answer, nil
// for a 404, and Windmill's error, its status and its text, for an answer
// of 400 or more. Any other answer is a 502.
func (d *Dispatcher) read(ctx context.Context, workspace, route string) ([]byte, error) {
	fw, err := d.send(ctx, http.MethodGet, d.base+"/api/w/"+url.PathEscape(workspace)+"/"+route, nil, route, "no answer", nil)
	switch {
	case err != nil:
		return nil, err
	case fw.Status == http.StatusNotFound:
		return nil, nil
	case fw.Status >= 400:
		return nil, &platform.Error{Variant: "Generic", Status: fw.Status, Message: d.mask(string(fw.Body)), Upstream: true}
	case fw.Status < 200 || fw.Status > 299:
		return nil, d.badAnswer(route, fmt.Sprintf("has the status %d", fw.Status))
	}
	return fw.Body, nil
}

// jsonObject reads b, a JSON object, as its members, each as it is
// written: a member that is missing is nil, and one that is null the text
// null.
func jsonObject(b []byte) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if !bytes.HasPrefix(bytes.TrimLeft(b, " \t\r\n"), []byte("{")) || json.Unmarshal(b, &m) != nil {
		return nil, false
	}
	return m, true
}

// decodes reads m, a member present and not null, into v, reporting
// whether it has v's type.
func decodes(m json.RawMessage, v any) bool {
	return m != nil && string(m) != "null" && json.Unmarshal(m, v) == nil
}

// isString reports whether m is the JSON string want.
func isString(m json.RawMessage, want string) bool {
	var s string
	return decodes(m, &s) && s == want
}

// absentOr reports whether m is missing, null, or the JSON string want.
func absentOr(m json.RawMessage, want string) bool {
	return m == nil || string(m) == "null" || isString(m, want)
}

// escapePath escapes each segment of a path for a URL's path.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// remember keeps the job k, its scope's latest: past MaxJobs in its
// scope, the scope's oldest goes, and past MaxJobsTotal in all, the oldest
// of all. A job kept already stays where it is.
func (d *Dispatcher) remember(k jobKey) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.jobs[k]; ok {
		return
	}
	scope := d.scopes[k.scopeKey]
	if scope == nil {
		scope = list.New()
		d.scopes[k.scopeKey] = scope
	}
	if scope.Len() >= MaxJobs {
		d.forget(scope.Front().Value.(jobKey))
	} else if d.all.Len() >= MaxJobsTotal {
		d.forget(d.all.Front().Value.(jobKey))
	}
	if d.scopes[k.scopeKey] == nil {
		// forget dropped the scope's list, which held its last job.
		d.scopes[k.scopeKey] = scope
	}
	d.jobs[k] = &remembered{inScope: scope.PushBack(k), inAll: d.all.PushBack(k)}
}

// forget drops the job k, and its scope's list once empty.
func (d *Dispatcher) forget(k jobKey) {
	r := d.jobs[k]
	delete(d.jobs, k)
	d.all.Remove(r.inAll)
	scope := d.scopes[k.scopeKey]
	scope.Remove(r.inScope)
	if scope.Len() == 0 {
		delete(d.scopes, k.scopeKey)
	}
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
		case !isHex(c):
			return "", false
		}
	}
	return strings.ToLower(s), true
}
