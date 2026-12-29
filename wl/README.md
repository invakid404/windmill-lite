# wl

**Current state:** `wl` opens a bundle and runs its flows and root
scripts, with host hooks, providers, budgets, pool settings, environment
variables for its harness processes, host mode and host plugins.
Only Bun steps run.

Of the adapters of the
[host adapters ADR](../docs/design/0009-host-adapters.md), the go-plugin
adapter has its host's side, [wl/plugin](plugin/README.md), and its
engine's side, `windmill-lite plugin`, whose runs' hooks a Go host can
answer on go-plugin's broker. The gRPC and HTTP adapters do not exist yet.

This README covers `wl/`, the Go package
`github.com/invakid404/windmill-lite/wl`, and its `testdata/`. That holds
the synthetic fixtures of the tests of `ForeignWindmillOrigins` and
`RemoteWindmill`, which the host-mode tests of `cmd/windmill-lite` run too,
of `ResultPollsForAllJobs`, and of process-only harness environment
entries, which the plugin test of `cmd/windmill-lite` runs too.

`wl` is the only exported Go package of the windmill-lite
[engine](../docs/glossary.md#engine). A Go program, the
[host](../docs/glossary.md#host), opens a
[bundle](../docs/glossary.md#bundle) with `Open`, runs its
[flows](../docs/glossary.md#flow) and [root](../docs/glossary.md#root)
[scripts](../docs/glossary.md#script) with `Run`, and stops the runtime
with `Close`. The runtime runs each [step](../docs/glossary.md#step)'s
script in [Bun](../docs/glossary.md#bun)
[harness](../docs/glossary.md#harness) processes that it starts.

The `windmill-lite run` and `windmill-lite host` commands
([cmd/windmill-lite](../cmd/windmill-lite/README.md)) and `wltest check`
([cmd/wltest](../cmd/wltest/README.md)) use `wl` too.

## What you need

| Requirement | Why |
|---|---|
| Go 1.27.3 or later, and a C compiler | `wl` embeds the [expression](../docs/glossary.md#expression) engine, QuickJS-ng, through cgo. |
| Bun 1.4.3 | The harness processes run on it, and their handshake refuses any other Bun. |
| A bundle that the engine of your `wl` version built | `Open` refuses a bundle that another engine version built, with `ErrEngineVersion`. |
| The [harness runtime](../docs/glossary.md#harness-runtime) of the same version | `Open` checks its digest against the bundle's manifest. It is the directory `harnesses/bun/runtime` of a checkout of the release's tag. |

The engine version of your program is `wl.Version()`. It is the version
of the module `github.com/invakid404/windmill-lite` in the program's build
information, such as `v0.14.1` when your `go.mod` requires that version.
Build the bundle with the engine of the same version: the release's
`windmill-lite` binary, or the command that
`go install github.com/invakid404/windmill-lite/cmd/windmill-lite@v0.14.1`
installs. Go fetches the module from 0.8.1 on: in earlier versions, a file
name that Go refuses in a module zip makes `go get` and `go install` fail
([File names that Go refuses](../conformance/README.md#file-names-that-go-refuses)).

## A minimal example

1. Build a bundle with that engine and the
   [build helper](../docs/glossary.md#build-helper) of a checkout of the
   release's tag ([Build a bundle](../harnesses/README.md#build-a-bundle)).
   This example uses the synthetic [fixture](../docs/glossary.md#fixture) of
   [Quick start](../README.md#quick-start), built to `fixture.wlb`.
2. Add the module to your program:
   `go get github.com/invakid404/windmill-lite@v0.14.1`.
3. Open the bundle, run its flow `f/app/main`, and print the outcome:

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/invakid404/windmill-lite/wl"
)

func main() {
	rt, err := wl.Open("fixture.wlb", wl.Options{
		Bun:            "/path/to/bun-1.4.3/bun",
		HarnessRuntime: "windmill-lite/harnesses/bun/runtime",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	args := json.RawMessage(`{"name": "lite"}`)
	res, err := rt.Run(context.Background(), "f/app/main", args, wl.RunOptions{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(res.Status, string(res.Result))
}
```

What the code does:

- `wl.Open` verifies the bundle, checks the engine version and the harness
  runtime, and returns a `*wl.Runtime`. `HarnessRuntime` is the path of
  the harness runtime in the checkout of the release's tag.
- `rt.Run` runs the flow with its arguments, a JSON object, and returns a
  `*wl.Result`. An error means that the [run](../docs/glossary.md#run)
  could not start.
- `res.Status` is `success` when the flow succeeded, and `res.Result` is
  the flow's result as JSON.
- `rt.Close` cancels the runs in flight and removes the runtime's
  temporary files.

The same code is the example function in
[example_test.go](example_test.go). `go test` compiles it, so a change to
`wl` that breaks the example fails CI. It does not run it, because it
needs a bundle.

## Open

`Open(path string, opts Options) (*Runtime, error)` opens a bundle
directory or a `.wlb` archive. It returns an error when one of these
checks fails:

1. Every file of the bundle matches the bundle's manifest, and the
   bundle's digest is `opts.Digest` when that is set. `Open` first
   extracts an archive into the data directory.
2. This engine version built the bundle (`ErrEngineVersion`), and its
   compiled program is of the version that this engine reads.
3. `opts.Part` selects a part of a bundle with parts, and is empty for a
   bundle without parts (`ErrPart`, [Parts](#parts)). The part's program
   is that part's.
4. For a bundle with steps, `opts.HarnessRuntime` is the harness runtime
   that the bundle was built for. For a bundle with parts, the runtime
   serves parts ([Parts](#parts)).
5. `opts.Providers` has every [provider](../docs/glossary.md#provider)
   that the [host contract](../docs/glossary.md#host-contract) names
   (`ErrMissingProvider`). A [host plugin](../docs/glossary.md#host-plugin)'s
   providers count too.
6. The engine runs every feature that the bundle's flows use
   (`ErrUnsupported`).

**An open bundle does not change.** `Open` verifies the bundle and the
harness runtime once, when it opens them.

- Harness processes that start later, at a first step or in place of one
  that ended, load the files that are there then.
- So a directory bundle and the harness runtime tree must not change while
  a runtime has them open. Deploy each release to a new directory, or as
  an archive, which `Open` extracts into the data directory.
- A file changed in place can run code that no check saw. In a bundle with
  parts, that can be another part's modules or the bundle's plugin.

Harness processes start on the first step, and a bundle with no step
starts none. In `warm` mode, `Open` starts them earlier in two cases:

- A host plugin makes `Open` start the pool's minimum, and wait for the
  first process, to read the plugin's declaration.
- A warm start ([The harness pool](#the-harness-pool)) makes `Open` wait
  until the pool's minimum serve.

The engine version is `opts.EngineVersion`, or else `Version()`.
`Version()` takes the first of these: the version linked in with
`-ldflags "-X github.com/invakid404/windmill-lite/wl.version=<v>"`, the
module's version in the program's build information, or `(devel)`.

### Options

The zero value of each field is its default.

| Field | What it sets | Default | When to set it |
|---|---|---|---|
| `Bun` | The Bun executable of the harness processes. It must be Bun 1.4.3. | `bun` on the `PATH` | When `bun` on the `PATH` is not Bun 1.4.3 |
| `HarnessRuntime` | The harness runtime directory that the bundle was built for | None | For every bundle with steps |
| `DataDir` | The directory that the runtime writes into: an extracted archive, the object store (`objects/`) and the harness processes' working directories | A temporary directory, which `Close` removes | To keep the object store after `Close` |
| `ModuleState` | The [module state](../docs/glossary.md#module-state): `ModuleStateWarm` or `ModuleStateFresh` | The bundle's | To run the bundle in the other module state |
| `Digest` | The digest that the bundle must have | None | To open only one exact bundle |
| `Part` | The [part](../docs/glossary.md#part) of a bundle with parts that the runtime opens: its roots, providers, host-provided modules and plugin part alone ([Parts](#parts)) | None | For every bundle with parts, which needs it; a bundle without parts refuses it |
| `EngineVersion` | The runtime's engine version, which must be the version that built the bundle | `Version()` | When the program's build information does not carry the engine version, such as a build that links its own version in |
| `Resources`, `Variables` | The host's resources and variables. They replace the bundle's at the same paths. | The bundle's `data/` | To give secrets, which a bundle never holds, and values that differ by deployment |
| `Results` | The store of the results of steps that have a `cache_ttl` (a `ResultCache`) | One in memory for each runtime | To share cached results between runtimes |
| `ResourceStore` | The store of the resources that steps write, such as the state of the stock client's `setState` ([The resource store](#the-resource-store)) | A new memory store for each runtime | To share them between runtimes, or to keep them in a store of the host's |
| `Diagnostics` | Where the harness output that no step owns, and the engine's diagnostics about it, go. With a `Pool` that is not zero, the runtime serializes its writes, so the writer need not be safe for concurrent use, and still calls its `WriteString`. With `Recycle.UnsettledRun` or `Recycle.HeldAge` set, a pool line can come after `Open` fails or `Close` returns, so a writer that a later runtime shares, as on a retry, must be safe for concurrent use. | `os.Stderr` | To capture them |
| `ExpressionSlots` | The number of evaluation slots of the expression engine | `min(GOMAXPROCS, 8)` | To change how many expressions can evaluate at once |
| `QuickJSOnly` | Turns off the engine's Go evaluator of templates, arithmetic, comparisons and predicates over JSON values. Every expression that the shortcuts and the member paths do not answer then runs in QuickJS-ng. Nothing observable changes. | Off | To compare the two evaluators, or to rule the Go evaluator out when a result looks wrong |
| `Providers` | The named providers of the bundle's [provided sites](../docs/glossary.md#provided-site) | None | When the host contract names providers ([Providers](#providers)) |
| `Plugin` | The path of a [host plugin](../docs/glossary.md#host-plugin) module, which every `warm` harness process loads | None, or the bundle's own plugin; of a bundle with parts, the part's plugin part, if any | To give [hooks](../docs/glossary.md#hook) in TypeScript ([Host plugins](#host-plugins)) |
| `PluginTimeout` | How long each call to the host plugin waits for its reply | `DefaultPluginTimeout`, 60 s | To change that bound |
| `Pool` | The pool of `warm` harness processes: its size, cap, lag threshold, recycle timeout, recycle triggers, bound on live processes, warm start and pinned runs ([The harness pool](#the-harness-pool)) | One process, no cap, started on the first step or earlier for a host plugin | To run CPU-bound steps beside others, to replace processes that grow, to start processes before the first run, or to keep each run on one process |
| `Limits` | `Bytes`: a total of bytes that every run's reservations share ([Budgets](#budgets)) | None | To bound what all runs' steps reserve together |
| `ReadCache` | Gives each flow run, a dispatched one too, a read cache: the run reads each of the host's and the bundle's resources and variables once, and answers its later reads from that read. A provider's error is not kept, and an update of a variable through the run drops its cached value ([the read cache](../internal/platform/README.md#the-read-cache)). A state that steps wrote to the `ResourceStore` is read again each time, so a run sees its latest value. | Off | When a run reads the same values often and need not see a change during the run |
| `Identity` | The [job identity](#job-identity) of every job: its workspace, user and the instance's public URL | windmill-lite's placeholders, such as the workspace `windmill-lite` | To give steps the workspace and user that their code expects |
| `ForeignWindmillOrigins` | The origins of real [Windmill](../docs/glossary.md#windmill) instances that steps call through their own client, such as `https://windmill.example.com`. A step's dispatch to one of them loses its links to the step's own [job](../docs/glossary.md#job) ids ([Job ids on a real Windmill](#job-ids-on-a-real-windmill)). | None | When steps dispatch jobs on a real Windmill |
| `RemoteWindmill` | A real [Windmill](../docs/glossary.md#windmill) for steps' dispatches of targets outside the bundle and their reads that no local source holds. It has a `URL`, a `Token`, the `DispatchTargets`, `Reads`, and optionally a `Timeout` and an `HTTPClient` ([Remote dispatch](#remote-dispatch), [Remote reads](#remote-reads)) | None: such a dispatch answers 501, and every read is local | When steps dispatch scripts or flows that a real Windmill runs, or read its resources and variables |
| `ResultPollsForAllJobs` | A step's result polls (`getResultMaybe` and `getResult`, which `waitJob` uses) answer for every job of a live run that its job read answers for, as Windmill answers them, and not only for the runs that steps dispatched ([internal/platform/facade](../internal/platform/facade/README.md#dispatch-and-results)) | Off | When steps poll the result of another job of their run |
| `RefuseComputedReferences` | Fails a computed step input or for loop iterator that holds a `$res:`, `$var:`, `$jsonvar:`, `$encrypted:` or `$WM_` reference that its expression does not write and the flow's input does not hold. Windmill `v1.901.0` and later do the same ([JE-53](../docs/semantics/expressions.md#je-53)). Each flow run's trace lists `D27` | `false`: such a reference resolves, as at the pinned `v1.862.0` | To find the flows that a later Windmill would refuse |
| `HarnessEnv` | Environment variables, by name, that every harness process starts with beside its base environment: settings and secrets that steps and a host plugin read as process variables. Each `EnvValue` holds a `Value`, or `ValueEnv`, the name of a variable of the engine's own environment. `Secret` marks a secret, and `ProcessOnly` hides the variable from every step ([The harness environment](#the-harness-environment)). | None | When steps or a host plugin read settings or secrets from their environment |
| `HarnessHelloTimeout` | How long the engine waits for the hello of each harness process that it spawns, from the process's start. A harness says hello once it has loaded the bundle's copies of its host-provided modules and the host plugin. A process that misses it is killed, and its start fails with an error that names this setting ([The hello bound](#the-hello-bound)). | `DefaultHarnessHelloTimeout`, 10 s | When the bundle's host-provided modules or host plugin take seconds to load |
| `Host` | Opens the runtime in [host mode](#host-mode) | Nil | Only for host mode |

A `Variable` holds its `Value`, and `Secret` marks a secret. With
`Ciphertext`, the value is [Windmill](../docs/glossary.md#windmill)
ciphertext, which windmill-lite never
decrypts: a step that reads it fails as Windmill fails a secret that it
cannot decrypt. A step can update a variable through Windmill's
[job](../docs/glossary.md#job) API,
and later runs of the runtime read the new value.

### Job identity

`Identity` sets the variables that a job's environment carries of its
instance and user, and a run's `RunOptions.Identity` replaces the fields
that it sets for that run
([platform interface](../docs/design/0007-platform-interface.md#job-identity)).

| Field | Job variables |
|---|---|
| `Workspace` | `WM_WORKSPACE`, `WM_ROOT_WORKSPACE` |
| `Username` | `WM_USERNAME` |
| `Email` | `WM_EMAIL`, `WM_END_USER_EMAIL` |
| `PermissionedAs` | `WM_PERMISSIONED_AS`; empty means `u/<Username>` |
| `BaseURL` | `WM_BASE_URL` |
| `WorkerGroup` | `WM_WORKER_GROUP` |

- **A job is in its run's workspace**, `windmill-lite` when neither the
  runtime nor the run sets one. A run that names `windmill-lite` and one
  that names none are so in one workspace.
- **The job API's workspace.** Its authenticated routes answer `401` for
  a call whose path names another workspace than the step's. The `jobs_u`
  routes (the job reads, the root lookup and the result polls) find no job
  in another workspace. A step finds only the jobs of its workspace's runs:
  the jobs of another workspace's runs answer as unknown ids, there and in
  flow user state and a resource read's `job_id`.
- **A hook's `WM_WORKSPACE`** (`InvocationEnv`) sets the workspace of a run
  without a configured one, as it always did, but not that of a run with
  one.
- **The resource store and the result cache** key a run's entries under
  its workspace.
- **A run's ID of another workspace.** `Run` refuses a run whose
  `RunOptions.ID` a job of another workspace holds, running or ended and
  still kept, so runs of two workspaces never share a job id.
- **A run that a step dispatches** takes the identity of the step's run. A
  `parent_job` or `root_job` of another workspace's run is unknown to it.
- **The JSON form**, which host mode uses, names the fields `workspace`,
  `username`, `email`, `permissioned_as`, `base_url` and `worker_group`
  (`DecodeIdentity`).

`ReadCache` is a [deviation](../docs/glossary.md#deviation): Windmill reads
a resource or variable again for each step and each call. The
[equivalence contract](../docs/design/0001-equivalence-contract.md#5-named-deviations)
names it, and the [trace](../docs/glossary.md#trace) of a run with it
lists `D21`.

### The harness environment

`Options.HarnessEnv` gives every harness process that the runtime spawns
environment variables of the host's, by name. Step code and a
[host plugin](../docs/glossary.md#host-plugin) read them as process
variables, as Windmill's workers pass the variables that they are
configured with to each job process
([WA-2](../docs/semantics/client-api.md#wa-2)). Empty, the default, a
process starts with its base environment alone
([internal/harness](../internal/harness/README.md#the-base-environment)).

- **The value.** An `EnvValue` holds a `Value`, or `ValueEnv`: the name of
  a variable of the engine's own environment. `Open` reads each such
  variable once, however many entries name it, so they all get one value.
  In a Go host, that is the host process's environment, which `Open`
  leaves as it is.
- **A step** reads them under its invocation's own variables. Its reserved
  `WM_*` variables, its script's own `envs` and what a host plugin's
  `invocationEnv` returns win for that invocation. On Windmill, a worker's
  configured variables win over a script's own `envs`
  ([WA-4](../docs/semantics/client-api.md#wa-4)).
- **A native step** (`nativets` or `//native`) reads none of them. Its
  `process.env` is built from its base URLs and its invocation's own
  variables, such as what `invocationEnv` returns, never from the process
  environment.
- **A host plugin** reads them when it loads, and in its hooks.
- **A process-only entry** (`ProcessOnly`) is hidden from every
  invocation that does not set the name itself, and code outside every
  invocation reads the process's value
  ([Process-only entries](#process-only-entries)).
- **Every spawned process.** A `fresh` runtime's processes, one for each
  step, take them too. Host mode refuses them: it spawns no harness
  process, and the host's environment is its own.
- **No value is repeated.** The engine writes no entry's value to a
  trace, a warning, an error or the diagnostics writer itself.

`Secret` marks a secret. The engine then replaces each occurrence of its
value, and of each line of a value that spans lines, with `[secret]` in
what it passes on besides the host's data in a run's requested result. It
masks the value also as a Go quoted string (`%q`) and `JSON.stringify`
write it.

A warning's text, and each plain text of a trace, is also masked where
its JSON encoding would hold the value, as a run's warnings and trace are
sent. That covers a value that spells a line feed as `\n`, and one that
the escape of an ampersand begins. Other encoded fields fall under the
escape limit below.

A secret's value never leaves the engine through data that a harness
process produced, or through the engine's own messages: its errors, its
diagnostics, its warnings, and the data fields of traces and results.
Each is masked in full, in its final form, the errors of `Open`, `Run`
and `Close` included.

The requested result is the exception: it is the host's data, so a step
that returns the secret returns it there, while its copy in the trace,
and each error in the result, is masked.

Text that a caller adds around a returned error is the caller's to mask;
the plugin command masks its own final output
([Secrets by reference](../cmd/windmill-lite/README.md#secrets-by-reference)).

The engine does not promise to alter, and a host that marks entries as
secret should choose them knowing it:

- identity that the host supplies and the engine echoes back: module
  ids, site paths, contract paths, run ids and labels. Where masking
  does no harm, such as a run's id, it is masked all the same;
- the protocol's fixed words and structure: status values, which keep
  one of their values, field names, and the punctuation between texts
  masked apart;
- a value that appears only through the escape sequences that the JSON
  encoder writes, such as one that starts with `u0026`, the tail of the
  escape for `&`, beyond the warnings and trace texts checked above;
- the replies that grpc-go's transport writes itself, such as one that
  echoes the caller's own request or one about a response's size.

A refusal while the entries resolve masks the secret values known by
then: literal ones, and each reference that a secret entry names, however
an entry first read it. Host mode refuses `HarnessEnv` before any check
that quotes another option.

In a text with `%XX` escapes, such as a URL, it masks the value as written
and the span that decodes to it. It finds both on the text as it is, so
that one secret as written cannot hide a longer one as decoded, and
secrets that overlap become one mask.

In a text, a mask can make a secret with the text beside it, as a secret
that starts with `]` does with the text after the mask. So the engine
reads what it masked again until a round changes nothing, and masks a
secret that crosses a mask's edge with all of that mask. After 32 rounds
it masks the whole text, or the whole part of a long line.

The engine masks:

- every line that the engine writes to `Diagnostics`, as a whole: a
  secret that a line's own words, such as the process and stream that
  prefix an output line, make with what follows is masked too;
- the error of a harness process that fails to start, which can name
  its executable: as `Open` returns it, masked as a whole, as a run fails
  with it, and in the pool's line in `Diagnostics`;
- the harness processes' output lines, which go to `Diagnostics`, and the
  errors that quote them, such as that of a process that exits before its
  handshake. A line longer than 64 KiB goes in parts; a secret that a
  part's end splits is masked on both sides, as written or
  percent-encoded;
- an escaped step's log tail, which its error quotes: the last 600
  characters of its log, which may start inside a secret. A leading piece
  of 3 bytes or more that ends a secret is masked too, with any whole
  secret that it starts;
- a run's warnings: their codes, messages and the keys of their counts,
  as written and as JSON encodes them, where keys that mask alike add
  their counts;
- the errors of the host plugin, those of its declaration's checks
  included, and a run's latched error ([Latched errors](#latched-errors));
- the errors in a run's requested result, where the trace places them.
  That is the whole result when it is an error (`Trace.ResultOrigin`): of
  a failed run, of a flow that carried on past it, or read from the
  result cache. Otherwise it is each error inside it
  (`Trace.ResultErrors`), such as a tolerated branch's error in a
  branchall's array. A step's copy of an error, returned as data, is the
  host's data;
- the trace: its result, each step's arguments, result, carried value and
  late output, and its platform calls, their paths and queries as sent
  and as decoded. That holds for the trace that `Run` returns and for
  those and the records that hooks get;
- a flow run's run-end answer (`Result.Answer`), a JSON value that the
  host plugin's process produced. An answer that holds no secret stays
  as the plugin wrote it. An answer of `null` whose text holds a secret,
  such as one of `ull`, becomes the string `[secret]`: it is still an
  answer, never none;
- each of those JSON values also as stored, the text that payloads and the
  requested result give, which spells numbers in plain decimal and orders
  keys its own way;
- in those JSON values, their strings as decoded. An object or array
  equal to a secret that is a JSON document becomes `[secret]`, however
  each is written, numbers by exact value. So does the smallest part where
  a secret still shows, compactly or as written with any spaces around it.
  That is a number, the part of a string or key under it, such as a quoted
  secret, or an object or array across its tokens.

A JSON value that masking changes is written compactly. What it found no
secret in keeps its tokens as written, escapes included, so that two keys
that decode alike, such as lone surrogates, stay apart. A key or string
that held a secret is written from its decoded text, also when its mask
reads as before.

A secret can show only in the value's stored text, such as across a
number that the stored text spells in plain decimal. Masking then marks
the same places in the value as written, whose other tokens stay as they
were.

A later round can find a secret only by masking the stored text itself,
read compactly too, as when a number's stored spelling meets a character
that only the compact reading escapes. The value then returns as that
stored text, masked, so each of its tokens is as jsonval stores it:
`1e-8` reads `0.00000001`, and keys are in its order.

Masking can make a secret, as when a mask's quote meets the next token.
So the masked value is read again, as it is and as stored, until a round
changes nothing. An error masked whole whose mask would join the data
beside it in a secret is written as `null`. If one still crosses its edge,
the object or array around both is masked and read in turn.

The rounds stop after 32. Each error, and each object or array that one
gave way to, is then masked whole, or written as `null` if its mask would
join a secret, and the rest is kept. Only if a secret shows still is the
whole value masked.

The mask is the string `[secret]`, so a secret that its text holds, such
as `cre`, shows in every mask; masking does not go on for it.

`Result.Result`, the result that the host asked for, keeps the value in
its other parts, a skipped run's result included. It loses only an object
or array that an error's mask gave way to, or, in the last case above, the
whole value. The steps' arguments and the hooks' answers keep it as the
engine runs them.

A host's result cache (`Results`) stores no step result in which masking
finds a secret, judged on the result itself as decoded, also a secret that
reads like its mask. So a runtime that shares the cache with other
secrets, or none, never reads one there.

No result cache, the runtime's own included, stores a result that holds
a secret that its run read from the real Windmill
([Remote reads](#remote-reads)). It also misses an entry that an
earlier engine wrote, which does not name every error in its result,
when that result holds a secret: the step runs again.

#### Latched errors

A latched error whose text holds a secret can keep its type as step
code's latch (`wl.latch`), a `HostCallError` or an `around` wrapper's
error. Its message is masked as its whole text reads it, after the words
that its type writes before the message. It keeps its type when that text
then shows no secret outside a mask.

Any other error, such as a Go hook's own type latched through
`RunHandle.Latch`, comes back as an error with the masked text. So does
one of those three whose words, or its words with the mask, show a secret.
It still matches the original error and its chain with `errors.Is`. But
`errors.As` does not see through it, since the original holds the secret.

`Open` refuses an entry that names a variable that the engine sets itself:

| Name | Why |
|---|---|
| A name that starts with `WM_` | The job's reserved variables, which the engine sets for each invocation ([WA-4](../docs/semantics/client-api.md#wa-4)) |
| `BASE_URL`, `BASE_INTERNAL_URL` | The engine gives each step the [platform facade](../docs/glossary.md#platform-facade)'s origin as `BASE_URL`, and the stock client prefers `BASE_INTERNAL_URL` to `BASE_URL` |
| `PATH`, `HOME`, `TZ`, `FORCE_COLOR`, `DO_NOT_TRACK`, `BUN_INSTALL_CACHE_DIR`, `BUN_RUNTIME_TRANSPILER_CACHE_PATH`, `NODE_PATH` | The base environment sets them, from the engine's own environment where it has them. Set `PATH`, `HOME`, `TZ` or `NODE_PATH` there. |
| An empty name, or one with `=` or a NUL byte | No process environment can carry it |

`Open` also refuses a value with a NUL byte, an entry with both `Value`
and `ValueEnv`, and one whose `ValueEnv` is not set. Each refusal names
the entry, never a value. A process-only entry may also have a name that
starts with `WM_`, and `BASE_INTERNAL_URL`; the rest of the table holds
for it.

#### Process-only entries

An entry with `ProcessOnly` set belongs to the harness process alone. Code
outside every invocation reads it, and every invocation's view of the
environment hides it, unless the invocation has a value of its own for
the name.

- **The use.** A
  [host-provided module](../docs/glossary.md#host-provided-module) that
  wraps a platform client, such as the stock `windmill-client`, reads its
  base URL and token once, as the bundle's copy loads at the process's
  start. Process-only `BASE_INTERNAL_URL`, `WM_TOKEN` and `WM_WORKSPACE`
  point that copy at the real platform, as a host points its own instance
  in host mode. Each step's own client keeps the platform facade.
- **What reads it.** A host plugin and the host-provided modules' copies
  as they load, the plugin's hooks, and other code that runs outside every
  invocation. An `around` wrapper runs inside its step's invocation, so it
  sees the step's view. A `fresh` runtime's processes register the copies
  too, and take no plugin.
- **What a step sees.** No path that the harness's view of the
  environment covers shows the entry: a read, a test of its presence or an
  enumeration. Nor does the environment of a child process or a worker
  that the step starts without one of its own
  ([The Bun harness](../harnesses/bun/README.md#process-only-variables)).
- **A step's own value.** A name that the invocation sets reads as the
  invocation's value: the engine's `WM_TOKEN` and `WM_WORKSPACE`, which
  every invocation has, its script's `envs`, what `invocationEnv` returns,
  and its own writes. A native step reads no process variable anyway.
- **A `worker_threads` `Worker`** that the step starts without an
  environment gets none of these names, as without process-only entries.
  A child process and a web `Worker` get the step's own values.
- **The names.** A process-only entry may be named `BASE_INTERNAL_URL`, or
  start with `WM_`. `Open` refuses `BASE_URL` for it, with a text of its
  own, since steps and `fresh` processes read the facade's origin there.
- **The welcome** of every spawned process names the process-only
  entries, in every module state. Their values reach the process only in
  its environment.
- **The harness runtime** must hide them. With a process-only entry, `wl`
  starts each harness process with `--process-only`, and the handshake
  refuses one whose hello does not offer the `process_only` capability. A
  runtime of an earlier release, which a bundle may be built with, does
  not offer it, and would hide nothing.
  - `Open` fails when it starts a harness process, as for a host plugin's
    declaration, and so does each run that needs one, with `harness
    rejected: harness_mismatch: a harness spawned with process-only
    environment variables must offer the process_only capability`.
  - A run that needs no harness process, such as a flow of identity
    steps, is served.
- **Host mode** refuses a process-only entry, as it refuses every entry:
  the host is the harness, and its environment and its client are its own.

It is not a sandbox. These still read a process-only value:

- code that a step runs outside its invocation: what runs in a process
  scope that it captured, a `WebSocket` listener on Bun 1.4.3, and a
  module that it imports at run time from a file outside the bundle;
- a child process that such code starts, and a web `Worker` that it starts
  without `env`. A `worker_threads` `Worker` started there without `env`
  gets no process-only variable, since the welcome has claimed them by
  then; one that the plugin or a host-provided module starts as it loads,
  before the welcome, gets them;
- a read that bypasses the view, such as of `/proc/self/environ` on Linux,
  or of `/proc/<pid>/environ` by another process of the same user.

A package that the build keeps external, which a step and a host-provided
module or the plugin resolve to the same file at run time, is one
instance. Whichever loads it first configures it, and the copies load
first, at the process's start. The build's `host_module_shared_dependency`
warning does not cover such packages. Keep the platform client inlined in
steps, as the build does by default
([The Bun harness](../harnesses/bun/README.md#process-only-variables)).

### The harness pool

`Options.Pool`, a `PoolOptions`, sets the pool of a `warm` runtime's
harness processes, by the rules of the
[harness protocol ADR](../docs/design/0004-harness-protocol.md#pooling-processes-the-engine-spawns).
Its zero value keeps one process in service, with no cap, started on the
first step or earlier for a host plugin ([Open](#open)). A `fresh` runtime
and host mode have no pool, so `Open` refuses a `Pool` that is not zero
there.

| Field | What it sets | Default |
|---|---|---|
| `Min`, `Max` | How many processes the pool keeps serving, and how many may serve. A process that is tainted, because an abandoned step of its own still runs, or that leaves for a recycle trigger, does not count toward `Max`. | 1 and 1 |
| `Cap` | The steps in flight in each process. A step's calls to the host plugin do not count. | No cap |
| `LagThreshold` | The event-loop lag past which a process is busy with a CPU-bound step: the next step goes to another process, which starts if the pool is below `Max`. A negative value turns this off. | 250 ms |
| `RecycleTimeout` | How long a leaving process may drain, after its last step in flight, before it is killed | 5 s |
| `Recycle.RSS`, `Recycle.Samples` | A process whose heartbeats report a resident set of `RSS` bytes or more `Samples` times in a row is replaced | Off; 2 heartbeats |
| `Recycle.Modules` | A process that has run steps of more distinct scripts than this is replaced. The step of the one more still runs there. | Off |
| `Recycle.UnsettledRun` | A process is replaced when a host plugin hook that the runtime stopped waiting for still runs, holding its run unsettled, this long after that run ended. While the run runs, the hook does not count, and neither does `onRunSettled`, whose run has settled. | Off |
| `Recycle.HeldAge` | A process is replaced when its host plugin reports, at a heartbeat, a resource held this long after its run ended (`heldAge`, [the Bun harness README](../harnesses/bun/README.md#host-plugins)). A plugin that reports nothing never trips it. | Off |
| `MaxLive` | The processes alive at once, each from its start until its exit. No process starts while `MaxLive` are alive. `Open` refuses a value below `Max`. | No bound |
| `WarmStart` | `Open` starts `Min` processes, and returns once `Min` serve, their handshakes done. A bundle with no step has no pool, so nothing starts. | Off |
| `PinRuns` | Pins every run of the runtime, as `RunOptions.Pin` pins one ([Pinned runs](#pinned-runs)) | Off |

- **A replaced process** takes no new steps, and its replacement starts
  beside it, outside `Max`. It leaves once no step is in flight in it. One
  process leaves for a trigger at a time: another that trips meanwhile
  keeps serving until the first has exited.
- **A threshold is not a cap.** The pool samples the resident set at each
  heartbeat, every second, and a process can grow past it between two of
  them, or while it waits to leave. Size the container from `MaxLive`
  times the measured peak of one process, plus the engine's own.
- **`MaxLive` does not change routing.** A step goes at once to a serving
  process that can take it, and waits only when none can and the process
  that it needs cannot start.
- **The cap is a [deviation](../docs/glossary.md#deviation),**
  [D15](../docs/design/0001-equivalence-contract.md#5-named-deviations):
  steps that wait on each other can wait until their timeout under a cap.
  The [trace](../docs/glossary.md#trace) that `Run` returns for each flow
  run of a runtime with a cap lists `D15`.
- **Which trigger.** `Runtime.Processes` returns a snapshot of the pool:
  a `ProcessHealth` for each process from its admission until its exit.
  It holds the process's `PID`, the `HeldAge` that its host plugin last
  reported, and in `Recycle` the trigger that it tripped: `rss`, `modules`,
  `unsettled_run` or `held_age`.
- **`Serving`** says whether the pool's ordinary routing may give the
  process new work now. It promises neither its exit nor an end to its
  steps: a live run pinned to it keeps starting steps there. A process out
  of service for an abandoned step serves again only once its last such
  step ends and the pool is short of its maximum without it; otherwise it
  drains.
- **A process that trips the last two** also writes a line to
  `Diagnostics` that names the bound. The line is best effort: one that
  would wait behind 64 others, of any pool, is dropped, and a later line
  only counts it.

#### Pinned runs

A [pinned run](../docs/glossary.md#pinned-run) keeps one process, so that a
host plugin can keep the run's state there. `PinRuns` pins every run,
those that steps dispatch included, and `RunOptions.Pin` one. A `fresh`
runtime and host mode refuse both.

- **Where its calls go.** The run's first step or host-plugin call goes to
  a serving process, never one that is tainted, leaving for a trigger or
  surplus. Every later one goes there while that process lives, even when
  it lags, is tainted or leaves for a trigger. The cap still applies: a
  step of the run waits for a slot there.
- **What it holds.** The process does not leave while the run is live.
  After the run's end, its late hook calls, such as `onRunSettled`, still
  go there while the process can answer, draining or not, but no longer
  hold it. A run that never ends holds its process until its hard
  deadline, so give pinned runs one.
- **An id used again.** A later run with the same id has a pin of its
  own, or none, while the earlier run's late calls keep to its process,
  or, for an unpinned run, to the ordinary routing. A pinned run is
  refused with `ErrRunInFlight` while a live pinned run, such as one that
  a step dispatched, has its id: a dispatched run has it from its
  dispatch, before a delayed start.
- **When its process ends.** A step in flight there fails as a process
  that dies fails it. The run's next step or host-plugin call latches the
  run with `ErrPinnedProcessLost`, and the step does not start.

### The hello bound

`Options.HarnessHelloTimeout` bounds how long the engine waits for the
hello of a harness process that it spawns, from the process's start. Zero
means `DefaultHarnessHelloTimeout`, 10 s.

- **What it covers.** Before its hello, the Bun harness extracts the
  bundle's assets, and loads the bundle's copies of its host-provided
  modules and the host plugin. A bundle with many large host-provided
  modules can take longer than 10 s to load on a busy machine, and then no
  process starts.
- **Where it applies.** It bounds every process that the runtime spawns:
  the pool's, a `fresh` runtime's process for each step, and each
  replacement, after a recycle trigger or a failure.
- **When it trips.** The engine kills the process, whose start fails with
  `harness sent no hello within <bound>; Options.HarnessHelloTimeout raises
  this bound`, then the process's last lines of output. `Open` fails when
  it starts processes: a warm start, or the first process of a runtime with
  a host plugin. Otherwise the run whose step needed the process fails, and
  the step does not start.
- **Its values.** `Open` refuses a negative bound. Host mode spawns no
  harness process, so it refuses any bound but zero.
- **When to raise it.** A start that fails this way, with no error in the
  process's last lines of output, was still loading. Set the bound above
  the time that the load takes on that machine under its usual load. A
  longer bound only delays the failure of a process that never says hello.

### Job ids on a real Windmill

windmill-lite's job ids name no job of any Windmill instance. The stock
clients still send a step's `WM_JOB_ID` as `parent_job` and its
`WM_ROOT_FLOW_JOB_ID` as `root_job` when the step dispatches a script or
calls `runFlow`. With `ForeignWindmillOrigins`, the harness removes those
links from a step's request to a listed origin, in every module state and
in host mode:

- It acts on a request under `/api/w/{workspace}/jobs/run/`, the path of
  Windmill's dispatch, that goes through the harness's `fetch`, a native
  step's included.
- It removes each `parent_job` and `root_job` query parameter whose value
  is one of the step's own job ids: its `WM_JOB_ID` or
  `WM_ROOT_FLOW_JOB_ID`, as the engine set them. The rest of the request
  stays as the step sent it, and so does a link whose value is neither of
  those two, whichever variable the step took it from.
- A request that does not go through `fetch` keeps its links, such as one
  from a child process or over a socket that the step opens.
- `Open` compares origins as URLs do, so `https://Windmill.example.com:443/`
  names `https://windmill.example.com`.
- `Open` fails on a value with user information, a query, a fragment or a
  path, or with a host that the harness's URL parser refuses or reads as
  another. It reads a host that ends in a number as that parser does: as an
  IPv4 address of up to four decimal, octal or hex parts, so `http://127.1`
  names `http://127.0.0.1`.
- `Open`'s error names the value's position in the list and the reason,
  never the value, which could hold a secret.
- A host with a character outside ASCII reaches the harness whole, and so
  does a name in its `xn--` form. The harness's URL parser maps it as it
  maps a request's URL, so `http://１２７.0.0.1`, in fullwidth digits, names
  `http://127.0.0.1`. A host that the parser refuses cannot be a request's
  host, so the harness leaves it out of the list and writes a diagnostic
  line.

The [platform interface ADR](../docs/design/0007-platform-interface.md#async-dispatch)
gives the reason. To send a step's dispatch through windmill-lite instead,
with a token that no step sees, use `RemoteWindmill`
([Remote dispatch](#remote-dispatch)).

### Remote dispatch

`RemoteWindmill` names a real Windmill. A step's dispatch of a target that
is not a root of the bundle starts there when one of `DispatchTargets`
matches it, and the step gets Windmill's job id
([platform interface](../docs/design/0007-platform-interface.md#remote-dispatch)).

```go
rt, err := wl.Open(bundle, wl.Options{
	Identity: wl.Identity{Workspace: "prod"}, // the real Windmill's workspace
	RemoteWindmill: &wl.RemoteWindmill{
		URL:             "https://windmill.example.com",
		Token:           os.Getenv("WINDMILL_TOKEN"),
		DispatchTargets: []string{"f/jobs/*", "u/admin/report"},
	},
})
```

| Field | What it sets | Default |
|---|---|---|
| `URL` | The base URL: http or https, with an optional path prefix under which the API is at `/api`. A trailing slash is ignored. | None, required |
| `ServerVersion` | The operator's statement of Windmill's version when the server gives only its edition ([Guarding the connection](#guarding-the-connection)) | `""`: require a numbered reply with `Guard` |
| `Token` | The bearer token for jobs, reads and version checks. Jobs belong to its user. On Windmill 1.898.0 and later, give it `resources:read` and `variables:read` beside its run scope for general dispatch; only a `$res:` argument holding a `$var:` was measured with that token. With the run scope alone, each argument reference silently becomes "not resolved" text and the job still succeeds; a path-scoped grant covers only some arguments ([WA-51](../docs/semantics/client-api.md#wa-51)). | None, required |
| `DispatchTargets` | The patterns of the targets that go there. `*` means every target that is not a root of the bundle, a hash included. Any other pattern is a script's or a flow's path in which each `*` stands for any characters but `/`, such as `f/jobs/*` | None; required unless `Reads` is on |
| `Reads` | Whether the resources and variables that no local source holds are read there ([Remote reads](#remote-reads)) | `false` |
| `Guard` | Exact paths and validated versions ([Guarding the connection](#guarding-the-connection)) | `nil`: off |
| `Timeout` | How long each request waits for its answer, never longer than the dispatching step | 30 s |
| `HTTPClient` | The client that sends the requests, such as one with a proxy or its own TLS settings. The runtime uses a copy that never follows a redirect. Its transport must not send a request again on its own, as one that buffers the body could; Go's transports, HTTP/2 included, never resend a dispatch's body. The runtime cannot tell when it sends, so a dispatch counts as possibly sent once it has it, and any failure is a `504`. | A client of the runtime's own, over HTTP/1.1 |

**What a step sees.**

| Dispatch | Answer |
|---|---|
| A root of the bundle | It runs in the runtime, as always |
| Another target that a pattern matches | Windmill's answer, unchanged: `201` with the job id, or Windmill's own error |
| Another target that no pattern matches | `501`, `dispatch target not in bundle: <target>`, which fails the step |
| A request that was never sent: one of a step that has ended, or, with the runtime's own client, a refused connection | `503`, `remote windmill unavailable: …` |
| A request that may have been sent, with no whole answer | `504`, `remote windmill: dispatch outcome unknown: …` |
| An answer that holds the token, or that is larger than a step's reply carries (about 384 MiB) | `502`, `remote windmill: the answer to …` |

- **The request.** The step's body goes byte for byte, and its `tag`,
  `scheduled_in_secs`, `parent_job` and `root_job` as the step sent them;
  any other query parameter is dropped, as the local dispatch ignores it.
  The runtime removes `parent_job` and `root_job` when their value is one
  of the step's own job ids, in any spelling of its UUID, and keeps any
  other. It follows no redirect, and sends each dispatch once.
- **Polls and job reads.** `waitJob`, `getResultMaybe`, `getResult`, the
  job reads and the root lookup of a job that the runtime started there go
  to the same Windmill, with the step's path and query, and the step gets
  Windmill's answer. The runtime remembers the latest 4,096 such jobs of
  each workspace scope, and 65,536 in all.
- **The workspace.** The request goes to the workspace of the step's
  path, its run's workspace. Set `Identity.Workspace` to the real
  Windmill's.
- **Writes.** Once a dispatch may have been sent, the run reports
  `MayHaveMutated`. A script run reports `Started` once its invocation
  was sent, which covers its dispatches.
- **The token.** The runtime keeps it in memory only. It masks it as it
  masks a secret value, so no step, harness process, error, trace or
  diagnostic line holds it.
- **The deviation.** A job dispatched without a link that survives, as
  the stock client's are, is a root of its own there. One whose step
  named another parent or root keeps that link. The runtime never cancels
  such a job: each flow run's trace lists `D25`
  ([equivalence contract](../docs/design/0001-equivalence-contract.md#5-named-deviations)).
- **What `Open` refuses**, naming the field and never the value:
  - a `URL` that is not http or https, or that has user information, a
    query or a fragment;
  - an empty `Token`, or one with a control character;
  - neither `DispatchTargets` nor `Reads`, or a pattern that is empty,
    starts with `/`, or holds `?`, `[`, `]`, a backslash, a space or a
    control character;
  - a pattern without `*` that names a root of the bundle;
  - a negative `Timeout`.

### Guarding the connection

Set `Guard` on `Options.RemoteWindmill` to limit the token's use through
this connection. For example, to allow one remote resource and the
variable it references, use these fields in `wl.RemoteWindmill`:

```go
Reads: true,
Guard: &wl.RemoteGuard{
	Resources: []string{"f/demo/settings"},
	Variables: []string{"f/demo/region"},
	Versions:  []string{"CE v1.2.3"},
},
```

List the exact numbered versions you validated. The guard sends `Token`
to `/api/version`. A token limited to a workspace can get only the
edition, just like an invalid token ([OR-1](../docs/semantics/oracle.md#or-1)).
By default, `Open` refuses such a reply.

windmill-lite 0.14.1 is the first version with `RemoteWindmill.ServerVersion`.
Set `ServerVersion: "CE v1.2.3"` beside `Guard`, using the actual edition
and version from `Guard.Versions`. Set `Options.Identity.Workspace` and
turn on `Reads`.

The first listed resource, or the first variable if you list no
resources, must exist in that workspace. The guard checks it with the
token whenever Windmill returns only the matching edition. If you list
a new state path, put an existing resource first.

**The operator vouches for the version.** While Windmill gives only its
edition, windmill-lite cannot detect an upgrade within that edition.
Check the version before each start and update `ServerVersion` with
each upgrade. When `Open` relies on your statement, it writes one line
to `Options.Diagnostics`.

An empty path list allows no remote reads of that kind. Each path is relative, without
wildcards or `.` or `..` segments. `DispatchTargets` must also be exact.

`Open` checks static references against the lists and the local sources
available then. A provider that answers only during a run cannot satisfy
that check. At run time local answers still take precedence. The guard
refuses unlisted remote reads and exists checks, and all remote resource
listings, with `403`.

List a new state path in `Resources` if the client calls `setState`.
It checks existence before creating the state locally.

`Open` requires a successful version check. If a recheck gets no usable
reply, the runtime blocks remote reads and starts and checks every 5 s.
A successful check restores access and the usual 60 s interval.

Even a listed numbered reply must match `ServerVersion` when you set it.
`Runtime.RemoteVersionFailure()` reports an unlisted version or a
contradiction once, then rechecks stop. Open a new runtime to resume
reads and starts.

Runs can still poll jobs the dispatcher remembers.
See the [guard contract](../docs/design/0007-platform-interface.md#guarding-the-remote-connection)
for the detection bound on numbered replies, permission fields and scope.

### Remote reads

With `Reads` on, each resource and variable that no local source holds is
read on the real Windmill of `RemoteWindmill`, with its token
([platform interface](../docs/design/0007-platform-interface.md#remote-reads)).
`DispatchTargets` may be empty. With a [guard](#guarding-the-connection),
the requests below depend on its checks.

```go
rt, err := wl.Open(bundle, wl.Options{
	Identity: wl.Identity{Workspace: "prod"},
	RemoteWindmill: &wl.RemoteWindmill{
		URL:   "https://windmill.example.com",
		Token: os.Getenv("WINDMILL_TOKEN"),
		Reads: true,
	},
})
```

**Where a read is answered.**

| Source | With `Reads` |
|---|---|
| A run's own `RunPlatform` values, the host plugin's providers, `Options.Resources` and `Options.Variables` | First, as always |
| The resource store's entries that steps wrote | Next, as always |
| The bundle's copy of the sync folder's resources and variables | Not read |
| The real Windmill | Last |

- **Every run.** The order holds for a flow run, a script run
  (`KindScript`) and a run that a step dispatches locally. The host
  plugin's providers answer each of them through a binding of the run's
  own, so a provider's failure latches that run. A flow run's own
  `RunPlatform` never reaches a run that it dispatches.
- **The workspace.** A step's job-API read goes there in its caller's
  workspace: the run's identity's, or else the step's `WM_WORKSPACE`,
  which an `InvocationEnv` hook may set. The references inside the record,
  the exists checks and the listing go there too. A worker's `$res:` and
  `$var:` arguments read in the run's workspace.
- **The record, interpolated here.** The runtime fetches the record as
  Windmill stores it, `resources/get` or `variables/get`, and interpolates
  it as a local value, so the raw read, the client's interpolated read and
  a worker's `$res:` and `$var:` arguments keep their own rules. A secret
  variable stays secret. A record that is not the API's record of the
  path in that workspace, such as an error object with status 200, is a
  `502`.
- **One record lookup per path and run.** A run keeps the record of its
  first successful lookup of a resource or variable path in a workspace,
  found or missing, and answers its later reads of that path from it. A
  failed lookup is not kept, and the listing and the exists checks go
  there at each call; a run that a step dispatches locally looks the path
  up again. Each flow run's trace lists `D26`
  ([deviation](../docs/design/0001-equivalence-contract.md#5-named-deviations)).
- **Sent as they are.** The resource listing (`resources/list`, with
  `resource_type`, `page`, `per_page` and any other query) goes there, and
  so do the exists checks of a path that no local source holds. The step
  gets Windmill's answer unchanged. Without `Reads`, the listing answers
  501.
- **Writes stay local.** No write goes there. An update of a variable or
  a state that only the real Windmill holds answers 404. So the stock
  client's `setState`, which checks that the state exists first, fails on
  a state that only the real Windmill holds.
- **Errors.** Windmill's own error answer reaches the step, its `501`
  included, and a read that got no answer is a `503` or a `504`. An answer
  that holds the token, is too large or is not a record is a `502`, as is
  a reply built from the records that is larger than a step's reply
  carries. A worker argument fails with that error, not as a missing
  path, and a read never sets `MayHaveMutated`.
- **Remote secrets are masked.** A run masks the value of each secret
  variable that it read there, from that read on, as it masks the secret
  `HarnessEnv` entries. That covers the trace and its resolved arguments,
  the hooks' records, the warnings, the errors and the plugin's run-end
  answer; the requested result keeps it, but for its errors. A step's
  output lines to `Diagnostics` are masked with the host's secrets alone.
- **Dispatched runs and the result cache.** A run that a step dispatches
  locally masks its own reads. Its errors reach the dispatching step
  masked with them, through the result polls and the job reads, a
  flow's tolerated last failure included; results without an error stay
  as they are. No result cache stores a result that holds such a secret,
  so a run that the cache answers never shows one that it did not read.
- **The token** is handled as for a dispatch: no step, error, trace or
  diagnostic line holds it, and an answer that holds it never reaches a
  step.

### The resource store

Steps write resources of type `state` through the job API, as the stock
client's `setState` does, and the runtime keeps them in its
`ResourceStore`. Every read finds the host's and the bundle's resources
first, then the store's entries, without a cache. A step cannot change or
delete a resource that the host or the bundle provides: that call answers
501.

- With `ResourceStore` left nil, each runtime makes a memory store, which
  `Close` releases with its entries. A read that reaches the store after
  the release fails as an outage of the store; one that got its entry
  before returns it.
- `NewMemoryResourceStore` returns a memory store that the host keeps:
  its entries live as long as the host holds it, and only the runtimes
  given it see them. The trace of each flow run on a memory store lists
  `D24`, a
  [deviation](../docs/design/0001-equivalence-contract.md#5-named-deviations):
  Windmill keeps them in its database. A root script's run has no trace.
- The package [`wl/redisstore`](redisstore/README.md) is a store on
  Redis, which runtimes in several processes share and which lasts as long
  as Redis keeps its data; its runs list no `D24`. The guide
  [Choosing a resource store](../docs/resource-stores.md) compares the two
  stores and says how to set Redis up.
- A host's own store implements `ResourceStore`. Its contract is the doc
  comment in
  [internal/platform/resourcestore.go](../internal/platform/resourcestore.go),
  which `wl.ResourceStore` aliases. The package
  [`wl/storetest`](storetest/README.md) holds the contract's tests, and
  `storetest.Run` runs them on a store.
- When a store fails, the step's call answers 500, `Internal: windmill-lite:
  the resource store failed: <err>`, and the run's warnings also get one
  with the code `resource_store_failed`. So does a read of the run's own, such as a
  `$res:` argument, whose step then fails with the same error. A missing state is never what a failure
  reads as.

## Run

`Run(ctx context.Context, path string, args json.RawMessage, opts RunOptions) (*Result, error)`
runs the flow at `path`, or with `Kind: KindScript` the root script, with
`args`, a JSON object. Empty `args` mean `{}`. `Run` is safe for
concurrent use: the runs of a runtime share its harness processes, its
platform services and its expression engine.

`Run` returns an error only when the run could not start:

- the runtime is closing (`ErrClosed`);
- a run of the runtime with the same `opts.ID` is in flight
  (`ErrRunInFlight`); the id is free again once that run returns;
- the bundle has no such flow or root script;
- `args` is not a JSON object, or cannot be stored;
- a [selector](../docs/glossary.md#selector) of `opts.Hooks` is not well
  formed (`ErrSelector`) or is
  ambiguous (`ErrAmbiguousSelector`).

The context bounds the run. When it ends, the run ends with status
`canceled`, and Windmill's default reason and canceler. A context
canceled with a `*wl.Cancellation` cause (`context.WithCancelCause`) names
its own reason and canceler.

### RunOptions

| Field | What it sets | Default |
|---|---|---|
| `Kind` | `KindFlow` or `KindScript`. A root script runs as a script job. | `KindFlow` |
| `ID` | The run's job id. Steps read it as `WM_FLOW_JOB_ID`, a script as `WM_JOB_ID`. | A new UUID |
| `Seed` | Fixes the run's shuffles of the orders that Windmill leaves unspecified, and its retry jitter | A random seed |
| `Hooks` | The run's [hooks](#hooks) | None |
| `Platform` | The run's own resources, variables and secret resolver ([Per-run platform data](#per-run-platform-data)) | The runtime's |
| `PreWriteDeadline` | A deadline that applies until the run's first write is approved ([Budgets](#budgets)) | None |
| `Clock` | The clock of every sleep and retry delay: `wl.RealClock`, or a `*wl.RecordClock` that returns each wait at once | The real clock |
| `Jitter` | The source of the retry jitter. `SeededJitter(seed)` fixes it. | One seeded with `Seed` |
| `Identity` | The run's own [job identity](#job-identity): each field that it sets replaces the runtime's for this run's jobs | The runtime's |
| `Data` | The run's data, any JSON value, which the host plugin reads as `wl.run.data` ([Host plugins](#host-plugins)). JSON null means none, and data that is not JSON, or has other whitespace than JSON's around it, refuses the run. `Run` copies it, so the buffer may be reused once `Run` returns. | None |
| `Pin` | Pins the run to one `warm` process ([Pinned runs](#pinned-runs)) | Off |
| `Limits` | The run's own limits: `MaxInFlight`, `MaxArgsBytes`, `MaxHeldBytes` and `Bytes` ([Budgets](#budgets)) | None |

A script run uses only `Kind`, `ID`, `Identity`, `Data`, `Pin` and
`Limits`. The other fields apply to flow runs.

### Result

| Field | What it holds |
|---|---|
| `ID` | The run's job id |
| `Status` | How the run ended (table below) |
| `Result` | The final result as Windmill stores it: the flow's result, or the script's result or failure value |
| `MayHaveMutated` | `true` once the run's first write was approved ([Budgets](#budgets)), in a failed run too. The approval counts even when what prepares the launch after it, such as `InvocationEnv`, stops the job. A flow step's dispatch that may have been sent to a real Windmill sets it too ([Remote dispatch](#remote-dispatch)). A script run leaves it `false` and reports `Started`. |
| `Trace` | For a flow, the [trace](../docs/glossary.md#trace): for each call site what happened and why, with timings, and the platform calls that the steps made before the run ended. Each call is a `PlatformCall`: the step's site; the request's method, path and query, without its headers or body; the route that it matched, empty when none did; and the answer's status. `nil` for a script. |
| `Warnings` | The run's warnings, such as an error that no step owns, or the work that a step left behind when it settled. Each is a `Warning` with a code and a message, and no warning changes the run's status. |
| `Latched` | For a `latched` run, the error that was latched |
| `CancelCause` | For a `canceled` run, why it was canceled (table below); empty otherwise |
| `Started` | For a script run, `true` once the script's invocation was sent to a harness process, whose writes windmill-lite cannot see. `false` when the script never ran, such as on a cache hit or a deadline that passed before the send. A flow run leaves it `false`. |
| `Answer` | For a flow run, the JSON text of the run-end answer that the host plugin's `onRunEnd` returned ([Host plugins](#host-plugins)). `nil` means no answer, and the text `null` an answer of JSON null, unless a secret entry's mask changed it ([Host plugins](#host-plugins)). `encoding/json` leaves a `nil` answer out. |

| Status | Constant | Meaning |
|---|---|---|
| `success` | `StatusSuccess` | The flow or script succeeded. |
| `failure` | `StatusFailure` | The flow or script failed. `Result` holds the error value. |
| `canceled` | `StatusCanceled` | The run's context ended, or a deadline passed, or `Close` canceled it. |
| `skipped` | `StatusSkipped` | A step's early stop with `skip_if_stopped` ended the flow. |
| `latched` | `StatusLatched` | A hook, a provider, a step or the engine [latched](../docs/glossary.md#latch) an error. `Latched` holds it. |
| `halted` | `StatusHalted` | A halt hook ended the run. |

A canceled run's `CancelCause` names one cause. Every cause keeps the
status `canceled` and the `Result` that Windmill stores: a flow's
`Canceled` error, or a root script's stored failure value, whatever ended
the script. For example, that is the killed job's `ExecutionErr` when the
cancellation stopped the job, an invalid entrypoint's error when the script
failed before its job ran, or the step's own error when it failed just as
the cancellation came.

| Cause | Constant | What canceled the run |
|---|---|---|
| `deadline` | `CauseDeadline` | Its context's deadline passed. |
| `pre_write_deadline` | `CausePreWriteDeadline` | `RunOptions.PreWriteDeadline` passed before the first write was approved. |
| `canceled` | `CauseCanceled` | Its context ended otherwise, such as with a `*wl.Cancellation` cause. |
| `closing` | `CauseClosing` | `Close` canceled it. |
| `flow_timeout` | `CauseFlowTimeout` | The flow's own wall-clock limit passed ([FX-52](../docs/semantics/execution.md#fx-52)). |

## Hooks

`RunOptions.Hooks` gives a run its [hooks](../docs/glossary.md#hook) as Go
callbacks. The [host hooks ADR](../docs/design/0008-host-hooks.md) gives
their full rules and the reasons for them.

- Every field is optional.
- A hook that returns an error [latches](../docs/glossary.md#latch) the
  run with it. A hook can also call `RunHandle.Latch`.
- A hook makes a step fail only through an `Outcome` with `Failed` set,
  never by returning an error.
- The engine can call the hooks of one run from several goroutines at
  once, for the iterations of a parallel loop.

| Field | When the engine calls it | What it can do |
|---|---|---|
| `Intercept` | When a matching site would launch its job, after `skip_if`, `mock`, its arguments and its timeout are decided | Answer for the job. Each `Interceptor` holds a `Selector`, and either a `Static` result or a `Func` that returns the `Outcome` or declines. Only the first matching interceptor is asked: when it declines, the real job runs, and no later interceptor is tried. |
| `RewriteArgs` | When a matching site launches its own job | Return the arguments, a JSON object, that the step runs with. Each `ArgRewriter` holds a `Selector` and the `Func` that returns them. Every matching rewriter runs, in order, on what the one before returned, and an error stops the chain and latches the run. When the arguments change, the trace keeps them as they were before and after. |
| `OnModuleStart`, `OnModuleEnd` | At the start and end of every module, nested ones and iterations included | Observe. `OnModuleEnd` gets the site's `StepRecord`. `OnModuleEndAt`, a list of `Selector`s, narrows it to the modules that one of them matches; empty, it observes every module. |
| `HaltBefore`, `HaltAfter` | Before a matching module's first attempt, or once it has its final outcome and the run would start something other than a failure module | End the run with status `halted` |
| `InvocationEnv` | Before each [invocation](../docs/glossary.md#invocation) runs | Set or delete variables of the invocation's job environment |
| `OnRunEnd` | Once the run's outcome is decided | Add warnings to the run. It cannot change the status, and must not change the trace. It gives the run no answer: only a host plugin's `onRunEnd` does ([Host plugins](#host-plugins)). |
| `OnRunSettled` | Once every invocation that the run abandoned has settled, which may be never | Release the resources that step code can reach |
| `WriteCapable`, `BeforeFirstWrite` | Before the first write-capable site launches a job | Veto the write ([Budgets](#budgets)) |
| `FatalErrorNames` | When a module fails | Latch the run instead of retrying or continuing ([Budgets](#budgets)) |

A step's record (`StepRecord.Hooks`) and the trace's deviations name the
hooks that acted. They use the IDs of the
[host hooks ADR](../docs/design/0008-host-hooks.md#the-hooks): `H1` for an
interception, `H2` for a rewrite, `H7` for a fatal error name, `H8` for a
halt, `H10` for the record clock, and `provided` for a provided site.

### Selectors

A [selector](../docs/glossary.md#selector) (`wl.Selector`, the host
contract's type) names the call sites that a hook applies to.

- `{Flow, Module}` names the module with that id in any module list of the
  flow. The modules inside a loop or a branch belong to their enclosing
  flow.
- `{Script}` names every call of a script: a script step by its path, and
  an inline script by `<flow path>/<module id>`. A provided site that
  replaces such a step matches too.
- `Occurrence` picks one module when its id is repeated in one module
  list. Without it, `Run` fails with `ErrAmbiguousSelector`.
- `Iterations` or `Branches` limit a module selector to those iterations
  or branches of the innermost loop or branch around the site.

A hook gets the call site that it acts on as a `Site`. A `Site` holds the
site's typed path, a `SitePath` such as `m:a/i:2/m:b`
([site paths](../internal/conformance/README.md#site-paths)); the flow
whose module list holds the module; the module's id; and, for a leaf, its
script's path.

### Providers

A [provided site](../docs/glossary.md#provided-site) runs with its own
input transforms, `skip_if`, `mock`, `stop_after_if`, retries and
`continue_on_error`. When it launches, its provider answers in place of
the job that its target would have run.

- The host contract gives each provided site a static value or a provider
  name. `Options.Providers[name]` is a `wl.Provider`: it gets a `Call` with
  the site's stored arguments, and returns an `Outcome`, once for each
  attempt.
- A provider cannot decline. Returning `false` latches the run with
  `ErrProviderDeclined`, and the run fails closed.
- The site's record has `Ran` set, no job, and `provided` among its hooks.
- An argument computed from a secret `flow_env` entry is stored sealed, as
  an `$encrypted:` value that only the engine opens. An interceptor's or a
  rewriter's `Call` holds it sealed; a provider gets it in clear.

### Per-run platform data

`RunOptions.Platform` gives one flow run its own platform data, which a
host can choose from the run's data, for example per tenant.

- `Resources` and `Variables` replace the runtime's at the same paths, for
  this run only. A step's variable update changes the run's own variable,
  or the runtime's where the run has none.
- `Resolve`, when set, is the run's secret layer. Each resource value and
  each secret's plaintext passes through it after interpolation. A raw
  resource read does not.
- The run's argument resolution, `flow_env`, expression helpers and its
  steps' job-API reads answer from this data.
- The job registry, flow user state, object store and result cache stay
  the runtime's. The runs that a step dispatches read the runtime's data
  and the host plugin's providers, never this run's own.

## Budgets

A budget limits a run. Every budget is off unless the host sets it,
except the host plugin's timeout, which is 60 s by default. The
engine checks the context and the deadlines at every module boundary,
iteration, sleep and retry delay.

| Setting | What it limits | What happens when it trips |
|---|---|---|
| The run's context (`ctx`) | The whole run: its cancellation and its hard deadline | The run ends `canceled`, with `CancelCause` `deadline` at the deadline. |
| `RunOptions.PreWriteDeadline` | The time before the run's first write is approved | The run ends `canceled`, with `CancelCause` `pre_write_deadline`, and its context's cause is `ErrPreWriteDeadline`. After the approval, the deadline no longer applies. |
| `Hooks.WriteCapable` and `Hooks.BeforeFirstWrite` | The first write: the first job of a write-capable site, or a write-capable subflow call | An error from `BeforeFirstWrite` vetoes the write and latches the run. Parallel launches wait for that one verdict. After an approval, `Result.MayHaveMutated` is `true`, also in a failed run. |
| `Hooks.FatalErrorNames` | The error names that skip retries, `continue_on_error`, `skip_failures` and `skip_failure` | The run latches with a `*FatalError`, and the trace lists `H7`. |
| `RunOptions.Clock` set to a `*wl.RecordClock` | The time of sleeps and retry delays | Each wait is recorded and returns at once, and the trace lists `H10`. |
| `Options.PluginTimeout` | Each call to the host plugin | The run latches with `ErrHostCallTimeout`, unless its context ended first. A late `onRunEnd` adds a `plugin_error` warning instead, and a late `onRunSettled` goes to the diagnostics. |
| `RunOptions.Limits.MaxInFlight` | The flow run's steps in flight at once. Its parallel branches and iterations wait for a slot, as jobs in the queue, before their timeouts start. | Nothing trips. The trace lists `D15`, since steps that wait on each other can wait until their timeout. |
| `RunOptions.Limits.MaxArgsBytes` | The size of the run's arguments, as given to `Run` | `Run` returns `ErrRunArgsTooLarge`, and nothing runs. |
| `RunOptions.Limits.MaxHeldBytes` | The bytes of the stored values that the engine holds for the run: its arguments and each job's stored result, a cached one included, at their stored size | The run latches with `ErrRunMemoryLimit` and starts nothing more. A script job whose arguments alone pass it latches before it runs. |
| `RunOptions.Limits.Bytes` | What the run's steps reserve with `wl.reserve(bytes)`, wherever they run | The reservation rejects in the step with a `RangeError` that says how much is left. |
| `Options.Limits.Bytes` | What every run's steps reserve together, the steps of runs that steps dispatch included | The same, naming the runtime's total. |

**Reservations.** A step, or a host plugin's `around` wrapper, calls
`wl.reserve(bytes)` for data that it holds, such as a source it
downloads. A reservation must fit the run's `Bytes` and the runtime's
total, when they are set, and returns when the step's invocation
settles; with neither set, it takes nothing. A shared process has no
measure of one run's heap, so the limits count only what the engine holds
and what steps reserve.

The host decides which sites are write-capable, and the first-write gate
covers only those. An interception, a provided site, a mock or a skipped
module launches no job, so it is never a write.

**Order.** At a module's start, the engine checks the latch, then
cancellation and deadlines, then halts. At its completion, it checks the
latch, then cancellation, then fatal error names, then Windmill's own
decision to continue. The
[host hooks ADR](../docs/design/0008-host-hooks.md#the-hooks) gives the one
exception, for an error stop that coincides with a cancellation.

## Errors

Test a sentinel error with `errors.Is`, and a typed error with
`errors.As`. Other errors of `Open` name the file or option at fault, such
as a missing `HarnessRuntime` or one of another digest.

| Error | Where | What it means | What to do |
|---|---|---|---|
| `ErrEngineVersion` | `Open` | Another engine version built the bundle. | Build the bundle with the engine of your `wl` version ([What you need](#what-you-need)). |
| `ErrPart` | `Open` | `Options.Part` names no part of the bundle, names none of a bundle with parts, or names one of a bundle without parts. The error names the bundle's parts. | Select one of the bundle's parts, or none for a bundle without parts. |
| `ErrUnsupported` | `Open` | A flow uses a feature that the engine does not run yet. The error names it. | Change the flow, or run it on Windmill. |
| `ErrMissingProvider` (`missing_provider`) | `Open` | The host contract names a provider that neither `Options.Providers` nor the host plugin has. | Register the provider. |
| `ErrClosed` | `Run` | `Close` has begun. | Open a new runtime. |
| `ErrRunInFlight` | `Run` | A run of the runtime with the same `RunOptions.ID` is in flight, or, for a pinned run, a live pinned run that a step dispatched has it. Nothing ran. | Use another id, or wait for that run to return. |
| `ErrSelector` | `Run` | A selector does not name exactly one of a module and a script, or a script selector has `Occurrence`, `Iterations` or `Branches`. | Fix the selector. |
| `ErrAmbiguousSelector` (`ambiguous_selector`) | `Run` | A module selector names an id that a module list repeats. | Add `Occurrence`. |
| `ErrProviderDeclined` (`provider_declined`) | `Result.Latched` | A provider declined. | Make the provider answer every call. |
| `*FatalError` | `Result.Latched` | A module failed with one of `Hooks.FatalErrorNames`. It holds the site, the error's name and the failure value. | Handle the failure in the host. |
| `*HostCallError` | `Result.Latched` | A host plugin's hook threw or gave a wrong answer (code `plugin_error`), or the plugin lacks the hook (`unknown_hook`). | Fix the plugin. |
| `ErrHostCallTimeout` (`host_call_timeout`) | `Result.Latched` | A host plugin's hook did not reply within `Options.PluginTimeout`. | Make the hook faster, or raise the timeout. |
| `ErrPinnedProcessLost` (`pinned_process_lost`) | `Result.Latched` | The process of a pinned run ended while the run was live, and the run then started a step or called the host plugin. | Run it again: its state in that process is gone. |
| `ErrRunMemoryLimit` (`run_memory_limit`) | `Result.Latched` | The run's stored values passed `RunOptions.Limits.MaxHeldBytes`. | Raise the limit, or make the steps return less. |
| `ErrRunArgsTooLarge` | `Run` | The arguments are larger than `RunOptions.Limits.MaxArgsBytes`. Nothing ran. | Pass smaller arguments, or raise the limit. |
| `ErrPreWriteDeadline` | The cause of the run's context, which hooks see with `context.Cause` | The pre-write deadline passed before a first write was approved, so no write-capable site launched a job. It wraps `context.DeadlineExceeded`. | Retry only if the steps that ran are safe to repeat: steps that the host did not mark write-capable may have had effects. |
| `*HandshakeError` | `Open`, in host mode | The runtime refused the host, or the host's connection ended first. `Code` is a reject code. | See the codes below. |

A step that calls `wl.latch(error)` latches its run too, and so does a
host plugin's `around` wrapper that fails. `Result.Latched` then holds
that error.

| Reject code | Constant | Meaning |
|---|---|---|
| `workdir_not_writable` | `RejectWorkdirNotWritable` | `Host.Workdir` is not a directory that the runtime can write. |
| `workdir_mismatch` | `RejectWorkdirMismatch` | `Host.Workdir` is not the host's working directory. |
| `engine_refused` | `RejectEngine` | The runtime cannot serve the bundle at all, for example because another engine version built it or it does not verify. The message gives the reason. |

## Inspect and close a runtime

`BuildInfo()` reports what the runtime opened:

| Field | What it holds |
|---|---|
| `BundleDigest` | The digest of the bundle's manifest |
| `EngineVersion` | The runtime's engine version, which built the bundle |
| `BunVersion`, `EsbuildVersion` | The Bun that built the scripts, and the esbuild of the codebase scripts, if any |
| `HarnessRuntimes` | The digests of the harness runtimes that the bundle was built for, by harness class |
| `ModuleState` | The module state in effect |
| `SharedCode` | Whether the steps run the bundle's shared code: the bundle has it, and the steps run `warm` ([shared module code ADR](../docs/design/0013-shared-module-code.md)). A run's trace records it too (`Trace.SharedCode`). |
| `Contract` | The host contract that the bundle was built with, as JSON, with all its parts |
| `Part` | The part that the runtime opened, or empty for a bundle without parts |
| `Deviations` | The deviations in effect: the manifest's, or the opened part's, with those of the module state in effect |
| `NonconformantRuntime` | The bundle was built on a Bun other than 1.4.3. |

- `PlatformOrigin()` is the origin at which the steps reach the runtime's
  [platform facade](../docs/glossary.md#platform-facade). A step reads it
  as `BASE_URL`, and a native step also as `BASE_INTERNAL_URL`. A `warm`
  or host-mode process reaches it through its
  intercepted `fetch`, and a `fresh` process over loopback TCP.
- `Done()` is closed when host mode ends, and is `nil` outside host mode.
- `Close()` stops admitting runs, cancels the runs in flight with the
  reason `the runtime is closing` by `windmill-lite`, and waits for them.
  Then it stops the harness processes, the facade and the expression
  engine, and removes the runtime's temporary directories. It takes at
  most 10 s, and returns an error if a run is still in flight then.
  `Close` is idempotent and safe to call while runs start.

## Host mode

In [host mode](../docs/glossary.md#host-mode), the steps run in the
process of the host that started the engine, and that host submits the
runs. `windmill-lite host` is such an engine, and the
[Bun host SDK](../harnesses/README.md) starts it. Use `Options.Host` only
to write another such engine.

- The bundle must be a directory, which the host loads too.
- Steps run `warm`: `ModuleState` `fresh` and `Options.Plugin` fail
  `Open`. `HarnessRuntime` and `Bun` are not used.
- `Open` completes the handshake with the host before it returns. When
  `Open` fails, it refuses the host with the reason.
- `Host.Refuse` refuses the host for an engine that fails before `Open`.

| `Host` field | What it sets |
|---|---|
| `Conn` | The engine's end of the socket to the host: file descriptor 3 of `windmill-lite host` |
| `Children` | The channel on which the host announces its steps' child process groups, file descriptor 4. `nil` means that they come on `Conn`. |
| `Workdir` | The working directory that the host passed. It must be a directory that the runtime can write, and already the host's working directory. Required. |
| `SkipArgsFile` | The host's statement that its own code never reads `args.json` in `Workdir`. For a bundle none of whose scripts can read the file, the runtime then writes none. |
| `KillAfter` | The time without a frame from the host after which the runtime kills the host with `SIGKILL`. Zero means 30 s, and a negative value turns the watchdog off. |
| `Parts` | The host's statement that it serves bundles with parts: it registers the part's host-provided modules alone, and loads the bundle's plugin only for the part's plugin part. `Open` refuses a bundle with parts without it, before the handshake. The Bun host SDK makes it with the `host` command's `-host-parts`. |

The [Bun host SDK](../harnesses/bun/README.md#host-mode-and-the-host-sdk)
describes host mode from the host's side, and the
[harness protocol ADR](../docs/design/0004-harness-protocol.md#host-mode)
gives the protocol.

## Host plugins

A [host plugin](../docs/glossary.md#host-plugin) gives hooks and providers
in TypeScript. The
[Bun harness README](../harnesses/bun/README.md#host-plugins) describes how
to write one.

- `Options.Plugin` names the plugin's module. Every `warm` harness process
  loads it, and `Open` starts the first process to read the plugin's
  declaration. A `fresh` runtime refuses a plugin. In host mode, the
  plugin is the host's.
- A bundle built with a plugin of its own (the host contract's `plugin`)
  loads it as if `Options.Plugin` named it, a bundle with no step
  included. `Open` refuses such a bundle when `Options.Plugin` names
  another, and in a `fresh` runtime.
- **A bundle with parts.** The opened part's processes load the part of
  the bundle's plugin that the part names, and no other part's. A part
  that names none never loads the plugin module, and may take
  `Options.Plugin` ([Parts](#parts)).
- A process loads its plugin after the native realms have taken the web
  APIs: a `fetch` wrapper that the plugin installs at load reaches ordinary
  steps, and no native step.
- The runtime checks the declaration's selectors as it checks a Go host's.
  Each provider that the host contract names must be in
  `Options.Providers` or in the plugin, not in both. Otherwise `Open`
  fails, or in host mode the host is refused with `plugin_mismatch`.
- A run's own `RunOptions.Hooks` come first, then the plugin's. This holds
  for a plugin's write-capable selectors, `beforeFirstWrite` and fatal
  error names too.
- A plugin's `around` wrappers run a step inside them, in the step's
  invocation; the Bun harness README describes them.
- **Run data.** The plugin's hooks and `around` wrappers read a run's
  `RunOptions.Data` as `wl.run.data`, frozen; step code reads `undefined`.
  The data reaches each process that the run uses with the run's first
  frame there, and the process drops it once the run has settled. In host
  mode it is the `data` run option of the host's `run`.
  - It is one run's own: a run that reuses the `ID` of one that has
    returned but not settled reads its own data, or none, never the
    other's. A run that a Go hook starts with the hook's context reads
    its own data too, or none.
- A plugin's `resource` and `variable` answer after the run's own
  platform data and before the runtime's.
- A failed `onRunEnd` adds a `plugin_error` warning, and a failed
  `onRunSettled` goes to the diagnostics. Every other failed hook latches
  the run, unless the run's context ended first.
- `onRunEnd` is called for a run whose context ended too, canceled or past
  a deadline. Its call is bounded by the plugin timeout alone.
- **The run-end answer.** A plugin's `onRunEnd` may return
  `{ warnings?, answer? }`, and a flow run's `Result.Answer` then holds the
  answer's JSON text, whatever the run's status
  ([the Bun harness README](../harnesses/bun/README.md#the-run-end-answer)).
  A secret entry's value in it is masked
  ([The harness environment](#the-harness-environment)), which can turn
  an answer of `null` into a string, but never into none.
  - A run has no answer when `onRunEnd` returns warnings or nothing,
    fails, gets no reply within the plugin timeout, or cannot reach a
    pinned run's process. A failure adds its `plugin_error` warning.
  - An answer whose JSON text is longer than `MaxRunEndAnswerBytes`
    (1 MiB) is dropped. The run keeps the hook's warnings, and gets a
    `plugin_error` warning after them that names both sizes.
  - A reply that the harness protocol's message limit cannot carry with
    its answer arrives without it, with the answer's size. The run keeps
    the hook's warnings and gets a `plugin_error` warning that names the
    size. When the size does not fit beside the warnings either, the
    warnings arrive alone, and the run gets a `plugin_error` warning that
    its answer did not fit.
  - A Go host's hooks, `RunOptions.Hooks` and a run's hooks on a host's
    connection, give no answer: they run in the host's own process, which
    holds their state already.
- A Go hook always gets the whole trace. A plugin's run-end hooks get the
  trace in the form that its declaration asks for.

## Parts

A bundle built from a host contract with
[parts](../docs/glossary.md#part) holds several parts, and a runtime opens
one, which `Options.Part` names
([parts ADR](../docs/design/0014-parts.md)):

```go
rt, err := wl.Open("app.wlb", wl.Options{HarnessRuntime: "harness-runtime", Part: "ingest"})
if errors.Is(err, wl.ErrPart) {
	log.Fatal(err) // it names the bundle's parts
}
if err != nil {
	log.Fatal(err)
}
defer rt.Close()
```

- **The part's program alone.** `Open` checks that the program is the
  part's, by its contract and its roots, before any process starts.
- **Its roots alone.** A run starts only at one of the roots that the part
  lists. Any other path fails as one that names no root, before anything
  of the run starts. Inside a run, the flows that a root calls run nested,
  as before.
- **Its cached results.** The result cache's keys hold the part, so a
  `Results` store that two parts' runtimes share keeps their entries
  apart. One part's runtimes share theirs.
- **Its processes** register the part's host-provided modules alone, and
  call the plugin's function of the part's plugin part alone. Another
  part's hooks, providers, `around` wrappers and setup never run in them.
  Each process's handshake names the part, and the engine refuses one
  that names another part or none.
- **Its harness runtime.** Before any process starts, `Open` checks that
  the runtime's `capabilities.json` lists `parts`. A runtime of an earlier
  release, which lacks it, would load every part's host-provided modules.
- **`Options.Plugin`** is refused beside the part's plugin part. A part
  without a plugin part takes it, as a bundle without a plugin does,
  unless it is the bundle's own plugin module, by its path, a link or a
  copy. That is refused before any process starts.
- **One path.** `Open` makes `Options.Plugin` absolute and clean once,
  checks that path, and passes it to the harness. A plugin file that it
  cannot read, for that check, is refused.
- **A bundle without parts** refuses `Options.Part`, and opens and runs as
  before.

`Open` checks the part's providers: each is in `Options.Providers` or in
the part's plugin part, not both, and each is in one of them. For a part
without a plugin part, and with no `Options.Plugin`, the check runs before
any process starts. A plugin's providers are known only once it has
loaded. So with a plugin part, the check runs after the part's function
has run, as for a plugin without parts.

## Garbage collection

A Go program that embeds `wl` runs the engine in its own process, so the
engine's garbage collection follows the program's setting (`GOGC`,
`debug.SetGCPercent`). A host-mode engine follows the `GOGC` of the host
that started it. At Go's default, 100, the engine collects when its heap
reaches twice what is live; at 400, five times.

`GOGC=400` against the default, measured on the embedder shapes in host
mode ([docs/benchmarks.md](../docs/benchmarks.md#the-embedder-shapes)),
as the range over the twelve workloads of each workload's median change
over paired rounds. Linux ran
[one job per architecture](https://github.com/invakid404/windmill-lite/actions/runs/41756851459)
with 5 rounds; macOS ran 3 rounds.

| Runner | p50 | Engine CPU per step | Collector CPU per step |
|---|---|---|---|
| linux/amd64 (AMD EPYC 9V45) | 0 to −15 % | −6 to −28 % | −61 to −100 % |
| linux/arm64 (Neoverse-N2) | +3 to −3 % | −1 to −14 % | −58 to −100 % |
| macOS (Apple M4) | +5 to −11 % | −5 to −25 % | −59 to −77 % |

At −100 %, no collection ran during the measured requests. The default
suits most hosts. Raise `GOGC` where the engine's CPU matters more than its
memory.

## Work on wl

This section is for contributors who change `wl`.

### Files

| File | Contents |
|---|---|
| `foreign.go` | The check of `Options.ForeignWindmillOrigins`, and the one form of each origin that the welcome carries |
| `remote.go` | `RemoteWindmill`, `RemoteGuard`, the checks at open and the periodic version check |
| `wl.go` | `Options`, `PoolOptions`, `RecycleTriggers`, `DefaultHarnessHelloTimeout`, `Resource`, `Variable`, `ResultCache`, `ResourceStore`, `MemoryResourceStore`, `NewMemoryResourceStore`, `Runtime`, `Open`, `BuildInfo`, `PlatformOrigin`, `Processes`, `ProcessHealth`, `Close`, `Version`, and `ErrUnsupported`, `ErrEngineVersion`, `ErrClosed`, `ErrPart` |
| `run.go` | `RunOptions`, `RunPlatform`, `Result`, `Run`; the causes of a canceled run; the clock and jitter types; `ErrPreWriteDeadline`, `ErrRunInFlight`; the trace types, which alias the engine's; the executor that collects each run's platform calls |
| `hooks.go` | `Hooks` and the types of their callbacks, `Selector`, `Site`, `FatalError` and the selector and provider errors; selector matching, and the adapter to the engine's hook interface |
| `host.go` | `Host`, `Runtime.Done`, `Host.Refuse`, `HandshakeError` and the reject codes: host mode, its handshake, and the runs that it serves |
| `plugin.go` | `DefaultPluginTimeout`, `ErrHostCallTimeout`, `HostCallError`, `MaxRunEndAnswerBytes`: host plugins, their declaration as `Hooks` and `Providers`, their resources and variables, `around`, and the merge of a run's hooks with the plugin's |
| `payload.go` | The encoding of the payloads that the runtime sends to a host plugin |
| `secrets.go` | The masking of the secret entries of `HarnessEnv` in traces, hooks' records and traces, warnings and errors |
| `example_test.go` | The README's examples, compiled by `go test` |
| `storetest/` | The contract suite of `ResourceStore` ([its README](storetest/README.md)) |
| `redisstore/` | The resource store on Redis ([its README](redisstore/README.md)) |
| `plugin/` | The host's side of the go-plugin adapter ([its README](plugin/README.md)) |

### How Open works

- `Open` makes every path absolute, because harness processes run in
  directories of their own.
- It verifies a directory in place (`bundle.Verify`). It verifies and
  extracts an archive (`bundle.Extract`) into a new `<data>/bundle-*`
  directory, which `Close` removes. So a data directory that the host
  keeps opens again, however the last open ended.
- The runtime owns its platform services
  ([internal/platform](../internal/platform/README.md)). They are one
  store with the bundle's `data/` and the host's resources and variables,
  an object store in `<data>/objects`, the job registry and flow user
  state, the result cache, the facade, and the default dispatcher. The
  dispatcher runs a root that a step dispatches as a run of its own.
- Harness processes start on the first step, or at `Open` with a warm
  start: a pool of `warm` processes, or one process for each step in
  `fresh` mode, with working directories
  in `<data>/work`. Their handshake checks the harness's kind, Bun 1.4.3
  and the bundle's digest.
- A `warm` process reaches the facade through its intercepted `fetch`, and
  a `fresh` one over loopback TCP.
- `Open` compiles the program's expressions once.
  `Options.QuickJSOnly` turns off the expression pipeline's Go evaluator,
  `jsExpr` ([internal/expr](../internal/expr/README.md)).

### Platform calls in the trace

The runtime's executor maps each invocation to its run and site. The
facade hands over each platform call as soon as its answer is decided
(`Config.Answered`), before the step sees the answer.

- An invocation's run and site stay known until its run ends, because a
  call that the step did not await can be answered after the step
  settled.
- So a run's trace has every call that was answered before the run ended,
  also from a step that settled without awaiting it, or that the run's
  cancellation abandoned.
- A call answered after the run ended is not in the trace, and neither
  are the calls of the runs that the dispatcher starts.
- A dispatch, job read or poll that went to a real Windmill
  ([Remote dispatch](#remote-dispatch)) is recorded as the step's call,
  with Windmill's status. A 501 from Windmill is not marked unsupported.

### Host mode inside

`host.go` serves host mode over the
[harness protocol](../docs/design/0004-harness-protocol.md#host-mode),
with the engine's side of the protocol in
[internal/harness](../internal/harness/README.md).

- **Handshake.** The host must greet the runtime as a Bun harness that
  offers the host capability, with Bun 1.4.3 and the bundle's digest,
  from the engine's parent process. Its hello's working directory must be
  `Host.Workdir`.
- **Refusals.** When `Open` fails before the handshake, `refuseHost`
  refuses the host with `engine_refused` and the reason.
- **Runs.** Each run frame becomes a `Run` of its kind and path, with its
  id as the job id and its `intercept` entries as static interceptions.
  The run's invocations go back to the host, which runs them in the scope
  that it captured when it submitted the run.
- **Outcomes.** `run_done` carries the status, the stored result,
  `may_have_mutated`, the warnings, the trace's deviations, for a
  canceled run `cancel_cause`, and the host plugin's `answer` when the run
  has one. `run_settled` follows once the run has
  settled; a root script's run settles only after its status and cause are
  decided, since the settlement's callback releases the run's hard
  deadline. A run that `Run` refuses goes back as `refused`, or `draining`
  once `Close` has begun.
- **A run's own hooks.** `hostBudgets` turns a run frame's write-capable
  selectors, halts and fatal error names into the run's own hooks, ahead
  of the plugin's, with its pre-write deadline and record clock;
  `hostDeadline` bounds the run's context by its hard deadline.
  `checkSelectorIn` checks their selectors as a plugin's are checked, and
  a selector that fails refuses the run, naming it, such as
  `the run's haltAfter[0]`.
- **A run's identity.** A run frame's `identity` is the run's own
  [job identity](#job-identity), decoded by `DecodeIdentity`. One that it
  cannot decode, such as one with an unknown field, refuses the run with
  the reason.
- **Deadlines.** A frame without `deadline_ms` or `pre_write_deadline_ms`
  has no such deadline, and a root script's run takes only the hard one.
  `budgetDuration` converts either value:
  - 0 or less has passed: it ends that run alone before its first module,
    with the cause `deadline` or `pre_write_deadline`;
  - above 9,223,372,036,854 ms, the longest `time.Duration`, it counts as
    that duration.
- **Drain and end.** A host's `drain` is answered on the harness side:
  later runs are refused `draining`, and `bye` follows once no run is in
  flight. When the host's connection ends, `Done` closes, and the runs in
  flight are lost (`harness_lost`).

### Host plugins inside

- **Hooks.** `plugin.go` turns the declaration into `Hooks` and
  `Providers`, and `mergeHooks` puts the run's own hooks first. A static
  interception and the halts stay in Go. Every other callback sends a
  `host_call` with its hook, run, site and payload, and decodes the reply.
- **Payloads.** `marshalPayload` writes a payload as `json.Marshal` does,
  map keys sorted, but splices the stored texts of arguments, results,
  carried values and late bodies in as they are. So its escapes can differ
  from `encoding/json`'s inside a stored text (`<`, `>`, `&`, U+2028,
  U+2029), and the plugin parses the same values. `TestPayloadSplice`
  holds this.
- **`around`.** `aroundAt` puts the indexes of the plugin's `around`
  wrappers whose selectors match a leaf's site on its invocation, and on a
  script run's one job too. The harness runs the step inside them.
- **Records and traces.** `recordJSON` and `traceJSON` carry every field
  of the Go `StepRecord` and `Trace`, in snake_case.
- **The run-end answer.** A flow run's context carries a slot for its
  answer (`withAnswer`), which `Run` reads into `Result.Answer` once the
  engine returns. Only the runtime's own plugin fills it (`plugin.answers`,
  set by `usePlugin`). A run's hooks on a host's connection take the same
  decoding, and their answer is ignored.
  - A reply with `answer_bytes` and no `answer`, or with `dropped` in
    place of `warnings`, comes from a harness that could not send the
    answer within `max_message`. The run keeps the warnings and gets the
    warning of an answer over the bound, too large to send, or not fitting
    beside them. Only the runtime's own plugin reads these members,
    and an `answer_bytes` that is not an integer counts as none, so a
    broker hook's other members never fail its reply.
- **Settlement.** Every `host_call` of a run holds the run's settlement
  (`doHeld`, `engine.HoldSettlement`) until its reply, or until its late
  reply or the harness's exit when the runtime stopped waiting first. So
  `OnRunSettled`, `run_settled` and the release of the run's resources come
  after every hook of the run. A hook of a settled run is not called
  (`errRunSettled`).
- **Resources and variables.** The plugin's `resource` and `variable`
  reach their run through a `runBinding` that `engine.RunRequest.Started`
  fills, because the facade serves job-API calls outside the run's
  context. A failure or a timeout latches the run, unless the call ended
  with its context or the run's outcome was decided.

### Tests

Run `go test -race ./wl`. The tests that need Bun need `WL_BUN` and the
build helper's dependencies, and skip without them unless
`WL_REQUIRE_BUN` is set, as CI sets it
([Run the tests locally](../docs/ci.md#run-the-tests-locally)).

| File | What it covers | Needs Bun |
|---|---|---|
| `wl_test.go` | `Open`, `Run`, `BuildInfo` and `Close` on hand-written bundles that need no harness. It covers archives, data directories, the host's variables, every refusal of `Open` and `Run`, cancellation, `Close` during runs, and a late platform call that still reaches its run. | No |
| `hooks_test.go` | Every hook without Bun: interceptions, rewrites, observers, halts, run-end hooks, latches, selector checks, providers and their errors, per-run variables and the resolver | No |
| `hookcases_test.go` | The latch-precedence cases of `conformance/hooks`, through the public hooks | No |
| `host_test.go` | Host mode on a socketpair: the welcome, `run_done` and `run_settled`, refused runs, drain, `Close`, every refusal in the handshake, and per-run halts (`TestHostRunHalts`). Deadlines that have passed, which end only their run (`TestHostExpiredDeadlineEndsOnlyItsRun`), the conversion of both deadlines (`TestBudgetDuration`), and a `run_cancel`'s reason and canceler (`TestHostRunCancelReason`). A run frame's `identity`, and the runs that a malformed one refuses while the connection serves on (`TestHostRunIdentity`) | No |
| `identity_test.go` | The job identity: `Options.Identity` and `RunOptions.Identity` in the job variables, the facade's workspace check, and the keys of the resource store and the result cache. Two concurrent runs of two workspaces on one runtime and their dispatches; the default workspace named and not; a hook's `WM_WORKSPACE`; two invocations with one job id; a dispatch tracked in another workspace's ended root; `DecodeIdentity` | Yes, but `TestDecodeIdentity` |
| `cause_test.go` | The cause of a canceled run (`TestRunCancelCause`): a deadline, a passed pre-write deadline, a cancellation, `Close` and a flow's own limit. A root script's run past its deadline (`TestScriptRunCancelCause`) needs Bun | No, but for the script |
| `plugin_test.go` | Host plugins without Bun: refusals, the declaration's checks, providers, `host_call`s, timeouts, `mergeHooks`, settlement (`TestPluginCallsHoldSettlement`), the modules whose end a plugin gets (`TestPluginModuleEndAt`) and the run-end trace detail (`TestPluginTraceDetail`) | No |
| `payload_test.go` | The payload encoding against `json.Marshal` (`TestPayloadSplice`) | No |
| `settled_test.go` | The run-settlement hooks | No |
| `bun_test.go` | A real bundle in `warm` and `fresh`: platform calls in the trace, cached results shared between runtimes, cancellation, `InvocationEnv`, per-run variables, the first write and the pre-write deadline, the step API (`TestStepAPI`), plugin trace parity and `around` | Yes |
| `outside_test.go` | A bundle whose host contract lists two modules outside the [sync folder](../docs/glossary.md#sync-folder), without a host | Yes |
| `lifetime_test.go` | `Runtime.Processes` names the trigger that a warm process tripped: a host plugin's held age at the bound, and a run whose `onRunEnd` never returns past the plugin timeout, once it has ended. A run pinned to the process keeps it in the pool. Before a trip, the process serves and names none. | Yes |
| `lifetime_test.go`, the diagnostics | A warm start whose Bun is gone fails `Open`. By default its failed start's line is in `Diagnostics` when `Open` returns; with a held-age trigger set, the line can come after. | Yes |
| `harnessenv_test.go` | `Options.HarnessEnv` on real processes, `warm` and `fresh`: what a step, a native step and a host plugin read (`TestHarnessEnvReachesStep`, `TestHarnessEnvReachesPlugin`), the refused names, host mode and a script's own `envs` (`TestHarnessEnvReserved`), and the whole process environment (`TestHarnessEnvDefault`). One read serves entries that name one variable (`TestHarnessEnvReferenceReadOnce`). The `TestHarnessEnvSecret…` tests mask secrets in each text and error that leaves the engine, and keep them out of a shared cache; `TestHarnessEnvResultErrors` checks where a result's errors are. | Yes, but for the refusals, `TestHarnessEnvSecretRefusals` and `TestHarnessEnvSecretErrorPartsKeepData` |
| `plugincases_test.go` | The cases of `conformance/plugins/hooks.yaml`, through the TypeScript case plugin, named by `Options.Plugin` and built into the bundle, and through Go callbacks built from the same plugins | Yes |
| `bundledplugin_test.go` | A bundle's own plugin. Its `around` wrapper and the step share a host-provided module in 16 concurrent runs (`TestBundledPluginSharesHostModule`), and a bundle with no step starts processes for it (`TestBundledPluginWithoutSteps`). `Open` refuses it with `Options.Plugin` and in `fresh` (`TestOpenRefusesTwoPlugins`), and refuses a manifest that names a module outside the bundle (`TestOpenRefusesUnverifiedPlugin`). A `fetch` wrapper it installs at load reaches an ordinary step and not a native one (`TestPluginFetchWrapperOrder`) | Yes |
| `parts_test.go` | `TestOpenParts`: each part of a bundle of three runs its root with its own providers, `around` wrapper, `onRunEnd` and host-provided module. Its plugin setup, a `fetch` wrapper and a module that it imports, run in its processes alone. A part without a plugin part never loads the plugin module. A run of another part's root is refused as one of an unknown path. | Yes |
| `parts_test.go`, the refusals | `TestOpenPartRefusals`: every refusal of `Options.Part`, and the checks per part. They are `Options.Plugin` beside a plugin part, providers in both places or in neither, a plugin part that the module does not define, and a plugin of parts without a part. A part without a plugin runs a step in `fresh` mode. | Yes |
| `parts_test.go`, before any start | `TestOpenPartRefusesBeforeStart`, for a part without a plugin part: `Options.Plugin` that is the bundle's own plugin, by path, a path through a missing directory, link or copy, and one that cannot be read. Also a part whose file holds another part's program, under matching digests. None starts a harness process. | Yes |
| `parts_test.go`, an earlier runtime | `TestOpenPartRefusesRuntimeWithoutParts`: a bundle with parts built for, and opened with, a harness runtime without `capabilities.json` is refused, and starts no process. | Yes |
| `parts_test.go`, an earlier host | `TestOpenPartRefusesHostWithoutParts`: in host mode, a bundle with parts is refused to a host without `Host.Parts`, before the handshake, with the host told why. A host with it gets to its hello. | Yes |
| `parts_test.go`, recycling | `TestOpenPartsRecycle`: a process that the pool recycles is replaced by one of the same part, with its plugin part and modules. | Yes |
| `parts_test.go`, roots and cache | `TestPartRootsAndCache`: a flow that a part's root calls runs inside that root's run, and is refused as a run of its own; a bundle without parts runs it. A result cache that two parts share keeps their entries apart. | Yes |
| `codebaseplugin_test.go` | A bundle whose plugin esbuild built from `internal/bundle`'s fixture `testdata/codebaseplugin`: a codebase script, and a file of a codebase entry outside the folder. In 16 concurrent runs, each step reads the value that the plugin's `around` wrapper put into a host-provided module for its run, made with the entry's path alias, `define` and asset (`TestBundledCodebasePluginSharesHostModule`) | Yes |
| `aroundcontext_test.go` | An `around` wrapper that calls `next()` from a process scope that it captured at load still has the step's module evaluate, and its entrypoint run, in the step's invocation: both read the run's `WM_FLOW_JOB_ID`, and `wl.signal()` finds the invocation. A wrapper that calls `next()` in its own context keeps the store that it set around the call (`TestAroundNextKeepsInvocation`) | Yes |
| `processonly_test.go` | Process-only entries on the synthetic root `testdata/processonly`, `warm` and `fresh`, with a loopback stand-in for the real Windmill, which the host-provided module and the plugin reach (`TestHarnessEnvProcessOnly`). In the step's invocation, kept for `next()` from a process scope and a timer set at load, no path shows the entries, the inlined client keeps the facade, and a native realm is as without them. The refusals, host mode, and a runtime without the `process_only` capability, refused at each spawn (`TestHarnessEnvProcessOnlyRefusals`, `TestHarnessEnvProcessOnlyNeedsTheCapability`) | Yes, and `WL_WINDMILL_CLIENT`, but for the refusals |
| `rundata_test.go` | `RunOptions.Data` on real runs. Wrappers of an `around`-only plugin read their own run's data and steps `undefined` (`TestRunDataAroundOnly`), a hook reads it frozen (`TestRunDataHook`), and a run that a Go hook starts does not inherit it (`TestRunDataNotInherited`). The process holds it until a flow run or a script job settles (`TestRunDataReleased`), and one without a plugin gets none (`TestRunDataNeedsPlugin`). Data that is not JSON or not UTF-8 is refused (`TestRunDataRefusesInvalid`, `TestRunDataRefusesInvalidUTF8`). | Yes |
| `runendanswer_test.go` | The run-end answer of a plugin's `onRunEnd` on real runs: for every end of a flow run, null as `null`, an answer read and serialised once, and its JSON encoding (`TestPluginRunEndAnswer`). None after a throw, a timeout or a lost process (`TestPluginRunEndAnswerFailed`). Warnings alone, nothing, and values outside the form keep their result (`TestPluginRunEndAnswerUnchanged`). The bound, exactly (`TestPluginRunEndAnswerBound`), and a harness process whose message limit cannot carry the answer (`TestPluginRunEndAnswerTooLargeToSend`). | Yes |
| `rundatalate_test.go` | Run data after `Run` returns, while a plugin hook that outlived the plugin timeout holds the run's settlement. A later run of the same `ID`, with data or without, reads its own, and the earlier run's hook and `onRunSettled` read theirs (`TestRunDataReusedID`). A buffer reused once `Run` returns does not reach a new process (`TestRunDataOwnsBuffer`). | Yes |
| `store_test.go` | `Options.ResourceStore` on real steps (`TestResourceStoreOnBun`): two runtimes that share a memory store, one with its own, a failing store's warning, and `D24` in the trace; a run id in flight refused (`TestRunIDInFlight`). Without Bun: `Close` releasing its own store while readers use it (`TestCloseReleasesItsOwnStore`), and a late answer kept from a later run of the same id (`TestLateAnswerAcrossIDReuse`) | Yes, but for the last two |
| `pool_test.go` | `Options.Pool`. Without Bun: `Open`'s refusals in `fresh` and host mode (`TestPoolOptionsRefusedFresh`) and of `MaxLive` below `Max` (`TestPoolMaxLiveBelowMax`), and the cap's entry in the trace. On real steps: a second process for a step beside a CPU-bound one and under `Cap`, the module and RSS triggers (`TestWlPoolOptions`), and the warm start (`TestWarmStart`). A step reads a plugin's resource under `Cap: 1` (`TestPoolCapLeavesPluginCalls`) and while its process leaves (`TestPoolRecyclingProcessServesPluginCalls`); zero settings call the diagnostics writer as before (`TestDiagnosticsZeroSettings`) | Yes, but for the refusals and the trace |
| `hellotimeout_test.go` | `Options.HarnessHelloTimeout` on a bundle whose host-provided module takes 1.5 s to load. A shorter bound fails the warm start in `Open`, a fresh run before its step (`TestHarnessHelloTimeout`) and `Open` with a host plugin (`TestHarnessHelloTimeoutPlugin`), naming the setting. A longer one lets each succeed, even with a plugin's hello after 10 s. Without Bun: the default, the plugin's wait (the bound plus 10 s, without overflow), and the refusals of a negative bound and of one in host mode (`TestHarnessHelloTimeoutSettings`) | Yes, but for the settings |
| `pin_test.go` | A pinned run whose process is killed between two steps latches `ErrPinnedProcessLost`, and one whose process dies in its last step fails with no latch (`TestPinnedRunProcessLost`). A later run that takes an unsettled pinned run's id is routed as its own, while the earlier run's late calls keep to its process (`TestPinnedRunIDReuse`). Runs that steps dispatch take the runtime's total and pinning (`TestDispatchedRunsTakeRuntimeSettings`) | Yes |
| `pinown_test.go` | The routing choice of each run. An unpinned run's late calls after a pinned run took its id (`TestUnpinnedRunLateCallsAfterIDReuse`), and a hook's context passed to another runtime's run (`TestPinOfAnotherRuntime`). A dispatched run keeps its pin when a Run with its id is refused and its process trips a trigger (`TestDispatchedRunKeepsItsPin`) | Yes |
| `limits_test.go` | `RunOptions.Limits`: arguments refused before the run, measured as given, `D15`, `ErrRunMemoryLimit` in a flow and a script job, a negative limit (`TestRunLimits`) | Yes |
| `budget_test.go` | `wl.reserve`: two runs' own budgets, one run's budget across two processes, the runtime's total, and an `around` wrapper's reservation (`TestRunByteBudget`, `TestRunByteBudgetAcrossProcesses`, `TestRuntimeByteTotal`, `TestRunByteBudgetAround`) | Yes |
| `foreign_test.go` | `ForeignWindmillOrigins` in the welcome, and its refusals (`TestForeignWindmillOrigins`). The stock client's and a native step's dispatch to two loopback servers that stand in for real Windmill instances, in `warm` and `fresh`, with and without the option (`TestForeignWindmillLinks`, on the cases of `testdata/foreign/cases.json`). That test also needs `WL_WINDMILL_CLIENT`. | Yes, but for the first |
| `remote_test.go` | `TestRemoteWindmillOptions`: the refusals, in `Open` and as a host's `engine_refused`. `TestRemoteDispatch`, on `testdata/remote/cases.json`, `warm` and `fresh`: the stock client's and a native step's dispatches reach a loopback stand-in for the real Windmill. It checks the requests, answers and polls, a root and an unmatched target, `MayHaveMutated`, `D25`, and no token in a step's environment, result, trace or log. | Yes, but for the first, and `WL_WINDMILL_CLIENT` |
| | `TestRemoteDispatch` also runs a server that does not listen (503), one that drops the connection (504), and a run canceled while a host's client holds the dispatch, which reports `MayHaveMutated`. | Yes, and `WL_WINDMILL_CLIENT` |
| `reads_test.go` | `TestRemoteReads`, on `testdata/reads`, `warm` and `fresh`, against a loopback stand-in: the stock client's reads, listing and `setState`, a `$res:` argument, and a native step's raw read, listing, exists checks and update. Each path is looked up there once in each run, the bundle's copies never, and nothing is written there. The run lists `D26` without `D25`, and no step's environment, result, trace or log holds the token. A host variable answers first, and without `Reads` the bundle's copies do. | Yes, and `WL_WINDMILL_CLIENT` |
| | `TestRemoteReadsScope`: a host plugin answers a flow, the script and the flow that it dispatches locally and a root script, with no request; with `ReadCache`, a dispatched flow has its own. A dispatched run looks a path up again while its parent keeps its record. Overlapping runs of two workspaces, and a hook-set `WM_WORKSPACE`, each read their own. | Yes, and `WL_WINDMILL_CLIENT` |
| | `TestRemoteReadsScope` also masks a remote secret that no step returns: in the trace's resolved arguments, the hooks' records, a root script's error and a `flow_env` value. A dispatched script's or flow's error reaches its parent masked, and no result cache, the runtime's or a shared one, keeps a result that holds the secret. | Yes, and `WL_WINDMILL_CLIENT` |
| `resultpolls_test.go` | `ResultPollsForAllJobs` on the engine's own job states, with the option and without it (`TestResultPollsRealStates`, on the tree `testdata/resultpolls/`). A result larger than the job read shows answers whole, while the job read keeps its placeholder; a result that is the placeholder's text answers as itself. A canceled step's and a canceled child flow's polls answer 501, and so do those of a child flow that latched in a run that the step dispatched | Bun |
| `modulezip_test.go` | `TestModuleZip`: the files of the module zip that `go get` and `go install` download pass Go's checks, with no path that Go refuses and no size over the zip's limits ([File names that Go refuses](../conformance/README.md#file-names-that-go-refuses)). It lists the files with Git, and skips outside a Git work tree unless `CI` is set ([Run the tests locally](../docs/ci.md#run-the-tests-locally)) | No |
| `guard_test.go` | Read paths, references, cached records and checks at open, including stated versions, token checks and diagnostics. `TestRemoteGuardRecheck` uses a simulated clock and HTTP transport to test retries, recovery, refused starts and polls during a drain | No |
| `example_test.go` | Compiles the README's examples: the opening one, Remote dispatch's and Remote reads' | No |
