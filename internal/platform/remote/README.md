# internal/platform/remote

**Current state:** working: `remote.Dispatcher` is the remote dispatcher
(`platform.RemoteDispatcher`) of remote dispatch. Hybrid dispatch's step
delegation and proxied platform are not built yet. This README covers
`internal/platform/remote/`.

Remote dispatch starts on a real Windmill the jobs that steps dispatch to
targets outside the bundle, when the host names those targets. The design
is in the ADR
[Platform interface, the `wmill` shim, and hybrid dispatch](../../../docs/design/0007-platform-interface.md#remote-dispatch),
and its deviation is
[D25](../../../docs/design/0001-equivalence-contract.md#5-named-deviations).

- [wl](../../../wl/README.md) builds the dispatcher from
  `Options.RemoteWindmill`, after it has checked the settings, and sets it
  as `platform.Services.Remote`.
- The [platform facade](../facade/README.md#remote-dispatch) asks it once
  the bundle has refused a target, and for the job reads and result polls
  of the jobs that it started.

The package uses only Go's standard library.

## Files

| File | What it holds |
|---|---|
| `remote.go` | `Config`, `Dispatcher`, `New`, `CheckURL`, `CheckTarget`, `Matches`, `DefaultTimeout`, `MaxJobs` |
| `remote_test.go` | The tests ([Tests](#tests)) |

## Public surface

| Name | Kind | What it does | Who calls it |
|---|---|---|---|
| `Config` | struct | The base URL, the token, the target patterns, the timeout of each request and an optional `*http.Client` | `wl` |
| `New`, `Dispatcher` | function, struct | The dispatcher of a checked `Config`, safe for concurrent use | `wl` |
| `Dispatcher.Dispatch`, `Dispatcher.Forward` | methods | `platform.RemoteDispatcher`: start a dispatch, forward a job read or poll | the facade |
| `Dispatcher.Sends` | method | Whether a pattern matches a dispatch's target | `Dispatch`; tests |
| `Dispatcher.Close` | method | Releases the idle connections of its own client | `wl` (`Runtime.Close`) |
| `CheckURL` | function | Checks a base URL and returns it without a trailing slash, or why it refuses it | `wl` |
| `CheckTarget`, `Matches` | functions | Check a target pattern, and match one against a target | `wl`, `Dispatcher` |
| `DefaultTimeout`, `MaxJobs` | constants | 30 s for each request when `Config.Timeout` is zero; 4,096 remembered jobs | `wl`'s docs; tests |

## Settings

**The base URL** is an http or https URL with a host, and an optional path
prefix under which Windmill's API is at `/api`, such as
`https://windmill.example.com` or `https://example.com/windmill`.

- `CheckURL` refuses an empty URL, and one that has user information, a
  query or a fragment. It refuses one that holds a space or a control
  character, or is not valid UTF-8, and one whose port is not a number up
  to 65535.
- Its reasons never repeat the URL, which could hold a secret in those
  parts.

**A target pattern** is `*`, or a script's or a flow's path in which each
`*` stands for any characters other than `/`.

| Pattern | Matches | Does not match |
|---|---|---|
| `*` | every target, a hash included | — |
| `f/jobs/*` | `f/jobs/a` | `f/jobs/a/b`, `f/jobs`, a hash |
| `f/*/run` | `f/team/run` | `f/team/run2` |
| `f/jobs/x` | `f/jobs/x` | `f/jobs/xy` |

`CheckTarget` refuses an empty pattern, one that starts with `/`, and one
that holds a space, a control character, `?`, `[`, `]` or a backslash. A
later version may give those characters a meaning, so no pattern takes
them now. `wl` also refuses a pattern without `*` that names a root of the
bundle.

## The request

`Dispatch` returns nil, and sends nothing, unless one of the patterns
matches the target. Otherwise it sends one request:

- `POST {url}/api/w/{workspace}/jobs/run/{p|f|h}/{target}`. The workspace
  is the one in the step's path, and each segment of the target is
  escaped as a path segment.
- The body is the step's, byte for byte, typed `application/json`.
- The query has the step's `tag` and its `scheduled_in_secs` when they are
  set, and its `parent_job` and `root_job` unless their value is the
  step's `WM_JOB_ID` or `WM_ROOT_FLOW_JOB_ID`.
- `Authorization: Bearer <token>`.
- The client never follows a redirect: `CheckRedirect` returns
  `http.ErrUseLastResponse`, and the redirect is the step's answer. The
  dispatcher copies a host's `*http.Client` to set it.
- It is never retried. Go's transport retries a request only when nothing
  of it was written, so a job never starts twice.

`Forward` sends a `GET` of the step's own path and query, with the token,
for an id that `Dispatch` remembered, in the same workspace and for a
dispatch of the same workspace scope. For any other id it returns nil and
sends nothing.

## The answer

Both methods return Windmill's answer whatever its status: the status, the
`Content-Type` and the body, as a `platform.Forwarded`.

- A `Dispatch` answer with a 2xx status whose body is a UUID is
  remembered, in lower case, the form of the facade's job routes. The
  table keeps the latest 4,096 (`MaxJobs`) and forgets the oldest.
- An answer over 512 MiB, the largest message of the harness protocol,
  fails with a 502.

## Errors

The errors are `*platform.Error` of the variant `Generic`, which the facade
answers as text with their status.

| When | Status | Text |
|---|---|---|
| The request was not written: no connection, a refused or reset one, a name that does not resolve | 503 | `remote windmill unavailable: <route>: <reason>` |
| A dispatch was written and no whole answer came | 504 | `remote windmill: dispatch outcome unknown: <route>: <reason>` |
| A forwarded read was written and no whole answer came | 504 | `remote windmill: no answer: <route>: <reason>` |
| The answer was larger than 512 MiB | 502 | `remote windmill: the answer to <route> exceeds 512 MiB` |

- The route is the request's path after its workspace, such as
  `jobs/run/p/f/jobs/a`.
- The reason never holds the URL: the dispatcher drops the URL that Go's
  `*url.Error` quotes. On a timeout it is `no answer within <timeout>`;
  when the step's call ended first, `the step's call ended before the
  answer came`.
- The token is replaced with `[token]` wherever it appears in the text.

**What counts as written.** `httptrace`'s `WroteRequest` without an error
marks the request written; so does an answer, which can come before the
whole body is written. From then on, the request's `Dispatch.Mutated` is
called, once, and a failure is a 504.

**Timeouts.** Each request, from its start to the end of its answer's
body, has `Config.Timeout`, 30 s by default, and the facade ends it with
the step's invocation as well.

## Decisions

| Question | Decision | Why |
|---|---|---|
| Is a dispatch retried? | Never | A run request is not idempotent: a retry could start the job twice |
| Is a redirect followed? | Never; the step gets it | The token would go to the redirect's location |
| Are the polls answered from a `JobResult`? | No: they are forwarded, and Windmill's answer reaches the step unchanged | It keeps Windmill's own shapes, bytes and errors, the ones a step written for Windmill expects |
| Is a remembered id scoped? | To the workspace of its request and the workspace scope of the run that dispatched it | A step of another workspace finds no such job, as with the local dispatcher |

## Tests

`go test ./internal/platform/remote` runs them; none needs Bun. A loopback
server stands in for the real Windmill.

| Test | What it checks |
|---|---|
| `TestDispatchRequest` | The method, the escaped path, the body byte for byte, the token, the content type, the tag and schedule, each kind of link removed or kept; an error answer passed through; `Mutated` called once |
| `TestTargets` | `Matches` on each form of pattern; a target that no pattern matches sends nothing |
| `TestChecks` | `CheckTarget` and `CheckURL`, and that a refusal never repeats the value |
| `TestDispatchFailures` | 503 with no server and no `Mutated`; 504 on a dropped connection, a timeout and the step's end, with `Mutated`; one request only; no token or URL in the text |
| `TestNoRedirect` | A redirect is the answer, and its location sees no request |
| `TestForward` | A remembered id forwarded with the step's path and query and the token; another id, workspace or scope sends nothing; only a 2xx answer's id is remembered; a dropped read's 504; the table's bound |

The end-to-end tests are wl's `TestRemoteDispatch` and cmd/windmill-lite's
`TestRemoteFlags`, `TestRunRemoteWindmill`, `TestHostRemoteDispatch` and
`TestPluginRemoteWindmill`.
