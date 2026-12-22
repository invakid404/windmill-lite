package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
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

// coverOf returns the shortest string that covers ref, a reference that
// an expression produced, when a quote precedes it in the expression's
// text ([JE-54]). A quote, ', " or a backtick, immediately followed by the
// whole reference covers it, wherever the quote stands, in a string, a
// template literal's head or a comment. For $res:, $var: and $jsonvar:, a
// quote followed by the marker and the path's first two segments with
// their slashes, such as "$res:f/folder/", covers every reference of that
// marker below them; it is a prefix of each, so it is written wherever one
// of them is, and it is the cover returned. $encrypted: and $WM_
// references are covered only whole. Every cover starts with the marker's
// dollar sign.
//
// [JE-54]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/expressions.md#je-54
func coverOf(ref string) string {
	switch m := referenceMarker(ref); m {
	case "$res:", "$var:", "$jsonvar:":
		path := ref[len(m):]
		if i := strings.IndexByte(path, '/'); i >= 0 {
			if j := strings.IndexByte(path[i+1:], '/'); j >= 0 {
				return m + path[:i+1+j+1]
			}
		}
	}
	return ref
}

func isQuote(b byte) bool { return b == '"' || b == '\'' || b == '`' }

// refsMaxNodes is the most nodes that writtenRefs's trie may hold: its
// node numbers are int32. A variable, so that a test can lower it.
var refsMaxNodes = math.MaxInt32

// errRefsTooLarge is the rule's error for a value whose references need
// more than refsMaxNodes nodes: the rule cannot tell whether they are
// written, so it refuses to let the step run rather than pass them.
var errRefsTooLarge = errors.New("the computed value holds too many reference bytes for the reference rule to check")

// writtenRefs reports, for each of refs, whether the expression text
// covers it: whether text holds a quote immediately followed by its cover
// (coverOf). It reads the text once, with an Aho-Corasick automaton over
// the covers whose matches must start right after a quote.
//
// The automaton's states are the nodes of a trie of the covers, a node
// standing for the bytes on its path. After each byte of the text, the
// state is the longest suffix of the text read so far that is a node and
// that a quote precedes in the text. Since every cover starts with a
// dollar sign, the root leaves only on a dollar sign after a quote. A
// node's failure link is its longest proper suffix that is a node and that
// a quote precedes within the node's own bytes, which they determine. The
// suffixes that the state stands for are then exactly the state and its
// chain of failure links, as in the classic automaton, so a cover is
// written exactly when its node is reached on such a chain.
//
// The time is linear by construction: building the trie reads each cover
// once; the failure links take time linear in the covers' bytes, and the
// pass over the text linear in its bytes, by the classic argument that
// each failure step shortens the state and each byte lengthens it by at
// most one; marking stops at a node already marked, so it visits each node
// once. A node finds a child in its list of at most acWide children, or in
// a map past them. A cover longer than the text, less its quote, cannot
// match and is left out. The pass stops once every cover is found.
//
// pace is charged for all of it: a string and its bytes for each
// reference whose cover is found, a string for each answered, a byte for
// each byte of the text read, and a unit for each byte of a cover
// inserted, each node linked and each failure link or marked node
// followed, refsCheckUnits units at a time, so that no chain of failure
// links runs far past a check. The trie has a node for each byte of the covers at
// most, of 16 bytes and 4 more in the queue of the failure links; the
// children of a node with more than acWide take a map entry each as well.
// err is the context's cause once the run has ended, or errRefsTooLarge.
func writtenRefs(text string, refs []string, pace *refsPace) (written []bool, err error) {
	t, ends, remaining, err := newQuoteTrie(text, refs, pace)
	if err != nil {
		return nil, err
	}
	stop := func() ([]bool, error) { return nil, pace.err }
	// The pass. In the root state only a dollar sign after a quote leads
	// anywhere, so the pass skips to the next dollar sign, refsCheckBytes
	// at most at a time.
	state, read, j := int32(0), 0, 0
	for ; j < len(text) && remaining > 0; j++ {
		if j-read >= refsCheckBytes {
			if !pace.read(j-read, 0) {
				return stop()
			}
			read = j
		}
		ok := true
		if state == 0 {
			k := strings.IndexByte(text[j:min(len(text), read+refsCheckBytes)], '$')
			if k < 0 {
				j = min(len(text), read+refsCheckBytes) - 1
				continue
			}
			if j += k; j == 0 || !isQuote(text[j-1]) {
				continue
			}
			state, ok = t.step(0, '$', text[j-1])
		} else {
			state, ok = t.step(state, text[j], text[j-1])
		}
		if !ok {
			return stop()
		}
		found, ok := t.mark(state)
		if !ok {
			return stop()
		}
		remaining -= found
	}
	if !t.flush() || !pace.read(min(j, len(text))-read, 0) {
		return stop()
	}
	written = make([]bool, len(refs))
	for i, u := range ends {
		if !pace.read(0, 1) {
			return stop()
		}
		written[i] = u >= 0 && t.nodes[u].seen
	}
	return written, nil
}

// newQuoteTrie builds writtenRefs's automaton for the covers of refs
// that are shorter than text: the trie and its failure links. ends holds
// each reference's cover node, -1 for none, and remaining counts the
// distinct cover nodes.
func newQuoteTrie(text string, refs []string, pace *refsPace) (t *quoteTrie, ends []int32, remaining int, err error) {
	stop := func() (*quoteTrie, []int32, int, error) {
		if pace.err != nil {
			return nil, nil, 0, pace.err
		}
		return nil, nil, 0, errRefsTooLarge
	}
	// covers holds each reference's cover, "" for one at least as long as
	// the text, and size their bytes: the nodes reserved, up to 1 Mi,
	// since shared prefixes and repeated covers need fewer.
	covers := make([]string, len(refs))
	size := 1
	for i, ref := range refs {
		if !pace.read(len(ref), 1) {
			return stop()
		}
		if c := coverOf(ref); len(c) < len(text) {
			covers[i] = c
			size += len(c)
		}
	}
	t = &quoteTrie{nodes: make([]acNode, 1, max(1, min(size, 1<<20))), pace: pace}
	t.nodes[0] = acNode{kid: -1, sib: -1}
	ends = make([]int32, len(refs))
	for i, c := range covers {
		ends[i] = -1
		if c == "" {
			continue
		}
		if !pace.read(0, 1) {
			return stop()
		}
		u, j := int32(0), 0
		// Follow the trie while it holds c, then add the rest as a chain of
		// new nodes.
		for ; j < len(c) && t.nodes[u].kid >= 0; j++ {
			if !t.charge() {
				return stop()
			}
			v, ok := t.add(u, c[j])
			if !ok {
				return stop()
			}
			u = v
		}
		for ; j < len(c); j++ {
			if !t.charge() || len(t.nodes) >= refsMaxNodes {
				return stop()
			}
			v := int32(len(t.nodes))
			t.nodes = append(t.nodes, acNode{kid: -1, sib: -1, b: c[j]})
			t.nodes[u].kid = v
			u = v
		}
		if !t.nodes[u].end {
			t.nodes[u].end = true
			remaining++
		}
		ends[i] = u
	}
	// Failure links, in breadth-first order: the root's child, the
	// dollar sign, fails to the root.
	queue := make([]int32, 0, len(t.nodes))
	for v := t.nodes[0].kid; v >= 0; v = t.nodes[v].sib {
		queue = append(queue, v)
	}
	for q := 0; q < len(queue); q++ {
		u := queue[q]
		for v := t.nodes[u].kid; v >= 0; v = t.nodes[v].sib {
			if !t.charge() {
				return stop()
			}
			f, ok := t.step(t.nodes[u].fail, t.nodes[v].b, t.nodes[u].b)
			if !ok {
				return stop()
			}
			t.nodes[v].fail = f
			queue = append(queue, v)
		}
	}
	if !t.flush() {
		return stop()
	}
	return t, ends, remaining, nil
}

// acNode is a node of a quoteTrie.
type acNode struct {
	// kid is the first child, sib the next sibling, -1 for none, and fail
	// the failure link.
	kid, sib, fail int32
	// b is the byte on the edge into the node.
	b byte
	// wide is set once the node's children are in the trie's map too;
	// end marks a cover's last byte, and seen a node that the pass found.
	wide, end, seen bool
}

// acWide is how many children a node finds by its list alone.
const acWide = 16

// quoteTrie is writtenRefs's automaton. Node 0 is the root.
type quoteTrie struct {
	nodes []acNode
	wide  map[uint64]int32
	// pace is charged for the trie's work, which work counts in units of a
	// byte inserted, a node linked, a failure link followed or a node
	// marked, refsCheckUnits at a time.
	pace *refsPace
	work int
}

// refsCheckUnits is how many units of work a quoteTrie counts before it
// charges its pace.
const refsCheckUnits = 1 << 10

// charge counts one unit of work and reports whether the run is still
// live, charging the pace every refsCheckUnits units.
func (t *quoteTrie) charge() bool {
	if t.work++; t.work < refsCheckUnits {
		return true
	}
	return t.flush()
}

// flush charges the pace with the work counted so far.
func (t *quoteTrie) flush() bool {
	n := t.work
	t.work = 0
	return t.pace.read(n, 0)
}

// child returns u's child on b, or -1.
func (t *quoteTrie) child(u int32, b byte) int32 {
	if t.nodes[u].wide {
		if v, ok := t.wide[uint64(u)<<8|uint64(b)]; ok {
			return v
		}
		return -1
	}
	for v := t.nodes[u].kid; v >= 0; v = t.nodes[v].sib {
		if t.nodes[v].b == b {
			return v
		}
	}
	return -1
}

// add returns u's child on b, adding it when there is none; ok is false
// when the trie already holds refsMaxNodes nodes.
func (t *quoteTrie) add(u int32, b byte) (v int32, ok bool) {
	if v := t.child(u, b); v >= 0 {
		return v, true
	}
	if len(t.nodes) >= refsMaxNodes {
		return -1, false
	}
	v = int32(len(t.nodes))
	t.nodes = append(t.nodes, acNode{kid: -1, sib: t.nodes[u].kid, b: b})
	t.nodes[u].kid = v
	if t.nodes[u].wide {
		t.wide[uint64(u)<<8|uint64(b)] = v
		return v, true
	}
	n := 0
	for k := t.nodes[u].kid; k >= 0; k = t.nodes[k].sib {
		n++
	}
	if n > acWide {
		if t.wide == nil {
			t.wide = map[uint64]int32{}
		}
		t.nodes[u].wide = true
		for k := t.nodes[u].kid; k >= 0; k = t.nodes[k].sib {
			t.wide[uint64(u)<<8|uint64(t.nodes[k].b)] = k
		}
	}
	return v, true
}

// mark marks state and the nodes of its chain of failure links that are
// not marked yet, stopping at the first that is, whose chain is marked
// already. It returns how many of them end a cover, and charges pace a
// unit of work for each node marked; ok is false once the run has ended.
func (t *quoteTrie) mark(state int32) (found int, ok bool) {
	for v := state; v != 0 && !t.nodes[v].seen; v = t.nodes[v].fail {
		if !t.charge() {
			return found, false
		}
		t.nodes[v].seen = true
		if t.nodes[v].end {
			found++
		}
	}
	return found, true
}

// step returns the state after state reads b, with prev the byte before b:
// state's child on b, or its failure link's, and so on; at the root, its
// child on a dollar sign that follows a quote. It counts a unit of work for
// each failure link it follows; ok is false once the run has ended.
func (t *quoteTrie) step(state int32, b, prev byte) (next int32, ok bool) {
	for state != 0 {
		if v := t.child(state, b); v >= 0 {
			return v, true
		}
		state = t.nodes[state].fail
		if !t.charge() {
			return 0, false
		}
	}
	if b == '$' && isQuote(prev) {
		if v := t.child(0, '$'); v >= 0 {
			return v, true
		}
	}
	return 0, true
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
// checks ctx on entry, at the pace of refsPace while it reads, and on every
// exit. Once ctx is done it stops with its cause, as an evaluation does,
// whatever it has found, so that a run that ends while the rule reads never
// starts the step.
//
// It reads the value once and collects its references in their order.
// writtenRefs then answers for all of them in one pass over the
// expression, and the first that is neither written nor a string of the
// flow input is refused.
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
	// read charges the bytes that a walk of the JSON text has read.
	read := func() func(int) bool {
		at := 0
		return func(i int) bool {
			n := i - at
			at = i
			return pace.read(n, 0)
		}
	}
	// walk calls f with each string value of text, counting each string.
	walk := func(text []byte, f func(string)) {
		walkJSON(text, func(s string) bool {
			f(s)
			return pace.read(0, 1)
		}, read())
	}
	var refs []string
	walk(produced, func(s string) {
		if referenceMarker(s) != "" {
			refs = append(refs, s)
		}
	})
	if pace.err != nil || len(refs) == 0 {
		return "", false, pace.err
	}
	written, err := writtenRefs(text, refs, &pace)
	if err != nil {
		return "", false, err
	}
	var inputs map[string]bool
	for i, s := range refs {
		if !pace.read(0, 1) {
			return "", false, pace.err
		}
		if written[i] {
			continue
		}
		if inputs == nil {
			inputs = map[string]bool{}
			if mayHoldReference(input) {
				walk(input, func(v string) { inputs[v] = true })
			}
			if pace.err != nil {
				return "", false, pace.err
			}
		}
		if !pace.read(len(s), 0) {
			return "", false, pace.err
		}
		if !inputs[s] {
			ref, ok = s, true
			break
		}
	}
	if ok && (!pace.check() || !oneValueWith(produced, read())) {
		return "", false, pace.err
	}
	return ref, ok, nil
}

// oneValue reports whether text is exactly one complete JSON value, with
// nothing but white space after it, at any nesting depth. json.Valid
// answers most texts at once, but it refuses a value nested deeper than
// 10000, and so does encoding/json's token reader; scanJSON, which keeps
// its own stack, then tells such a value apart from text that is not JSON.
func oneValue(text []byte) bool {
	return oneValueWith(text, nil)
}

// oneValueWith is oneValue with walkJSON's read for the deep fallback.
func oneValueWith(text []byte, read func(int) bool) bool {
	return json.Valid(text) || walkJSON(text, nil, read)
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

// walkJSON is scanJSON with read, when it is not nil, called with the
// count of bytes read so far before each value and after each
// refsCheckBytes more bytes inside a string, a number, white space or a
// run of closing brackets; it stops, and reports false, once read returns
// false. Decoding one string with escapes, after
// it is read, is not interrupted.
func walkJSON(text []byte, f func(string) bool, read func(int) bool) bool {
	i := 0
	// stopped is set once read returns false: every loop ends, and the walk
	// reports false.
	stopped := false
	// poll asks read once i has passed mark, which its callers test
	// first, moves mark refsCheckBytes on, and reports whether the walk
	// goes on.
	mark := refsCheckBytes
	poll := func() bool {
		mark = i + refsCheckBytes
		if read != nil && !stopped && !read(i) {
			stopped = true
		}
		return !stopped
	}
	space := func() {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') && (i < mark || poll()) {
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
			if i >= len(text) || i >= mark && !poll() {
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
		for i < len(text) && '0' <= text[i] && text[i] <= '9' && (i < mark || poll()) {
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
		if stopped || i >= len(text) || read != nil && !read(i) {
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
			if space(); stopped {
				return false
			}
			if len(open) == 0 {
				return i == len(text)
			}
			if i >= len(text) {
				return false
			}
			if text[i] == open[len(open)-1] {
				if i >= mark && !poll() {
					return false
				}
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
