package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/invakid404/windmill-lite/internal/engine"
	"github.com/invakid404/windmill-lite/internal/jsonval"
)

// Defaults of a ProcessConfig.
const (
	// DefaultKillAfter is the watchdog's silence threshold (ADR 0004 host
	// mode item 4, the architect's default recorded in the design).
	DefaultKillAfter = 30 * time.Second * killAfterFactor
	// WatchdogOff, as KillAfter, disables the watchdog.
	WatchdogOff time.Duration = -1
	// DefaultHandshakeTimeout bounds the wait for hello
	// (ProcessConfig.HandshakeTimeout).
	DefaultHandshakeTimeout = 10 * time.Second
	// DefaultRecentLate is how many settled invocations keep receiving
	// late output (D9) per process.
	DefaultRecentLate = 4096
	// exitReadGrace is how long the reader waits for more of the socket
	// once the process has exited, in one read and in all: a child the
	// step started may hold the socket open, so the end of the stream
	// cannot be waited for. Reading what is already in the socket takes
	// almost nothing from it, so what the process wrote before it exited
	// is read however long that takes.
	exitReadGrace = time.Second
	// endExitWait is how long the engine waits for a spawned process to
	// exit once its stream has ended. The Bun runtime ends its socket and
	// then exits, after waiting up to a second for the socket to close, and
	// the exit can take seconds more to observe on a loaded machine, so the
	// bound is generous; past it the process is killed (readerDone).
	endExitWait = 10 * time.Second
	// rejectGrace is how long a rejected harness gets to exit by itself.
	rejectGrace = 2 * time.Second
)

// ProcessConfig describes one harness process for the engine to spawn.
type ProcessConfig struct {
	// Path is the program to run and Args its arguments, without the
	// program name; see BunCommand.
	Path string
	Args []string
	// Env is the process's environment before ExtraEnv; nil means
	// BaseEnv(), read again at each spawn.
	Env []string
	// ExtraEnv are NAME=value entries that the process starts with after
	// Env and before BASE_URL: a host's settings and secrets for its
	// harness processes (wl's Options.HarnessEnv), each one that CheckEnv
	// accepts, or CheckProcessOnlyEnv for a name of ProcessOnlyEnv. nil
	// adds none.
	ExtraEnv []string
	// ProcessOnlyEnv are the names, sorted, of the entries of ExtraEnv that
	// belong to the process alone (wl's EnvValue.ProcessOnly). The welcome
	// names them in every module state, and the harness hides each one from
	// every invocation that has no value of its own for it, while code
	// outside every invocation reads the process's value
	// (WelcomeConfig.ProcessOnlyEnv). nil names none, and the welcome then
	// has no such field. The values travel only in ExtraEnv. With any name,
	// the handshake refuses a harness whose hello does not offer the
	// process_only capability (Caps.ProcessOnly), which a harness that
	// predates the field would not hide; without one it ignores the
	// capability.
	ProcessOnlyEnv []string
	// Secrets are the values of the secret entries of ExtraEnv. The engine
	// masks them (NewSecrets) in the text that it takes from the process
	// and passes on as text of its own: the process's output lines, which
	// go to Diagnostics and into the errors that quote them, the engine's
	// diagnostics about it, the errors of its host plugin's hooks, and an
	// escaped invocation's log tail, before the log is cut and after the
	// harness cut it (Secrets.MaskTail). Results, other failures, warnings
	// and hook answers stay as the process sent them: wl masks their
	// copies in a trace, a run's result and its warnings. nil masks
	// nothing.
	Secrets []string
	// WorkRoot is the directory in which the process's private working
	// directory is created; empty means os.TempDir().
	WorkRoot string

	// Kind, Runtime and Bundle are what the handshake requires of the
	// harness: its kind ("bun"), its runtime version (the pin, such as
	// PinnedBun) and the digest of the bundle it loaded.
	Kind    string
	Runtime string
	Bundle  string
	// Part is the part of a bundle with parts that the process serves (ADR
	// 0014), which its hello must confirm (Hello.Part); "" for a bundle
	// without parts, whose hello names no part.
	Part string
	// ModuleState is the process's module-state mode (ADR 0006): warm,
	// the default, serves any number of invocations; fresh serves one,
	// ends with it as Windmill's job process does, has no watchdog, and is
	// killed when the engine stops waiting for its invocation.
	ModuleState engine.ModuleState
	// EngineVersion is sent in the welcome.
	EngineVersion string

	// KillAfter is the watchdog threshold: the process is killed when no
	// frame has arrived from it for that long. Zero means
	// DefaultKillAfter; WatchdogOff disables the watchdog. A fresh process
	// has none: it is the invocation, which only its own timeout ends
	// (ADR 0004, case watchdog/finite-cpu).
	KillAfter time.Duration
	// Heartbeat is how often the harness pings on its own. Zero means one
	// second, or a quarter of KillAfter when that is shorter.
	Heartbeat time.Duration
	// MaxMessage lowers the largest message either side may send; zero
	// means DefaultMaxMessage.
	MaxMessage int64
	// HandshakeTimeout bounds the wait for hello, from the process's
	// start; zero means DefaultHandshakeTimeout. A harness says hello once
	// it has done what it does at its start: the Bun harness extracts the
	// bundle's assets, and loads the bundle's copies of its host-provided
	// modules and the host plugin.
	HandshakeTimeout time.Duration
	// HandshakeTimeoutSetting, when not empty, names the host's setting
	// that HandshakeTimeout comes from, such as wl's
	// Options.HarnessHelloTimeout: the error of a process whose hello does
	// not come in time then says that the setting raises the bound.
	HandshakeTimeoutSetting string
	// RecentLate bounds how many settled invocations keep receiving late
	// output; zero means DefaultRecentLate.
	RecentLate int
	// Diagnostics receives the process's stdout and stderr, which no
	// invocation owns, one prefixed line at a time, and the engine's own
	// diagnostics about the process; nil means os.Stderr.
	Diagnostics io.Writer

	// Facade is the platform facade's origin for this process, or "" when
	// the engine serves no platform calls (ADR 0007, transports). The
	// process gets it as BASE_URL, over any value Env has. A warm process
	// is told it in the welcome and intercepts every fetch to it, which
	// becomes a platform frame that Platform answers (nil answers each with
	// a 501); its origin must be one where nothing listens, so any other
	// transport is refused. A fresh process is not told it, so its calls
	// go over loopback TCP to an origin that listens.
	Facade   string
	Platform PlatformHandler
	// ForeignWindmillOrigins are the origins of real Windmill instances
	// that the welcome names, in any module state: the harness's fetch
	// view drops the invocation's own job ids from a step's dispatch
	// there (WelcomeConfig.ForeignWindmillOrigins). nil names none, and
	// the welcome then has no such field.
	ForeignWindmillOrigins []string
	// ExpectPlugin, when not nil, is the host plugin declaration the
	// harness's hello must carry, byte for byte: a pool sets it for the
	// spawns that begin after it has recorded the declaration of a process
	// that started with a plugin, so that they answer the same hooks.
	// Another is refused with RejectPlugin.
	ExpectPlugin []byte

	// notify is called, outside every lock, after an invocation is
	// abandoned and after an abandoned invocation settles completed, before
	// its Reporter hears of either, and once the process has exited, before
	// the Reporters of the invocations in it hear Settled(process_exited).
	// So the pool's rules have run by the time a Reporter is told. The pool
	// sets it. With rssLimit set it is also called after each health
	// report, on the connection's reader, before the next frame is read;
	// with countScripts set, after an invocation of a script new to the
	// process is dispatched, before exec waits for its outcome.
	notify func(*Process)
	// rssLimit, when positive, makes the process count the health reports
	// in a row whose rss reaches it (rssStreak), and countScripts the
	// distinct scripts of the invocations dispatched to it (scriptCount),
	// for a pool's recycle triggers. The pool sets them.
	rssLimit     int64
	countScripts bool
	// unsettledLimit and heldAgeLimit, when positive, make the process call
	// notify after each health report too, for a pool's unsettled-run and
	// held-age triggers (unsettledAge, heldAge). The pool sets them. now is
	// the clock that times late host calls; nil means time.Now. Tests set
	// their own.
	unsettledLimit time.Duration
	heldAgeLimit   time.Duration
	now            func() time.Time
	// killLines bounds the goroutines that write kill lines; nil means
	// runtimeKillLines, which every process in the program shares. Tests
	// set their own.
	killLines *killLineBudget
}

// PlatformHandler answers platform requests, the fetches of invocations
// to the facade (ADR 0004, ADR 0007; internal/platform/facade implements
// it). The Process calls it on the connection's reader, in the order the
// frames arrive, so it must return at once: it attributes and records the
// request, and returns the function that answers it, which runs on a
// goroutine of its own with a context that ends when the process does.
// Every platform frame that arrived before an invocation's result has
// therefore been handed to it before Execute returns that result.
type PlatformHandler func(req PlatformRequest) func(ctx context.Context) PlatformReply

// PinnedBun is the Bun version the harness must run on. It is not the
// reference image's: Windmill CE v1.862.0's image runs Bun 1.4.4 (WR-3),
// a difference that deviation D23 of ADR 0001 names.
const PinnedBun = "1.4.3"

// BunCommand returns the Path and Args that run the Bun harness runtime at
// runtimeMain (harnesses/bun/runtime/main.ts) with bun, on the bundle in
// bundleDir. After SetLaunchUmask, the harness sets that umask first
// (main.ts --umask); otherwise it keeps the umask that it inherits.
func BunCommand(bun, runtimeMain, bundleDir string) (string, []string) {
	args := []string{runtimeMain, "--bundle", bundleDir}
	if m := launchUmask.Load(); m >= 0 {
		args = append(args, "--umask", fmt.Sprintf("%04o", m))
	}
	return bun, args
}

// launchUmask is the umask of SetLaunchUmask, or -1 for none.
var launchUmask atomic.Int32

func init() { launchUmask.Store(-1) }

// SetLaunchUmask makes every harness process that BunCommand starts from
// now on set its umask to mask, its low 9 bits, before it does anything
// else. A program that serves with a stricter umask of its own, such as
// `windmill-lite plugin` with 0077, passes the umask that it was started
// with, so that steps create files as they would under that umask.
func SetLaunchUmask(mask uint32) {
	launchUmask.Store(int32(mask & 0o777))
}

// BaseEnv returns the part of a Bun job's base environment (WR-22, WA-2)
// that depends only on the engine's own environment: PATH, HOME (the
// engine's, or /tmp), TZ when the engine has one, FORCE_COLOR=1,
// DO_NOT_TRACK=1, BUN_INSTALL_CACHE_DIR, BUN_RUNTIME_TRANSPILER_CACHE_PATH=0,
// and NODE_PATH when the engine has one. BASE_URL comes from
// ProcessConfig.Facade.
//
// The engine stands in for the worker (WR-22/b): BUN_INSTALL_CACHE_DIR is
// <WINDMILL_DIR>/cache_nomount/bun, with WINDMILL_DIR read from the
// engine's environment and /tmp/windmill when it is unset or empty, so
// /tmp/windmill/cache_nomount/bun by default, as on the reference image;
// NODE_PATH is the engine's own, copied only when the engine has one.
func BaseEnv() []string {
	home := os.Getenv("HOME")
	if home == "" {
		home = "/tmp"
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
	if tz, ok := os.LookupEnv("TZ"); ok {
		env = append(env, "TZ="+tz)
	}
	dir := os.Getenv("WINDMILL_DIR")
	if dir == "" {
		dir = "/tmp/windmill"
	}
	env = append(env, "FORCE_COLOR=1", "DO_NOT_TRACK=1", "BUN_INSTALL_CACHE_DIR="+dir+"/cache_nomount/bun", "BUN_RUNTIME_TRANSPILER_CACHE_PATH=0")
	if np, ok := os.LookupEnv("NODE_PATH"); ok {
		env = append(env, "NODE_PATH="+np)
	}
	return env
}

// baseEnvNames are the names of the variables that BaseEnv can set,
// whether or not the engine's environment gives TZ and NODE_PATH.
var baseEnvNames = []string{"PATH", "HOME", "TZ", "FORCE_COLOR", "DO_NOT_TRACK", "BUN_INSTALL_CACHE_DIR", "BUN_RUNTIME_TRANSPILER_CACHE_PATH", "NODE_PATH"}

// CheckEnv returns nil when a harness process may start with the
// environment entry name=value (ProcessConfig.ExtraEnv), and otherwise an
// error that says why, which names neither the entry nor its value: the
// caller names the entry, and the value may be a secret. A process-only
// entry is checked by CheckProcessOnlyEnv instead. It refuses:
//
//   - a name that is empty or holds "=" or a NUL byte, and a value that
//     holds a NUL byte, which no process environment can carry;
//   - a name that starts with WM_: the job's reserved variables, which the
//     engine sets for each invocation, over the process's own ([WA-4]);
//   - BASE_URL, which the engine sets last to the platform facade's
//     origin, and BASE_INTERNAL_URL, which the stock client prefers to
//     BASE_URL for its platform calls ([WA-2]);
//   - a name of the base environment (BaseEnv), whose values come from the
//     engine's own environment, as Windmill's worker sets its common Bun
//     variables after the variables configured for a job ([WA-2]).
//
// [WA-2]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-2
// [WA-4]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/client-api.md#wa-4
func CheckEnv(name, value string) error {
	return checkEnv(name, value, false)
}

// CheckProcessOnlyEnv is CheckEnv for an entry that belongs to the harness
// process alone (ProcessConfig.ProcessOnlyEnv), which the harness hides
// from every invocation that has no value of its own for it. It also
// accepts BASE_INTERNAL_URL and a name that starts with WM_: code outside
// every invocation, such as a host-provided module's copy of a platform
// client that the bundle loads at the process's start, reads them, while
// each invocation reads its own WM_ variables and never the process's
// BASE_INTERNAL_URL (a native step reads the facade's origin there). It
// still refuses BASE_URL, the platform facade's origin, which steps and
// the processes of a fresh runtime read from the process, a name of the
// base environment, and every name and value that CheckEnv refuses as
// malformed, with CheckEnv's texts.
func CheckProcessOnlyEnv(name, value string) error {
	return checkEnv(name, value, true)
}

func checkEnv(name, value string, processOnly bool) error {
	switch {
	case name == "":
		return errors.New("an empty name")
	case strings.ContainsAny(name, "=\x00"):
		return errors.New(`a name holds "=" or a NUL byte`)
	case strings.ContainsRune(value, 0):
		return errors.New("the value holds a NUL byte")
	case processOnly && name == "BASE_URL":
		return errors.New("the engine gives steps, and the processes of a fresh runtime, the platform facade's origin as BASE_URL")
	case processOnly && (strings.HasPrefix(name, "WM_") || name == "BASE_INTERNAL_URL"):
		return nil
	case strings.HasPrefix(name, "WM_"):
		return errors.New("WM_ variables are the job's reserved variables, which the engine sets for each invocation")
	case name == "BASE_URL" || name == "BASE_INTERNAL_URL":
		return errors.New("the engine gives steps the platform facade's origin as BASE_URL, and the stock client would prefer BASE_INTERNAL_URL to it")
	case slices.Contains(baseEnvNames, name):
		return errors.New("the base environment sets it from the engine's own environment")
	}
	return nil
}

// HandshakeError is a harness the engine refused in the handshake.
type HandshakeError struct {
	Code    string // a Reject code
	Message string
}

func (e *HandshakeError) Error() string {
	return fmt.Sprintf("harness rejected: %s: %s", e.Code, e.Message)
}

// ExitStatus is how a harness process ended.
type ExitStatus struct {
	// Code is the exit code, or -1 when a signal ended the process.
	Code int
	// Signal names the signal that ended the process ("SIGKILL"), if any.
	Signal string
}

func (s ExitStatus) String() string {
	if s.Signal != "" {
		return "process terminated by signal: " + s.Signal
	}
	return fmt.Sprintf("exit code %d", s.Code)
}

// Process is one harness process and the engine side of its connection:
// the handshake, the invocations in flight, health and the watchdog. It is
// a process the engine spawned (Spawn), or in host mode the host the engine
// is a child of (AttachHost). It is safe for concurrent use.
type Process struct {
	cfg    ProcessConfig
	cmd    *exec.Cmd
	host   *hostSide // nil for a spawned process
	conn   *conn
	dir    string
	argsMu sync.Mutex // orders the writes of args.json in dir
	// skipArgs leaves args.json out of dir (HostConfig.SkipArgsFile).
	skipArgs   bool
	pid        int
	killAfter  time.Duration
	heartbeat  time.Duration
	maxMessage int64
	diag       *diagnostics
	killLines  *killLineBudget
	stdio      *lineWriter
	// secrets are ProcessConfig.Secrets, which the engine masks in the
	// text that it takes from the process; nil when it has none.
	secrets *Secrets

	// group is whether the process leads a process group of its own, as
	// every process the engine spawns does (WR-55), and groupGone whether
	// the group has been seen empty, or killed, since the process exited,
	// after which its id is never signalled again.
	group     bool
	groupGone atomic.Bool

	// exitGrace bounds the reader once the process has exited
	// (conn.endReads): exitReadGrace, which a test lengthens. p.mu guards it.
	exitGrace time.Duration
	// endWait bounds the wait for the exit once the stream has ended:
	// endExitWait, which a test shortens. p.mu guards it.
	endWait time.Duration

	waitDone chan struct{} // closed when cmd.Wait has returned
	outR     *os.File      // the read ends of stdout and stderr
	errR     *os.File
	stdioWG  sync.WaitGroup
	exited   chan struct{} // closed when the exit has been handled
	// life ends when the connection does; platform handlers and a host's
	// runs run under it.
	life    context.Context
	endLife context.CancelCauseFunc

	mu         sync.Mutex
	state      procState
	helloCh    chan Hello
	hello      Hello
	invs       map[string]*invocation
	served     bool                               // a fresh process's one invocation was dispatched
	runs       map[string]context.CancelCauseFunc // a host's runs in flight
	recent     recentInvocations
	inFlight   int
	abandoned  int
	pingSeq    uint64
	pings      map[string]chan *Health
	health     *Health
	rssOver    int                 // health reports in a row whose rss reached cfg.rssLimit
	scripts    map[string]struct{} // the scripts dispatched, with cfg.countScripts
	bye        bool
	ending     bool      // the reader stopped or the process exited
	holding    bool      // a fresh result waits for the process group (WR-55)
	exitAt     time.Time // when cmd.Wait returned
	killReason string
	// groupKilled is set when a kill of the process's group is requested,
	// before anything is sent (in host mode, where only the connection
	// closes, too); aloneKilled when the kill of the process alone, because
	// it had not exited endWait after its stream ended (readerDone), was
	// sent without error.
	groupKilled bool
	aloneKilled bool
	readErr     error
	status      ExitStatus

	// hostCalls are the host_calls waiting for their replies, by id, under
	// mu; lateHostCalls those the engine stopped waiting
	// for, until their replies come.
	hostCalls     map[string]chan HostReply
	hostCallSeq   uint64
	lateHostCalls map[string]lateHostCall
}

// lateHostCall is a host_call that the engine stopped waiting for: replied
// closes when its reply comes; pin is its run's routing choice, which the
// call carried (WithPin), and which records when that run ended; settles
// is set when the call holds its run's settlement, which every hook does
// but onRunSettled, whose run has settled (ADR 0004 §Host plugins item 2).
type lateHostCall struct {
	replied chan struct{}
	pin     *Pin
	settles bool
}

type procState int

const (
	stateHandshake procState = iota
	stateServing
	stateDraining
	stateExited
)

type invState int

const (
	// invPending: dispatched, no outcome yet.
	invPending invState = iota
	// invFixed: the outcome was returned while the call goes on
	// (settled false).
	invFixed
	// invAbandoned: the engine stopped waiting before an outcome.
	invAbandoned
)

type invocation struct {
	id     string
	run    string
	report engine.Reporter
	// budget is the invocation's draw on its run's byte budget, which its
	// reserve frames ask of; nil when the run has none.
	budget  engine.Budget
	state   invState
	tail    tail
	outcome chan execResult // buffered, receives exactly one value
	// calls runs the invocation's Reporter calls and its outcome delivery,
	// one at a time and in order, away from the connection's reader: a slow
	// Reporter neither stalls the frames of other invocations nor looks
	// like silence to the watchdog. The entry that recent keeps once the
	// invocation has settled shares it (settleLocked).
	calls *serial
	// ctxDone is the caller's context's Done channel, on a fresh process,
	// whose wait for its group reads it: once it is closed, the caller no
	// longer waits for the outcome. Nil when that context cannot end, and
	// on other processes. The context itself is not kept, with whatever
	// values it carries: the invocation needs only its end.
	ctxDone <-chan struct{}
	// drive, buffered, receives one value when the reader hands the calls
	// that end with the outcome's delivery to the goroutine waiting for it
	// in exec (await), which runs them itself: one goroutine fewer to
	// start and wake for each result.
	drive chan struct{}
	// fixed, if set, runs once when the engine stops waiting for the
	// invocation: first in calls when its outcome is fixed or it is
	// abandoned, before any Reporter call. A pool frees the invocation's
	// slot there, so a Reporter that runs another step does not wait for
	// its own.
	fixed func()
	// held is a fresh process's settled outcome, which waits for the
	// process to exit and its process group to empty (WR-55).
	held *engine.StepOutcome
	// heldKilled is set when the held outcome was dropped because the
	// job's group was killed, the process was killed while it still ran,
	// or the connection failed, before the group emptied.
	heldKilled bool
	// children are the process groups of the child processes the
	// invocation started in a warm or host process (Child frames), which
	// the engine kills when the invocation is abandoned or the process
	// ends; childrenKilled is set once it has, after which one announced
	// later is killed at once. Guarded by Process.mu.
	children       []*childGroup
	childrenKilled bool
	// times are its clock readings while a times hook is set
	// (SetTimesHook), else nil. The reader fills Received and Decoded,
	// under Process.mu, before it delivers the outcome.
	times *InvocationTimes
}

// execResult is what an invocation's outcome channel delivers: an
// outcome, or in host mode the error of a lost host.
type execResult struct {
	out engine.StepOutcome
	err error
}

// Spawn starts a harness process and completes the handshake. On success
// the process is serving and its watchdog runs.
func Spawn(ctx context.Context, cfg ProcessConfig) (*Process, error) {
	p, timeout, err := newProcess(cfg)
	if err != nil {
		// The settings' checks quote what they refuse.
		return nil, NewSecrets(cfg.Secrets).MaskErr(err)
	}
	q, err := p.spawn(ctx, timeout)
	if err != nil {
		// The error can name what the process was started with, such as
		// its executable's path, and quote what it wrote.
		return q, NewSecrets(cfg.Secrets).MaskErr(err)
	}
	return q, nil
}

// newProcess applies cfg's defaults and checks them.
func newProcess(cfg ProcessConfig) (*Process, time.Duration, error) {
	if cfg.ModuleState == "" {
		cfg.ModuleState = engine.ModuleStateWarm
	}
	if cfg.ModuleState != engine.ModuleStateWarm && cfg.ModuleState != engine.ModuleStateFresh {
		return nil, 0, fmt.Errorf("harness: unknown module-state mode %q", cfg.ModuleState)
	}
	p := &Process{
		cfg:        cfg,
		killAfter:  cfg.KillAfter,
		heartbeat:  cfg.Heartbeat,
		maxMessage: cfg.MaxMessage,
		exitGrace:  exitReadGrace,
		endWait:    endExitWait,
		waitDone:   make(chan struct{}),
		exited:     make(chan struct{}),
		helloCh:    make(chan Hello, 1),
		invs:       map[string]*invocation{},
		runs:       map[string]context.CancelCauseFunc{},
		pings:      map[string]chan *Health{},
	}
	if p.killAfter == 0 {
		p.killAfter = DefaultKillAfter
	}
	if cfg.ModuleState == engine.ModuleStateFresh {
		p.killAfter = WatchdogOff
	}
	if p.heartbeat == 0 {
		p.heartbeat = time.Second
		if p.killAfter > 0 && p.killAfter/4 < p.heartbeat {
			p.heartbeat = p.killAfter / 4
		}
	}
	p.heartbeat = max(p.heartbeat, time.Millisecond)
	switch {
	case cfg.Heartbeat < 0 || cfg.MaxMessage < 0:
		return nil, 0, errors.New("harness: Heartbeat and MaxMessage cannot be negative")
	case p.killAfter > 0 && p.heartbeat >= p.killAfter:
		// An idle harness would look silent between two heartbeats.
		return nil, 0, fmt.Errorf("harness: heartbeat %s must be shorter than the watchdog's killAfter %s", p.heartbeat, p.killAfter)
	}
	if p.maxMessage == 0 || p.maxMessage > DefaultMaxMessage {
		p.maxMessage = DefaultMaxMessage
	}
	p.recent.limit = cfg.RecentLate
	if p.recent.limit == 0 {
		p.recent.limit = DefaultRecentLate
	}
	diag := cfg.Diagnostics
	if diag == nil {
		diag = os.Stderr
	}
	p.secrets = NewSecrets(cfg.Secrets)
	p.diag = &diagnostics{w: diag, secrets: p.secrets}
	p.killLines = cfg.killLines
	if p.killLines == nil {
		p.killLines = runtimeKillLines
	}
	timeout := cfg.HandshakeTimeout
	if timeout == 0 {
		timeout = DefaultHandshakeTimeout
	}
	p.life, p.endLife = context.WithCancelCause(context.Background())
	return p, timeout, nil
}

func (p *Process) spawn(ctx context.Context, timeout time.Duration) (*Process, error) {
	cfg := p.cfg
	dir, err := os.MkdirTemp(cfg.WorkRoot, "wl-harness-")
	if err != nil {
		return nil, fmt.Errorf("harness: working directory: %w", err)
	}
	p.dir = dir
	parent, child, err := socketpair()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	cmd := exec.Command(cfg.Path, cfg.Args...)
	cmd.Env = cfg.Env
	if cmd.Env == nil {
		cmd.Env = BaseEnv()
	}
	if len(cfg.ExtraEnv) > 0 {
		cmd.Env = append(slices.Clone(cmd.Env), cfg.ExtraEnv...)
	}
	if cfg.Facade != "" {
		// WA-2: the worker sets BASE_URL last, over any value of the same
		// name, before any module loads (WA-1).
		cmd.Env = append(slices.Clone(cmd.Env), "BASE_URL="+cfg.Facade)
	}
	cmd.Dir = dir
	cmd.ExtraFiles = []*os.File{child} // fd 3 in the child
	// Every spawned process leads a process group of its own (WR-55), and
	// its kill and its end reach the group. A fresh process is its
	// invocation's job process: the step's children join its group unless
	// they start a session of their own, and its outcome waits for them
	// (awaitGroup). A warm process's steps give their children groups of
	// their own (Child frames); what stays in its group is what a
	// synchronous child call started, which the end of the process kills.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.group = true
	// stdout and stderr are pipes of the engine's own, read by its own
	// goroutines, so Wait returns as soon as the harness exits, even while
	// a child of it still holds them open.
	p.stdio = &lineWriter{diag: p.diag, keep: 20, secrets: p.secrets}
	outR, outW, err := os.Pipe()
	if err != nil {
		parent.Close()
		child.Close()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("harness: stdout pipe: %w", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		parent.Close()
		child.Close()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("harness: stderr pipe: %w", err)
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	// On Linux the process ends when the engine's does, also while its
	// event loop is stuck (startTied); elsewhere it starts as it is.
	err = startTied(cmd)
	child.Close()
	outW.Close()
	errW.Close()
	if err != nil {
		outR.Close()
		errR.Close()
		parent.Close()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("harness: start %s: %w", cfg.Path, err)
	}
	p.outR, p.errR = outR, errR
	p.stdioWG.Add(2)
	go p.copyLines(outR, p.stdio.stream("stdout"))
	go p.copyLines(errR, p.stdio.stream("stderr"))
	p.cmd = cmd
	p.pid = cmd.Process.Pid
	p.diag.pid.Store(int64(p.pid))
	nc, err := net.FileConn(parent)
	parent.Close()
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		outR.Close()
		errR.Close()
		p.stdioWG.Wait()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("harness: socket: %w", err)
	}
	p.conn = newConn(nc, connConfig{maxMessage: p.maxMessage, onMessage: p.handle, onClose: p.readerDone})
	go func() {
		cmd.Wait()
		if f := exitObserved.Load(); f != nil {
			(*f)(p)
		}
		p.mu.Lock()
		p.status = exitStatus(cmd.ProcessState)
		p.exitAt = time.Now()
		p.ending = true
		// A fresh process writes nothing after its settled result, so the
		// reader stops at once; the result waits for the group, not for a
		// child that holds the socket.
		grace := p.exitGrace
		if p.holding {
			grace = 0
		}
		p.mu.Unlock()
		close(p.waitDone)
		p.conn.endReads(grace)
	}()
	p.conn.run()

	if err := p.handshake(ctx, timeout); err != nil {
		return nil, err
	}
	if p.killAfter > 0 {
		go p.watchdog()
	}
	go p.watchChildren()
	return p, nil
}

func (p *Process) handshake(ctx context.Context, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var h Hello
	select {
	case h = <-p.helloCh:
	case <-p.exited:
		if p.host != nil {
			return errors.New("harness: the host's connection ended before its hello")
		}
		return fmt.Errorf("harness exited before its hello (%s)%s", p.ExitStatus(), p.stdio.lastLines())
	case <-timer.C:
		p.kill("no hello within " + timeout.String())
		<-p.exited
		if p.host != nil {
			return fmt.Errorf("harness: the host sent no hello within %s", timeout)
		}
		raise := ""
		if s := p.cfg.HandshakeTimeoutSetting; s != "" {
			raise = "; " + s + " raises this bound"
		}
		return fmt.Errorf("harness sent no hello within %s%s%s", timeout, raise, p.stdio.lastLines())
	case <-ctx.Done():
		p.kill("handshake canceled")
		<-p.exited
		return context.Cause(ctx)
	}
	w := Welcome{Proto: ProtocolVersion, Engine: p.cfg.EngineVersion, Bundle: p.cfg.Bundle}
	var reject *Reject
	switch {
	case p.host != nil && p.host.refuse != nil:
		// The engine cannot serve this host at all, and says why.
		reject = p.host.refuse
	case h.Proto != ProtocolVersion:
		reject = &Reject{RejectProto, fmt.Sprintf("protocol %d, engine speaks %d", h.Proto, ProtocolVersion)}
	case h.Harness.Kind != p.cfg.Kind:
		reject = &Reject{RejectHarness, fmt.Sprintf("harness kind %q, want %q", h.Harness.Kind, p.cfg.Kind)}
	case h.Runtime != p.cfg.Runtime:
		reject = &Reject{RejectRuntime, fmt.Sprintf("runtime %q, the bundle pins %q", h.Runtime, p.cfg.Runtime)}
	case h.Bundle != p.cfg.Bundle:
		reject = &Reject{RejectBundle, fmt.Sprintf("bundle %q, want %q", h.Bundle, p.cfg.Bundle)}
	case h.Part != p.cfg.Part:
		// A harness that loaded another part's modules and plugin, or a
		// harness runtime of an earlier release, which ignores the part it
		// is given and names none, serves no run of this part.
		reject = &Reject{RejectBundle, fmt.Sprintf("the harness serves the part %q of the bundle, and the engine the part %q", h.Part, p.cfg.Part)}
	case p.host == nil && h.PID != p.pid:
		// The engine would otherwise signal a process other than the one
		// that speaks the protocol, such as a wrapper script.
		reject = &Reject{RejectPID, fmt.Sprintf("hello from pid %d, the engine spawned pid %d", h.PID, p.pid)}
	case p.host != nil && !h.Caps.Host:
		reject = &Reject{RejectHarness, "a harness that connects in host mode must offer the host capability"}
	case p.host != nil && !VersionsPair(h.Harness.Version, p.cfg.EngineVersion):
		// A host takes the SDK of the engine's release (ADR 0009).
		reject = &Reject{RejectVersion, fmt.Sprintf("the host's SDK is version %s, the engine %s; a host takes the SDK of its engine's release", h.Harness.Version, p.cfg.EngineVersion)}
	case p.cfg.ModuleState == engine.ModuleStateFresh && !h.Caps.Fresh:
		reject = &Reject{RejectHarness, "a harness spawned in fresh mode must offer the fresh capability"}
	case len(p.cfg.ProcessOnlyEnv) > 0 && !h.Caps.ProcessOnly:
		// A harness that does not hide the process-only variables, such as
		// a runtime of an earlier release, which ignores the welcome's
		// process_only_env, would show them to every invocation.
		reject = &Reject{RejectHarness, "a harness spawned with process-only environment variables must offer the process_only capability"}
	case p.host != nil && p.killAfter > 0 && h.PID != p.host.getppid():
		// In host mode the engine is the host's child: the process its
		// watchdog would signal is its parent, and the one that greets it
		// must be that process (ADR 0004 host mode item 4). The check is
		// the watchdog's: with the watchdog off the engine signals no one,
		// so a host it is not the child of (wltest's host mode, which
		// keeps the engine in the checker's process) is served.
		reject = &Reject{RejectPID, fmt.Sprintf("hello from pid %d, the engine's parent is pid %d", h.PID, p.host.getppid())}
	case p.host != nil && p.host.workdir != "" && CheckWorkdir(p.host.workdir, h.Workdir) != nil:
		// The host's working directory is where its steps run and where
		// the engine writes their args.json (ADR 0004, the shared-process
		// failure model, item 5).
		reject = CheckWorkdir(p.host.workdir, h.Workdir)
	case p.cfg.ExpectPlugin != nil && string(h.Plugin.Producer()) != string(p.cfg.ExpectPlugin):
		// The declaration the pool recorded, so that this process
		// answers the same hooks as the process it was recorded from.
		reject = &Reject{RejectPlugin, "the harness's host plugin declaration differs from the pool's"}
	case p.host != nil && p.host.check != nil:
		// The engine's own checks of the host, such as its plugin's
		// declaration.
		reject = p.host.check(h)
	}
	if reject != nil {
		w.Reject = reject
		p.conn.send(w)
		select {
		case <-p.exited:
		case <-time.After(rejectGrace):
			p.kill("rejected harness did not exit")
			<-p.exited
		}
		return &HandshakeError{Code: reject.Code, Message: reject.Message}
	}
	w.Config = &WelcomeConfig{
		ModuleState: string(p.cfg.ModuleState),
		HeartbeatMS: int(max(p.heartbeat/time.Millisecond, 1)),
		MaxMessage:  p.maxMessage,
		// A fresh process's fetch view applies them too.
		ForeignWindmillOrigins: p.cfg.ForeignWindmillOrigins,
		// Every module state: each process's invocations hide them.
		ProcessOnlyEnv: p.cfg.ProcessOnlyEnv,
	}
	if p.cfg.ModuleState != engine.ModuleStateFresh {
		// Only a warm or host-mode process intercepts; a fresh one is
		// its invocation and reaches the facade over TCP (ADR 0007).
		w.Config.Facade = p.cfg.Facade
	}
	p.mu.Lock()
	if p.state == stateHandshake {
		p.state = stateServing
	}
	p.hello = h
	if p.host != nil {
		p.pid = h.PID
		p.diag.pid.Store(int64(h.PID))
		// The host's working directory, checked above, takes each
		// invocation's args.json, as a warm process's own directory does
		// (it is the host's, so the engine never removes it). It is set
		// before the welcome goes out: the host may submit a run as soon as
		// it reads it.
		p.dir = p.host.dir
	}
	p.mu.Unlock()
	if err := p.conn.send(w); err != nil {
		p.kill("welcome not sent")
		<-p.exited
		return fmt.Errorf("harness: welcome: %w", err)
	}
	return nil
}

// handle is the reader's callback: it runs on the reader goroutine, one
// message at a time, so one invocation's Reporter is never called from two
// goroutines at once.
func (p *Process) handle(m Message) {
	if err := p.handleMessage(m); err != nil {
		p.diag.printf("protocol error, killing the harness: %v", err)
		p.mu.Lock()
		if p.readErr == nil {
			p.readErr = err
		}
		p.mu.Unlock()
		p.kill("protocol error")
	}
}

func (p *Process) handleMessage(m Message) error {
	p.mu.Lock()
	if p.state == stateHandshake {
		p.mu.Unlock()
		h, ok := m.(Hello)
		if !ok {
			return protoErr(CodeUnexpected, "%s before hello", m.Type())
		}
		select {
		case p.helloCh <- h:
			return nil
		default:
			return protoErr(CodeUnexpected, "second hello")
		}
	}
	if c, ok := m.(Child); ok {
		kill := p.onChild(c)
		p.mu.Unlock()
		killChildGroups(kill)
		return nil
	}
	if p.killReason != "" {
		// A process being killed may still deliver frames; nothing it
		// says counts any more.
		p.mu.Unlock()
		return nil
	}
	var target *invocation
	var calls []func()
	var drive bool
	var err error
	var sampled bool // a health report the pool counts arrived
	var pongTo chan *Health
	var pong *Health
	switch m := m.(type) {
	case Result:
		target, calls, drive, err = p.onResult(m)
	case Late:
		target, calls, err = p.onLate(m)
	case Log:
		target, calls = p.onLog(m)
	case Warning:
		target, calls = p.onWarning(m)
	case Ping:
		// A pong that cannot be sent means the conn is closing, which the
		// reader reports on its own.
		p.conn.send(Pong{ID: m.ID})
		sampled = p.noteHealthLocked(m.Health)
	case Pong:
		if ch, ok := p.pings[m.ID]; ok {
			delete(p.pings, m.ID)
			pongTo, pong = ch, m.Health
		}
		sampled = p.noteHealthLocked(m.Health)
	case Bye:
		p.bye = true
	case PlatformRequest:
		p.onPlatform(m)
	case ReserveRequest:
		p.onReserve(m)
	case RunRequest:
		err = p.onRun(m)
	case Drain:
		err = p.onHostDrain()
	case HostReply:
		err = p.onHostReply(m)
	case RunCancel:
		if p.host == nil {
			err = protoErr(CodeUnexpected, "run_cancel from a harness that is not in host mode")
		} else if cancel := p.runs[m.ID]; cancel != nil {
			// A run that already ended is no longer in the table; its
			// cancel crossed the run_done on the wire. A reason or a
			// canceler is what the cancellation's error names (FX-38).
			var cause error = engine.CancelCanceled
			if m.Reason != "" || m.Canceler != "" {
				cause = &engine.Cancellation{Reason: m.Reason, Canceler: m.Canceler}
			}
			cancel(cause)
		}
	default:
		err = protoErr(CodeUnexpected, "%s from a harness", m.Type())
	}
	p.mu.Unlock()
	if sampled && p.cfg.notify != nil {
		// The pool applies its recycle trigger to each report in turn.
		p.cfg.notify(p)
	}
	if pongTo != nil {
		// After the pool has applied it: Ping returns a health that the
		// pool has seen. The channel has room for it.
		pongTo <- pong
	}
	switch {
	case target == nil:
	case drive:
		// The calls end with the outcome's delivery, which exec waits for:
		// exec runs them, unless calls queued before them are running.
		if target.calls.claim(calls...) {
			target.drive <- struct{}{}
		}
	default:
		target.calls.do(calls...)
	}
	return err
}

// onResult handles a result frame. It returns the invocation and the
// Reporter calls and deliveries to queue for it once p.mu is released,
// and drive when they end with the delivery of the outcome that exec
// waits for (invocation.drive).
func (p *Process) onResult(r Result) (*invocation, []func(), bool, error) {
	inv := p.invs[r.ID]
	if inv == nil {
		return nil, nil, false, protoErr(CodeUnexpected, "result for invocation %q, which is not in flight", r.ID)
	}
	// The harness cut an escaped invocation's tail from its log.
	r.Tail = p.secrets.MaskTail(r.Tail)
	switch inv.state {
	case invPending:
		if inv.times != nil {
			inv.times.Received, inv.times.Decoded = p.conn.msgRead, p.conn.msgDecoded
		}
		out := stepOutcome(r)
		if r.Settled && p.cfg.ModuleState == engine.ModuleStateFresh {
			// WR-55: the job of a fresh process completes once the process
			// has exited and no process is left in its group, so the
			// outcome is held, and the invocation stays in flight, until
			// readerDone delivers it. A timeout or a cancellation meanwhile
			// abandons it and kills the group (exec).
			inv.held = &out
			p.holding = true
			return inv, nil, false, nil
		}
		p.inFlight--
		var calls []func()
		if inv.fixed != nil {
			calls = append(calls, inv.fixed)
		}
		if r.Settled {
			calls = append(calls, p.settleLocked(inv), func() { inv.report.Settled(engine.SettleCompleted) })
		} else {
			inv.state = invFixed
		}
		return inv, append(calls, func() { inv.outcome <- execResult{out: out} }), inv.drive != nil, nil
	case invAbandoned:
		l := lateOf(r)
		calls := []func(){func() { inv.report.Late(l) }}
		if r.Settled {
			p.abandoned--
			calls = append(calls, p.settleLocked(inv), p.notifyFunc(), func() { inv.report.Settled(engine.SettleCompleted) })
		}
		return inv, calls, false, nil
	default:
		return nil, nil, false, protoErr(CodeUnexpected, "second result for invocation %q", r.ID)
	}
}

func (p *Process) onLate(l Late) (*invocation, []func(), error) {
	late := engine.Late{Kind: engine.LateKind(l.Kind), Body: l.Body, Final: l.Settled}
	if inv := p.invs[l.ID]; inv != nil {
		if inv.state == invPending {
			return nil, nil, protoErr(CodeUnexpected, "late frame for invocation %q, which has no outcome", l.ID)
		}
		calls := []func(){func() { inv.report.Late(late) }}
		if l.Settled {
			if inv.state == invAbandoned {
				p.abandoned--
				calls = append(calls, p.notifyFunc())
			}
			calls = append(calls, p.settleLocked(inv), func() { inv.report.Settled(engine.SettleCompleted) })
		}
		return inv, calls, nil
	}
	if inv, ok := p.recent.get(l.ID); ok {
		if l.Settled {
			return nil, nil, protoErr(CodeUnexpected, "invocation %q settled twice", l.ID)
		}
		return inv, []func(){func() { inv.report.Late(late) }}, nil
	}
	p.diag.printf("dropped a late %s for unknown invocation %q", l.Kind, l.ID)
	return nil, nil, nil
}

func (p *Process) onLog(l Log) (*invocation, []func()) {
	inv := p.invs[l.ID]
	if inv != nil && inv.state == invPending {
		for _, line := range l.Lines {
			// Masked before the tail cuts the log, which could leave the
			// end of a secret no matcher knows.
			inv.tail.add(p.secrets.Mask(line))
		}
		return nil, nil
	}
	if inv == nil {
		var ok bool
		if inv, ok = p.recent.get(l.ID); !ok {
			return nil, nil
		}
	}
	late := engine.Late{Kind: engine.LateLog, Body: linesValue(l.Lines)}
	return inv, []func(){func() { inv.report.Late(late) }}
}

// onWarning hands a warning to the Reporter of the invocation it names,
// which has not settled: the harness sends warnings only for invocations in
// flight, and ahead of the frame that settles them. One for an invocation
// that is not in flight is dropped.
func (p *Process) onWarning(w Warning) (*invocation, []func()) {
	inv := p.invs[w.ID]
	if inv == nil {
		p.diag.printf("dropped a warning for invocation %q, which is not in flight: %s", w.ID, w.Message)
		return nil, nil
	}
	warning := engine.Warning{Code: w.Code, Message: w.Message, Left: w.Left, Untracked: w.Untracked}
	return inv, []func(){func() { inv.report.Warning(warning) }}
}

// onChild records a child process group an invocation announced (WR-55),
// with p.mu held, and returns the groups to kill now: the group itself
// when the process or the host's connection is ending, the invocation was
// abandoned, or it has settled (its settlement killed its children, so one
// its queued code starts afterwards dies at once, D9). One for an
// invocation the process never ran is dropped, and so is one that names
// the process itself, which its end kills, or a group that has already
// ended.
func (p *Process) onChild(c Child) []*childGroup {
	if c.PID == p.pid {
		p.diag.printf("dropped a child frame for invocation %q that names the harness itself", c.ID)
		return nil
	}
	g, ok := newChildGroup(c.PID, c.Token)
	inv := p.invs[c.ID]
	switch {
	case !ok:
		return nil
	case p.killReason != "" || p.ending:
		// The process or the host's connection is ending, its invocations
		// with it; a host's side channel may still deliver this.
		return []*childGroup{g}
	case inv == nil:
		if _, ok := p.recent.get(c.ID); ok {
			return []*childGroup{g}
		}
		p.diag.printf("dropped a child frame for invocation %q, which is not in flight", c.ID)
		return nil
	case inv.childrenKilled:
		return []*childGroup{g}
	}
	inv.children = append(inv.children, g)
	return nil
}

// takeChildren returns inv's announced child groups and marks them killed,
// with p.mu held: a group it announces afterwards is killed at once.
func takeChildren(inv *invocation) []*childGroup {
	gs := inv.children
	inv.children, inv.childrenKilled = nil, true
	return gs
}

// groupMember is one process of a process group: its pid, and when it
// started, which tells it from a later process given the same pid.
type groupMember struct {
	pid   int
	start uint64
}

// childGroup is a process group a step's child leads (a Child frame). The
// engine alone kills it: on the invocation's abandonment, at its
// settlement and when the process ends (the harness only reports it). Its
// numeric id is not enough to name it, since the kernel gives the id to
// another process once the group has ended. The harness starts the child
// with a guardian in its group, a process that does nothing, with the
// group's token in its arguments (guardArg): while it lives the id cannot be given
// to another process, so the group is the original whatever its other
// members do, and once it is the only member left the engine releases the
// group. Without a guardian the group is held with the members the engine
// last saw in it (continues).
type childGroup struct {
	pgid int
	// token is the guardian's (Child.Token), or "" for an unguarded group.
	token string
	// since is when the engine learned of the group, which sets how often
	// it is looked at (childWatchYoung).
	since time.Time
	mu    sync.Mutex
	// seen are the members the engine last saw in the group, each with its
	// start time; nil once the group is ended (end) or given up, for good.
	seen []groupMember
	// guard is the guardian, once the engine has found it among the
	// members.
	guard *groupMember
}

// guardArg is a guardian's sleep operand, its token after the point: the
// argument by which the engine knows it.
func guardArg(token string) string { return "999999999." + token }

// hasGuardArg reports whether args, a process's arguments each ending in a
// NUL, carry the guardian's token: an argument that is guardArg(token),
// the guardian's sleep operand once it runs sleep; or, with script, also
// guardArg(token) as a word of an argument, between spaces, as the
// prologue's script holds it, which every process of the prologue carries
// until it execs (guardedCommand): the guardian among them, from its fork
// until its exec, so a step's command that exits at once cannot leave the
// engine a group in which it knows no process.
func hasGuardArg(args []byte, token string, script bool) bool {
	w := []byte(guardArg(token))
	for i := 0; i < len(args); {
		j := bytes.Index(args[i:], w)
		if j < 0 {
			return false
		}
		j += i
		k := j + len(w)
		whole := (j == 0 || args[j-1] == 0) && (k == len(args) || args[k] == 0)
		word := (j == 0 || args[j-1] == 0 || args[j-1] == ' ') && (k == len(args) || args[k] == 0 || args[k] == ' ')
		if whole || script && word {
			return true
		}
		i = j + 1
	}
	return false
}

// The process operations on child groups, replaced in tests so that no
// real signal is sent: the members of groups, whether a process carries a
// group's token, whether a running process reads no arguments, and a
// group's kill.
var (
	groupMembers = groupMembersOf
	isGuard      = processHasGuard
	argsUnread   = processArgsUnread
	signalGroup  = func(pgid int) { syscall.Kill(-pgid, syscall.SIGKILL) }
)

// newChildGroup holds the group that pid leads, as the engine learns of it,
// right after the child started, with the members it has then and the
// guardian's token, if any. ok is false when it has no member: there is
// nothing to own.
//
// A listing is not taken at one instant: it lists the processes that exist
// as it starts and reads each in turn, and the prologue can run its course
// meanwhile, the leader exiting before it is read and the guardian forked
// after the listing started, so that it shows neither. An empty listing is
// taken again: once the first has ended without the leader, the step's
// command has run, so the guardian, forked before it, is in the second.
func newChildGroup(pid int, token string) (g *childGroup, ok bool) {
	g = &childGroup{pgid: pid, token: token, since: time.Now()}
	now := groupMembers([]int{pid})[pid]
	if len(now) == 0 {
		now = groupMembers([]int{pid})[pid]
	}
	if len(now) == 0 {
		return nil, false
	}
	g.seen = now
	g.findGuard(now)
	return g, true
}

// findGuard looks for the guardian among now, with g.mu held or g not yet
// shared, until it is found: a process of the group whose arguments carry
// the token (hasGuardArg). The group's leader carries the prologue's
// script too until it execs the step's command, so only the guardian's
// sleep operand makes the leader a guardian, never the script. The
// prologue's subshell may be found first, and exits: a later look finds
// the guardian then (continues).
func (g *childGroup) findGuard(now []groupMember) {
	if g.token == "" || g.guard != nil {
		return
	}
	for _, m := range now {
		if isGuard(m.pid, g.token, m.pid != g.pgid) {
			g.guard = &m
			return
		}
	}
}

// verdict is what a look at its members tells of a child group
// (continues).
type verdict int

const (
	// lost: the group is not the step's any more, as far as the engine
	// can tell, and is given up for good.
	lost verdict = iota
	// held: it is the step's group.
	held
	// alone: it is the step's group, with only its guardian left, so
	// nothing of the step is left in it.
	alone
	// undecided: the look could not tell, since a member's arguments read
	// empty while it runs, as they do while it execs, and it may be the
	// guardian in its exec of sleep. The group is kept as it was, and
	// looked at again.
	undecided
)

// continues tells whether the group of g's id is still the group the
// step's child started, given its members now, and if so remembers them.
//
//   - While the guardian is among them (found by its token, then known by
//     its pid and start time), it is: the group's id cannot be given to a
//     new process while the group has a member, and the guardian, which
//     the harness started in the group, has been one throughout. A group
//     that took the id after the original ended has no process with the
//     token.
//   - Without a guardian (none was started, or it was killed), it is when
//     one of the members the engine last saw is still among them, the same
//     process: a group that kept one member throughout is the same group,
//     and a replacement shares no member with it. When none is left, which
//     a group whose members all came and went between two looks shares
//     with a replacement, the group is given up for good: it is left
//     running rather than risk killing another owner's processes; unless
//     the group was started with a guardian and a member other than its
//     leader reads no arguments while it runs (argsUnread): the look is
//     undecided then, and the group is left as it was.
func (g *childGroup) continues(now []groupMember) verdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.continuesLocked(now)
}

// continuesLocked is continues with g.mu held.
func (g *childGroup) continuesLocked(now []groupMember) verdict {
	if g.seen == nil {
		return lost
	}
	if g.guard != nil && !slices.Contains(now, *g.guard) {
		// It ended: the guardian killed, or a copy of the prologue that
		// carried the token and exited. Another may carry it still.
		g.guard = nil
	}
	g.findGuard(now)
	if g.guard != nil {
		g.seen = now
		if len(now) == 1 {
			return alone
		}
		return held
	}
	for _, m := range now {
		if slices.Contains(g.seen, m) {
			g.seen = now
			return held
		}
	}
	if g.token != "" && slices.ContainsFunc(now, func(m groupMember) bool { return m.pid != g.pgid && argsUnread(m.pid) }) {
		return undecided
	}
	g.seen = nil
	return lost
}

// look returns what continues tells of each of gs, from one listing of the
// groups' members.
func look(gs []*childGroup) []verdict {
	if len(gs) == 0 {
		return nil
	}
	ids := make([]int, len(gs))
	for i, g := range gs {
		ids[i] = g.pgid
	}
	members := groupMembers(ids)
	out := make([]verdict, len(gs))
	for i, g := range gs {
		out[i] = g.continues(members[g.pgid])
	}
	return out
}

// How long end looks again at a group a look left undecided, at most:
// endTries times, endRetry apart, while the member that read no arguments
// finishes its exec.
var (
	endTries = 40
	endRetry = 5 * time.Millisecond
)

// end is the one kill of g's group, by whichever path comes first: a
// cancellation, a settlement or the process's end (killChildGroups), or
// the release of a group with only its guardian left (lookAtChildren). With
// g.mu held, it looks at the group's members afresh and kills the group
// with SIGKILL only when its id can name a group (validGroupID), it is
// still the group the step's child started (continues) and, for a release,
// only its guardian is left. A look left undecided is taken again, a few
// milliseconds later, for a while (endTries); a group still undecided
// then is given up. A group it kills is ended for good, so that
// no other path of the engine, holding a look from before the kill,
// signals its id again (g.mu orders those paths): the kill ends the
// guardian that kept the id reserved. The kill follows a fresh look at
// once: as long as a member that look saw is still alive, the id still
// names the same group. The members it killed go to the reaper,
// which reaps those the engine is the parent of as they exit (reapLater).
// ended reports whether the group is ended or given up.
func (g *childGroup) end(release bool) (ended bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen == nil || !validGroupID(g.pgid) {
		return true
	}
	var now []groupMember
	v := undecided
	for try := 0; v == undecided && try < endTries; try++ {
		if try > 0 {
			time.Sleep(endRetry)
		}
		now = groupMembers([]int{g.pgid})[g.pgid]
		v = g.continuesLocked(now)
	}
	switch {
	case v == lost || v == undecided:
		g.seen, g.guard = nil, nil
		return true
	case release && v != alone:
		return false
	}
	signalGroup(g.pgid)
	g.seen, g.guard = nil, nil
	reapLater(g.pgid, 0, now)
	return true
}

// reapAdopted reaps the members of g, a group the engine still holds, that
// it saw at two looks running, prev and its last, and that have exited
// since with the engine as their parent: a descendant a member left, which
// the engine adopted, does not stay a zombie in the group until the group
// ends (reapMember).
func (g *childGroup) reapAdopted(prev []groupMember) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.seen {
		if slices.Contains(prev, m) {
			reapMember(g.pgid, m)
		}
	}
}

// killChildGroups kills each group, as the worker kills a job's group on a
// timeout or a cancellation (WR-55, WR-37), while it is still the group the
// step's child started (end).
func killChildGroups(gs []*childGroup) {
	for _, g := range gs {
		g.end(false)
	}
}

// How often the engine looks at the child groups it holds
// (retireChildren): every childWatchYoung during a group's first
// childYoung, when a child that starts something and exits is most likely
// to turn its group's members over, and every childWatch after that.
var (
	childWatchYoung = 50 * time.Millisecond
	childYoung      = time.Second
	childWatch      = 250 * time.Millisecond
)

// watchChildren keeps the child groups the engine holds up to date until
// the process's life ends: each look renews a group's members, so that a
// group that outlives its leader stays owned through its members'
// turnover, and retires a group that ended or was given up.
func (p *Process) watchChildren() {
	t := time.NewTicker(childWatchYoung)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-p.life.Done():
			return
		case now := <-t.C:
			all := now.Sub(last) >= childWatch
			if all {
				last = now
			}
			p.lookAtChildren(func(g *childGroup) bool { return all || now.Sub(g.since) < childYoung })
		}
	}
}

// retireChildren looks at every child group the engine holds and drops
// those that no longer continue: they ended, or none of the members it
// last saw is left (continues); such a group is never signalled. It also
// releases a group whose guardian is its only member: it kills the
// guardian through end, which looks again under the group's lock, so a
// look that a cancellation's kill of the same group overtook signals
// nothing, and then drops the group.
func (p *Process) retireChildren() { p.lookAtChildren(func(*childGroup) bool { return true }) }

// lookAtChildren is retireChildren for the groups due says to look at.
func (p *Process) lookAtChildren(due func(*childGroup) bool) {
	p.mu.Lock()
	var gs []*childGroup
	for _, inv := range p.invs {
		for _, g := range inv.children {
			if due(g) {
				gs = append(gs, g)
			}
		}
	}
	p.mu.Unlock()
	// The reaper's pass rides on the watcher's looks too, so a group the
	// watcher released is reaped at its next look.
	defer reapPass()
	prev := make([][]groupMember, len(gs))
	for i, g := range gs {
		g.mu.Lock()
		prev[i] = g.seen
		g.mu.Unlock()
	}
	gone := map[*childGroup]bool{}
	for i, v := range look(gs) {
		g := gs[i]
		switch {
		case v == lost:
			gone[g] = true
		case v == alone && g.end(true):
			gone[g] = true
		case v == held:
			g.reapAdopted(prev[i])
		}
	}
	if len(gone) == 0 {
		return
	}
	p.mu.Lock()
	for _, inv := range p.invs {
		inv.children = slices.DeleteFunc(inv.children, func(g *childGroup) bool { return gone[g] })
	}
	p.mu.Unlock()
}

// settleLocked moves inv from the in-flight table to the recent ones,
// which keep receiving late output of work it left running, and returns
// the call that kills its children's groups: its settlement is the D9
// fence's, and the engine kills what the harness reported left behind
// (WR-55), which the caller queues before the Reporter hears Settled.
//
// The recent table keeps only what late output needs: inv's id, its
// Reporter, and its call queue, which late output joins behind the calls
// queued before it. The rest of inv, such as a pool's release of its slot
// (fixed), which closes over the whole invocation that the pool's caller
// passed, its arguments among them, becomes garbage once those calls have
// run and Execute has returned, however long the table keeps the entry.
func (p *Process) settleLocked(inv *invocation) func() {
	delete(p.invs, inv.id)
	kill := takeChildren(inv)
	p.recent.add(inv.id, &invocation{id: inv.id, report: inv.report, calls: inv.calls})
	return func() { killChildGroups(kill) }
}

func (p *Process) notifyFunc() func() {
	return func() {
		if p.cfg.notify != nil {
			p.cfg.notify(p)
		}
	}
}

// readerDone runs on the reader goroutine when it stops: at the end of the
// stream, on a read or protocol error, or when the socket is closed. It
// waits for the process to exit and then fails what is still in flight.
func (p *Process) readerDone(err error) {
	// Nothing new is dispatched from here on: the process is ending, even
	// if its exit takes a moment to observe.
	p.mu.Lock()
	p.ending = true
	p.mu.Unlock()
	if p.host != nil {
		p.hostDone(err)
		return
	}
	if err != nil && !endOfStream(err) && !errors.Is(err, os.ErrDeadlineExceeded) {
		p.mu.Lock()
		if p.readErr == nil {
			p.readErr = err
		}
		dying := p.killReason != ""
		p.mu.Unlock()
		if !dying && IsProtocolError(err, "") {
			p.diag.printf("protocol error, killing the harness: %v", err)
		}
		p.kill("connection failed")
	}
	p.mu.Lock()
	wait := p.endWait
	p.mu.Unlock()
	select {
	case <-p.waitDone:
	case <-time.After(wait):
		// The stream ended but the process lives on: it can no longer be
		// spoken to, so it is ended. Only the process is killed: what it
		// left in its group is waited for, or killed, as after any exit.
		p.killAlone(fmt.Sprintf("no exit within %s of the end of its connection", wait))
		<-p.waitDone
	}
	p.mu.Lock()
	landed := killLanded(p.aloneKilled, p.status)
	reason := p.killReason
	p.mu.Unlock()
	if landed {
		// The kill ended the process, so the job has failed: what the
		// process left in its group is killed too, as by any kill of the
		// job.
		p.kill(reason)
	}
	p.conn.close()
	// settle settles the invocations still in flight, once: as the job's
	// group is done with, or as soon as a landed kill's deadline passes.
	var once sync.Once
	// taken are the invocations the settlement took, in their states then:
	// those still pending got its outcome, as exec found them no longer in
	// flight.
	var taken map[string]*invocation
	settle := func(drained bool) {
		once.Do(func() {
			status := p.endInvocations()
			p.mu.Lock()
			// The process's end was the engine's doing when the connection
			// failed, a kill of its group was requested, or the kill of the
			// process alone is what ended it (killLanded).
			drained = drained && !landed
			clean := p.readErr == nil && !p.groupKilled && !landed
			if !drained {
				// A held result is released only when the job's group emptied by
				// itself: a kill or a failed connection before that fails the job,
				// although its script returned (WR-55).
				for _, inv := range p.invs {
					if inv.held != nil {
						inv.held, inv.heldKilled = nil, true
					}
				}
			}
			p.mu.Unlock()
			// A process that dies fails its in-flight invocations as escaped, with
			// its real exit code or the signal that ended it (ADR 0004, WR-4). A
			// fresh process is its invocation's job process: when it exits 0
			// before a result, over a connection that never failed, the job's
			// result is empty (WR-19, WR-V2), as after process.exit(0). One whose
			// result was held for its group, which was killed, ended by SIGKILL,
			// whatever the harness itself exited with.
			taken = p.failInvocations(func(inv *invocation) execResult {
				if inv.heldKilled {
					return execResult{out: engine.StepOutcome{Kind: engine.OutcomeEscaped, Tail: inv.tail.String(), ExitCode: -1, Signal: "SIGKILL"}}
				}
				if p.cfg.ModuleState == engine.ModuleStateFresh && clean && status.Signal == "" && status.Code == 0 {
					return execResult{out: engine.StepOutcome{Kind: engine.OutcomeEmpty}}
				}
				return execResult{out: engine.StepOutcome{
					Kind:     engine.OutcomeEscaped,
					Tail:     inv.tail.String(),
					ExitCode: status.Code,
					Signal:   status.Signal,
				}}
			})
		})
	}
	drained := false
	if p.cfg.ModuleState == engine.ModuleStateFresh {
		// After a landed kill the job's outcome is decided, so it is
		// settled at most the same bound later, whatever is left in its
		// group; the group is still waited for and reaped as before.
		var until time.Time
		var early func() (bool, func() bool)
		if landed {
			until = time.Now().Add(wait)
			early = func() (bool, func() bool) {
				settle(false)
				return pendingCallers(taken)
			}
		}
		drained = p.awaitGroup(until, early)
	} else {
		p.endGroup()
	}
	settle(drained)
	p.closeStdio()
	os.RemoveAll(p.dir)
	p.finishExit()
}

// groupPoll is how often awaitGroup looks at a process group.
const groupPoll = 20 * time.Millisecond

// awaitGroup waits, once a fresh process has exited, until no process is
// left in its process group, while one of its invocations still waits for
// an outcome (WR-55), and reports whether the group drained by itself: it
// was seen empty with no kill requested and the connection intact, so a
// held result stands. Windmill's worker reaps the job's process and then
// waits for every member of its group that is its own child; as PID 1 of
// its container, that is every orphan left in the group, so a background
// child the step started holds the job open until it exits, whether the
// script returned or failed. The engine is not those orphans' parent, so
// it looks at the group with signal 0 until none is left; when it is their
// parent after all (PID 1, or a subreaper), it reaps them, as the worker
// does, or they would stay in the group as zombies. A child that started a
// session of its own is in no group of the engine's and is not waited for.
// A timeout or a cancellation meanwhile abandons the invocation and kills
// the group (exec), and any other kill (Kill, a pool's close, a protocol
// failure) kills it too, which ends the wait undrained. With until set,
// once the exit bound's kill has ended the process (readerDone), it calls
// early at until, which settles the job with that kill's outcome and
// reports whether an invocation was still pending then, and how to tell
// that its caller no longer waits (pendingCallers). If none was, a
// cancellation or a timeout had abandoned it, and the wait ends there, as
// it does once nothing waits. Otherwise the wait goes on, and the group's
// members are reaped, for as long as that caller would still have waited
// for the outcome: until its context ends, whether by a cancellation, a
// timeout or the caller's own release of it, or for good if it cannot.
// When it ends so, with members still in the group at the last look, the
// group is killed as exec kills it when a fresh invocation's context ends
// while it waits, and the wait ends there; whatever the group leaves
// afterwards is not waited for.
func (p *Process) awaitGroup(until time.Time, early func() (bool, func() bool)) (drained bool) {
	settled := false
	var gone func() bool
	for {
		p.mu.Lock()
		waiting := false
		for _, inv := range p.invs {
			waiting = waiting || inv.state == invPending
		}
		p.mu.Unlock()
		// Each member by its own pid (reapMember), never the group's id: a
		// process that took the process's own pid is no orphan of its.
		for _, m := range groupMembers([]int{p.pid})[p.pid] {
			if m.pid != p.pid {
				reapMember(p.pid, m)
			}
		}
		empty := !groupAlive(p.pid)
		// A kill of the group is recorded before it signals, so one that
		// emptied the group is seen here.
		p.mu.Lock()
		forced := p.groupKilled || p.readErr != nil
		p.mu.Unlock()
		if empty {
			p.groupGone.Store(true)
			return !forced
		}
		if !settled && !until.IsZero() && time.Now().After(until) {
			if f := settleSeen.Load(); f != nil {
				(*f)(p)
			}
			pending, g := early()
			if !pending {
				return false
			}
			settled, gone = true, g
		}
		if settled && gone != nil && gone() {
			// The kill that came first has recorded its reason already
			// (killReason): the bound's, or one before it, such as a
			// concurrent Kill. So this reason is not recorded.
			p.kill("invocation: its caller stopped waiting")
			return false
		}
		if !waiting && !settled {
			return false
		}
		time.Sleep(groupPoll)
	}
}

// endGroup ends what a warm process left in its process group, once the
// process has exited: what its steps' synchronous child calls started,
// which the steps' own groups do not hold (ADR 0004, failure model item
// 7). The process's steps can run no more, so nothing of them may run on
// (D9, WR-55).
func (p *Process) endGroup() {
	if p.group && !p.groupGone.Load() && groupAlive(p.pid) {
		members := groupMembers([]int{p.pid})[p.pid]
		syscall.Kill(-p.pid, syscall.SIGKILL)
		// What it killed is reaped when the engine is its parent, the
		// process itself excepted: its exec.Cmd waits for it.
		reapLater(p.pid, p.pid, members)
	}
	p.groupGone.Store(true)
}

// groupAlive reports whether a process is left in the process group pgid.
// A member the engine may not signal is still a member.
func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || err == syscall.EPERM
}

// endInvocations marks the process exited and returns its exit status.
// What was in flight stays in p.invs for failInvocations.
func (p *Process) endInvocations() ExitStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state = stateExited
	for id, ch := range p.pings {
		close(ch)
		delete(p.pings, id)
	}
	return p.status
}

// failInvocations settles every invocation still in the table with the
// process (SettleProcessExited), kills the child groups they announced,
// and gives each pending one the outcome that result builds, in id order; a pending one with a held result
// (WR-55) gets that result instead, settled completed. It runs after
// endInvocations, and tells the pool of the exit before it queues any
// Reporter call.
//
// It returns the invocations it took, in their states then.
func (p *Process) failInvocations(result func(*invocation) execResult) map[string]*invocation {
	p.mu.Lock()
	invs := p.invs
	p.invs = map[string]*invocation{}
	p.recent = recentInvocations{limit: p.recent.limit}
	p.inFlight, p.abandoned = 0, 0
	var kill []*childGroup
	for _, inv := range invs {
		kill = append(kill, takeChildren(inv)...)
	}
	p.mu.Unlock()
	// The invocations end with the process or the connection, so their
	// children's groups do too, whatever the harness's event loop could
	// still do (WR-55).
	killChildGroups(kill)
	// The pool drops the process before any Reporter hears
	// Settled(process_exited), as it applies its taint rules before an
	// abandoned invocation's Settled(completed).
	p.notifyFunc()()
	ids := make([]string, 0, len(invs))
	for id := range invs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		inv := invs[id]
		var calls []func()
		if inv.state == invPending && inv.fixed != nil {
			calls = append(calls, inv.fixed)
		}
		// A held result settled its invocation; its delivery waited only
		// for the process group (WR-55).
		settle := engine.SettleProcessExited
		if inv.state == invPending && inv.held != nil {
			settle = engine.SettleCompleted
		}
		calls = append(calls, func() { inv.report.Settled(settle) })
		if inv.state == invPending {
			r := result(inv)
			if inv.held != nil {
				r = execResult{out: *inv.held}
			}
			calls = append(calls, func() { inv.outcome <- r })
		}
		inv.calls.do(calls...)
	}
	return invs
}

// finishExit ends the process's life: its runs and platform handlers see
// their context end, and Done closes. The pool heard of the exit in
// failInvocations.
func (p *Process) finishExit() {
	p.endLife(errUnavailable)
	close(p.exited)
}

// dispatch is how far exec got with an invocation.
type dispatch int

const (
	// notDispatched: the invocation never reached the harness; nothing
	// settled it yet.
	notDispatched dispatch = iota
	// completed: an outcome was returned.
	completed
	// abandoned: ctx ended after dispatch.
	abandoned
)

var errUnavailable = errors.New("harness: process is not serving")

// Execute runs inv on this process, with the settlement contract of
// engine.StepExecutor. The run's data that ctx carries (RunData) goes with
// the invoke to a process with a host plugin.
func (p *Process) Execute(ctx context.Context, inv engine.Invocation) (engine.StepOutcome, error) {
	if inv.Report == nil {
		inv.Report = engine.NopReporter{}
	}
	out, d, err := p.exec(ctx, inv, nil)
	if d == notDispatched {
		inv.Report.Settled(engine.SettleNotStarted)
	}
	return out, err
}

// onPlatform hands a platform request to the handler, on the reader and in
// frame order, and answers it on a goroutine of its own, so a slow facade
// never stalls the reader. It runs with p.mu held. A handler that panics or
// answers with a status no Response can carry gets a 502 in its place: one
// bad answer must not end the harness and every invocation in it.
func (p *Process) onPlatform(req PlatformRequest) {
	serve := platformAccept(p.cfg.Platform, req)
	go func() {
		rep := platformAnswer(p.life, serve, req)
		if err := p.conn.send(rep); err != nil && !errors.Is(err, net.ErrClosed) {
			p.diag.printf("platform reply %q not sent: %v", req.ID, err)
		}
	}()
}

// onReserve answers a step's wl.reserve from its invocation's budget. It
// runs on the reader with p.mu held, in frame order, and sends the reply
// on a goroutine of its own, as onPlatform does. A reservation of an
// invocation that is no longer in flight, or whose run has no budget, is
// refused.
func (p *Process) onReserve(m ReserveRequest) {
	rep := ReserveReply{ID: m.ID}
	switch e := p.invs[m.Inv]; {
	case e == nil:
		rep.Refused = fmt.Sprintf("windmill-lite: wl.reserve(%d): the invocation is not in flight", m.Bytes)
	case e.budget == nil:
		rep.Refused = fmt.Sprintf("windmill-lite: wl.reserve(%d): the run has no byte budget", m.Bytes)
	default:
		if err := e.budget.Reserve(m.Bytes); err != nil {
			rep.Refused = err.Error()
		}
	}
	go func() {
		if err := p.conn.send(rep); err != nil && !errors.Is(err, net.ErrClosed) {
			p.diag.printf("reserve reply %q not sent: %v", m.ID, err)
		}
	}()
}

func platformText(req PlatformRequest, status int, msg string) PlatformReply {
	return PlatformReply{ID: req.ID, Status: status, Headers: map[string]string{"content-type": "text/plain"}, Body: []byte(msg)}
}

// platformAccept runs the handler's first part; what it returns answers
// the request.
func platformAccept(h PlatformHandler, req PlatformRequest) (serve func(context.Context) PlatformReply) {
	if h == nil {
		return func(context.Context) PlatformReply {
			return platformText(req, 501, "windmill-lite: this engine serves no platform calls")
		}
	}
	defer func() {
		if r := recover(); r != nil {
			serve = func(context.Context) PlatformReply {
				return platformText(req, 502, fmt.Sprintf("windmill-lite: the platform handler failed: %v", r))
			}
		}
	}()
	if serve = h(req); serve == nil {
		return func(context.Context) PlatformReply {
			return platformText(req, 502, "windmill-lite: the platform handler gave no answer")
		}
	}
	return serve
}

func platformAnswer(ctx context.Context, serve func(context.Context) PlatformReply, req PlatformRequest) (rep PlatformReply) {
	text := func(status int, msg string) PlatformReply { return platformText(req, status, msg) }
	defer func() {
		if r := recover(); r != nil {
			rep = text(502, fmt.Sprintf("windmill-lite: the platform handler failed: %v", r))
		}
	}()
	rep = serve(ctx)
	rep.ID = req.ID
	if !finalStatus(rep.Status) {
		return text(502, fmt.Sprintf("windmill-lite: the platform handler answered status %d", rep.Status))
	}
	return rep
}

// exec runs inv. fixed, if not nil, is called once the engine stops waiting
// for the invocation (see invocation.fixed), but never for one that was
// not dispatched.
func (p *Process) exec(ctx context.Context, inv engine.Invocation, fixed func()) (engine.StepOutcome, dispatch, error) {
	var times *InvocationTimes
	if timesHook.Load() != nil {
		times = &InvocationTimes{ID: inv.ID, Start: time.Now()}
	}
	if err := checkInvocation(inv, p.Hello().Caps, p.cfg.ModuleState, p.cfg.Facade); err != nil {
		return engine.StepOutcome{}, notDispatched, err
	}
	if len(inv.Around) > 0 && p.Hello().Plugin.IsZero() {
		// The wrappers are the plugin's: a harness without one cannot run
		// the step inside them.
		return engine.StepOutcome{}, notDispatched, fmt.Errorf("harness: invocation %q: around wrappers %v, and the harness loaded no host plugin", inv.ID, inv.Around)
	}
	// The script receives, and args.json holds, the arguments without the
	// worker's internal keys (WR-5).
	args := scriptArgs(inv.Args)
	env := inv.Env
	if p.host != nil && p.cfg.Facade != "" {
		// A host was not spawned with the base environment, so the
		// invocation carries the facade's origin as BASE_URL, which the
		// worker sets last (WA-2), before any step module loads (WA-1).
		env = maps.Clone(env)
		if env == nil {
			env = map[string]string{}
		}
		env["BASE_URL"] = p.cfg.Facade
	}
	// The run's data, which ctx carries (RunData): only the host plugin
	// reads it.
	var rd runDataSend
	if !p.Hello().Plugin.IsZero() {
		rd = RunDataOf(ctx).take(p)
	}
	payload, err := Encode(Invoke{
		ID:        inv.ID,
		Run:       inv.Run,
		Site:      inv.Site.String(),
		Script:    inv.Script,
		Entry:     inv.Entry,
		Args:      args,
		Env:       env,
		Boundary:  string(inv.Boundary),
		Around:    inv.Around,
		Budget:    inv.Budget != nil,
		RunDataID: rd.id,
		RunData:   rd.data,
	})
	if err != nil {
		return engine.StepOutcome{}, notDispatched, fmt.Errorf("harness: invoke %q: %w", inv.ID, err)
	}
	if ctx.Err() != nil {
		return engine.StepOutcome{}, notDispatched, context.Cause(ctx)
	}
	if times != nil {
		times.Encoded = time.Now()
	}
	if err := p.writeArgs(args); err != nil {
		return engine.StepOutcome{}, notDispatched, fmt.Errorf("harness: invoke %q: %w", inv.ID, err)
	}
	if times != nil {
		times.ArgsWritten = time.Now()
	}
	e := &invocation{id: inv.ID, run: inv.Run, report: inv.Report, budget: inv.Budget, outcome: make(chan execResult, 1), calls: new(serial), drive: make(chan struct{}, 1), fixed: fixed, times: times}
	fresh := p.cfg.ModuleState == engine.ModuleStateFresh
	if fresh {
		// Asked for before p.mu is taken: a caller's context may call
		// back into the process from Done (Load, for one).
		e.ctxDone = ctx.Done()
	}
	p.mu.Lock()
	if p.state != stateServing || p.killReason != "" || p.ending {
		p.mu.Unlock()
		return engine.StepOutcome{}, notDispatched, errUnavailable
	}
	if _, dup := p.invs[inv.ID]; dup {
		p.mu.Unlock()
		return engine.StepOutcome{}, notDispatched, fmt.Errorf("harness: invocation %q is already in flight", inv.ID)
	}
	if fresh && p.served {
		p.mu.Unlock()
		return engine.StepOutcome{}, notDispatched, fmt.Errorf("harness: invocation %q: a fresh process serves one invocation", inv.ID)
	}
	// The invoke is queued here, in dispatch order, and written below, once
	// p.mu is released, by this goroutine when the writer is idle.
	if err := p.conn.queuePlaced(payload, inv.ID, rd.placedFunc()); err != nil {
		p.mu.Unlock()
		if errors.Is(err, net.ErrClosed) {
			return engine.StepOutcome{}, notDispatched, errUnavailable
		}
		return engine.StepOutcome{}, notDispatched, fmt.Errorf("harness: invoke %q: %w", inv.ID, err)
	}
	if times != nil {
		times.Queued = time.Now()
	}
	p.invs[inv.ID] = e
	p.served = p.served || fresh
	p.inFlight++
	newScript := false
	if _, seen := p.scripts[inv.Script]; p.cfg.countScripts && !seen {
		// Counted in dispatch order, as the invokes are queued.
		if p.scripts == nil {
			p.scripts = map[string]struct{}{}
		}
		p.scripts[inv.Script] = struct{}{}
		newScript = true
	}
	p.mu.Unlock()
	p.conn.flush()
	if newScript && p.cfg.notify != nil {
		p.cfg.notify(p)
	}

	select {
	case r := <-e.outcome:
		reportTimes(times, r.err)
		return r.out, completed, r.err
	case <-e.drive:
		r := e.drain()
		reportTimes(times, r.err)
		return r.out, completed, r.err
	case <-ctx.Done():
	}
	p.mu.Lock()
	if e.state != invPending || p.invs[inv.ID] != e {
		// The outcome won the race: it is in the channel or on its way,
		// or its calls are handed to this goroutine.
		p.mu.Unlock()
		var r execResult
		select {
		case r = <-e.outcome:
		case <-e.drive:
			r = e.drain()
		}
		reportTimes(times, r.err)
		return r.out, completed, r.err
	}
	e.state = invAbandoned
	p.inFlight--
	p.abandoned++
	reason := engine.CancelReasonOf(ctx)
	// The slot is freed and the pool hears of the abandonment first in the
	// invocation's calls, queued before the reader can see how the call
	// ended, so they come before its late output and Settled however soon
	// those arrive. Execute returns once they have run.
	freed := make(chan struct{})
	e.calls.do(func() {
		if fixed != nil {
			fixed()
		}
	}, p.notifyFunc(), func() { close(freed) })
	var kill []*childGroup
	if !fresh {
		p.conn.send(Cancel{ID: inv.ID, Reason: string(reason)})
		// Windmill kills the job's process group on a timeout or a
		// cancellation (WR-55, WR-37). The engine kills the groups the
		// invocation announced itself, since the harness's event loop,
		// which also revokes them on the cancel, may be blocked; its call
		// goes on (D2).
		kill = takeChildren(e)
	}
	p.mu.Unlock()
	killChildGroups(kill)
	if fresh {
		// A fresh process is the invocation: Windmill kills the job's
		// process at once on timeout or cancellation (WR-37), so it settles
		// with the process, never late.
		p.kill("invocation " + string(reason))
	}
	<-freed
	return engine.StepOutcome{}, abandoned, context.Cause(ctx)
}

// drain runs the invocation's calls that the reader handed to exec (drive),
// in order and outside p.mu, until one of them has delivered the outcome,
// and returns it. Calls queued behind them meanwhile, such as an unsettled
// invocation's late output, go on on a goroutine of their own, so exec
// returns when it would have.
func (e *invocation) drain() execResult {
	e.calls.runUntil(func() bool { return len(e.outcome) > 0 })
	return <-e.outcome
}

// reportTimes hands an invocation's readings to the times hook, once its
// outcome has reached exec: for an outcome the harness reported, not for
// one that a lost host or connection made (err).
func reportTimes(t *InvocationTimes, err error) {
	if t == nil || err != nil || t.Received.IsZero() {
		return
	}
	if f := timesHook.Load(); f != nil {
		t.Done = time.Now()
		(*f)(*t)
	}
}

var entryName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// checkInvocation refuses invocations this harness cannot run. They never
// reach it. One must run in the process's module state. A native one
// needs a harness that offers the native boundary and a facade origin,
// which a native step reads as BASE_URL and BASE_INTERNAL_URL (WR-45).
func checkInvocation(inv engine.Invocation, caps Caps, mode engine.ModuleState, facade string) error {
	switch {
	case inv.ID == "":
		return errors.New("harness: invocation without an id")
	case inv.Args.IsZero():
		return fmt.Errorf("harness: invocation %q has no arguments", inv.ID)
	case !entryName.MatchString(inv.Entry):
		return fmt.Errorf("harness: invocation %q: entrypoint %q is not a valid name", inv.ID, inv.Entry)
	case inv.ModuleState != "" && inv.ModuleState != mode:
		return fmt.Errorf("harness: invocation %q runs in module state %q, the process in %q", inv.ID, inv.ModuleState, mode)
	}
	switch inv.Boundary {
	case engine.BoundaryBun, "":
	case engine.BoundaryNative:
		if !caps.Native {
			return fmt.Errorf("harness: invocation %q: the harness has no native boundary (milestone C3n)", inv.ID)
		}
		if facade == "" {
			return fmt.Errorf("harness: invocation %q: the native boundary needs the platform facade's origin, its BASE_URL and BASE_INTERNAL_URL (WR-45), and the process has none", inv.ID)
		}
	default:
		return fmt.Errorf("harness: invocation %q: unknown boundary %q", inv.ID, inv.Boundary)
	}
	return nil
}

// Ping asks the harness for its health and waits for the pong.
func (p *Process) Ping(ctx context.Context) (*Health, error) {
	p.mu.Lock()
	if p.state != stateServing && p.state != stateDraining {
		p.mu.Unlock()
		return nil, errUnavailable
	}
	p.pingSeq++
	id := fmt.Sprintf("e%d", p.pingSeq)
	ch := make(chan *Health, 1)
	p.pings[id] = ch
	err := p.conn.send(Ping{ID: id})
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case h, ok := <-ch:
		if !ok {
			return nil, errUnavailable
		}
		return h, nil
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pings, id)
		p.mu.Unlock()
		return nil, context.Cause(ctx)
	}
}

// Drain sends drain and waits for the harness to say bye and exit. When
// ctx ends first the process is killed. Invocations still in flight end
// with the process.
func (p *Process) Drain(ctx context.Context) error {
	p.mu.Lock()
	if p.state == stateServing {
		p.state = stateDraining
		p.conn.send(Drain{})
	}
	p.mu.Unlock()
	select {
	case <-p.exited:
		return nil
	case <-ctx.Done():
		p.kill("drain timed out")
		<-p.exited
		return context.Cause(ctx)
	}
}

// Kill ends the process with SIGKILL.
func (p *Process) Kill() { p.kill("killed by the engine") }

// kill sends SIGKILL through the process handle. The handle is pinned to
// the process the engine spawned: on Linux it is a pidfd, and elsewhere Go
// does not signal a child it has already reaped, so a reused pid is never
// hit. The handshake checked that this process is the one speaking the
// protocol.
//
// In host mode the engine signals the host only from its watchdog
// (killHost); kill then only ends the connection, which ends the engine's
// side of it.
func (p *Process) kill(reason string) { p.end(reason, true) }

// killAlone sends SIGKILL to the process alone, through its handle, as
// kill does, and not to its group.
func (p *Process) killAlone(reason string) { p.end(reason, false) }

// pendingCallers reports whether any of taken was still pending when the
// settlement took it, and a function that reports whether all of their
// callers' contexts have ended; the function is nil when one of them
// cannot end.
func pendingCallers(taken map[string]*invocation) (bool, func() bool) {
	pending := false
	var dones []<-chan struct{}
	for _, inv := range taken {
		if inv.state != invPending {
			continue
		}
		if inv.ctxDone == nil {
			return true, nil
		}
		pending = true
		dones = append(dones, inv.ctxDone)
	}
	return pending, func() bool {
		if len(dones) == 0 {
			return false
		}
		for _, d := range dones {
			select {
			case <-d:
			default:
				return false
			}
		}
		return true
	}
}

// settleSeen, when set, is called with the process as a landed kill's
// deadline passes, before the settlement; a test sets it.
var settleSeen atomic.Pointer[func(*Process)]

// exitObserved, when set, is called with the process once its wait has
// returned and before its exit status is published; a test sets it.
var exitObserved atomic.Pointer[func(*Process)]

// killLanded reports whether the kill of the process alone, which was sent
// (alone), is what ended it: the process ended by SIGKILL. One that exited
// with a code, or by another signal, ended by itself, and the kill found
// it gone. A SIGKILL sent by something else at that moment looks the same.
func killLanded(alone bool, st ExitStatus) bool {
	return alone && st.Signal == "SIGKILL"
}

// end is kill, and with group false killAlone.
func (p *Process) end(reason string, group bool) {
	p.mu.Lock()
	first := p.killReason == ""
	if first {
		p.killReason = reason
	}
	if group {
		// Recorded before the signal, so that awaitGroup sees a kill
		// that emptied the group.
		p.groupKilled = true
	}
	p.mu.Unlock()
	defer func() {
		if first && reason != "watchdog" {
			// The watchdog says why on its own; every other kill is named,
			// so that a step that ends as killed by SIGKILL says by what.
			// The line is written after the signal, and on a goroutine of
			// its own, at most one per process and at most
			// maxPendingKillLines waiting in the program (killLineBudget):
			// the diagnostics writer can block (a full stderr pipe, a
			// host's logger), and a kill, which a fresh invocation's
			// cancellation waits for, must never wait for it.
			p.killLines.write(p.diag, "killing the harness: "+reason)
		}
	}()
	if p.host != nil {
		p.conn.close()
		return
	}
	if p.cmd != nil {
		if err := p.cmd.Process.Signal(syscall.SIGKILL); err == nil && !group {
			// Sent: the process had not been reaped. Whether the kill is
			// what ended it, the exit status says (killLanded).
			p.mu.Lock()
			p.aloneKilled = true
			p.mu.Unlock()
		}
		if group && p.group && !p.groupGone.Load() {
			// The kill reaches the process's whole group (WR-55, WR-37): a
			// fresh job's children, or what a warm process's synchronous
			// child calls left in it; the announced groups of a warm
			// process's steps go when it ends (failInvocations). While a
			// member is left, the group's id is not given to another
			// process; once awaitGroup or endGroup has seen it empty or
			// killed it, it is never signalled again. The window between
			// the group emptying and that look is one poll, in which the id
			// would have to be reused by a new group leader.
			syscall.Kill(-p.pid, syscall.SIGKILL)
		}
	}
	// Once the process has exited, its socket can only be held by a child
	// it left, still writing: a kill ends the reader there and then, so a
	// drain that timed out, or a cancellation, does not wait for it.
	select {
	case <-p.waitDone:
		p.conn.stopReads()
	default:
	}
}

// watchdog kills the process when no frame has arrived from it for
// killAfter (ADR 0004 host mode item 4, spawned processes). Silence is
// measured from received frames only, so the engine's own blocked writes,
// such as a large invoke the harness is slow to read, do not count.
func (p *Process) watchdog() {
	for {
		silence := time.Since(p.conn.lastReceived())
		if silence >= p.killAfter {
			if p.host != nil {
				p.killHost(silence)
				return
			}
			p.mu.Lock()
			var runs []string
			for _, inv := range p.invs {
				runs = append(runs, fmt.Sprintf("run %s invocation %s", inv.run, inv.id))
			}
			p.mu.Unlock()
			slices.Sort(runs)
			p.diag.printf("watchdog: no frame for %s (killAfter %s); sending SIGKILL; in flight: %s",
				silence.Round(time.Millisecond), p.killAfter, orNone(runs))
			p.kill("watchdog")
			return
		}
		select {
		case <-time.After(p.killAfter - silence):
		case <-p.exited:
			return
		}
	}
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// PID returns the harness's process id.
func (p *Process) PID() int { return p.pid }

// ArgsFile is the file in a process's working directory that holds the
// arguments of its latest invocation, as the worker writes them into a
// job's directory before the script runs (WR-5): after $var: and $res:
// resolution, which the engine did, and without _MODULES and
// _TEMP_SCRIPT_REFS (scriptArgs). In a warm process the directory is
// every invocation's (D10), so the file is the latest invocation's.
const ArgsFile = "args.json"

// writeArgs replaces the process's args.json with args, whole: it is
// written beside it and renamed over it, so a script reading it never sees
// it half written. A process without a working directory of its own (a
// host-mode connection) has none.
func (p *Process) writeArgs(args jsonval.Value) error {
	if p.dir == "" || p.skipArgs {
		return nil
	}
	p.argsMu.Lock()
	defer p.argsMu.Unlock()
	f, err := os.CreateTemp(p.dir, ".args-*.json")
	if err != nil {
		return err
	}
	text := args.Producer()
	if len(text) == 0 {
		text = []byte("{}")
	}
	_, err = f.Write(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(p.dir, ArgsFile))
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// Dir returns the process's private working directory, which is removed
// when the process exits.
func (p *Process) Dir() string { return p.dir }

// Hello returns the harness's hello.
func (p *Process) Hello() Hello {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hello
}

// Done is closed when the process has exited and every invocation in
// flight in it has been failed or settled; their Reporter calls may still
// be running on their own goroutines.
func (p *Process) Done() <-chan struct{} { return p.exited }

// hasExited reports whether the process has exited. It is true from when
// endInvocations marks the exit, before the pool hears of it and before
// Done closes.
func (p *Process) hasExited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state == stateExited
}

// ExitStatus returns how the process ended; it is meaningful once Done is
// closed.
func (p *Process) ExitStatus() ExitStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

// Bye reports whether the harness said bye.
func (p *Process) Bye() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bye
}

// Load returns the number of invocations in flight that the engine still
// waits for, and of abandoned ones that have not settled.
func (p *Process) Load() (inFlight, abandoned int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inFlight, p.abandoned
}

// noteHealthLocked records a health report, if h is one, and reports
// whether a pool's recycle trigger reviews it (ProcessConfig.rssLimit,
// unsettledLimit, heldAgeLimit).
func (p *Process) noteHealthLocked(h *Health) bool {
	if h == nil {
		return false
	}
	p.health = h
	if p.cfg.rssLimit > 0 {
		if h.RSS >= p.cfg.rssLimit {
			p.rssOver++
		} else {
			p.rssOver = 0
		}
	}
	return p.cfg.rssLimit > 0 || p.cfg.unsettledLimit > 0 || p.cfg.heldAgeLimit > 0
}

// clock returns the time by the process's clock (ProcessConfig.now).
func (p *Process) clock() time.Time {
	if p.cfg.now != nil {
		return p.cfg.now()
	}
	return time.Now()
}

// unsettledAge returns how long ago the oldest run ended whose
// settlement a late host_call still holds: a hook that the engine stopped
// waiting for, that still runs, and whose run has ended (its pin's
// RunEnded). It returns 0 when there is none: a late call of a run that
// still runs, or one that carries no pin of its run, does not count.
func (p *Process) unsettledAge() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var oldest *time.Time
	for _, c := range p.lateHostCalls {
		if !c.settles || c.pin == nil {
			continue
		}
		if e := c.pin.endedAt.Load(); e != nil && (oldest == nil || e.Before(*oldest)) {
			oldest = e
		}
	}
	if oldest == nil {
		return 0
	}
	// Both readings carry the clock's monotonic reading, so a change of
	// the wall clock does not move the age.
	return p.clock().Sub(*oldest)
}

// heldAge returns the age that the last health report gave of the oldest
// resource the host plugin still holds after its run ended, 0 for none.
func (p *Process) heldAge() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.health == nil {
		return 0
	}
	return time.Duration(p.health.HeldAgeMS) * time.Millisecond
}

// rssStreak returns how many health reports in a row had an rss of at
// least ProcessConfig.rssLimit, up to the last one.
func (p *Process) rssStreak() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rssOver
}

// scriptCount returns how many distinct scripts the invocations dispatched
// to the process ran, when ProcessConfig.countScripts is set.
func (p *Process) scriptCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.scripts)
}

// Health returns the last health the harness reported, or nil.
func (p *Process) Health() *Health {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.health
}

// Silence returns how long ago the last frame arrived.
func (p *Process) Silence() time.Duration { return time.Since(p.conn.lastReceived()) }

// Lag estimates how far the harness's event loop is behind: the larger of
// the lag it last reported and how overdue its next heartbeat is.
func (p *Process) Lag() time.Duration {
	lag := p.Silence() - p.heartbeat
	if h := p.Health(); h != nil {
		lag = max(lag, time.Duration(h.LagMS)*time.Millisecond)
	}
	return max(lag, 0)
}

func stepOutcome(r Result) engine.StepOutcome {
	switch r.Outcome {
	case OutcomeOK:
		return engine.StepOutcome{Kind: engine.OutcomeOK, Body: r.Body}
	case OutcomeError:
		out := engine.StepOutcome{Kind: engine.OutcomeError, Body: r.Body}
		if r.Origin == OriginHarness {
			out.Origin = engine.OriginHarness
		}
		return out
	case OutcomeEscaped:
		return engine.StepOutcome{Kind: engine.OutcomeEscaped, Tail: r.Tail, ExitCode: r.ExitCode}
	default:
		return engine.StepOutcome{Kind: engine.OutcomeEmpty}
	}
}

// lateOf turns the result of an abandoned invocation into the late output
// that reports how its call ended.
func lateOf(r Result) engine.Late {
	switch r.Outcome {
	case OutcomeOK:
		return engine.Late{Kind: engine.LateResult, Body: r.Body, Final: r.Settled}
	case OutcomeError:
		return engine.Late{Kind: engine.LateError, Body: r.Body, Final: r.Settled}
	default:
		return engine.Late{Kind: engine.LateError, Final: r.Settled}
	}
}

// linesValue is the body of a late log: the lines as a JSON array of
// strings. Lines come from a decoded frame, so they are valid UTF-8.
func linesValue(lines []string) jsonval.Value {
	b, _ := appendJSONStrings(nil, lines)
	return jsonval.FromProducer(b)
}

func exitStatus(ps *os.ProcessState) ExitStatus {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ExitStatus{Code: -1, Signal: signalName(ws.Signal())}
	}
	return ExitStatus{Code: ps.ExitCode()}
}

// copyLines forwards one of the process's output pipes until every writer
// has closed it, or until the engine closes it after the exit grace.
func (p *Process) copyLines(r *os.File, w io.Writer) {
	defer p.stdioWG.Done()
	io.Copy(w, r)
}

// closeStdio waits for the output pipes to reach their end until
// exitReadGrace after the exit, then closes their read ends: a child that
// inherited a writer and outlives the harness must not keep the engine's
// descriptors and goroutines.
func (p *Process) closeStdio() {
	done := make(chan struct{})
	go func() {
		p.stdioWG.Wait()
		close(done)
	}()
	p.mu.Lock()
	until := p.exitAt.Add(exitReadGrace)
	p.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Until(until)):
	}
	p.outR.Close()
	p.errR.Close()
	<-done
}

// socketpair returns the two ends of a stream socketpair, both
// close-on-exec; os/exec clears the flag on the end it maps to fd 3.
func socketpair() (parent, child *os.File, err error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("harness: socketpair: %w", err)
	}
	return os.NewFile(uintptr(fds[0]), "harness-engine"), os.NewFile(uintptr(fds[1]), "harness-child"), nil
}
