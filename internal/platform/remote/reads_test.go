package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// A resource read is a GET of resources/get/{path} in the workspace, with
// the token as the bearer token and no body: the record's resource_type
// and value, as stored, come back, and a 404 is no resource there. A
// variable read is a GET of variables/get/{path}: its value and whether
// it is secret. Windmill's error answers, from 400 on, come back with
// their status and text, marked Upstream. These are a 502, marked
// Unanswered, which no step gets:
//
//   - another answer that is not a 2xx;
//   - a 2xx that is not the API's record of the path: not an object, a
//     path missing, null or another, another workspace, a resource_type
//     that is not a string, or a variable whose is_secret is not a boolean
//     or whose value is not a string;
//   - a record that holds the token in any of its strings once decoded,
//     or in JSON text inside one.
//
// A resource's value and workspace_id may be null or missing. A field that
// windmill-lite does not read is not checked: a resource's is_oauth may be
// null, as Windmill CE sends it, or missing, and so may extra_perms. The
// path's segments are escaped.
func TestReads(t *testing.T) {
	s := newStandIn(t)
	// esc is the token with its first character as a JSON \u escape.
	esc := fmt.Sprintf(`\u%04x`, token[0]) + token[1:]
	records := map[string]string{
		"resources/get/f/app/db":         `{"workspace_id":"ws","path":"f/app/db","resource_type":"postgresql","value":{"password":"$var:f/app/pw","port":5432},"is_oauth":false}`,
		"resources/get/f/app/null":       `{"workspace_id":null,"path":"f/app/null","resource_type":"any","value":null,"is_oauth":false}`,
		"resources/get/f/app/novalue":    `{"path":"f/app/novalue","resource_type":"any","is_oauth":true}`,
		"resources/get/f/app/no-oauth":   `{"path":"f/app/no-oauth","resource_type":"any","value":1}`,
		"resources/get/f/app/null-oauth": `{"workspace_id":"ws","path":"f/app/null-oauth","resource_type":"any","value":{"a":1},"is_oauth":null,"is_linked":false}`,
		"variables/get/f/app/pw":         `{"workspace_id":"ws","path":"f/app/pw","value":"hunter2","is_secret":true}`,
		"variables/get/f/app/plain":      `{"workspace_id":"ws","path":"f/app/plain","value":"v","is_secret":false,"description":""}`,
		"variables/get/f/app/empty":      `{"workspace_id":"ws","path":"f/app/empty","value":"","is_secret":false}`,
		// Not the record of the path.
		"resources/get/f/app/text":     `"not a record"`,
		"resources/get/f/app/error":    `{"error":"an intermediary's own answer"}`,
		"resources/get/f/app/no-type":  `{"path":"f/app/no-type","resource_type":null,"value":1,"is_oauth":false}`,
		"resources/get/f/app/untyped":  `{"path":"f/app/untyped","value":1,"is_oauth":false}`,
		"resources/get/f/app/numtype":  `{"path":"f/app/numtype","resource_type":7,"value":1,"is_oauth":null}`,
		"resources/get/f/app/moved2":   `{"path":"f/app/other","resource_type":"any","value":1,"is_oauth":false}`,
		"resources/get/f/app/nopath":   `{"workspace_id":"ws","resource_type":"any","value":1,"is_oauth":null}`,
		"resources/get/f/app/nullpath": `{"path":null,"resource_type":"any","value":1,"is_oauth":null}`,
		"variables/get/f/app/error":    `{"error":"an intermediary's own answer"}`,
		"variables/get/f/app/no-ws":    `{"path":"f/app/no-ws","value":"v","is_secret":false}`,
		"variables/get/f/app/nullws":   `{"workspace_id":null,"path":"f/app/nullws","value":"v","is_secret":false}`,
		"variables/get/f/app/moved2":   `{"workspace_id":"ws","path":"f/app/other","value":"v","is_secret":false}`,
		"variables/get/f/app/nopath":   `{"workspace_id":"ws","value":"v","is_secret":false}`,
		"variables/get/f/app/nullpath": `{"workspace_id":"ws","path":null,"value":"v","is_secret":false}`,
		"variables/get/f/app/noflag":   `{"workspace_id":"ws","path":"f/app/noflag","value":"v"}`,
		"variables/get/f/app/nullflag": `{"workspace_id":"ws","path":"f/app/nullflag","value":"v","is_secret":null}`,
		"variables/get/f/app/numv":     `{"workspace_id":"ws","path":"f/app/numv","value":5,"is_secret":false}`,
		"variables/get/f/app/flag":     `{"workspace_id":"ws","path":"f/app/flag","value":"v","is_secret":"true"}`,
		"variables/get/f/app/novalue":  `{"workspace_id":"ws","path":"f/app/novalue","is_secret":true}`,
		"variables/get/f/app/nullv":    `{"workspace_id":"ws","path":"f/app/nullv","value":null,"is_secret":false}`,
		"resources/get/f/app/otherws":  `{"workspace_id":"other","path":"f/app/otherws","resource_type":"any","value":1,"is_oauth":false}`,
		"resources/get/f/app/numws":    `{"workspace_id":7,"path":"f/app/numws","resource_type":"any","value":1,"is_oauth":false}`,
		"variables/get/f/app/otherws":  `{"workspace_id":"other","path":"f/app/otherws","value":"v","is_secret":false}`,
		// The token, as it is or once decoded.
		"variables/get/f/app/echo":    `{"workspace_id":"ws","path":"f/app/echo","value":"` + token + `","is_secret":true}`,
		"variables/get/f/app/escaped": `{"workspace_id":"ws","path":"f/app/escaped","value":"` + esc + `","is_secret":true}`,
		"variables/get/f/app/nested":  `{"workspace_id":"ws","path":"f/app/nested","value":" {\"k\":\"` + strings.ReplaceAll(esc, `\`, `\\`) + `\"}","is_secret":false}`,
		"resources/get/f/app/key":     `{"path":"f/app/key","resource_type":"any","value":{"` + esc + `":1},"is_oauth":false}`,
	}
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		reply := func(status int, body string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
		route := strings.TrimPrefix(r.URL.Path, "/base/api/w/ws/")
		switch {
		case records[route] != "":
			reply(200, records[route])
		case route == "variables/get/f/app/hidden":
			reply(401, "Not authorized: Variable exists but you don't have access to it: f/app/hidden")
		case route == "resources/get/f/app/moved":
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(302)
		default:
			reply(404, "Not found: nothing there")
		}
	})
	d := dispatcher(t, s.URL+"/base")
	ctx := context.Background()

	for _, c := range []struct{ path, typ, value string }{
		{"f/app/db", "postgresql", `{"password":"$var:f/app/pw","port":5432}`},
		{"f/app/null", "any", "null"},
		{"f/app/novalue", "any", "null"},
		{"f/app/no-oauth", "any", "1"},
		{"f/app/null-oauth", "any", `{"a":1}`},
	} {
		r, ok, err := d.Resource(ctx, "ws", c.path)
		if err != nil || !ok || r.Type != c.typ || string(r.Value) != c.value {
			t.Errorf("the resource %s: %+v %t %v", c.path, r, ok, err)
		}
	}
	if _, ok, err := d.Resource(ctx, "ws", "f/app/none"); ok || err != nil {
		t.Errorf("a 404: %t %v, want no resource and no error", ok, err)
	}
	for _, c := range []struct {
		path string
		want platform.Variable
	}{
		{"f/app/pw", platform.Variable{Value: "hunter2", IsSecret: true}},
		{"f/app/plain", platform.Variable{Value: "v"}},
		{"f/app/empty", platform.Variable{}},
	} {
		if v, ok, err := d.Variable(ctx, "ws", c.path); err != nil || !ok || v != c.want {
			t.Errorf("the variable %s: %+v %t %v", c.path, v, ok, err)
		}
	}
	if _, ok, err := d.Variable(ctx, "ws", "f/app/none"); ok || err != nil {
		t.Errorf("a missing variable: %t %v", ok, err)
	}
	resource := func(path string) func() error {
		return func() error { _, _, err := d.Resource(ctx, "ws", path); return err }
	}
	variable := func(path string) func() error {
		return func() error { _, _, err := d.Variable(ctx, "ws", path); return err }
	}
	notResource := func(path string) string {
		return "remote windmill: the answer to resources/get/" + path + " is not the API's Resource record of " + path
	}
	notVariable := func(path string) string {
		return "remote windmill: the answer to variables/get/" + path + " is not the API's ListableVariable record of " + path
	}
	const holds = " holds the token, which no step may see"
	for _, c := range []struct {
		what   string
		read   func() error
		status int
		text   string
	}{
		{"Windmill's 401", variable("f/app/hidden"), 401, "Not authorized: Variable exists but you don't have access to it: f/app/hidden"},
		{"a redirect", resource("f/app/moved"), 502, "remote windmill: the answer to resources/get/f/app/moved has the status 302"},
		{"an answer that is not an object", resource("f/app/text"), 502, notResource("f/app/text")},
		{"an error object for a resource", resource("f/app/error"), 502, notResource("f/app/error")},
		{"a null resource_type", resource("f/app/no-type"), 502, notResource("f/app/no-type")},
		{"a resource without resource_type", resource("f/app/untyped"), 502, notResource("f/app/untyped")},
		{"a resource_type that is a number", resource("f/app/numtype"), 502, notResource("f/app/numtype")},
		{"the record of another path", resource("f/app/moved2"), 502, notResource("f/app/moved2")},
		{"a resource without path", resource("f/app/nopath"), 502, notResource("f/app/nopath")},
		{"a resource whose path is null", resource("f/app/nullpath"), 502, notResource("f/app/nullpath")},
		{"an error object for a variable", variable("f/app/error"), 502, notVariable("f/app/error")},
		{"a variable without workspace_id", variable("f/app/no-ws"), 502, notVariable("f/app/no-ws")},
		{"a variable whose workspace_id is null", variable("f/app/nullws"), 502, notVariable("f/app/nullws")},
		{"the variable of another path", variable("f/app/moved2"), 502, notVariable("f/app/moved2")},
		{"a variable without path", variable("f/app/nopath"), 502, notVariable("f/app/nopath")},
		{"a variable whose path is null", variable("f/app/nullpath"), 502, notVariable("f/app/nullpath")},
		{"a variable without is_secret", variable("f/app/noflag"), 502, notVariable("f/app/noflag")},
		{"a null is_secret", variable("f/app/nullflag"), 502, notVariable("f/app/nullflag")},
		{"a variable whose value is a number", variable("f/app/numv"), 502, notVariable("f/app/numv")},
		{"a resource of another workspace", resource("f/app/otherws"), 502, notResource("f/app/otherws")},
		{"a resource whose workspace_id is a number", resource("f/app/numws"), 502, notResource("f/app/numws")},
		{"a variable of another workspace", variable("f/app/otherws"), 502, notVariable("f/app/otherws")},
		{"an is_secret that is a string", variable("f/app/flag"), 502, notVariable("f/app/flag")},
		{"a variable without a value", variable("f/app/novalue"), 502, notVariable("f/app/novalue")},
		{"a variable whose value is null", variable("f/app/nullv"), 502, notVariable("f/app/nullv")},
		{"a value that is the token", variable("f/app/echo"), 502, "remote windmill: the answer to variables/get/f/app/echo" + holds},
		{"a value that is the token escaped", variable("f/app/escaped"), 502, "remote windmill: the answer to variables/get/f/app/escaped" + holds},
		{"JSON text in a value that holds the token", variable("f/app/nested"), 502, "remote windmill: the answer to variables/get/f/app/nested" + holds},
		{"a key that is the token escaped", resource("f/app/key"), 502, "remote windmill: the answer to resources/get/f/app/key" + holds},
	} {
		var pe *platform.Error
		err := c.read()
		if !errors.As(err, &pe) || pe.HTTPStatus() != c.status || pe.Body() != c.text || pe.Unanswered != (c.status == 502) || pe.Upstream != (c.status != 502) {
			t.Errorf("%s: %+v, want %d %q", c.what, pe, c.status, c.text)
		}
	}

	if _, _, err := d.Resource(ctx, "my ws", "f/a b/c?d"); err != nil {
		t.Fatal(err)
	}
	seen := s.take()
	for _, r := range seen {
		if r.Method != "GET" || r.Auth != "Bearer "+token || r.Body != "" || len(r.Query) != 0 {
			t.Errorf("%s %s: auth %q, body %q, query %v", r.Method, r.Path, r.Auth, r.Body, r.Query)
		}
	}
	if got := seen[len(seen)-1].RawPath; got != "/base/api/w/my%20ws/resources/get/f/a%20b/c%3Fd" {
		t.Errorf("the escaped path is %s", got)
	}

	// A run keeps no answer that it refused: its next read asks again, and
	// keeps the record that then comes.
	run := (&platform.Services{Workspace: "ws", RemoteReads: d}).WithProviders(platform.Providers{})
	for _, path := range []string{"f/app/error", "f/app/echo", "f/app/otherws"} {
		if _, err := run.VariableValue(ctx, path); err == nil {
			t.Errorf("a run's read of %s: no error", path)
		}
		records["variables/get/"+path] = `{"workspace_id":"ws","path":"` + path + `","value":"fixed","is_secret":false}`
		for range 2 {
			if v, err := run.VariableValue(ctx, path); err != nil || v != "fixed" {
				t.Errorf("a run's read of %s once it is a record: %q %v", path, v, err)
			}
		}
	}
	if n := len(s.take()); n != 6 {
		t.Errorf("the run read %d times, want 6: each refused answer and each record once", n)
	}
}

// The recorded answers of a real Windmill
// (testdata/windmill-ce-1.862.0.json), read as records: a resource that
// has no variable at its path, whose is_oauth is null, as well as one that
// has; a secret and a plain variable, and one at a resource's path. Each
// 404 is no record. Every recorded answer is read. Each record's metadata
// is as recorded, its strings redacted; each resource's value is invented
// test data of the recorded value's JSON structure.
func TestRealRecords(t *testing.T) {
	type answer struct {
		About       string          `json:"about"`
		Route       string          `json:"route"`
		Status      int             `json:"status"`
		ContentType string          `json:"content_type"`
		Body        json.RawMessage `json:"body"`
		Text        string          `json:"text"`
	}
	var fixture struct {
		Windmill string   `json:"windmill"`
		Answers  []answer `json:"answers"`
	}
	b, err := os.ReadFile(filepath.Join("testdata", "windmill-ce-1.862.0.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &fixture); err != nil || fixture.Windmill == "" {
		t.Fatalf("the fixture: %v, Windmill %q", err, fixture.Windmill)
	}
	answers := map[string]answer{}
	bodies := map[string][]byte{}
	for _, a := range fixture.Answers {
		body := []byte(a.Text)
		if a.Body != nil {
			var c bytes.Buffer
			if err := json.Compact(&c, a.Body); err != nil {
				t.Fatalf("%s: %v", a.About, err)
			}
			body = c.Bytes()
		}
		answers[a.Route], bodies[a.Route] = a, body
	}
	// The fixture keeps both forms of is_oauth that Windmill CE sends.
	for route, want := range map[string]string{"resources/get/f/app/api": "null", "resources/get/f/app/queue": "false"} {
		if rec, ok := jsonObject(bodies[route]); !ok || string(rec["is_oauth"]) != want {
			t.Errorf("the fixture's %s: is_oauth %s, want %s", route, rec["is_oauth"], want)
		}
	}

	s := newStandIn(t)
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		route := strings.TrimPrefix(r.URL.Path, "/api/w/ws/")
		a, ok := answers[route]
		if !ok {
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", a.ContentType)
		w.WriteHeader(a.Status)
		w.Write(bodies[route])
	})
	d := dispatcher(t, s.URL)
	ctx := context.Background()

	for _, c := range []struct{ path, typ, value string }{
		// The invented values, byte for byte.
		{"f/app/api", "c_api", `{"key":"test","url":"http://api.test"}`},
		{"f/app/queue", "c_queue", `{"auth":{"label":"basic"},"servers":["queue.test"],"require_tls":true}`},
	} {
		r, ok, err := d.Resource(ctx, "ws", c.path)
		if err != nil || !ok || r.Type != c.typ || string(r.Value) != c.value {
			t.Errorf("the resource %s: %+v %t %v", c.path, r, ok, err)
		}
	}
	for _, c := range []struct {
		path string
		want platform.Variable
	}{
		{"f/app/password", platform.Variable{Value: "redacted password", IsSecret: true}},
		{"f/app/host", platform.Variable{Value: "redacted host"}},
		{"f/app/queue", platform.Variable{Value: "redacted link"}},
	} {
		if v, ok, err := d.Variable(ctx, "ws", c.path); err != nil || !ok || v != c.want {
			t.Errorf("the variable %s: %+v %t %v", c.path, v, ok, err)
		}
	}
	if _, ok, err := d.Resource(ctx, "ws", "f/app/missing"); ok || err != nil {
		t.Errorf("a missing resource: %t %v, want no resource and no error", ok, err)
	}
	if _, ok, err := d.Variable(ctx, "ws", "f/app/missing"); ok || err != nil {
		t.Errorf("a missing variable: %t %v, want no variable and no error", ok, err)
	}

	read := map[string]bool{}
	for _, r := range s.take() {
		read[strings.TrimPrefix(r.Path, "/api/w/ws/")] = true
	}
	for route, a := range answers {
		if !read[route] {
			t.Errorf("the recorded answer %s (%s) was never read", route, a.About)
		}
	}
	if len(read) != len(answers) {
		t.Errorf("read %d routes, want the %d recorded: %v", len(read), len(answers), read)
	}
}

// ForwardRead sends the step's own path and its query as sent, with the
// token, and returns the answer whatever its status, Windmill's content
// type kept; a path outside /api/ sends nothing.
func TestForwardRead(t *testing.T) {
	s := newStandIn(t)
	s.setAnswer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/w/ws/resources/exists/f/app/x" {
			io.WriteString(w, "true")
			return
		}
		io.WriteString(w, `[{"path":"f/app/db","resource_type":"postgresql"}]`)
	})
	d := dispatcher(t, s.URL)
	fw, err := d.ForwardRead(context.Background(), "/api/w/ws/resources/list", "per_page=1&page=2&resource_type=postgresql&resource_type=")
	if err != nil || fw.Status != 200 || fw.ContentType != "application/json" || string(fw.Body) != `[{"path":"f/app/db","resource_type":"postgresql"}]` {
		t.Fatalf("the listing: %+v %v", fw, err)
	}
	fw, err = d.ForwardRead(context.Background(), "/api/w/ws/resources/exists/f/app/x", "")
	if err != nil || string(fw.Body) != "true" {
		t.Fatalf("the exists check: %+v %v", fw, err)
	}
	if fw, err := d.ForwardRead(context.Background(), "/elsewhere", ""); fw != nil || err != nil {
		t.Errorf("a path outside /api/: %+v %v", fw, err)
	}
	seen := s.take()
	if len(seen) != 2 || seen[0].Path != "/api/w/ws/resources/list" || seen[0].RawQuery != "per_page=1&page=2&resource_type=postgresql&resource_type=" || seen[0].Auth != "Bearer "+token || seen[0].Method != "GET" {
		t.Errorf("the server saw %+v", seen)
	}
}

// A read that gets no answer is a 503 when it was never written and a 504
// when it was, both marked Unanswered and neither holding the token.
func TestReadFailures(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	l.Close()
	drop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	}))
	defer drop.Close()
	for _, c := range []struct {
		what, base string
		status     int
		text       string
	}{
		{"no server", closed, 503, "remote windmill unavailable: variables/get/f/app/[token]: "},
		{"a dropped connection", drop.URL, 504, "remote windmill: no answer: variables/get/f/app/[token]: "},
	} {
		_, ok, err := dispatcher(t, c.base).Variable(context.Background(), "ws", "f/app/"+token)
		var pe *platform.Error
		if ok || !errors.As(err, &pe) || pe.Status != c.status || !pe.Unanswered || !strings.HasPrefix(pe.Message, c.text) {
			t.Errorf("%s: %t %v, want %d %q", c.what, ok, err, c.status, c.text)
		}
		if err != nil && strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error %q holds the token", c.what, err)
		}
	}
}
