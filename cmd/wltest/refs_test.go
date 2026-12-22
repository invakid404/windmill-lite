package main

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckRefuseComputedReferencesFlag: wltest check's
// -refuse-computed-references turns the reference rule on for a fixture
// that does not set refuse_computed_references itself. The fixture is
// je/je-53-values's run sc_wm, without that field: omitted, the flag
// leaves the rule off, so the run's refusal is a mismatch; given, the run
// passes.
func TestCheckRefuseComputedReferencesFlag(t *testing.T) {
	bun := bunOrSkip(t)
	src := filepath.Join(repo(t), "conformance", "flows", "je", "je-53-values")
	dir := filepath.Join(t.TempDir(), "je-53-values")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		switch {
		case d.IsDir() && rel == "recorded":
			return filepath.SkipDir
		case d.IsDir():
			return os.MkdirAll(filepath.Join(dir, rel), 0o755)
		case filepath.Dir(rel) == "runs" && rel != filepath.Join("runs", "sc_wm.yaml"):
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if rel == "fixture.yaml" {
			const field = "refuse_computed_references: true\n"
			if !bytes.Contains(data, []byte(field)) {
				t.Fatalf("%s does not set %s", p, field)
			}
			data = bytes.Replace(data, []byte(field), nil, 1)
		}
		return os.WriteFile(filepath.Join(dir, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		flag []string
		code int
		want string
	}{
		{nil, 1, "fail " + dir + " sc_wm\n"},
		{[]string{"-refuse-computed-references"}, 0, "pass " + dir + " sc_wm\n"},
	} {
		var stdout, stderr bytes.Buffer
		args := append(append([]string{"check", "--bun", bun, "--repo", repo(t)}, c.flag...), dir)
		code := run(context.Background(), args, &stdout, &stderr)
		if code != c.code || !strings.Contains(stdout.String(), c.want) {
			t.Errorf("flag %v: exit %d, want %d with %q\n%s%s", c.flag, code, c.code, c.want, stdout.String(), stderr.String())
		}
	}
}
