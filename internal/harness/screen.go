package harness

import (
	"bytes"
	"slices"
	"strings"
)

// screen tells, from the bytes of a JSON text alone, that no reading of the
// text (Secrets.MaskJSON) can hold a secret, so that masking need not decode
// it. It errs on one side: a text it clears holds none, and one it does not
// clear may hold none either.
//
// It looks for one fragment of each secret, a run of printable ASCII without
// a quote or a backslash that only a string or a key can hold. Wherever a
// reading shows the secret, one string or key shows that fragment, however
// the reading writes the value:
//
//   - The characters of the fragment stand for themselves there, but for a
//     few at its start that can be the end of an escape, such as the n of
//     \n. So the rest of it (core) is in the string as decoded.
//   - Where the string as decoded shows the secret through %XX escapes, the
//     whole fragment is there once they are decoded (decodePercent).
//
// The text as written holds what its strings decode to, but where an escape
// spells a character that a fragment, or a %XX escape, can hold (chars).
// Those escapes alone are decoded before the search.
type screen struct {
	fragments []fragment
	chars     [128]bool
	// spelled are the characters of the fragments, which a %XX escape must
	// spell one of for a fragment to show only once decoded.
	spelled [256]bool
}

// fragment is a piece of a secret that screen looks for: text, and core,
// what is left of it without the characters at its start that the end of an
// escape can show.
type fragment struct {
	text, core []byte
}

// newScreen returns the screen for the strings to mask, olds, and the secret
// documents, docs, or nil when one of them has no fragment to look for.
func newScreen(olds []string, docs []any) *screen {
	c := &screen{}
	seen := map[string]bool{}
	add := func(texts ...string) bool {
		var best fragment
		for _, t := range texts {
			if f := longestFragment(t); len(f.core) > len(best.core) {
				best = f
			}
		}
		if len(best.core) == 0 {
			return false
		}
		if !seen[string(best.text)] {
			seen[string(best.text)] = true
			c.fragments = append(c.fragments, best)
		}
		return true
	}
	for _, o := range olds {
		if !add(o) {
			return nil
		}
	}
	// A value equal to a document has the document's strings, however either
	// is written.
	for _, d := range docs {
		if !add(documentStrings(d, nil)...) {
			return nil
		}
	}
	for _, b := range []byte("%0123456789abcdefABCDEF") {
		c.chars[b] = true
	}
	for _, f := range c.fragments {
		for _, b := range f.text {
			c.chars[b], c.spelled[b] = true, true
		}
	}
	return c
}

// documentStrings adds the strings and keys of d, a value as decodeValue
// decodes it, to out.
func documentStrings(d any, out []string) []string {
	switch v := d.(type) {
	case string:
		out = append(out, v)
	case []any:
		for _, e := range v {
			out = documentStrings(e, out)
		}
	case map[string]any:
		for k, e := range v {
			out = documentStrings(e, append(out, k))
		}
	}
	return out
}

// outsideStrings are the characters that a JSON text can hold outside its
// strings and keys, without their quotes.
const outsideStrings = " \t\r\n,:[]{}+-.0123456789eEtrufalsn"

// longestFragment returns the fragment of s with the longest core, whose
// core is empty when s has no fragment.
func longestFragment(s string) fragment {
	var best fragment
	for _, run := range strings.FieldsFunc(s, func(r rune) bool { return r < ' ' || r > '~' || r == '"' || r == '\\' }) {
		if strings.Trim(run, outsideStrings) == "" {
			// It can lie outside the strings, as the 10 of a number 1e1 that
			// the stored text spells so.
			continue
		}
		if core := run[escapeEnd(run):]; len(core) > len(best.core) {
			best = fragment{text: []byte(run), core: []byte(core)}
		}
	}
	return best
}

// escapeEnd returns how many characters at the start of s, which holds no
// backslash, can be the end of a JSON escape that starts before it: its
// letter, or u and its four digits or the last of them. It counts every
// character there that such an end can hold, so it can count some too many.
func escapeEnd(s string) int {
	n := 0
	for n < 5 && n < len(s) && strings.IndexByte("bfnrtu0123456789abcdefABCDEF", s[n]) >= 0 {
		n++
	}
	return n
}

// clears reports that no reading of the JSON text can hold a secret.
func (c *screen) clears(text []byte) bool {
	if c == nil {
		return false
	}
	text = c.decodeChars(text)
	for _, f := range c.fragments {
		if bytes.Contains(text, f.core) {
			return false
		}
	}
	dec := c.decodePercent(text)
	return dec == nil || !slices.ContainsFunc(c.fragments, func(f fragment) bool { return bytes.Contains(dec, f.text) })
}

// decodePercent returns text with each %XX escape that spells a character of
// a fragment replaced by that character, or nil when it has none. Every
// other escape stays as written, and only parts the text.
func (c *screen) decodePercent(text []byte) []byte {
	var out []byte
	last := 0
	for i := 0; ; {
		j := bytes.IndexByte(text[i:], '%')
		if j < 0 || i+j+2 >= len(text) {
			break
		}
		i += j
		if !isHex(text[i+1]) || !isHex(text[i+2]) {
			i++
			continue
		}
		char := unhex(text[i+1])<<4 | unhex(text[i+2])
		i += 3
		if c.spelled[char] {
			if out == nil {
				out = make([]byte, 0, len(text))
			}
			out = append(append(out, text[last:i-3]...), char)
			last = i
		}
	}
	if out == nil {
		return nil
	}
	return append(out, text[last:]...)
}

// decodeChars returns the JSON text with each escape that spells one of
// chars replaced by that character, or text itself when it has none. Every
// other escape stays as written: the character it spells is in no fragment,
// so it only parts the text. In a JSON text a backslash is only ever in a
// string and starts an escape.
func (c *screen) decodeChars(text []byte) []byte {
	var out []byte
	last := 0
	for i := 0; ; {
		j := bytes.IndexByte(text[i:], '\\')
		if j < 0 || i+j+1 >= len(text) {
			break
		}
		i += j
		char, size := rune(text[i+1]), 2
		if char == 'u' && i+6 <= len(text) {
			char, size = hexRune(text[i+2:i+6]), 6
		}
		if (size == 6 || char == '/') && char < 128 && c.chars[char] {
			if out == nil {
				out = make([]byte, 0, len(text))
			}
			out = append(append(out, text[last:i]...), byte(char))
			last = i + size
		}
		i += size
	}
	if out == nil {
		return text
	}
	return append(out, text[last:]...)
}
