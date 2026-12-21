package engine

import (
	"bytes"
	"encoding/json"
	"strings"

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
			if strings.Contains(text, q+c) {
				return true
			}
		}
	}
	return false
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
// whole text is valid.
//
// [JE-53]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-53
// [JE-54]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-54
// [JE-15]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-15
func refusedReference(text string, produced, input []byte) (ref string, ok bool) {
	if !mayHoldReference(produced) {
		return "", false
	}
	var inputs map[string]bool
	stringValues(produced, func(s string) bool {
		if referenceMarker(s) == "" || writtenIn(text, s) {
			return true
		}
		if inputs == nil {
			inputs = map[string]bool{}
			if mayHoldReference(input) {
				stringValues(input, func(v string) bool {
					inputs[v] = true
					return true
				})
			}
		}
		if inputs[s] {
			return true
		}
		ref, ok = s, true
		return false
	})
	if ok && !json.Valid(produced) {
		return "", false
	}
	return ref, ok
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
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	// level is an open container: an object, whose next token is a key
	// when key is set, or an array.
	type level struct{ object, key bool }
	var open []level
	for {
		t, err := dec.Token()
		if err != nil {
			return
		}
		isKey := false
		if n := len(open); n > 0 && open[n-1].object && t != json.Delim('}') {
			// An object's tokens alternate: a key, then its value.
			isKey = open[n-1].key
			open[n-1].key = !isKey
		}
		switch v := t.(type) {
		case json.Delim:
			switch v {
			case '{':
				open = append(open, level{object: true, key: true})
			case '[':
				open = append(open, level{})
			default:
				open = open[:len(open)-1]
			}
		case string:
			if !isKey && !f(v) {
				return
			}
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
// computed in fr's flow for site of step: a refusedRef, or nil. Its
// callers call it only when Config.RefuseComputedReferences is on, and
// build its step and site only then, so the rule costs a run without it
// nothing (TestRefuseComputedReferencesOffAllocates).
func (r *run) computedRef(fr *frame, text string, v jsonval.Value, step, site string) error {
	if ref, ok := refusedReference(text, v.Producer(), fr.input.Producer()); ok {
		return &refusedRef{step: step, site: site, ref: ref}
	}
	return nil
}
