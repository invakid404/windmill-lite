package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/invakid404/windmill-lite/internal/engine"
	"github.com/invakid404/windmill-lite/internal/jsonval"
)

// TestSerialKeepsNoCallItRan checks that an invocation's call queue keeps
// no function it has run. The process keeps its last settled invocations
// for their late output (D9); their queues must not keep what their calls
// closed over, the outcome among them, so that a finished run's values
// become unreachable. Both ways a queue runs are checked: its own goroutine
// (do), and the goroutine that claimed it, up to an outcome (claim,
// runUntil).
func TestSerialKeepsNoCallItRan(t *testing.T) {
	// big returns a call that closes over 1 MiB, and a weak pointer to it.
	big := func() (func(), weak.Pointer[byte]) {
		b := make([]byte, 1<<20)
		return func() { b[0]++ }, weak.Make(&b[0])
	}
	unreachable := func(w weak.Pointer[byte]) bool {
		runtime.GC()
		runtime.GC()
		return w.Value() == nil
	}

	var s serial
	call, w := big()
	done := make(chan struct{})
	s.do(call, func() { close(done) })
	call = nil
	<-done
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		idle := !s.running
		s.mu.Unlock()
		if idle || time.Now().After(deadline) {
			break
		}
	}
	if !unreachable(w) {
		t.Fatal("a queue that ran its calls on its own goroutine still holds what they closed over")
	}

	var c serial
	call2, w2 := big()
	delivered := make(chan int, 1)
	if !c.claim(call2, func() { delivered <- 1 }) {
		t.Fatal("an idle queue was not claimed")
	}
	call2 = nil
	c.runUntil(func() bool { return len(delivered) > 0 })
	if !unreachable(w2) {
		t.Fatal("a queue its claimer ran still holds what its calls closed over")
	}
	runtime.KeepAlive(&s)
	runtime.KeepAlive(&c)
}

// TestSettledInvocationKeepsNoRunValues checks what a process keeps of an
// invocation once it has settled, for the late output of work that its call
// left running (D9). The invocation runs through a pool, whose release of
// its slot closes over the whole invocation that the pool's caller passed,
// its arguments among them. Once the invocation has settled and Execute has
// returned, its arguments, a value of its run, are collected while the
// process still keeps the invocation, and the late output that comes
// afterwards still reaches its Reporter, after Settled and in order.
func TestSettledInvocationKeepsNoRunValues(t *testing.T) {
	pool, ctl, _ := fakePool(t, PoolConfig{})
	late := filepath.Join(ctl, "late")
	path, _ := json.Marshal(late)
	// The text is an allocation of its own, which the weak pointer follows.
	args := []byte(`{"late":` + string(path) + `,"pad":"` + strings.Repeat("x", 256<<10) + `"}`)
	held := weak.Make(&args[0])
	rec := newRecorder()
	inv := newInvocation("x", `{}`, rec)
	inv.Args = jsonval.FromProducer(args)
	args = nil
	id := inv.ID
	out, err := execute(t, pool, inv, 10*time.Second)
	pid := pidOfOutcome(t, out, err)
	if k := rec.waitSettled(t, 5*time.Second); k != engine.SettleCompleted {
		t.Fatalf("settled %s; calls %s", k, rec.log())
	}
	inv = engine.Invocation{}
	p := memberProcess(t, pool, pid)
	p.mu.Lock()
	_, kept := p.recent.get(id)
	p.mu.Unlock()
	if !kept {
		t.Fatal("the settled invocation is not kept for its late output")
	}
	waitFor(t, "the settled invocation's arguments to be collected", func() bool {
		runtime.GC()
		return held.Value() == nil
	})
	if err := os.WriteFile(late, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := `settled completed; late log final=false ["after"]; late error final=false {"message":"timer"}`
	waitFor(t, "the late output to reach the Reporter", func() bool { return rec.log() == want })
}

// TestLateOutputRightAfterTheResultSharesItsQueue checks that the entry a
// process keeps for a settled invocation shares the invocation's call queue.
// The late output follows the settling result at once, so it arrives while
// the settlement's calls, Settled among them, may still be queued or
// running: it must run after them, one call at a time, never beside them.
// Each round is a race that a queue of the entry's own loses only now and
// then, so the test runs a few dozen.
func TestLateOutputRightAfterTheResultSharesItsQueue(t *testing.T) {
	pool, ctl, _ := fakePool(t, PoolConfig{})
	late := filepath.Join(ctl, "late")
	// The file exists already: each invocation sends its late output right
	// after its result.
	if err := os.WriteFile(late, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := `settled completed; late log final=false ["after"]; late error final=false {"message":"timer"}`
	for i := range 40 {
		inv := fakeInvocation("x", map[string]any{"late": late})
		rec := inv.Report.(*recorder)
		out, err := execute(t, pool, inv, 10*time.Second)
		pidOfOutcome(t, out, err)
		for deadline := time.Now().Add(5 * time.Second); !strings.Contains(rec.log(), "late error") && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		if got := rec.log(); got != want {
			t.Fatalf("round %d: reporter calls %q, want %q", i+1, got, want)
		}
	}
}

// TestRecentLateBoundsTheKeptInvocations checks the bound on the settled
// invocations that a process keeps for their late output (RecentLate), and
// what becomes of late frames that do not go to a kept invocation. Past the
// bound, an invocation's log frame is dropped, and its late frame with a
// diagnostics line, so its Reporter hears nothing after Settled. A final
// late frame for a kept invocation, which has settled already, is a
// protocol error, which kills the process; the frames before it still
// reach the Reporter.
func TestRecentLateBoundsTheKeptInvocations(t *testing.T) {
	cfg, diag := fakeConfig(t, "pool")
	ctl := t.TempDir()
	cfg.Env = append(cfg.Env, "WL_FAKE_CTL="+ctl)
	cfg.KillAfter = WatchdogOff
	cfg.RecentLate = 1
	p := spawn(t, cfg)
	run := func(args map[string]any) (*recorder, string) {
		t.Helper()
		inv := fakeInvocation("x", args)
		out, err := execute(t, p, inv, 10*time.Second)
		pidOfOutcome(t, out, err)
		rec := inv.Report.(*recorder)
		if k := rec.waitSettled(t, 5*time.Second); k != engine.SettleCompleted {
			t.Fatalf("settled %s; calls %s", k, rec.log())
		}
		return rec, inv.ID
	}
	release := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ctl, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	first, firstID := run(map[string]any{"late": filepath.Join(ctl, "first")})
	// The second settled invocation takes the first's place.
	run(nil)
	release("first")
	waitFor(t, "the dropped late frame's diagnostics line", func() bool {
		return strings.Contains(diag.String(), `dropped a late error for unknown invocation "`+firstID+`"`)
	})
	if got := first.log(); got != "settled completed" {
		t.Fatalf("an invocation past the bound got late output: %q", got)
	}

	last, lastID := run(map[string]any{"late": filepath.Join(ctl, "last"), "late_final": true})
	release("last")
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("the process still runs after a second settlement; diagnostics %q", diag.String())
	}
	if !strings.Contains(diag.String(), `protocol error, killing the harness: harness protocol: unexpected_message: invocation "`+lastID+`" settled twice`) {
		t.Fatalf("diagnostics %q", diag.String())
	}
	want := `settled completed; late log final=false ["after"]`
	waitFor(t, "the late output before the final frame", func() bool { return last.log() == want })
}
