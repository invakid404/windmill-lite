package remote

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// Guard limits remote reads to exact paths, independently for resources
// and variables. Versions lists the exact Windmill versions the host
// has validated, without surrounding whitespace.
type Guard struct {
	Resources []string `json:"resources"`
	Variables []string `json:"variables"`
	Versions  []string `json:"versions"`
}

// ErrUnlistedVersion distinguishes a version the host has not validated
// from a probe that returned no usable answer.
var ErrUnlistedVersion = errors.New("remote windmill: /api/version is not in RemoteWindmill.Guard.Versions")

// ErrVersionMismatch means Windmill contradicted the operator's statement.
var ErrVersionMismatch = errors.New("remote windmill: /api/version disagrees with RemoteWindmill.ServerVersion")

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

// CheckVersion returns the operator's version only when the check relied
// on it. Both requests share one deadline and use the read client's token
// and redirect policy.
func (d *Dispatcher) CheckVersion(ctx context.Context) (stated string, err error) {
	if d.guard == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, min(d.timeout, 5*time.Second))
	defer cancel()
	defer func() { d.versionOK.Store(err == nil) }()
	version := d.probe(ctx, "/api/version")
	switch {
	case version == "CE" || version == "EE":
		if d.serverVersion == "" {
			return "", errors.New("remote windmill: /api/version gave no version number; set RemoteWindmill.ServerVersion (remote_windmill.server_version)")
		}
		if !strings.HasPrefix(d.serverVersion, version+" ") {
			return "", ErrVersionMismatch
		}
		// The edition alone does not establish that the token works.
		kind, paths := "resources", d.guard.Resources
		if len(paths) == 0 {
			kind, paths = "variables", d.guard.Variables
		}
		path := "/api/w/" + url.PathEscape(d.workspace) + "/" + kind + "/exists/" + escapePath(paths[0])
		if d.probe(ctx, path) != "true" {
			return "", errors.New("remote windmill: workspace token check failed: expected 200 true from the first listed path's exists route")
		}
		return d.serverVersion, nil
	case !HasVersionNumber(version):
		return "", errors.New("remote windmill: GET /api/version failed")
	case d.serverVersion != "" && version != d.serverVersion:
		return "", ErrVersionMismatch
	case !slices.Contains(d.guard.Versions, version):
		return "", ErrUnlistedVersion
	}
	return "", nil
}

// probe accepts a bounded 200 reply. Never quote a response or transport error.
func (d *Dispatcher) probe(ctx context.Context, path string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.base+path, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	resp, err := d.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(b) > 4096 {
		return ""
	}
	return strings.TrimSpace(string(b))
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
