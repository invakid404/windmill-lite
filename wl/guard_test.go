package wl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/invakid404/windmill-lite/internal/harness"
	"github.com/invakid404/windmill-lite/internal/jsonval"
	"github.com/invakid404/windmill-lite/internal/platform"
	"github.com/invakid404/windmill-lite/internal/platform/remote"
)

func TestRemoteGuard(t *testing.T) {
	var calls atomic.Int32
	var changed atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/api/version" {
			if r.Header.Get("Authorization") != "Bearer "+readsToken {
				fmt.Fprint(w, "CE")
			} else if changed.Load() {
				fmt.Fprint(w, "CE v2.0.0")
			} else {
				fmt.Fprintln(w, "CE v1.2.3")
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+readsToken {
			t.Error("missing bearer token")
		}
		switch strings.TrimPrefix(r.URL.Path, "/api/w/ws/") {
		case "resources/get/f/demo/r":
			fmt.Fprint(w, `{"path":"f/demo/r","resource_type":"object","value":{"n":"$var:f/demo/v"}}`)
		case "resources/get/f/demo/link":
			fmt.Fprint(w, `{"path":"f/demo/link","resource_type":"object","value":["$res:f/demo/private"]}`)
		case "resources/get/f/demo/outer":
			fmt.Fprint(w, `{"path":"f/demo/outer","resource_type":"object","value":["$res:f/demo/r","$var:f/demo/private"]}`)
		case "variables/get/f/demo/v":
			fmt.Fprint(w, `{"path":"f/demo/v","workspace_id":"ws","value":"7","is_secret":false}`)
		case "resources/exists/f/demo/r", "variables/exists/f/demo/v":
			fmt.Fprint(w, "true")
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	dir := writeTestBundle(t, "test", nil, nil)
	g := &RemoteGuard{Resources: []string{"f/demo/r", "f/demo/link", "f/demo/outer"}, Variables: []string{"f/demo/v"}, Versions: []string{"CE v1.2.2", "CE v1.2.3"}}
	r := &RemoteWindmill{URL: s.URL, Token: readsToken, Reads: true, DispatchTargets: []string{"f/demo/task"}, Guard: g}
	opts := Options{EngineVersion: "test", RemoteWindmill: r, Identity: Identity{Workspace: "ws"},
		Variables: map[string]Variable{"f/demo/local": {Value: "local"}}}
	rt, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	count := func(want int32) {
		t.Helper()
		if n := calls.Swap(0); n != want {
			t.Fatalf("stub got %d requests, want %d", n, want)
		}
	}
	count(1)
	g.Variables[0] = "f/demo/private" // Open must snapshot the lists.
	defer rt.fac.Register("inv", "run", map[string]string{"WM_WORKSPACE": "ws", "WM_TOKEN": "step"}).End()
	for _, c := range []struct {
		route, text string
		status      int
		n           int32
	}{
		{"resources/get_value/f/demo/r", "$var:f/demo/v", 200, 1},
		{"resources/get_value/f/demo/v", "f/demo/v", 403, 0},
		{"resources/get_value_interpolated/f/demo/r", `"n":"7"`, 200, 2},
		{"resources/get_value_interpolated/f/demo/private", "f/demo/private", 403, 0},
		{"resources/get_value_interpolated/f/demo/link", "f/demo/private", 403, 1},
		{"resources/get_value_interpolated/f/demo/outer", "f/demo/private", 403, 3},
		{"variables/get_value/f/demo/v", `"7"`, 200, 1},
		{"variables/get_value/f/demo/local", `"local"`, 200, 0},
		{"variables/get_value/f/demo/r", "f/demo/r", 403, 0},
		{"resources/exists/f%2Fdemo%2Fr", "true", 200, 1},
		{"resources/exists/f/demo/private", "f/demo/private", 403, 0},
		{"variables/exists/f/demo/v", "true", 200, 1},
		{"variables/exists/f/demo/private", "f/demo/private", 403, 0},
		{"resources/list?page=1", "resources/list", 403, 0},
	} {
		rep := rt.fac.Platform()(harness.PlatformRequest{ID: "p", Inv: "inv", Method: "GET", URL: rt.fac.WarmOrigin() + "/api/w/ws/" + c.route})(t.Context())
		if rep.Status != c.status || !strings.Contains(string(rep.Body), c.text) {
			t.Fatalf("%s: %d %s", c.route, rep.Status, rep.Body)
		}
		count(c.n)
	}
	run := rt.services.WithProviders(platform.Providers{})
	args := func(ref string) (string, error) {
		v, err := run.ResolveArgs(t.Context(), jsonval.FromProducer([]byte(`{"x":"`+ref+`"}`)), nil, nil)
		return string(v.Producer()), err
	}
	if v, err := args("$res:f/demo/r"); err != nil || v != `{"x":{"n":"7"}}` {
		t.Fatal(v, err)
	}
	count(2)
	for _, marker := range []string{"$res:", "$var:", "$jsonvar:"} {
		if _, err := args(marker + "f/demo/private"); err == nil || !strings.Contains(err.Error(), "f/demo/private") {
			t.Fatalf("%s: %v", marker, err)
		}
	}
	for _, marker := range []string{"$var:", "$jsonvar:"} {
		if v, err := args(marker + "f/demo/v"); err != nil || !strings.Contains(v, "7") {
			t.Fatal(v, err)
		}
	}
	count(0)
	if _, err := run.ForwardRead(t.Context(), "/api/w/ws/resources/get/f/demo/r", ""); err == nil {
		t.Fatal("forwarded a record outside the exists routes")
	}
	if _, err := run.VariableValue(t.Context(), "f/demo/"+readsToken); err == nil || strings.Contains(err.Error(), readsToken) {
		t.Fatal("unmasked path")
	}
	count(0)
	changed.Store(true)
	if _, err := rt.remote.CheckVersion(t.Context()); !errors.Is(err, remote.ErrUnlistedVersion) || strings.Contains(err.Error(), "2.0.0") {
		t.Fatal(err)
	}
	count(1)
	for _, ref := range []string{"$res:f/demo/r", "$var:f/demo/v"} {
		if _, err := args(ref); err == nil || !strings.Contains(err.Error(), "version") {
			t.Fatalf("cached %s: %v", ref, err)
		}
	}
	count(0)
	r.Guard = nil
	off, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer off.Close()
	if v, err := off.services.VariableValue(t.Context(), "f/demo/v"); v != "7" || err != nil {
		t.Fatal(v, err)
	}
	count(1)
}

func TestRemoteGuardRecheck(t *testing.T) {
	t.Run("observed", func(t *testing.T) { testRemoteGuardRecheck(t, "") })
	t.Run("stated", func(t *testing.T) { testRemoteGuardRecheck(t, "CE v1.2.3") })
}

func testRemoteGuardRecheck(t *testing.T, stated string) {
	synctest.Test(t, func(t *testing.T) {
		const id = "017f2201-1b72-4567-8000-000000000001"
		const poll = "/api/w/ws/jobs_u/completed/get_result_maybe/" + id
		const result = `{"completed":true,"result":42}`
		var probes atomic.Int32
		calls := 0
		client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			status, body := 200, ""
			if r.URL.Path == "/api/version" {
				if r.Header.Get("Authorization") != "Bearer "+readsToken {
					t.Error("missing token on version probe")
				}
				switch probes.Add(1) {
				case 1, 4:
					body = "CE v1.2.3"
				case 2:
					<-r.Context().Done()
					return nil, r.Context().Err()
				case 3:
					status = 503
				case 5:
					body = "CE"
				case 6:
					body = "CE v1.2.3"
					if stated != "" {
						body = "CE"
					}
				default:
					body = "CE v2.0.0"
				}
			} else if r.URL.Path == "/api/w/ws/variables/exists/f/demo/v" && stated != "" {
				if r.Header.Get("Authorization") != "Bearer "+readsToken {
					t.Error("missing token on workspace check")
				}
				body = "true"
				if probes.Load() == 5 {
					status = 401
				}
			} else {
				calls++
				switch r.URL.Path {
				case "/api/w/ws/jobs/run/p/f/demo/task":
					body = id
				case poll:
					body = result
				case "/api/w/ws/variables/get/f/demo/v":
					body = `{"workspace_id":"ws","path":"f/demo/v","value":"7","is_secret":false}`
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		versions, wantFailure := []string{"CE v1.2.3"}, remote.ErrUnlistedVersion
		if stated != "" {
			versions = append(versions, "CE v2.0.0")
			wantFailure = remote.ErrVersionMismatch
		}
		d := remote.New(remote.Config{URL: "https://example.invalid", Token: readsToken, Client: client,
			ServerVersion: stated, Workspace: "ws", Reads: true, Targets: []string{"f/demo/task"},
			Guard: &RemoteGuard{Versions: versions, Variables: []string{"f/demo/v"}}})
		rt := &Runtime{stop: ctx, remote: d}
		if _, err := rt.startVersionChecks(time.Minute, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		dx := platform.Dispatch{Kind: platform.DispatchScript, Target: "f/demo/task", Workspace: "ws"}
		if fw, err := d.Dispatch(ctx, dx); err != nil || fw == nil || string(fw.Body) != id {
			t.Fatal(fw, err)
		}
		dx.Mutated = func() { t.Error("denied start marked as sent") }
		advance := func(elapsed time.Duration, want int32) {
			t.Helper()
			time.Sleep(elapsed) // synctest advances the clock without a real wait.
			synctest.Wait()
			if got := probes.Load(); got != want {
				t.Fatalf("got %d version checks, want %d", got, want)
			}
		}
		blocked := func() {
			t.Helper()
			before := calls
			_, _, readErr := d.Variable(ctx, "ws", "f/demo/v")
			_, existsErr := d.ForwardRead(ctx, "/api/w/ws/variables/exists/f/demo/v", "")
			_, startErr := d.Dispatch(ctx, dx)
			for _, err := range []error{readErr, existsErr, startErr} {
				var e *platform.Error
				if !errors.As(err, &e) || e.HTTPStatus() != 503 || !strings.Contains(e.Message, "f/demo/") {
					t.Fatalf("want version refusal naming the path, got %v", err)
				}
			}
			if calls != before {
				t.Fatal("refused request reached the stub")
			}
			fw, err := d.Forward(ctx, id, "ws", dx.Host.EffectiveWorkspace(), poll, "")
			if err != nil || fw == nil || fw.Status != 200 || string(fw.Body) != result {
				t.Fatalf("poll: %+v %v", fw, err)
			}
		}
		advance(65*time.Second, 2) // Timeout.
		blocked()
		advance(5*time.Second, 3) // Unavailable; keep retrying.
		if len(rt.RemoteVersionFailure()) != 0 {
			t.Fatal("transient failure requested a drain")
		}
		advance(5*time.Second, 4)
		if v, ok, err := d.Variable(ctx, "ws", "f/demo/v"); err != nil || !ok || v.Value != "7" {
			t.Fatalf("read after recovery: %+v %t %v", v, ok, err)
		}
		advance(55*time.Second, 4) // Back to the normal interval.
		advance(5*time.Second, 5)  // No statement or a refused token.
		blocked()
		if len(rt.RemoteVersionFailure()) != 0 {
			t.Fatal("edition alone requested a drain")
		}
		advance(5*time.Second, 6)
		if _, ok, err := d.Variable(ctx, "ws", "f/demo/v"); err != nil || !ok {
			t.Fatalf("read after recovery: %v", err)
		}
		dx.Mutated = nil
		if fw, err := d.Dispatch(ctx, dx); err != nil || fw == nil || string(fw.Body) != id {
			t.Fatalf("start after recovery: %+v %v", fw, err)
		}
		advance(time.Minute, 7)
		blocked()
		select {
		case err := <-rt.RemoteVersionFailure():
			if !errors.Is(err, wantFailure) {
				t.Fatal(err)
			}
		default:
			t.Fatal("version change did not request a drain")
		}
		advance(time.Minute, 7)
	})
}

func TestRemoteGuardOpen(t *testing.T) {
	var probes atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		http.Error(w, "private response", 503)
	}))
	defer s.Close()
	g := &RemoteGuard{Versions: []string{"CE v1.2.3"}}
	r := &RemoteWindmill{URL: s.URL, Token: readsToken, Reads: true, Guard: g}
	opts := Options{EngineVersion: "test", RemoteWindmill: r}
	dir := writeTestBundle(t, "test", nil, nil)
	refuse := func(dir, field string) {
		t.Helper()
		rt, err := Open(dir, opts)
		if err == nil {
			rt.Close()
			t.Fatalf("accepted %s", field)
		}
		if !strings.Contains(err.Error(), field) || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), readsToken) || strings.Contains(err.Error(), "CE") || strings.Contains(err.Error(), "EE") {
			t.Fatalf("%s: %v", field, err)
		}
	}
	r.DispatchTargets = []string{"f/demo/*"}
	refuse(dir, "DispatchTargets")
	r.DispatchTargets = nil
	r.Guard = &RemoteGuard{}
	refuse(dir, "Versions")
	r.Guard.Versions = []string{"CE"}
	refuse(dir, "Versions")
	r.Guard.Versions = []string{"CE v1.2.3", "EE"}
	refuse(dir, "Versions")
	r.Guard = g
	g.Resources = []string{"f/demo/*"}
	refuse(dir, "Resources")
	g.Resources = nil
	for field, flow := range map[string]string{
		"on_behalf_of":     `{"on_behalf_of":"private","modules":[]}`,
		"job_token_scopes": `{"modules":[],"failure_module":{"id":"a","value":{"type":"identity"},"job_token_scopes":[]}}`,
		"$var:f/demo/v":    `{"modules":[],"flow_env":{"a":["$var:f/demo/v"]}}`,
		"$res:f/demo/r":    `{"modules":[{"id":"a","value":{"type":"flow","path":"f/t/echo","input_transforms":{"x":{"type":"static","value":[{"n":"$res:f/demo/r"}]}}}}]}`,
	} {
		b := writeBundleOf(t, map[string]string{"f/demo/main": flow, "f/t/echo": testFlows["f/t/echo"]}, nil, "test", nil, nil)
		refuse(b, field)
		r.Guard = nil
		rt, err := Open(b, opts)
		if err != nil {
			t.Fatal(err)
		}
		rt.Close()
		r.Guard = g
	}
	if probes.Load() != 0 {
		t.Fatal("remote request before static refusal or with guard off")
	}
	g.Resources = []string{"f/demo/r"}
	opts.Variables = map[string]Variable{"f/demo/v": {Value: "private"}}
	b := writeBundleOf(t, map[string]string{"f/demo/main": `{"modules":[],"flow_env":{"a":["$var:f/demo/v","$res:f/demo/r"]}}`}, nil, "test", nil, nil)
	refuse(b, "/api/version")
	if probes.Load() != 1 {
		t.Fatal("expected only the failed version probe")
	}
	edition := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "CE")
	}))
	defer edition.Close()
	r.URL = edition.URL
	refuse(dir, "/api/version gave no version number; set RemoteWindmill.ServerVersion")
}

func TestRemoteGuardServerVersionOptions(t *testing.T) {
	dir := writeTestBundle(t, "test", nil, nil)
	const version = "CE v1.2.3"
	for _, tc := range []struct {
		name, reason string
		edit         func(*RemoteWindmill, *Identity)
	}{
		{"no guard", "requires RemoteWindmill.Guard", func(r *RemoteWindmill, _ *Identity) { r.Guard = nil }},
		{"no edition", "edition", func(r *RemoteWindmill, _ *Identity) { r.ServerVersion = "v1.2.3" }},
		{"no number", "full version", func(r *RemoteWindmill, _ *Identity) { r.ServerVersion = "CE" }},
		{"partial", "full version", func(r *RemoteWindmill, _ *Identity) { r.ServerVersion = "CE v1.2" }},
		{"missing v", "full version", func(r *RemoteWindmill, _ *Identity) { r.ServerVersion = "CE 1.2.3" }},
		{"unlisted", "Guard.Versions", func(r *RemoteWindmill, _ *Identity) { r.ServerVersion = "CE v1.2.4" }},
		{"reads off", "RemoteWindmill.Reads", func(r *RemoteWindmill, _ *Identity) { r.Reads = false }},
		{"no paths", "resource or variable", func(r *RemoteWindmill, _ *Identity) { r.Guard.Resources = nil }},
		{"no workspace", "Identity.Workspace", func(_ *RemoteWindmill, id *Identity) { id.Workspace = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &RemoteWindmill{URL: "https://example.invalid", Token: readsToken, Reads: true, ServerVersion: version,
				Guard: &RemoteGuard{Resources: []string{"f/demo/r"}, Versions: []string{version, "v1.2.3", "CE 1.2.3"}},
				HTTPClient: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
					t.Error("request before validation")
					return nil, errors.New("unexpected request")
				})}}
			opts := Options{EngineVersion: "test", RemoteWindmill: r, Identity: Identity{Workspace: "ws"}}
			tc.edit(r, &opts.Identity)
			rt, err := Open(dir, opts)
			if err == nil {
				rt.Close()
				t.Fatal("accepted invalid statement")
			}
			if !strings.Contains(err.Error(), "RemoteWindmill.ServerVersion") || !strings.Contains(err.Error(), tc.reason) {
				t.Fatal(err)
			}
		})
	}
}

func TestRemoteGuardServerVersion(t *testing.T) {
	dir := writeTestBundle(t, "test", nil, nil)
	const version = "CE v1.2.3"
	const notice = "The operator states Windmill's version as CE v1.2.3; windmill-lite did not observe it.\n"
	for _, tc := range []struct {
		name, reply       string
		proof             int
		wantErr, wantDiag string
	}{
		{"limited", " CE\n", 200, "", notice},
		{"refused", "CE", 401, "workspace token check failed", ""},
		{"edition", "EE", 0, remote.ErrVersionMismatch.Error(), ""},
		{"different listed number", "CE v1.2.4", 0, remote.ErrVersionMismatch.Error(), ""},
		{"same number", version, 0, "", ""},
		{"unusable", "CE private", 0, "GET /api/version failed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+readsToken {
					t.Error("expected authenticated GET")
				}
				switch r.URL.Path {
				case "/api/version":
					io.WriteString(w, tc.reply)
				case "/api/w/ws/resources/exists/f/demo/r":
					if tc.proof == 0 {
						t.Error("unexpected token check")
						return
					}
					w.WriteHeader(tc.proof)
					io.WriteString(w, "true")
				case "/api/w/ws/variables/get/f/demo/v":
					io.WriteString(w, `{"path":"f/demo/v","workspace_id":"ws","value":"7","is_secret":false}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer s.Close()
			var diag strings.Builder
			r := &RemoteWindmill{URL: s.URL, Token: readsToken, Reads: true, ServerVersion: version,
				Guard: &RemoteGuard{Resources: []string{"f/demo/r", "f/demo/other"}, Variables: []string{"f/demo/v"}, Versions: []string{version, "CE v1.2.4"}}}
			rt, err := Open(dir, Options{EngineVersion: "test", RemoteWindmill: r, Identity: Identity{Workspace: "ws"}, Diagnostics: &diag})
			if err == nil {
				defer rt.Close()
			}
			wantCalls := int32(1)
			if tc.proof != 0 {
				wantCalls++
			}
			if calls.Load() != wantCalls || diag.String() != tc.wantDiag {
				t.Fatalf("calls %d, diagnostics %q, error %v", calls.Load(), diag.String(), err)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), tc.reply) || strings.Contains(err.Error(), readsToken) {
					t.Fatalf("open: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if v, err := rt.services.VariableValue(t.Context(), "f/demo/v"); err != nil || v != "7" {
				t.Fatal(v, err)
			}
			if _, err := rt.services.VariableValue(t.Context(), "f/demo/other"); err == nil || calls.Load() != wantCalls+1 {
				t.Fatal("allowed an unlisted variable")
			}
		})
	}
}
