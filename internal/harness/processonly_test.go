package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/engine"
)

// TestCheckProcessOnlyEnv checks the names rule of a process-only entry:
// it accepts BASE_INTERNAL_URL and a name that starts with WM_, which
// CheckEnv refuses, and refuses BASE_URL with a text of its own, and every
// name of the base environment and every malformed name and value with
// CheckEnv's own text. CheckEnv itself is unchanged: it still refuses WM_
// names and BASE_INTERNAL_URL. No text holds the value.
func TestCheckProcessOnlyEnv(t *testing.T) {
	const value = "synthetic-process-only-value-6c1d"
	for _, name := range []string{"WM_TOKEN", "WM_WORKSPACE", "WM_NOT_YET_RESERVED", "BASE_INTERNAL_URL", "WL_TEST_PLAIN"} {
		if err := CheckProcessOnlyEnv(name, value); err != nil {
			t.Errorf("CheckProcessOnlyEnv(%q): %v, want nil", name, err)
		}
	}
	for _, name := range []string{"WM_TOKEN", "BASE_INTERNAL_URL"} {
		if err := CheckEnv(name, value); err == nil {
			t.Errorf("CheckEnv(%q) accepted it; an ordinary entry still may not set it", name)
		}
	}
	err := CheckProcessOnlyEnv("BASE_URL", value)
	if err == nil || err.Error() != "the engine gives steps, and the processes of a fresh runtime, the platform facade's origin as BASE_URL" {
		t.Errorf("CheckProcessOnlyEnv(BASE_URL): %v", err)
	}
	for _, c := range []struct{ name, value string }{
		{"PATH", value}, {"HOME", value}, {"TZ", value}, {"FORCE_COLOR", value}, {"DO_NOT_TRACK", value},
		{"BUN_INSTALL_CACHE_DIR", value}, {"BUN_RUNTIME_TRANSPILER_CACHE_PATH", value}, {"NODE_PATH", value},
		{"", value}, {"A=B", value}, {"A\x00B", value}, {"WM_TOKEN", "x\x00" + value}, {"BASE_URL", "x\x00" + value},
	} {
		got, want := CheckProcessOnlyEnv(c.name, c.value), CheckEnv(c.name, c.value)
		if got == nil || want == nil || got.Error() != want.Error() {
			t.Errorf("%q: CheckProcessOnlyEnv %v, want CheckEnv's %v", c.name, got, want)
		}
		if got != nil && strings.Contains(got.Error(), value) {
			t.Errorf("%q: the refusal %q holds the value", c.name, got)
		}
	}
}

// TestWelcomeNamesProcessOnlyEnv checks the welcome of a spawned process,
// in a warm and in a fresh process: with ProcessConfig.ProcessOnlyEnv it
// names them, in their order, after the other fields, while the process's
// environment holds every entry of ExtraEnv with its value; the welcome
// holds no value. Without ProcessOnlyEnv the welcome is byte for byte the
// one with the names and without the field, so a process whose entries are
// all ordinary gets today's welcome.
func TestWelcomeNamesProcessOnlyEnv(t *testing.T) {
	const configured = "synthetic-process-only-value-9e4a"
	extra := []string{"BASE_INTERNAL_URL=http://127.0.0.1:9", "WL_TEST_PLAIN=plain", "WM_TOKEN=" + configured}
	names := []string{"BASE_INTERNAL_URL", "WM_TOKEN"}
	field := regexp.MustCompile(`,"process_only_env":\["BASE_INTERNAL_URL","WM_TOKEN"\]\}`)
	for _, state := range []engine.ModuleState{engine.ModuleStateWarm, engine.ModuleStateFresh} {
		t.Run(string(state), func(t *testing.T) {
			got := map[bool]string{}
			for _, on := range []bool{true, false} {
				mode := "welcome"
				if state == engine.ModuleStateFresh {
					mode = "welcome-fresh"
				}
				cfg, _ := fakeConfig(t, mode)
				file := filepath.Join(t.TempDir(), "welcome.json")
				cfg.Env = append(cfg.Env, "WL_FAKE_WELCOME="+file, "WL_FAKE_WELCOME_NAMES=BASE_INTERNAL_URL WL_TEST_PLAIN WM_TOKEN")
				cfg.ModuleState = state
				cfg.ExtraEnv = extra
				if on {
					cfg.ProcessOnlyEnv = names
				}
				p, err := Spawn(context.Background(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				var seen struct {
					Welcome string
					Env     map[string]*string
				}
				b := readWhenWritten(t, file)
				p.Kill()
				if err := json.Unmarshal(b, &seen); err != nil {
					t.Fatalf("%s: %v", b, err)
				}
				for _, kv := range extra {
					n, v, _ := strings.Cut(kv, "=")
					if seen.Env[n] == nil || *seen.Env[n] != v {
						t.Errorf("the process's %s is %v, want the entry's value", n, seen.Env[n])
					}
				}
				if strings.Contains(seen.Welcome, configured) {
					t.Errorf("the welcome holds a value: %s", seen.Welcome)
				}
				got[on] = seen.Welcome
			}
			if !field.MatchString(got[true]) {
				t.Errorf("the welcome with the names: %s; want process_only_env last in config, naming %q", got[true], names)
			}
			if strings.Contains(got[false], "process_only_env") || field.ReplaceAllString(got[true], "}") != got[false] {
				t.Errorf("the welcome without the names:\n%s\nwant the one with them, without the field:\n%s", got[false], got[true])
			}
			m, err := Decode([]byte(got[true]))
			if w, ok := m.(Welcome); err != nil || !ok || w.Config == nil || !slices.Equal(w.Config.ProcessOnlyEnv, names) || w.Config.ModuleState != string(state) {
				t.Errorf("the welcome decodes to %#v (%v)", m, err)
			}
		})
	}
}

// readWhenWritten returns the contents of file once a process has written
// it, within 30 s.
func readWhenWritten(t *testing.T, file string) []byte {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		b, err := os.ReadFile(file)
		if err == nil && len(b) > 0 {
			return b
		}
		if !errors.Is(err, os.ErrNotExist) && err != nil || time.Now().After(deadline) {
			t.Fatalf("%s: %v", file, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
