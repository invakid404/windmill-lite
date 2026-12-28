package remote

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// Guard limits remote reads to exact paths, independently for resources
// and variables. Versions lists the exact authenticated GET /api/version
// replies the host has validated, without surrounding whitespace.
type Guard struct {
	Resources []string `json:"resources"`
	Variables []string `json:"variables"`
	Versions  []string `json:"versions"`
}

// ErrUnlistedVersion distinguishes a version the host has not validated
// from a probe that returned no usable answer.
var ErrUnlistedVersion = errors.New("remote windmill: /api/version is not in RemoteWindmill.Guard.Versions")

// Numeric prerelease identifiers, like the three release numbers, forbid
// leading zeros. Build identifiers may keep them.
const (
	versionNumber = `(0|[1-9][0-9]*)`
	prereleaseID  = `(` + versionNumber + `|[0-9]*[A-Za-z-][0-9A-Za-z-]*)`
	buildID       = `[0-9A-Za-z-]+`
)

var numberedVersion = regexp.MustCompile(`^((CE|EE) )?v?` + versionNumber + `(\.` + versionNumber + `){2}` +
	`(-` + prereleaseID + `(\.` + prereleaseID + `)*)?` +
	`(\+` + buildID + `(\.` + buildID + `)*)?$`)

// HasVersionNumber accepts a semantic version with an optional CE or EE
// prefix and optional v. The guard still compares the whole reply.
func HasVersionNumber(s string) bool { return numberedVersion.MatchString(s) }

// CheckVersion uses the same bearer token and redirect policy as reads:
// an anonymous probe can return just the edition (OR-1). Never quote a
// response or transport error.
func (d *Dispatcher) CheckVersion(ctx context.Context) error {
	if d.guard == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, min(d.timeout, 5*time.Second))
	defer cancel()
	ok := false
	defer func() { d.versionOK.Store(ok) }()
	failed := errors.New("remote windmill: GET /api/version failed")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.base+"/api/version", nil)
	if err != nil {
		return failed
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	resp, err := d.client.Do(req)
	if err != nil {
		return failed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return failed
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(b) > 4096 {
		return failed
	}
	version := strings.TrimSpace(string(b))
	if !HasVersionNumber(version) {
		return failed
	}
	if !slices.Contains(d.guard.Versions, version) {
		return ErrUnlistedVersion
	}
	ok = true
	return nil
}

func (d *Dispatcher) checkVersion(path string) error {
	if d.guard != nil && !d.versionOK.Load() {
		return &platform.Error{Variant: "Generic", Status: 503, Unanswered: true,
			Message: d.mask("remote windmill: version not validated; refused " + path)}
	}
	return nil
}

func (d *Dispatcher) denied(path string) error {
	return &platform.Error{Variant: "PermissionDenied", Unanswered: true,
		Message: d.mask("remote windmill: read not allowed: " + path)}
}

// CheckRead checks a record before a run can use even a cached answer.
func (d *Dispatcher) CheckRead(kind, path string) error {
	if d.guard == nil {
		return nil
	}
	if kind == "resources" && slices.Contains(d.guard.Resources, path) ||
		kind == "variables" && slices.Contains(d.guard.Variables, path) {
		return d.checkVersion(path)
	}
	return d.denied(kind + "/" + path)
}
