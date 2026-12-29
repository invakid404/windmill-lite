package wl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/internal/platform"
	"github.com/invakid404/windmill-lite/internal/platform/remote"
)

// RemoteGuard lists exact resource and variable paths and the Windmill
// versions the host has validated. An empty path list allows no reads.
type RemoteGuard = remote.Guard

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
	// ServerVersion states the operator's version, such as "CE v1.2.3",
	// when Windmill reports only its edition. It requires Guard, Reads,
	// a listed resource or variable and Identity.Workspace. Check the
	// version before each start and update it with each upgrade.
	ServerVersion string
	// Token is the bearer token for each request, including version checks.
	// The jobs that the runtime starts belong to the token's user.
	// The runtime keeps it in memory only: no step, harness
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
	// resource listing and exists checks also go there unless Guard
	// refuses them or a local source answers. Writes stay local.
	Reads bool
	// Guard, when non-nil, requires exact dispatch targets, checks static
	// references at Open and limits remote reads and versions.
	Guard *RemoteGuard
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
func checkRemote(r *RemoteWindmill, workspace string) (remote.Config, error) {
	base, reason := remote.CheckURL(r.URL)
	if reason != "" {
		return remote.Config{}, fmt.Errorf("wl: RemoteWindmill.URL is not an http or https URL such as https://windmill.example.com: %s", reason)
	}
	if v := r.ServerVersion; v != "" {
		switch {
		case r.Guard == nil:
			return remote.Config{}, errors.New("wl: RemoteWindmill.ServerVersion requires RemoteWindmill.Guard")
		case !remote.HasVersionNumber(v) || !(strings.HasPrefix(v, "CE v") || strings.HasPrefix(v, "EE v")):
			return remote.Config{}, errors.New("wl: RemoteWindmill.ServerVersion requires an edition and a full version number prefixed with v")
		case !slices.Contains(r.Guard.Versions, v):
			return remote.Config{}, errors.New("wl: RemoteWindmill.ServerVersion must be in RemoteWindmill.Guard.Versions")
		case !r.Reads:
			return remote.Config{}, errors.New("wl: RemoteWindmill.ServerVersion requires RemoteWindmill.Reads")
		case len(r.Guard.Resources) == 0 && len(r.Guard.Variables) == 0:
			return remote.Config{}, errors.New("wl: RemoteWindmill.ServerVersion requires a resource or variable in RemoteWindmill.Guard")
		case workspace == "":
			return remote.Config{}, errors.New("wl: RemoteWindmill.ServerVersion requires Identity.Workspace")
		}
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
		if r.Guard != nil && strings.Contains(p, "*") {
			return remote.Config{}, fmt.Errorf("wl: RemoteWindmill.DispatchTargets[%d] must be exact with Guard", i)
		}
		if reason := remote.CheckTarget(p); reason != "" {
			return remote.Config{}, fmt.Errorf("wl: RemoteWindmill.DispatchTargets[%d] is not a target pattern: %s", i, reason)
		}
	}
	if g := r.Guard; g != nil {
		if len(g.Versions) == 0 || slices.ContainsFunc(g.Versions, func(v string) bool { return !remote.HasVersionNumber(v) }) {
			return remote.Config{}, errors.New("wl: RemoteWindmill.Guard.Versions requires at least one entry and a version number in each entry")
		}
		for name, paths := range map[string][]string{"Resources": g.Resources, "Variables": g.Variables} {
			for i, p := range paths {
				if remote.CheckTarget(p) != "" || strings.Contains(p, "*") || path.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../") {
					return remote.Config{}, fmt.Errorf("wl: RemoteWindmill.Guard.%s[%d] must be an exact path", name, i)
				}
			}
		}
	}
	return remote.Config{URL: base, Token: r.Token, Targets: slices.Clone(r.DispatchTargets), Reads: r.Reads,
		Guard: r.Guard, ServerVersion: r.ServerVersion, Workspace: workspace, Timeout: r.Timeout, Client: r.HTTPClient}, nil
}

// RemoteVersionFailure reports an unlisted or contradictory version once.
// A probe without a usable answer blocks reads and starts but retries
// without notifying the host. Without a guard the channel is nil.
func (rt *Runtime) RemoteVersionFailure() <-chan error { return rt.remoteFailure }

func (rt *Runtime) startVersionChecks(interval, retry time.Duration) (string, error) {
	tick := time.NewTicker(interval)
	stated, err := rt.remote.CheckVersion(rt.stop)
	if err != nil {
		tick.Stop()
		return "", err
	}
	rt.remoteFailure = make(chan error, 1)
	go func() {
		defer tick.Stop()
		retrying := false
		for {
			select {
			case <-rt.stop.Done():
				return
			case <-tick.C:
			}
			_, err := rt.remote.CheckVersion(rt.stop)
			switch {
			case errors.Is(err, remote.ErrUnlistedVersion), errors.Is(err, remote.ErrVersionMismatch):
				rt.remoteFailure <- err
				return
			case err != nil && !retrying:
				tick.Reset(retry)
				retrying = true
			case err == nil && retrying:
				tick.Reset(interval)
				retrying = false
			}
		}
	}()
	return stated, nil
}

func checkGuard(c remote.Config, prog *ir.Program, local *platform.Services) error {
	if prog.PermissionFields == nil {
		return errors.New("wl: RemoteWindmill.Guard requires permission_fields; rebuild the bundle")
	}
	if len(prog.PermissionFields) != 0 {
		return fmt.Errorf("wl: RemoteWindmill.Guard cannot honour %s", prog.PermissionFields[0])
	}
	check := func(raw json.RawMessage) error {
		return platform.CheckStaticReads(raw, func(marker, p string) error {
			paths, exists := c.Guard.Variables, local.VariableExists
			if marker == "$res" {
				paths, exists = c.Guard.Resources, local.ResourceExists
			}
			if c.Reads && slices.Contains(paths, p) {
				return nil
			}
			if ok, err := exists(context.Background(), p); err != nil || !ok {
				return fmt.Errorf("wl: RemoteWindmill.Guard cannot resolve %s:%s locally or from the list", marker, p)
			}
			return nil
		})
	}
	var visit func(*ir.Module) error
	visit = func(m *ir.Module) error {
		if m == nil {
			return nil
		}
		var inputs []ir.Input
		switch {
		case m.Leaf != nil:
			inputs = m.Leaf.Inputs
		case m.Subflow != nil:
			inputs = m.Subflow.Inputs
		case m.Provided != nil:
			inputs = m.Provided.Inputs
		}
		for _, in := range inputs {
			if in.Transform.Type == ir.Static {
				if err := check(in.Transform.Value); err != nil {
					return fmt.Errorf("step %s input_transforms[%s]: %w", m.ID, in.Name, err)
				}
			}
		}
		for _, list := range moduleBodies(m) {
			for _, child := range list {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, path := range slices.Sorted(maps.Keys(prog.Flows)) {
		f := prog.Flows[path]
		for _, e := range f.FlowEnv {
			if err := check(e.Value); err != nil {
				return fmt.Errorf("%s flow_env[%s]: %w", path, e.Name, err)
			}
		}
		for _, m := range append(slices.Clone(f.Modules), f.FailureModule, f.PreprocessorModule) {
			if err := visit(m); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	return nil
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
