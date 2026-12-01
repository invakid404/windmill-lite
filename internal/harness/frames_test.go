package harness

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/invakid404/windmill-lite/internal/jsonval"
)

var update = flag.Bool("update", false, "rewrite the golden files in conformance/protocol from this run")

// framesFile is conformance/protocol/frames.json: the codec's golden
// frames, which the Bun harness's developer tests check its own codec
// against.
type framesFile struct {
	Level      string      `json:"level"`
	Title      string      `json:"title"`
	Design     string      `json:"design"`
	Provenance string      `json:"provenance"`
	ReliesOn   []string    `json:"relies_on"`
	Note       string      `json:"note"`
	Cases      []frameCase `json:"cases"`
}

type frameCase struct {
	Case  string   `json:"case"`
	Title string   `json:"title"`
	Sides []string `json:"sides,omitempty"`

	// Encode and split cases: the message, as JSON or as a payload text in
	// any key order, and the canonical payload Go writes for it.
	Message     json.RawMessage   `json:"message,omitempty"`
	MessageText string            `json:"message_text,omitempty"`
	Raw         map[string]string `json:"raw,omitempty"`
	Split       *splitSpec        `json:"split,omitempty"`
	Payload     string            `json:"payload,omitempty"`

	// Split cases: the part payloads. Sequence and reject cases: payloads
	// to read in order.
	Frames []string `json:"frames,omitempty"`
	// Sequence cases: what the frames decode to.
	Messages []json.RawMessage `json:"messages,omitempty"`

	// Reject cases: the raw bytes to read (or Frames), the limits, and the
	// protocol error code expected.
	BytesHex   string `json:"bytes_hex,omitempty"`
	MaxFrame   int    `json:"max_frame,omitempty"`
	MaxMessage int64  `json:"max_message,omitempty"`
	Error      string `json:"error,omitempty"`
}

type splitSpec struct {
	Stream     string `json:"stream"`
	ChunkBytes int    `json:"chunk_bytes"`
}

const framesPath = "conformance/protocol/frames.json"

func loadFrames(t *testing.T) (string, framesFile) {
	t.Helper()
	path := repoPath(t, framesPath)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f framesFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("%s: %v", framesPath, err)
	}
	return path, f
}

// TestFrameCases runs the shared codec cases. With -update it rewrites the
// payloads and part frames from Go's encoder. Without it, the file must be
// exactly what -update writes, so that -update changes only what the
// encoder changes.
func TestFrameCases(t *testing.T) {
	path, f := loadFrames(t)
	if f.Level != "protocol" || f.Provenance != "policy" || len(f.Cases) == 0 {
		t.Fatalf("%s: unexpected header %+v", framesPath, f)
	}
	seen := map[string]bool{}
	for i := range f.Cases {
		c := &f.Cases[i]
		if seen[c.Case] {
			t.Fatalf("duplicate case %q", c.Case)
		}
		seen[c.Case] = true
		if len(c.Sides) > 0 && !slices.Contains(c.Sides, "go") {
			continue
		}
		t.Run(c.Case, func(t *testing.T) {
			switch {
			case c.Error != "":
				runReject(t, c)
			case c.Messages != nil:
				runSequence(t, c)
			default:
				runEncode(t, c)
			}
		})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(f); err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, buf.Bytes()) {
		t.Errorf("%s is not as -update writes it: run go test ./internal/harness -run TestFrameCases -args -update", framesPath)
	}
}

func runEncode(t *testing.T, c *frameCase) {
	// A message given as JSON is compacted first, which keeps key order and
	// number spelling, so the file's indentation does not reach raw values;
	// message_text is decoded exactly as written.
	src := []byte(c.MessageText)
	if c.Message != nil {
		var b bytes.Buffer
		if err := json.Compact(&b, c.Message); err != nil {
			t.Fatal(err)
		}
		src = b.Bytes()
	}
	m, err := Decode(src)
	if err != nil {
		t.Fatalf("decode message: %v", err)
	}
	got, err := Encode(m)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if *update {
		c.Payload = string(got)
	} else if string(got) != c.Payload {
		t.Fatalf("payload\n got %s\nwant %s", got, c.Payload)
	}
	// The canonical payload decodes to the same message and re-encodes to
	// itself.
	m2, err := Decode([]byte(c.Payload))
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if again, _ := Encode(m2); string(again) != c.Payload {
		t.Fatalf("payload does not re-encode to itself: %s", again)
	}
	for field, want := range c.Raw {
		var raw []byte
		switch v := m.(type) {
		case Invoke:
			switch field {
			case "args":
				raw = v.Args.Producer()
			case "run_data":
				raw = v.RunData.Producer()
			}
		case Result:
			raw = v.Body.Producer()
		case RunRequest:
			switch field {
			case "args":
				raw = v.Args.Producer()
			case "intercept":
				raw = v.Intercept.Producer()
			case "write_capable":
				raw = v.WriteCapable.Producer()
			case "halt_before":
				raw = v.HaltBefore.Producer()
			case "halt_after":
				raw = v.HaltAfter.Producer()
			case "identity":
				raw = v.Identity.Producer()
			case "run_data":
				raw = v.RunData.Producer()
			}
		case RunDone:
			switch field {
			case "warnings":
				raw = v.Warnings.Producer()
			case "answer":
				raw = v.Answer.Producer()
			default:
				raw = v.Result.Producer()
			}
		case HostCall:
			raw = v.Payload.Producer()
			if field == "run_data" {
				raw = v.RunData.Producer()
			}
		case HostReply:
			raw = v.Payload.Producer()
		}
		if string(raw) != want {
			t.Fatalf("raw %s = %q, want %q byte for byte", field, raw, want)
		}
	}
	if c.Split == nil {
		if len(got) > MaxFrame {
			t.Fatalf("an encode case must fit one frame")
		}
		return
	}
	parts, err := splitPayload(c.Split.Stream, got, c.Split.ChunkBytes)
	if err != nil {
		t.Fatal(err)
	}
	strs := make([]string, len(parts))
	for i, p := range parts {
		strs[i] = string(p)
	}
	if *update {
		c.Frames = strs
	} else if !slices.Equal(strs, c.Frames) {
		t.Fatalf("part frames\n got %q\nwant %q", strs, c.Frames)
	}
	msgs, err := readAll(framesOf(c.Frames), MaxFrame, DefaultMaxMessage)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("reassembly: %v, %d messages", err, len(msgs))
	}
	if b, _ := Encode(msgs[0]); string(b) != c.Payload {
		t.Fatalf("reassembled %s", b)
	}
}

func runSequence(t *testing.T, c *frameCase) {
	msgs, err := readAll(framesOf(c.Frames), MaxFrame, DefaultMaxMessage)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != len(c.Messages) {
		t.Fatalf("got %d messages, want %d", len(msgs), len(c.Messages))
	}
	for i, m := range msgs {
		want, err := Decode(c.Messages[i])
		if err != nil {
			t.Fatal(err)
		}
		a, _ := Encode(m)
		b, _ := Encode(want)
		if !bytes.Equal(a, b) {
			t.Fatalf("message %d\n got %s\nwant %s", i, a, b)
		}
	}
}

func runReject(t *testing.T, c *frameCase) {
	in := framesOf(c.Frames)
	if c.BytesHex != "" {
		b, err := hex.DecodeString(c.BytesHex)
		if err != nil {
			t.Fatal(err)
		}
		in = b
	}
	maxFrame, maxMessage := MaxFrame, DefaultMaxMessage
	if c.MaxFrame != 0 {
		maxFrame = c.MaxFrame
	}
	if c.MaxMessage != 0 {
		maxMessage = c.MaxMessage
	}
	_, err := readAll(in, maxFrame, maxMessage)
	if !IsProtocolError(err, c.Error) {
		t.Fatalf("got %v, want protocol error %s", err, c.Error)
	}
}

// framesOf concatenates payloads into a byte stream of frames.
func framesOf(payloads []string) []byte {
	var b []byte
	for _, p := range payloads {
		b = appendFrame(b, []byte(p))
	}
	return b
}

// readAll runs the reader's pipeline over a byte stream: frames, decoding
// and part reassembly, as conn.readLoop does.
func readAll(stream []byte, maxFrame int, maxMessage int64) ([]Message, error) {
	r := bytes.NewReader(stream)
	asm := newAssembler(maxMessage)
	var out []Message
	for {
		payload, err := readFrame(r, maxFrame)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		m, err := decodeFrame(payload, maxMessage)
		if err != nil {
			return out, err
		}
		if p, ok := m.(Part); ok {
			full, done, err := asm.add(p)
			if err != nil {
				return out, err
			}
			if !done {
				continue
			}
			if m, err = decodeAssembled(full); err != nil {
				return out, err
			}
		}
		out = append(out, m)
	}
}

// TestFrameCaseCodesAreKnown keeps the shared cases to the codes both
// codecs define.
func TestFrameCaseCodesAreKnown(t *testing.T) {
	_, f := loadFrames(t)
	known := []string{CodeFrameEmpty, CodeFrameTooLarge, CodeTruncated, CodeInvalidUTF8, CodeInvalidJSON, CodeNotObject,
		CodeMissingType, CodeUnknownType, CodeMissingField, CodeBadField, CodePartSequence, CodePartInPart, CodeBadChunk,
		CodeMessageTooLarge, CodeUnexpected}
	n := 0
	for _, c := range f.Cases {
		if c.Error != "" {
			n++
			if !slices.Contains(known, c.Error) {
				t.Errorf("case %s: unknown code %q", c.Case, c.Error)
			}
		}
	}
	if n == 0 {
		t.Fatal("no reject cases")
	}
}

// TestEncodeRefusesAMisplacedOrigin checks that only an error result names
// an origin, and only the harness (ADR 0004): Encode refuses any other, so
// the engine never writes a frame the harness would reject.
func TestEncodeRefusesAMisplacedOrigin(t *testing.T) {
	body := jsonval.FromProducer([]byte(`{"message":"m"}`))
	for _, r := range []Result{
		{ID: "i1", Outcome: OutcomeOK, Body: body, Origin: OriginHarness},
		{ID: "i1", Outcome: OutcomeEscaped, Origin: OriginHarness},
		{ID: "i1", Outcome: OutcomeEmpty, Origin: OriginHarness},
		{ID: "i1", Outcome: OutcomeError, Body: body, Origin: "user"},
	} {
		var pe *ProtocolError
		if _, err := Encode(r); !errors.As(err, &pe) || pe.Code != CodeBadField {
			t.Errorf("Encode(%+v) = %v, want %s", r, err, CodeBadField)
		}
	}
	if _, err := Encode(Result{ID: "i1", Outcome: OutcomeError, Body: body, Origin: OriginHarness}); err != nil {
		t.Errorf("an error result from the harness: %v", err)
	}
}

// TestWelcomeEmptyForeignOriginsAreNone: a welcome whose
// foreign_windmill_origins is an empty list, or null, decodes to the welcome
// without it, as the shared cases' canonical payloads say, so no list of
// none reaches a process.
func TestWelcomeEmptyForeignOriginsAreNone(t *testing.T) {
	_, f := loadFrames(t)
	n := 0
	for _, c := range f.Cases {
		if c.Case != "welcome-config-foreign-windmill-empty" && c.Case != "welcome-config-foreign-windmill-null" {
			continue
		}
		n++
		src := []byte(c.MessageText)
		if c.Message != nil {
			src = c.Message
		}
		got, err := Decode(src)
		if err != nil {
			t.Fatalf("%s: %v", c.Case, err)
		}
		want, err := Decode([]byte(c.Payload))
		if err != nil {
			t.Fatalf("%s: the payload: %v", c.Case, err)
		}
		w, ok := got.(Welcome)
		if !ok || w.Config == nil || w.Config.ForeignWindmillOrigins != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: decoded %#v, want %#v", c.Case, got, want)
		}
	}
	if n != 2 {
		t.Fatalf("found %d of the 2 cases", n)
	}
}

// TestWelcomeEmptyProcessOnlyEnvIsNone: a welcome whose process_only_env is
// an empty list, or null, decodes to the welcome without it, which encodes
// without the field, so a process hides nothing; one that is not a list of
// strings is refused. The canonical form of each is the shared case's
// welcome without the list.
func TestWelcomeEmptyProcessOnlyEnvIsNone(t *testing.T) {
	_, f := loadFrames(t)
	var named string
	for _, c := range f.Cases {
		if c.Case == "welcome-config-process-only-env" {
			named = c.Payload
		}
	}
	list := regexp.MustCompile(`,"process_only_env":\[[^\]]*\]`)
	if !list.MatchString(named) {
		t.Fatalf("the case welcome-config-process-only-env has no list: %q", named)
	}
	without := list.ReplaceAllString(named, "")
	want, err := Decode([]byte(without))
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := want.(Welcome); !ok || w.Config == nil || w.Config.ProcessOnlyEnv != nil {
		t.Fatalf("the welcome without the list decoded to %#v", want)
	}
	for _, empty := range []string{"[]", "null"} {
		src := list.ReplaceAllString(named, `,"process_only_env":`+empty)
		got, err := Decode([]byte(src))
		if err != nil {
			t.Fatalf("%s: %v", empty, err)
		}
		if w, ok := got.(Welcome); !ok || w.Config == nil || w.Config.ProcessOnlyEnv != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: decoded %#v, want %#v", empty, got, want)
		}
		if b, err := Encode(got); err != nil || string(b) != without {
			t.Errorf("%s: encodes to %s (%v), want %s", empty, b, err, without)
		}
	}
	for _, bad := range []string{`"WM_TOKEN"`, `["WM_TOKEN",1]`, `{}`} {
		src := list.ReplaceAllString(named, `,"process_only_env":`+bad)
		if _, err := Decode([]byte(src)); err == nil {
			t.Errorf("%s: decoded, want a refusal", bad)
		}
	}
}

// TestHelloProcessOnlyFalseIsAbsent: a hello whose process_only capability
// is false or null decodes to the hello without it, which encodes without
// the field, as the shared case's canonical payload has no false; one that
// is not a boolean is refused.
func TestHelloProcessOnlyFalseIsAbsent(t *testing.T) {
	_, f := loadFrames(t)
	var named string
	for _, c := range f.Cases {
		if c.Case == "hello-process-only" {
			named = c.Payload
		}
	}
	const on = `,"process_only":true}`
	if !strings.Contains(named, on) {
		t.Fatalf("the case hello-process-only has no capability: %q", named)
	}
	without := strings.Replace(named, on, "}", 1)
	want, err := Decode([]byte(without))
	if err != nil {
		t.Fatal(err)
	}
	if h, ok := want.(Hello); !ok || h.Caps.ProcessOnly || !h.Caps.Fetch {
		t.Fatalf("the hello without the capability decoded to %#v", want)
	}
	for _, off := range []string{"false", "null"} {
		got, err := Decode([]byte(strings.Replace(named, on, `,"process_only":`+off+"}", 1)))
		if err != nil {
			t.Fatalf("%s: %v", off, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: decoded %#v, want %#v", off, got, want)
		}
		if b, err := Encode(got); err != nil || string(b) != without {
			t.Errorf("%s: encodes to %s (%v), want %s", off, b, err, without)
		}
	}
	for _, bad := range []string{`"true"`, `1`, `{}`} {
		if _, err := Decode([]byte(strings.Replace(named, on, `,"process_only":`+bad+"}", 1))); err == nil {
			t.Errorf("%s: decoded, want a refusal", bad)
		}
	}
}
