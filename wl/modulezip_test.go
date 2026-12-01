package wl_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/zip"
)

// TestModuleZip checks the files of the module zip that go get and go
// install download for github.com/invakid404/windmill-lite. The module
// proxy builds that zip from a commit with golang.org/x/mod/zip, and it
// refuses the whole version when one file has a path that Go refuses, such
// as a path with an element named nul (a reserved name on Windows), or when
// the files exceed the zip's size limits. The test applies the same checks
// (zip.CheckFiles) to the files of the work tree that Git lists.
//
// It needs Git, and a Git work tree whose top is the module's directory.
// Without them, as in a Jujutsu workspace that has no Git work tree, it
// skips, unless the variable CI is set, as on GitHub Actions: then it
// fails.
func TestModuleZip(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	files := moduleFiles(t, root)
	cf, err := zip.CheckFiles(files)
	t.Logf("%d files in the module zip, %d left out of it", len(cf.Valid), len(cf.Omitted))
	for _, f := range cf.Omitted {
		t.Logf("left out: %v", f)
	}
	if err == nil {
		return
	}
	var msg strings.Builder
	if cf.SizeError != nil {
		msg.WriteString(cf.SizeError.Error() + "\n")
	}
	for _, f := range cf.Invalid {
		msg.WriteString(f.Error() + "\n")
	}
	t.Fatalf("Go refuses the module zip, so go get and go install fail at a version with these files:\n%s"+
		"Rename a file that Go refuses, or, for a recording that keeps its name, give its directory a go.mod of its own, "+
		"so that the module zip leaves the directory out (conformance/README.md#file-names-that-go-refuses)", msg.String())
}

// moduleFiles lists the files that Git tracks below root, and the
// untracked files that it does not ignore: the files that the next commit
// holds. A tracked file that the work tree no longer has is left out.
func moduleFiles(t *testing.T, root string) []zip.File {
	t.Helper()
	noGit := func(format string, args ...any) {
		t.Helper()
		if os.Getenv("CI") != "" {
			t.Fatalf(format, args...)
		}
		t.Skipf(format+"; the test skips outside CI", args...)
	}
	if _, err := exec.LookPath("git"); err != nil {
		noGit("Git lists the module's files, and it is not on PATH: %v", err)
	}
	top, err := git(root, "rev-parse", "--show-toplevel")
	if err != nil {
		noGit("Git lists the module's files, and %s is in no Git work tree: %v", root, err)
	}
	if !sameDir(t, strings.TrimSpace(top), root) {
		noGit("Git lists the module's files, and the top of the Git work tree, %s, is not the module's directory, %s", strings.TrimSpace(top), root)
	}
	out, err := git(root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		t.Fatalf("listing the module's files: %v", err)
	}
	names := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	slices.Sort(names)
	var files []zip.File
	for _, name := range slices.Compact(names) {
		if name == "" {
			continue
		}
		f := workFile{root: root, path: name}
		if _, err := f.Lstat(); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		files = append(files, f)
	}
	return files
}

// git runs Git in dir and returns its standard output.
func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = errors.Join(err, errors.New(strings.TrimSpace(string(ee.Stderr))))
		}
		return "", err
	}
	return string(out), nil
}

// sameDir reports whether a and b name one directory, after symbolic
// links.
func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatal(err)
	}
	return ra == rb
}

// workFile is a file of the work tree, by its slash-separated path below
// the module root.
type workFile struct {
	root, path string
}

func (f workFile) Path() string { return f.path }

func (f workFile) Lstat() (os.FileInfo, error) {
	return os.Lstat(filepath.Join(f.root, filepath.FromSlash(f.path)))
}

func (f workFile) Open() (io.ReadCloser, error) {
	return os.Open(filepath.Join(f.root, filepath.FromSlash(f.path)))
}
