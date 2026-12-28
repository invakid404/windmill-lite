package platform

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// RemoteReader reads, on a real Windmill, the resources and variables that
// no local source of the services holds (ADR 0007, remote reads): the
// records as Windmill stores them, which the walker then interpolates as it
// interpolates a local value, so each read contract keeps its own rules.
// It also sends the read routes that windmill-lite answers from Windmill
// unchanged: the listing and the exists checks. It never writes.
//
// Its errors are *Error: Windmill's own error answer, with its status and
// text, or a request that got no answer, 503 when it was never written and
// 504 when it was, marked Unanswered. No error holds the token.
type RemoteReader interface {
	// Resource reads the resource at path in workspace: its type and its
	// value as stored, nothing resolved. It returns false, and no error,
	// when the real Windmill has no resource there.
	Resource(ctx context.Context, workspace, path string) (Resource, bool, error)
	// Variable reads the variable at path in workspace: its value, a
	// secret's plaintext, and whether it is secret. It returns false, and
	// no error, when the real Windmill has no variable there.
	Variable(ctx context.Context, workspace, path string) (Variable, bool, error)
	// ForwardRead sends a GET of the step's own API path and query to the
	// real Windmill and returns the answer, whatever its status. path is
	// as the facade received it, escaped, under /api/.
	ForwardRead(ctx context.Context, path, query string) (*Forwarded, error)
}

type readGuard interface {
	CheckRead(kind, path string) error
}

// runReads is one run's remote reads: it keeps the record of each
// resource and each variable that the run's first read of its path in a
// workspace got from the real Windmill, found or missing, and answers the
// run's later reads of that path in that workspace from it, so that a run
// makes one successful record lookup of a path there. An answer that is an
// error is not kept: the next read asks again. Reads of one path that
// overlap share one request. The forwarded reads, the listing and the
// exists checks, are never kept. It is safe for concurrent use.
type runReads struct {
	r     RemoteReader
	guard readGuard

	mu        sync.Mutex
	resources map[string]*cacheEntry[Resource]
	variables map[string]*cacheEntry[Variable]
	// secrets are the plaintexts of the secret variables read, for the
	// host's masking (Services.RemoteSecrets).
	secrets []string
}

// newRunReads returns one run's remote reads over r, nil for none. Over
// the reads of another run, it reads through what they read through, and
// shares nothing with them.
func newRunReads(r RemoteReader) RemoteReader {
	switch c := r.(type) {
	case nil:
		return nil
	case *runReads:
		r = c.r
	}
	c := &runReads{r: r, resources: map[string]*cacheEntry[Resource]{}, variables: map[string]*cacheEntry[Variable]{}}
	c.guard, _ = r.(readGuard)
	return c
}

func (c *runReads) Resource(ctx context.Context, workspace, path string) (Resource, bool, error) {
	if c.guard != nil {
		if err := c.guard.CheckRead("resources", path); err != nil {
			return Resource{}, false, err
		}
	}
	return cachedRead(ctx, &c.mu, c.resources, workspace+"\x00"+path, func(ctx context.Context, _ string) (Resource, bool, error) {
		return c.r.Resource(ctx, workspace, path)
	})
}

func (c *runReads) Variable(ctx context.Context, workspace, path string) (Variable, bool, error) {
	if c.guard != nil {
		if err := c.guard.CheckRead("variables", path); err != nil {
			return Variable{}, false, err
		}
	}
	return cachedRead(ctx, &c.mu, c.variables, workspace+"\x00"+path, func(ctx context.Context, _ string) (Variable, bool, error) {
		v, ok, err := c.r.Variable(ctx, workspace, path)
		if err == nil && ok && v.IsSecret && v.Value != "" {
			c.mu.Lock()
			c.secrets = append(c.secrets, v.Value)
			c.mu.Unlock()
		}
		return v, ok, err
	})
}

func (c *runReads) ForwardRead(ctx context.Context, path, query string) (*Forwarded, error) {
	return c.r.ForwardRead(ctx, path, query)
}

// RemoteSecrets returns the plaintext of each secret variable that the
// services' run has read from the real Windmill so far (RemoteReads), nil
// for none. The host never gave these values, so windmill-lite masks them
// in what it passes on of the run, as it masks the host's own secrets. A
// later read may add one, so each use asks again.
func (s *Services) RemoteSecrets() []string {
	c, ok := s.remoteReads().(*runReads)
	if !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.secrets)
}

func (s *Services) remoteReads() RemoteReader {
	if s == nil {
		return nil
	}
	return s.RemoteReads
}

// readWorkspaceKey is the context key of the workspace of one platform
// call's reads (WithReadWorkspace).
type readWorkspaceKey struct{}

// WithReadWorkspace returns ctx for the reads of one platform call made in
// the workspace ws: each read that goes to the real Windmill
// (RemoteReads), the reads that its interpolation makes included, goes
// there in ws, and the run keeps its record under ws. An empty ws leaves
// the services' own workspace. The resource store keeps the services'
// workspace either way.
func WithReadWorkspace(ctx context.Context, ws string) context.Context {
	if ws == "" {
		return ctx
	}
	return context.WithValue(ctx, readWorkspaceKey{}, ws)
}

// remoteWorkspace is the workspace in which a read under ctx goes to the
// real Windmill: the call's (WithReadWorkspace), else the services' own.
func (s *Services) remoteWorkspace(ctx context.Context) string {
	if ws, _ := ctx.Value(readWorkspaceKey{}).(string); ws != "" {
		return ws
	}
	return s.storeWorkspace()
}

// ForwardRead sends a read route that windmill-lite answers from the real
// Windmill unchanged, the step's own path and query (RemoteReader): nil,
// with nothing sent, when the services have no remote reads.
func (s *Services) ForwardRead(ctx context.Context, path, query string) (*Forwarded, error) {
	if s == nil || s.RemoteReads == nil {
		return nil, nil
	}
	return s.RemoteReads.ForwardRead(ctx, path, query)
}

// providerError is the API's error for a provider's failed read: the
// provider's own *Error, such as a real Windmill's answer, as it is; any
// other error as a 500 with its text.
func providerError(err error) *Error {
	var pe *Error
	if errors.As(err, &pe) {
		return pe
	}
	return internal("%v", err)
}
