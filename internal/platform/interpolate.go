package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/invakid404/windmill-lite/internal/jsonval"
)

// The interpolation walker of ADR 0007: resolution of $var:, $jsonvar:,
// $res: and the strings that name reserved variables, implemented once
// for the three contracts of WA-40, which it keeps apart:
//
//   - (a) the raw read (get_value, RawResource): no interpolation;
//   - (b) the client interpolated read (get_value_interpolated,
//     InterpolatedResource) of WA-12: without a job id, $WM_* strings stay
//     literal; with one they are that job's stored fields (APIEnv);
//   - (c) worker argument resolution (ResolveArgs) of JE-41, JE-42 and
//     WR-5: a leaf job's arguments before it runs, and flow_env (JE-38),
//     where a nested $res: is a read of contract (b) with the job's id,
//     which starts a depth counter of its own (WA-V3).

// customInstanceDB is the prefix of the paths that name one of Windmill's
// own databases, which the interpolated read does not look up as a
// resource (WA-12).
const customInstanceDB = "CUSTOM_INSTANCE_DB/"

// maxDepth is the depth at which both walkers fail, before they look at
// the value there: the deepest node allowed is at depth 49 (WA-12,
// JE-42).
const maxDepth = 50

// Arrays are walked only at a depth of at most maxArrayDepth, and only
// when they have at most maxArrayItems items; any other array is kept as
// it is, and nothing inside it is visited (WA-12, JE-42).
const (
	maxArrayDepth = 2
	maxArrayItems = 1000
)

// The markers whose presence anywhere in an argument's text makes worker
// argument resolution walk it (JE-42 rule 1, WR-5).
var argMarkers = [][]byte{[]byte("$var:"), []byte("$jsonvar:"), []byte("$res:"), []byte("$encrypted:")}

// CheckStaticReads visits references in a static argument without
// resolving them. Object keys and strings inside expressions are not inputs.
func CheckStaticReads(raw json.RawMessage, check func(marker, path string) error) error {
	root, err := parseJSON(raw)
	if err != nil {
		return errors.New("invalid static argument")
	}
	var visit func(*node) error
	visit = func(n *node) error {
		if n.kind == kString {
			marker, path, found := strings.Cut(n.text, ":")
			if !found {
				return nil
			}
			switch marker {
			case "$res", "$var", "$jsonvar":
				return check(marker, path)
			}
		}
		for _, children := range [][]*node{n.items, n.vals} {
			for _, child := range children {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return visit(root)
}

// storedNode is a resource's value as the API reads it from storage: the
// jsonb column's text (key order, duplicates and numbers as jsonb keeps
// them, FX-42), parsed by the backend's JSON library. A NULL value is
// JSON null (WA-12).
func storedNode(value json.RawMessage) (*node, *Error) {
	if len(bytes.TrimSpace(value)) == 0 {
		return &node{kind: kNull, text: "null"}, nil
	}
	stored, err := jsonval.FromProducer(value).Stored()
	if err != nil {
		return nil, internal("windmill-lite: the stored value cannot be read: %v", err)
	}
	n, err := parseJSON(stored)
	if err != nil {
		return nil, internal("windmill-lite: the stored value cannot be read: %v", err)
	}
	return n, nil
}

// RawResource answers a raw read of the resource at path (contract (a),
// resources/get_value): its value as stored, written out by the backend's
// JSON library, with nothing resolved.
func (s *Services) RawResource(ctx context.Context, path string) ([]byte, error) {
	r, ok, err := s.resource(ctx, path)
	switch {
	case err != nil:
		return nil, readError(err)
	case !ok:
		return nil, notFound("Resource %s not found", path)
	}
	n, e := storedNode(r.Value)
	if e != nil {
		return nil, e
	}
	return n.write(nil), nil
}

// InterpolatedResource answers an interpolated read of the resource at
// path (contract (b), resources/get_value_interpolated, WA-12): its stored
// value with $var:, $jsonvar: and nested $res: strings resolved. job is
// the reserved variables of the job the read names (APIEnv), whose $WM_*
// strings it resolves, or nil for a read without a job id, which leaves
// them literal, as the stock clients' reads do. The error is an *Error
// with the API's status and body: a missing resource, a missing variable,
// an invalid nested path, a $jsonvar: that is not JSON, or the depth
// limit.
func (s *Services) InterpolatedResource(ctx context.Context, path string, job map[string]string) ([]byte, error) {
	return s.InterpolatedResourceOf(ctx, path, heldJob(job))
}

// JobLookup finds the reserved variables of the job an interpolated read
// names by its job_id, which its $WM_* strings resolve from (APIEnv); its
// error fails the whole read, and is an *Error with the API's status and
// body, such as ReadJobEnv's 404, or another error, which the read
// returns as it is.
type JobLookup func() (map[string]string, error)

// heldJob is the lookup of a job whose reserved variables the caller
// holds, nil for none.
func heldJob(env map[string]string) JobLookup {
	if env == nil {
		return nil
	}
	return func() (map[string]string, error) { return env, nil }
}

// InterpolatedResourceOf is InterpolatedResource for a read whose job is
// found by job, nil for a read without a job id. As Windmill looks a
// read's job_id up (WA-12), job is called only when the walk meets a $WM_*
// string, at each such string: a value without one is read as if no job
// id had been sent, whatever the id names, and a lookup that fails fails
// the read only then.
func (s *Services) InterpolatedResourceOf(ctx context.Context, path string, job JobLookup) ([]byte, error) {
	w := &apiWalk{s: s, ctx: ctx, job: job}
	n, e := w.resource(path, 0, false)
	switch {
	case w.jobErr != nil:
		return nil, w.jobErr
	case e != nil:
		return nil, e
	}
	return n.write(nil), nil
}

// ResourceExists answers resources/exists from the local sources alone
// (localResource): the facade sends the route to the real Windmill, when
// the services have remote reads, for a path that none of them holds.
func (s *Services) ResourceExists(ctx context.Context, path string) (bool, error) {
	_, ok, err := s.localResource(ctx, path)
	if err != nil {
		return false, readError(err)
	}
	return ok, nil
}

// VariableExists answers variables/exists from the variable providers
// alone, as ResourceExists.
func (s *Services) VariableExists(ctx context.Context, path string) (bool, error) {
	_, ok, err := s.localVariable(ctx, path)
	if err != nil {
		return false, providerError(err)
	}
	return ok, nil
}

// ErrReadOnlyVariables marks an update of a variable through services
// whose variable service takes no writes (VariableUpdater).
var ErrReadOnlyVariables = errors.New("platform: the variable service is read-only")

// UpdateVariable answers variables/update ([WA-11]): it sets the value of
// an existing variable when value is not nil, and its secrecy when secret
// is not nil. As Windmill answers an update:
//
//   - a missing variable is the 404 `Not found: Variable not found at name
//     <path>`, written without Windmill's Rust location (D14);
//   - a secrecy that differs from the variable's, without a new value, is
//     the 400 `Bad request: cannot change is_secret without updating value
//     too`, and the variable is left as it was.
//
// Services whose variable service takes no writes fail with
// ErrReadOnlyVariables.
//
// [WA-11]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-11
func (s *Services) UpdateVariable(ctx context.Context, path string, value *string, secret *bool) error {
	u, ok := s.variableService().(VariableUpdater)
	if !ok {
		return ErrReadOnlyVariables
	}
	if value == nil && secret != nil {
		// Only a local variable can be updated: the real Windmill is not
		// asked.
		v, found, err := s.localVariable(ctx, path)
		switch {
		case err != nil:
			return providerError(err)
		case !found:
			return notFound("Variable not found at name %s", path)
		case v.IsSecret != *secret:
			return &Error{Variant: "BadRequest", Message: "cannot change is_secret without updating value too"}
		}
	}
	found, err := u.UpdateVariable(ctx, path, value, secret)
	switch {
	case errors.Is(err, ErrReadOnlyVariables):
		return ErrReadOnlyVariables
	case err != nil:
		return internal("%v", err)
	case !found:
		return notFound("Variable not found at name %s", path)
	}
	return nil
}

func (s *Services) variableService() Variables {
	if s == nil {
		return nil
	}
	return s.Variables
}

// VariableValue answers variables/get_value (WA-11): the variable's value,
// a secret's plaintext as Secrets reveals it and the value resolvers
// leave it. A missing variable is the 404 `Not found: Variable <p> not
// found`; a secret no host secret service supplies is one that cannot be
// decrypted, the 500 `Internal: Error decrypting variable <p>: Internal:
// Could not decrypt value. …`, without Windmill's two locations (D14).
func (s *Services) VariableValue(ctx context.Context, path string) (string, error) {
	v, e := s.variableValue(ctx, path)
	if e != nil {
		return "", e
	}
	return v, nil
}

func (s *Services) variableValue(ctx context.Context, path string) (string, *Error) {
	v, ok, err := s.variable(ctx, path)
	switch {
	case err != nil:
		return "", providerError(err)
	case !ok:
		return "", notFound("Variable %s not found", path)
	case !v.IsSecret:
		return v.Value, nil
	}
	plain, err := s.secrets().Reveal(ctx, path, v)
	if errors.Is(err, ErrSecretUnavailable) {
		return "", internal("Error decrypting variable %s: Internal: %s", path, couldNotDecrypt)
	}
	if err != nil {
		return "", internal("%v", err)
	}
	if len(s.resolvers()) == 0 {
		return plain, nil
	}
	out, e := s.resolve(ctx, path, false, stringNode(plain))
	if e != nil {
		return "", e
	}
	if out.kind != kString {
		return "", internal("windmill-lite: a value resolver replaced the secret variable %s with a value that is not a string", path)
	}
	return out.text, nil
}

// resolve passes a value through the host's value resolvers, in order.
func (s *Services) resolve(ctx context.Context, path string, resource bool, n *node) (*node, *Error) {
	for _, r := range s.resolvers() {
		out, err := r.ResolveValue(ctx, path, resource, jsonval.FromProducer(n.write(nil)))
		if err != nil {
			return nil, internal("%v", err)
		}
		if n, err = parseJSON(out.Producer()); err != nil {
			return nil, internal("windmill-lite: a value resolver answered %s with text that is not JSON: %v", path, err)
		}
	}
	return n, nil
}

// apiWalk is one read of contract (b).
type apiWalk struct {
	s   *Services
	ctx context.Context
	// job finds the reserved variables $WM_* strings resolve from, nil
	// when they stay literal; jobErr is the error of its call that failed
	// the walk.
	job    JobLookup
	jobErr error
}

// resource loads and interpolates the resource at path, at depth: 0 for
// the read's own resource, whose absence is the direct not-found of
// WA-42, or the depth of the $res: string that names it plus one, whose
// absence is the not-found of a nested reference (written without
// Windmill's Rust location, D14).
//
// A read's own path under CUSTOM_INSTANCE_DB/ is refused before anything
// else (WA-12/h): the route answers a caller that authenticated with a
// job's token 401, whatever the job runs as, and every caller of a read
// windmill-lite serves is a job, whose token the facade checked, or the
// engine on a job's behalf (a $res: argument, resource()).
func (w *apiWalk) resource(path string, depth int, nested bool) (*node, *Error) {
	if depth == 0 && !nested && strings.HasPrefix(path, customInstanceDB) {
		return nil, &Error{Variant: "NotAuthorized", Message: "CUSTOM_INSTANCE_DB cannot be resolved from a job token ($WM_TOKEN)"}
	}
	r, ok, err := w.s.resource(w.ctx, path)
	switch {
	case err != nil:
		return nil, readError(err)
	case !ok && nested:
		return nil, notFound("Resource not found at name %s", path)
	case !ok:
		return nil, notFound("Resource %s not found", path)
	}
	n, e := storedNode(r.Value)
	if e != nil {
		return nil, e
	}
	if n, e = w.walk(n, depth); e != nil {
		return nil, e
	}
	if len(w.s.resolvers()) == 0 {
		return n, nil
	}
	return w.s.resolve(w.ctx, path, true, n)
}

func (w *apiWalk) walk(n *node, depth int) (*node, *Error) {
	if depth >= maxDepth {
		return nil, internal("Maximum resource/variable interpolation depth (50) exceeded; this usually indicates a circular `$res:` or `$var:` reference")
	}
	switch n.kind {
	case kString:
		s := n.text
		switch {
		case strings.HasPrefix(s, "$var:"):
			v, e := w.s.variableValue(w.ctx, s[len("$var:"):])
			if e != nil {
				return nil, e
			}
			return stringNode(v), nil
		case strings.HasPrefix(s, "$jsonvar:"):
			v, e := w.s.variableValue(w.ctx, s[len("$jsonvar:"):])
			if e != nil {
				return nil, e
			}
			parsed, err := parseJSON([]byte(v))
			if err != nil {
				return nil, internal("Failed to parse $jsonvar value as JSON: %v", err)
			}
			return parsed, nil
		case strings.HasPrefix(s, "$res:"):
			p := s[len("$res:"):]
			if len(strings.Split(p, "/")) < 2 {
				return nil, internal("Invalid resource path: %s", p)
			}
			return w.resource(p, depth+1, true)
		case strings.HasPrefix(s, "$WM_") && w.job != nil:
			env, err := w.job()
			if err != nil {
				w.jobErr = err
				var pe *Error
				if errors.As(err, &pe) {
					return nil, pe
				}
				return nil, internal("%v", err)
			}
			if v, ok := env[s[1:]]; ok {
				return stringNode(v), nil
			}
		}
		return n, nil
	case kObject:
		out := &node{kind: kObject, keys: n.keys, vals: make([]*node, len(n.vals))}
		for i, v := range n.vals {
			var e *Error
			if out.vals[i], e = w.walk(v, depth+1); e != nil {
				return nil, e
			}
		}
		return out, nil
	case kArray:
		if depth > maxArrayDepth || len(n.items) > maxArrayItems {
			return n, nil
		}
		out := &node{kind: kArray, items: make([]*node, len(n.items))}
		for i, v := range n.items {
			var e *Error
			if out.items[i], e = w.walk(v, depth+1); e != nil {
				return nil, e
			}
		}
		return out, nil
	}
	return n, nil
}

// APIEnv returns the reserved variables that an interpolated read with a
// job's id resolves $WM_* strings from, for the job whose process
// environment is env (WA-V3): the same, except WM_ROOT_JOB_ID, which is
// the job's stored root rather than its effective root. The queue drops a
// stored root equal to the innermost root, the parent or the job itself
// (WA-V1), and an absent one is "", so a step directly in a top-level flow
// sees "" there while its process sees the flow.
func APIEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	if root := env["WM_ROOT_JOB_ID"]; root == env["WM_ROOT_FLOW_JOB_ID"] || root == env["WM_FLOW_JOB_ID"] || root == env["WM_JOB_ID"] {
		out["WM_ROOT_JOB_ID"] = ""
	}
	return out
}

// ResolveArgs is worker argument resolution (contract (c), JE-41, JE-42,
// WR-5): the arguments a leaf job's script receives, from its stored
// arguments, a JSON object. An argument whose text holds none of $var:,
// $jsonvar:, $res: and $encrypted: is kept as it is. Any other is parsed,
// walked and written out again by the backend's JSON library (FX-42 rule
// 2): a string that starts with a marker becomes the variable (a string),
// the variable parsed as JSON, the resource's interpolated value (a read
// of contract (b) with apiEnv, the job's APIEnv), or the decrypted
// $encrypted: value (opened by windmill-lite when SealForRoot sealed it
// for env's WM_ROOT_JOB_ID, else by the host's Secrets); a string $<NAME>
// becomes env[NAME], the job's reserved variables, when env has it; and
// nothing a substitution produced is walked again. The members keep their
// order. flow_env is resolved the same way (JE-38).
//
// The error is an *Error, which fails the job before its script runs:
// “Variable <p> not found for `<name>`: <cause>“, “Resource <p> not
// found for `<name>`: <cause>“ (cause the API's error text), an invalid
// $res: path, a $jsonvar: that is not JSON, or the depth limit, each
// naming the innermost object key or the argument.
func (s *Services) ResolveArgs(ctx context.Context, args jsonval.Value, env, apiEnv map[string]string) (jsonval.Value, error) {
	text := args.Producer()
	if !hasMarker(text) {
		return args, nil
	}
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return jsonval.Value{}, fmt.Errorf("platform: the arguments are not a JSON object")
	}
	w := &workerWalk{s: s, ctx: ctx, env: env, apiEnv: apiEnv}
	out := []byte{'{'}
	for i := 0; dec.More(); i++ {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return jsonval.Value{}, fmt.Errorf("platform: the arguments are not a JSON object")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return jsonval.Value{}, fmt.Errorf("platform: the arguments are not a JSON object: %w", err)
		}
		if i > 0 {
			out = append(out, ',')
		}
		out = appendString(out, key)
		out = append(out, ':')
		if !hasMarker(raw) {
			out = append(out, raw...)
			continue
		}
		n, err := parseJSON(raw)
		if err != nil {
			return jsonval.Value{}, fmt.Errorf("platform: argument %s: %w", key, err)
		}
		r, e := w.walk(key, n, 0)
		if e != nil {
			return jsonval.Value{}, e
		}
		out = r.write(out)
	}
	if _, err := dec.Token(); err != nil {
		return jsonval.Value{}, fmt.Errorf("platform: the arguments are not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return jsonval.Value{}, fmt.Errorf("platform: the arguments are not a JSON object")
	}
	return jsonval.FromProducer(append(out, '}')), nil
}

func hasMarker(text []byte) bool {
	for _, m := range argMarkers {
		if bytes.Contains(text, m) {
			return true
		}
	}
	return false
}

// workerWalk is one resolution of contract (c).
type workerWalk struct {
	s           *Services
	ctx         context.Context
	env, apiEnv map[string]string
}

// walk resolves n, which is at depth below the argument and whose
// innermost object key (or the argument itself) is name.
func (w *workerWalk) walk(name string, n *node, depth int) (*node, *Error) {
	if depth >= maxDepth {
		return nil, internal("Maximum resource/variable interpolation depth (50) exceeded for `%s`; this usually indicates a circular `$res:` or `$var:` reference", name)
	}
	switch n.kind {
	case kString:
		s := n.text
		switch {
		case strings.HasPrefix(s, "$var:"):
			p := s[len("$var:"):]
			v, e := w.s.variableValue(w.ctx, p)
			if e != nil && e.Unanswered {
				// A real Windmill that did not answer is not a missing
				// variable.
				return nil, e
			}
			if e != nil {
				return nil, notFound("Variable %s not found for `%s`: %s", p, name, e.Body())
			}
			return stringNode(v), nil
		case strings.HasPrefix(s, "$jsonvar:"):
			p := s[len("$jsonvar:"):]
			v, e := w.s.variableValue(w.ctx, p)
			if e != nil && e.Unanswered {
				// A real Windmill that did not answer is not a missing
				// variable.
				return nil, e
			}
			if e != nil {
				return nil, notFound("Variable %s not found for `%s`: %s", p, name, e.Body())
			}
			parsed, err := parseJSON([]byte(v))
			if err != nil {
				return nil, internal("Failed to parse $jsonvar value as JSON: %v", err)
			}
			return parsed, nil
		case strings.HasPrefix(s, "$res:"):
			p := s[len("$res:"):]
			if len(strings.Split(p, "/")) < 2 && !strings.HasPrefix(p, customInstanceDB) {
				return nil, internal("Argument `%s` is an invalid resource path: %s", name, p)
			}
			r, e := (&apiWalk{s: w.s, ctx: w.ctx, job: heldJob(w.apiEnv)}).resource(p, 0, false)
			if e != nil && (e.StoreFailure || e.Unanswered) {
				// An outage of the store, or a real Windmill that did not
				// answer, is not a missing resource.
				return nil, e
			}
			if e != nil {
				return nil, notFound("Resource %s not found for `%s`: %s", p, name, e.Body())
			}
			return r, nil
		case strings.HasPrefix(s, "$encrypted:"):
			// A value windmill-lite sealed for the job's root (JE-38) is
			// its own to open; any other is the host's.
			blob := s[len("$encrypted:"):]
			plain, own := openForRoot(w.env["WM_ROOT_JOB_ID"], blob)
			var err error
			if !own {
				plain, err = w.s.secrets().Decrypt(w.ctx, blob)
			}
			if err != nil {
				var pe *Error
				switch {
				case errors.As(err, &pe):
					return nil, pe
				case errors.Is(err, ErrSecretUnavailable):
					// JE-42/j: a value no host secret service decrypts
					// fails as one Windmill cannot decrypt.
					return nil, internal("%s", couldNotDecrypt)
				}
				return nil, internal("%v", err)
			}
			parsed, err := parseJSON([]byte(plain))
			if err != nil {
				return nil, internal("Failed to decrypt '$encrypted:' value: %v", err)
			}
			return parsed, nil
		case strings.HasPrefix(s, "$"):
			if v, ok := w.env[s[1:]]; ok {
				return stringNode(v), nil
			}
		}
		return n, nil
	case kObject:
		out := &node{kind: kObject, keys: n.keys, vals: make([]*node, len(n.vals))}
		for i, v := range n.vals {
			var e *Error
			if out.vals[i], e = w.walk(n.keys[i], v, depth+1); e != nil {
				return nil, e
			}
		}
		return out, nil
	case kArray:
		if depth > maxArrayDepth || len(n.items) > maxArrayItems {
			return n, nil
		}
		out := &node{kind: kArray, items: make([]*node, len(n.items))}
		for i, v := range n.items {
			var e *Error
			if out.items[i], e = w.walk(name, v, depth+1); e != nil {
				return nil, e
			}
		}
		return out, nil
	}
	return n, nil
}
