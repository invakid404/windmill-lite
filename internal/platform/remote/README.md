# internal/platform/remote

**Current state:** working: `remote.Dispatcher` is the remote dispatcher
(`platform.RemoteDispatcher`) of remote dispatch, and the reader
(`platform.RemoteReader`) of remote reads. Hybrid dispatch's step
delegation and the proxied platform's writes are not built yet. This
README covers `internal/platform/remote/`.

Remote dispatch starts on a real Windmill the jobs that steps dispatch to
targets outside the bundle, when the host names those targets. Remote
reads read there the resources and variables that no local source holds.
The design is in the ADR
[Platform interface, the `wmill` shim, and hybrid dispatch](../../../docs/design/0007-platform-interface.md#remote-dispatch),
and the deviations are
[D25 and D26](../../../docs/design/0001-equivalence-contract.md#5-named-deviations).

- [wl](../../../wl/README.md) builds the dispatcher from
  `Options.RemoteWindmill`, after it has checked the settings, and sets it
  as `platform.Services.Remote`, and, with `Reads`, as
  `platform.Services.RemoteReads`.
- The [platform facade](../facade/README.md#remote-dispatch) asks it once
  the bundle has refused a target, and for the job reads and result polls
  of the jobs that it started. The platform services ask it for a record
  that no local source holds, and the facade sends it the read routes that
  go there as they are ([Reads](#reads)).

The package uses only Go's standard library.

## Files

| File | What it holds |
|---|---|
| `remote.go` | `Config`, `Dispatcher`, `New`, `CheckURL`, `CheckTarget`, `Matches`, `DefaultTimeout`, `MaxJobs`, `MaxJobsTotal` |
| `guard.go` | `Guard`, `Dispatcher.CheckRead` and `Dispatcher.CheckVersion` |
| `remote_test.go`, `reads_test.go` | The tests ([Tests](#tests)) |
| `testdata/windmill-ce-1.862.0.json` | The answers of a Windmill CE 1.862.0 to record reads, which `TestRealRecords` reads. Each record's metadata is as recorded, its strings redacted. Each resource's `value` is invented test data of the recorded value's JSON structure |

## Public surface

| Name | Kind | What it does | Who calls it |
|---|---|---|---|
| `Config` | struct | The base URL, token, target patterns, `Reads`, optional `Guard`, `ServerVersion`, `Workspace`, request timeout, optional `*http.Client` and optional bound on an answer's body | `wl`; tests |
| `New`, `Dispatcher` | function, struct | The dispatcher of a checked `Config`, safe for concurrent use | `wl` |
| `Guard`, `Dispatcher.CheckVersion`, `Dispatcher.CheckRead` | struct, methods | Exact read paths and versions, the version probe and the check before each remote read | `wl`, `platform`, the dispatcher |
| `ErrUnlistedVersion` | error | A probe got a version outside the host's list | `wl` |
| `ErrVersionMismatch` | error | The edition or numbered version contradicts `Config.ServerVersion` | `wl` |
| `HasVersionNumber` | function | Checks for a semantic version, optionally preceded by `CE ` or `EE ` and an optional `v` | `wl`, `Dispatcher.CheckVersion` |
| `Dispatcher.Dispatch`, `Dispatcher.Forward` | methods | `platform.RemoteDispatcher`: start a dispatch, forward a job read or poll | the facade |
| `Dispatcher.Resource`, `Dispatcher.Variable`, `Dispatcher.ForwardRead` | methods | `platform.RemoteReader`: read a resource's or a variable's record, send a read route as it is | the platform services; the facade |
| `Dispatcher.Sends`, `Dispatcher.Dispatches` | methods | Whether a pattern matches a dispatch's target; whether it has any pattern | `Dispatch`, `wl`; tests |
| `Dispatcher.Close` | method | Releases the idle connections of its own client | `wl` (`Runtime.Close`) |
| `CheckURL` | function | Checks a base URL and returns it without a trailing slash, or why it refuses it | `wl` |
| `CheckTarget`, `Matches` | functions | Check a target pattern, and match one against a target | `wl`, `Dispatcher` |
| `DefaultTimeout`, `MaxJobs`, `MaxJobsTotal` | constants | 30 s for each request when `Config.Timeout` is zero; 4,096 remembered jobs in each scope, and 65,536 in all | `Dispatcher`; tests |

## Settings

With `Config.Guard`, `New` copies the host's lists. The dispatcher
refuses reads of resources and variables and new job starts until
`CheckVersion` succeeds. `Forward` still serves remembered jobs.

`wl.Open` checks before serving. The runtime retries a probe without
a usable reply and stops checking on `ErrUnlistedVersion` or `ErrVersionMismatch`
([guard contract](../../../docs/design/0007-platform-interface.md#guarding-the-remote-connection)).

`CheckVersion` sends the bearer token to `/api/version`. A token limited
to a workspace can get just the edition
([OR-1](../../../docs/semantics/oracle.md#or-1)). A numbered reply must
match a listed version and, if set, `Config.ServerVersion`.

For a matching edition alone, `CheckVersion` returns the operator's
`ServerVersion` only after a second `GET` in `Config.Workspace`.
The `exists` route of the first listed resource, or the first variable
if there are no resources, must answer `200` with `true`. Both requests
use the same token and deadline and follow no redirect. An observed
number returns an empty string on success.

The operator must check the version before each start and update it
with each upgrade. While Windmill reports only its edition, the
dispatcher cannot detect upgrades within that edition.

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
- The query keeps the parameters of the step's own query string
  (`Dispatch.Query`) that the local dispatch reads: `tag`,
  `scheduled_in_secs`, `parent_job` and `root_job`. Each stays in its place
  and spelling, an empty `tag` or a `scheduled_in_secs` of `0` or `007`
  included. Any other parameter, such as a retry policy, is dropped, as
  the local dispatch ignores it; the facade has refused `scheduled_for`,
  `cache_ttl` and `job_id` with a 501 before.
- Only a `parent_job` or a `root_job` that names the step's `WM_JOB_ID`
  or `WM_ROOT_FLOW_JOB_ID` is removed. It names that job in any spelling
  of its UUID that the facade takes as a job id: upper case, 32 digits
  without hyphens, or hyphenated in braces or after `urn:uuid:`. An id
  that is not a UUID must match as text.
- `Authorization: Bearer <token>`.
- The client never follows a redirect: `CheckRedirect` returns
  `http.ErrUseLastResponse`, and the redirect is the step's answer. The
  dispatcher copies a host's `*http.Client` to set it.

**One attempt.** A dispatch is sent at most once, so a job never starts
twice:

- Its body has no `GetBody`, even when it is empty, so none of Go's
  transports can send it again, over HTTP/1.1 or HTTP/2. A nil body would
  let Go's HTTP/2 transport send a request again after a refused stream;
  an empty body that cannot be rewound does not. They still send a request
  again when nothing of it was written. A bodyless dispatch goes over
  HTTP/1.1 with an empty chunked body.
- It goes on a connection of its own (`Request.Close`).
- The dispatcher's own client speaks HTTP/1.1 only, over a transport that
  it makes rather than clones from `http.DefaultTransport`, which a
  program may have replaced. It takes the proxy from the environment, as
  Go's default does.
- A host's `*http.Client` must keep to this too: its transport must not
  send a request again on its own, as one that buffers the body could.

`Forward` sends a `GET` of the step's own path and query, with the token,
for an id that `Dispatch` remembered, in the same workspace and for a
dispatch of the same workspace scope. For any other id it returns nil and
sends nothing.

## The answer

Both methods return Windmill's answer whatever its status: the status, the
`Content-Type` and the body, as a `platform.Forwarded`.

- A `Dispatch` answer with a 2xx status whose body is a UUID is
  remembered, in lower case, the form of the facade's job routes, under
  its workspace and the dispatching run's workspace scope. Each scope
  keeps its latest 4,096 (`MaxJobs`), so one scope's dispatches never
  push out another's. Past 65,536 in all (`MaxJobsTotal`), the oldest of
  all goes.
- An answer that a step's reply cannot carry fails with a 502. The bound
  is `Config.MaxAnswer`, by default `harness.MaxPlatformBody`: the largest
  body that a reply carries in a message of the harness protocol. That is
  512 MiB less 64 KiB for the rest of the reply, of which the body takes
  three quarters, since it travels as base64: about 384 MiB. A content
  type over 4 KiB fails too.
- An answer that holds the token fails with a 502, a success or an error
  alike, even when Windmill or a proxy before it echoes the token:
  - in the body or the content type, as it is or as it reads inside a
    JSON string;
  - when the body is JSON text, in any of its strings, keys included,
    once decoded whatever its escapes, and in JSON text inside such a
    string, four levels down.

## Errors

The errors are `*platform.Error` of the variant `Generic`, which the facade
answers as text with their status.

| When | Status | Text |
|---|---|---|
| Nothing was sent: the step's call had ended; or, with the dispatcher's own client, no connection, a refused one, a name that does not resolve, a failed TLS handshake | 503 | `remote windmill unavailable: <route>: <reason>` |
| A dispatch may have been sent and no whole answer came, which is any failure through a host's client | 504 | `remote windmill: dispatch outcome unknown: <route>: <reason>` |
| A forwarded read may have been sent and no whole answer came | 504 | `remote windmill: no answer: <route>: <reason>` |
| The answer is larger than a step's reply carries | 502 | `remote windmill: the answer to <route> exceeds <n> bytes, the most that a step's reply carries` |
| The answer holds the token | 502 | `remote windmill: the answer to <route> holds the token, which no step may see` |
| A record read got a status that is neither a success nor an error, such as a redirect | 502 | `remote windmill: the answer to <route> has the status <n>` |
| A record read got a success that is not the API's record of the path in the workspace asked ([Reads](#reads)) | 502 | `remote windmill: the answer to <route> is not the API's Resource record of <path>`, or `… ListableVariable record of <path>` |

Each of these errors is marked `Unanswered`: no answer of the real Windmill
reaches the step, so a worker's argument keeps it rather than reading it as
a missing path. A record read that Windmill answers with a status of 400
or more is not one of them: it returns Windmill's status and text, the
token masked, marked `Upstream`, so that the facade passes a 501 on as
Windmill's answer. A 404 is no record there.

- The route is the request's path after its workspace, such as
  `jobs/run/p/f/jobs/a`.
- The reason never holds the URL: the dispatcher drops the URL that Go's
  `*url.Error` quotes. On a timeout it is `no answer within <timeout>`;
  when the step's call ended first, `the step's call ended before the
  answer came`.
- The token is replaced with `[token]` wherever it appears in the text,
  the route included: as it is, as it reads inside a JSON string, and
  escaped in a URL.

**What counts as sent.** It depends on the client.

- **The dispatcher's own client.** A request may have been sent once the
  client has a connection to the real Windmill (`httptrace`'s `GotConn`),
  or an answer: a write that fails part way may have reached Windmill.
  From then on, the request's `Dispatch.Mutated` is called, once, and a
  failure is a 504. Before then, nothing reached Windmill, and a failure
  is a 503.
- **A host's client (`Config.Client`).** The dispatcher cannot tell when
  it sends a request. Its transport may hand the request on, as an
  `*http.Transport` does for a scheme registered with `RegisterProtocol`,
  and may send it before it reports anything. So `Mutated` is called
  before the client gets the request, and any failure is a 504; a run
  canceled while the client holds a dispatch reports `MayHaveMutated`.

**Timeouts.** Each request, from its start to the end of its answer's
body, has `Config.Timeout`, 30 s by default, and the facade ends it with
the step's invocation as well.

## Reads

With `Config.Reads`, the dispatcher reads for the platform services
(`platform.Services.RemoteReads`):

| Method | Request | Returns |
|---|---|---|
| `Resource` | `GET {url}/api/w/{workspace}/resources/get/{path}` | The record's `resource_type` and `value`, as stored; `false` for a 404 |
| `Variable` | `GET {url}/api/w/{workspace}/variables/get/{path}` | The record's `value`, a secret's plaintext as Windmill decrypts it by default, and `is_secret`; `false` for a 404 |
| `ForwardRead` | `GET {url}` + the step's own path and raw query, under `/api/` | Windmill's answer, whatever its status, as a dispatch's |

With a guard, `CheckRead` requires an exact match in the list for that
kind of record. `ForwardRead` accepts only resource and variable exists
checks and checks the decoded path. A refused path gets `403`, a failed
version check `503`. Both errors carry `Unanswered`.

The record must be the API's record of the path and the workspace asked.
The dispatcher checks the record's path and workspace, and the presence
and type of each field that windmill-lite reads, so a missing field never
reads as its zero value. It checks no other field:

| Record | Required | Optional | Not checked |
|---|---|---|---|
| `Resource` | `path`, equal to the path asked; `resource_type`, a string | `workspace_id`, equal to the workspace asked when present and not null. `value`, any JSON value: missing or null, the value is null | every other field, `is_oauth` included |
| `ListableVariable` | `workspace_id`, equal to the workspace asked; `path`, equal to the path asked; `is_secret`, a boolean; `value`, a string | none | every other field |

- A field that windmill-lite does not read is not checked, though the
  schema may require it. Windmill CE 1.862.0 answers `is_oauth` null for
  a resource that has no variable at its path, where the schema requires
  a boolean, and a record without `extra_perms` is read too.
- The schema leaves a variable's `value` optional, but a read answers
  with it, so a record without a string value is refused too.
- A missing or null `is_secret` is refused rather than read as `false`:
  it decides whether the host masks the value.

- Each segment of the path is escaped. The workspace is the one that the
  platform services give: the call's, or the run's.
- A read is sent once, as a dispatch is, and follows no redirect. It
  never calls `Mutated`: a read changes nothing.
- The token, the answer limit, the timeout and the failures are those of
  a dispatch. A 504 reads `remote windmill: no answer: …`.
- The token check reads every string of the record once decoded, and
  JSON text inside one, before any field is read, so a record holds the
  token in no form that the walker could decode.
- The dispatcher keeps no answer. A run's one record lookup of each path
  is the platform's ([internal/platform](../README.md#remote-reads)).

## Decisions

| Question | Decision | Why |
|---|---|---|
| Is a dispatch retried? | Never, by the dispatcher or its transport, a bodyless one included | A run request is not idempotent: a retry could start the job twice |
| Which query parameters go there? | Those that the local dispatch reads, as sent | A parameter that the local dispatch ignores, such as a retry policy, would make the real Windmill's run differ from a local one |
| When may a dispatch through a host's client have been sent? | From the moment the client has it: `Mutated` is called before, and any failure is a 504 | Only the dispatcher's own transport reports reliably when a request leaves. A host's transport may send it first and report later, or never, and the run may end in between |
| When is an outcome unknown? | From the moment a connection is in hand | A partial write can still start the job; only a failure before any byte goes is known to have changed nothing |
| May an answer that holds the token reach the step? | No: it is a 502 | The token is the host's; steps never see it. Masking it in the body would change Windmill's answer, so the answer is refused instead |
| How are the remembered jobs bounded? | In each workspace scope, and in all | One busy tenant's dispatches must not make another's jobs unknown, and memory stays bounded |
| Is a redirect followed? | Never; the step gets it | The token would go to the redirect's location |
| Are the polls answered from a `JobResult`? | No: they are forwarded, and Windmill's answer reaches the step unchanged | It keeps Windmill's own shapes, bytes and errors, the ones a step written for Windmill expects |
| Is a remembered id scoped? | To the workspace of its request and the workspace scope of the run that dispatched it | A step of another workspace finds no such job, as with the local dispatcher |
| Does a read return the value or the record? | The record, `resources/get` and `variables/get`, which windmill-lite interpolates itself | Windmill's interpolated read and a worker's argument resolve differently; one raw record serves the raw read, the interpolated read and the worker's argument, each by its own rules |
| Is a read that got no answer a missing path? | No: it is an error marked `Unanswered` | A step must not take an outage for a resource that does not exist |
| Which fields of a record are checked? | Its path and workspace, and the presence and type of each field that windmill-lite reads; no other field, even one that the schema requires | An error object that a gateway sends with status 200 would otherwise read as an empty, kept value. A check of a field that windmill-lite never reads refuses real records: Windmill CE sends a null `is_oauth`, which the schema requires as a boolean |

## Tests

`go test ./internal/platform/remote` runs them; none needs Bun. A loopback
server stands in for the real Windmill.

| Test | What it checks |
|---|---|
| `TestDispatchRequest` | The method, the escaped path, the body byte for byte, the token and the content type. The tag and schedule, and each kind of link removed or kept, in each spelling of a UUID. The step's query as sent, an empty tag and a zero schedule included. An error answer passed through; `Mutated` called once |
| `TestTargets` | `Matches` on each form of pattern; a target that no pattern matches sends nothing |
| `TestChecks` | `CheckTarget` and `CheckURL`, and that a refusal never repeats the value |
| `TestDispatchFailures` | 503, with nothing sent and no `Mutated`: no server, and a call that had ended, a host's client never called included. 504, with `Mutated`: a dropped connection, a write that fails part way, a timeout and the step's end. Through a host's client, `Mutated` comes before the transport has the request and once only, and every failure is a 504, through Go's transport with a registered protocol too. No token or URL in the text |
| `TestTokenInAnswer` | An answer that holds the token, in its body, its content type or a JSON string, is a 502 that does not, for a dispatch and a forwarded read |
| `TestAnswerLimit` | An answer of the bound comes through, one byte more is the 502, a long content type fails, and the default bound is `harness.MaxPlatformBody` |
| `TestSingleAttemptRefusedStream` | Against an HTTP/2 server that refuses each connection's first stream: a nil-body request is sent again (the control), and a bodyless dispatch is sent once and is a 504 |
| `TestSingleAttempt` | A transport that would replay a request cannot; a supplied HTTP/2 client sends a dispatch once; the own client speaks HTTP/1.1 to a server that offers HTTP/2 |
| `TestReplacedDefaultTransport` | A replaced `http.DefaultTransport` does not stop the dispatcher's own client |
| `TestHasVersionNumber` | Semantic versions with and without edition, prerelease and build identifiers pass. An edition alone, dates, status codes, HTML and malformed versions fail |
| `TestServerVersionProbe` | The token, deadline and escaped variable path for an edition alone. Only `200` with `true` passes. Redirects and transport errors fail without disclosing details |
| `TestNoRedirect` | A dispatch passes a redirect back and a version probe fails on it. Neither sends a request to its location |
| `TestForward` | A remembered id forwarded with the step's path and query and the token; another id, workspace or scope sends nothing; only a 2xx answer's job id is remembered, in its scope; a dropped read's 504 |
| `TestReads` (`reads_test.go`) | The records, a secret's flag, a null or missing resource value, workspace or `is_oauth`, an empty variable value, the escaped path, the token and no body. A 404 is no record, and Windmill's error is passed through, marked `Upstream`. Each answer that is not the record of the path in the workspace asked, and each that holds the token in any form, is an `Unanswered` 502. A run keeps no refused answer and reads again |
| `TestRealRecords` | The recorded answers of a Windmill CE 1.862.0, with invented resource values, each read as its record: resources whose `is_oauth` is null and false, a secret and a plain variable, and a variable at a resource's path. Each 404 is no record |
| `TestForwardRead` | The step's path and raw query as sent, with the token; the answer whatever its status, its content type kept; a path outside `/api/` sends nothing |
| `TestReadFailures` | A read with no server is an `Unanswered` 503, and one whose connection drops an `Unanswered` 504; neither holds the token |
| `TestRetention` | Each scope keeps its latest `MaxJobs`, and a busy scope does not push out another's jobs. The same id in two scopes is two jobs, and `MaxJobsTotal` drops the oldest of all. Dispatches and forwards from many scopes at once (run it with `-race`) |

The end-to-end tests are wl's `TestRemoteDispatch` and cmd/windmill-lite's
`TestRemoteFlags`, `TestRunRemoteWindmill`, `TestHostRemoteDispatch` and
`TestPluginRemoteWindmill`.
