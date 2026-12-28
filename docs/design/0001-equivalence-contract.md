# Equivalence contract

**Status:** Accepted · **Topic:** what windmill-lite promises to match, what it
leaves out, and how unsettled findings are handled.

windmill-lite promises to match every `core` [finding](../glossary.md#finding)
under one reference configuration: a flow deployed successfully on Windmill
CE `v1.862.0`, started by path as a root job, run with enough workers, and
compared on a fixed set of observables. A known difference is an
out-of-scope feature, a named [deviation](../glossary.md#deviation) or a
restriction, any other difference is a bug, and a contested finding keeps a
stated default until the [oracle](../glossary.md#oracle) records it or the
pinned source settles it.

**Not built yet:** running chosen steps or subflows on a real Windmill
([Delegated](#4-delegated)), and the `later` findings that windmill-lite does not implement
yet, such as steps in languages other than TypeScript for Bun.

## Context

When this record was written, the
[semantics reference](../semantics/README.md) described Windmill
`v1.767.0` as 321 findings: 251 `core`, 58 `later`, 7 `out`, 5 `EE`. It
now describes `v1.862.0`
([Pinned version](../semantics/README.md#pinned-version)).
Twenty-one of them are not settled (`DISPUTED`, `needs-evidence` or `open`), and 110
question entries track what would settle them. Several findings say outright
that an equivalence decision is needed: loop collapse
([FX-46](../semantics/execution.md#fx-46)), module state
([Q-WR-19](../semantics/languages.md#q-wr-19)), jsonb ordering at the step
boundary ([Q-WR-18](../semantics/languages.md#q-wr-18)), unsupported platform
calls ([Q-WA-11](../semantics/client-api.md#q-wa-11)).

"Windmill's semantics" also needs a reference point. The same flow behaves
differently as a preview, during the deploy race or after a failed lock
([OF-3](../semantics/openflow.md#of-3),
[OF-7](../semantics/openflow.md#of-7), [CF-8](../semantics/control-flow.md#cf-8)).

## Options considered

1. **Match everything Windmill does**, platform included (queues, job rows,
   suspend). This rebuilds Windmill and defeats the project.
2. **Match data semantics against one fixed reference configuration, list
   everything else as out of scope or as a named deviation.** Chosen.
3. **Best effort**, fixing differences as users report them. This is how a
   hand-written mirror drifts; rejected.

## Decision

### 1. The reference configuration

windmill-lite matches Windmill CE `v1.862.0` running a flow that was
**deployed successfully** (the lite form, with materialised defaults and
virtual steps), started **by path as a root job**, and observed through the
API and through platform effects. For sequential work the reference is one
worker; for parallel containers it is a Windmill with enough workers that
every eligible child runs at once ([CF-7](../semantics/control-flow.md#cf-7),
[OR-5](../semantics/oracle.md#or-5)), so the interleaving of their effects is
unspecified and never compared. A fixture with blocking dispatch (a step
that waits for a job it dispatched) assumes at least two workers, as
[OR-5](../semantics/oracle.md#or-5) requires of such fixtures; two suffice
for one level of blocking, and each fixture declares the worker capacity it
needs (`oracle: {workers: n}`). Concretely:

- container skip flags take their deployed defaults
  ([OF-7](../semantics/openflow.md#of-7), [CF-6](../semantics/control-flow.md#cf-6));
- a module list whose last module sleeps or suspends gets the `<id>-v`
  identity step ([OF-17](../semantics/openflow.md#of-17),
  [FX-4](../semantics/execution.md#fx-4));
- loops collapse as on a deployed `Flow` job reading the lite form, in which
  nested bodies are stored nodes, so the deployed rules apply at every depth
  ([FX-46](../semantics/execution.md#fx-46),
  [CF-V5](../semantics/control-flow.md#cf-v5)). windmill-lite has no preview
  mode and does not emulate the full-form selection that
  `DISABLE_FLOW_SCRIPT` can force, so neither half of the
  [CF-8](../semantics/control-flow.md#cf-8) dispute reaches it;
- the reference Bun is `1.4.3`, the one windmill-lite pins for its builds,
  harnesses and hosts ([packaging](0010-packaging.md)). The CE `v1.862.0` image
  runs Bun `1.4.4` ([WR-3](../semantics/languages.md#wr-3)), and the oracle
  records that image unmodified
  ([differential testing](0011-differential-testing.md)); deviation D23 names the
  difference.

### 2. What is matched exactly

Every `core` finding in the first release, and each `later` finding once
windmill-lite implements it. The
table groups findings by area; the ranges include `later` findings, and the
reference gives each finding's scope.



| Area | Matched | Main findings |
|---|---|---|
| Flow advance | the start and completion decision list, three outcomes per module, entering the failure module at cursor `len`; cursor-0 checks (`later`) | FX-1, FX-2, FX-V2, FX-V4; FX-22, FX-49 |
| Data in scope | `flow_input`, `previous_result`, `results.<id>` routes, `flow_env`, `iter`/`iter_parent` | FX-6, FX-7, FX-10, FX-11, CF-1, CF-3, CF-19, JE-22, JE-36, JE-37 |
| Expressions | QuickJS-ng semantics, shortcuts, textual rewrites, statement mode, serialisation, error texts, limits | JE-1 to JE-46 |
| Step controls | `skip_if`, `stop_after_if` (clean and error stops), `sleep`, `timeout`, `retry` (arithmetic and jitter distribution), `continue_on_error`, `mock` | FX-17 to FX-30, FX-44, FX-V1 |
| Containers | for and while loops (sequential, collapsed, parallel with `parallelism`), `branchone`, `branchall`, subflows by path, `identity`; result shapes, failure and stop propagation | CF-1 to CF-29, CF-V1 to CF-V4 |
| Error handling | `failure_module` (when, what it sees, recovery, innermost level), error shapes and names | FX-12 to FX-15, FX-31 to FX-34, FX-47 |
| Final result | result selection, cancellation | FX-3, FX-36 (executor part), FX-38 |
| JSON boundaries | producer text versus jsonb, unspecified outer order, NUL removal at storage | FX-42, FX-48, FX-V5, JE-16, JE-44, WR-10, OR-27 |
| Bun steps | process model as observed by one step, argument binding, `Date` hydration, result serialisation, error shapes, environment, imports and bundling | WR-1 to WR-32 (core parts), WR-37 to WR-39, WR-V1 to WR-V4, WR-V8 |
| Platform calls | the `wmill` client surface the core findings cover, error bodies, the three root notions | WA-1 to WA-16, WA-31, WA-40 to WA-42, WA-V1, WA-V3 |

**Observables.** A run is compared on:

1. the final status and result;
2. per module, its status, whether it ran, the stored result, the carried
   value and, for leaves, the arguments the script received;
3. error objects, field by field, with exact message text;
4. platform effects (variables, resources, state, flow user state, object
   store, dispatched jobs) and external effects that fixtures record.

**Normalised before comparison** ([OR-14](../semantics/oracle.md#or-14),
[OR-V5](../semantics/oracle.md#or-v5)):

- job ids, replaced by the typed site path of the
  [differential testing](0011-differential-testing.md) record;
- `stack` strings, only with runtime-error provenance;
- the Rust location suffix ` @<file>.rs:<line>:<col>`, **only** in messages
  that Windmill itself generates, which windmill-lite cannot reproduce
  ([Q-FX-13](../semantics/execution.md#q-fx-13); deviation D14).
  windmill-lite records the provenance of every error it produces (generated
  by the engine, the facade or the harness, or thrown by user code), and
  its side is authoritative: the suffix is stripped from the oracle's value
  at a path only when windmill-lite's value at the same path is generated and
  the oracle's message matches a catalogue template that carries `<loc>`
  (the catalogue's notation for a location suffix). User messages are never
  stripped, so a user error that differs only in a Rust-looking suffix still
  fails the comparison. The oracle normaliser of
  [OR-14](../semantics/oracle.md#or-14) is unchanged for oracle-to-oracle
  comparisons. Every other part of a message is matched byte for byte;
- timestamps and durations.

**Unspecified on purpose.** The top-level key order of `flow_input` and of
every step's argument map is unspecified in Windmill
([FX-42](../semantics/execution.md#fx-42), [OR-23](../semantics/oracle.md#or-23)).
windmill-lite shuffles these orders with a per-run seed, so that nothing can
come to depend on an order Windmill does not guarantee. Comparisons treat
those keys as a set.

### 3. Out of scope

| Feature | What windmill-lite does | Findings |
|---|---|---|
| Durable `suspend`, approvals, resume | rejects the flow at load, unless every path to it passes through a mandatory host-provided call site ([host hooks](0008-host-hooks.md)) | FX-39 |
| Workflow-as-code scripts | rejects at load | WA-33, WR-32 |
| `aiagent` modules | rejects at load; an `ai` input transform on an ordinary step is left out of the arguments, as Windmill does | OF-9, FX-7, JE-47 |
| Queues, worker tags, `priority`, concurrency limits, debouncing, `dedicated_worker` | decoded and ignored | FX-41, OF-16 |
| The identity a flow runs as (`on_behalf_of_email`, `on_behalf_of`) and the job token scopes of a step or an AI-agent tool (`job_token_scopes`) | Ignored by default. The [remote guard](0007-platform-interface.md#guarding-the-remote-connection) refuses them. AI agents already fail at build time | OF-16 |
| A container (`forloopflow`, `whileloopflow`, `branchone`, `branchall`) as the failure module | the engine refuses the flow when it opens it, with `ErrUnsupported` (`a <kind> as the failure module (CF-31): not supported by the engine yet`). Windmill accepts it, but advances it with bookkeeping written for list positions: most such slots run their first child only, a parallel one hangs until the server's monitor cancels the flow, and some bodies never complete | [CF-31](../semantics/control-flow.md#cf-31) |
| Anonymous callers: Windmill reads a caller of the unauthenticated job routes (`jobs_u`) whose token is not valid for the path's workspace as anonymous, and answers `400` for a job that a user ran ([WA-V2](../semantics/client-api.md#wa-v2)/d's first request) | every caller is its invocation, in its run's workspace: another workspace's token finds no job on such a route, which answers as for an unknown id. Only runs of two workspaces on one runtime ([platform interface](0007-platform-interface.md#job-identity)) meet it; the reference configuration has one | WA-V2 |
| Job rows, logs as a contract, the UI | not provided; logs are captured for error tails only | WR-20 |
| `delete_after_use`, `delete_after_secs` | no effect, as in CE's asynchronous flow worker, the one CE route windmill-lite reproduces; CE's synchronous script routes, which windmill-lite does not serve, blank a job at once for `delete_after_secs` 0 and only schedule a positive delay ([OR-21](../semantics/oracle.md#or-21)/c–d) | OR-21 |
| Schedules, triggers, apps | recognised by the loader and skipped | SY-12 |
| JSON-mode sync folders (`json: true`); and, until windmill-lite supports them, multi-file (`__mod`) scripts and file and fileset resources | rejected when the loader reads the item | SY-2, SY-10, SY-13 |
| EE behaviour (codebase bundles server-side, dedicated workers, OIDC) | out unless observable on CE; see [IR, loader and validation](0002-ir-and-loader.md) for codebase scripts | WR-30, WR-36 |

A load rejection is an error of kind `unsupported_feature` naming the
feature (`suspend`, `workflow_as_code`, `aiagent`), with the message
`unsupported: <feature>`; that satisfies both policy cases, FX-39/a and
WA-33/c.

### 4. Delegated

Steps or subflows a host chooses to run on a real Windmill
([platform interface](0007-platform-interface.md)) follow Windmill's own behaviour; the
contract covers how their outcome enters the local run, not what happens
remotely.

### 5. Named deviations

Each deviation has an id and a conformance case that shows the difference.
A deviation fixed at build time is listed in the bundle manifest. One that
depends on a runtime setting the host chooses (D15, D21, D24, D25, D26,
D27, and D2's watchdog), or on what a run meets (D20), is recorded in each run's
trace that leaves the engine.

- A run's trace leaves the engine as the trace that the runtime returns
  for the run, and as the trace that its run-end hooks get.
- A run that a step dispatches gives its dispatcher only its status and
  result, so no trace of it leaves the engine.

| Id | Deviation | Why | Record |
|---|---|---|---|
| D1 | Module state survives between invocations in the default `warm` mode, and every script in a process shares one `globalThis` | per-step re-evaluation costs 0.6 to 2.1 ms per invocation for 0.3 to 1.3 MB bundles, before any dependency initialisation | [0006](0006-module-state.md) |
| D2 | A timed-out or canceled step is abandoned, not killed; its JavaScript may run on until it settles or the harness process is recycled. Its child processes are killed, each with its process group, as Windmill kills the job's group: the engine kills the groups the step announced itself, so a step that blocks the event loop cannot keep them ([WR-55](../semantics/languages.md#wr-55), milestone FU6). In host mode the engine neither recycles nor kills the host, except through the watchdog when the host's event loop stops answering; a step that blocks the event loop longer than the watchdog's threshold therefore ends the host and every run in it, even if it would have finished. In a `warm` process the engine spawned, the same watchdog kills the process and fails all its in-flight invocations; and while one step blocks a shared event loop, every co-resident invocation stalls and can reach its own `timeout`. `fresh` processes are exempt from the watchdog (case `watchdog/finite-cpu`) | one warm process serves many invocations; killing it would fail unrelated steps, and in host mode it is the host | [0004](0004-harness-protocol.md) |
| D3 | Job ids are windmill-lite UUIDs; job introspection answers from the run, not from a job table: the root lookup, and the job reads of a live run (D22 for an ended one) | there is no queue | [0007](0007-platform-interface.md) |
| D4 | The `cache_ttl` result cache is per process unless the host plugs in a shared store | Windmill's cache lives in its database | [0007](0007-platform-interface.md) |
| D5 | `nativets` and `//native` scripts run in the Bun harness under a native boundary mode, not in Windmill's V8 isolate: each invocation in a fresh JavaScriptCore realm with the native runtime's rules ([WR-40](../semantics/languages.md#wr-40) to [WR-45](../semantics/languages.md#wr-45)); what the realm cannot reproduce is listed below | one JavaScript harness, which host mode needs: a host's steps run in its own Bun process | [0004](0004-harness-protocol.md), [0002](0002-ir-and-loader.md), [0010](0010-packaging.md) |
| D6 | Module ids missing from a never-deployed folder are derived from their position, not random | reproducible bundle identity | [0002](0002-ir-and-loader.md) |
| D7 | `//nobundling` scripts are bundled at build time instead of resolving imports and installing packages at run time | a bundle must run offline; results are the same, but `import.meta`, file paths and stack text differ, as they already do between Windmill's two modes ([WR-27](../semantics/languages.md#wr-27)) | [0010](0010-packaging.md) |
| D8 | An expression attempt that hits the 20 s limit is interrupted; Windmill leaves the evaluation running on its thread | frees the CPU; the error text, the three attempts and the 5 s pauses are unchanged | §7, [JE-2](../semantics/expressions.md#je-2) |
| D9 | In a warm process, work a step leaves running after its result is cut off only as far as the settle-time fence reaches. When the invocation settles, the harness clears the `setTimeout`, `setInterval` and `setImmediate` handles it still has, aborts its requests through the `fetch` view, drops its later log writes, refuses its later platform calls, has the engine kill the process group each child process it started leads (the engine alone signals them, and only while each is still the child's, [0004](0004-harness-protocol.md) item 7), and reports all of that as left behind. What the fence cannot reach runs on: promise continuations already queued (whose effects through those channels are refused), sockets and clients the step opened itself (with the timers Bun's networking modules set for them), a child it started detached, what a synchronous child call left in the harness's own group (which the end of the process kills), and CPU work. Its late errors are recorded in its run's trace while the run has not settled, not fatal; once the run has settled no trace is read any more, and the engine keeps none for them (PS1, lever J5), the facade's Reporter of each settled invocation included. A process-level error that cannot be attributed to an invocation fails no step | Windmill cuts all of that work off at `process.exit` ([WR-2](../semantics/languages.md#wr-2)), and a detached rejection kills that step's process. In a shared process that would kill every co-resident step, and destroying a step's sockets would break the clients that module state keeps (D1). A child left in the job's process group holds a Windmill job open until it exits ([WR-55](../semantics/languages.md#wr-55)); a warm process cannot wait without letting the step's code run on, so it kills the child at settlement (an open question; `fresh` waits as Windmill does) | [0004](0004-harness-protocol.md) |
| D10 | A harness process has one working directory for all its invocations, not a fresh one per job, and every codebase entry's assets are visible there to every script; so one entry's `package.json` asset declaring `"type": "module"` also makes Bun import the default export of every CommonJS codebase module there as Node does (milestone C2b), and its `args.json` holds the arguments of its latest invocation, which a concurrent invocation's replaces (milestone PF2, [WR-5](../semantics/languages.md#wr-5)) | the working directory is process-global; Windmill gives each job its own, with only its entry's assets ([WR-1](../semantics/languages.md#wr-1)) | [0004](0004-harness-protocol.md) |
| D11 | An intercepted `process.exit` fixes the step's outcome at the call, but `finally` blocks run and a `catch` can swallow it and continue. A call made while a step module evaluates fixes the outcome of the invocation that loaded it; when the sentinel escapes the evaluation, every later invocation of the script fails with that exit too | the process must not exit; the call can only throw | [0004](0004-harness-protocol.md) |
| D12 | A host-provided module has one instance per process, shared by the host and every script that imports it | singletons that hold the host's scopes must be the host's own; Windmill inlines every import into each script's bundle ([WR-27](../semantics/languages.md#wr-27)) | [0010](0010-packaging.md) |
| D13 | Codebase scripts built as CommonJS run on Bun's CommonJS loader, not Node, and so does an ES module one whose header says `//nodejs`, which Windmill also runs on Node ([WR-50](../semantics/languages.md#wr-50)/d). Milestone C2b's cases (Node against Bun, `conformance/steps/bun/d13.yaml`) find the runtime visible (`globalThis.Bun`, `process.versions.bun`), an `_ENTRYPOINT_OVERRIDE` of `default` calling the module's default export on Bun where Node finds the whole exports object, and a `package.json` asset declaring `"type": "module"`, under which Node fails to load a CommonJS bundle that the harness runs; named exports, overrides, `__dirname`, run-time `require` of the bundle's files and assets, and the errors a script throws itself agree. Two differences are accepted as named exceptions of D13 rather than equivalence failures: **D-a**, the text of an error the JavaScript engine itself raises (a `TypeError` for reading a property of `undefined`, say) is V8's on Node and JavaScriptCore's on Bun, so a comparison that meets such a message normalises it or lists it, and none compares it across the two runtimes; **D-b**, the runtime names itself Bun wherever it identifies itself, for example in the metadata a client library sends a server when it connects, which changes no step's result | one JavaScript harness, and host mode needs the steps in the host's Bun process; Windmill runs CJS codebase bundles under Node ([WR-30](../semantics/languages.md#wr-30), [WR-50](../semantics/languages.md#wr-50)) | [0002](0002-ir-and-loader.md) |
| D14 | Messages windmill-lite generates in place of Windmill's server-side ones carry no Rust location suffix | windmill-lite has no Rust source; §2 strips the oracle's suffix only on generated messages | §2 |
| D15 | A host-set cap on in-flight invocations per process or per run. There is none by default; with one set, concurrent children that wait on each other, or parents that wait on runs they dispatched locally, can wait forever where a Windmill with enough workers completes them | a host may need to bound concurrency; the reference has no such bound | [0004](0004-harness-protocol.md) |
| D16 | A transcendental `Math` function (`Math.sin`, `Math.tan`, `Math.log`, `Math.cosh` and the like) gives what the engine build's C library gives, which can differ in the last digit from the glibc of Windmill's image. Measured on recording batch E3a's 30 values: the static musl engine (`amd64` and `arm64`) gives all of them; the glibc of CI's Ubuntu 24.04 runner differs on `Math.cbrt(10)` and macOS's libm on 6, each by one unit in the last place. Other inputs can differ on any library but the image's own | QuickJS-ng calls the C library's libm, and the release engine links musl statically ([0003](0003-semantics-placement.md)); no libm that reproduces glibc's results is vendored | [JE-1](../semantics/expressions.md#je-1), [0003](0003-semantics-placement.md) |
| D17 | A recursion fits deeper in an expression than on Windmill. Windmill stops at 1 MiB of C stack ([JE-48](../semantics/expressions.md#je-48)), where JE-48/a's recursion of depth 600 fits and one of depth 1 000 overflows. windmill-lite scales its 1 MiB to its build's C stack per call, so about 1 365 such calls fit on every build measured. A build whose calls take under 768 B keeps 1 MiB and fits more | Windmill's depth follows the frames of a compiler that its image does not fix ([Q-JE-16](../semantics/expressions.md#q-je-16)). windmill-lite fixes its own depth instead, a third above 1 000, which unscaled ran from 604 calls (GCC 15) to 1 335 (GCC 13) | [0003](0003-semantics-placement.md) |
| D18 | With shared code, a `warm` or host-mode process compiles a group's dependency modules once and gives each step module its own instance of them, so module state stays per script. Three things differ from the per-script bundle: the stack text, names and source text of dependency code; when an ES module dependency's default export is read; and unused code that another script of the group uses can run. A host opts in at build, and `fresh` runs the per-script bundles | a process that loads many step modules carrying one large dependency closure would otherwise hold a copy of the closure per module: a host measured about 59 MiB per module against a 650 MiB budget | [0013](0013-shared-module-code.md) |
| D19 | A bundled Bun script keeps a module that a `sideEffects: false` package re-exports when the package is reached through a bare import that ends in `.ts` (a package named `*.ts`, or a deep `pkg/index.ts`). At `v1.767.0` Windmill's Bun build drops that module, and the step fails with a `ReferenceError` ([WR-27](../semantics/languages.md#wr-27)/c); `v1.862.0` is not checked yet. Cases: `conformance/build/wr-27.json` | Bun 1.3.10, the image's Bun at `v1.767.0`, drops such a module whenever a build plugin's resolve filter matches the import that reaches the package; Bun 1.4.3 keeps it ([measurements](README.md#measurements-behind-the-decisions)). Windmill's import plugin filters every specifier that ends in `.ts`; windmill-lite's build helper filters only the specifiers it resolves itself, so that host-provided modules keep their load effects (D12). Reproducing the drop would mean adding a filter whose only effect is to lose code | [0010](0010-packaging.md) |
| D20 | A flow left waiting for a transition that never comes, after a container's children's results cannot be read back ([FX-42](../semantics/execution.md#fx-42) rule 9), is canceled by the monitor at once. Windmill's zombie-flow monitor cancels it once its last progress is older than `FLOW_ZOMBIE_TRANSITION_TIMEOUT`, 60 s by default. So steps of the run that are still in flight, such as a parallel sibling, are canceled with it, where Windmill can let them finish. The run's trace lists D20 when this happens | the waiting flow makes no progress in the meantime. Waiting would only delay the same cancel by 60 s in every run that meets it, the conformance runs included. With the monitor disabled (`TransitionTimeout` negative), the flow waits until the host cancels the run | §7, the JE-2 row (the monitor's cancel) |
| D21 | Opt-in: with the host's read cache, a flow run reads each resource and variable from its providers once, and answers its later reads of it from that read. Windmill reads them for each job and each call, so a value that changes during a run reaches its later steps there, and here only the next run (**D21, the read cache**, below) | a host whose resources come from an API pays a round trip per read, about 1.5 ms when the API is 1 ms away | [0007](0007-platform-interface.md) |
| D22 | A job read of a job of a run that has ended (`GET /w/{ws}/jobs_u/get/{id}`, `jobs_u/get_args/{id}`) answers 501, `Not implemented in windmill-lite: GET /w/{ws}/jobs_u/get/{id}: the job's run has ended, and windmill-lite keeps no record of the jobs of a run that has ended`, which the 501 policy turns into the step's `UnsupportedPlatformCall`. Windmill answers it from the job's row as a completed job until its job retention removes the row, 30 days by default ([WA-19](../semantics/client-api.md#wa-19)/i). The root lookup still answers for the latest 4096 ended jobs (D3). Case: `conformance/flows/client-api/job-reads-ended`, run `ended`, which `TestEndedRunJobRead` (cmd/wltest) checks | the engine releases a run when it ends, so that a long-lived runtime holds only its live runs. Keeping finished runs' records would be retention that no step of a live run needs: a step reads the jobs of its own run, which lives while it runs | [0007](0007-platform-interface.md) |
| D23 | Bun scripts run on Bun `1.4.3`, the version windmill-lite pins, where Windmill CE `v1.862.0`'s image runs `1.4.4` ([WR-3](../semantics/languages.md#wr-3)). A script sees it wherever Bun names its version (`Bun.version`, `process.versions.bun`): run `bun_version` of `conformance/flows/oracle/probes` records `"1.4.4"` on the oracle and is not required by the flow suite, while the step case WR-3/a (`conformance/steps/bun/wr-3.yaml`) holds windmill-lite to `"1.4.3"`. Bun 1.4.4's other changes that a script can observe differ as well (**D23, Bun 1.4.3 against 1.4.4**, below); no recorded case meets them | one Bun for every build, harness and host keeps a bundle's build and its run on the same runtime ([0010](0010-packaging.md)); the image's Bun moves with each Windmill release, and the pin moves only on purpose | [0010](0010-packaging.md) |
| D24 | Steps write resources through the job API, such as the state of the stock client's `setState` ([WA-13](../semantics/client-api.md#wa-13)), into the runtime's resource store. The default memory store loses its entries when the runtime closes, and no other runtime or process sees them; Windmill keeps them in its database. A `windmill-lite run` keeps them for its one run, a host process for its connection (**D24, the memory resource store**, below) | a store is the host's choice, and the memory store needs nothing beyond the runtime; other stores implement the interface | [0007](0007-platform-interface.md) |
| D25 | Opt-in: with remote dispatch, a dispatch that the host sends to a real Windmill goes without the step's own job ids as `parent_job` and `root_job`. It starts there as a root job of its own, unless the step named another parent or root. On Windmill, a job dispatched with those links joins the dispatching flow's job tree ([WA-V1](../semantics/client-api.md#wa-v1)): its flow variables, root lookup, flow user state, state path and queue priority differ. windmill-lite never cancels such a job, not even with the run that dispatched it (**D25, remote dispatch**, below) | windmill-lite's job ids name no job of the real Windmill, and windmill-lite has no way to cancel there a job whose outcome it does not follow | [0007](0007-platform-interface.md) |
| D26 | Opt-in: with remote reads, a run keeps one successful lookup, found or missing, of each resource and variable path that no local source holds on a real Windmill, and answers its later reads of that path from it. Windmill reads them for each job and each call, so a change during a run reaches its later steps there, and here the next run. Writes stay local (**D26, remote reads**, below) | one record lookup per path bounds a run's requests to the real Windmill. Writing there from a run that may be repeated is a decision of its own | [0007](0007-platform-interface.md) |
| D27 | Opt-in: with the reference rule, a computed step input or for loop iterator fails when it holds a reference that its expression does not write and the flow's input does not hold ([JE-53](../semantics/expressions.md#je-53), [JE-54](../semantics/expressions.md#je-54)). The pinned Windmill `v1.862.0` resolves such a reference; Windmill `v1.901.0` and later refuse it, as this does (**D27, the reference rule**, below) | a host whose flows will also run on a Windmill of `v1.901.0` or later finds the flows that it would refuse, while windmill-lite stays pinned to `v1.862.0` | [0001](#d27-the-reference-rule) |

**Result polls of an ended run's jobs.** The deviation above for a job
read of a job of a run that has ended also holds for the result polls,
with the result polls option ([0007](0007-platform-interface.md)). A poll
of such a job that no step dispatched answers the same 501, naming its own
route: `GET /w/{ws}/jobs_u/completed/get_result_maybe/{id}` or
`get_result/{id}`. The dispatcher still answers the runs that it started.

**D23, Bun 1.4.3 against 1.4.4.** Bun's v1.4.4 release notes list these
changes that a script run by `bun run` can observe, each a difference
between windmill-lite and the oracle's image. None reaches a recorded
case: no recording keeps a raw Bun stack position, since the normaliser
masks Bun stacks ([OR-14](../semantics/oracle.md#or-14)), and no fixture
uses the APIs below. Re-check the list when a fixture starts to use one of
them, and when the pin moves.

- **The version**, `Bun.version` and `process.versions.bun`: the case
  above.
- **Stack and call-site text:** `CallSite#getColumnNumber()` counts from 0
  on 1.4.4; `error.stack` keeps the column of a frame at column 1; and some
  frames' lines, a source preview and a caret moved. A step that returns
  such text would differ.
- **A wrong sort on 1.4.3:** a JIT-compiled `.sort()` of 16 integers or
  fewer, with a comparator such as `(a+0.5)-(b+0.5)`, can return a wrong
  order, a regression of 1.4.0 that 1.4.4 fixes.
- **JavaScriptCore fixes:** `+1n * 2n` throws a `TypeError`, `+a * b()`
  calls `a.valueOf()` first, `for…in` over a function visits its indexed
  properties, `new Uint8Array(-1)` throws even when unused, and a few
  parser and decorator rules changed. Expressions run on QuickJS-ng, not
  on these.
- **`process.on()`** given one function twice adds it twice on 1.4.4.
- **`AsyncLocalStorage` and `WebSocket`:** on 1.4.3 a `WebSocket`'s event
  listeners do not run in the async context of the `new WebSocket()` call.
  In `warm` mode the harness attributes a step's work through that context
  (D9; [harness protocol](0004-harness-protocol.md)), so such a listener's environment
  view and platform calls can lack their invocation.
- **The `ws` module and the `WebSocket` client:** 1.4.4 rewrites `ws` as a
  port of `ws` 8.22.0, with a new closing handshake, close codes 1005 and
  1006, `error` before `close` on a failure, and a `maxPayload` of 100 MiB
  by default.
- **HTTP and `Blob`:** a `node:http` server's numeric-string status,
  `fetch` with `keepalive: false`, and the type of a `Blob` that a
  `Response` copies or a body slices.
- **TLS:** client certificates, sent only with `requestCert`, Ed25519
  servers, self-signed certificates in `NODE_EXTRA_CA_CERTS`,
  `tls.DEFAULT_CIPHERS` in `fetch`, and NSS roots 3.131.1.
- **Container limits:** 1.4.4 also honours cgroup v2 limits on a host with
  a cgroup v1 hierarchy, for `navigator.hardwareConcurrency`,
  `os.availableParallelism()`, `process.constrainedMemory()`, thread pools
  and the garbage collector's heap size. On such a host 1.4.3 sizes them
  from the whole machine.
- **The compile cache:** with `NODE_COMPILE_CACHE` or
  `module.enableCompileCache()`, 1.4.3 takes about twice as long to exit.
  The harness enables neither.
- **`node:vm`** contexts made with `DONT_CONTEXTIFY`, which the harness
  does not use.
- **`bun install`:** peer resolution, deprecated versions, libc filtering
  and lockfile output. Only Windmill's lock jobs run it; windmill-lite
  builds from committed lockfiles.
- **Other APIs:** `Bun.semver`, `Bun.Glob`, `Bun.JSONL`, `Bun.hash`,
  `Bun.YAML` and `Bun.TOML` on S3 files, `Bun.JSON5`, `Bun.$.escape`,
  `Bun.SQL` (which no longer reads the `PASSWORD` variable on 1.4.4),
  `bun:sqlite`, `node:sqlite`, `fs.realpath`, `os.userInfo`,
  `os.setPriority`, `zlib.crc32` and the order of `diagnostics_channel`
  events.

**D21, the read cache.** A host turns it on with `wl.Options.ReadCache`,
the host SDK's `readCache` or `windmill-lite host -read-cache`; it is off
by default.

- **Which runs.** Each flow run has its own, a flow that a step
  dispatches locally included; a script run has none.
- **What it covers.** A step's `$res:` and `$var:` arguments, `flow_env`,
  and the step's reads through the job API.
- **What it keeps.** The value as stored, so `$WM_*` strings and nested
  references still resolve for each job. A variable that a step updates
  is read again.

The run's trace lists D21. `TestReadCacheHostCalls` (cmd/windmill-lite)
shows the difference: with the cache, three steps that read a resource
whose value changes at every read all see its first value, and the host's
provider is called once per path and run.

**D24, the memory resource store.** A runtime's resource store is
`wl.Options.ResourceStore`. Left nil, it is a new memory store
(`wl.NewMemoryResourceStore`), as `-resource-store memory` of
`windmill-lite run` and `windmill-lite host` and the host SDK's
`resourceStore: { kind: "memory" }` give. A host can share one store
between its runtimes; other stores implement the interface and pass its
contract suite (`wl/storetest`).

Each run of a runtime whose store is a memory store lists D24 in its
trace. `TestResourceStoreOnBun` (wl) shows
the difference: two runtimes given one store see each other's writes, and
a runtime with its own store sees none of them. `TestRunCommand`
(cmd/windmill-lite) shows a state that one `windmill-lite run` writes
missing from the next.

The Redis store (`wl/redisstore`, `-resource-store redis`, the host SDK's
`resourceStore: { kind: "redis", url }`) adds no deviation beyond
durability, which Redis's configuration sets. Its entries outlive the
runtime, and every runtime on the same Redis and key prefix sees them, so
its runs do not list D24. `TestRunCommand` shows a state that one
`windmill-lite run` writes on Redis read by the next, another process.

**D25, remote dispatch.** A host turns it on with
`wl.Options.RemoteWindmill`, the host SDK's `remoteWindmill`, the
`-remote-windmill` flags of `windmill-lite run` and `windmill-lite host`,
or the plugin configuration's `remote_windmill`, with dispatch targets
([platform interface](0007-platform-interface.md)). Each flow run of such a
runtime lists D25 in its trace, whether or not a step dispatches there. A
runtime that only reads there (D26) does not list it.

- The step's own job ids name no job there, so the dispatch goes without
  them as links. A job dispatched with no link left, as the stock
  client's dispatches are, is its own root
  ([WA-V1](../semantics/client-api.md#wa-v1)), with its own root lookup
  and flow user state.
- A link that the step names itself, which is not one of its own job
  ids, still goes as the step sent it, so such a job has that parent or
  root there.
- The job runs on the real Windmill until it ends there. windmill-lite
  cancels neither it nor its children when the dispatching run is
  canceled, ends or times out.
- `TestRemoteDispatch` (wl) and `TestHostRemoteDispatch`
  (cmd/windmill-lite) show the requests that a stand-in for the real
  Windmill receives: without the step's own job ids as links.

**D26, remote reads.** A host turns it on with the `reads` setting of the
same real Windmill: `wl.RemoteWindmill.Reads`, the host SDK's
`remoteWindmill.reads`, `-remote-windmill-reads`, or the plugin
configuration's `remote_windmill.reads`
([platform interface](0007-platform-interface.md#remote-reads)). Each flow
run of such a runtime lists D26 in its trace, whether or not a step reads
there.

- The local sources answer first. The real Windmill answers only a path
  that none of them holds, and the bundle's copy of the sync folder's
  resources and variables is not read.
- A run keeps the record of its first successful lookup of each
  resource or variable path there, found or missing, and answers its later
  reads of that path, of every kind, from it. A lookup that fails is not
  kept. Permitted listings and exists checks go there at each call. A run
  that a step dispatches locally looks the path up again.
- The optional [remote guard](0007-platform-interface.md#guarding-the-remote-connection)
  limits both dispatch and reads, including reads from a run's records.
- No write goes there. A variable update of a path that only the real
  Windmill holds answers 404. The stock client's `setState` on a state
  that only the real Windmill holds finds that it exists, and its update
  answers 404, which fails the step. A state that a step creates goes to
  the resource store, and later reads find it first.
- `TestRemoteReads` (wl) and `TestHostRemoteReads` (cmd/windmill-lite)
  show the requests that a stand-in for the real Windmill receives: one
  lookup of each path in each run, none for the bundle's copies, and none
  for a write. `TestRemoteReadsScope` (wl) shows a locally dispatched run
  looking the path up again while its parent keeps its record, and a
  result cache that keeps no result holding a secret read there.

<a id="d27-the-reference-rule"></a>
**D27, the reference rule.** A host turns it on with
`wl.Options.RefuseComputedReferences`, the engine configuration's
`refuse_computed_references` of the go-plugin adapter, the host SDK's
`refuseComputedReferences`, the `-refuse-computed-references` flag of
`windmill-lite run` and `host`, or `wltest check
-refuse-computed-references`. It is off by default, and each flow run of a
runtime that has it on lists D27 in its trace.

- **What it follows.** Windmill `v1.901.0` and later, as measured on CE
  `v1.917.0`: the same refusals, exceptions, error object and text, and the
  same handling through retry, `continue_on_error`, the failure module,
  `skip_failures`, `stop_after_if` and iterators. The text of a refused
  iterator at the root's first module lacks the location suffix
  ([D14](#5-named-deviations)).
- **Retries and loops.** A retry runs the script with the empty arguments
  that the refused attempt stored. A while loop with `skip_failures` whose
  `stop_after_if` sits on a refused step never stops, as there; without
  `skip_failures` it fails at its first iteration.
- **Why opt-in.** windmill-lite stays pinned to `v1.862.0`, which resolves
  every reference ([JE-41](../semantics/expressions.md#je-41)). The rule is
  one of that release's successors, so following it by default would
  break the equivalence contract with the pin.
- **One definition.** The rule's textual exception is written once, in
  [JE-54](../semantics/expressions.md#je-54) and the cases of
  `conformance/refs/`, which `TestReferenceCases` (internal/engine) runs
  on the rule itself.
- **Evidence.** The fixtures `conformance/flows/je/je-53-*` and
  `je-54-written` are recorded on CE `v1.917.0` in the oracle session
  `windmill_1917`, and windmill-lite runs them with the rule on.
- **Not followed.** Both runtimes end the canceled run `canceled`, but the
  canceled while loop's record is `failure` with a failed module here and
  `canceled` with its module in progress there, with the rule or without it
  ([CF-28](../semantics/control-flow.md#cf-28)). That is why no recording
  holds the loop that never stops.
- **Not part of it.** How Windmill `v1.898.0` and later resolve the
  references in the arguments of a job started through the API, or that a
  preprocessor returns, is a separate change
  ([WA-51](../semantics/client-api.md#wa-51)), and the setting does not
  follow it.

**D5, the native boundary mode.** A native invocation runs
in a `node:vm` context of the harness process, made for it and released
when it settles, so its module state and globals never survive it, in any
mode ([WR-41](../semantics/languages.md#wr-41)): D1 does not apply to it.
Its global object holds the native runtime's web APIs and nothing of Bun's
([WR-45](../semantics/languages.md#wr-45)). The realm keeps the argument
binding, the result's serialisation (V8's BigInt message included), both
error shapes, the environment preamble and its redeclaration failures, the
timeout text, the failure of a job by a rejection nobody handles (of its
own promises or of those the web APIs hand it) or a throw from a timer,
a module scope with no `arguments` and an undefined `this`, and the end of
its timers and fetches (a response's body included) when it settles.

The web APIs reach the realm through a boundary that **fails closed**:
each promise and object they hand an invocation is tracked as its own
when the boundary hands it over, or handed over untracked and counted. No
path an object can travel is listed; the boundary sits on the realm's only
ways into the web APIs, so what it cannot tell apart is counted rather
than missed.

- *Where it sits.* The realm gets each class WR-45 lists as a subclass of
  the harness realm's, made once per process, which inherits from its
  parent's subclass as in V8 (`CustomEvent` from `Event`, `File` from
  `Blob`). Its constructor is the only way the realm makes one, and each
  member of the class, its own, inherited, symbol-named and static ones,
  hands on what it returns or throws. The function globals (`atob`,
  `btoa`, `reportError`, `structuredClone`) do the same, and `crypto`,
  `crypto.subtle` and `performance` are objects of their subclasses that
  forward to the shared ones. What the harness calls back is wrapped where
  the realm hands it over: a method's callback argument
  (`FormData.forEach`), the callbacks of a stream's underlying source,
  sink, transformer and queuing strategy, and every event listener and
  `on…` handler of every event target, which runs in the async context of
  the invocation that registered it. Each gets its `this` and arguments
  handed on.
- *Tracked.* A promise of the harness realm, as the invocation's, and each
  promise its `then` derives (`catch`, `finally` and `await` included),
  whose value or reason is handed on in turn, so a rejection nobody
  handles fails the invocation ([WR-43](../semantics/languages.md#wr-43)).
  An instance of a WR-45 class, which takes its subclass's prototype. The
  contents of an array, `Map`, `Set` or plain object, all through (a
  message event's `data`, `structuredClone`'s result, a key pair), and the
  results of an iterator, sync or async.
- *Handed on as data.* Buffers and their views, dates, regular
  expressions, errors other than `DOMException`, boxed primitives, the
  JSON `json()` parses, and the realm's own objects when a web API gives
  them back (a signal's `reason`): there is nothing in them to track.
- *Counted.* Anything else of the harness realm: an object of a class
  WR-45 does not list (Bun's `performance.timing`, a `PerformanceTiming`)
  or a harness function. It is handed over as it is and counted on the
  invocation, and the count reaches the engine as a `native_untracked`
  warning ahead of the frame that settles it
  ([harness protocol](0004-harness-protocol.md)). One handed out in no invocation's
  context, or after its invocation settled, cannot be counted on it: it is
  a `native_untracked` warning to every invocation in flight, or a
  diagnostic line. A promise internal to a web API that is never handed
  over belongs to no invocation: a rejection of it nobody handles is an
  unattributed error
  ([failure model](0004-harness-protocol.md#the-shared-process-failure-model), item 3).

The realm cannot keep:

- JavaScriptCore's texts where they differ from V8's: a redeclared name, a
  cyclic result, a missing export, the cause of a load failure, the text
  and frames of a stack. The BigInt and stack-overflow messages are V8's;
- JavaScriptCore's text for any other error the engine itself raises,
  such as reading a property of `null`
  (`null is not an object (evaluating 'x.y')`, V8's
  `Cannot read properties of null (reading 'y')`) or converting an object
  that has no primitive value (`No default value`, V8's
  `Cannot convert object to primitive value`). This is the exception that
  D13 names D-a: a comparison that meets such a message normalises it or
  lists it, and none compares it across the two engines;
- the source line in front of a nativets stack, where the transpilers lay
  out code differently. The harness reads it as Windmill 1.862.0 does
  ([WR-43](../semantics/languages.md#wr-43)), but:
  - the map that the frame's line is looked up in is of its own
    transpile, Bun's, which the build derives, not of deno_ast's, and the
    code lines it reads are Bun's;
  - of the preamble's lines only the third's text is recorded, so the
    others are windmill-lite's spelling of the shapes WR-45 gives, with
    the variables sorted where Windmill's order changes between jobs.

  A script shorter than the preamble reads the line numbered as its last
  mapped line, the same line as on Windmill when both transpiles map their
  last token to the same source line;
- the stack limit, which is JavaScriptCore's;
- the 128 MiB heap cap per isolate (WR-44/c): the realms share the
  harness's heap;
- the immediate failure of a job whose promise can never settle
  ([WR-43](../semantics/languages.md#wr-43)/e), in some cases. The harness
  fails such a step at once, with Windmill's text, when the invocation
  holds no pending timer, request or web API promise. It cannot see when
  other work ends, so the step runs until its timeout instead when the
  invocation holds:
  - an event listener or an `on…` handler;
  - a call of `Atomics.waitAsync` or of WebAssembly's asynchronous
    compilation;
  - an untracked object, or any object that the boundary handed to a realm
    with no invocation to own it while the invocation was in flight;
- `FileReader`, which Bun lacks (1.4.3, as 1.3.10 did);
- separate web API objects: the realm gets the harness realm's classes
  through the subclasses above, made once per process, and the shared
  `crypto` and `performance` through forwarders; a script that changes one
  of them (a prototype, `crypto`) changes it for the other native
  invocations of the process, as D1 says of Bun's `globalThis`; and a web
  API's promise, buffer or parsed JSON is the harness realm's, so it is
  not an `instanceof` the realm's `Promise`, `ArrayBuffer` or `Object`;
- imports of files of the host: windmill-lite reads none, so only the
  embedded client resolves ([WR-40](../semantics/languages.md#wr-40)); the
  client is `windmill-client@1.326.0`, the version Windmill embeds, built
  from npm into the bundle. As in Windmill 1.862.0's bundle, it has no
  `WorkspaceService.editDeployTo`;
- the drop of the isolate when an outcome is fixed early: the call goes on
  until it settles (D2, D9);
- result streaming ([WR-46](../semantics/languages.md#wr-46), `later`),
  which is not implemented.

`fresh` mode ([module state](0006-module-state.md)) removes D1, D2, D9, D10, D11
and D18: it runs one process per invocation, from the script's per-script
bundle, in its own working directory, and kills it at the end, on timeout
and on cancellation; the watchdog does not apply to it.

### 5a. Restrictions

These are cases windmill-lite refuses rather than runs differently. Each
fails at build, at load or at the call, and has a case. All but the first
fail with the named error the table gives. The first has none: the kernel
refuses the connection before any windmill-lite code sees it, so the step
sees only the error its client library raises, and nothing is recorded.

| Restriction | Error | Record |
|---|---|---|
| In a warm or host-mode harness, step code reaches the platform only through `fetch`; other transports (`node:http`, raw sockets) find no listener | the step's client gets "connection refused"; nothing is recorded, because the refusal carries no invocation | [Platform interface](0007-platform-interface.md) |
| A by-path target of a local dispatch (`runScript*`, `runFlow*`) must be a root of the bundle, unless remote dispatch sends it to a real Windmill (D25) | the dispatching step fails with `UnsupportedPlatformCall`, `dispatch target not in bundle: <path>` | [Platform interface](0007-platform-interface.md) |
| A host-provided module must be an ES module that does not export a binding it reassigns (`export let` that changes); a CommonJS module, whose names are known only when it runs, is refused | build error `host_module_live_binding`, or `host_module_commonjs` | [Packaging](0010-packaging.md) |
| A Bun script that Windmill's bundled mode cannot build, and so fails at every run: an import that resolves to no script of the folder, including one a `.ts` rewrite collision corrupted ([WR-28](../semantics/languages.md#wr-28), [WR-38](../semantics/languages.md#wr-38)). And scripts Windmill runs that the build refuses: an `//npm` script, which installs with npm; a bundle that emits a file besides its module (an asset through Bun's file loader); a source the build's TypeScript parser rejects (the deprecated `import … assert {}` form) | build error `bundle_failed`, `unsupported_feature` for `//npm`, or `parse_failed` | [Packaging](0010-packaging.md) |
| Two codebase scripts may not extract different assets to the same relative path, or to paths that would not form one tree | build error `asset_collision` | [IR, loader and validation](0002-ir-and-loader.md) |
| A codebase asset whose `to` is not a clean relative path (one that leaves the working directory), or whose source does not read; a codebase bundle with several output files (a `file` loader's output, a native add-on), whose upload layout is `later` ([WR-49](../semantics/languages.md#wr-49)); a codebase entry whose `format` is neither `cjs` nor `esm` | build error `invalid_asset`, `unsupported_feature`, or `bundle_failed` | [IR, loader and validation](0002-ir-and-loader.md), [Packaging](0010-packaging.md) |
| A hook selector that names a module id occurring more than once in one module list must give the occurrence; a mandatory provided-site selector must match exactly one site | load error `ambiguous_selector` | [Host hooks](0008-host-hooks.md) |
| A codebase entry whose `customBundler` is set, since windmill-lite does not run its shell command as the bundler ([WR-48](../semantics/languages.md#wr-48)/a, `later`; a JavaScript-falsy value counts as unset); and a script with a `schema_validation` annotation, until the reference covers it | load error `unsupported_feature` | [IR, loader and validation](0002-ir-and-loader.md), [Host adapters](0009-host-adapters.md) |
| Sync folders the CLI pushes but the loader does not read as the CLI does ([SY-1](../semantics/openflow.md#sy-1), [SY-7](../semantics/openflow.md#sy-7), [SY-13](../semantics/openflow.md#sy-13)): a script file with a dot before its script extension (`f/my.dir/x.ts`), which the CLI renames by cutting its path there; an `!inline` or script-lock reference that leaves the sync root, and an absolute script-lock reference; a script, inline or lock file that is not UTF-8; a `wmill.yaml` glob outside the syntax that minimatch 9 and 10 read alike (extglobs, POSIX classes, `.` and `..` segments, some escapes, braces that do not expand, sequences that JavaScript would round); a `wmill.yaml` value of the wrong type; a file whose name is not UTF-8, which is skipped with a warning | load error `dotted_path`, `path_escape`, `invalid_text`, `unsupported_glob` or `invalid_config` | [IR, loader and validation](0002-ir-and-loader.md) |
| YAML that the CLI's parser accepts but yamlx cannot read as the CLI does ([SY-9](../semantics/openflow.md#sy-9)): JavaScript-specific values (the tags `!!binary`, `!!timestamp`, `!!set`, `!!omap`, `!!pairs` and `!!merge`, collection keys), directives other than `%YAML 1.2`, a carriage return without a line feed (a line break only to a YAML 1.1 parser), anchor names that YAML 1.2 reads further, a `?` or `:` in a flow collection that the two parsers read as different indicators (`[?v]`, `[v:]`), aliases beyond an expansion bound, and some YAML 1.2 syntax the YAML 1.1 parser rejects (the `\/` escape) | load error `unsupported_yaml`, or the parser's `yaml_syntax` for its own rejections | [IR, loader and validation](0002-ir-and-loader.md) |
| An update or a delete through the job API (`updateResourceValue`, `deleteResource`) of a resource that the host or the bundle provides: windmill-lite writes only the entries of its resource store, of type `state` | the call answers 501, `Not implemented in windmill-lite: POST /w/{ws}/resources/update_value/{path}: the resource is provided by the host or the bundle, which windmill-lite does not write` (`DELETE /w/{ws}/resources/delete/{path}` for a delete), which the 501 policy turns into the step's `UnsupportedPlatformCall` | [Platform interface](0007-platform-interface.md) |

Anything not in this table and not out of scope is a bug when it differs.

### 6. Findings that are not settled

Every contested finding in this table can be recorded on the CE oracle,
which public CI may run, so none of them gets a permanent switch. Instead:

1. Recordings are made in **batches, one per consumer** (the recording
   batches of [layout and milestones](0012-layout-and-milestones.md)): each contested rule's
   discriminating cases are recorded in the batch that gates the milestone
   implementing that rule, as the last column says.
2. Until a case is recorded, the implementation follows the default below,
   inside one function per contested rule, and the case keeps its `disputed`
   tag. The implementing milestone cannot merge before its batch has.
3. When the recording lands, the default becomes the recorded behaviour,
   the case becomes `oracle-observed`, and if the two differ, that one
   function changes in the same pull request.

If a finding later turns out not to be recordable on CE, it gets a build
switch through a change to this record, naming the reason.

| Finding | Readings | Default until recorded, and why | Settled by | Recorded in, gating |
|---|---|---|---|---|
| [FX-10](../semantics/execution.md#fx-10) / [FX-V6](../semantics/execution.md#fx-v6) | engine reads the preceding result from memory when (a) a literal preceding-id spelling appears, or (b) any binding trigger applies (`previous_result`, a spelling, or `error`) | **recorded: (b)**, the default, which agrees with the confirmed binding rule [JE-10](../semantics/expressions.md#je-10). In FX-V6/a's handler `results[flow_input.target]` read the stored `3` and `previous_result && results[flow_input.target]` the in-memory `EarlyStopError` (fixture `conformance/flows/execution/fx-v6`, oracle run 40685766017). Without a failure module, `previous_result && Object.keys(await results[k])` and `typeof error && …` read the preceding result from memory and a bare computed read reads storage (run `memory_or_storage` of [`execution/fx-10`](../../conformance/flows/execution/fx-10), oracle run 40685013818) | Q-FX-15, case FX-V6/a | the FX errors batch in a failure handler (recorded), gating the engine's error handling; the FX core batch without one (recorded), gating the sequential engine core |
| [CF-19](../semantics/control-flow.md#cf-19) / [CF-V6](../semantics/control-flow.md#cf-v6) / FX-10 route 2 | direct `results` lookup when (a) the whole expression matches, or (b) the first qualifying line matches | **Recorded: (b).** CF-V6/a (`results.a`, a newline, `+ 100`, with `a` returning 7) gives 7 on the oracle, and its single-line control CF-V6/b gives 107; JE-9/g to JE-9/i agree. The default was (b), so nothing changes | Q-CF-16, cases CF-V6/a,b (oracle run 40687124625) | the JE batch, gating the textual expression pipeline and the expression pipeline on the real engine |
| [FX-33](../semantics/execution.md#fx-33) | failure-module recovery from (a) an object only, or (b) an object or a one-element positional array | **recorded: (b)**, the default. A successful handler returning `[true]` made the flow succeed with result `[true]`; `[false]`, `[null]`, `[]`, `[true,false]` and `{"recover":"true"}` left it failed, and `{"recover":true,…}` recovered (fixture `conformance/flows/execution/fx-33`, oracle run 40685766017) | Q-FX-19, cases FX-33/c–g | the FX errors batch (recorded), gating the engine's error handling |
| [FX-34](../semantics/execution.md#fx-34) / [FX-32](../semantics/execution.md#fx-32) | a failure module copied into an inline body has (a) its id suffixed with the parent cursor and the iteration or branch, in its status and in `WM_FLOW_STEP_ID`, or (b) its own id | **recorded: (b)** for a deployed flow: the deploy stores each body as a flow node with a copy of the failure module under its own id. In a loop at cursor 1 whose two iterations fail, both copies reported `WM_FLOW_STEP_ID` `failure` (fixture `conformance/flows/execution/fx-34`, run `step_id`, oracle run 40689442792). Only a body built at run time from raw modules gets the suffix of (a), and windmill-lite runs no raw submissions (§1) | run `fx-34/step_id` | recorded |
| [CF-12](../semantics/control-flow.md#cf-12) | after a sequential loop breaks on an unhandled error stop with `skip_failures: false`, the flow (a) continues, or (b) fails without running the next step | **recorded: (b).** The loop fails with the array ending in the `EarlyStopError`, the flow fails with that array, and the next step does not run; with `skip_failures: true` the loop succeeds and the flow continues | Q-CF-14, cases CF-12/c and CF-12/f | the CF batch (`conformance/flows/control-flow/cf-12`, runs `c-fail` and `f`), gating for loops, while loops and branches |
| [FX-42](../semantics/execution.md#fx-42) | `$jsonvar:` output keeps (a) its text, or (b) its insertion order with numbers re-serialised | (b). The readings differ only in number spelling, which a JavaScript consumer cannot see; the difference matters for Python (`later`). **Recorded (b)**, first in oracle run 40685013818 and committed from run 40686049913: the arguments file keeps the variable's key order and writes values re-serialised (`1e3` as `1000.0`, `1e21` as `1e+21`, an integer that fits in an unsigned 64-bit integer exact, escapes decoded, no spaces) (run `args_file` of [`execution/fx-42`](../../conformance/flows/execution/fx-42)) | Q-FX-16, case FX-42/h | the FX core batch (recorded), gating resources, variables and the interpolation walker, which pass both runs: the resolver writes that spelling into the arguments file (`platform.ResolveArgs`, `args.json`) |
| [OF-3](../semantics/openflow.md#of-3) / [OF-V5](../semantics/openflow.md#of-v5) | one or two form selections | not applicable: both readings agree on the successful lite deployment, which is the reference configuration | Q-OF-11 | none needed |
| [CF-8](../semantics/control-flow.md#cf-8) | how far the raw-submission no-collapse rule reaches, and whether the stored form actually selected (lite or full) decides nested collapse | not applicable: windmill-lite never runs raw submissions and always reads the lite form (§1). The by-path halves of CF-8/a–c, which both readings agree on, are recorded (the CF batch), with the nested body's job kind `flownode` | Q-CF-15 | none needed |
| [FX-49](../semantics/execution.md#fx-49) (`later`) | a cursor-0 `skip_expr` that turns true mid-run (a) is left open, or (b) emits a stop | **recorded: (b)**, the default. A sequential loop at module 0 whose first iteration flips the expression to true stops after that iteration, and the flow completes normally with `[1]`, with a collapsed and with a two-step body; an expression that throws at the second start phase fails the flow with a chaining `InternalError`, the loop left canceled with its module in progress (fixture `conformance/flows/execution/fx-49`, oracle run 40794872025) | Q-FX-11, case FX-49/a | the batch of the remaining recordings (recorded), gating the `later` milestone that implements `skip_expr` |
| [FX-40](../semantics/execution.md#fx-40) | collapsed iterations (a) never, or (b) can share cache entries | **recorded: (b).** Two collapsed iterations with identical arguments share an entry for an inline rawscript body (with or without an explicit `path`) under the loop's `cache_ttl`, and for an unhashed by-path script with its own `cache_ttl`. The inline body runs as `flowscript` jobs whose paths end in `/loop-<index>` but which carry one script hash, so the key does not follow the path; the correction expected a rawscript without a path not to share. A body pinned by hash shares under the loop's `cache_ttl`, and a pinned script's own `cache_ttl` is dropped | Q-FX-17, case FX-40/d | the CF batch (`conformance/flows/execution/fx-40`, runs `d-raw`, `d-raw-path` and `d-script`; `conformance/flows/execution/fx-40-hash`, runs `d-hash` and `d-hash-script-ttl`), gating the `cache_ttl` result cache |
| [JE-11](../semantics/expressions.md#je-11) (`later`), text that is not ASCII | the call rewrite counts its parenthesis's position in characters and applies it as a byte offset; where that offset falls inside a character Windmill's evaluator panics, and the job then (a) fails with some error, or (b) is lost or retried with the worker | **settled from the source (a), 2026-10-29:** the count starts at the call, and the runtime catches the panic, so the evaluation fails at once with the runtime's report, `task <n> panicked with message "assertion failed: self.is_char_boundary(idx)"`, routed like any evaluation error of its site. windmill-lite reproduces the early parenthesis and that text, its own task number in place of `<n>` (`expr.ErrRewritePanic`; an earlier version had failed it with its own text and counted from the start of the text) | Q-JE-13 (the source answers it; JE-11/b–e await a recording) | the batch of the remaining recordings did not record it, gating no milestone |
| [FX-36](../semantics/execution.md#fx-36) (HTTP part `later`) | array results decoded positionally as response metadata, or not | **recorded: not decoded.** On CE v1.862.0 run-and-wait answers `[201, null, null, null, 7]` with HTTP 200 and the whole array as the JSON body: only an object is read as metadata (run `array`, oracle run 42299716256). CE v1.767.0 decoded it positionally, HTTP 201 with the body `7` (oracle run 40798097155). FX-36/a–g hold as written, the bodies in jsonb's text output, so FX-36/b's members come in jsonb order (fixture `conformance/flows/execution/fx-36-http`, oracle runs 40794872025 and 40798097155) | Q-FX-12 | the batch of the remaining recordings (recorded), gating the HTTP adapter |
| [WR-16](../semantics/languages.md#wr-16), [WR-28](../semantics/languages.md#wr-28) (`later` parts) | stream classification; dynamic-import rewrite reach | **recorded: the corrected readings.** A custom `replace` value goes through string `+` (WR-16/f gives `"7"`) and every printed line is classified on its own (WR-16/g gives `"ab"`); a static import's rewrite also rewrites a different dynamic specifier that contains it, which is then fetched from the workspace (WR-28/e). A script whose only import of a relative path is dynamic cannot be deployed: the dependency job takes the specifier for an npm package (WR-28/d, deferred). Fixtures `conformance/flows/languages/wr-16`, `wr-28` | Q-WR-15, Q-WR-16 | the batch of the remaining recordings (recorded), gating the `later` milestones for them |
| [OR-11](../semantics/oracle.md#or-11), [OR-14](../semantics/oracle.md#or-14), [OR-V3](../semantics/oracle.md#or-v3), [OR-V8](../semantics/oracle.md#or-v8) | identity encoding for compared steps | **recorded: the typed site paths** of the [differential testing](0011-differential-testing.md) record: `m:<id>` for a module, with `~<k>` when an id repeats in one list, `s:failure` and `s:preprocessor` for the special slots, and `%`, `/`, `:` and `~` in a value percent-escaped. On the oracle (`oracle/colliding-ids`, runs 41000318656 and 41007241030), each colliding pair stayed two records and two placeholders: a step `failure` beside a failure module (`m:failure`, `s:failure`), a step `preprocessor` beside a preprocessor, and the ids `a/b` and `a%2Fb` (`m:a%2Fb`, `m:a%252Fb`) | Q-OR-17 | recorded; the site-path tests of `internal/conformance` (`sitepath_test.go`) |
| [OR-15](../semantics/oracle.md#or-15), [OR-V9](../semantics/oracle.md#or-v9) | whether the probe catalogue fills the fixture format | **recorded:** the catalogue is rebuilt as executable fixtures (`conformance/flows/oracle/`) and reproduces the recorded results with its bindings written out: `loop_seq_multi` gives `["a12","b12"]` with `flow_input.iter.value`, and its literal bare `iter.value` fails with `iter is not defined` (OR-V9/a, OR-V9/b); `branchone` and `loop_par` reproduce theirs with `flow_input.n` and `flow_input.iter.value` (OR-V9/c, OR-V9/d). Its recordings and raw captures retain the tree and the observations | Q-OR-16 | the batch of the remaining recordings (recorded) |

### 7. Policy questions the reference left to the design

| Question | Decision |
|---|---|
| [Q-CF-12](../semantics/control-flow.md#q-cf-12): a subflow can read its caller's `results.<id>` | Match it. The contract is exact semantics, and flows may rely on the leak without knowing. |
| [Q-CF-13](../semantics/control-flow.md#q-cf-13): absent container fields | Apply the deployed defaults. A `strict` build option rejects absent skip flags instead, for authors who want the folder to say what runs. |
| [Q-WR-17](../semantics/languages.md#q-wr-17): `.ts` rewrite collisions | Reproduce them: the rewrite is textual and cheap to copy, and a script that fails to build on Windmill must fail here too. |
| [Q-WR-18](../semantics/languages.md#q-wr-18): layer-specific jsonb order at the step boundary | Emulate it ([JSON at step boundaries](0005-json-step-boundaries.md)). |
| [Q-WR-19](../semantics/languages.md#q-wr-19): module state | [Module state](0006-module-state.md). |
| [Q-FX-13](../semantics/execution.md#q-fx-13): how much error text to match | All of it, except the Rust location suffix and stacks. |
| [Q-WA-9](../semantics/client-api.md#q-wa-9): secret masking in logs | Not in the first release: windmill-lite keeps no log store, and logs are not part of the contract. Hosts that forward logs own their masking. |
| [Q-WA-11](../semantics/client-api.md#q-wa-11): unsupported platform calls | Fail by default with `UnsupportedPlatformCall`; an `observe` mode keeps stock client behaviour for oracle comparison ([platform interface](0007-platform-interface.md)). |
| [JE-2](../semantics/expressions.md#je-2) (`later`): runaway expressions | Keep the message, the 20 s limit and the three attempts with 5 s pauses; interrupting an attempt at the limit is deviation D8. Reproduce the zombie-flow monitor: a started flow (its first module no longer waits), or a same-worker one, whose transition spends `FLOW_ZOMBIE_TRANSITION_TIMEOUT` (60 s, the engine's `TransitionTimeout`) evaluating expressions is canceled by `monitor`. Any other flow is requeued, which does not stop the evaluation, so its attempts end in the timeout error. Hooks and waits do not count: Windmill has no hooks and schedules waits as jobs. |
| [FX-26](../semantics/execution.md#fx-26): retry arithmetic | Emulate the unsigned 16-bit wrap, saturate and cap steps exactly; the random source is injectable so tests can fix jitter. |

## Consequences

- The engine tracks three outcomes per module (stored result, status,
  carried value) because the contract compares all three
  ([FX-V2](../semantics/execution.md#fx-v2)).
- A flow using an out-of-scope feature fails at load, never midway through a
  run.
- Every deviation is visible in the bundle manifest, so a host can tell what
  it is running, and `fresh` mode turns five of them off (D1, D2, D9 to D11).
- Contested rules are settled by recording, early, so the engine is built
  against observed behaviour rather than kept with two readings.
- The preamble of §5a says where each restriction fails: at build, at load
  or at the call. The `fetch`-only restriction raises no windmill-lite error
  at all, so the step sees only the error its client library raises.
- §5a holds the YAML restriction of the dialect of
  [IR, loader and validation](0002-ir-and-loader.md). A few YAML constructs
  that the CLI accepts cannot be read as the CLI reads them over a YAML 1.1
  parser, so they fail at load instead of parsing differently.
- §5a holds the sync-folder restriction, and §3 the JSON-mode and `later`
  sync-folder rows, of the loader of
  [IR, loader and validation](0002-ir-and-loader.md).
- §5a holds the bundling restriction of the Bun build of
  [packaging](0010-packaging.md). windmill-lite bundles before any run, so a
  script whose bundle Windmill's worker would fail to build (and fail the job
  with `exit code for "bun build"`) fails the build instead. An `//npm`
  script, a bundle with an extra output file and a source that the build's
  parser rejects are refused there.
- The oracle's recordings agree with the stated defaults of two contested
  rules, and the engine implements both. In a failure handler, the engine
  reads the preceding result from memory when any binding trigger applies
  ([Q-FX-15](../semantics/execution.md#q-fx-15), for [FX-10](../semantics/execution.md#fx-10) and [FX-V6](../semantics/execution.md#fx-v6)).
- A failure module that succeeds recovers the flow when it returns an object
  whose `recover` is the boolean `true`, or the positional `[true]`;
  `[false]` and `{"recover":"true"}` leave the flow failed
  ([Q-FX-19](../semantics/execution.md#q-fx-19), for [FX-33](../semantics/execution.md#fx-33)).
- The same recordings show that a failure module copied into an inline body
  of a deployed flow keeps its own id, in its status and in
  `WM_FLOW_STEP_ID`, as [FX-34](../semantics/execution.md#fx-34) and [FX-32](../semantics/execution.md#fx-32) state. Only a body built at run time
  from raw modules gets the suffix (§6).
- The oracle's recordings of [Q-FX-16](../semantics/execution.md#q-fx-16), and of the half of [Q-FX-15](../semantics/execution.md#q-fx-15) without a
  failure handler, agree with the defaults in §6, so no default changed. The
  half without a handler is run `memory_or_storage` of `execution/fx-10`
  (oracle run 40685013818), and the catalogue marks the recorded cases
  `oracle-observed` ([FX-42/h](../semantics/conformance.md#fx-42), [FX-42/c](../semantics/conformance.md#fx-42)).
- The oracle's recordings of [CF-2](../semantics/control-flow.md#cf-2) to [CF-15](../semantics/control-flow.md#cf-15) and [FX-40](../semantics/execution.md#fx-40)
  (`conformance/flows/control-flow`, `conformance/flows/execution/fx-40`)
  settle two rows of §6 on their defaults. After a sequential loop breaks
  on an unhandled error stop with `skip_failures: false`, the flow fails
  without running the next step ([CF-12](../semantics/control-flow.md#cf-12), [Q-CF-14](../semantics/control-flow.md#q-cf-14)). Collapsed iterations
  can share cache entries, a rawscript without a path included
  ([FX-40](../semantics/execution.md#fx-40), [Q-FX-17](../semantics/execution.md#q-fx-17)).
- The catalogue marks those cases `oracle-observed`, and both questions are
  closed ([README](README.md), request 6).
- The same recordings confirm §1's deployed defaults from both sides. [CF-6/a](../semantics/conformance.md#cf-6)
  and [CF-15/a](../semantics/conformance.md#cf-15) are pushed through the API with the fields absent
  (`conformance/flows/control-flow/cf-6`, `cf-15`). The API answers with them
  filled once the dependency job has succeeded, and the flows run with the
  defaults.
- The published CLI's `generate-metadata` writes the same defaults
  (`skip_failures`, `parallel`, a branch's `skip_failure`, `parallel` and
  `expr`) into `flow.yaml`, so a folder that has been through it carries
  them explicitly. Each such recording's provenance holds the three values.
- The settle-time fence narrows D9. When an invocation settles, the harness
  revokes what it can attribute to it: timers, `fetch`-view requests, log
  writes and platform calls. It reports what it revoked in a `left_behind`
  warning, so the conformance and differential suites flag a script that
  leaves work behind. Cases `D9/error-after-result` and
  `D11/exit-after-result` expect, in `warm` too, that the timer never fires.
- The fence never touches sockets or shared objects. A pooled client makes
  its connections and maintenance timers in the process scope it captured,
  and a step module's top-level code is module state (D1), so neither is
  fenced ([harness protocol](0004-harness-protocol.md), failure model item 4
  and loading).
- The oracle's recordings settle the [CF-19](../semantics/control-flow.md#cf-19) / [CF-V6](../semantics/control-flow.md#cf-v6) row of §6: the direct
  lookup is line-anchored, which confirms the default
  (`conformance/flows/cf/cf-19` and the expression cases of
  `conformance/exprs`).
- The same recordings fix three behaviours that the reference states and the
  cases expect:
  - the stack depth that fits ([JE-48/a](../semantics/conformance.md#je-48), as [JE-48](../semantics/expressions.md#je-48) records it);
  - an invalid final `sleep` fails the flow, because the deployed flow ends
    in the `-v` identity ([JE-28/c](../semantics/conformance.md#je-28); [OF-17](../semantics/openflow.md#of-17));
  - at the first pickup of a root flow, a predicate error is
    `Error: Error: QuickJS evaluation error: …` with two location suffixes
    ([JE-35/b](../semantics/conformance.md#je-35)).
- A root flow's first transform that never ends behaves differently in the
  two releases ([JE-2/a](../semantics/conformance.md#je-2); the outcome depends on timing). On CE
  `v1.862.0` the monitor of flows hanging between two steps puts the flow
  back in the queue at about 60 s. After the third attempt, about 70 s in,
  the step fails with the timeout error (oracle run 42299716256). On CE
  `v1.767.0` the monitor canceled the flow after about 60 s instead (oracle
  run 40688787344).
- D16 and D17 of §5 show where the recorded expression cases, run on
  windmill-lite's engine, differ from the oracle. Neither comes from a
  rule: QuickJS-ng takes transcendental `Math` results from the C
  library's libm, and the depth a recursion reaches follows the stack
  limit, which windmill-lite scales to its build's frames
  ([where semantics live](0003-semantics-placement.md)). Every other recorded expression
  case gives the oracle's value or text, error texts byte for byte with
  their stacks. Every bundle lists both deviations.
- The `fetch`-only restriction of §5a has its cases:
  `conformance/steps/bun/wa-31.yaml`, whose `by_mode` names the restriction
  `5a`, and `TestAttribution` in
  [internal/platform/facade](../../internal/platform/facade/README.md). A
  warm step's `node:http` call to the facade gets "connection refused" and
  is recorded nowhere, while a fresh step's is answered over TCP.
- The engine's port is held by a loopback connection, not a bound socket,
  because macOS drops connections to a bound socket that does not listen
  instead of refusing them ([platform interface](0007-platform-interface.md)).
- The dispatch-target restriction of §5a has its cases:
  `conformance/steps/bun/wa-15.yaml`, and `TestDispatchRefusedOnTheClient`
  on the stock client in
  [internal/platform/facade](../../internal/platform/facade/README.md). A
  step case's bundle has no root a step can dispatch, so a dispatch by path,
  by hash or of a flow, awaited or not, fails the step with
  `UnsupportedPlatformCall`, `dispatch target not in bundle: <path>`.
- The facade answers such a dispatch with a 501 whose body is that text, and
  the 501 policy's error quotes it
  ([platform interface](0007-platform-interface.md)).
- The oracle's recordings of the contested `later` rows of §6, made on CE
  `v1.767.0`, match their defaults. They give [FX-49](../semantics/execution.md#fx-49) on reading (b), [FX-36](../semantics/execution.md#fx-36)'s
  array result decoded positionally (an HTTP adapter's concern; §6 gives what CE
  `v1.862.0` does), and the corrected readings of [WR-16](../semantics/languages.md#wr-16) and [WR-28](../semantics/languages.md#wr-28). The probe
  catalogue is rebuilt from the same session ([Q-OR-16](../semantics/oracle.md#q-or-16)).
- The same recordings show three behaviours that windmill-lite's build
  needs. A flow input read from storage answers the [JE-7](../semantics/expressions.md#je-7) shortcut with
  jsonb's spaced text (`{"a": 2, "b": 1}`). The previous step after a loop
  answers [JE-8](../semantics/expressions.md#je-8) with compact text in jsonb key order. A step's input
  transforms are evaluated in an order that varies from one evaluation to
  the next, whatever order the flow writes them in.
- The `v1.767.0` image ran CommonJS codebase bundles on Node v20.20.2, which
  deviation D13 replaces with Bun; the runs that report the runtime record
  Node. The reference confirms [FX-36](../semantics/execution.md#fx-36), [FX-49](../semantics/execution.md#fx-49), [WR-16](../semantics/languages.md#wr-16), [WR-28](../semantics/languages.md#wr-28), [OR-15](../semantics/oracle.md#or-15) and
  [OR-V9](../semantics/oracle.md#or-v9) from these recordings ([README](README.md), request 11).
- The oracle's recordings of native steps come from a worker that serves
  the `nativets` tag, the configuration that D5's native boundary mode
  stands in for. A CommonJS codebase script under `//native` fails at its
  first use of `module` (`ReferenceError`, `module is not defined`), as
  WR-50 predicts. An ES module one whose banner builds `require` with
  `createRequire` loads, its `require` a function since the browser-target
  bundle stubs `node:module`. windmill-lite's native mode gives both.
- A native step whose promise never settles, with nothing pending, fails at
  once on the oracle (WR-43/e), and windmill-lite's native mode fails it at
  once with the same text. The flow suite runs both recorded runs. The one
  case that D5 lists, an invocation that holds work whose end the harness
  cannot see, runs until its timeout.

- The retarget to Windmill CE v1.862.0 and Bun 1.4.3 added D23 to §5. The
  image runs Bun 1.4.4, and the oracle records the image unmodified, so
  the version a step reports differs. The environment probe's Bun version
  became a run of its own, `bun_version`, which the flow suite does not
  require, as it does not require D16's and D17's cases; the probe's `WM_`
  variables stay required. Every bundle lists D23.
- windmill-lite reproduces the cancel of §7's [JE-2](../semantics/expressions.md#je-2) row: the engine cancels a
  started or same-worker flow whose transition spends
  `FLOW_ZOMBIE_TRANSITION_TIMEOUT` evaluating expressions. Windmill puts any
  other flow back in the queue, which does not stop the evaluation; the
  engine leaves such a flow alone and does not model a worker picking it up
  again.
- So a transform at a flow's first module that never ends runs its three
  attempts and fails with the timeout error after about 70 s, as CE
  `v1.862.0` records for [JE-2/a](../semantics/conformance.md#je-2); a slow but finite one can succeed.
- [FX-26](../semantics/execution.md#fx-26)'s arithmetic is emulated exactly, with the jitter source injectable
  as §7 asks (H10), and no deviation is added: a run on H10's recording
  clock, a host's choice, records `H10` among its trace's deviations, as H7
  does.
- The resource store added D24 to §5 and a restriction to §5a. Steps
  write resources of type `state` through the job API, as the stock
  client's `setState` does, into the runtime's resource store. Every read
  finds them after the host's and the bundle's resources. The
  fixture `client-api/state` became `core`, and the flow suite requires
  its runs.

## Spec IDs relied on

FX-1, FX-2, FX-4, FX-10, FX-26, FX-32, FX-33, FX-34, FX-36, FX-39, FX-40, FX-41, FX-42,
FX-46, FX-49, FX-V2, FX-V6, CF-6, CF-7, CF-8, CF-12, CF-19, CF-V5, CF-V6,
OF-3, OF-7, OF-17, OF-V5, JE-1, JE-2, JE-9, JE-10, JE-48, WR-1, WR-2, WR-3, WR-16,
WR-27, WR-28, WR-30, WR-32, WR-36, WA-33, OR-5, OR-11, OR-14, OR-15, OR-21,
OR-23, OR-V3, OR-V5, OR-V8, OR-V9, SY-1, SY-2, SY-7, SY-9, SY-10, SY-12,
SY-13, and the questions named in the tables.
