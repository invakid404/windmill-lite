package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"index/suffixarray"
	"strings"
	"unicode/utf8"

	"github.com/invakid404/windmill-lite/internal/jsonval"
)

// The reference rule of Windmill 1.901.0 and later, which windmill-lite
// follows only when Config.RefuseComputedReferences is on (D27): a step
// argument or a for loop's iterator that an expression computes must not
// hold a reference that is neither written in that expression nor a string
// of the flow's input ([JE-53]). Off, every computed reference reaches the
// leaf step as before, which resolves it ([JE-41]).
//
// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
// [JE-41]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-41

// referenceMarkers are the prefixes that make a string a reference
// ([JE-53]): a string that starts with one, at any depth of the value.
//
// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
var referenceMarkers = []string{"$res:", "$var:", "$jsonvar:", "$encrypted:", "$WM_"}

// referenceMarker returns the marker s starts with, or "" when s is no
// reference.
func referenceMarker(s string) string {
	for _, m := range referenceMarkers {
		if strings.HasPrefix(s, m) {
			return m
		}
	}
	return ""
}

// writtenIn reports whether the expression text covers ref, a reference
// it produced ([JE-54]). The test reads only the text: a quote, ', " or a
// backtick, immediately followed by the whole reference covers it,
// wherever the quote stands, in a string, a template literal's head or a
// comment. For $res:, $var: and $jsonvar:, a quote followed by the marker
// and the path's first two segments with their slashes, such as
// "$res:f/folder/", covers every reference of that marker below them.
// $encrypted: and $WM_ references are covered only whole.
//
// [JE-54]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-54
func writtenIn(text, ref string) bool {
	return writtenWith(func(q, c string) bool { return strings.Contains(text, q+c) }, ref)
}

// writtenWith is writtenIn with contains, which reports whether the
// expression text holds the quote q followed by c, as its one view of the
// text.
func writtenWith(contains func(q, c string) bool, ref string) bool {
	covers := []string{ref}
	switch m := referenceMarker(ref); m {
	case "$res:", "$var:", "$jsonvar:":
		path := ref[len(m):]
		if i := strings.IndexByte(path, '/'); i >= 0 {
			if j := strings.IndexByte(path[i+1:], '/'); j >= 0 {
				covers = append(covers, m+path[:i+1+j+1])
			}
		}
	}
	for _, c := range covers {
		for _, q := range []string{`"`, `'`, "`"} {
			if contains(q, c) {
				return true
			}
		}
	}
	return false
}

// writtenIndex builds its index past the first writtenDirect references
// of an expression longer than writtenIndexMin bytes, once its direct
// searches have read writtenBudget times the expression's length.
const (
	writtenDirect   = 8
	writtenIndexMin = 1 << 10
	writtenBudget   = 8
)

// writtenIndex answers writtenIn for the references of one expression. A
// direct search reads the text up to its first match, or all of it, so the
// searches for many references of a long expression can read the text many
// times over. writtenIndex counts the bytes that its direct searches read,
// charging the whole text for a miss. Once due, it builds a suffix array of
// the text, in time linear in its length, and answers each later search
// with a lookup in time O(len(query) × log len(text)). Before that, its
// direct searches read at most writtenBudget lengths of the text plus one
// reference's searches, so a few references that match early never pay for
// an index of a long text. Lookup finds the occurrences of a substring, so
// it finds one exactly when strings.Contains does: the answer is writtenIn's
// either way.
type writtenIndex struct {
	text string
	// refs is how many references the direct searches have answered, and
	// read how many bytes they have read.
	refs, read int
	index      *suffixarray.Index
	// query holds the quote and the reference of a lookup.
	query []byte
}

// due reports whether the next search should build the index first.
func (w *writtenIndex) due() bool {
	return w.index == nil && w.refs >= writtenDirect && len(w.text) > writtenIndexMin && w.read >= writtenBudget*len(w.text)
}

// build indexes the text, in time linear in its length.
func (w *writtenIndex) build() {
	w.index = suffixarray.New([]byte(w.text))
}

func (w *writtenIndex) covers(ref string) bool {
	if w.due() {
		w.build()
	}
	if w.index != nil {
		return writtenWith(w.lookup, ref)
	}
	w.refs++
	return writtenWith(w.direct, ref)
}

// direct searches the text for the quote q followed by c, and counts the
// bytes that it reads: through the match, or the whole text.
func (w *writtenIndex) direct(q, c string) bool {
	i := strings.Index(w.text, q+c)
	if i < 0 {
		w.read += len(w.text)
		return false
	}
	w.read += i + len(q) + len(c)
	return true
}

// lookup searches the index for the quote q followed by c.
func (w *writtenIndex) lookup(q, c string) bool {
	w.query = append(append(w.query[:0], q...), c...)
	return len(w.index.Lookup(w.query, 1)) > 0
}

// refusedReference applies the rule to one computed value ([JE-53]): text
// is the expression as written, produced the value's JSON text, and input
// the JSON text of the flow input it was computed in, flow_input. It
// returns the first string of produced, in the order of its text, that is
// a reference, is not written in text ([JE-54]) and is not equal to a
// string value of input at any depth; ok is false when there is none.
// Object keys are never references. A value that is not one whole JSON
// text, which its storage refuses later ([JE-15]), refuses nothing here,
// even when a reference comes before the point where it stops being JSON:
// the walk can see that string first, so a candidate counts only once the
// whole text is one JSON value (oneValue), at any nesting depth.
//
// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
// [JE-54]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-54
// [JE-15]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-15
func refusedReference(text string, produced, input []byte) (ref string, ok bool) {
	ref, ok, _ = refusedReferenceIn(context.Background(), text, produced, input)
	return ref, ok
}

// The rule checks the run's context each time it has read refsCheckEvery
// strings or refsCheckBytes bytes since its last check, in the value, the
// flow input and its direct searches of the expression together.
const (
	refsCheckEvery = 256
	refsCheckBytes = 64 << 10
)

// refsPace checks the run's context at the rule's pace of reading.
type refsPace struct {
	ctx context.Context
	// strings and bytes are what the rule has read since the last check.
	strings, bytes int
	err            error
}

// read counts bytes and strings more read, checks the context when either
// count reaches its bound, and reports whether the run is still live.
func (p *refsPace) read(bytes, strings int) bool {
	if p.bytes += bytes; p.bytes >= refsCheckBytes {
		return p.check()
	}
	if p.strings += strings; p.strings >= refsCheckEvery {
		return p.check()
	}
	return p.err == nil
}

// check checks the context now and reports whether the run is still live.
func (p *refsPace) check() bool {
	p.strings, p.bytes = 0, 0
	if p.err == nil {
		p.err = context.Cause(p.ctx)
	}
	return p.err == nil
}

// testHookRefsExit, when set by a test, runs as refusedReferenceIn returns,
// before its last check of the context.
var testHookRefsExit func()

// refusedReferenceIn is refusedReference within the run's context. It
// checks ctx on entry, at the pace of refsPace while it reads, before and
// after it builds an index, and on every exit. Once ctx is done it stops
// with its cause, as an evaluation does, whatever it has found, so that a
// run that ends while the rule reads never starts the step.
func refusedReferenceIn(ctx context.Context, text string, produced, input []byte) (ref string, ok bool, err error) {
	defer func() {
		if testHookRefsExit != nil {
			testHookRefsExit()
		}
		if cause := context.Cause(ctx); cause != nil {
			ref, ok, err = "", false, cause
		}
	}()
	if context.Cause(ctx) != nil || !mayHoldReference(produced) {
		return "", false, nil
	}
	pace := refsPace{ctx: ctx}
	// walk calls f with each string value of text, counting each string
	// and the bytes read up to each value.
	walk := func(text []byte, f func(string) bool) {
		at := 0
		walkJSON(text, func(s string) bool {
			return pace.read(0, 1) && f(s)
		}, func(i int) bool {
			n := i - at
			at = i
			return pace.read(n, 0)
		})
	}
	written := writtenIndex{text: text}
	var inputs map[string]bool
	walk(produced, func(s string) bool {
		if referenceMarker(s) == "" {
			return true
		}
		if written.due() {
			// The build reads the whole text at once: check before and
			// after it.
			if !pace.check() {
				return false
			}
			written.build()
			if !pace.check() {
				return false
			}
		}
		read := written.read
		covered := written.covers(s)
		if !pace.read(written.read-read, 0) {
			return false
		}
		if covered {
			return true
		}
		if inputs == nil {
			inputs = map[string]bool{}
			if mayHoldReference(input) {
				walk(input, func(v string) bool {
					inputs[v] = true
					return true
				})
			}
			if pace.err != nil {
				return false
			}
		}
		if inputs[s] {
			return true
		}
		ref, ok = s, true
		return false
	})
	if pace.err != nil {
		return "", false, pace.err
	}
	if ok && !oneValue(produced) {
		return "", false, nil
	}
	return ref, ok, nil
}

// oneValue reports whether text is exactly one complete JSON value, with
// nothing but white space after it, at any nesting depth. json.Valid
// answers most texts at once, but it refuses a value nested deeper than
// 10000, and so does encoding/json's token reader; scanJSON, which keeps
// its own stack, then tells such a value apart from text that is not JSON.
func oneValue(text []byte) bool {
	return json.Valid(text) || scanJSON(text, nil)
}

// mayHoldReference is a quick test that text may hold a string value that
// starts with a dollar sign, written as such or escaped.
func mayHoldReference(text []byte) bool {
	return bytes.IndexByte(text, '$') >= 0 || bytes.Contains(text, []byte(`\u0024`))
}

// stringValues calls f with each string value of the JSON text, object
// members' values and array items at any depth, in the order of the text,
// until f returns false. Object keys are skipped. It stops quietly at text
// that is not JSON.
func stringValues(text []byte, f func(string) bool) {
	scanJSON(text, f)
}

// scanJSON reads text as one JSON value, with no limit on its nesting
// depth, and calls f, when it is not nil, with each string value that is
// not an object key, in the order of the text. It reports whether text is
// exactly one JSON value with only white space around it, which json.Valid
// reports for a value of up to 10000 levels; it stops, and reports false,
// at the first byte that is not JSON or when f returns false.
func scanJSON(text []byte, f func(string) bool) bool {
	return walkJSON(text, f, nil)
}

// walkJSON is scanJSON with read, when it is not nil, called before each
// value with the count of bytes read so far; it stops, and reports false,
// when read returns false.
func walkJSON(text []byte, f func(string) bool, read func(int) bool) bool {
	i := 0
	space := func() {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') {
			i++
		}
	}
	// str reads the string at i; a value's is passed to f.
	str := func(value bool) bool {
		start := i
		if i >= len(text) || text[i] != '"' {
			return false
		}
		escaped := false
		for i++; ; i++ {
			if i >= len(text) {
				return false
			}
			c := text[i]
			if c == '"' {
				break
			}
			if c < 0x20 {
				return false
			}
			if c != '\\' {
				continue
			}
			escaped = true
			if i++; i >= len(text) {
				return false
			}
			switch text[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if i+4 >= len(text) {
					return false
				}
				for _, h := range text[i+1 : i+5] {
					if !('0' <= h && h <= '9' || 'a' <= h && h <= 'f' || 'A' <= h && h <= 'F') {
						return false
					}
				}
				i += 4
			default:
				return false
			}
		}
		i++
		if !value || f == nil {
			return true
		}
		raw := text[start:i]
		s := string(raw[1 : len(raw)-1])
		if escaped || !utf8.Valid(raw) {
			// One string token, which decodes as encoding/json decodes it.
			if json.Unmarshal(raw, &s) != nil {
				return false
			}
		}
		return f(s)
	}
	digits := func() bool {
		start := i
		for i < len(text) && '0' <= text[i] && text[i] <= '9' {
			i++
		}
		return i > start
	}
	num := func() bool {
		if text[i] == '-' {
			i++
		}
		switch {
		case i < len(text) && text[i] == '0':
			i++
		case !digits():
			return false
		}
		if i < len(text) && text[i] == '.' {
			if i++; !digits() {
				return false
			}
		}
		if i < len(text) && (text[i] == 'e' || text[i] == 'E') {
			if i++; i < len(text) && (text[i] == '+' || text[i] == '-') {
				i++
			}
			if !digits() {
				return false
			}
		}
		return true
	}
	// key reads an object member's key and its colon.
	key := func() bool {
		space()
		if !str(false) {
			return false
		}
		space()
		if i >= len(text) || text[i] != ':' {
			return false
		}
		i++
		return true
	}
	// open holds the closing byte of each open container, innermost last.
	var open []byte
	for {
		space()
		if i >= len(text) || read != nil && !read(i) {
			return false
		}
		switch c := text[i]; {
		case c == '[' || c == '{':
			i++
			space()
			if i < len(text) && text[i] == c+2 {
				// An empty container: ']' and '}' are '[' and '{' plus 2.
				i++
				break
			}
			open = append(open, c+2)
			if c == '{' && !key() {
				return false
			}
			continue
		case c == '"':
			if !str(true) {
				return false
			}
		case c == '-' || '0' <= c && c <= '9':
			if !num() {
				return false
			}
		default:
			lit := false
			for _, w := range []string{"true", "false", "null"} {
				if bytes.HasPrefix(text[i:], []byte(w)) {
					i += len(w)
					lit = true
					break
				}
			}
			if !lit {
				return false
			}
		}
		// After a value: close containers, then a comma, or the end.
		for {
			space()
			if len(open) == 0 {
				return i == len(text)
			}
			if i >= len(text) {
				return false
			}
			if text[i] == open[len(open)-1] {
				i++
				open = open[:len(open)-1]
				continue
			}
			if text[i] != ',' {
				return false
			}
			i++
			if open[len(open)-1] == '}' && !key() {
				return false
			}
			break
		}
	}
}

// refusedRef is a computed reference that the rule refuses ([JE-53]): the
// id of the step whose job would have received it (the loop's in a
// collapsed iteration), the site, "input `<name>`" or "iterator", and the
// reference.
//
// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
type refusedRef struct{ step, site, ref string }

// Error is Windmill's text for the refusal ([JE-53]): its ending names
// the script function that reads the reference's kind instead.
//
// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
func (e *refusedRef) Error() string {
	m := referenceMarker(e.ref)
	rest := e.ref[len(m):]
	var instead string
	switch m {
	case "$res:":
		instead = "fetch it in the script with `getResource(\"" + rest + "\")` (TypeScript) or `wmill.get_resource(\"" + rest + "\")` (Python)."
	case "$var:", "$jsonvar:":
		instead = "fetch it in the script with `getVariable(\"" + rest + "\")` (TypeScript) or `wmill.get_variable(\"" + rest + "\")` (Python)."
	case "$WM_":
		instead = "read the `WM_" + rest + "` environment variable in the script."
	default:
		instead = "pass the original value through unchanged."
	}
	return "Step `" + e.step + "`, " + e.site + ": the expression produced `" + e.ref +
		"`, which is neither written in the expression nor passed as a flow input. References built at runtime are not resolved." +
		" Write it literally (at least up to its folder or user, as in `$res:f/folder/${...}`), pass it as a flow input, or " + instead
}

// computedRef applies the rule to v, the value that the expression text
// computed in fr's flow for site of step: a refusedRef, nil, or the cause
// of ctx when the run ended while the rule read v, which its callers
// handle as an evaluation's. Its
// callers call it only when Config.RefuseComputedReferences is on, and
// build its step and site only then, so the rule costs a run without it
// nothing (TestRefuseComputedReferencesOffAllocates).
func (r *run) computedRef(ctx context.Context, fr *frame, text string, v jsonval.Value, step, site string) error {
	ref, ok, err := refusedReferenceIn(ctx, text, v.Producer(), fr.input.Producer())
	switch {
	case err != nil:
		return err
	case ok:
		return &refusedRef{step: step, site: site, ref: ref}
	}
	return nil
}
