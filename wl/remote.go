package wl

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/internal/platform/remote"
)

// RemoteWindmill is a real Windmill on which the runtime starts the jobs
// that steps dispatch to targets outside the bundle (ADR 0007, remote
// dispatch), and reads the resources and variables that no local source
// holds, with Reads (remote reads). Options.RemoteWindmill sets it.
type RemoteWindmill struct {
	// URL is the base URL of the real Windmill, http or https, such as
	// "https://windmill.example.com", with an optional path prefix under
	// which its API is at /api. It may not have user information, a query
	// or a fragment. A trailing slash is ignored.
	URL string
	// Token is the Windmill token that the runtime sends with each
	// request, as a bearer token. The jobs that it starts belong to the
	// token's user. The runtime keeps it in memory only: no step, harness
	// process, error, trace or diagnostic line sees it.
	Token string
	// DispatchTargets are the dispatch targets that go to the real
	// Windmill, once the bundle has refused them, none when the runtime
	// only reads there: "*" for every target
	// that is not a root of the bundle, a script's hash included, or a
	// script's or a flow's path, in which each "*" stands for any
	// characters other than "/", such as "f/jobs/*". A hash goes only
	// with "*". A target that no pattern matches keeps the 501 of a
	// target not in the bundle.
	DispatchTargets []string
	// Reads turns the remote reads on (ADR 0007): each resource and
	// variable that no local source holds is read on the real Windmill,
	// and the bundle's own resources and variables are not read. The
	// resource listing goes there, and so do the exists checks of a path
	// that no local source holds. Writes stay local.
	Reads bool
	// Timeout bounds each request, from its start to the end of the
	// answer, and the end of the step's invocation bounds it too. Zero
	// means 30 s.
	Timeout time.Duration
	// HTTPClient, when set, sends the requests, such as a client with a
	// proxy or its own TLS settings. The runtime uses a copy that follows no
	// redirect. Its transport must not send a request again on its own: a
	// dispatch's body, an empty one included, cannot be rewound, so Go's
	// transports never resend it, but one that buffers the body could. The
	// runtime cannot tell when this client sends a request, so a dispatch
	// through it counts as possibly sent from the moment the client has
	// it: the run reports MayHaveMutated, and any failure is a 504. nil
	// means a client of the runtime's own, over HTTP/1.1, through which a
	// failure to connect is a 503 and changes nothing.
	HTTPClient *http.Client
}

// checkRemote checks Options.RemoteWindmill against what it can check
// without the bundle, and returns its configuration with the URL in its
// base form. An error names the field, and the position of a target, and
// never a value: the URL can hold a secret where it may not.
func checkRemote(r *RemoteWindmill) (remote.Config, error) {
	base, reason := remote.CheckURL(r.URL)
	if reason != "" {
		return remote.Config{}, fmt.Errorf("wl: RemoteWindmill.URL is not an http or https URL such as https://windmill.example.com: %s", reason)
	}
	switch {
	case r.Token == "":
		return remote.Config{}, errors.New("wl: RemoteWindmill.Token is empty: the real Windmill takes a token")
	case strings.ContainsFunc(r.Token, func(c rune) bool { return c < ' ' || c == 0x7f }):
		return remote.Config{}, errors.New("wl: RemoteWindmill.Token holds a control character, which no request header can carry")
	case len(r.DispatchTargets) == 0 && !r.Reads:
		return remote.Config{}, errors.New(`wl: RemoteWindmill.DispatchTargets is empty and RemoteWindmill.Reads is off: name the targets that go to the real Windmill, or "*" for every target that is not in the bundle, or turn Reads on`)
	case r.Timeout < 0:
		return remote.Config{}, fmt.Errorf("wl: RemoteWindmill.Timeout is %s: a bound is not negative", r.Timeout)
	}
	for i, p := range r.DispatchTargets {
		if reason := remote.CheckTarget(p); reason != "" {
			return remote.Config{}, fmt.Errorf("wl: RemoteWindmill.DispatchTargets[%d] is not a target pattern: %s", i, reason)
		}
	}
	return remote.Config{URL: base, Token: r.Token, Targets: slices.Clone(r.DispatchTargets), Reads: r.Reads, Timeout: r.Timeout, Client: r.HTTPClient}, nil
}

// checkRemoteRoots refuses a target pattern that names a root of the
// bundle as a whole path: the bundle runs that target itself, so the
// pattern would never apply. A pattern with "*" may match a root too, and
// still applies to the targets that are not roots.
func checkRemoteRoots(c remote.Config, prog *ir.Program) error {
	for i, p := range c.Targets {
		if !strings.Contains(p, "*") && (slices.Contains(prog.Roots.Scripts, p) || slices.Contains(prog.Roots.Flows, p)) {
			return fmt.Errorf("wl: RemoteWindmill.DispatchTargets[%d] names a root of the bundle, which always runs in the runtime", i)
		}
	}
	return nil
}
