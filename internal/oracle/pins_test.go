package oracle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/invakid404/windmill-lite/internal/conformance"
)

// TestSessionRunsAnotherPin records the smoke fixture in the windmill_1917
// session, on a fake oracle that answers /version as Windmill 1.917.0 does:
// CE without a token and CE v1.917.0 with one. The session pulls and
// inspects that release's image, never the reference's, checks the CLI
// against that release, and writes recordings whose provenance names it.
// An oracle whose authenticated version is another release is refused,
// though its anonymous answer is right.
func TestSessionRunsAnotherPin(t *testing.T) {
	// spec: OR-1/b
	const config = "windmill_1917"
	pin := PinOf(config)
	if pin == ReferencePin {
		t.Fatalf("%s runs the reference pin", config)
	}
	rig := newRig(t)
	rig.docker.digests[pin.Image()] = []string{WindmillRepo + "@" + pin.Digest}
	rig.oracle.version, rig.oracle.anonymous = pin.Version, pin.Anonymous
	p := filepath.Join(rig.fixture, "fixture.yaml")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	const from = "oracle: {workers: 1}"
	if !strings.Contains(string(data), from) {
		t.Fatalf("fixture.yaml lacks %q", from)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(data), from, "oracle: {workers: 1, session: "+config+"}", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	session := func() *Session {
		s := rig.session(20 * GiB)
		s.Config = config
		s.CLI.Command = append(s.CLI.Command, fakeCLIVersion+pin.CLIVersion)
		return s
	}

	rep, err := session().Run(context.Background(), []*conformance.Fixture{rig.load(t)})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Runs {
		if r.Outcome != OutcomeNew {
			t.Errorf("%s: %s %s %v", r.Run, r.Outcome, r.Error, r.Differences)
		}
	}
	if rig.docker.calledWith("pull "+pin.Image()) != 1 || rig.docker.calledWith("image inspect --format {{json .}} "+pin.Image()) == 0 ||
		rig.docker.calledWith(WindmillImage) != 0 {
		t.Errorf("docker calls %q", rig.docker.calls)
	}
	if got := rep.Session.Images["windmill"].RepoDigests; len(got) != 1 || got[0] != WindmillRepo+"@"+pin.Digest {
		t.Errorf("the windmill image's digests %q", got)
	}
	f := rig.load(t)
	for _, r := range f.Runs {
		if r.Recorded == nil {
			t.Fatalf("run %s has no recording", r.Name)
		}
		var prov Provenance
		if err := json.Unmarshal(r.Recorded.Provenance, &prov); err != nil {
			t.Fatal(err)
		}
		if prov.Oracle.Version != pin.Version || prov.Oracle.Image != pin.Image() || prov.Oracle.CLI != pin.CLIPackage() {
			t.Errorf("run %s: provenance names %+v", r.Name, prov.Oracle)
		}
		if err := pin.CheckRecording(r.Recorded.Provenance); err != nil {
			t.Errorf("run %s: %v", r.Name, err)
		}
		if err := CheckRecordingIdentity(r.Recorded.Provenance); err == nil {
			t.Errorf("run %s: a recording of %s passes for the reference pin", r.Name, pin.Version)
		}
	}

	rig.oracle.version = "CE v1.916.0"
	_, err = session().Run(context.Background(), []*conformance.Fixture{f})
	var refused *Refusal
	if !errors.As(err, &refused) || err.Error() != ErrVersionMismatch("CE v1.916.0").Error() {
		t.Fatalf("an oracle of another release: %v", err)
	}
}

// TestCheckRecordingAcrossPins refuses a recording of one pin for the
// other, in either direction, and one whose fields mix the two.
func TestCheckRecordingAcrossPins(t *testing.T) {
	// spec: OR-15, OR-V5/b
	other := PinOf("windmill_1917")
	prov := func(version, image, cli string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"oracle": map[string]string{"version": version, "image": image, "cli": cli}})
		return b
	}
	of := func(p Pin) json.RawMessage { return prov(p.Version, p.Image(), p.CLIPackage()) }
	for _, c := range []struct {
		name string
		pin  Pin
		rec  json.RawMessage
		ok   bool
	}{
		{"the reference's own", ReferencePin, of(ReferencePin), true},
		{"1.917.0's own", other, of(other), true},
		{"1.917.0 for the reference", ReferencePin, of(other), false},
		{"the reference for 1.917.0", other, of(ReferencePin), false},
		{"1.917.0's version on the reference's image", other, prov(other.Version, ReferencePin.Image(), other.CLIPackage()), false},
		{"1.917.0's image with the reference's CLI", other, prov(other.Version, other.Image(), ReferencePin.CLIPackage()), false},
	} {
		if err := c.pin.CheckRecording(c.rec); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
