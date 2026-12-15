package facade

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/platform"
)

// fakeRemote stands in for the remote dispatcher: it takes the dispatches
// whose target starts with f/remote/, and forwards the reads of the job
// ids in jobs; it records what it got.
type fakeRemote struct {
	mu         sync.Mutex
	dispatched []platform.Dispatch
	forwarded  [][5]string
	jobs       map[string]bool
	// answer, when set, is the answer to a dispatch, and fail its error.
	answer *platform.Forwarded
	fail   error
	// block makes a call wait for its context's end, which it reports on
	// ended.
	block bool
	ended chan error
	// entered is each dispatch's context as it was when the dispatch
	// began: its error and its deadline.
	entered []entered
}

type entered struct {
	err      error
	deadline time.Time
}

func (r *fakeRemote) Dispatch(ctx context.Context, d platform.Dispatch) (*platform.Forwarded, error) {
	if !strings.HasPrefix(d.Target, "f/remote/") && d.Kind != platform.DispatchHash {
		return nil, nil
	}
	r.mu.Lock()
	r.dispatched = append(r.dispatched, d)
	dl, _ := ctx.Deadline()
	r.entered = append(r.entered, entered{context.Cause(ctx), dl})
	answer, fail, block := r.answer, r.fail, r.block
	r.mu.Unlock()
	if block {
		<-ctx.Done()
		r.ended <- context.Cause(ctx)
		return nil, &platform.Error{Variant: "Generic", Status: 504, Message: "remote windmill: dispatch outcome unknown"}
	}
	if fail != nil {
		return nil, fail
	}
	if answer != nil {
		return answer, nil
	}
	return &platform.Forwarded{Status: 201, ContentType: "text/plain", Body: []byte(remoteJob)}, nil
}

func (r *fakeRemote) Forward(_ context.Context, id, workspace, scope, path, query string) (*platform.Forwarded, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.jobs[id] {
		return nil, nil
	}
	r.forwarded = append(r.forwarded, [5]string{id, workspace, scope, path, query})
	return &platform.Forwarded{Status: 200, ContentType: "application/json", Body: []byte(`{"from":"remote"}`)}, nil
}

const remoteJob = "0193c1e0-0000-7000-8000-00000000f00d"

// A dispatch that the bundle refuses goes to the remote dispatcher, with
// the workspace of its path, the caller's variables and its run's mark of
// a write; a hash goes there too, and so does every dispatch without a
// local dispatcher. Its answer reaches the step unchanged, its 501
// included, which is Windmill's and not an unsupported call; its error is
// the step's answer. A target that it does not take keeps the 501 of a
// target not in the bundle, and one that the bundle runs never reaches it.
func TestRemoteDispatch(t *testing.T) {
	local := &fakeDispatcher{err: &platform.NotInBundleError{Target: "x"}}
	remote := &fakeRemote{ended: make(chan error, 1)}
	f := newFacade(t, Config{Platform: &platform.Services{Dispatcher: local, Remote: remote}})
	var mutated atomic.Int32
	s := f.register("inv-a", "run-a", env("job-a", "root-a", "tok-a"), nil, nil, context.Background(), func() { mutated.Add(1) })
	defer s.End()
	base := f.WarmOrigin() + "/api/w/ws/jobs/run/"
	rep := intercept(f, "inv-a", "POST", base+"p/f/remote/x?parent_job="+uid("job-a")+"&tag=t1", nil, []byte(`{"x":1}`))
	if rep.Status != 201 || rep.Headers["content-type"] != "text/plain" || string(rep.Body) != remoteJob {
		t.Errorf("the remote dispatch: %d %v %s", rep.Status, rep.Headers, rep.Body)
	}
	if len(remote.dispatched) != 1 {
		t.Fatalf("the remote got %+v", remote.dispatched)
	}
	g := remote.dispatched[0]
	if g.Kind != platform.DispatchScript || g.Target != "f/remote/x" || g.Workspace != "ws" || string(g.Args) != `{"x":1}` || g.ParentJob != uid("job-a") || g.Tag != "t1" || g.Query != "parent_job="+uid("job-a")+"&tag=t1" || g.Caller["WM_JOB_ID"] != uid("job-a") || g.Mutated == nil {
		t.Errorf("the remote dispatch %+v", g)
	} else if g.Mutated(); mutated.Load() != 1 {
		t.Errorf("Mutated does not mark the caller's run")
	}
	intercept(f, "inv-a", "POST", base+"h/abc123", nil, nil)
	if len(remote.dispatched) != 2 || remote.dispatched[1].Kind != platform.DispatchHash {
		t.Errorf("a hash: %+v", remote.dispatched)
	}
	if rep := intercept(f, "inv-a", "POST", base+"f/f/local/y", nil, nil); rep.Status != 501 || string(rep.Body) != "dispatch target not in bundle: x" {
		t.Errorf("a target that the remote does not take: %d %s", rep.Status, rep.Body)
	}
	remote.answer = &platform.Forwarded{Status: 501, ContentType: "text/plain", Body: []byte("Not implemented: windmill's")}
	if rep := intercept(f, "inv-a", "POST", base+"p/f/remote/five01", nil, nil); rep.Status != 501 || string(rep.Body) != "Not implemented: windmill's" {
		t.Errorf("Windmill's 501: %d %s", rep.Status, rep.Body)
	}
	remote.answer, remote.fail = nil, &platform.Error{Variant: "Generic", Status: 503, Message: "remote windmill unavailable: jobs/run/p/f/remote/z: refused"}
	if rep := intercept(f, "inv-a", "POST", base+"p/f/remote/z", nil, nil); rep.Status != 503 || string(rep.Body) != "remote windmill unavailable: jobs/run/p/f/remote/z: refused" {
		t.Errorf("an unavailable Windmill: %d %s", rep.Status, rep.Body)
	}
	if got := s.Unsupported(context.Background()); len(got) != 1 || got[0] != "POST /w/{ws}/jobs/run/f/{path}" {
		t.Errorf("unsupported %q: only the local 501 is", got)
	}
	_, message := s.unsupported(context.Background())
	if message != "dispatch target not in bundle: x" {
		t.Errorf("the policy's message %q", message)
	}

	// A target that the bundle runs never reaches the remote, and its
	// dispatch holds no mark of a write, nor so the run.
	remote.fail = nil
	local.err = nil
	n := len(remote.dispatched)
	if rep := intercept(f, "inv-a", "POST", base+"p/f/remote/local", nil, nil); rep.Status != 201 || string(rep.Body) != "00000000-0000-4000-8000-00000000d150" || len(remote.dispatched) != n {
		t.Errorf("a root of the bundle: %d %s, the remote got %d", rep.Status, rep.Body, len(remote.dispatched)-n)
	}
	for _, d := range local.got {
		if d.Mutated != nil {
			t.Errorf("the local dispatch of %s carries Mutated", d.Target)
		}
	}

	// Without a local dispatcher, every target goes to the remote.
	only := newFacade(t, Config{Platform: &platform.Services{Remote: remote}})
	only.Register("inv-b", "run-b", env("job-b", "root-b", "tok-b"))
	if rep := intercept(only, "inv-b", "POST", only.WarmOrigin()+"/api/w/ws/jobs/run/f/f/remote/y", nil, nil); rep.Status != 201 || string(rep.Body) != remoteJob {
		t.Errorf("no local dispatcher: %d %s", rep.Status, rep.Body)
	}
}

// A remote request ends with the step's invocation, whose context the
// facade takes from the executor, and not only with the call's.
func TestRemoteWithinInvocation(t *testing.T) {
	remote := &fakeRemote{block: true, ended: make(chan error, 1)}
	f := newFacade(t, Config{Platform: &platform.Services{Remote: remote}})
	ctx, cancel := context.WithCancelCause(context.Background())
	s := f.register("inv-a", "run-a", env("job-a", "root-a", "tok-a"), nil, nil, ctx, nil)
	defer s.End()
	done := make(chan struct{})
	go func() {
		defer close(done)
		intercept(f, "inv-a", "POST", f.WarmOrigin()+"/api/w/ws/jobs/run/p/f/remote/x", nil, nil)
	}()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the call ended before its invocation")
	default:
	}
	stop := context.Canceled
	cancel(stop)
	select {
	case err := <-remote.ended:
		if err != stop {
			t.Errorf("the request ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not end with its invocation")
	}
	<-done
}

// The query reaches the remote dispatcher as the step sent it: an empty
// tag, a scheduled_in_secs of 0 or 007 and a repeated parameter stay as
// they are, in order.
func TestRemoteDispatchQuery(t *testing.T) {
	remote := &fakeRemote{}
	f := newFacade(t, Config{Platform: &platform.Services{Remote: remote}})
	f.Register("inv-a", "run-a", env("job-a", "root-a", "tok-a"))
	for _, q := range []string{"", "tag=", "scheduled_in_secs=0", "scheduled_in_secs=007&tag=a%20b", "tag=x&tag=y"} {
		u := f.WarmOrigin() + "/api/w/ws/jobs/run/p/f/remote/x"
		if q != "" {
			u += "?" + q
		}
		if rep := intercept(f, "inv-a", "POST", u, nil, nil); rep.Status != 201 {
			t.Errorf("?%s: %d %s", q, rep.Status, rep.Body)
			continue
		}
		if got := remote.dispatched[len(remote.dispatched)-1].Query; got != q {
			t.Errorf("?%s reached the remote as ?%s", q, got)
		}
	}
}

// A step whose invocation has ended sends nothing: the call's context is
// ended before the remote dispatcher sees it, and it carries the
// invocation's deadline.
func TestRemoteAfterInvocation(t *testing.T) {
	remote := &fakeRemote{}
	f := newFacade(t, Config{Platform: &platform.Services{Remote: remote}})
	ctx, cancel := context.WithCancelCause(context.Background())
	stop := errors.New("the step ended")
	cancel(stop)
	s := f.register("inv-a", "run-a", env("job-a", "root-a", "tok-a"), nil, nil, ctx, nil)
	defer s.End()
	intercept(f, "inv-a", "POST", f.WarmOrigin()+"/api/w/ws/jobs/run/p/f/remote/x", nil, nil)
	if len(remote.entered) != 1 || remote.entered[0].err != stop {
		t.Errorf("a dispatch after its invocation ended began with %+v, want %v", remote.entered, stop)
	}

	deadline := time.Now().Add(time.Hour)
	dctx, dcancel := context.WithDeadline(context.Background(), deadline)
	defer dcancel()
	s2 := f.register("inv-b", "run-b", env("job-b", "root-b", "tok-b"), nil, nil, dctx, nil)
	defer s2.End()
	intercept(f, "inv-b", "POST", f.WarmOrigin()+"/api/w/ws/jobs/run/p/f/remote/x", nil, nil)
	if len(remote.entered) != 2 || !remote.entered[1].deadline.Equal(deadline) {
		t.Errorf("the call's deadline %+v, want the invocation's %v", remote.entered, deadline)
	}
}

// The job reads and result polls of a job that the remote dispatcher
// started go to it, with the step's path and query, the path's workspace
// and the caller's scope, and its answer reaches the step unchanged; any
// other id, and a path of another workspace, are answered as they always
// are.
func TestRemoteForward(t *testing.T) {
	remote := &fakeRemote{jobs: map[string]bool{remoteJob: true}}
	f := newFacade(t, Config{Platform: &platform.Services{Dispatcher: &fakeDispatcher{}, Remote: remote}})
	s := f.Register("inv-a", "run-a", env("job-a", "root-a", "tok-a"))
	defer s.End()
	base := f.WarmOrigin() + "/api/w/ws/"
	for _, p := range []string{
		"jobs_u/completed/get_result_maybe/" + remoteJob + "?get_started=true",
		"jobs_u/completed/get_result/" + remoteJob,
		"jobs_u/get/" + remoteJob + "?no_logs=true",
		"jobs_u/get_args/" + remoteJob,
		"jobs_u/get_root_job_id/" + remoteJob,
		"jobs_u/get/" + strings.ToUpper(remoteJob),
	} {
		remote.forwarded = nil
		rep := intercept(f, "inv-a", "GET", base+p, nil, nil)
		if rep.Status != 200 || rep.Headers["content-type"] != "application/json" || string(rep.Body) != `{"from":"remote"}` {
			t.Errorf("%s: %d %v %s", p, rep.Status, rep.Headers, rep.Body)
		}
		path, query, _ := strings.Cut(p, "?")
		if want := [5]string{remoteJob, "ws", platform.DefaultHost.Workspace, "/api/w/ws/" + path, query}; len(remote.forwarded) != 1 || remote.forwarded[0] != want {
			t.Errorf("%s: forwarded %q, want %q", p, remote.forwarded, want)
		}
	}
	remote.forwarded = nil
	const unknown = "00000000-0000-4000-8000-0000000000d2"
	if rep := intercept(f, "inv-a", "GET", base+"jobs_u/completed/get_result_maybe/"+unknown, nil, nil); rep.Status != 200 || string(rep.Body) != `{"started":null,"success":null,"completed":false,"result":null}` {
		t.Errorf("an unknown id: %d %s", rep.Status, rep.Body)
	}
	if rep := intercept(f, "inv-a", "GET", f.WarmOrigin()+"/api/w/other/jobs_u/completed/get_result/"+remoteJob, nil, nil); rep.Status != 404 {
		t.Errorf("another workspace: %d %s", rep.Status, rep.Body)
	}
	if rep := intercept(f, "inv-a", "GET", base+"jobs_u/get/nope", nil, nil); rep.Status != 400 {
		t.Errorf("an id that is not a UUID: %d %s", rep.Status, rep.Body)
	}
	if len(remote.forwarded) != 0 {
		t.Errorf("forwarded %q", remote.forwarded)
	}
}
