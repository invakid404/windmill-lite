package harness

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"github.com/invakid404/windmill-lite/internal/racebuild"
)

// TestScreenClearsNoSecret checks the screen against the masking that it
// spares: a text that it clears comes back from the full masking as it was,
// with nothing found. The secrets and the texts come from a fixed seed and a
// small alphabet, rich in what the readings of a value spell differently:
// the letters and digits of escapes, percent signs, quotes, backslashes,
// numbers and JSON's structure. Each text holds pieces of its secrets, whole
// or cut, each character as itself, as a JSON escape or as a %XX escape. The
// test also checks that it sees both sides often: texts that hold a secret,
// and texts cleared.
func TestScreenClearsNoSecret(t *testing.T) {
	n := 60000
	if testing.Short() || racebuild.Factor > 1 {
		n = 6000
	}
	r := rand.New(rand.NewPCG(1, 2))
	var held, none, cleared int
	for range n {
		values := make([]string, 1+r.IntN(2))
		for i := range values {
			values[i] = screenSecret(r)
		}
		sec := NewSecrets(values)
		if sec == nil {
			continue
		}
		text := screenValue(r, values, 0)
		clears := sec.screen.clears([]byte(text))
		sec.screen = nil
		out, found := sec.maskJSON([]byte(text), nil)
		switch {
		case found || string(out) != text:
			held++
			if clears {
				t.Fatalf("the screen for the secrets %q clears %s, which masks to %s", values, text, out)
			}
		case clears:
			none++
			cleared++
		default:
			none++
		}
	}
	if held < n/10 || cleared < n/10 {
		t.Errorf("of %d texts, %d held a secret and %d of the %d others were cleared; want a tenth of all at least of each", n, held, cleared, none)
	}
}

// screenSecret returns a secret of a few pieces, or a JSON document.
func screenSecret(r *rand.Rand) string {
	pieces := []string{"a", "b", "n", "u", "t", "u00", "0", "4", "41", "c", "G", "/", "%", "%41", "\\", `"`, ",", ":", "[", "]", "1", "1e1", "-", "\u00e9", " ", "\n", "<", "\u2028", "true", "null"}
	if r.IntN(8) == 0 {
		return []string{`{"aG":1}`, `{"k":"4G","k":"b"}`, `["aG",10]`, `[1,2]`, `{"a":{"/G":null}}`}[r.IntN(5)]
	}
	var b strings.Builder
	for range 1 + r.IntN(5) {
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

// screenValue returns a JSON value that holds pieces of the secrets, with
// spaces at some of its tokens.
func screenValue(r *rand.Rand, secrets []string, depth int) string {
	space := func() string { return []string{"", "", " ", "\n"}[r.IntN(4)] }
	kind := r.IntN(8)
	if depth > 2 {
		kind = r.IntN(5)
	}
	switch kind {
	case 0:
		return space() + []string{"1", "10", "1e1", "1E+1", "0.41", "41e-2", "-0", "true", "false", "null"}[r.IntN(10)] + space()
	case 1:
		// A secret that is JSON itself, in its place in the value.
		if s := secrets[r.IntN(len(secrets))]; strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
			if _, ok := decodeValue([]byte(s)); ok {
				return strings.ReplaceAll(s, ":", ":"+space())
			}
		}
		fallthrough
	case 2, 3, 4:
		return screenString(r, secrets)
	case 5, 6:
		var b strings.Builder
		b.WriteString("[" + space())
		for i := range r.IntN(4) {
			if i > 0 {
				b.WriteString("," + space())
			}
			b.WriteString(screenValue(r, secrets, depth+1))
		}
		return b.String() + "]"
	}
	var b strings.Builder
	b.WriteString("{" + space())
	for i := range r.IntN(4) {
		if i > 0 {
			b.WriteString("," + space())
		}
		b.WriteString(screenString(r, secrets) + space() + ":" + space() + screenValue(r, secrets, depth+1))
	}
	return b.String() + "}"
}

// screenString returns a JSON string of a secret, whole or cut, between
// other characters, each spelled in one of the ways JSON and %XX escapes
// allow.
func screenString(r *rand.Rand, secrets []string) string {
	s := secrets[r.IntN(len(secrets))]
	if r.IntN(2) == 0 {
		from := r.IntN(len(s))
		s = s[from : from+r.IntN(len(s)-from)+1]
	}
	around := []string{"", "", "x", "\n", "\t", "A", "\x00", "%", "4", "\u2028", "\\"}
	s = around[r.IntN(len(around))] + s + around[r.IntN(len(around))]
	if r.IntN(3) == 0 {
		var b strings.Builder
		for i := range len(s) {
			if r.IntN(3) == 0 {
				fmt.Fprintf(&b, "%%%02X", s[i])
			} else {
				b.WriteByte(s[i])
			}
		}
		s = b.String()
	}
	escapes := r.IntN(4)
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c < 0x10000 && escapes > 0 && r.IntN(5-escapes) == 0:
			fmt.Fprintf(&b, `\u%04x`, c)
		case c == '/' && r.IntN(2) == 0:
			b.WriteString(`\/`)
		default:
			b.WriteString(jsonStringify(string(c)))
		}
	}
	b.WriteByte('"')
	return b.String()
}

// TestScreenSpellings checks that the screen clears none of the spellings in
// which a reading shows the secret, one by one, and that it has a fragment
// to look for where the secret allows one.
func TestScreenSpellings(t *testing.T) {
	const b = "\x5c" // a backslash
	for _, c := range []struct{ what, secret, text string }{
		{"as written", "synth-8b", `["a synth-8b b"]`},
		{"in a key", "synth-8b", `{"synth-8b":1}`},
		{"a character as its escape", "synth-8b", `"` + b + `u0073ynth-8b"`},
		{"a slash as its escape", "syn/th", `"syn` + b + `/th"`},
		{"from the letter of an escape", "nsynth-8b", `"` + b + `nsynth-8b"`},
		{"from the letter of an escape that only the compact text has", "nsynth-8b", `"` + b + `u000asynth-8b"`},
		{"from an escape that only the compact text has", "u2028synth", `"` + b + "t\u2028synth\""},
		{"from the digits of one", "28synth", `"` + b + "t\u2028synth\""},
		{"from the b of an escape that only the compact text has", "bsynth", `"` + b + `u0008synth"`},
		{"from its f", "fsynth", `"` + b + `u000csynth"`},
		{"from its r", "rsynth", `"` + b + `u000dsynth"`},
		{"from its t", "tsynth", `"` + b + `u0009synth"`},
		{"from a digit that only the compact text writes as a small letter", "esynth", `"` + b + `u001Esynth"`},
		{"from a digit that only the text as written has as a capital", "Fs/ynth", `"` + b + `u002Fs/ynth"`},
		{"after an escaped backslash, which starts no escape", b + "u0041zz", `"` + b + b + `u0041z%7A"`},
		{"percent-encoded", "synth-8b", `"%73ynth-8b"`},
		{"percent-encoded, a small letter of it escaped", "k/synth", `"k%2` + b + `u0066synth"`},
		{"percent-encoded with a small letter", "k/synth", `"k%2fsynth"`},
		{"percent-encoded after the first character", "ssynth-8b", `"ss%79n%74h-8b"`},
		{"percent-encoded, the escape itself escaped", "synth-8b", `"` + b + `u002573ynth-8b"`},
		{"percent-encoded, its digits escaped", "synth-8b", `"%` + b + `u0037` + b + `u0033ynth-8b"`},
		{"around a quote", `synth"x`, `"synth` + b + `"x"`},
		{"around a tab", "synth\tx", `"synth` + b + `tx"`},
		{"quoted inside a string", `a"synth`, `"a` + b + b + b + `"synth"`},
		{"one line of two", "synth-1\nsynth-2", `"synth-2"`},
		{"a document in another spelling", `{"id":1,"key":"synth"}`, `{ "key" : "s` + b + `u0079nth", "id" : 1.0 }`},
		{"a document that repeats a key, as its last value reads", `{"key":"synthetic-first","key":"synth"}`, `{"key":"synth"}`},
		{"across strings", `synth","8b`, `["synth", "8b"]`},
	} {
		sec := NewSecrets([]string{c.secret})
		if sec.screen == nil {
			t.Errorf("%s: the secret %q has no screen", c.what, c.secret)
		}
		if sec.screen.clears([]byte(c.text)) {
			t.Errorf("%s: the screen for the secret %q clears %s", c.what, c.secret, c.text)
		}
		if !sec.HoldsJSON([]byte(c.text)) {
			t.Errorf("%s: masking finds no secret %q in %s", c.what, c.secret, c.text)
		}
	}
}

// TestScreenNeedsAFragment checks that a secret that can lie outside a
// value's strings, or that has a document without a fragment, has no screen,
// and that masking finds it: such a fragment would clear its text.
func TestScreenNeedsAFragment(t *testing.T) {
	for _, c := range []struct{ secret, text string }{
		{"true,false", "[true, false]"},
		{"2,-1", "[2, -1]"},
		{"1E5", "[1E5]"},
		{"1.5E+10,2", "[1.5E+10, 2]"},
		{`":10,`, `{"a": 10, "b": 1}`},
		{"[null]", "[ null ]"},
		{"41", `"a41"`},
		{`{"1":"synthetic-long","1":"2"}`, `{"1": "2"}`},
	} {
		sec := NewSecrets([]string{c.secret})
		if sec.screen != nil {
			t.Errorf("the secret %q has a screen, for %q", c.secret, sec.screen.fragments)
		}
		if !sec.HoldsJSON([]byte(c.text)) {
			t.Errorf("masking finds no secret %q in %s", c.secret, c.text)
		}
	}
}

// TestMaskJSONClearsWithoutDecoding checks that a large value with no secret
// in it, its strings full of escapes and %XX escapes as an email's are, is
// returned itself for the memory of two copies of it at most, one for each
// kind of escape that spells characters of the secret, as both do for a
// URL's: decoding the value would take many times that. The secrets are a
// token, a long one, a URL, a key of several lines and a JSON document.
func TestMaskJSONClearsWithoutDecoding(t *testing.T) {
	text := emailJSON()
	for _, secret := range screenSecrets {
		sec := NewSecrets([]string{secret})
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		got := sec.MaskJSON(text)
		runtime.ReadMemStats(&after)
		if !bytes.Equal(got, text) {
			t.Fatalf("the secret %q: the value changed", secret)
		}
		if used := after.TotalAlloc - before.TotalAlloc; used > 5*uint64(len(text))/2 {
			t.Errorf("the secret %q: masking a value of %d bytes allocated %d bytes; want about two copies at most", secret, len(text), used)
		}
	}
}

// screenSecrets are secrets of the usual kinds, all made up.
var screenSecrets = []string{
	"synthetic-Zq81kfP0aVb7",
	strings.Repeat("synthetic", 333),
	"https://synth:Pa55-word@db.example:5432/app?a=1&sslmode=require",
	"-----BEGIN SYNTHETIC KEY-----\nMIIsynthetic0Aq\nZZsynthetic1Bw==\n-----END SYNTHETIC KEY-----\n",
	`{"type":"synthetic_account","id":7,"key":"-----BEGIN-----\nMIIsynthetic0Aq\n"}`,
}

// emailJSON returns a step's result as an email's handler returns it, about
// 1 MiB of JSON: HTML with quotes, line ends and links whose queries hold
// %XX escapes, as Go's encoder writes it.
func emailJSON() []byte {
	line := `\u003cp class=\"x\"\u003eHello,\r\n\tsee https://example.com/r?u=https%3A%2F%2Fexample.com%2Fa\u0026b=1 \u2028 caf\u00e9\u003c/p\u003e\n`
	var b bytes.Buffer
	b.WriteString(`{"messages":[`)
	for i := range 64 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"html":"%s"}`, i, strings.Repeat(line, 120))
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

// BenchmarkMaskJSONNoSecret reports the time to mask a large value that
// holds no secret, for each kind of secret.
func BenchmarkMaskJSONNoSecret(b *testing.B) {
	text := emailJSON()
	for i, name := range []string{"token", "long", "url", "lines", "document"} {
		sec := NewSecrets([]string{screenSecrets[i]})
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for range b.N {
				sec.MaskJSON(text)
			}
		})
	}
}
