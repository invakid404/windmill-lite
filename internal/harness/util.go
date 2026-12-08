package harness

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf8"
)

// TailLength is how many characters of an invocation's log the engine
// keeps for the log-tail error of an escaped failure (WR-20).
const TailLength = 600

// tail keeps the last TailLength characters of the log lines it is given,
// joined by newlines.
type tail struct{ s string }

func (t *tail) add(line string) {
	if t.s != "" {
		t.s += "\n"
	}
	t.s += line
	if n := utf8.RuneCountInString(t.s); n > TailLength {
		for drop := n - TailLength; drop > 0; drop-- {
			_, size := utf8.DecodeRuneInString(t.s)
			t.s = t.s[size:]
		}
	}
}

func (t *tail) String() string { return t.s }

// diagnostics writes the engine's own lines about one process.
type diagnostics struct {
	mu  sync.Mutex
	w   io.Writer
	pid atomic.Int64
	// secrets are masked in every line written, the engine's own lines
	// about the process, which can quote what the process sent, and the
	// process's output lines; nil when it has none.
	secrets *Secrets
}

func (d *diagnostics) printf(format string, args ...any) {
	d.line(fmt.Sprintf("windmill-lite: harness pid %d: %s", d.pid.Load(), fmt.Sprintf(format, args...)))
}

// line writes s, a whole line, with each secret masked in it as written,
// its prefix included: a secret that the prefix, such as the process's id
// and stream, makes with the text after it is masked too.
func (d *diagnostics) line(s string) {
	s = d.secrets.Mask(s)
	d.mu.Lock()
	defer d.mu.Unlock()
	io.WriteString(d.w, s+"\n")
}

// syncWriter serializes the writes to a diagnostics writer that several
// processes share, which need not be safe for concurrent use: each
// process's diagnostics lock only its own writes.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}

// WriteString passes the line on as io.WriteString does, so a writer's
// own WriteString is still the one called.
func (s *syncWriter) WriteString(str string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return io.WriteString(s.w, str)
}

// maxPendingKillLines is how many kill lines may wait for their
// diagnostics writers at once, across every process in the program.
const maxPendingKillLines = 64

// killLineBudget bounds the goroutines that write kill lines, across all
// the processes that share it. A kill writes its line on a goroutine of
// its own, because the diagnostics writer can block, and a kill must never
// wait for it. Each process writes at most one kill line, but without a
// shared bound a writer that stays blocked would hold one goroutine for
// every process the engine kills. Past the bound a line is dropped and
// counted, and the next line that the budget accepts reports the count.
type killLineBudget struct {
	max int32
	// noun names the lines in the note on dropped ones; empty means "kill
	// lines". whole writes each line as it is (diagnostics.line), not as a
	// process's (printf).
	noun    string
	whole   bool
	pending atomic.Int32
	dropped atomic.Int64
}

// runtimeKillLines is the budget of every process whose config names no
// other one.
var runtimeKillLines = &killLineBudget{max: maxPendingKillLines}

// poolLineBudget bounds the pool lines that wait for their diagnostics
// writers (Pool.poolLine), across every pool in the program: a host that
// opens pool after pool while its writer stays blocked, as when each
// fails to start, holds at most that many goroutines, however many pools
// it opened or closed.
var poolLineBudget = &killLineBudget{max: maxPendingKillLines, noun: "pool lines", whole: true}

// write writes line to d on a goroutine of its own, or drops it when the
// budget's maximum of lines is already waiting.
func (b *killLineBudget) write(d *diagnostics, line string) {
	if b.pending.Add(1) > b.max {
		b.pending.Add(-1)
		b.dropped.Add(1)
		return
	}
	// The count is taken here, not on the goroutine, so it goes to the
	// first line the budget accepts after the drops, however late that
	// line's goroutine runs.
	if n := b.dropped.Swap(0); n > 0 {
		noun := b.noun
		if noun == "" {
			noun = "kill lines"
		}
		line += fmt.Sprintf(" (%d earlier %s were dropped while %d waited for blocked diagnostics writers)", n, noun, b.max)
	}
	go func() {
		defer b.pending.Add(-1)
		if b.whole {
			d.line(line)
		} else {
			d.printf("%s", line)
		}
	}()
}

// lineWriter forwards a process's stdout and stderr to the diagnostics,
// one prefixed line at a time, and keeps the last few lines for error
// messages.
type lineWriter struct {
	diag *diagnostics
	keep int
	// secrets are masked in each line before it is forwarded or kept;
	// nil when the process has none.
	secrets *Secrets

	mu   sync.Mutex
	last []string
}

func (lw *lineWriter) stream(name string) io.Writer { return &streamWriter{lw: lw, name: name} }

// emit forwards line, with its secrets masked already, and keeps it. The
// line that goes out, its prefix included, is masked again as a whole
// (diagnostics.line).
func (lw *lineWriter) emit(name, line string) {
	lw.diag.line(fmt.Sprintf("harness pid %d %s: %s", lw.diag.pid.Load(), name, line))
	lw.mu.Lock()
	lw.last = append(lw.last, line)
	if len(lw.last) > lw.keep {
		lw.last = lw.last[len(lw.last)-lw.keep:]
	}
	lw.mu.Unlock()
}

// lastLines formats the kept lines for an error message.
func (lw *lineWriter) lastLines() string {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if len(lw.last) == 0 {
		return ""
	}
	return "; its last output:\n" + strings.Join(lw.last, "\n")
}

type streamWriter struct {
	lw   *lineWriter
	name string
	buf  []byte
	// ctx is the end of the line's part that went out already, when a long
	// line went out in parts: a secret that starts there and ends in buf is
	// masked in what follows too.
	ctx []byte
	// sent is the end of that part as it went out, masked: a part is read
	// again after it (Secrets.maskPart).
	sent []byte
}

func (s *streamWriter) Write(b []byte) (int, error) {
	s.buf = append(s.buf, b...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		s.lw.emit(s.name, s.lw.secrets.maskPart(s.ctx, s.sent, s.buf[:i], i))
		s.buf, s.ctx, s.sent = s.buf[i+1:], nil, nil
	}
	// A line that grows past 64 KiB is forwarded in parts. With secrets,
	// a part ends before the first secret that the bytes to come could
	// still complete, as written or percent-encoded (Secrets.pending), so
	// what is kept, shorter than three times the longest secret and two
	// bytes, waits for the next write, and each part holds 64 KiB. A part
	// masks each secret that the line holds so far, also one that the cut
	// splits: its start in this part, its end in the next, which ctx, the
	// end of what went out, lets the next part's masking see.
	if len(s.buf) > partLimit(s.lw.secrets) {
		c := s.lw.secrets.pending(s.buf)
		part := s.lw.secrets.maskPart(s.ctx, s.sent, s.buf, c)
		s.lw.emit(s.name, part)
		if sec := s.lw.secrets; sec != nil {
			out := append(s.ctx, s.buf[:c]...)
			s.ctx = append([]byte(nil), out[max(0, len(out)-sec.lookBack()):]...)
			sent := append(s.sent, part...)
			s.sent = append([]byte(nil), sent[max(0, len(sent)-sec.lookBack()-len(SecretMask)):]...)
		}
		s.buf = append([]byte(nil), s.buf[c:]...)
	}
	return len(b), nil
}

// partLimit is how long an output line grows before a part of it is
// forwarded: 64 KiB, and with secrets as much as Secrets.pending may keep,
// which is also how much of what went out a part's masking looks back at.
func partLimit(sec *Secrets) int {
	limit := 64 << 10
	if sec != nil {
		limit += sec.lookBack()
	}
	return limit
}

// recentInvocations remembers the last settled invocations, so late output
// of work they left running (D9) still reaches their runs, through their
// own call queues. Each entry holds only an invocation's id, Reporter and
// call queue (Process.settleLocked).
type recentInvocations struct {
	limit int
	m     map[string]*invocation
	order []string
}

func (r *recentInvocations) add(id string, inv *invocation) {
	if r.m == nil {
		r.m = map[string]*invocation{}
	}
	if _, ok := r.m[id]; !ok {
		r.order = append(r.order, id)
	}
	r.m[id] = inv
	for len(r.order) > r.limit {
		delete(r.m, r.order[0])
		r.order = r.order[1:]
	}
}

func (r *recentInvocations) get(id string) (*invocation, bool) {
	inv, ok := r.m[id]
	return inv, ok
}

// serial runs functions one at a time, in the order they were queued, on a
// goroutine that exists only while there is work: one do starts, or one
// that claim's caller provides.
type serial struct {
	mu      sync.Mutex
	queue   []func()
	running bool
}

func (s *serial) do(fs ...func()) {
	if len(fs) > 0 && s.claim(fs...) {
		go s.run()
	}
}

// claim queues fs as do does, but starts no goroutine: when none is
// running it reports true, and the caller must then see that run is
// called, on a goroutine of its choosing, which runs fs and whatever is
// queued until the queue is empty. Otherwise the running goroutine runs
// fs after what is queued before them.
func (s *serial) claim(fs ...func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, fs...)
	if s.running {
		return false
	}
	s.running = true
	return true
}

// runUntil runs the queue as run does, on the caller's goroutine, but
// only until done reports true after one of the functions: what is queued
// then goes on, in order, on a goroutine of its own.
func (s *serial) runUntil(done func() bool) {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.running = false
			s.mu.Unlock()
			return
		}
		f := s.take()
		s.mu.Unlock()
		f()
		if done() {
			s.mu.Lock()
			rest := len(s.queue) > 0
			s.running = rest
			s.mu.Unlock()
			if rest {
				go s.run()
			}
			return
		}
	}
}

// take removes the first queued function and returns it, with s.mu held.
// The queue's array keeps no function it has handed out, and an empty
// queue keeps no array: a function's closure, an invocation's outcome
// among them, must not stay reachable for as long as the invocation is
// kept for its late output (D9).
func (s *serial) take() func() {
	f := s.queue[0]
	s.queue[0] = nil
	s.queue = s.queue[1:]
	if len(s.queue) == 0 {
		s.queue = nil
	}
	return f
}

func (s *serial) run() {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.running = false
			s.mu.Unlock()
			return
		}
		f := s.take()
		s.mu.Unlock()
		f()
	}
}

// signalName returns the conventional name of a signal, as in
// "process terminated by signal: SIGKILL" (WR-4).
func signalName(s syscall.Signal) string {
	switch s {
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGABRT:
		return "SIGABRT"
	case syscall.SIGSEGV:
		return "SIGSEGV"
	case syscall.SIGBUS:
		return "SIGBUS"
	case syscall.SIGILL:
		return "SIGILL"
	case syscall.SIGFPE:
		return "SIGFPE"
	case syscall.SIGPIPE:
		return "SIGPIPE"
	case syscall.SIGALRM:
		return "SIGALRM"
	case syscall.SIGTRAP:
		return "SIGTRAP"
	case syscall.SIGUSR1:
		return "SIGUSR1"
	case syscall.SIGUSR2:
		return "SIGUSR2"
	}
	return fmt.Sprintf("signal %d", int(s))
}
