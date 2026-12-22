# Expressions

This area describes how Windmill evaluates the JavaScript expressions embedded in flows: step input transforms, loop iterators and `parallelism`, predicates such as `skip_if`, `stop_after_if` and `retry_if`, `sleep` and `timeout` values, and the flow-level `skip_expr`. It covers the QuickJS-ng engine and its limits, the shortcuts that answer some expressions without the engine, the textual rewrites, the names each expression site can see, where each site's errors surface, `$var:`/`$res:` resolution of step arguments, and where values pass through Postgres `jsonb`. Step scheduling, retries and failure handling belong to [execution](execution.md), loops and branches to [control flow](control-flow.md), language runtimes and reserved variables to [languages](languages.md), and the flow schema to [OpenFlow](openflow.md).

**Pinned version:** Windmill `v1.862.0` (commit `120415af151593716d39140c8a7d7f3bbe9d99cf`),
re-pinned from `v1.767.0` on 2026-11-06 ([index](README.md#pinned-version)).
Source pointers are `path:line` relative to the Windmill repository root,
at `v1.862.0`. A finding whose tag line ends `verified at v1.767.0 only`
has not been re-checked at `v1.862.0` yet: its pointers are at `v1.767.0`
unless they say `@ v1.862.0`. Status, scope and confidence tags are
defined in the [index](README.md#legend).

**ID prefixes in this file:** `JE-` (flow expression evaluation); `JE-Vn` findings come from the independent check of the draft. Each `JE-Vn` finding is placed directly after the finding it extends. `JE-4` is withdrawn.

**Cases:** a finding's **Conformance** line links its cases in [conformance.md](conformance.md#expressions). The [oracle](../glossary.md#oracle) has recorded 214 of this area's 231 cases, and each recorded case names its recording. The 25 recorded cases of [JE-53](#je-53) and [JE-54](#je-54) are of CE `v1.917.0`, since the pin does not have their rule. [JE-53/s](conformance.md#je-53) and [JE-54/i](conformance.md#je-54) are policy cases, and the other 15 are source-derived:

- [JE-16/c](conformance.md#je-16) and [JE-V5/a](conformance.md#je-v5) are evaluator- or host-level cases that no flow run can observe: a raw `-0` that no flow input can carry, and a count of the reads. windmill-lite checks the raw negative-zero case against its own evaluator instead (`internal/expr/testdata/pipeline/je-16.json`);
- [JE-19/e](conformance.md#je-19) and [JE-19/f](conformance.md#je-19) need a restarted run, which is `EE`: the CE image has no restart;
- [JE-53/q](conformance.md#je-53), a loop that never stops, cannot be compared: windmill-lite records a canceled loop as failed, where Windmill records it canceled with its module in progress ([CF-28](control-flow.md#cf-28));
- [JE-49/e](conformance.md#je-49) is not recorded because deploying its flow crashed the CE server. The design README's [recording requests](../design/README.md#recording-requests) ask for it again;
- nine are derived from Windmill's source, at the version that their finding's tag line names, and are not recorded yet: [JE-10/e](conformance.md#je-10), [JE-11/b and JE-11/d](conformance.md#je-11), [JE-16/g and JE-16/h](conformance.md#je-16), [JE-17/d](conformance.md#je-17), [JE-18/e](conformance.md#je-18), [JE-42/k](conformance.md#je-42) and [JE-44/f](conformance.md#je-44).

## Conventions

Terms used throughout:

- **P** is the value bound as `previous_result` (and as `result` at the sites that use it) at a given position in a flow. [JE-36](#je-36) defines it.
- **Previous id** is the id of the module immediately before the current one in the same flow. It is `""` at the first module of a flow or of a loop or branch body ([JE-8](#je-8)).
- **Results context** and **authenticated client** are two capabilities a site may give the evaluator: `results` lookups ([JE-18](#je-18)) and API-backed helpers ([JE-20](#je-20)). [JE-22](#je-22) lists which sites have them.
- **Shortcut** means one of the four fast paths [JE-6](#je-6) to [JE-9](#je-9), which answer an expression from stored JSON without running any JavaScript.
- **Collapsed loop** means a simple loop whose single-step body is evaluated in the loop's own context instead of in a body flow ([JE-36](#je-36), rule 5).
- **Predicate** means an expression at a boolean site (`skip_if`, `branchone`, `stop_after_if`, `stop_after_all_iters_if`, `retry_if`, flow `skip_expr`), wrapped as described in [JE-24](#je-24).

Conformance cases name an **observation point**, because the same value looks different before and after the database and before and after reference resolution ([JE-V3](#je-v3)):

| Point | What is observed |
|---|---|
| **O1** evaluator output | The JSON text the evaluator returns for a context and an expression. Only an implementation that exposes its evaluator can observe it directly. |
| **O2** recorded args | The step job's argument JSON as the job API returns it: `jsonb`-normalised ([JE-44](#je-44)) and *before* `$var:`/`$res:` resolution ([JE-41](#je-41)). This is the default point. |
| **O3** resolved args | The argument JSON after leaf resolution ([JE-41](#je-41)), before any language runtime touches it. |
| **O4** script observation | What the step's script sees or returns after its language runtime parsed the arguments. Bun rounds integers beyond 2^53. |
| **O5** flow and job outcome | The flow's final result, each module's status, and each child job's own row (result and success flag). |

O1 is not the only point where pre-database values matter: a later step can compute something from an in-memory value and record it, which is then visible at O2 and O5 ([JE-16](#je-16)). The fixture notation is in the [conformance notation](conformance.md#je-notation).

## Summary for the design

1. **One engine, one textual pipeline** ([JE-1](#je-1), [JE-5](#je-5), [JE-11](#je-11) to [JE-15](#je-15), [JE-24](#je-24)). Expressions that reach the engine run on QuickJS-ng (rquickjs 0.11.0) as strict-mode global scripts ([JE-50](#je-50)) in a fresh runtime per evaluation, with no `Intl`, `atob`, `URL` or `console` (oracle-observed) but with `queueMicrotask`, `performance` and `DOMException`, and with the C library's `Math` digits (glibc on the CE image). The engine's job queue is drained before the result is read, and a job that throws is ignored ([JE-51](#je-51)). Behaviour comes from a fixed pipeline: predicates are wrapped untrimmed in `Boolean(…)`; the text is trimmed; the shortcuts are tried in the order JE-6 → JE-7 → JE-8 → JE-9; the `variable`/`resource`/`flow_user_state` rewrites are applied and the text's static `results` reads are collected for a prefetch; expression or statement mode is chosen; the value is serialised as `JSON.stringify(x ?? null)`. Shortcuts return before any engine starts, so the engine limits (20 s per attempt, up to 3 attempts, 128 MiB of heap, quickjs-ng's default 1 MiB of native stack; [JE-2](#je-2), [JE-3](#je-3), [JE-48](#je-48)) do not apply to them. On the pinned oracle a simple recursion of depth 600 fits in that stack and one of depth 1 000 overflows; frame sizes, and so the depth that fits, depend on the engine's build. A transition that keeps evaluating for 60 s can be canceled by the server's zombie-flow monitor before the timeout error surfaces; at a root flow's first transition the monitor puts the flow back in the queue instead, and the timeout error ends it. Context values nested deeper than 127 levels fail before the engine runs ([JE-49](#je-49)).
2. **Shortcut dispatch is semantics, not optimisation** ([JE-6](#je-6) to [JE-9](#je-9), [JE-V6](#je-v6)). JE-6 to JE-8 return stored JSON verbatim. JE-9 inspects only the first line that matches its pattern: it can discard the rest of the expression, turns misses into `null` where JavaScript would throw, and can hand a predicate a non-boolean. The exact spelling decides whether a read comes from memory, from the database or from JavaScript: `results.a.n` reads the database even when `a` is the previous step.
3. **`results` reads are found in the text and prefetched** ([JE-10](#je-10), [JE-12](#je-12), [JE-18](#je-18)). Only names written in the text are bound. Every step that a `results.<id>`, `results["…"]` or `results['…']` in the text names, strings and comments included, is fetched before the expression runs; its read then gives the value synchronously, inside nested functions too, and a failed fetch throws only where its step is read. A computed key names no step: it reads the kept outcome when another read in the text named the same step, and gives a Promise otherwise.
4. **Scopes differ per site** ([JE-22](#je-22), [JE-V1](#je-v1), [JE-33](#je-33), [JE-39](#je-39)). `sleep`, `retry_if` and `skip_expr` have no `results`; stop predicates get `results` only if their text names it; input transforms have no `result`, and `params` is always `{}`; `parallelism` sees the containing input unchanged, so an outer `iter` stays visible. No site binds `env`, and no `WM_*` name exists except `WM_SCHEDULED_FOR` in flow `skip_expr`.
5. **Lookup failures are not all `null`** ([JE-9](#je-9), [JE-18](#je-18), [JE-19](#je-19)). The JE-9 path lookup and the JE-18 fallback lookup turn misses and failures into `null`, but a fetch for a module of the current flow that already has a job throws on failure. Parallel iterations and subflows called by path start new scopes; a collapsed loop records only the loop id; a running restarted flow can read its original run.
6. **`previous_result` is positional** ([JE-36](#je-36)). The first module of every flow job, and any module at index 0 (collapsed loops included), sees the job input. Collapsing applies to deployed sequential for-loops and to while loops (previews included), never to parallel loops. The re-fetch fallback produces the *string* `"{}"`.
7. **Transforms run serially, once per step** ([JE-23](#je-23), [JE-V2](#je-v2), [JE-V5](#je-v5)). A step's transforms are evaluated one at a time, in unspecified order, each in its own runtime, stopping at the first error. Ordinary step retries reuse the recorded arguments without re-evaluating the transforms; collapsed loop bodies evaluate their transforms per iteration. Isolation does not make concurrent evaluation, a shared runtime or shared read caching behaviour-preserving.
8. **Argument references are resolved per leaf step and per attempt** ([JE-41](#je-41), [JE-42](#je-42), [JE-V3](#je-v3)). `$var:`/`$res:` markers are resolved when a script job builds its arguments, into a map separate from the recorded arguments. Expressions see unresolved strings, except in `flow_env` ([JE-38](#je-38)), and an input transform that reads a `flow_env` entry exactly stores the entry unresolved, while one that computes from a secret entry stores its result encrypted (JE-38). Recorded arguments, resolved arguments, child-job results and parent-flow errors are distinct observation points.
9. **Errors take five routes** ([JE-35](#je-35), [JE-26](#je-26)): chaining after a child completed (`InternalError`, failure module not run); first pickup of a root flow (failure module runs); first pickup of a nested flow (the parent handles it); ordinary step failures; and an unrecoverable string-valued error from `stop_after_if`, while the child job stays successful. The message wrappers are part of the contract: at a first pickup an evaluation error is named `Anyhow` and carries two `Error: ` prefixes and two Rust location suffixes, after a completed child one of each. The location suffixes must be normalised before comparing. The flow-level `skip_expr` ends a flow `skipped`, and a final module's `sleep` is evaluated, because of the virtual step after it ([JE-28](#je-28), [JE-33](#je-33)).
10. **JSON boundaries depend on the read path** ([JE-16](#je-16), [JE-44](#je-44)). Reads from the database see `jsonb`: keys reordered, exponents expanded. The in-memory previous result keeps the producer's text, including `-0`, and its consequences are observable downstream. The text a shortcut returns follows the same split: a `flow_input` member and a previous result read back from storage come in `jsonb`'s spaced form, and a previous result after a loop or `branchall` is a compact array with re-printed numbers (JE-44's table). The top-level key order of `flow_input` and of script arguments comes from a hash map and is not stable.

Each finding's tag line gives its confidence and status, and the opening says which cases are recorded. The questions still open are listed at the end.

## Design notes (not Windmill behaviour)

- **Design note (not Windmill behaviour):** the cheapest faithful design is to run the same textual pipeline (item 1 above) on the same engine family wherever expressions are evaluated; most quirks ([JE-5](#je-5), [JE-11](#je-11) to [JE-15](#je-15)) then come for free. Evaluating expressions in Bun's JavaScriptCore would diverge (for example, `Intl` exists in Bun).
- **Design note (not Windmill behaviour):** implement the [JE-9](#je-9) line matcher as specified, not a JavaScript parser, and keep every shortcut condition: they change values, not only speed.
- **Design note (not Windmill behaviour):** the design of JSON at step boundaries must choose, and test, which key order each read sees ([JE-44](#je-44)), and must not turn the hash-map order of top-level keys into a contract ([JE-16](#je-16)).
- Further design notes sit in [JE-2](#je-2) (timeouts), [JE-V5](#je-v5) (batching transforms) and [JE-43](#je-43) (a host secret layer).

## A. Engine, isolation and limits

<a id="je-1"></a>
### JE-1 · QuickJS-ng evaluates every expression that reaches the engine

**Scope:** core · **Confidence:** high (oracle-observed for the names and digits batch E3a recorded; oracle-observed since batch E3f for `queueMicrotask`, `performance`, `DOMException`, `WeakRef`, `FinalizationRegistry`, `Iterator`, `structuredClone` and `navigator`, [Q-JE-2](#q-je-2); the image's C library: source-traced, [Q-JE-16](#q-je-16)) · **Status:** confirmed; drafted (how the image links the C library's math functions) · verified at v1.767.0 only

- **Rule:**
  - An expression that no shortcut ([JE-6](#je-6) to [JE-9](#je-9)) answers is evaluated by **QuickJS-ng**, embedded through the `rquickjs` crate at version `0.11.0`. That crate switched its base engine from Bellard's QuickJS to quickjs-ng in 0.9.0; its 0.11.0 changelog identifies quickjs-ng revision `be664ca1ccd86cbadf8df7348b8e15e77a32a1ba`.
  - No V8 or `deno_core` is involved. The `deno_core` runtime in `backend/windmill-runtime-nativets/` runs `nativets` scripts, not expressions ([JE-46](#je-46)).
  - Each evaluation that reaches the engine builds a **new runtime and a new full context** and discards both afterwards. Nothing survives from one evaluation to the next: no globals, no prototype patches, no caches. Each input transform is its own evaluation ([JE-23](#je-23)). The code runs as a strict-mode global script ([JE-50](#je-50)).
  - The context gets **no host APIs** beyond what the evaluator installs: the context values, `flow_input`/`flow_env`, the helpers and `error` ([JE-10](#je-10), [JE-11](#je-11), [JE-17](#je-17), [JE-20](#je-20)).
  - **Absent** (oracle-observed): `console`, `Intl`, `atob`, `btoa`, `TextEncoder`, `TextDecoder`, `URL`, `URLSearchParams`, `fetch`, `setTimeout`, `process` and `require` all have `typeof` `"undefined"`, so a `console.log(...)` call fails. Module imports are unavailable, since the code is a script, not a module. `structuredClone` and `navigator` are absent too (source-traced: the engine does not define them).
  - **Present:** the standard ECMAScript built-ins: `JSON`, `Math`, `Date`, `RegExp` (including lookbehind and named groups), `Map`/`Set`, `Proxy`, `Promise`, `BigInt`, the ES2023 array methods and `Object.groupBy` (oracle-observed). The full context also defines, beyond ECMAScript (source-traced): `queueMicrotask`, a global function that queues an engine job ([JE-51](#je-51)); `performance`, an object with `now()` (milliseconds since the context was created, so the clock restarts at every evaluation) and `timeOrigin`; `DOMException`; `WeakRef`; `FinalizationRegistry`; and `Iterator`.
  - **Transcendental `Math` functions come from the C library.** quickjs-ng computes `Math.sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `expm1`, `log`, `log1p`, `log2`, `log10`, `sinh`, `cosh`, `tanh`, `asinh`, `acosh`, `atanh`, `cbrt` and `pow` by calling the function of the same name in the libm of the binary it is linked into. The CE image is built on Debian trixie with the GNU C library, so Windmill's values are **glibc's**: the `windmill` binary is built for the GNU/Linux target, the engine's calls into the C library's math functions stay dynamic, and at run time they resolve against the GNU C library of the runtime image, `debian:trixie-slim` ([JE-48](#je-48) gives the build). Which glibc version that is cannot be read from the source, because the base image is named by tag; the pinned image settles it ([Q-JE-16](#q-je-16)). Whether the same glibc version gives the same digits on another machine was not traced: glibc can pick CPU-specific variants of these functions at run time. Under another libm the last digit can differ: of the values a batch recorded, macOS's libm differs on `tan(1)`, `tan(1e10)`, `asin(0.3)`, `acos(0.3)`, `cosh(10)` and `atanh(0.5)`, and an fdlibm-derived libm (V8's, musl's) gives `Math.log(3)` as `1.0986122886681096` where Windmill gives `1.0986122886681098`. The recorded digits are the `math-*` cases of `conformance/exprs/je-1.yaml` (oracle run 40687124625, amd64).
  - **Build feature.** The CE and EE images are built with the `quickjs` feature (the `oss_core` feature group). A build without it fails every expression that *reaches the engine* with ``JavaScript expression evaluation requires the `quickjs` feature...``; expressions a shortcut answers still succeed.
- **Evidence:** `backend/Cargo.lock:10294-10297` (rquickjs 0.11.0), `backend/Cargo.toml:614`; feature wiring `backend/Cargo.toml:126`, `:182-204`; fresh runtime and context `backend/windmill-jseval/src/lib.rs:435-437`, installed globals `:435-552`; fallback stub `:999-1018`; shortcut order `backend/windmill-worker/src/js_eval.rs:44-85`; missing APIs: the in-repository analysis `backend/QUICKJS_MIGRATION_ANALYSIS.md` (sections 2.3 and 7); engine provenance: the rquickjs changelog entry for 0.9.0 ("Switching to quickjs-ng from quickjs as base engine") and the [0.11.0 changelog](https://github.com/DelSkayn/rquickjs/blob/v0.11.0/CHANGELOG.md). The full context: rquickjs 0.11.0 `core/src/context/async.rs:173-183` creates it with quickjs-ng's `JS_NewContext`, which in the copy rquickjs-sys 0.11.0 vendors (`quickjs/quickjs.c:2379-2403`) adds the standard intrinsics plus `WeakRef`, `DOMException` and `performance` (`:57508-57521`); `queueMicrotask` is in the global function list (`:52226-52231`). `Math` through libm: `quickjs.c:45277-45297` (each wrapper calls the C library function of the same name), `:13516-13529` (`pow`), the function table `:45299-45338`; the base image `Dockerfile:1` (`debian:trixie-slim`), used for the runtime stage at `:134`; the GNU/Linux target built without a static C runtime (`backend/.cargo/config.toml:4-10` sets only the linker; `Dockerfile:120` passes no `--target`). The recorded census and digits: the `absent-host-apis`, `present-built-ins` and `math-*` cases of `conformance/exprs/je-1.yaml`.
- **Conformance:** [JE-1/a–e](conformance.md#je-1)
- **Settled:** recorded on the oracle on CE `v1.767.0`, and read from the source at `v1.767.0`.
  - The absent and present lists were recorded, and they hold as the rule gives them. The recorded `Math` digits are the `math-*` cases named above.
  - The names the full context defines beyond ECMAScript, the strict mode of [JE-50](#je-50) and the C library's `Math` values are read from the source.
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 9](../design/README.md#requests-to-the-semantics-team): the image links the C library's math functions dynamically, against the runtime image's glibc ([Q-JE-16](#q-je-16)). This confirms the reading behind deviation D16 of the [equivalence contract](../design/0001-equivalence-contract.md#5-named-deviations): the digits are those of the engine build's C library.
- **Settled:** recorded on the oracle on CE `v1.767.0` as stated ([Q-JE-2](#q-je-2), answered; fixture `conformance/flows/je/je-open`, run `typeof`, oracle run 40994947681).
  - `typeof` gives `"function"` for `queueMicrotask`, `DOMException`, `WeakRef`, `FinalizationRegistry` and `Iterator`, and `"object"` for `performance`.
  - It gives `"undefined"` for `structuredClone` and `navigator`.

<a id="je-2"></a>
### JE-2 · An evaluation has a 20 s wall-clock limit, tried up to 3 times

**Scope:** later · **Confidence:** high (the limit, the retries, the message: source-traced; at v1.862.0, the requeue at a root flow's first transition and the timeout error that follows: oracle-observed; the monitor cancel after a first module started: oracle-observed); high (source-traced: the requeue of a flow already canceled) · **Status:** confirmed; drafted (the monitor's requeue of a flow already canceled) · verified at v1.767.0 only, except the limit, the retries, the message and the monitor's branches (re-checked at v1.862.0)

- **Rule:**
  - One evaluation attempt may run for **20 000 ms**. An attempt that does not finish in time fails with ``The expression evaluation `<expr>` took too long to execute (>20000ms)``, where `<expr>` is the trimmed text before any rewriting. For a predicate it is the `Boolean(...)`-wrapped text ([JE-5](#je-5), [JE-24](#je-24)).
  - On the worker path a timeout is retried: **up to 3 attempts in total, with a 5 s pause between attempts**, so about 70 s pass before the error surfaces. Only errors whose text contains `took too long` are retried; every other error surfaces at once.
  - No interrupt handler is installed. A CPU-bound loop keeps its thread busy after the timeout fires; the evaluator still reports the timeout error.
  - A promise that never settles (for example `new Promise(() => {})`) also ends in this timeout, and so does a chain of engine jobs that never empties ([JE-51](#je-51)).
  - The limit applies only to evaluations that reach the engine; a shortcut returns before any engine starts.
  - **The flow can be canceled, or put back in the queue, before the timeout surfaces.** While the worker evaluates a flow's transition (the transforms and predicates of the next module), nothing refreshes the flow job's ping. The server's zombie-flow monitor checks running flow jobs (kinds `flow`, `flowpreview`, `flownode`, `singlestepflow`) whose last ping is older than `FLOW_ZOMBIE_TRANSITION_TIMEOUT` seconds (default **60**; read from the environment, any text accepted). A flow whose cancel flag is already set is checked only once its ping is older than ten times that (600 s by default). The monitor parses each such flow's status and takes one of three branches, in this order:
    - **Requeue, flow already canceled** (drafted; source-traced, since the oracle never loses a transition). Whatever its `same_worker` flag and however far it got, a canceled flow is counted, per flow, each time the monitor takes it. On its first three counts the monitor puts it back in the queue: it is no longer running, and it keeps its start time and its cancel flag (canceler and reason). The next worker to pick it up completes it at once as canceled, with [FX-38](execution.md#fx-38)'s `Canceled` value, and reports that to its parent like any canceled step. On the fourth count the monitor completes the flow itself, as canceled with the same value, canceler and reason, and does not report it to its parent; it tries again on each pass until that completion succeeds. Example: a canceled `same_worker` flow whose first module has started and whose ping is 11 minutes old is requeued with its start time and cancel flag, not canceled again by `monitor`, and ends `canceled` when a worker takes it.
    - **Requeue, flow not started.** A flow that is not canceled, not `same_worker`, and has not started (its first module, and its preprocessor if it has one, still waiting) is put back in the queue: it is no longer running and its start time is cleared. Nothing stops the evaluation in progress. On the oracle's one worker the requeued flow is not picked up again before that evaluation ends, so the timeout error surfaces after the third attempt, about 70 s in: the module's step fails with it as an ordinary chaining error ([JE-35](#je-35)), and a flow without a failure module ends `failure` with that error ([JE-2/a](conformance.md#je-2), [JE-2/b](conformance.md#je-2), both at a root flow's first module).
    - **Cancel.** A flow that is not canceled and either has started (its first module is no longer waiting) or is `same_worker` is canceled with canceler `monitor` and a reason that begins `Flow <id> (<base url>/run/<id>?workspace=<w>) was cancelled because it was hanging in between 2 steps. Last ping: …` and goes on with worker details (for a subflow step: `Flow was cancelled because subflow <id> (…) was hanging in between 2 steps. …`). Because 60 s is shorter than the three attempts' 70 s, an expression that times out on every attempt at a later transition usually ends the flow as **canceled by the monitor**, not with the timeout error. The cancel branch is recorded at v1.862.0 for a flow left waiting after its first module started ([FX-42/m](conformance.md#fx-42)).

    The monitor runs only in server mode (the oracle's standalone mode includes it) and can be disabled. The outcome depends on timing: the monitor makes one pass per `LISTEN_NEW_EVENTS_INTERVAL_SEC` seconds (1 on the oracle), against the 60 s threshold and the 70 s of attempts. At v1.767.0 the requeue branch was never taken: the scan read the status column as text over PostgreSQL's binary protocol, which kept `jsonb`'s leading version byte (`0x01`) in the text, so the status never parsed and every hanging flow was canceled (see below).
- **Evidence:** `backend/windmill-jseval/src/lib.rs:22`, `:303-328`; retry loop `backend/windmill-worker/src/js_eval.rs:81-107`. The monitor: the threshold `backend/src/monitor.rs:174-177`, the scan `:4867-4890`, the restart branch `:4895-4943`, the cancel branch and its reason `:4944-5143`, `cancel_zombie_flow_job` with canceler `monitor` `:5174-5199`, the status read `:4872` (a `jsonb` column decoded as text with the type override) and parsed `:4896-4899` (a failed parse gives no status, so the restart test fails); sqlx 0.8.6 (`backend/Cargo.lock`) decodes an overridden column without the type check (`sqlx-macros-core` `src/query/output.rs:140-147`), a `jsonb` value read as a string keeps its version byte (`sqlx-postgres` `src/types/str.rs:138-142`, against `src/types/json.rs:80-96`, which strips it for `Json`), and results are fetched in binary format (`src/connection/executor.rs:247`); `backend/migrations/20250201124345_v2_job_status.up.sql:5` (`flow_status` is `JSONB`); the pass interval `backend/src/main.rs:1412`, `:1475-1490`; the call in server mode and the `DISABLE_ZOMBIE_JOBS_MONITORING` switch `:185`, `:3058-3069`; a flow job's ping is refreshed when one of its children completes (`backend/windmill-queue/src/jobs.rs:1247-1262`) and during large pushes (`backend/windmill-worker/src/worker_flow.rs:4123-4134`), not during an evaluation. Recorded: case JE-2/a of `conformance/exprs/je-2.yaml` (oracle run 40688787344). At v1.862.0: the limit and the message `backend/windmill-jseval/src/lib.rs:22 @ v1.862.0`, `:340 @ v1.862.0`; the retries `backend/windmill-worker/src/js_eval.rs:81-107 @ v1.862.0`; the monitor's threshold `backend/src/monitor.rs:197-200 @ v1.862.0`, the scan `:6765-6797 @ v1.862.0` (the status read as text, so it parses; a canceled flow's tenfold grace at `:6791`), the branch test `:6799-6810 @ v1.862.0`, the claim `:6812-6829 @ v1.862.0`, a canceled flow's count, its fourth-count completion without the parent and its requeue message `:6831-6889 @ v1.862.0`, the requeue `:6915-6927 @ v1.862.0` (the start time cleared only for a flow that is not canceled), the alert `:6929-6935 @ v1.862.0`, the limit of three `:6141 @ v1.862.0`; a worker that picks up a canceled flow completes it as canceled, `backend/windmill-worker/src/worker.rs:4886-4888 @ v1.862.0`, `backend/windmill-worker/src/worker_flow.rs:2088-2104 @ v1.862.0`; the cancel and its reason `backend/src/monitor.rs:6936-7230 @ v1.862.0`, `cancel_zombie_flow_job` with canceler `monitor` `:7363-7387 @ v1.862.0`, the call in server mode `:4168-4171 @ v1.862.0`; a flow that has not started `backend/windmill-types/src/flow_status.rs:631-639 @ v1.862.0`.
- **Conformance:** [JE-2/a, JE-2/b](conformance.md#je-2) (slow fixtures: allow at least 75 s).
- **Design note (not Windmill behaviour):** windmill-lite should keep the message. Interrupting a runaway evaluation, or dropping the retries, would be a deviation from Windmill; if adopted, it must be listed in the equivalence contract. windmill-lite has no zombie-flow monitor; whether it reproduces the monitor's cancel is a design decision.
- **Settled:** recorded on the oracle on CE `v1.767.0`, where every hanging flow was canceled.
  - [JE-2/a](conformance.md#je-2) expected the step to fail with the timeout message. The zombie-flow monitor canceled the flow at 60 s, before the third attempt ended, so the message never surfaced.
  - A root flow hanging in its first transition was canceled by `monitor` after 60.8 s, and `a` never ran (fixture `conformance/flows/je/je-51-chain`, run `chain`, the long session, oracle run 41000318656).
  - The root's `started_at` was its first one, so the monitor had not restarted it first: a restart clears the start time, and the next pickup sets a new one.
- **Settled:** re-checked in the source at `v1.862.0` and recorded on CE `v1.862.0` (oracle run 42299716256). The monitor reads the status column cast to text, so the status parses, and a flow that has not started is put back in the queue.
  - No release note names the fix. The candidates are the zombie-sweep changes of 1.768.0 and 1.819.0.
  - Case [JE-2/a](conformance.md#je-2) of `conformance/exprs/je-2.yaml` and run `chain` of `conformance/flows/je/je-51-chain` (the long session) each ended `failure` about 70.2 s after submission.
  - In both, the step failed with ``Error during isolated evaluation of expression `…`:\nThe expression evaluation `…` took too long to execute (>20000ms)`` (`ExecutionErr`). The root job's start time was cleared, as the requeue does.
  - Both cases are at a root flow's first module: the lifted expression flow has only module `b`. An earlier description of [JE-2/a](conformance.md#je-2), "a transform after a first step", was wrong, and no recorded run hangs at a later transition.
  - The limit, the retries and the message are re-verified at `v1.862.0`.

<a id="je-3"></a>
### JE-3 · An evaluation is capped at 128 MiB of heap

**Scope:** later · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - An evaluation's heap is capped at **128 MiB**. The `QUICKJS_MEMORY_LIMIT_MB` environment variable overrides the cap.
  - **How the variable is read.** Once per process, when the first flow evaluation needs the cap; a change takes effect only after a restart. The text must parse as an unsigned decimal integer: no surrounding whitespace, no fraction, no unit, an optional leading `+`. A missing variable, an unparsable value or `0` leaves the default. A value `N` gives `N × 1 048 576` bytes (so "MB" means MiB), saturating at the largest size the platform has instead of overflowing.
  - Running out of memory produces ``The expression evaluation exceeded the memory limit of <N> MB. Reduce the amount of data handled in the expression, or raise the cap via the QUICKJS_MEMORY_LIMIT_MB environment variable.``, where `<N>` is the cap in bytes divided by 1 048 576, rounded down: the configured value, or `128`.
  - QuickJS signals an out-of-memory condition either as an `InternalError` whose text is exactly `out of memory`, or as a bare `null`/`undefined` throw. The evaluator treats both as out of memory. A user's explicit `throw null` or `throw undefined` therefore *also* produces this message. A user's `throw new Error("out of memory")` stays an ordinary error.
  - Like [JE-2](#je-2), the cap applies only to evaluations that reach the engine. The variable governs flow evaluations only; the simple evaluator outside flows has a fixed 32 MiB cap ([JE-45](#je-45)).
- **Evidence:** `backend/windmill-jseval/src/lib.rs:331-364` (the default `:342`, the variable read once `:355-364`), `:366-421`; the cap passed to each evaluation `:292-293`, `:435-436`; tests `:2837-2945`. Recorded: case JE-3/a of `conformance/exprs/je-3.yaml` (oracle run 40687124625).
- **Conformance:** [JE-3/a](conformance.md#je-3)
- **Settled:** read from the source at `v1.767.0`: how the variable is parsed, which `<N>` the message prints, and that the variable does not reach the simple evaluator. [JE-3/a](conformance.md#je-3) is recorded on CE `v1.767.0` and holds.

<a id="je-48"></a>
### JE-48 · The stack limit is quickjs-ng's built-in 1 MiB, measured from where the embedding enters the engine

**Scope:** later · **Confidence:** high (the limit and the overflow behaviour: source-traced through Windmill, rquickjs 0.11.0 and quickjs-ng `be664ca`, and oracle-observed; why fewer than 1 000 frames fit on Windmill: medium; the CE image's engine build: source-traced, [Q-JE-16](#q-je-16)) · **Status:** confirmed; drafted (the CE image's engine build) · verified at v1.767.0 only

- **Rule:**
  - **No stack setting.** Windmill's evaluator creates each runtime with a heap cap only ([JE-3](#je-3)). It never sets a maximum stack size, and no environment variable changes one: `QUICKJS_MEMORY_LIMIT_MB` affects the heap only. The simple evaluator outside flows ([JE-45](#je-45)) does the same.
  - **The value.** The limit is therefore quickjs-ng's compiled-in default, `JS_DEFAULT_STACK_SIZE` = **1 MiB** (1 048 576 bytes). rquickjs 0.11.0 does not change it when it creates a runtime. The rquickjs documentation of its stack setter claims a default of 256 KiB; that comment is stale and does not describe the pinned engine.
  - **What it measures.** The limit is native (C) stack, not a count of JavaScript frames. The engine fails once the stack pointer has moved more than 1 MiB below a recorded top. With the `parallel` feature, which Windmill enables, rquickjs re-records that top every time the evaluation's future is polled, so each poll gets the full 1 MiB below the frame that polls. The engine jobs that poll runs ([JE-51](#je-51)) share that budget; the few Rust and engine frames between the poll and the first JavaScript call are charged to it too.
  - **The thread.** An evaluation runs on a Tokio blocking-pool thread. Windmill sets no thread stack size and its image sets no `RUST_MIN_STACK`, so the thread has Rust's default of 2 MiB. The engine's 1 MiB limit is therefore reached before the thread's own stack runs out.
  - **What happens on overflow.** The engine throws a `RangeError` with the message `Maximum call stack size exceeded`. It is an ordinary exception:
    - caught inside the expression, it is a value like any other;
    - uncaught, it fails the evaluation as [JE-21](#je-21) describes, so the text is `QuickJS evaluation error: Error: Maximum call stack size exceeded`, followed by the stack (its ten innermost frames, here all `at f (eval_script:…)`; see [JE-21](#je-21)), and each site wraps it ([JE-23](#je-23) to [JE-35](#je-35)).
    - An expression that holds a `;` outside quotes runs in statement mode ([JE-13](#je-13)): an uncaught overflow still fails it, but a value the expression computes, a caught overflow included, is discarded and the result is `null`.
  - **Where the engine checks:** at every JavaScript call (calls into built-ins included), while parsing deeply nested source, while parsing or stringifying deeply nested JSON (`JSON.parse`, `JSON.stringify`, the final serialisation of [JE-15](#je-15) included), and while walking proxy chains and flattening nested arrays.
  - **How many frames fit on Windmill** (oracle-observed, CE `v1.767.0` amd64). For the recursion `g(g, n) = n === 0 ? 0 : 1 + g(g, n - 1)` started from an arrow function, depths 10, 100, 300 and 600 fit, and a recursion of depth 1 000 of the same shape (`f = n => n === 0 ? 0 : 1 + f(n - 1)`) overflows. One such JavaScript call therefore takes more than about 1 KiB of C stack in Windmill's engine (1 MiB ÷ 1 000 ≈ 1 049 bytes), and at most about 1.7 KiB (1 MiB ÷ 600). The reason is the engine's build, not the limit (medium: the per-frame size was not measured): Windmill compiles quickjs-ng through rquickjs-sys's build script with the `cc` crate, under Cargo's release profile (optimisation level 3, which `cc` passes to the C compiler), with the build image's default C compiler, and **with assertions compiled in**, because the `disable-assertions` feature of rquickjs, which would define `NDEBUG`, is not enabled. The size of the interpreter's C frame for each JavaScript call follows from those choices.
  - **The CE image's engine build** (source-traced, so far as the source fixes it). The published CE image is built from the repository's `Dockerfile` with only the build argument `features=ce`, for `linux/amd64` and `linux/arm64`, so the default base images apply. The engine is compiled in the builder stage, on the image tag `rust:1.97-slim-trixie` (Debian trixie), for the host's GNU/Linux target (no `--target` and no target override), by the `cc` crate 1.3.0 with no `CC` or `CFLAGS` set, so with the compiler the base image calls `cc`. The source fixes these flags: optimisation level 3, `_GNU_SOURCE` defined, `NDEBUG` not defined, and `cc`'s defaults for a release build (position-independent code, one section per function and per datum). The C code becomes a static library inside the `windmill` binary; the binary is stripped of debug information. The source does **not** fix which compiler `cc` is or its version, since the base images are named by tag, not by digest, and both GCC and Clang are installed in the builder; only the pinned image can tell ([Q-JE-16](#q-je-16)).
  - **Depth depends on the build.** How many nested calls fit in 1 MiB depends on the size of the engine's C frames, and so on the compiler, its flags and the CPU architecture. The recordings above give Windmill's outcomes on the pinned oracle for these expressions: depths 10, 100, 300 and 600 fit, and the depth-1 000 expression overflows. They do not locate the exact limit.
- **Evidence:** no stack setting `backend/windmill-jseval/src/lib.rs:435-437`, `:972-973`; the blocking thread `:296-327`; the runtime builder, without a thread stack size, `backend/src/main.rs:221-225`; rquickjs features `backend/Cargo.toml:614`; rquickjs 0.11.0 [`runtime/raw.rs:194-199`](https://github.com/DelSkayn/rquickjs/blob/v0.11.0/core/src/runtime/raw.rs#L194) (re-recording the top, `parallel` only), [`:251-257`](https://github.com/DelSkayn/rquickjs/blob/v0.11.0/core/src/runtime/raw.rs#L251) (the opt-in setter and its stale comment), [`context/async/future.rs:91`](https://github.com/DelSkayn/rquickjs/blob/v0.11.0/core/src/context/async/future.rs#L91) (the top re-recorded on each poll); quickjs-ng [quickjs.h @ be664ca](https://github.com/quickjs-ng/quickjs/blob/be664ca1ccd86cbadf8df7348b8e15e77a32a1ba/quickjs.h) line 372 (the default) and [quickjs.c @ be664ca](https://github.com/quickjs-ng/quickjs/blob/be664ca1ccd86cbadf8df7348b8e15e77a32a1ba/quickjs.c) lines 1827-1832 (the check), 1888-1893 (the default applied when a runtime is created), 2589-2612 (limit = top minus size), 7351-7354 (the `RangeError`), 16425 (calls), 20938 (the parser), 21568 (the JSON tokenizer), 47165 and 47345 (the `JSON.parse` reviver and `JSON.stringify`). The quickjs-ng copy vendored in rquickjs-sys 0.11.0 differs from `be664ca` only by one added string-freeing helper and one promise-state constant, so its line numbers after line 4362 are 8 higher. The engine's build: rquickjs-sys 0.11.0 `build.rs:149-152` (`NDEBUG` only with `disable-assertions`), `:157-162` (the `cc` build); `disable-assertions` is off in rquickjs-core 0.11.0's `Cargo.toml:52-53` defaults and in Windmill's features `backend/Cargo.toml:614`; the release profile `backend/Cargo.toml:107-110` (no `opt-level`, so Cargo's default of 3); the build stage `Dockerfile:2`, `:24-26`, `:96-120` (no `CC` set, no `--target`), the strip `:125-127`, the binary copied into the runtime stage `:134`, `:142`, `:280`; the `cc` crate `backend/Cargo.lock:2292-2294`; no target override in `backend/.cargo/config.toml:1-24` (only linker settings); the published image's build `.github/workflows/docker-image.yml:86-100` (`features=ce`, both platforms). Recorded: cases JE-48/a–d and the `catchable` and `depth-bracket` variants of `conformance/exprs/je-48.yaml` (oracle runs 40687124625 and 40691336592).
- **Conformance:** [JE-48/a–d](conformance.md#je-48)
- **Design note (not Windmill behaviour):** pinning the same 1 MiB keeps the limit equal, but an engine compiled differently still overflows at a different depth. windmill-lite's own engine, built at `-O2` with `NDEBUG`, overflows the depth-1 000 recursion only at 1 037 to 1 089 frames depending on the platform, so it succeeds where Windmill's recorded run fails. Whether windmill-lite must match that outcome, or lists it as a deviation, is a compatibility decision for the equivalence contract (the [design record](../design/0001-equivalence-contract.md)); this reference does not settle it. A portable smoke test that holds for both builds could check that depth 600 fits and that depth 1 000 000 overflows; that is a proposal, not Windmill behaviour. Calibrating windmill-lite's frames to Windmill's would need the same compiler, at the same version, with the flags the source fixes; the source does not name the compiler ([Q-JE-16](#q-je-16)).
- **Settled:** read from the source at `v1.767.0` and the recordings: they do not establish that a conforming engine may give either outcome between depths 600 and 1 000 000. The smoke test in the design note is a proposal, not Windmill behaviour.
- **Settled:** recorded on the oracle on CE `v1.767.0`, after an independent check of the source trace.
  - [JE-48/a](conformance.md#je-48) expected a recursion of depth 1 000 to fit. On the oracle it overflows, while depths up to 600 fit.
  - The catalogue's [JE-48](conformance.md#je-48) expressions hold a `;`, so they run in statement mode: [JE-48/c](conformance.md#je-48)'s caught value is discarded and the result is `null`. A semicolon-free variant returns `["RangeError","Maximum call stack size exceeded"]`.
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 9](../design/README.md#requests-to-the-semantics-team): what the source fixes about the CE image's engine build, and what it does not ([Q-JE-16](#q-je-16)). This confirms the reading behind deviation D17 of the [equivalence contract](../design/0001-equivalence-contract.md#5-named-deviations): the overflow depth follows the compiled engine's frames. A calibration is possible only once the compiler is known.

<a id="je-49"></a>
### JE-49 · Context values nested deeper than 127 levels fail before evaluation

**Scope:** later · **Confidence:** high (source-traced and oracle-observed; a deep `flow_input` member reaching the binding with the predicted position: oracle-observed; the `flow_env` member: source-traced) · **Status:** confirmed; drafted (what a deep `flow_env` member does) · verified at v1.767.0 only

- **Rule:**
  - **Where the limit sits.** Before QuickJS runs, every bound context value is parsed from its JSON text into a Rust JSON tree and then converted ([JE-16](#je-16)). The parser is serde_json 1.0.151 without its `unbounded_depth` feature (no manifest in the workspace enables it). It allows at most **127 nested arrays or objects**: entering the 128th fails.
  - **Which values:** `previous_result` and `result`, `iter`, `params` and the other names of the transform context, each value of `flow_env`, and the whole `flow_input` object. For `flow_input` the outer object is the first level, so a key whose value is 127 levels deep already fails.
  - **What fails.** The evaluation fails with serde_json's text, `recursion limit exceeded at line <l> column <c>`, without the `QuickJS evaluation error: ` prefix, and each site wraps it as usual. No JavaScript runs.
  - **Which text the position counts in** (source-traced). For a transform-context value (`previous_result`, `result`, `iter`, …) and for each member of `flow_env`, the line and column count in that value's own JSON text as it is held: the producer's text for an in-memory previous result, the stored text otherwise. `flow_input` is different: the evaluator first writes the whole input object out again, compactly (`{"<key>":<value>,…}`, no spaces between the outer keys), with each member's value copied in as its held text (from the database that is `jsonb`'s output, `{"a": 1}` with spaces), and parses that. Its position therefore counts from the outer `{` and includes the keys before the deep member, in the outer object's hash-map order ([JE-16](#je-16)), so with several keys it can change from run to run.
  - **Which value is reported when several are too deep** (source-traced). The values are converted one at a time and the first failure ends the evaluation. The order is: the transform-context values the text names, in the transform context's hash-map order (not by name, and not stable between runs); then `previous_result` when only the `error` text or a previous-step spelling added it ([JE-10](#je-10)); then `flow_input`; then the members of `flow_env`, in its hash-map order.
  - **What reaches the binding** (source-traced 2026-10-29). Nothing before the evaluator limits the depth of a `flow_input` member or a `flow_env` member. The run API parses the request body as an object whose members are kept as raw JSON text, and serde_json reads a raw member without any depth budget; the deployment decodes `flow_env` the same way, as raw member texts; PostgreSQL's `jsonb` accepts far deeper nesting. So a run started with `{"k": <127 nested arrays>}` and a deployed flow with a `flow_env` member 128 levels deep both reach the binding and fail there, as this finding says.
  - **What does not fail.** A shortcut ([JE-6](#je-6) to [JE-9](#je-9)) returns stored JSON without parsing it, so `x = previous_result` passes a value of any depth through. Values built inside the expression have no such limit; only the stack limit ([JE-48](#je-48)) applies to them.
  - Depth counts containers: `[]` is depth 1 and `[[]]` depth 2.
- **Evidence:** context parsing `backend/windmill-jseval/src/lib.rs:455-470` (`flow_input` re-serialised and parsed; transform-context values parsed), `:473-482` (`flow_env`); the order of the names converted `:267-284` (the transform context's keys first, then `previous_result`, then `flow_input`), the hash maps `:19`, `:236-238`; conversion `:825-862`; serde_json features `backend/Cargo.toml:435`; serde_json 1.0.151 [`src/de.rs:63`](https://github.com/serde-rs/json/blob/v1.0.151/src/de.rs#L63) (the depth budget of 128), [`:1357-1387`](https://github.com/serde-rs/json/blob/v1.0.151/src/de.rs#L1357) (the check), [`src/error.rs:384`](https://github.com/serde-rs/json/blob/v1.0.151/src/error.rs#L384) (the message) and [`:405-415`](https://github.com/serde-rs/json/blob/v1.0.151/src/error.rs#L405) (the position suffix). Recorded: runs `je49-a`, `je49-b` and `je49-c` of `conformance/flows/je/sites` (oracle run 40687124625).
- **Conformance:** [JE-49/a–e](conformance.md#je-49)
- **Design note (not Windmill behaviour):** an engine that parses context JSON inside JavaScript (`JSON.parse`) has no 127-level limit, so it accepts values that Windmill rejects. Reproducing JE-49 needs an explicit depth check before binding.
- **Settled:** recorded on the oracle on CE `v1.767.0` as stated, after an independent check of the source trace: a Bun step's 128-level result reaches the binding and fails with `recursion limit exceeded at line 1 column 128`, without the `QuickJS evaluation error: ` prefix.
- **Settled:** read from the source at `v1.767.0` ([Q-JE-15](#q-je-15)): nothing before the binding limits the depth of a `flow_input` or `flow_env` member.
  - The run API parses the body into members held as raw text (`backend/windmill-api/src/args.rs:668-691`), and serde_json 1.0.151 reads a raw value by skipping it with an explicit stack and no depth budget (`src/de.rs:1102-1162`, `:1285-1293`).
  - The deployed flow's `flow_env` is a map of raw member texts in the typed flow value (`backend/windmill-types/src/flows.rs:304`), decoded the same way at deploy and at run time.
  - Cases [JE-49/d](conformance.md#je-49) and [JE-49/e](conformance.md#je-49) give the expected texts.
- **Settled:** [JE-49/d](conformance.md#je-49) is recorded on the oracle on CE `v1.767.0` as predicted (fixture `conformance/flows/je/je-49-deep`, run `deep_input`, oracle run 40994947681): the run API accepted a `flow_input` member 127 levels deep, and `a` failed with `recursion limit exceeded at line 1 column 132`, without `QuickJS evaluation error`.
- **Not recorded:** [JE-49/e](conformance.md#je-49), because deploying a flow whose `flow_env` member is 128 levels deep crashed the CE server (oracle run 40990751153) and ended the session.
  - The source shows no deploy-time parse that refuses or depth-limits the member, and the crash's cause is not traced, so the `flow_env` half stays drafted.
  - The design README's [recording requests](../design/README.md#recording-requests) ask for a recording in a session of its own that keeps the server's log.

<a id="je-50"></a>
### JE-50 · Expressions run as strict-mode global scripts

**Scope:** core · **Confidence:** high (source-traced through Windmill and rquickjs 0.11.0; `this` in a plain call: oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - The evaluator runs every piece of code it builds with rquickjs's default evaluation, which is a **global script** (not a module) with **strict mode forced**, under the file name `eval_script`. That covers the wrapped expression ([JE-13](#je-13)), the `error` set-up ([JE-17](#je-17)) and the helper set-ups ([JE-20](#je-20)). No `"use strict"` directive is needed or visible: the whole script, and every function it defines, is strict.
  - Observable consequences, all ordinary ECMAScript strict-mode rules:
    - `this` inside a plain function call is `undefined`, not the global object;
    - assigning to an undeclared name throws a `ReferenceError` (`<name> is not defined`) instead of creating a global;
    - `with`, legacy octal literals such as `010`, and `delete` of a plain name are syntax errors;
    - assigning to a read-only property, or adding one to a frozen object, throws a `TypeError`.
  - The simple evaluator outside flows ([JE-45](#je-45)) evaluates the same way.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:525`, `:544-552`, `:636`, `:662`, `:787`, `:800`, `:818` (each set-up evaluated with the default options), `:555-562` (the wrapped expression), `:988` (the simple evaluator); rquickjs 0.11.0 `core/src/context/ctx.rs:67-78` (the default options: global, strict), `:160-163` (`eval` uses them), `:180-201` (the file name `eval_script`); quickjs-ng's strict flag `quickjs/quickjs.c:34956` in rquickjs-sys 0.11.0.
- **Conformance:** [JE-50/a](conformance.md#je-50)
- **Settled:** [JE-50/a](conformance.md#je-50) is recorded on the oracle on CE `v1.767.0` as predicted ([Q-JE-12](#q-je-12)): `typeof (function () { return this })()` gave `"undefined"` (fixture `conformance/flows/je/je-open`, run `je50a`, oracle run 40994947681).

<a id="je-51"></a>
### JE-51 · The engine's job queue is drained before the result is read, and a throwing job is ignored

**Scope:** later · **Confidence:** high (source-traced through Windmill, rquickjs 0.11.0 and quickjs-ng; a throwing job and a never-ending chain: oracle-observed) · **Status:** confirmed · verified at v1.767.0 only, except the outcome of a chain that never ends at a root flow's first module (re-checked at v1.862.0)

- **Rule:**
  - The evaluation runs as a future that rquickjs polls. On each poll it first checks whether the expression's result promise has settled, and reads it if so. Otherwise it drives the pending host calls (the `variable`, `resource`, `flow_user_state` and `results` lookups, [JE-18](#je-18), [JE-20](#je-20)), then runs **every** queued engine job, in the order queued, including the jobs those jobs queue, until the queue is empty, and polls again.
  - **Consequences:**
    - Jobs the expression queues (promise reactions, `queueMicrotask` callbacks) run in first-in, first-out order, before the result is serialised whenever they were queued before the serialising reaction.
    - The result is read only after the queue empties. A job chain that never ends (for example a callback that queues itself again) therefore keeps the evaluation from finishing, even after the value has settled: each attempt ends in the timeout of [JE-2](#je-2). In a flow, after a first step the zombie-flow monitor cancels the flow after about 60 s, before the third attempt ends; at a root flow's first module the monitor puts the flow back in the queue instead, and the step fails with the timeout error after the third attempt (recorded at the first module, [JE-2/b](conformance.md#je-2), at v1.862.0).
    - A job whose function throws, as a `queueMicrotask` callback that throws does, is **dropped**: it neither fails the evaluation nor appears in any message, and the evaluation goes on. (A promise reaction never throws in this sense: an error inside it rejects the promise it belongs to.)
    - No unhandled-rejection tracking is installed: a rejected promise that is not the expression's result does not fail the evaluation.
- **Evidence:** the evaluation awaited inside rquickjs's `async_with!` `backend/windmill-jseval/src/lib.rs:451`, `:562-565`; rquickjs 0.11.0 `core/src/context/async/future.rs:107-150` (each poll: the result first, then the host-call scheduler, then every pending job until none is left; a job error is ignored), `core/src/value/promise.rs:186-215` (the result promise's future); quickjs-ng `JS_ExecutePendingJob` (`quickjs/quickjs.c:2041-2068` in rquickjs-sys 0.11.0: one job per call, an exception reported to the caller and not rethrown) and `queueMicrotask` (`:37737-37751`).
- **Conformance:** [JE-51/a](conformance.md#je-51)
- **Settled:** recorded on the oracle on CE `v1.767.0` ([Q-JE-12](#q-je-12)).
  - A `queueMicrotask` callback that throws left the evaluation to succeed with `1`, and no message mentions it (fixture `conformance/flows/je/je-open`, run `je51a`, oracle run 40994947681).
  - A callback that queues itself again at the first module's transform kept the evaluation from finishing until the monitor canceled the flow after 60.8 s (fixture `conformance/flows/je/je-51-chain`, run `chain`, the long session, oracle run 41000318656).
- **Settled:** recorded on CE `v1.862.0` (oracle run 42299716256): at a root flow's first module the monitor puts the flow back in the queue instead of canceling it ([JE-2](#je-2)). The never-ending chain of run `chain` therefore ends with [JE-2](#je-2)'s timeout error after the third attempt, about 70.2 s in, and the flow fails. The queue rules themselves are verified at `v1.767.0` only.

<a id="je-52"></a>
### JE-52 · Unpaired surrogates: results carry them escaped; an error message holding one is dropped

**Scope:** later · **Confidence:** medium (source-traced through rquickjs 0.11.0 and quickjs-ng); high (the dropped error message: oracle-observed) · **Status:** confirmed; drafted (results carrying an unpaired surrogate escaped) · verified at v1.767.0 only

- **Rule:**
  - **Results.** A value leaves the engine only through the `JSON.stringify` of [JE-15](#je-15). quickjs-ng's `JSON.stringify` writes each unpaired surrogate code unit as a six-character escape with **lowercase** hex (`"\ud83d"`); a valid surrogate pair is written as the character itself. The evaluator's output text therefore never holds a raw lone surrogate. What happens when that text is then stored (as step arguments, through PostgreSQL `jsonb`) belongs to [execution](execution.md) ([FX-48](execution.md#fx-48)).
  - **Error messages.** When an uncaught error's `message` holds an unpaired surrogate, the engine encodes it for the host as a three-byte sequence that is not valid UTF-8; rquickjs then fails to read the message and treats it as absent. The evaluator's text is `QuickJS evaluation error: Error:` followed directly by a newline and the stack ([JE-21](#je-21)): the message is **dropped**, and nothing of it reaches the step error.
- **Evidence:** quickjs-ng's string quoting for JSON `quickjs/quickjs.c:13183-13248` in rquickjs-sys 0.11.0 (surrogates and control characters escaped as `\u` with four lowercase hex digits); the host encoding `:4238-4352` (unpaired surrogates kept as three-byte sequences); rquickjs 0.11.0 `core/src/value/string.rs:11-26` (a strict UTF-8 check on every string read), `core/src/value/exception.rs:73-78` (the message read, a failure giving none) and `:217-230` (the display without a message); the serialisation `backend/windmill-jseval/src/lib.rs:555-567`.
- **Conformance:** [JE-52/a](conformance.md#je-52)
- **Settled:** [JE-52/a](conformance.md#je-52) is recorded on the oracle on CE `v1.767.0` as predicted ([Q-JE-12](#q-je-12); fixture `conformance/flows/je/je-open`, run `je52a`, oracle run 40994947681).
  - An error whose message holds `\ud83d` failed `b` with `QuickJS evaluation error: Error:` followed directly by the stack (`\n    at <anonymous> (eval_script:1:46)…`), and nothing after `Error:` holds `bad`.
  - The results half (the escaped surrogate in the evaluator's output) is not observable through a flow run and stays drafted.

<a id="je-4"></a>
### JE-4 · Reserved (unused)

**Status:** withdrawn

## B. The evaluation pipeline and its shortcuts

Every flow expression goes through one entry point. It **trims** the text ([JE-5](#je-5)) and then tries four shortcuts in a fixed order: [JE-6](#je-6) → [JE-7](#je-7) → [JE-8](#je-8) → [JE-9](#je-9). Only if all four miss does QuickJS run ([section C](#c-the-quickjs-path)). The shortcuts return **stored JSON text verbatim**, with no JavaScript round trip, so they can differ from the QuickJS path in number precision, key order and leniency. A predicate's text starts with `Boolean(`, so JE-6 to JE-8 never fire for predicates, but JE-9 can ([JE-24](#je-24)).

<a id="je-5"></a>
### JE-5 · Trimming, and what error messages quote

**Scope:** core (evaluation); later (message spelling) · **Confidence:** high (oracle-observed) · **Status:** confirmed; drafted (the 2026-10-28 additions for design request 8) · verified at v1.767.0 only

- **Rule:**
  - **What is trimmed.** The evaluator removes leading and trailing whitespace, newlines included, from the text it evaluates. The shortcuts and the statement-mode detection ([JE-13](#je-13)) see the trimmed text.
    - "Whitespace" is every character with the Unicode `White_Space` property, the set Rust's string trim removes: ASCII space, tab, `\n`, `\r`, vertical tab and form feed, and also U+0085, U+00A0, U+1680, U+2000 to U+200A, U+2028, U+2029, U+202F, U+205F and U+3000. A zero-width space (U+200B) and a byte order mark (U+FEFF) are not `White_Space` and stay.
  - **What messages quote.**
    - Site error messages (``Error during isolated evaluation of expression `…` ``, ``Error during evaluation of expression `…` `` and the predicate log lines) quote the expression **as written in the flow**, untrimmed.
    - The timeout message ([JE-2](#je-2)) quotes the trimmed text.
  - **Predicates are wrapped before trimming.** The text evaluated is `Boolean(` + the expression as written + `)`. Whitespace and newlines inside the wrapper survive; only the outside of the wrapper is trimmed ([JE-24](#je-24)).
- **Evidence:** `backend/windmill-worker/src/js_eval.rs:36` (the standard library's trim, defined by `White_Space`); `backend/windmill-worker/src/worker_flow.rs:2451-2452`, `:2691-2694`, `:2763-2765`; `backend/windmill-jseval/src/lib.rs:243`, `:324-327`, `:866` (statement detection trims again, a no-op).
- **Conformance:** [JE-5/a, JE-5/b](conformance.md#je-5)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 8](../design/README.md#requests-to-the-semantics-team): which characters "whitespace" means. This confirms the reading windmill-lite's textual pipeline took: Unicode `White_Space`, as Rust's trim removes it.

<a id="je-6"></a>
### JE-6 · An exact context name returns the stored value verbatim

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - If the trimmed text is exactly the name of a value in the evaluation context, that value's stored JSON is returned unchanged.
  - The possible names depend on the site ([JE-22](#je-22)): `previous_result`, `result`, `params`, `resume`, `resumes`, `approvers`, `all_iters`, `started_at`, `flow_job_id`.
  - `flow_input` and `flow_env` are passed separately, not as context entries, so this shortcut does not apply to them; [JE-7](#je-7) does.
  - "Unchanged" means the text the worker holds for that name. For `previous_result` that text depends on where the value came from ([JE-44](#je-44), the table of returned texts).
- **Evidence:** `backend/windmill-worker/src/js_eval.rs:44-46`.
- **Conformance:** [JE-6/a, JE-6/b](conformance.md#je-6)

<a id="je-7"></a>
### JE-7 · A top-level `flow_input` or `flow_env` key returns the stored value verbatim

**Scope:** core (plain keys); later (dotted-key quirk) · **Confidence:** high (oracle-observed; the empty key: source-traced) · **Status:** confirmed; drafted (the empty key, a 2026-10-28 addition for design request 8) · verified at v1.767.0 only

- **Rule:**
  - **Dot form.** If the text starts with `flow_input` followed by `.`, *everything after the first dot* is used as **one** key of the flow input. If the input has that key, its stored JSON is returned verbatim. The key may be empty: `flow_input.` looks up the key `""`, and returns its value when the input has a key that is the empty string (otherwise the text goes to the engine, where it is a `SyntaxError`).
  - **Bracket form.** For `flow_input["…"]`, the text must end with `"]` and the key between the quotes must be non-empty.
  - `flow_env.<…>` and `flow_env["…"]` behave the same way against the flow env ([JE-38](#je-38)).
  - **On a miss**, the text is evaluated on the QuickJS path with ordinary JavaScript semantics. Only a missing **direct** property of an existing object yields `null` ([JE-15](#je-15)); `flow_input.absent.child` throws a `TypeError` and the step fails.
  - **Quirk:** `flow_input.a.b` first looks up a top-level key literally named `a.b`. Only if there is none does JavaScript evaluate `flow_input.a.b`.
  - The returned text is exactly the stored text, so a number like `12345678901234567890` keeps its full precision. JavaScript arithmetic on it does not ([JE-16](#je-16)).
  - **Which text that is.** The flow input is the flow job's arguments as decoded from its `jsonb` column, member by member without re-encoding. A member is therefore returned as PostgreSQL prints the stored `jsonb`: an object or array value has `": "` after each key and `", "` between members and items, its keys are in `jsonb` order, and its numbers are in `numeric`'s spelling ([JE-44](#je-44)). `flow_input.o` with `o` submitted as `{"b":1,"a":[1,2]}` returns `{"a": [1, 2], "b": 1}`, not a compact text.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:51-55` (the prefixes), `:117-163` (`:136-138` the dot form, with no emptiness check; `:139-150` the bracket form, whose key must be non-empty), `backend/windmill-worker/src/js_eval.rs:48-52`, `:81-107`; the flow input's source `backend/windmill-worker/src/worker_flow.rs:3186-3194`, its type and query `backend/windmill-queue/src/jobs.rs:2754-2758`, `:3231-3241` (the arguments decoded as raw text per member from `v2_job.args`).
- **Conformance:** [JE-7/a–g](conformance.md#je-7)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 8](../design/README.md#requests-to-the-semantics-team), which checked two readings windmill-lite's textual pipeline took.
  - The dot form takes an empty key: confirmed. This reading stays source-traced.
  - A member read from storage was read as a compact stored text: **corrected**. An object or array member comes back in `jsonb`'s printed form, with a space after each `:` and `,`; scalars agree with the compact reading.
  - When this was checked, windmill-lite's tests pinned a compact text for an object or array member of `flow_input`, so they had to change.
- **Settled:** the correction is recorded on the oracle on CE `v1.767.0`: `flow_input.o`, with `o` submitted as `{"b": 1, "a": 2}`, returns `{"a": 2, "b": 1}`, spaced and in `jsonb` order, both at the first module and after a step ([JE-44/d](conformance.md#je-44); `conformance/flows/je/shortcut-texts`, oracle run 40794872025).

<a id="je-8"></a>
### JE-8 · The previous step's id returns `previous_result` verbatim

**Scope:** core (named previous id); later (empty-id spellings) · **Confidence:** high (oracle-observed; the re-printed numbers after a loop and the texts read back from storage: source-traced) · **Status:** confirmed; drafted (the 2026-10-28 additions for design request 8, except the compact text after a loop) · verified at v1.767.0 only

- **Rule:**
  - When the site has a results context and its context holds `previous_result`, four spellings return `previous_result` verbatim: `results.<P>`, `results?.<P>`, `results["<P>"]` and `results?.["<P>"]`, where `<P>` is the previous id.
  - The text must be **exactly** one of these four. A longer path such as `results.a.n` is not one of them and goes to [JE-9](#je-9) ([JE-V6](#je-v6)).
  - **Empty previous id.** The spellings are built even when the previous id is empty. At the first module of a flow or body the previous id is `""`, so the exact texts `results[""]` and `results?.[""]` return `previous_result`, which is that flow job's input object ([JE-36](#je-36)). So do `results.` and `results?.`, which are not valid JavaScript.
  - On the QuickJS path, the `results` proxy compares against the same empty id, so `results[""]` inside a larger expression also yields `previous_result` ([JE-18](#je-18)).
  - **"Verbatim" means the producer's text** (oracle-observed). The shortcut returns the previous step's in-memory result text, in the producer's key order and spelling. Where that text is stored as step arguments it is `jsonb`-normalised ([JE-44](#je-44)), but a site that quotes the value keeps it: when a `timeout` of `results.p` (with `p` the previous step, returning `{"b":1,"a":2}`) fails the integer parse, the message ends `Value was: {"b":1,"a":2}`, while the same expression reaching `p` through the [JE-9](#je-9) lookup (another step in between) quotes the stored text, `Value was: {"a": 2, "b": 1}` ([JE-29](#je-29)).
  - **"Verbatim" depends on where `previous_result` came from.** The producer's text holds only after an ordinary step whose job completed in the same transition. At other positions `previous_result` is a text the worker built, which the shortcut returns as it is ([JE-44](#je-44) gives the table): at the first module and in the preprocessor, a compact object of the flow arguments whose member values are `jsonb`'s printed text; after a loop or `branchall`, a compact array the worker rewrote from the stored child results; and when `previous_result` was read back from storage, `jsonb`'s printed text.
- **Evidence:** `backend/windmill-worker/src/js_eval.rs:54-72`; previous-id computation `backend/windmill-worker/src/worker_flow.rs:3658-3663`; proxy `backend/windmill-jseval/src/lib.rs:805-817`; where `previous_result` comes from `backend/windmill-worker/src/worker_flow.rs:3324-3346`, `:3776-3792`, `:2299-2326`, `:6234-6264`. Recorded: runs `je8-a`, `je8-b`, `je8-order-transform`, `je8-order-timeout` and `je8-order-timeout-db` of `conformance/flows/je/shortcuts`, cases JE-8/c and JE-8/d of `conformance/exprs/je-8.yaml` (oracle run 40687124625).
- **Conformance:** [JE-8/a–d](conformance.md#je-8)
- **Settled:** recorded on the oracle on CE `v1.767.0`, as a key-order discriminator: a quoting site shows the producer's text through this shortcut, and the `jsonb` text through [JE-9](#je-9).
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 8](../design/README.md#requests-to-the-semantics-team): which text "verbatim" is at the positions where `previous_result` was not produced in memory.
  - windmill-lite's textual pipeline read a value from storage as the compact stored text. That reading is **corrected** for the step after a loop or `branchall`, where numbers are re-printed ([JE-44](#je-44)), and for a `previous_result` read back from storage, which is spaced.
  - When this was checked, windmill-lite's tests pinned those texts, so they had to change.
- **Settled:** the text right after a loop is recorded on the oracle on CE `v1.767.0` ([JE-44/e](conformance.md#je-44); `conformance/flows/je/shortcut-texts` run `loop_prev`, oracle run 40794872025).
  - `results.l`, with the loop's iteration returning `{"b":1,"a":2}`, returns `[{"a":2,"b":1}]`, compact and in `jsonb` key order.
  - The re-printed numbers and the texts read back from storage were not part of that recording. After an identity job, `previous_result` is `jsonb`'s printed text ([JE-44](#je-44)).

<a id="je-9"></a>
### JE-9 · Simple `results` paths are served by a lenient database lookup

**Scope:** core (shortcut and leniency); later (first-match `.length` decline) · **Confidence:** high (oracle-observed; per-path `#>` edge cases: medium) · **Status:** confirmed; drafted (the 2026-10-28 additions for design request 8) · verified at v1.767.0 only

- **Rule:**
  - **Where it applies.** At every site with both an authenticated client and a results context: step input transforms, the loop iterator, `parallelism`, `timeout`, and predicates (`skip_if` and `branchone` always; `stop_after_if` and `stop_after_all_iters_if` when their text mentions `results`). It does not apply to `sleep`, `retry_if` or flow `skip_expr` (no results context) or to `suspend.user_groups_required` (no client). See [JE-22](#je-22).
  - **What a qualifying line is.** A line qualifies when, by itself and starting at column 0, it has this form:
    1. `results` (optionally `results?`), then `.` and a step id made of `[A-Za-z0-9_]`;
    2. optionally one array index written `[<digits>]` immediately after the step id;
    3. optionally one or more `.segment` parts, each made of `[A-Za-z0-9_]`, so digit-only segments are allowed.

    Optional chaining after the step id (`results.a?.b`) does not qualify, and neither does an index anywhere other than right after the step id (`results.a.b[0]`).
  - **Line-by-line matching.** The pattern is matched against each line of the trimmed text. Only the **first** matching line is inspected:
    - if its last segment is `length`, the whole shortcut declines and the text goes to QuickJS; later lines are **not** searched for another match;
    - otherwise the shortcut fires on that line: **all other text is ignored**, and no JavaScript runs.
  - Indented lines never qualify. The first line is never indented, because the text is trimmed.
  - **Where a line ends.** Lines are split at `\n` only. A `\r` before the `\n` stays part of the line, and so does any trailing space or tab; since neither is a character the pattern allows, such a line does not qualify. Only the last line has its trailing whitespace removed, by the trim.
  - **The `length` decline reads the last `.segment` only.** A step whose id is `length` (`results.length`, or `results.length.x`) is looked up like any other id; only a path whose final `.segment` is `length` (`results.a.length`, `results.length.length`) declines.
  - In a predicate, the shortcut's value goes to the strict boolean check ([JE-24](#je-24)).
  - **How it resolves.** The step's stored result is looked up through the "result by node id" lookup ([JE-19](#je-19) gives the resolution order). The path is then applied the way Postgres's `#>` operator applies a path to `jsonb`:
    - a missing step, a lookup failure, a missing key, a type mismatch or a `null` intermediate all give **`null`**, never an error;
    - for a step whose stored result is a list of child jobs (a loop or `branchall` module), the first path element must be the numeric index, which selects that child's result; a non-numeric first element gives `null`;
    - the returned text is the database's `jsonb` text ([JE-44](#je-44)).
  - **This lookup is more lenient than JavaScript.** With `a` returning `{}`, `results.a.b.c` gives `null` here, where JavaScript would throw. `results.nope.x` gives `null` where JavaScript would throw a `TypeError`. `results.a.0` is not valid JavaScript but resolves here.
  - It reads the database even when the step is the previous one ([JE-V6](#je-v6)).
- **Evidence:** pattern and fallback `backend/windmill-jseval/src/lib.rs:73-75` (multi-line mode without CRLF mode, so `^` and `$` meet `\n` only), `:165-218` (first-match inspection `:184-197`; the decline tests the last segment of the path after the step id, `:170-178`); dispatch `backend/windmill-worker/src/js_eval.rs:74-79`; predicate wrapping `backend/windmill-worker/src/worker_flow.rs:2451-2466`; lookup `backend/windmill-queue/src/jobs.rs:4403-4461`, `:4711-4777`; endpoint `backend/windmill-common/src/client.rs:137-155`; test `backend/tests/worker.rs:5731-5778`.
- **Conformance:** [JE-9/a–l](conformance.md#je-9)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 8](../design/README.md#requests-to-the-semantics-team): where a line ends, and that a step id `length` does not decline. This confirms the readings windmill-lite's textual pipeline took: lines end at `\n` only, and a step id `length` does not decline.
- **Note:** [CF-19](control-flow.md#cf-19) once drafted a whole-expression
  form of this shortcut. The oracle settled that dispute
  ([Q-CF-16](control-flow.md#q-cf-16), answered) for the line-by-line
  reading this finding gives, which [CF-V6](control-flow.md#cf-v6) and
  CF-19's route 4 now state.

## C. The QuickJS path

<a id="je-10"></a>
### JE-10 · Names are bound only if they appear in the expression text

**Scope:** core (binding rule, `flow_env` default); later (computed access, assignment) · **Confidence:** high (oracle-observed; assignment: source-traced) · **Status:** confirmed; drafted (which bindings can be assigned) · verified at v1.767.0 only

- **Rule:**
  - A context value ([JE-22](#je-22)) is defined only if its name appears **as a substring** of the trimmed text. Substring matching makes this a superset: `results` also binds `result`.
  - `flow_input` is bound only if the text contains `flow_input`. When the site has no flow input, it is bound to `null`.
  - `flow_env` is bound only if the text contains `flow_env`. It is then a plain object holding the resolved flow env ([JE-38](#je-38)), or `{}` when there is none.
  - `previous_result` is additionally bound when the text contains `error` ([JE-17](#je-17)) or one of the previous-step spellings of [JE-8](#je-8).
  - A name the text never mentions literally is unavailable: computed access such as `globalThis["fl"+"ow_input"]` gives `undefined`.
  - **Two kinds of binding.** `results` and `error` are lexical global bindings, not properties of `globalThis`. Context values, `flow_input`, `flow_env` and the helper functions *are* `globalThis` properties.
  - **Which can be assigned.** `results` is declared `const`: assigning to it (for example `results = 1`) throws a `TypeError` with the message `'results' is read-only`, so the evaluation fails with `QuickJS evaluation error: Error: 'results' is read-only`. `error` is declared with `let`, so the expression may assign to it. Context values, `flow_input`, `flow_env` and the helpers are ordinary writable global properties.
  - Values are copied in as fresh JavaScript values ([JE-16](#je-16)); mutating them affects nothing outside the evaluation.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:257-290`, `:455-492`, `:494-526` (`error` declared with `let`, `:497`), `:805-817` (`results` declared `const`, `:806`); the strict-mode assignment check on a read-only global binding, `quickjs/quickjs.c:10370-10401` and `:7337-7345` in rquickjs-sys 0.11.0.
- **Conformance:** [JE-10/a–e](conformance.md#je-10)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 9](../design/README.md#requests-to-the-semantics-team): `results` is a constant, but `error` is a `let` binding and can be assigned. This half corrects the reading that both lexical bindings are constants.

<a id="je-11"></a>
### JE-11 · Calls to `variable(`, `resource(` and `flow_user_state(` are rewritten textually

**Scope:** later · **Confidence:** high (oracle-observed; the count's start, the unclosed call and the panic's outcome: source-traced) · **Status:** confirmed; drafted (the 2026-10-28 additions for design request 8 and the 2026-10-29 additions for design request 10) · verified at v1.767.0 only, except the rewrite's code and its limit in a non-`async` function (re-checked at v1.862.0)

- **Rule:**
  - Before evaluation, every occurrence of the character sequences `variable(`, `resource(` and `flow_user_state(` is rewritten so that the call is awaited: `F(args)` becomes `(await F(args))`. The three names are rewritten in that order, each over the text the previous one produced.
  - **How the text is cut.** The text is split at every occurrence of `F(`. The part before the first occurrence is kept as it is. Each later part, the text from just after one `F(` up to the next `F(` or the end of the text, is rewritten on its own: it is prefixed with `(await F(` and gets one `)` inserted.
  - The inserted `)` goes where the call's own parentheses balance: `(` and `)` are counted from the start of the part, that is from just after the call's opening parenthesis. Parentheses inside string literals count too.
    - **When they never balance** within the part, the inserted `)` goes at the end of the part: before the next `F(` of the same name, or at the end of the text.
    - **The position is counted in characters but applied as a byte offset,** both for a call that closes and for one that never does. The count starts at the call, not at the start of the text, so only the characters between the call's opening parenthesis and the insertion point matter: text before the call, ASCII or not, shifts nothing (`"é" + variable("x")` is rewritten correctly). When that stretch is ASCII, the two agree and the rules above hold exactly. Otherwise the `)` lands early, by the number of extra UTF-8 bytes in the stretch. `variable("é")` becomes `(await variable("é)")`, with the parenthesis inside the string, which leaves a parenthesis open and fails as a `SyntaxError`.
    - **When the early offset falls inside a multi-byte character** (`variable("éé")`), the insertion panics. The rewrite runs on the blocking thread the evaluation is given, so the runtime catches the panic and the evaluation fails with an ordinary error whose text is the runtime's report of the panicked task, `task <n> panicked with message "assertion failed: self.is_char_boundary(idx)"`, in place of `QuickJS evaluation error: …`. `<n>` is the runtime's task number, which differs from run to run. The worker keeps running, the evaluation is not retried (only a timeout is, [JE-2](#je-2)), and the site handles the error as it handles any failed evaluation: an input transform fails its step before it runs ([JE-23](#je-23)), and a flow-level expression fails by its route with the prefixes and location suffixes of [FX-50](execution.md#fx-50) ([JE-35](#je-35)).
  - The rewrite is purely textual, not a JavaScript parse. It has no word boundary and no awareness of strings or comments:
    - `myvariable('x')` becomes `my(await variable('x'))`, which fails because `my` is not defined;
    - the text `"variable(x)"` inside a string literal is rewritten as well.
  - A rewritten call inside a non-`async` nested function is a syntax error, since `await` is not allowed there. (Up to v1.767.0 a `results` read broke the same way; [JE-12](#je-12) no longer rewrites it.)
- **Evidence:** `backend/windmill-jseval/src/lib.rs:81-115` (`:82-89`: the split at `F(` and the per-part rewrite; `:98-115`: the count starts at the part's first character, at level 1, and a character count is used as the insertion offset; the standard library's string insert takes a byte offset and asserts that it is on a character boundary), `:446-449` (the rewrite runs inside the evaluation), `:304-328` (the evaluation runs as a blocking task under a timeout; a panicked task comes back as the runtime's join error, which becomes the evaluation's error); `backend/windmill-worker/src/js_eval.rs:81-105` (only an error containing `took too long` is retried); the release profile sets no `panic = "abort"` (`backend/Cargo.toml:107-110`), so a panic unwinds; tokio 1.46.1 (`backend/Cargo.lock:13016-13019`) `src/runtime/task/error.rs:132-150` (the join error's text for a panic, the message in debug quotes, `:180-192`) and `src/runtime/task/id.rs:50-54` (the task number); tests `:1103-1116`.
- **Conformance:** [JE-11/a–e](conformance.md#je-11)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 8](../design/README.md#requests-to-the-semantics-team) and the design README's [request 10](../design/README.md#requests-to-the-semantics-team), which checked readings that windmill-lite's textual pipeline took.
  - An unbalanced call ends at the end of the text: confirmed for ASCII text. For non-ASCII text before the insertion point it is extended, not reversed: the parenthesis lands early or the rewrite panics.
  - **The count starts at the call**, not at the start of the text, which was windmill-lite's reading: **corrected**. The two differ only when non-ASCII text comes before the call, which then shifts nothing.
  - **A call that never closes** gets its `)` at the end of its part, as windmill-lite read it: confirmed. The part ends at the next `F(` of the same name, not always at the end of the text.
  - **The panic** fails the evaluation at once. windmill-lite's reading, failing the evaluation with its own text, agrees on the outcome and differs only in the text.
- **Settled:** [JE-11/c](conformance.md#je-11) and [JE-11/e](conformance.md#je-11) are recorded end to end on the oracle on CE `v1.767.0` ([Q-JE-13](#q-je-13); fixture `conformance/flows/je/je-11-rewrite`, oracle run 40990751153).
  - `variable(éa)` in a string literal became `(await variable(é)a)`.
  - `variable(é)` failed `b` before it ran with name `ExecutionErr`, the flow failing with that value and the worker running on.
  - [JE-11/e](conformance.md#je-11)'s message is masked in the committed recording, because the panic report's task number varies. Its prefix is compared by the build team's unit case only.
- **Settled:** re-checked at `v1.862.0`: the helper rewrite itself is the same code (`backend/windmill-jseval/src/lib.rs:84-93`, `:111-129`, `:459-461`, all @ v1.862.0). The rest of the finding is verified at v1.767.0 only.

<a id="je-12"></a>
### JE-12 · Static `results` reads are prefetched before the expression runs

**Scope:** core (static dot and bracket reads, bare `results`); later (other consequences) · **Confidence:** high (source-traced at v1.862.0; oracle-observed: JE-12/a–g) · **Status:** confirmed

- **Rule:**
  - **Nothing is rewritten.** The text keeps its `results` reads as written, in strings and comments too. Only the helper calls of [JE-11](#je-11) are rewritten.
  - **Which steps the text names.** At a site with a results context ([JE-22](#je-22)), the trimmed text, as it was before the helper rewrite, is scanned for every match of this form:
    - `results`, at the start of the text or after a character that is not `[A-Za-z0-9_$]` (so a `.` may precede it);
    - then either a **dot read**, `.` or `?.` followed by one or more `[A-Za-z0-9_]`,
    - or a **bracket read**, `[` or `?.[`, then a whole JavaScript string literal in double or single quotes, then `]`. The literal may hold backslash escapes; it may not hold a raw line feed or carriage return, nor an unescaped quote of its own kind.

    A dot read names the step its identifier spells. A bracket read names the step the literal's value spells: the evaluator decodes each literal with the engine, so `results["\x61"]` names `a`, and a literal that does not decode (`"\xZZ"`, as a comment may hold) is dropped. Each step is named once, however often it is spelled. The scan knows nothing of strings, comments or scopes: `"see results.a"` and `// results.a` name `a`, `flow_input.results.x` names `x`, and `my_results.x` and `$results.x` name nothing.
  - **The prefetch.** When the text names at least one step, every named step is resolved before the expression's own code starts, all of them concurrently, by the decision list of [JE-18](#je-18), and each outcome, the value or the error, is kept for its step. With no named step, or at a site without a results context, nothing is fetched.
  - **Reads.** `results` is a proxy. Reading a step that was prefetched, whatever the spelling of the read, gives the kept value synchronously, or throws the kept error, so a failed fetch fails the evaluation only when that read runs: `true ? 1 : results.other` gives `1`. Reading any other string key resolves that step at the moment of the read and gives a Promise ([JE-18](#je-18)); a symbol key gives `undefined`.
  - **Consequences:**
    1. **Nested functions work.** `[1].map(i => results.a.v)` and `(() => { const t = results.a; return t.x })()` read `a`'s value (JE-12/d).
    2. **Strings and comments are left as written.** The expression `"see results.a"` evaluates to the string `"see results.a"` (JE-12/c). The step it names is fetched all the same; nothing reads it, so not even a failed fetch shows.
    3. **Single-quoted keys are static reads.** `results['a'].v` gives `a`'s `v` (JE-12/a), and `{y: results['a']}` gives `{"y": <a's value>}` (JE-12/b).
    4. **Computed keys name no step.** `results[k]`, `results["a" + ""]`, and a bracket read with anything between `[` and `]` but one literal, a line break included, are not scanned. A read through one still meets the kept outcomes: when the step its key resolves to is named elsewhere in the text, even in a string or a comment, it gives the kept value, or throws the kept error, synchronously, so `const k = "a"; return [results.a.v, results[k].v]` gives `[3, 3]` (JE-12/f). Otherwise it resolves the step at the read and gives a Promise: `const k = "a"; return results[k].v` reads `.v` off a Promise and gives `null` (JE-12/g). Used alone, such a Promise is adopted by the wrapper's `async` function, so the value comes out right.
    5. **No word-boundary breakage.** `flow_input.results.x` reads `flow_input`'s member (its spurious fetch of `x` aside), and `my_results.x` fails as an unknown name, `my_results is not defined`.
    6. **Bare `results`** (not followed by `.`, `?.`, `[` or `?.[`) is the proxy itself. `JSON.stringify` of it is `{}`, so `x = results` gives `{}` (JE-12/e).
    7. **The previous step can come from memory.** A read of the previous id answers from `previous_result` when that name is bound ([JE-18](#je-18) step 1). The spellings `results.<id>`, `results?.<id>`, `results["<id>"]` and `results?.["<id>"]` bind it ([JE-10](#je-10)); `results['<id>']` does not by itself, so that spelling reads the stored result.
    8. **The prefetch is part of the script the evaluator builds,** so its length moves the columns that stack frames show ([JE-13](#je-13), [JE-21](#je-21)). It runs outside the expression's own function: a declaration in the expression cannot interfere with it, and the function still sees an empty `arguments`.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:60-71` (the pattern), `:95-109` (each named step as a literal: a dot read's identifier in double quotes, a bracket read's literal as written; sorted and deduplicated), `:459-470` (the scan of the trimmed text before the helper rewrite, only with a results context), `:576-582` (the prefetch chained before the expression's function), `:828-861` (the prefetch decodes each literal with an indirect `eval` and drops one that throws, resolves the steps concurrently and keeps each value or error; the proxy answers a kept step synchronously and rethrows its error, and resolves any other key as a Promise), `:257` (the trim), `:272-292` (`previous_result` bound by the four spellings or by `error`); tests `:1162-1251` (all @ v1.862.0).
- **Conformance:** [JE-12/a–g](conformance.md#je-12)
- **Settled:** re-checked at `v1.862.0` and recorded on CE `v1.862.0` (oracle runs 42243035193 and 42300319428): Windmill removed the rewrite into awaited reads between v1.767.0 and v1.862.0.
  - At v1.767.0 every match of a narrower pattern (`results`, an optional `?`, then `.` and `[A-Za-z0-9_]+` or `["…"]` with double quotes, matched lazily on one line) was replaced by `(await <match>)`, with no word boundary and in strings and comments too.
  - So `flow_input.results.x` became a syntax error, and `"see results.a"` became `"see (await results.a)"`. A read inside a nested non-`async` function was the syntax error `Unexpected identifier 'results'`, and `results['a']` stayed a Promise, so that `results['a'].v` gave `null`.
  - CE v1.862.0 gave [JE-12/a](conformance.md#je-12) `3`, [JE-12/c](conformance.md#je-12) `"see results.a"` and [JE-12/d](conformance.md#je-12) `[3]`, where the cases had expected those v1.767.0 outcomes (fixture `conformance/flows/je/shortcuts`).
- **Settled:** read from the source at `v1.862.0` and recorded on CE `v1.862.0`: the proxy looks every key up among the kept outcomes before it resolves one (`backend/windmill-jseval/src/lib.rs:848-858 @ v1.862.0`).
  - A computed read of a step that a static read named therefore gives the kept value or error; only a step nothing names gives a Promise.
  - Cases [JE-12/f](conformance.md#je-12) and [JE-12/g](conformance.md#je-12), recorded in oracle run 42318824333, tell the two apart.

<a id="je-13"></a>
### JE-13 · Expression mode or statement mode

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed; drafted (the 2026-10-28 additions for design request 8)

- **Rule:** after the helper rewrite ([JE-11](#je-11)), the code is placed in an `async` function body. **Statement mode** is chosen when any of these holds:
  - the text starts with `return ` or `return;`, or is exactly `return`. The space is a literal space: `return` followed by a newline or a tab matches none of these, so without a `;` such a text runs in expression mode as `return return…;` and fails as a `SyntaxError`;
  - the text starts with one of `const `, `let `, `var `, `if `, `if(`, `for `, `for(`, `while `, `while(`, `switch `, `switch(`, `try `, `try{`, `throw `, `function `, `class `, `async `, `await `;
  - the text contains a `;` outside single, double and backtick quotes. The scan reads one character at a time. A quote character opens a quote of its own kind, or closes the quote of its kind that is open, but only when no quote of another kind is open and the character just before it is not a backslash. So a quote of another kind inside a string is plain text. The backslash test looks at the raw previous character, so a quote after an escaped backslash (`"\\"`) still counts as escaped and the string stays open. The scan knows nothing about regex literals, comments or `${}` nesting.

  The wrapper is an `async function` expression called at once, not an async arrow, so the text sees that function's own (empty) `arguments` object.

  **The script the evaluator builds.** It is these parts, with nothing between them; the wrapper adds no line break, and the code keeps its own (JE-9/l depends on them):
  1. the prefetch ([JE-12](#je-12)): `Promise.resolve()` when the text names no step, else `__loadResults(` + `L` + `)`, where `L` is a JSON array, written compactly (no spaces), of one string per named step: a dot read's identifier inside double quotes, a bracket read's literal exactly as written. The strings are sorted by their bytes, and repeats are dropped. JSON escapes `"` and `\` and the control characters, nothing else. So `results.a` gives `__loadResults(["\"a\""])`, and `results['b'] + results.c` gives `__loadResults(["\"c\"","'b'"])`;
  2. `.then(() => `;
  3. the function: `(async function() { return ` + code + `; })()` in expression mode, `(async function() { ` + code + ` })()` in statement mode;
  4. `)`;
  5. `.then((x) => JSON.stringify(x ?? null))`.

  So the code's first line starts at column `n + 40` in expression mode and `n + 33` in statement mode, where `n` is the prefetch's length (17 for `Promise.resolve()`, so columns 57 and 50); its later lines keep their own columns, and the wrapper's closing text follows its last line. Stack frames give positions in this script ([JE-21](#je-21)).

  Then:
  - **Statement mode:** the text runs as the function body. The value is whatever it `return`s; with no `return` it is `undefined`, which becomes `null` ([JE-15](#je-15)).
  - **Expression mode:** the text is used as `return <text>;`. A leading `{` is therefore an **object literal**, not a block.
  - An empty text yields `null` ([JE-V4](#je-v4)).
- **Evidence:** `backend/windmill-jseval/src/lib.rs:554-559` (`:556`, `:558`: the `async function` wrapper), `:864-937` (`:872` the `return` forms; `:911-937` the quote scan, which tests the raw previous character at `:919`, `:922`, `:925`); tests `:1073-1100`, `:1466-1490` (all @ v1.767.0). At v1.862.0: the script `backend/windmill-jseval/src/lib.rs:576-582`, the prefetch's text `:462-470` with the literals of `:95-109`, the mode on the helper-rewritten text `:578`, the same mode test `:909-981` (all @ v1.862.0).
- **Conformance:** [JE-13/a–f](conformance.md#je-13)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 8](../design/README.md#requests-to-the-semantics-team). It confirms three readings windmill-lite's textual pipeline took:
  - `return` followed by a newline does not select statement mode;
  - a quote opens or closes its own kind unless a backslash precedes it, so another kind of quote inside a string is text; an escaped backslash still escapes the next quote, by the same rule;
  - the wrapper is a function, not an arrow.
- **Settled:** re-checked at `v1.862.0` and recorded on CE `v1.862.0` (oracle run 42243035193): the mode test is unchanged, and it reads the text after the helper rewrite alone, since `results` reads are no longer rewritten ([JE-12](#je-12)).
  - The script around the function changed between v1.767.0 and v1.862.0. At v1.767.0 it was the function called at once, then `.then((x) => JSON.stringify(x ?? null))`, so the code started at column 28 in expression mode and 21 in statement mode.
  - At v1.862.0 the prefetch and `.then(() => ` come first, and the call sits inside that arrow function. Every column the recordings show moved with them ([JE-21](#je-21)).

<a id="je-14"></a>
### JE-14 · A trailing `//` comment breaks a single-line direct expression

**Scope:** later · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only, except the script's line structure (re-checked at v1.862.0)

- **Rule:**
  - In both modes the code is wrapped on a single line, with the wrapper's own closing text after the user's text. The wrapper is an `async function` expression ([JE-13](#je-13)). In a one-line expression, a trailing `//` line comment comments out that closing text, and the expression fails with a `SyntaxError`.
  - Direct (non-predicate) expressions are trimmed before wrapping ([JE-5](#je-5)), so a trailing newline does not help them.
  - A `//` comment followed by more lines is fine, and `/* */` comments are fine.
  - Predicates differ: they are wrapped before trimming, so a trailing newline after the comment rescues them ([JE-24](#je-24)).
- **Evidence:** `backend/windmill-jseval/src/lib.rs:555-559`; at v1.862.0 `backend/windmill-jseval/src/lib.rs:576-582 @ v1.862.0`.
- **Conformance:** [JE-14/a, JE-14/b](conformance.md#je-14)
- **Settled:** re-checked at `v1.862.0`: the wrapper still adds no line break, so its closing text follows the code's last line ([JE-13](#je-13)), and the rule holds. The syntax error's column moved with the script: [JE-14/a](conformance.md#je-14)'s `at eval_script:1:7` is `at eval_script:1:36` at v1.862.0.

<a id="je-15"></a>
### JE-15 · The returned value becomes JSON

**Scope:** core; later (a replaced `JSON.stringify`) · **Confidence:** high (oracle-observed; circular structures: medium; a replaced `JSON.stringify`: oracle-observed) · **Status:** confirmed · verified at v1.767.0 only, except JE-15/k's texts (re-checked at v1.862.0)

- **Rule:**
  - The function's resolved value is serialised with `JSON.stringify(value ?? null)`, and the resulting text is the evaluation's result:
    - a top-level `undefined` becomes `null`;
    - a value that `JSON.stringify` turns into `undefined` (a function, a symbol) becomes `null`;
    - `NaN` and `±Infinity` become `null`;
    - a `Date` becomes its ISO string;
    - `Map`, `Set`, `RegExp` and nested Promises become `{}`;
    - `undefined` properties are dropped, and `undefined` array items become `null`.
  - A `BigInt` anywhere, or a circular structure, makes `JSON.stringify` throw, and the evaluation fails. The quickjs-ng text for the `BigInt` case is `BigInt are forbidden in JSON.stringify`.
  - A Promise returned at top level is awaited, because the `async` function adopts it.
  - The evaluator returns this JSON text as is (O1), with number text from QuickJS's `Number#toString`. It then goes into the job's recorded arguments (O2), may be resolved (O3, [JE-41](#je-41)) and is parsed by the script's runtime (O4).
  - **A replaced `JSON.stringify`.** The serialising call looks `JSON.stringify` up when it runs, so an expression that replaces it supplies the result text itself. That call is made inside a `.then` callback, and the evaluator awaits the promise the callback produces before it reads anything back. In order:
    1. **What the replacement returns is adopted like any promise reaction's value.** A promise or any other thenable it returns is followed, so `x = (JSON.stringify = () => Promise.resolve("7"), 1)` ends with the string `"7"`, exactly as a synchronous `() => "7"` does.
    2. **A rejection fails the evaluation.** A replacement that throws, or returns a promise that rejects (`() => Promise.reject(new Error("serializer failed"))`), fails the evaluation like any uncaught throw of that value ([JE-21](#je-21)).
    3. **The fulfilled value must convert to a host string.** It is read as a JavaScript string, with no coercion, and its bytes must be valid UTF-8. A value that is not a string (`() => 5`), and a string holding an unpaired surrogate (`() => "\ud800"`, which the real `JSON.stringify` would have escaped, [JE-52](#je-52)), both fail that conversion. The result text is then `null`, and the evaluation does not fail.
    4. **A string that converts is kept as the result text without any check** that it is JSON: `() => "7"` gives `7`, and `() => "not json"` gives the text `not json`.

    Text that is not JSON is passed on as if it were. What fails then depends on the site: a predicate's boolean check reports it (`Expected a boolean value, found: …`, [JE-24](#je-24)), a site that parses a number or an array reports a parse error, and in an input transform the step's arguments hold text that is not JSON when they are stored. **Storing them fails** (source-traced 2026-10-29): the job's argument object is written member by member with each member's text copied in unchanged, so `x = (JSON.stringify = () => "hello", 1)` gives the argument text `{"x":hello}`, which PostgreSQL's `jsonb` input refuses with `invalid input syntax for type json`. The step's job is never created: the push fails as a database error, which is [FX-48](execution.md#fx-48) case 2's route ([FX-51](execution.md#fx-51) case 2), routed by [FX-15](execution.md#fx-15) by phase: at the root's first pickup the module fails with `Anyhow` and `Error: SqlErr: error returned from database: invalid input syntax for type json<loc><loc>`; at a later transition the flow fails with the chaining `InternalError` `SqlErr: error returned from database: invalid input syntax for type json<loc>` ([FX-50](execution.md#fx-50)). Text that happens to be JSON (`() => "7"`) is stored like any other value.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:554-570` (the serialising call inside `.then`, `:556`, `:558`; the resulting promise awaited and a rejection mapped to an evaluation error, `:562-565`; a fulfilled value that does not convert read as `null`, `:567-568`; the text kept without a check, `:570`), `backend/windmill-common/src/utils.rs:1051-1053` (the unchecked conversion of text into a raw JSON value); rquickjs 0.11.0 `core/src/value/convert/from.rs:39-43` (a host string is read only from a JavaScript string, then converted), `core/src/value/string.rs:11-25` (the engine's bytes must be valid UTF-8); quickjs-ng [quickjs.c @ be664ca](https://github.com/quickjs-ng/quickjs/blob/be664ca1ccd86cbadf8df7348b8e15e77a32a1ba/quickjs.c) lines 4318-4338 (inside the string-to-bytes conversion that starts at line 4238: an unpaired surrogate is written as its own code point, which is not UTF-8), 50594-50634 (a reaction's return value is passed to the promise's resolver), 50806-50859 (a callable `then` is followed rather than fulfilling with the object), 47499 (the `BigInt` message); tests `:1314-1322`, `:1649-1694`, `:2725-2745`.
- **Conformance:** [JE-15/a–k](conformance.md#je-15)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 9](../design/README.md#requests-to-the-semantics-team): the reading that a replaced `JSON.stringify` fails the evaluation with its own text is corrected. A replacement that throws, or whose returned promise rejects, does fail the evaluation (the rule's step 2). A result that is adopted, fulfils and converts to a host string is kept unchecked, and for it only a later site check, or the arguments' storage, can fail.
- **Settled:** read from the source at `v1.767.0` ([Q-JE-14](#q-je-14), answered): the storage outcome of argument text that is not JSON.
  - The argument object is serialised by writing each member's held text as it is (`backend/windmill-queue/src/jobs.rs:4903-4925`) and bound as the job row's `jsonb` arguments (`:6483`), with no check before.
  - The step push that does this returns its database error to the flow's transition (`backend/windmill-worker/src/worker_flow.rs:4403-4436`). The transition routes it as a refused step push, like case 2 of [FX-48](execution.md#fx-48): `Anyhow` at the root's first pickup, the chaining `InternalError` at a later transition.
- **Settled:** [JE-15/j](conformance.md#je-15) and [JE-15/k](conformance.md#je-15) are recorded on the oracle on CE `v1.767.0` as predicted ([Q-JE-14](#q-je-14); fixture `conformance/flows/je/je-15-stringify`, oracle runs 40990751153 and 40994947681).
  - A replacement's string is the result text (`7`), a non-string reads as `null`, a returned promise is adopted (`7`), a rejected one fails the step with `QuickJS evaluation error: Error: serializer failed`, and an unpaired surrogate gives `null`.
  - Text that is not JSON (`hello`) makes the push of the step's job fail at its insert: `SqlErr: error returned from database: invalid input syntax for type json @jobs.rs:6417:5`.
  - That text comes as the chaining `InternalError` after a first step, and as `Anyhow` with a second suffix ` @worker.rs:3822:13` at the root's first pickup. The step never runs; no completion is involved.
- **Settled:** [JE-15/k](conformance.md#je-15) is re-recorded on CE `v1.862.0` with the same outcome, and re-checked in the source at `v1.862.0`. The rest of the finding is not re-checked.
  - The refused insert is the step job's insert at `backend/windmill-queue/src/jobs.rs:7908 @ v1.862.0`, so the text ends ` @jobs.rs:7908:5` (` @jobs.rs:6417:5` at v1.767.0).
  - At the root's first pickup the second suffix is ` @worker.rs:5065:13` (` @worker.rs:3822:13` at v1.767.0; [FX-50](execution.md#fx-50)).

<a id="je-16"></a>
### JE-16 · Context values arrive as converted JSON

**Scope:** core (key order, precision); later (negative zero, `__proto__` keys) · **Confidence:** high (oracle-observed; the evaluator-level negative-zero token: medium, not recordable; `__proto__` keys: source-traced) · **Status:** confirmed; drafted (`__proto__` keys) · verified at v1.767.0 only

- **Rule:**
  - Every context value is parsed from its JSON text and rebuilt as a JavaScript value. Strings, booleans, `null`, arrays and objects map one to one.
  - **`__proto__` keys** (source-traced). Objects are rebuilt by the host, key by key, with ordinary property assignment, not by `JSON.parse`. A key named `__proto__` therefore goes through the inherited `__proto__` setter instead of becoming an own property: when its value is an object, that object becomes the rebuilt object's **prototype**; when it is `null`, the prototype is `null`; when it is a string, number or boolean, the key is dropped. In each case the rebuilt object has no own `__proto__` key: from the context value `{"__proto__":{"x":1}}`, `Object.keys(v)` is `[]`, `v.x` is `1`, and `JSON.stringify(v)` is `{}`. (`JSON.parse` of the same text would make an own property.)
  - **Which values are rebuilt this way** (source-traced). The context values bound as globals (`previous_result`, `result`, `params`, `resume`, `resumes`, `approvers`, `all_iters`, `started_at`, `flow_job_id`), `flow_input`, and `flow_env` with each of its members. **Values fetched while the expression runs are not:** the host hands them over as JSON text, and the program turns that text into a value with `JSON.parse`, so a `__proto__` key in them is an own property. That covers:
    - a `results.<id>` read that fetches a stored result ([JE-18](#je-18) rules 2 and 3), for a single job and for the array of a loop's or `branchall`'s child results;
    - `resource(path)` and `flow_user_state(key)` ([JE-20](#je-20));
    - `variable(path)`, which returns a string and parses nothing.

    A `results.<id>` read of the **previous** step that the proxy serves from memory ([JE-18](#je-18) rule 1) returns the `previous_result` global itself, so it is the rebuilt value. The same stored object can therefore read differently: with `a` returning `{"__proto__":{"x":1}}` (an own key, as `JSON.parse` makes it), `results.a` directly after `a` has no own key and inherits `x`, while two steps later it has the own key `__proto__` and no `x`. The `JSON.parse` these reads use is looked up when it runs, so an expression that replaces `JSON.parse` before such a read gets its replacement's return value, much as [JE-15](#je-15) describes for `JSON.stringify`.
  - **Key order from raw JSON.** A value converted from raw JSON text keeps that text's key order. As for any JavaScript object, integer-like keys enumerate first, in ascending order.
  - **Unstable outer order.** The outer keys of `flow_input` have **no stable order**: the flow input is held in a hash map with randomised iteration before it is serialised into the context. The same holds for `previous_result` at module 0 (which is that input) and for the top-level argument object a script receives. Nested values keep their stored order.
  - **Numbers.** Integers that fit in 32 bits become integers, every other number a double. In JavaScript terms numbers behave like `JSON.parse`: integers beyond 2^53 lose precision.
  - **Negative zero.** The JSON token `-0` parses as floating-point negative zero and **stays `-0`** in JavaScript.
    - A producer's raw result travels in memory to the next flow transition ([JE-44](#je-44)). A `-0` or `-0.0` token in it reaches the next step's expressions as negative zero, and any consequence computed from it is recorded normally (visible at O2 and O5).
    - A `jsonb` round trip stores the number as `0` (or `0.0`), so a read through the database sees no negative zero.
    - Bun's `JSON.stringify(-0)` emits `0`. A fixture producer must emit a negative-zero token, as Python's `json` output `-0.0` does ([languages](languages.md)).
- **Evidence:** `backend/windmill-jseval/src/lib.rs:455-462`, `:825-862`; `serde_json` with `preserve_order` `backend/Cargo.toml:435`; `backend/windmill-worker/src/common.rs:133-142`; raw forwarding `backend/windmill-worker/src/result_processor.rs:1490-1531`, `backend/windmill-worker/src/worker_flow.rs:1477-1488`, `:2086-2099`; the pinned serde_json 1.0.151 (`backend/Cargo.lock:11151`), [`src/de.rs:509-523`](https://github.com/serde-rs/json/blob/v1.0.151/src/de.rs#L509); Python result serialisation `backend/windmill-worker/src/python_executor.rs:3287-3303`, `:984-987`, `:958-964`. The rebuild of objects by assignment: `backend/windmill-jseval/src/lib.rs:854-860`; rquickjs 0.11.0 `core/src/value/object.rs:53-68` (a set is an ordinary property assignment); quickjs-ng's `__proto__` accessor on `Object.prototype`, `quickjs/quickjs.c:39023` in rquickjs-sys 0.11.0, whose setter (`:38861-38872`) changes the prototype for an object or `null` and ignores any other value. Which values are rebuilt: the globals and `flow_input` `backend/windmill-jseval/src/lib.rs:455-470`, `flow_env` `:472-484`; the fetched values handed over as text and parsed in the program: stored results `:683-751` (the fetched value written out as text at `:745`) and `:772-781` (`JSON.parse` at `:776`), `flow_user_state` `:754-767`, `:783-785`, `resource` `:599-614`, `:627-633`, `variable` `:585-596`, `:619-625`; the previous step served from memory `:811-813`.
- **Conformance:** [JE-16/a–h](conformance.md#je-16)
- **Note:** no fixture may assert the order of `Object.keys(flow_input)` or of a script's top-level argument keys.
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 9](../design/README.md#requests-to-the-semantics-team): Windmill rebuilds objects by assignment, so a `__proto__` key sets the prototype (an object or `null`) or is dropped (any other value). This corrects the reading that it becomes an own property, as `JSON.parse` makes it.
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 10](../design/README.md#requests-to-the-semantics-team): which values are rebuilt by assignment.
  - windmill-lite's reading, that `results` reads and the helpers' values are not rebuilt but come from `JSON.parse`, is **confirmed** for every read that fetches a value.
  - The one exception it did not state: a `results` read of the previous step served from memory is the rebuilt `previous_result`.

<a id="je-17"></a>
### JE-17 · The `error` helper variable

**Scope:** core · **Confidence:** high (oracle-observed; the falsy fallbacks: source-traced) · **Status:** confirmed; drafted (the falsy fallbacks of the entry text) · verified at v1.767.0 only

- **Rule:** if the trimmed text contains the substring `error` anywhere (`flow_input.error_count` counts), a global `error` is defined before evaluation, derived from `previous_result` by this decision list:
  1. If `previous_result.error` is truthy, `error` is that value. This includes a string-valued error such as the one [JE-26](#je-26) produces.
  2. Otherwise, if `previous_result` is an array, collect the items that are objects with an own or inherited `error` key:
     - exactly one: `error` is that item's `.error`;
     - more than one: `error = {name: "MultipleErrors", message: <joined>, errors: previous_result}`. `<joined>` joins one entry per collected item with `; `. Each entry is `[<tag>] <text>`, where `<tag>` is the item's `error.step_id`, or else the item's position *within the collected list*, and `<text>` is `error.message`, or else `error.name`. Both "or else" tests are **falsy** tests, not nullish ones: a `step_id` of `""` or `0` gives the position, and a `message` of `""` gives the name. When both `message` and `name` are falsy, the text is that last value converted to a string (`[0] undefined` for an item whose `error` is `{}`);
     - none: `error = {name: "MultipleErrors", message: "Could not parse errors", errors: previous_result}`.
  3. Otherwise, if `previous_result` is truthy: `error = {name: "UnknownError", message: "Could not parse the error", error: previous_result}`.
  4. Otherwise: `error = {name: "UnknownError", message: "No error found"}`.

  The helper is meant for failure-module transforms and `retry_if`, but it is installed at every site whose text contains `error`.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:273-279`, `:494-526` (the entry text uses logical-or on the step id and on the message, `:506`).
- **Conformance:** [JE-17/a–d](conformance.md#je-17)
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 9](../design/README.md#requests-to-the-semantics-team): "or else" is a falsy test (`||`), not a nullish one, so an empty `step_id` or `message` falls back to the position or the name. This corrects the reading that an empty one is kept.

<a id="je-18"></a>
### JE-18 · How a `results.<id>` read resolves on the QuickJS path

**Scope:** core · **Confidence:** high (oracle-observed); high (repeated ids, source-traced) · **Status:** confirmed; drafted (repeated ids) · verified at v1.767.0 only, except when a read is resolved and where the decision list is (re-checked at v1.862.0)

- **Rule:** the decision list below resolves a step id `k`. Each step the text names ([JE-12](#je-12)) is resolved by it before the expression runs, concurrently with the others, and its outcome, the value or the error, is kept: reading `results.k` then gives the value synchronously or throws the error. Reading any other string key through the `results` proxy resolves it at that moment and returns a Promise; symbol keys give `undefined`. The decision list for `k`:
  1. **The previous step.** If `k` is the previous id ([JE-8](#je-8)) and `previous_result` is bound, return `previous_result` from memory, without any fetch. The textual binding of [JE-10](#je-10) holds for the spellings `results.k`, `results?.k`, `results["k"]` and `results?.["k"]`, not for `results['k']` alone.
  2. **A module of the current flow with a job.** If `k` is a module of the *current* (sub)flow whose status already records a job (any started, finished or failed module):
     - a single job: fetch that job's completed result;
     - a list of child jobs (a loop or `branchall`): fetch every child's result concurrently and return them as an array in child order;
     - **if any fetch fails, the read throws** `Error("Failed to fetch result for step '<k>': <cause>")` (with `results for step` for lists);
     - **a repeated id** finds the **last** module in the flow's list whose status entry has a job; a later module of the id that has not started is skipped (see the 2026-10-29 revision).
  3. **Anything else:** use the API's result-by-node-id lookup ([JE-19](#je-19)). **Any failure there yields `null`.**
- **Evidence:** proxy `backend/windmill-jseval/src/lib.rs:669-823` (fetch errors versus fallback `:695-750`, `:773-782`); context `backend/windmill-worker/src/worker_flow.rs:6155-6171`; modules with a job `backend/windmill-types/src/flow_status.rs:401-404`, `:454-458`; endpoints `backend/windmill-common/src/client.rs:118-155`. At v1.862.0: the decision list `backend/windmill-jseval/src/lib.rs:693-826` (fetch errors `:719-754`, the fallback `:755-763`), the prefetch and the proxy `:828-861`, the binding of `previous_result` `:272-292` (all @ v1.862.0).
- **Conformance:** [JE-18/a–e](conformance.md#je-18)
- **Settled:** re-checked at `v1.862.0`: a read no longer has to be awaited,
  because a static read is resolved before the expression runs
  ([JE-12](#je-12)). The decision list itself is the same at v1.862.0
  (pointers above); the other parts of the finding are verified at v1.767.0
  only.
- **Settled:** read from the source at `v1.767.0`: when the flow repeats a module
  id, which deploy allows ([OF-2](openflow.md#of-2)), step 2 finds the last
  module of that id that has started, not the first. In a sequential flow
  that is the most recently reached one.
  - The step map is collected from the current flow's status entries in
    list order, keeping only entries with a job, and a later entry replaces
    an earlier one with the same id
    (`backend/windmill-worker/src/worker_flow.rs:6155-6171`).
  - The other lookups differ. Step 1 answers from memory whichever module
    carries the previous id. Step 3 and the line-anchored direct lookup
    ([JE-9](#je-9)) read [JE-19](#je-19)'s map, which holds the module of
    that id that completed most recently. The restart and completed-flow
    fallbacks stop at the first module of the id in list order.
  - [OF-2](openflow.md#of-2) tabulates every lookup by id. windmill-lite's
    engine, when this was checked, read step 2 as the first entry.
  - The rule's item on a repeated id cites this source check.
- **Note:** when `previous_result` is bound for a computed read of the
  previous id (for example `results[flow_input.target]`) is settled in
  [FX-10](execution.md#fx-10) route 3 and [FX-V6](execution.md#fx-v6)
  ([Q-FX-15](execution.md#q-fx-15), answered): any binding trigger of
  [JE-10](#je-10) makes the read come from memory.

<a id="je-19"></a>
### JE-19 · Which `results.<id>` a scope can see

**Scope:** core (scope visibility); later (subflow-by-path and completed-flow fallbacks); EE (the restart fallback) · **Confidence:** high (oracle-observed; the restarted-run fallback: high, source-traced 2026-10-29) · **Status:** confirmed; drafted (which reads of a restarted run reach the fallback) · verified at v1.767.0 only, except the CE answer to a restart (re-checked at v1.862.0)

- **Rule:** resolution through the API ([JE-9](#je-9) and step 3 of [JE-18](#je-18)) uses a per-scope map from node id to job. Each scope keeps its own map; every time a module finishes, its entry is written, overwriting the previous one.
  - **Scopes.** A top-level flow is its own scope. A subflow called by path (`flow` module) and every iteration of a parallel `forloopflow` each start a new scope. Sequential loops, while loops, `branchone` and `branchall` bodies share their enclosing scope.
  - **Lookup.** The current scope is searched first. If the id is absent and the scope has a parent job, the parent's scope is searched, and so on upwards.
  - **Restart fallback.** On a miss in the running scope chain, the lookup checks whether the running flow's root was **restarted** from an earlier run. If so, it searches that original, completed run top-down for a module with the id. This can happen **while the restarted run is still active**. If the root has no restart information, the miss ends there and gives `null`.
    - **Restart is enterprise-only.** On the CE image no restarted run can exist: the CE build's handler for the route `POST /api/w/{w}/jobs/restart/f/{job_id}` answers every request with HTTP 400 and `Bad request: Restarting a flow is a feature only available in enterprise version` (recorded). At v1.767.0 that handler's path extractor expected four path segments the route does not have, so a request answered 500 ``Wrong number of path arguments for `Path`. Expected 4 but got 2`` before the handler ran (recorded); either way nothing is restarted. The fallback below is therefore `EE` behaviour.
    - **Which reads reach it** (source-traced, enterprise build). A restarted run starts with a new status in which every module before the restart point is copied from the original run, `Success` with the original job, and the rest wait; its per-scope map starts **empty** and gains an entry only when a module completes in the new run. So a read that [JE-18](#je-18) step 2 answers (a module of the current flow) is served by the copied status entry and never needs the fallback, while the line-anchored direct lookup ([JE-9](#je-9)) and step 3 miss the map for every module that has not completed again and reach the original run. Both give the original module's result for a top-level module before the restart point; a module the copied status does not hold, such as a step inside a sequential loop's body, is found only through the fallback.
  - **Completed-flow fallback.** Only when there is no running status row at all (normally because the flow has completed: the status row is deleted together with the queue row) does the lookup search the given flow itself as a completed flow, top-down through its completed subflows. This is the normal lifecycle explanation, not a guarantee that any missing job exists in completed storage; the completed lookup has its normal not-found behaviour.
  - **Consequences:**

    | Reference | Value |
    |---|---|
    | `results.s` to a sibling earlier in the same body | That step's result (from [JE-18](#je-18) step 2) |
    | `results.o` from a loop or branch body to a step before the loop | `o`'s result |
    | `results.i` after a **sequential** loop with a non-collapsed body, to a step inside the body | The body step's result from the **last iteration that ran** |
    | `results.i` after a sequential loop with a **collapsed** single-step body ([JE-36](#je-36)) | `null`: only the loop id is recorded |
    | `results.i` after a **parallel** loop, to a step inside its body | `null` (the step lives in the iterations' own scopes) |
    | `results.i` from a caller, to a step inside a subflow called by path | `null` |
    | From inside a subflow called by path, to the **caller's** step `o` | `o`'s result (the lookup walks up to the parent), unless the subflow has its own `o` |
    | `results.L` to a loop or `branchall` module itself | An array of the iteration or branch results, in order |
    | `results.B` to a `branchone` module | The chosen branch's result |

  - Fixtures use distinct ids, so that no ancestor's step shadows the one under test.
- **Evidence:** scope roots `backend/windmill-worker/src/worker_flow.rs:4318-4328`; map writes `:1459-1474`; lookup walk `backend/windmill-queue/src/jobs.rs:4559-4611`, `:4613-4709`; the restart route `backend/windmill-api/src/jobs.rs:169-172`, the CE handler `:4915-4931` (built without `enterprise`), the enterprise handler `:5149-5162`; the CE image is built with the `ce` features, which do not include `enterprise` (`backend/Cargo.toml:189-200`, `.github/workflows/docker-image.yml:95`); restart and completed fallbacks `backend/windmill-queue/src/jobs.rs:4403-4461` (restart branch `:4423-4448`, missing-row branch `:4449-4458`); status-row lifecycle `backend/migrations/20250201124345_v2_job_status.up.sql:3`.
- **Conformance:** [JE-19/a–f](conformance.md#je-19)
- **Note:** which reads in a restarted run actually reach the restart fallback, rather than being served by module statuses copied into the restarted run ([JE-18](#je-18) step 2), was [Q-JE-8](#q-je-8); the source now answers it (the sub-bullet above). The subflow-reads-caller row is [Q-JE-10](#q-je-10).
- **Settled:** read from the source at `v1.767.0` ([Q-JE-8](#q-je-8), answered): which reads of a restarted run reach the restart fallback.
  - The restart builds the new status from the original one, copying the successful modules before the restart point with their jobs (`backend/windmill-queue/src/jobs.rs:5604-5646` and `:5989-6035`, the copy at `:7125-7166`).
  - The per-scope map of completed modules is written only at completions in the running flow (`backend/windmill-worker/src/worker_flow.rs:1459-1474`), and nothing seeds it at a restart. So the direct lookup misses and falls back (`backend/windmill-queue/src/jobs.rs:4403-4461`), while the engine's step map reads the copied entries (`backend/windmill-worker/src/worker_flow.rs:6155-6171`).
- **Not recorded:** [JE-19/e](conformance.md#je-19) and [JE-19/f](conformance.md#je-19), because no route reaches a restart on CE: the restart fallback, and [JE-19/e](conformance.md#je-19) and [JE-19/f](conformance.md#je-19), are `EE`.
  - On CE `v1.767.0` the driver of fixture `conformance/flows/client-api/driven` (run `restart`, oracle run 41003988171) called the route the vendored OpenAPI documents, `POST /jobs/restart/f/{id}` with `{"step_id": "b"}`. It answered 500 `Wrong number of path arguments for `Path`. Expected 4 but got 2`.
  - The source explains it: the CE build compiles a stub handler whose path extractor names four segments, while the route has two. The web framework refuses the request before the stub, which itself would only answer that restarting is enterprise-only.
  - Re-checked at `v1.862.0`: the route is `POST /jobs/restart/f/{job_id}` (`backend/windmill-api/src/jobs.rs:196-197 @ v1.862.0`). The CE handler, compiled without `enterprise`, declares the route's two path parameters (`:7325-7342 @ v1.862.0`), so the request reaches it and it answers `Bad request: …` (HTTP 400).
  - The CE image is still built with the `ce` features, which do not include `enterprise` (`backend/Cargo.toml:195-212 @ v1.862.0`, `.github/workflows/docker-image.yml:102 @ v1.862.0`). The same driver run recorded that 400 on CE v1.862.0. The rest of the finding is not re-checked.

<a id="je-20"></a>
### JE-20 · The `variable()`, `resource()` and `flow_user_state()` helpers

**Scope:** core (`variable`, `resource`); later (`flow_user_state`) · **Confidence:** high (oracle-observed, including the read contract and error texts of `resource()`) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **`variable(path)`** resolves to the variable's value as a **string**, with secrets decrypted.
  - **`resource(path)`** resolves to the resource's JSON value, with its nested `$var:`/`$res:` references already interpolated.
    - **The read contract** (drafted). The helper reads the resource the way the clients' `getResource` does: the interpolated read **without a job id** and without the cache, contract (b) of [WA-40](client-api.md#wa-40), interpolated by the server as [WA-12](client-api.md#wa-12) says. It is not the leaf step's `$res:` resolution of [JE-42](#je-42) (contract (c)), which sends the step's job id. So:
      - `path` is put into the request as written. No `$res:` or `res://` prefix is stripped and the top-level path is not checked for a `/`: `resource("$res:u/a/b")` asks for a resource literally named `$res:u/a/b` and gets the not-found text below.
      - The value may be any JSON value, not only an object; a resource stored without a value gives `null`.
      - It is walked from depth 0: `$var:`, `$jsonvar:` and nested `$res:` strings are replaced wherever the walk reaches, the top-level value included (a resource whose whole value is the string `"$res:u/a/b"` yields `u/a/b`'s value, and one whose whole value is `"$var:u/a/v"` yields the variable's string). Arrays deeper than 2 or longer than 1000 are not walked.
      - **The value becomes the step's argument as it is,** so a marker it still holds is resolved by the leaf step ([JE-41](#je-41)). A resource whose whole value is `"$var:p"`, where `p`'s own value is `"$var:q"`, gives `"$var:q"` as the recorded argument and `q`'s value to the script. A static `"$res:"` argument naming the same resource gives the script `"$var:q"` itself, since the leaf step does not walk the server's answer again ([WR-5](languages.md#wr-5)). A secret read through `resource()` is recorded in clear in the step's arguments.
      - **`$WM_*` strings stay literal,** because no job id is sent. The value then normally reaches the step's arguments without a marker, so the leaf step's resolution ([JE-42](#je-42) rule 1) does not touch them either, and the script sees `"$WM_JOB_ID"` as text (only when the same argument still holds a marker, for example inside an array too deep to walk, does rule 2's name lookup resolve them at O3). A static `"$res:<path>"` argument resolves the same strings to the step job's values.
      - The value comes back as JSON text that the program parses ([JE-16](#je-16)).
      - `CUSTOM_INSTANCE_DB/<db>` is the special path of [WA-12](client-api.md#wa-12), answered only for an instance super admin.
  - **`flow_user_state(key)`** resolves to the value stored under `key` for the root flow job.
  - **Failure:** each helper throws `Error(<API error text>)`.
    - `<API error text>` is the response body of the failed request, verbatim; the HTTP status is not shown. With the evaluator's frame, a missing resource reads `QuickJS evaluation error: Error: Not found: Resource <path> not found` followed by the line `    at resource (eval_script:15:50)` and a newline (drafted; the recorded `variable()` form, [JE-20/b](conformance.md#je-20), has `    at variable (eval_script:7:50)`: the helpers' prelude is one script, and `resource`'s `throw` sits eight lines below `variable`'s, at the same column).
    - The bodies a `resource()` call can carry are [WA-42](client-api.md#wa-42)'s: `Not found: Resource <path> not found` for the resource itself; `Not found: Variable <p> not found` for a nested `$var:` or `$jsonvar:`; the located `Not found: Resource not found at name <p> (resources.rs:846)` for a nested `$res:`; `Internal: Invalid resource path: <p> @<loc>` for a nested `$res:` with no `/`; `Internal: Failed to parse $jsonvar value as JSON: <message> @<loc>` ([JE-42](#je-42) gives the message's position rule); the depth message of [WA-12](client-api.md#wa-12); a secret that cannot be decrypted ([WA-11](client-api.md#wa-11)); and, for a resource the flow's user may not read, `Not authorized: Resource exists but you don't have access to it:` followed by the permissions and a debug dump of the caller, which no fixture can reproduce (compare by prefix).
  - **Availability:** the helpers need an authenticated client, and `flow_user_state` also needs a results context.
    - Without a client, `variable` and `resource` reject with `variable() is not available without an authenticated client` (and the same wording with `resource()`).
    - Without a results context, `flow_user_state` rejects with `flow_user_state() is not available in this context`. When there is no client either, it rejects with the `...without an authenticated client` wording instead.
  - Only the suspend site `user_groups_required` lacks a client ([JE-34](#je-34)). `sleep` and flow `skip_expr` have a client but no results context.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:541-552`, `:575-667`, `:753-803`; endpoints `backend/windmill-common/src/client.rs:87-116`, `:157-171`. The `resource()` contract: `backend/windmill-jseval/src/lib.rs:528-534` (the helpers exist only with a client), `:597-614` (the interpolated read with no job id; a failure is passed on as the response text behind an internal marker), `:616-634` (the prelude script: `variable`'s `throw` on its line 7, `resource`'s on its line 15, `JSON.parse` of the value); `backend/windmill-common/src/client.rs:95-116` (the request: the path inserted as given, `job_id` only when one is passed; any other status than 200 becomes the body text); `backend/windmill-store/src/resources.rs:653-682` (the route; the job id and the cache flag are optional query parameters), `:684-760` (the read).
- **Conformance:** [JE-20/a, JE-20/b, JE-20/c, JE-20/d, JE-20/e](conformance.md#je-20)
- **Settled:** read from the source at `v1.767.0`: `resource()` uses read contract (b), without a job id, as windmill-lite read it.
- **Settled:** [JE-20/c](conformance.md#je-20) and [JE-20/d](conformance.md#je-20) are recorded on the oracle on CE `v1.767.0` as predicted ([Q-JE-17](#q-je-17), answered; fixture `conformance/flows/je/je-20-providers`, oracle run 40990751153).
  - The three `resource()` failures carry the API's `Not found: …` texts with the `at resource (eval_script:15:50)` frame, and the `$res:` prefix is not stripped.
  - A `resource()` read keeps `$WM_JOB_ID` literal, while a static `$res:` argument gets the step's job id.
- **Settled:** re-checked in the source at `v1.862.0`: a resource whose whole value is one reference string reads through `resource()` as before, and the value reaches the step's arguments as it is.
  - The evidence is `backend/windmill-jseval/src/lib.rs:620-636 @ v1.862.0` (the read without a job id) and fixture `conformance/flows/client-api/whole-value` ([JE-20/e](conformance.md#je-20)).
  - Windmill 1.859.0 changed only how the web editor keeps such a resource.
  - The rest of the finding is verified at v1.767.0 only.

<a id="je-21"></a>
### JE-21 · The evaluator's own error text

**Scope:** core (prefix structure); later (exact engine text) · **Confidence:** high (oracle-observed); the display of a thrown non-Error value: oracle-observed for the primitive forms, [Q-JE-1](#q-je-1) · **Status:** confirmed · verified at v1.767.0 only, except the stack text's frames and columns (re-checked at v1.862.0)

- **Rule:** a failing evaluation produces `QuickJS evaluation error: <caught>`, where `<caught>` takes one of these forms:
  - **A thrown `Error` object of any subclass:** `Error: <message>`, followed, when the engine has a stack, by a newline and the stack text. The subclass name (`TypeError`, `ReferenceError`, `SyntaxError`) is **not** printed: it is always `Error:`. Engine stack frames name the script `eval_script`.
  - **A thrown non-Error value** (anything but an object of the engine's `Error` class): `Exception generated by quickjs: <form>`, followed by a newline. `<form>` is rquickjs's debug form of the value: its type name, then the payload in the host language's debug notation. It is **not** the value's string form:

    | Thrown | `<form>` |
    |---|---|
    | `"s"` (a string) | `String(Ok("s"))`: the payload is the result of reading the string, quoted and escaped in debug notation |
    | `1` (an integer that fits in 32 bits) | `Int(1)` |
    | `1.5`, `1e300`, `NaN` (other numbers) | `Float(1.5)`, `Float(1e300)`, `Float(NaN)` |
    | `true` | `Bool(true)` |
    | `10n` | `BigInt"BigInt"` |
    | `{}`, `[1]`, a function, a class, a Promise, a Proxy, a Symbol, or an object that only looks like an error (`{message: "m"}`) | `Object(0x…)`, `Array(0x…)`, `Function(0x…)`, `Constructor(0x…)`, `Promise(0x…)`, `Proxy(0x…)`, `Symbol(0x…)`: the engine's memory address of the value, which differs between runs, so the text is not reproducible |
  - **A `null` or `undefined` throw:** the out-of-memory message of [JE-3](#je-3).

  Engine messages on quickjs-ng revision `be664ca`: `<name> is not defined` for an unknown global, `cannot read property '<p>' of null` and `cannot read property '<p>' of undefined` for a property read on `null`/`undefined`, `BigInt are forbidden in JSON.stringify`, `not a function` for a call of a non-callable value, `Unexpected end of input`, `unexpected token in expression: '<token>'` and `Unexpected identifier '<name>'` for syntax errors. Each site then wraps this text ([JE-23](#je-23) to [JE-35](#je-35)).

  **The stack text** (oracle-observed). After the message comes a newline, then one line per frame, each `    at ` (four spaces) followed by the frame, and a final newline. At most the ten innermost frames are listed: quickjs-ng's `Error.stackTraceLimit` starts at 10 in every context, and nothing in the evaluator changes it (a deep recursion shows exactly ten lines). A runtime error inside the wrapped code shows the wrapper's frames, both nameless: `at <anonymous> (eval_script:1:<col>)` for the `async` function, then `at <anonymous> (eval_script:1:<col>)` for the arrow function that calls it inside the prefetch's `.then`, with the user's own named functions and native built-ins in between (`at f (eval_script:1:97)`, `at stringify (native)`). A syntax error shows a single frame without a name, `at eval_script:<line>:<col>`. Line and column numbers refer to the script the evaluator builds ([JE-13](#je-13)), not to the expression as written, so they depend on the prefetch's length. Recorded at v1.862.0 with no named step: `nope` in an input transform gives `at <anonymous> (eval_script:1:1)` and `at <anonymous> (eval_script:1:62)`; `null.x` in a stop predicate (wrapped in `Boolean(…)`, [JE-24](#je-24)) gives columns 64 and 73; a syntax error in a one-line expression gives `at eval_script:1:36`. With `__loadResults(["\"missing\""])` in front, `results.missing.y[2].z` gives columns 1 and 93. The display of a thrown non-Error value above is source-traced; no recording holds one yet ([Q-JE-1](#q-je-1)).
- **Evidence:** `backend/windmill-jseval/src/lib.rs:419`, `:939-942`; rquickjs 0.11.0 [`Exception` display](https://github.com/DelSkayn/rquickjs/blob/v0.11.0/core/src/value/exception.rs#L217) and [`CaughtError` display](https://github.com/DelSkayn/rquickjs/blob/v0.11.0/core/src/result.rs#L530); default script name `eval_script` in rquickjs `core/src/context/ctx.rs:190-195`; quickjs-ng [quickjs.c @ be664ca](https://github.com/quickjs-ng/quickjs/blob/be664ca1ccd86cbadf8df7348b8e15e77a32a1ba/quickjs.c) lines 7393, 7801-7803, 47499; the frame limit `quickjs/quickjs.c:2372`, `:7005-7030` in rquickjs-sys 0.11.0. Recorded stack texts: cases JE-21/a, JE-14/a and JE-15/h of `conformance/exprs/`, and runs `je9-l` and `je12-d` of `conformance/flows/je/shortcuts` (oracle run 40687124625). The non-Error display: rquickjs 0.11.0 `core/src/result.rs:547-561` (a caught value is an exception only when it is an object of the `Error` class, `core/src/value/exception.rs:50-56`; anything else is kept as a plain value), `:530-540` (a plain value printed as `Exception generated by quickjs: ` plus its debug form and a newline), `core/src/value.rs:83-123` (the debug form: the type's name, then the payload), `:531-548` (the type names); the evaluator keeps that text after `QuickJS evaluation error: ` and turns only `null` and `undefined` into the memory message, `backend/windmill-jseval/src/lib.rs:381-421`.
- **Conformance:** [JE-21/a, JE-21/b](conformance.md#je-21)
- **Settled:** read from the source at `v1.767.0` through rquickjs 0.11.0, for the design README's [request 9](../design/README.md#requests-to-the-semantics-team): the non-Error form, per type. This corrects the reading that the text is the value's string form (`s` for `throw "s"`): Windmill writes `Exception generated by quickjs: String(Ok("s"))`. Objects, arrays, functions and symbols print a memory address and cannot be reproduced.
- **Settled:** recorded on the oracle on CE `v1.767.0`: the stack text for runtime and syntax errors, and the diagnostics for a non-callable value and for a rewritten `await` inside a non-async function (`Unexpected identifier 'results'`).
- **Settled:** re-checked at `v1.862.0` and recorded on CE `v1.862.0` (oracle run 42243035193): the frames and columns moved with the script the evaluator builds ([JE-13](#je-13)).
  - At v1.767.0 the script called the `async` function at its top level, so the outer frame was `at <eval> (eval_script:1:<col>)`. The code started 29 columns earlier: `nope` gave columns 1 and 33, `null.x` in a stop predicate 35 and 44, a one-line syntax error column 7.
  - At v1.862.0 the call runs inside an arrow function after the prefetch, so the outer frame is a second `at <anonymous>`, and with `Promise.resolve()` in front every column of the code moves by 29.
  - The engine is the same (rquickjs 0.11.0, `backend/Cargo.lock:11259-11260 @ v1.862.0`), so its messages are unchanged. An expression whose text names no step still has the same text as before.
  - The first frame's column can still differ, because the engine reports for some errors a position outside the code: `flow_input.iter.index + 10` gave column 1 at v1.767.0 and 30, the parenthesis before `async`, at v1.862.0.
  - The display of a thrown value, and the `QuickJS evaluation error: ` prefix, are unchanged (`backend/windmill-jseval/src/lib.rs:381-435`, `:984-986`, all @ v1.862.0).
- **Settled:** the non-Error display is recorded on the oracle on CE `v1.767.0` ([Q-JE-1](#q-je-1), answered; fixture `conformance/flows/je/je-open`, runs `je21b_s`, `je21b_1`, `je21b_15` and `je21b_true`, oracle run 40994947681).
  - The texts are `Exception generated by quickjs: String(Ok("s"))`, `Int(1)`, `Float(1.5)` and `Bool(true)`, each followed by a line feed.
  - A thrown object gives the `Object(0x…)` form with an address that differs between runs (`conformance/flows/je/je-21-object`, oracle run 41000318656, message masked).

## D. Expression sites and their scopes

<a id="je-22"></a>
### JE-22 · Scope table

**Scope:** core (all other rows); later (`parallelism`, `skip_expr` rows); out (`suspend.user_groups_required` row, AI-agent tool calls) · **Confidence:** high (oracle-observed; `sleep` and `stop_after_if` result identity: medium) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:** these are the places where the flow engine evaluates JavaScript expressions during a flow run, with what each scope contains. In the table:
  - "both = X" means `result` and `previous_result` are both bound to X; P is defined in [JE-36](#je-36);
  - "Yes" under `results` means the lazy proxy of [JE-18](#je-18) and [JE-19](#je-19); "+ JE-9" means the [JE-9](#je-9) shortcut also applies;
  - `flow_input` is the current (sub)flow's input ([JE-37](#je-37)) and `flow_env` the resolved env ([JE-38](#je-38)) unless the row says otherwise; predicates evaluated after a module completes get `flow_env` only if their text contains `flow_env`;
  - `variable`/`resource` follow [JE-20](#je-20), and `error` follows [JE-17](#je-17) at every site.

  | Site (OpenFlow field) | When evaluated | `result` / `previous_result` | Other names | `results` | Boolean-wrapped | Site rule |
  |---|---|---|---|---|---|---|
  | Step input transform, `type: javascript` | When the step is about to be pushed (before any `sleep` delay elapses) | `previous_result` = P; **`result` is not bound** | `params` (always `{}`), `resume`, `resumes`, `approvers` | Yes (+ JE-9) | No | [JE-23](#je-23) |
  | Failure-module input transform | When the failure module starts | `previous_result` = the failed step's result | As above, plus `started_at` and `flow_job_id` when the flow has a start time | Yes; previous id = the failed module's id | No | [JE-35](#je-35) |
  | `forloopflow.iterator` | When the loop module starts (and again on restart inside the loop) | Both = P | `resume`, `resumes`, `approvers` | Yes (+ JE-9) | No | [JE-30](#je-30) |
  | `forloopflow.parallelism` (parallel loops only) | Once per child, as each child is enqueued | Both = the loop's incoming P | None (no `resume`, `resumes`, `approvers`, `params`); `flow_input` is the containing flow's input unchanged | Yes (+ JE-9) | No | [JE-V1](#je-v1) |
  | `branchone.branches[].expr` | When the `branchone` module starts, in order | Both = P | `resume`, `resumes`, `approvers` | Yes (+ JE-9) | Yes | [JE-31](#je-31) |
  | `skip_if.expr` | When the module is about to start | Both = P | `resume`, `resumes`, `approvers` | Yes (+ JE-9) | Yes | [JE-25](#je-25) |
  | `stop_after_if.expr` | After the module (or each sequential loop iteration) succeeds | Both = **this module's own result** (for a loop: the iteration's result) | `all_iters` (loops, only if the text contains `all_iters`) | **Only if the text contains `results.`, `results[` or `results?.`** (+ JE-9); previous id is empty | Yes | [JE-26](#je-26) |
  | `stop_after_all_iters_if.expr` | When a loop or `branchall` completes | Both = the **array of all iteration or branch results** | None | Same textual condition | Yes | [JE-27](#je-27) |
  | `sleep` (`type: javascript`) | When the **next** module is about to start | Both = **this module's own result** | None | **No**: `results` is not defined | No | [JE-28](#je-28) |
  | `timeout` (`type: javascript`) | When the step is pushed | Both = P | None | Yes (+ JE-9) | No | [JE-29](#je-29) |
  | `retry.retry_if.expr` | After a failed attempt | Both = the **failed attempt's result** (an `{"error":…}` object) | None | No | Yes | [JE-32](#je-32) |
  | Flow-level `skip_expr` | At step 0 of the flow | Both = the JSON **string** `"{}"` | `WM_SCHEDULED_FOR` (string) | No | Yes | [JE-33](#je-33) |
  | `suspend.user_groups_required` (`type: javascript`) | When the step after a suspend starts | Both = P | None | No; no client either ([JE-20](#je-20)) | No | [JE-34](#je-34) |

  - No site binds `env`, `process.env`, `WM_*` variables (other than `WM_SCHEDULED_FOR` in `skip_expr`) or a bare `iter`. The loop item is reachable only as `flow_input.iter` ([JE-39](#je-39)).
  - Each row takes the scope of its site rule: `retry_if` is core, `parallelism` and `skip_expr` are later, `suspend.user_groups_required` is out.
  - Under a nested restart that targets a `branchone` module, the originally chosen branch is reused and no predicate is evaluated ([JE-31](#je-31)).
  - **Outside the flow engine** (the boundary of this table):
    - **AI-agent tool calls** evaluate a tool module's input transforms in their own context: `previous_result` comes from the agent context, or is `null`; `flow_input` is the flow's inputs, and there is **no `flow_env`**; a client and a results context are present when available; static empty or `null` transforms are skipped, so the model fills them. This site is out of scope ([JE-47](#je-47)).
    - **Standalone-script `retry_if` and batch rerun** use the simple evaluator ([JE-45](#je-45)).
    - **Concurrency and debounce keys** use argument interpolation, not this evaluator. `debounce_key` is documented as EE, with `$workspace`/`$args[...]` placeholders rather than JavaScript; flow-node debouncing is feature-gated outside CE.
    - `cache_ttl` is a plain number, not an expression.
    - **Triggers:** no trigger filter calls these evaluators.
- **Evidence:** input transforms `backend/windmill-worker/src/worker_flow.rs:2712-2775`, `:3926-3961`; iterator `:5746-5823`, `:5825-5899`; `parallelism` `:4481-4518`; branchone `:5418-5485` (restart lock `:5419-5432`); skip_if `:3842-3870`; stop_after_if `:324-340`, `:662-743`; stop_after_all_iters_if `:342-409`, `:974-1016`, `:1204-1247`; sleep `:3666-3714`, `:2659-2708`; timeout `:4379-4399`; retry_if `:2390-2425`; skip_expr `:3280-3320`; user_groups_required `:3412-3450`; predicate context `:2427-2469`; AI tool calls `backend/windmill-worker/src/ai/tools.rs:337-368`; interpolated keys `backend/windmill-queue/src/jobs.rs:4185-4194`, `:6634-6660`; flow-node debouncing `backend/windmill-worker/src/worker_flow.rs:4453-4478`; types `backend/windmill-types/src/flows.rs:595-605`, `:807-825`; OpenFlow `openflow.openapi.yaml:92`, `:250-276`, `:295-314`, `:396-440`, `:816-818`, `:846-848`, `:856-890`; public docs <https://www.windmill.dev/docs/flows/early_stop> (its description of the step-level early stop, with `result`, `flow_input` and `results`, agrees with the source).
- **Conformance:** [JE-22/a–d](conformance.md#je-22) (one fixture per notable row; the `parallelism` cases are under [JE-V1](conformance.md#je-v1)).

<a id="je-v1"></a>
### JE-V1 · Parallel-loop `parallelism` is an expression site

**Scope:** later · **Confidence:** high (oracle-observed, except the concurrency cap of JE-V1/a; outcome of `parallelism: 0` after enqueue: unknown) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - A parallel `forloopflow` can supply `parallelism` as an input transform (`static` or `javascript`). A plain number, the older form, is accepted as a static value.
  - **When:** evaluated separately for each child, as that child is enqueued.
  - **Scope:**
    - `result` and `previous_result` are the loop's incoming P;
    - `flow_input` is the **containing flow's input, unchanged**. The parallel loop adds **no new** child `iter` for this evaluation, but an `iter` already present in that input stays visible (the loop sits inside another loop body, or a caller passed one);
    - `flow_env`, an authenticated client and a results context are available, and [JE-9](#je-9) applies;
    - there is no `resume`, `resumes`, `approvers` or `params`.
  - **Value:** not wrapped as a boolean; ordinary shortcuts apply. It must parse as an unsigned 16-bit integer (0 to 65535). Errors read `Error parsing result as u16: …` and `Error parsing static value as u16: …`. Invalid or fractional values fail as flow-chaining failures ([JE-35](#je-35) path (a) or (b)).
  - **Zero** passes validation and is neither rejected nor raised to one. At enqueue time **every** child is held: each gets a positive suspension count and a suspend-until 14 days ahead. Children are normally released when another child completes; with `0` no child starts, so the ordinary completion-driven release never begins. What happens after that (suspension timeout, monitors, cancellation) is open ([Q-JE-6](#q-je-6)); this finding does not claim the loop stays stuck forever.
  - **Not evaluated** by a sequential loop, nor by a while loop, even though OpenFlow lists the field there too.
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:4481-4518` (containing arguments `:4486-4497`, zero handling `:4501-4513`), child `iter` insertion `:4210-4223`, completion-driven release `:1097-1113`, typed evaluation `:2659-2708`; `backend/windmill-types/src/flows.rs:595-605`, `:807-825`; `openflow.openapi.yaml:816-818`, `:846-848`.
- **Conformance:** [JE-V1/a–e](conformance.md#je-v1)

<a id="je-23"></a>
### JE-23 · Step input transforms

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - Each key of `input_transforms` is evaluated **independently**, in an **unspecified order**. Each evaluation that reaches QuickJS gets its own fresh runtime. Transforms cannot see each other: `params` is always the empty object `{}`.
  - **The order is not fixed and may change from one pass to the next** (its variation oracle-observed). Each time a step is about to be pushed, and at each iteration of a collapsed sequential loop body ([JE-36](#je-36)), the module is decoded again from the stored flow, and its `input_transforms` land in a new hash map. The map's hasher is seeded per map, and nothing ties one pass's order to another's: two passes may take the keys in the same order or in different ones, between runs, between the iterations of one loop, and between two flows that are otherwise the same. The order does not follow the order in which the flow's YAML or JSON writes the keys, so neither the CLI's name order nor any other written order decides it.
  - **Dispatch is serial and stops at the first error** ([JE-V5](#je-v5)).
  - **`type: static`:** the stored JSON value is copied verbatim, with no templating ([JE-40](#je-40)).
  - **`type: ai`:** the key is omitted.
  - **`type: javascript`:** [JE-5](#je-5) to [JE-21](#je-21) apply. An expression yielding `undefined` gives a present key with value `null`, not an absent key.
  - Omitted payloads and unknown types: [JE-V4](#je-v4).
  - **On error,** the step is *still pushed*, with an empty argument map and a pre-run error. When it is picked up, it fails without running, with result ``{"error":{"name":"ExecutionErr","message":"Error during isolated evaluation of expression `<expr>`:\n<evaluator error>"}}``. This is an ordinary step failure: `retry`, `continue_on_error` and the failure module apply as for any failure ([execution](execution.md); surrounding error fields such as `step_id` are defined there).
    - When the body of a collapsed loop ([JE-36](#je-36)) fails a transform, the message is prefixed `could not transform input using an expr: `.
    - Since `v1.901.0` (not at the pin), a transform whose value holds a reference that is neither written in it nor passed as flow input fails the same way, with its own message ([JE-53](#je-53)).
    - If several transforms would fail, the reported one is whichever is evaluated first in that pass's order; the others are never evaluated. Which one that is is not fixed, and may change from pass to pass (JE-23/e records it changing).
  - **Transforms are not evaluated at all** when:
    - the step is skipped by `skip_if`;
    - `mock.enabled` is true;
    - the module is `identity`;
    - the step is the preprocessor (it receives the flow input plus an entrypoint override);
    - the module sets `pass_flow_input_directly` (it receives the flow input as is);
    - the attempt is an ordinary retry, which reuses the recorded arguments ([JE-V2](#je-v2)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:2712-2775` (`params` built from the still-empty map at `:2732`; the pass iterates the map at `:2746`), `:3874-3966` (the module decoded again at `:3918`), `:4152-4255`, `:4403-4436`, `:5682-5690` (a collapsed body's transforms taken from a module decoded again at each iteration); the module is decoded from its stored JSON on every call, `backend/windmill-types/src/flows.rs:634-637`, into the standard library's `HashMap` (`:1-4`, `:966`, `:980`, `:1021`, `:1041`, `:1054`), whose default hasher is seeded per instance ([`RandomState`](https://doc.rust-lang.org/std/collections/hash_map/struct.RandomState.html): hashers from two instances are unlikely to agree); pre-run error `backend/windmill-worker/src/worker.rs:3647-3649`; error to result `backend/windmill-worker/src/result_processor.rs:1910-1965`, `backend/windmill-common/src/worker.rs:2228-2233`. Recorded: the order varies, runs `order` of `conformance/flows/je/transform-order` and `conformance/flows/je/transform-order-api` (oracle run 40801169516).
- **Conformance:** [JE-23/a–e](conformance.md#je-23)
- **Settled:** recorded on the oracle on CE `v1.767.0`, and read from the source at `v1.767.0`.
  - A step whose three transforms all fail, evaluated sixteen times as the iterations of one loop, did not report the same transform first every time. This held both when the CLI wrote the transforms in name order and when the flow was created through the API in another order.
  - Every pass decodes the module again into a freshly seeded hash map, so the CLI's name sort does not fix the order, and no written order does.
  - Freshly seeded maps make the order unspecified and allow it to vary. They guarantee neither a different order on the next pass nor any variation in a given number of passes, so the recorded variation is an observed sample, and [JE-23/e](conformance.md#je-23)'s check is statistical.

<a id="je-v2"></a>
### JE-V2 · Ordinary retries reuse the recorded transformed arguments

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - When an ordinary step (a script or flow module) is retried, the new attempt's arguments are the failed attempt's **recorded** arguments (O2). Its input transforms are **not** re-evaluated, so `variable()`, `resource()` and `results` reads inside them are not repeated.
  - The restoration of P after a retry ([JE-36](#je-36) rule 3) happens before `skip_if`, iterator and `timeout` evaluation; it does not mean the transforms run again.
  - Marker strings in the recorded arguments are resolved again when the new job runs ([JE-41](#je-41)), so they can pick up changed values.
  - **After a failed transform,** the first attempt was pushed with an empty argument map plus the pre-run error ([JE-23](#je-23)). An ordinary retry reuses the empty map and runs the script without that error. Since `v1.901.0` a refused reference ([JE-53](#je-53)) is retried the same way.
  - Collapsed loop bodies ([JE-36](#je-36)) evaluate the body's transforms while building each iteration's arguments; this rule is about ordinary steps only.
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:3758-3795`, `:3887-3904`, `:4168-4194`, `:4269-4283`, `:4403-4436`; `backend/windmill-worker/src/common.rs:80-89`.
- **Conformance:** [JE-V2/a–c](conformance.md#je-v2)

<a id="je-v4"></a>
### JE-V4 · Missing transform payloads have defined defaults

**Scope:** later · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - `{"type":"static"}` without `value` gives `null`.
  - `{"type":"javascript"}` without `expr` is the empty expression, which yields `null` ([JE-13](#je-13)).
  - An unknown `type` is a deserialisation error, not an expression-time exception: the flow fails to load, with `` got value: <type> for field `type`, expected value: `static` or `javascript` ``.
  - An argument with no transform entry at all is **absent** from the arguments.
- **Evidence:** `backend/windmill-types/src/flows.rs:732-790` (defaults `:780-786`); `backend/windmill-jseval/src/lib.rs:554-570`, `:864-870`.
- **Conformance:** [JE-V4/a–c](conformance.md#je-v4)

<a id="je-v5"></a>
### JE-V5 · Transform dispatch is serial and stops at the first error

**Scope:** core · **Confidence:** high (the varying order: oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - Within one pass over a step's input transforms, transforms are taken in the order of a hash map seeded afresh for that pass, so the order is not fixed and may change from one pass to the next ([JE-23](#je-23)). Each evaluation is **awaited before the next one starts**.
  - The pass **stops at the first error**. Later transforms are never evaluated, so their helper reads (`variable()`, `resource()`, `flow_user_state()`, `results` fetches) never happen.
  - Isolated contexts mean transforms cannot see each other's values. They do **not** make external reads, time-dependent expressions, error selection or side effects order-independent.
  - A timed-out CPU-bound evaluation is not forcibly stopped ([JE-2](#je-2)); that concerns the evaluator's thread, not the dispatch order.
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:2743-2770`; helper reads `backend/windmill-jseval/src/lib.rs:584-614`; timeout task `:303-328`; a non-200 helper response's body becomes the error text `backend/windmill-common/src/client.rs:273-294`.
- **Conformance:** [JE-V5/a](conformance.md#je-v5); the varying order is recorded by [JE-23/e](conformance.md#je-23).
- **Settled:** recorded on the oracle on CE `v1.767.0`: the order of a pass varied from pass to pass in a sample of passes ([JE-23](#je-23), [JE-23/e](conformance.md#je-23)). [JE-V5/a](conformance.md#je-v5), which counts the reads, stays source-derived.
- **Design note (not Windmill behaviour):** nothing here shows that evaluating transforms concurrently, sharing a runtime, or de-duplicating reads (for example fetching `results.a` once for several transforms) preserves behaviour. Sending all of a step's transforms in one transport message is behaviour-preserving only if each is still evaluated one at a time, with the same context, its own engine instance and per-evaluation limits, the same reads, and the same first-error stop.

<a id="je-24"></a>
### JE-24 · Predicates are wrapped as `Boolean(<expr>)`

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **Wrapping.** Every boolean site ([JE-22](#je-22)) wraps the predicate text **as written** (untrimmed) in `Boolean(` … `)`; only then is the whole trimmed ([JE-5](#je-5)) and sent through the same pipeline.
  - **Shortcuts.** [JE-6](#je-6), [JE-7](#je-7) and [JE-8](#je-8) never fire, because the text starts with `Boolean(`. [JE-9](#je-9) **can** fire: on any predicate line that by itself is a qualifying `results` path, at sites with a client and a results context. Its value then meets the boolean check.
  - **Strict boolean check.** Anything other than the JSON `true` or `false` fails with `Expected a boolean value, found: "<json>"`. This is reachable through statement mode (for example a `;` in a regex literal makes the wrapper a statement body with no `return`, giving `null`) and through JE-9.
  - **Trailing line comment.** If the predicate text ends with a newline after a `//` comment, as YAML block scalars do, the closing `)` lands on the next line and the predicate works. Without the trailing newline it is a syntax error. Direct expressions differ ([JE-14](#je-14)).
  - **No statements.** Statements and `return` are impossible: a `;` or a leading keyword gives a syntax error or statement mode, which yields `null`.
  - **Errors.** Evaluation errors become a generic error whose text is `Error: <evaluator error> @<rust location>` and whose name is `Anyhow`. Each site routes it differently ([JE-25](#je-25) to [JE-33](#je-33), [JE-35](#je-35)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:2427-2469` (wrapping `:2451-2466`); `backend/windmill-worker/src/js_eval.rs:36`, `:74-79`; `backend/windmill-jseval/src/lib.rs:73-75`, `:184-218`, `:555-559`; error conversion `backend/windmill-common/src/error.rs:73-74`, `:138-151`.
- **Conformance:** [JE-24/a–d](conformance.md#je-24), plus the predicate cases [JE-9/j, JE-9/k](conformance.md#je-9).

<a id="je-25"></a>
### JE-25 · `skip_if`

**Scope:** core · **Confidence:** high (oracle-observed; error routing end to end: medium) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **Order:** evaluated after the previous module's `sleep` has been scheduled and after `retry_if`, and before the module's input transforms. Scope per [JE-22](#je-22).
  - **When true:** the module becomes an identity step ([execution](execution.md)) and its transforms are not evaluated.
  - **Error:** computing the next step fails, and the error is routed per [JE-35](#je-35): path (a) after a child completed, (b) at first pickup of a root flow, (c) at first pickup of a nested flow. The log line is ``Error evaluating skip_if of module '<id>' expression `<expr>`: …``, quoting the expression as written ([JE-5](#je-5)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:3666-3870` (skip_if `:3842-3870`), `:3920-3925`; chaining failure `:2086-2125`; log line `:2471-2488`; parity test with `results` in `skip_if` `backend/tests/flow_engine_parity.rs:694-790`.
- **Conformance:** [JE-25/a](conformance.md#je-25)

<a id="je-26"></a>
### JE-26 · `stop_after_if`, and a throwing predicate fails the parent, not the child

**Scope:** core · **Confidence:** high (oracle-observed; paths; end to end: medium) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **When evaluated:** only after a module **succeeds**. It is not evaluated:
    - for a `branchall` module;
    - per iteration of a parallel loop;
    - for a step skipped by `skip_if`;
    - for the failure module or the preprocessor;
    - when a child already requested an early stop ([execution](execution.md), [control flow](control-flow.md)).
  - **Scope:** `result` and `previous_result` are the module's own result (for a sequential loop module: the iteration's result). `all_iters` is the array of iteration results so far, **including the iteration that just completed**, and is fetched only if the text contains `all_iters`: a sequential loop whose iterations return `10` then `20` sees `[10]` after the first and `[10,20]` after the second. `results` is available only under the textual condition of [JE-22](#je-22).
  - **Error path:**
    - **The child stays successful.** The child job is stored as successful, with its own result, *before* the parent evaluates `stop_after_if`. Nothing rewrites that row.
    - **The parent records the failure.** If the predicate throws, the parent's status update is redone as a failure. The error value is the predicate error **as a string**: `{"error":"Error: QuickJS evaluation error: … @<rust location>"}`, flagged unrecoverable.
    - The module is marked failed; there is **no retry**, and `continue_on_error` is **ignored**.
    - Without a failure module, the flow's final result is that object.
    - With a failure module, it runs, and its `previous_result` is that object. [JE-17](#je-17)'s `error` therefore holds the **string**, so a failure module must not assume `error.message`.
  - The behaviour of `skip_if_stopped`, `error_message` and `error_include_result` is described in [execution](execution.md).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:646-743`, `:224-250`, `:685-698`, `:1300-1325`, `:1738-1746`, `:3732-3742`, child appended at enqueue `:4591-4630`; child stored first `backend/windmill-worker/src/result_processor.rs:1490-1531`.
- **Conformance:** [JE-26/a–d](conformance.md#je-26)

<a id="je-27"></a>
### JE-27 · `stop_after_all_iters_if`

**Scope:** core · **Confidence:** high (oracle-observed; empty-body path: medium) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **When evaluated:** when a loop or `branchall` module completes with at least one child. For a parallel module that is when its last child finishes; for a sequential `branchall`, only if no branch stopped early.
  - An empty iterator or an empty branch list completes the module through a separate empty-body path, **without** evaluating `stop_after_all_iters_if`.
  - **Scope:** `result` and `previous_result` are the array of child results. `results` follows the textual condition of [JE-22](#je-22).
  - **Error:** the module stops early **with the error** ``Error evaluating stop_after_all_iters_if expression `<expr>`: <error text>``, and the module fails as an ordinary step failure ([JE-35](#je-35) path (d)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:342-409`, `:974-1016`, `:1204-1247`; empty-body path `:3998-4050`, `:5332-5333`, `:5539`.
- **Conformance:** [JE-27/a, JE-27/b](conformance.md#je-27)

<a id="je-28"></a>
### JE-28 · `sleep`

**Scope:** core · **Confidence:** high (oracle-observed; error routing: medium) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **When evaluated:** a module's `sleep` is evaluated when the **next** module is about to start. Its `result` is the sleeping module's own result. There is no `results` ([JE-22](#je-22)).
  - **The value delays when the next job runs, not evaluation:** the next module's `skip_if`, transforms and `timeout` are evaluated immediately, and only the job is scheduled later.
  - **A last module's `sleep` is evaluated too,** because a module with a `sleep` is never last in the list that runs: Windmill appends the virtual identity step `<id>-v` after a final module that has a `sleep` or `suspend` ([OF-17](openflow.md#of-17)), and the `sleep` is evaluated when that step starts. The `sleep` then delays the end of the flow (or body), and an invalid value fails the flow with a chaining error (route (a) of [JE-35](#je-35)): on the oracle, a flow `[a, b]` whose last module `b` has `sleep: {type: javascript, expr: "nope"}` ran `b`, then failed with `InternalError` ``Expected a number value, had error instead: ExecutionErr("Error during evaluation of expression `nope`:\nQuickJS evaluation error: Error: nope is not defined…")``. The same applies to the last module of a loop or branch body, whose stored body gets the virtual step as well. Only a list without the virtual step would skip the final `sleep`; which forms lack it is [OF-V5](openflow.md#of-v5)'s question, and no deployed run the oracle recorded lacked it.
  - **Static values** are parsed as JSON. **JavaScript values** go through [JE-5](#je-5) to [JE-21](#je-21). The result is then interpreted:
    - a non-negative integer is that many **seconds**;
    - a JSON number with a fraction or exponent is `value × 1000` **milliseconds**, truncated; a negative fraction becomes `0`. A static `2.0` therefore counts as a float (2000 ms), while an expression returning `2.0` serialises to `2`;
    - a negative integer fails with `Expected an integer, found: <n>`;
    - any other JSON fails with `Expected an integer, found: <debug form>`, for example `Expected an integer, found: Null` or `Expected an integer, found: String("5")`;
    - an evaluation error fails with ``Expected a number value, had error instead: ExecutionErr("Error during evaluation of expression `<expr>`:\n<evaluator error>")``. This is a debug form, so the newline appears escaped as `\n`.
  - **Failures** are flow-chaining failures, routed per [JE-35](#je-35).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:3666-3714` (only the previous module's sleep is read, `:3666-3684`), `:2659-2708`; scheduling `:4403-4436`; the virtual step `backend/windmill-types/src/flows.rs:1252-1280`, added to every stored module list at deploy (`backend/windmill-worker/src/worker_lockfiles.rs:1706`) and to raw and inline bodies at run time (`backend/windmill-worker/src/worker_flow.rs:5056`, `backend/windmill-queue/src/jobs.rs:5605`). Recorded: runs `je28-a`, `je28-b` and `je28-c` of `conformance/flows/je/waits` (oracle run 40687124625).
- **Conformance:** [JE-28/a–c](conformance.md#je-28)
- **Settled:** recorded on the oracle on CE `v1.767.0`: the final `sleep` was evaluated when [OF-17](openflow.md#of-17)'s virtual identity step started, and its invalid expression failed the flow. [JE-28/c](conformance.md#je-28) had expected no delay and no error, on the reading that the last module's `sleep` is never evaluated because no next module starts.

<a id="je-29"></a>
### JE-29 · `timeout`

**Scope:** core · **Confidence:** high (oracle-observed; error routing: medium) · **Status:** confirmed · verified at v1.767.0 only, except a value of 0 or less (re-checked at v1.862.0)

- **Rule:**
  - The value must deserialise as a **32-bit signed integer** number of seconds.
  - **Error messages:**
    - a static value that fails: `Error parsing static value as i32: <serde error>`;
    - a JavaScript result that fails: `Error parsing result as i32: <serde error>. Value was: <json>`, where `<json>` is the evaluator's output text as it is, not re-serialised: a [JE-8](#je-8) shortcut quotes `previous_result`'s text as [JE-44](#je-44)'s table gives it (after an ordinary step the producer's text, `Value was: {"b":1,"a":2}`; right after a loop a compact array in `jsonb` key order, `Value was: [{"a":2,"b":1}]`), a [JE-7](#je-7) shortcut a stored flow input member's spaced `jsonb` text (`Value was: {"a": 2, "b": 1}`), a [JE-9](#je-9) lookup the stored `jsonb` text with its spacing and key order (`Value was: {"a": 2, "b": 1}`), and JavaScript its `JSON.stringify` text (`Value was: 1.5`) (oracle-observed);
    - a value of 0 or less is not an error: it supplies no custom timeout, so the effective timeout is chosen as if the module had none ([FX-24](execution.md#fx-24), 1.768.0); the field's presence still prevents a loop body from collapsing ([FX-46](execution.md#fx-46)). At v1.767.0 a negative value failed with `Timeout value cannot be negative`;
    - an evaluation error: ``Error during evaluation of expression `<expr>`:\n<evaluator error>``.
  - **Scope:** per [JE-22](#je-22), including `results`.
  - **When evaluated:** at push time, after the transforms. Failures are flow-chaining failures, routed per [JE-35](#je-35): after a completed step the flow fails with `InternalError` and the message as above, without prefix or location suffix; at the first module, at the root flow's first pickup, it fails as `Anyhow` with the message `Error: ` plus the message as above plus one location suffix (oracle-observed).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:4379-4399`, `:2659-2708`; a value of 0 or less: `backend/windmill-worker/src/worker_flow.rs:5030-5049 @ v1.862.0`, `:6736-6746 @ v1.862.0`. Recorded: run `je29-a` of `conformance/flows/je/waits`, runs `je8-order-timeout` and `je8-order-timeout-db` of `conformance/flows/je/shortcuts` (oracle run 40687124625); runs `fi_first`, `fi_later` and `loop_prev` of `conformance/flows/je/shortcut-texts` (oracle run 40794872025).
- **Conformance:** [JE-29/a](conformance.md#je-29)
- **Settled:** recorded on the oracle on CE `v1.767.0`.
  - The `Value was:` part quotes the evaluator's text unchanged, through both lookup routes, and the chaining envelope is as the rule gives it.
  - Three more texts were quoted through this site: a stored flow input member through [JE-7](#je-7) and the aggregate right after a loop through [JE-8](#je-8) ([JE-44/d](conformance.md#je-44), [JE-44/e](conformance.md#je-44)).
  - The first-pickup envelope is `Anyhow`, `Error: …` with one location suffix.
- **Settled:** re-checked at `v1.862.0` for a value of 0 or less, and recorded on CE `v1.862.0`: a `timeout` of 0 or less is no longer refused but unset (1.768.0). The parse errors and their routing are unchanged.
  - The negative and zero timeouts of `conformance/flows/execution/fx-24` complete ([FX-24](execution.md#fx-24)).
  - A JavaScript `timeout` giving the string `"5"` at the root's first pickup fails as `Anyhow` with `Error: Error parsing result as i32: invalid type: string "5", expected i32 at line 1 column 3. Value was: "5"` and one location suffix (`conformance/flows/execution/fx-15` run `root_pickup_i32`, [FX-15/b](conformance.md#fx-15)).
  - The rest of the finding is verified at v1.767.0 only.

<a id="je-30"></a>
### JE-30 · The `forloopflow` iterator

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - The expression must yield a JSON **array**. Otherwise the module fails with `Expected an array value in the iterator expression, found: <serde error>`, for example `invalid type: map, expected a sequence at line 1 column 0`. On a restart inside a loop the iterator is recomputed, and the message is `Expected an array value, found: …`.
  - Each element is kept as its JSON text and becomes `flow_input.iter.value` ([JE-37](#je-37)).
  - An empty array gives an empty loop ([control flow](control-flow.md)).
  - A static iterator's elements are passed verbatim. `$var:`/`$res:` strings inside them are resolved only when a leaf step receives them ([JE-41](#je-41)).
  - An evaluation error propagates unwrapped, as `Error: QuickJS evaluation error: … @<rust location>`, and is a flow-chaining failure, routed per [JE-35](#je-35).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:5746-5899`; test `backend/tests/worker.rs:3375`.
- **Conformance:** [JE-30/a, JE-30/b](conformance.md#je-30)

<a id="je-31"></a>
### JE-31 · `branchone` predicates

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - Branches are evaluated **in order**. The first predicate that is `true` wins, and later predicates are **not evaluated**. If none is true, `default` runs.
  - A predicate error stops the scan. The module then fails as an **ordinary step failure** with result `{"error":{"message":"<error text>","name":"<error name>"}}`. For an evaluation error the name is `Anyhow` and the message is `Error: QuickJS evaluation error: … @<rust location>`. Ordinary failure handling then applies.
  - This describes a normal execution. Under a nested restart that targets the `branchone` module, the originally chosen branch is reused and no predicate is evaluated.
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:5418-5485` (restart lock `:5419-5432`), `:4053-4076`.
- **Conformance:** [JE-31/a, JE-31/b](conformance.md#je-31)

<a id="je-32"></a>
### JE-32 · `retry_if` on a flow step

**Scope:** core · **Confidence:** medium (its cases oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **When evaluated:** after a failed attempt, before the next one is scheduled.
  - **Scope:** `result` and `previous_result` are the failed attempt's result; `error` is that result's `.error` ([JE-17](#je-17)). There is no `results`.
  - If the predicate is false, the step is not retried and normal failure handling continues.
  - If the expression throws, the error propagates: as a flow-chaining failure at step start ([JE-35](#je-35)), or as a re-reported failure on the `continue_on_error` path. Attempt counts and delays are covered in [execution](execution.md).
  - **Standalone scripts** with a retry policy evaluate `retry_if` with a separate, simpler evaluator, where an evaluation error means "retry anyway" ([JE-45](#je-45)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:2390-2425`, `:3716-3729`, `:1305-1322`; standalone scripts `backend/windmill-queue/src/jobs.rs:1647-1690`; OpenFlow `openflow.openapi.yaml:250-258`, which mentions `result` and `error`.
- **Conformance:** [JE-32/a, JE-32/b](conformance.md#je-32)

<a id="je-33"></a>
### JE-33 · The flow-level `skip_expr`

**Scope:** later · **Confidence:** high (oracle-observed; `WM_SCHEDULED_FOR` format: medium, [Q-JE-7](#q-je-7)) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **When evaluated:** at step 0 of a flow whose value has `skip_expr` (root flows and flows called by path).
  - **Scope:** `flow_input`, `flow_env`, and `WM_SCHEDULED_FOR`, the job's scheduled time as a string of the form `YYYY-MM-DD HH:MM:SS[.ffffff] UTC`. `result` and `previous_result` are the JSON string `"{}"`. There is no `results`. `WM_SCHEDULED_FOR` is the only `WM_*` name any expression can read ([JE-39](#je-39)).
  - If the predicate is true, the flow stops early as a stop with `skip_if_stopped` would ([FX-19](execution.md#fx-19), [FX-22](execution.md#fx-22)): it completes with status **`skipped`** (its job counts as successful) and result `"stopped early"` (a string). No module runs.
  - An error is logged as `Error evaluating flow skip_expr expression …` and is a flow-chaining failure ([JE-35](#je-35) path (b) for a root flow).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:3280-3320` (the extra binding `:3289-3293`; the stop passed on as an early stop that skips, `:3309-3318`), `:670-679` (that override taken as an early stop with the skip flag set), `:1048`, `:1278`, `:2010` (an early stop with the skip flag marks the flow skipped); `backend/windmill-common/src/variables.rs:273`; `openflow.openapi.yaml:92`; public docs <https://www.windmill.dev/docs/flows/early_stop#early-stop-for-flow>. Recorded: runs `je33-a` and `je33-b` of `conformance/flows/je/sites` (oracle run 40687124625).
- **Conformance:** [JE-33/a, JE-33/b](conformance.md#je-33)
- **Settled:** recorded on the oracle on CE `v1.767.0`: the flow ends with status `skipped` (result `"stopped early"`), because the stop is passed on with the skip flag set, as [FX-22](execution.md#fx-22) says. The finding had said that the flow completes successfully.

<a id="je-34"></a>
### JE-34 · `suspend.user_groups_required`

**Scope:** out · **Confidence:** high · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - When it is `type: javascript`, it is evaluated with `result`/`previous_result` = P, `flow_input` and `flow_env`, and **no client and no results context**. [JE-20](#je-20) gives the helper behaviour in that case.
  - The value must be an array of strings. Otherwise the error is `` Result returned by input transform invalid `<serde error>` ``.
  - Suspend and approval are out of scope.
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:3412-3450`.
- **Conformance:** none (out of scope).

<a id="je-35"></a>
### JE-35 · Failure-module transforms, and where expression errors land

**Scope:** core · **Confidence:** high (oracle-observed for routes (a) to (c) and their envelopes) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **Failure-module scope.** The failure module's transforms see:
    - `previous_result` = the failed module's result (normally `{"error":{…}}`; a string-valued error after [JE-26](#je-26));
    - previous id = the failed module's id, so `results.<failed id>` is the [JE-8](#je-8) shortcut;
    - `started_at` (the flow's start timestamp, as an RFC 3339 JSON string) and `flow_job_id` (the flow job's UUID string), both only when the flow has a start time;
    - `error`, per [JE-17](#je-17).
  - **Error routes.**
    - **(a) Chaining after a child completed.** The error happens while the flow computes its next module after one of its children finished. This covers `skip_if`, `sleep`, `timeout`, the iterator, `parallelism` and step-start `retry_if` on any module started that way.
      - The flow job is completed directly with `{"error":{"message":"<error text>","name":"InternalError"}}`.
      - The error text is the flow code's own (oracle-observed): a predicate or iterator evaluation error has one prefix and one suffix, `Error: QuickJS evaluation error: … @worker_flow.rs:<line>:<col>`; a typed error has neither, for example `Expected an integer, found: -1` or ``Error parsing result as i32: … Value was: 1.5``.
      - The flow's failure module is **not** run.
      - The log reads `Unexpected error during flow chaining:`.
    - **(b) First pickup of a root flow.** The error happens while starting the first module, when the root flow job is first handled; for example `skip_if` on module 0, flow `skip_expr`, or the iterator of a loop at module 0.
      - Ordinary job-error handling applies, with the error object `{"message":"<text>","name":"<error name>"}`.
      - The error crosses the worker's job dispatch, which turns it into a generic error: the name is **`Anyhow`** for every error on this route, and the message gains an `Error: ` prefix and a location suffix ` @worker.rs:<line>:<col>`. A predicate or iterator evaluation error already carries one `Error: ` prefix and one suffix from the flow code, so it reads `Error: Error: QuickJS evaluation error: … @worker_flow.rs:<line>:<col> @worker.rs:<line>:<col>`, with **two** prefixes and two suffixes. A typed error, such as the boolean check of a predicate or the `timeout` checks, gets one of each: `Error: Expected a boolean value, found: "null" @worker.rs:<line>:<col>` (oracle-observed; see also [FX-15](execution.md#fx-15)).
      - The failure is applied to the root's own status, so the root's **failure module runs** if present. Without one, the final result is `{"error":{…}}` with that object.
    - **(c) First pickup of a nested flow.** The same kind of error, raised in a loop or branch body or in a subflow called by path.
      - The nested job is completed with the error, with the same envelope as route (b): name `Anyhow`, two prefixes and two suffixes for an evaluation error (oracle-observed for a subflow called by path). Its **parent** is updated as if that child failed.
      - The nested flow's own failure module is **not** run.
      - The parent then applies its own retry, `continue_on_error` or failure module.
    - **(d) Step failures:** input transforms ([JE-23](#je-23)), `branchone` predicates ([JE-31](#je-31)) and `stop_after_all_iters_if` ([JE-27](#je-27)) follow ordinary failure semantics.
    - **(e) Unrecoverable string error:** `stop_after_if` ([JE-26](#je-26)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:2086-2125`, `:1300-1340`, `:3732-3822`, `:3934-3955`; `backend/windmill-queue/src/jobs.rs:883-918`; `backend/windmill-worker/src/worker.rs:1706-1736`, `:3815-3841`; `backend/windmill-worker/src/result_processor.rs:1910-1978`. The envelopes: the generic error's display (`Error: ` before, ` @<location>` after) `backend/windmill-common/src/error.rs:73-74`, `:138-150`; a predicate's evaluation error becomes that error inside the flow code (`backend/windmill-worker/src/worker_flow.rs:2451-2460`, the boolean check `:2462-2467`); the flow handler returns an untyped error (`:2777-2793`), which the job dispatch turns into the generic error again (`backend/windmill-worker/src/worker.rs:3822-3840`). Recorded: runs `je35-a` to `je35-d` of `conformance/flows/je/errors`, cases JE-24/b and JE-24/d of `conformance/exprs/je-24.yaml` and runs `je28-b`, `je29-a`, `je30-b` and `je-v1-b` (oracle run 40687124625).
- **Conformance:** [JE-35/a–d](conformance.md#je-35)
- **Settled:** recorded on the oracle on CE `v1.767.0`: the routes, and which failure module runs, hold as stated.
  - Every route-(b) error is named `Anyhow` and gains a second `Error: ` prefix and a second location suffix from the job dispatch, so an evaluation error has two of each and a typed error one ([JE-35/b](conformance.md#je-35), [JE-24/b](conformance.md#je-24), [JE-24/d](conformance.md#je-24)). Route (c) has the same envelope ([JE-35/d](conformance.md#je-35)).
  - The cases had expected route (b)'s evaluation error to read `Error: QuickJS evaluation error: … @<rust location>`, and typed errors to be named `ExecutionErr`.

<a id="je-36"></a>
### JE-36 · What `previous_result` is at each position

**Scope:** core · **Confidence:** high (oracle-observed, the preview while loop included) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:** P, the value bound as `previous_result` (and as `result` at the sites that use P), is:
  1. **At the first module of a flow job:** that job's **input object**. Flow jobs are the root, a non-collapsed loop-iteration body (sequential *or* parallel), a branch body, and a subflow called by path.
     - In an iteration body, that is the parent's `flow_input` plus `iter` ([JE-37](#je-37)).
     - In a branch body, it is the parent's `flow_input`, **not** the result of the step before the branch.
     - The rule applies whenever the module being started sits at **index 0** of its flow. That includes a collapsed loop at index 0, on **every** iteration.
  2. **Later modules:** the previous module's result, held in memory as raw text (normally the exact text the step produced). For a loop or `branchall` module it is the array of child results.
  3. **After a retry is scheduled:** P is restored to the preceding step's result (or the flow input at step 0), so `skip_if` and the iterator never see the failed attempt. Retried ordinary steps do not re-evaluate their transforms ([JE-V2](#je-v2)).
  4. **Fallback:** the JSON **string** `"{}"`, when the preceding step has no success status (for example it failed with `continue_on_error`) and P must be re-fetched (after a suspend, a restart or a retry).
  5. **Collapsing.** A loop's body is collapsed when it is a single plain script step with no `sleep`, `suspend`, cache, retry, stop or skip settings and no enabled mock, in a flow without a failure module:
     - **sequential `forloopflow`:** collapsed under these conditions, **except in preview runs**;
     - **`whileloopflow`:** collapsed under the same conditions, **including preview runs**;
     - **parallel `forloopflow`:** **never** collapsed; every iteration gets its own body flow (rule 1).

     Inside a collapsed loop, the body's transforms run in the loop's flow context with an empty previous id:
     - `flow_input` is the containing flow's input plus `iter`;
     - for a loop at index > 0, P is the preceding module's result on the first iteration and the previous iteration's result afterwards;
     - for a loop at index 0, P is the containing flow's input every time (rule 1).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:3324-3345`, `:3766-3793`, `:4168-4194`, `:5239-5289`, `:5294-5297`, `:5352-5414`, `:5664-5700`, `:5729-5744`; subflow arguments `:3962-3966`; fallback `:6227-6260`.
- **Conformance:** [JE-36/a–f](conformance.md#je-36)
- **Settled:** the preview half of [JE-36/d](conformance.md#je-36) is recorded on the oracle on CE `v1.767.0` ([Q-JE-5](#q-je-5), answered; fixture `conformance/flows/client-api/driven`, run `previews`, oracle run 40994947681). A driver step ran the simple while loop through the flow-preview API, and the loop succeeded with `[9]`.

<a id="je-37"></a>
### JE-37 · What `flow_input` contains

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **A root flow:** its input arguments.
  - **A loop iteration's body:** the parent's `flow_input` plus the key `iter` = `{"index": <i32>, "value": <element>}`.
    - If the parent input already has `iter` (nested loops), the existing value moves to `iter_parent`, an existing `iter_parent` moves to `iter_parent_parent`, and so on.
    - In a `whileloopflow`, `iter` = `{"index": n, "value": n}`, where the value is the iteration number.
    - A collapsed iteration ([JE-36](#je-36)) has the same `flow_input`, but as an argument context of the loop, not as a child flow job.
  - **A branch body:** the parent's `flow_input`, unchanged.
  - **A subflow called by path:** that subflow's own inputs, as computed by the `flow` module's transforms.
  - `parallelism` sees the containing flow's input with no new `iter` ([JE-V1](#je-v1)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:4152-4255`, `:4981-4998`, `:5239-5286`; test `backend/windmill-jseval/src/lib.rs:2582-2634`.
- **Conformance:** [JE-37/a](conformance.md#je-37)

<a id="je-38"></a>
### JE-38 · What `flow_env` contains

**Scope:** later · **Confidence:** high (oracle-observed) · **Status:** confirmed

- **Rule:**
  - **Source.** `flow_env` comes from the flow value's `flow_env` map. When the flow has none and the job has a parent, it is inherited from the nearest enclosing scope, one scope at a time. This covers loop and branch bodies, subflows called by path, and imported flows alike.
  - **Resolution.** Its values go through `$var:`/`$res:` resolution ([JE-41](#je-41), [JE-42](#je-42)). This happens again **each time the engine handles the flow job**, which is on every step transition.
  - **Cached for some predicates.** Predicates evaluated after a child completes (`stop_after_if`, `stop_after_all_iters_if`, and `retry_if` on that path) use a per-flow cached resolved map once one exists. They receive `flow_env` only if their text contains `flow_env`; otherwise it is absent, which behaves the same because of [JE-10](#je-10).
  - **No snapshot.** A variable changed during a run may therefore be seen by some sites and not by others.
  - **Failure.** If resolution fails, the unresolved map is used, with a warning, and it is not cached.
  - **In expressions,** `flow_env` is a plain object, `{}` when no env exists, and `flow_env.K` takes the [JE-7](#je-7) shortcut. It is the one place where expressions see resolved references ([JE-41](#je-41)). AI-agent tool calls have no `flow_env` ([JE-22](#je-22)).
  - **What a step's input transforms store.** For each input transform whose text contains `flow_env`, at a step, a failure module or a collapsed loop body ([FX-46](execution.md#fx-46)):
    1. **An exact read keeps the entry unresolved.** When the trimmed text is a [JE-7](#je-7) read of a key the env defines (`flow_env.<key>` or `flow_env["<key>"]`), the stored argument is that entry **as written in the env**. With `S` set to `"$var:u/test/v"`, the transform `flow_env.S` stores `"$var:u/test/v"`, and the script job resolves it when it builds its arguments ([JE-41](#je-41)), so the script still receives the variable's value. A literal entry is stored as it is, as before.
    2. **Into a subflow called by path** (a `flow` module), step 1 applies to **secret entries only**. An entry is secret when it is a literal `$encrypted:…` string, or a `$var:` or `$jsonvar:` reference to a variable stored as secret. A `$res:` reference, a reference to a variable that is not secret and a literal are not secret: an exact read of one goes on to step 3 and stores the resolved value, so the subflow's input holds it resolved. The subflow's own steps resolve a secret reference they receive, as leaf steps do.
    3. **Any other text is evaluated with the resolved env**, as before. When the env has a secret entry and the text reads one by name, the result is stored **encrypted**: `$encrypted:` followed by base64 ciphertext under the key of the flow's root job ([JE-42](#je-42)). The receiving script job decrypts it, and so do a subflow's steps, which share its root job.
       - **A read by name** is `flow_env.<key>` or `flow_env?.<key>` with no letter, digit, `_` or `$` just before `flow_env` or just after the key. It is also `flow_env[…]` or `flow_env?.[…]` with the key in double, single or back quotes and no such character before `flow_env`. So `"Bearer " + flow_env.token` reads `token`, while `flow_env.tokens` and `my_flow_env.token` do not.
       - **The test reads only the text.** A computed key (`flow_env[k]`), a destructuring or a whole-object use such as `JSON.stringify(flow_env)` is not seen, and its result is stored in clear.
  - Which entries are secret is looked up once per flow transition, at the first transform that needs it. A transform whose text does not contain `flow_env` is evaluated as before.
  - **Observation points** ([JE-V3](#je-v3)). Steps 1 and 3 change the recorded arguments (O2). What the script receives (O4) then follows the leaf step's resolution, not the env's:
    - **A kept reference is resolved at the leaf, at each attempt** ([JE-41](#je-41), [JE-V2](#je-v2)), so a variable changed after the flow's transition and before the step runs is read with its new value.
    - **The leaf's substitution is terminal** ([JE-42](#je-42)): a variable's value is not walked again. With `S` = `"$var:u/test/v"` and `u/test/v` holding the text `$var:u/test/q`, the exact read `flow_env.S` stores `"$var:u/test/v"`, and the script receives the text `$var:u/test/q`. Before 1.855.0 the stored argument was the env's resolved `"$var:u/test/q"`, which the leaf resolved into `u/test/q`'s value; a computed read of a non-secret entry still behaves that way (JE-38/i).
    - So O4 is the value the old path gave only when the entry's value holds no reference of its own and does not change before the step runs, as in JE-38/a–h.
- **Evidence:** at v1.862.0, `backend/windmill-worker/src/worker_flow.rs:3165-3231` (source, inheritance, resolution on each handling, its failure and the cache), `:532-588` and `:2722-2872` (the predicates' gate, cache and ancestor walk), `:2931-3045` (secret entries, the root job's key and the test on the text), `:3052-3141` (the input transforms), `:4508-4521`, `:4760-4766` and `:4819-4824` (the callers: only a `flow` module counts as a subflow, and a collapsed body never does); `backend/windmill-jseval/src/lib.rs:131-177` (the exact read); inheritance parity test `backend/tests/flow_engine_parity.rs:2665`. At v1.767.0 every input transform was evaluated with the resolved env (`worker_flow.rs:2712-2771 @ v1.767.0`).
- **Conformance:** [JE-38/a–i](conformance.md#je-38)
- **Settled:** re-checked in the source at `v1.862.0` and recorded on CE `v1.862.0`: input transforms no longer store resolved `flow_env` entries. The rest of the finding is re-verified at v1.862.0.
  - An exact read stores the entry as written (into a subflow, a secret entry only), and a computed value that reads a secret entry is stored encrypted. Windmill 1.855.0 made the change ("keep secret values out of stored step inputs from flow_env").
  - CE v1.862.0 recorded `"$var:f/wl_je_providers/v"` as step `b`'s argument in run `je38-ab` of `conformance/flows/je/providers`, where [JE-38/b](conformance.md#je-38) expected the resolved value; the step's result is still the variable's value.
  - [JE-38/e–i](conformance.md#je-38) cover the new rules (fixture `conformance/flows/je/je-38-env-refs`, oracle run 42605323019; [JE-38/i](conformance.md#je-38), oracle run 42617890793). The encrypted arguments are masked in the recordings, since they change from run to run; the run's raw captures show each as `$encrypted:` followed by base64.
  - A kept reference is resolved by the leaf step, at each attempt and terminally (`backend/windmill-worker/src/worker_flow.rs:3097-3112 @ v1.862.0` keeps the entry; `backend/windmill-worker/src/common.rs:302-312 @ v1.862.0` returns a variable's value without walking it again). So an entry whose variable holds a reference reaches the script differently from before 1.855.0, and [JE-38/i](conformance.md#je-38) records the chained reference.

<a id="je-39"></a>
### JE-39 · Names that do not exist

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:** these names are **not** defined in any flow expression, so referencing them throws a `ReferenceError`: `env`, `process`, `iter` (use `flow_input.iter`), `WM_WORKSPACE`, `WM_JOB_ID` and every other `WM_*` name except `WM_SCHEDULED_FOR` in flow `skip_expr` ([JE-33](#je-33)), `wmill`, `step_id`, `job_id`. `all_iters` exists only in `stop_after_if` ([JE-26](#je-26)).
- **Evidence:** the context maps of [JE-22](#je-22); installed scope `backend/windmill-jseval/src/lib.rs:455-552`; the only extra global `backend/windmill-worker/src/worker_flow.rs:3289-3293`.
- **Conformance:** [JE-39/a](conformance.md#je-39)

## E. Static values and `$` references

<a id="je-40"></a>
### JE-40 · Static values are copied verbatim, with no templating

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only, except a template's `results` reads (re-checked at v1.862.0)

- **Rule:**
  - A `type: static` transform value is copied verbatim. **The backend has no template interpolation of static strings:** `${…}` in a static string is literal text.
  - The UI's "template" editing of a string input stores the input as `type: javascript` with a backtick template-literal expression, such as `` `Hello ${flow_input.name}` ``. When it reloads, the UI shows an expression that starts with a backtick as a static template.
  - Templates are therefore ordinary JavaScript expressions ([JE-10](#je-10) to [JE-21](#je-21)): a `results` read inside `${}` is found and prefetched like any other ([JE-12](#je-12)).
  - A static string holding a `$var:`/`$res:` reference is recorded as written (O2) and resolved only at O3 ([JE-41](#je-41)).
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:2745-2748`; UI behaviour `frontend/src/lib/components/InputTransformForm.svelte:186-198`, `:203-215`, `:273-275`; test `backend/windmill-jseval/src/lib.rs:1371-1388`.
- **Conformance:** [JE-40/a, JE-40/b](conformance.md#je-40)
- **Settled:** re-checked at `v1.862.0`: a read inside `${}` is prefetched, since [JE-12](#je-12) no longer rewrites reads; at v1.767.0 templates got the `results` rewrite. The rest of the finding is verified at v1.767.0 only.

<a id="je-41"></a>
### JE-41 · `$var:`, `$res:` and related strings are resolved per leaf step, at argument-build time

**Scope:** core (resolution point); later (`$jsonvar:`, `$encrypted:`) · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - **Where:** strings that reference variables and resources are **not** resolved by the expression evaluator or by flow transforms. They are resolved when a **leaf step job** (a script) builds its arguments, just before it runs.
  - **What:** every top-level argument of that job, wherever it came from: a static transform, an expression result (an expression returning `"$var:u/x/y"` is resolved too), or a `flow_input` value passed through.
  - **Since `v1.901.0`** (not at the pin), a computed argument that holds a reference neither written in its expression nor passed as flow input fails before it is resolved ([JE-53](#je-53)).
  - **What expressions see:** the **unresolved** strings. For example, `flow_input.db` is the literal `"$res:f/x/db"`. The one exception is `flow_env` ([JE-38](#je-38)). Since v1.855.0 an input transform that reads a `flow_env` entry exactly stores the entry as written, so its markers reach the leaf step too (JE-38, re-checked at v1.862.0).
  - **Not resolved on the way:** a loop module's iterator values, branch predicates, and subflow inputs at the subflow boundary. Each is resolved later, in whichever leaf step finally receives it.
  - **Recorded arguments keep the markers.** Resolution writes a separate, per-attempt map or arguments file (O3) and never updates the job's stored arguments (O2) ([JE-V3](#je-v3)). A retry resolves the markers again ([JE-V2](#je-v2)).
  - **No `$secret:` prefix exists.** The recognised markers are `$var:`, `$jsonvar:`, `$res:` and `$encrypted:` ([JE-42](#je-42)).
- **Evidence:** `backend/windmill-worker/src/common.rs:80-89`, `:121-150`, `:162-210`; `backend/windmill-worker/src/worker_flow.rs:4269-4283`, `:4403-4436`; expression scope: the [JE-22](#je-22) sources.
- **Conformance:** [JE-41/a–c](conformance.md#je-41)

<a id="je-v3"></a>
### JE-V3 · Recorded arguments and resolved arguments are distinct observation points

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - The job API's arguments are the arguments stored **before** leaf interpolation. Resolution produces a separate map or arguments file and does not update the job's arguments row.
  - A fixture therefore cannot both observe "the received argument" through the job API and expect `$var:`/`$res:` replacement. Fixtures name their observation point: evaluator output (O1), recorded args (O2), resolved args (O3), script observation (O4), or flow and job outcome (O5); see [Conventions](#conventions).
  - Later observation points can still carry a computed consequence of a pre-database value ([JE-16](#je-16)), so a case at O2 to O5 that depends on a memory or database read says which read it uses.
- **Evidence:** `backend/windmill-worker/src/worker_flow.rs:4269-4283`, `:4403-4436`; `backend/windmill-worker/src/common.rs:80-89`, `:121-150`, `:174-210`.
- **Conformance:** [JE-V3/a](conformance.md#je-v3)

<a id="je-42"></a>
### JE-42 · The resolution rules

**Scope:** core (`$var:`/`$res:` with nesting); later (other rules, depth guard) · **Confidence:** high (oracle-observed, serde's positions and the `$encrypted:` texts included) · **Status:** confirmed; drafted (the `CUSTOM_INSTANCE_DB/` note; the object texts added 2026-10-30) · verified at v1.767.0 only, except the `$encrypted:` details and the `$jsonvar:` location (re-checked at v1.862.0)

- **Rule:**
  1. **Pre-check per argument.** A top-level argument is examined only if its JSON text contains `$var:`, `$jsonvar:`, `$res:` or `$encrypted:` *anywhere*. Arguments without any marker pass through untouched.
  2. **Walk.** The argument is parsed and walked. Only a string that **starts with** a marker is replaced; `"x $var:a"` stays as it is.
     - `$var:<path>`: the variable's value as a JSON string.
     - `$jsonvar:<path>`: the variable's value parsed as JSON. On failure: `Failed to parse $jsonvar value as JSON: …`.
       - **Position in serde's messages** (drafted). The parser's message ends `at line L column C`. `L` is 1 plus the number of line feeds before the point where the parser stopped. `C` counts **bytes**, not characters, from the start of that line up to and including the byte it stopped at; at the end of the text that is the last byte, and `C` is 0 when nothing precedes the end on that line (an empty variable gives `EOF while parsing a value at line 1 column 0`; a text ending in a line feed, `line 2 column 0`). A line feed the parser stops at counts as the start of the next line, at column 0: a raw line feed inside a string (the text `"a`, a line feed, `b"`) gives `control character (\u0000-\u001F) found while parsing a string at line 2 column 0`. A carriage return is an ordinary byte (the same string with CRLF stops at the CR, `line 1 column 3`). Checked against serde_json 1.0.151: `hello` gives `expected value at line 1 column 1`; `{"n": 1e400}` gives `number out of range at line 1 column 11` (the number's last digit) and `{"é": 1e400}` column 12, `é` being two bytes; `{"s": "\ud83d"}` gives `unexpected end of hex escape at line 1 column 14` (the byte after the escape); `{"a":1} x` gives `trailing characters at line 1 column 9`; `[1,2` gives `EOF while parsing a list at line 1 column 4`, `[` gives `EOF while parsing a list at line 1 column 1` and `[1,` gives `EOF while parsing a value at line 1 column 3`; for objects, `{` gives `EOF while parsing an object at line 1 column 1`, `{"a"` `EOF while parsing an object at line 1 column 4`, `{"a":` `EOF while parsing a value at line 1 column 5`, `{"a":1` `EOF while parsing an object at line 1 column 6`, `{"a":1,` `EOF while parsing a value at line 1 column 7` (after the comma a key is due, and the end of text there is reported as a missing value), `{"a":1,}` `trailing comma at line 1 column 8` and `{"a":1,x` `key must be a string at line 1 column 8` (the EOF message says `a list` or `an object` for an unclosed container, and `a value` where a value or key was due; a cut-short key gives `EOF while parsing a string`); and in a pretty-printed text whose third line is `  "b": 1e400`, `number out of range at line 3 column 12`. The same message and position appear wherever Windmill's backend parses JSON text with this library, for example in the server's interpolation ([WA-12](client-api.md#wa-12)) and in `$encrypted:` below.
     - `$res:<path>`: the resource's interpolated JSON value. The path must have at least 2 `/`-separated segments (`CUSTOM_INSTANCE_DB/…` excepted, an exception that never changes the outcome: see the revision of 2026-10-29); otherwise ``Argument `<name>` is an invalid resource path: <path>``.
     - `$encrypted:<blob>`: a decrypted value. This marker is internal.
       - **Details** (drafted). The blob is standard padded base64 of ciphertext under a key built from the workspace key (with the instance's `SECRET_SALT` appended when it is set) **and the id of the step's root job**. Two formats decrypt under that key material: AES-256-GCM (a 4-byte magic, a nonce, the sealed text and its tag), which Windmill writes once every live worker can read it, and the older AES-256-CBC, which it still reads. Only a value Windmill encrypted for that same root job decrypts (an app's password input is one producer); a hand-written `$encrypted:` value, or a secret variable's stored ciphertext, does not. The decrypted text must be JSON and is substituted parsed. A failure fails the step with an internal error, stored in the execution envelope of [FX-51](execution.md#fx-51) rule 5 (`execution error:\n` then the text):
         - `Internal: Could not decrypt value. The value may have been encrypted with a different key. @<loc>` whenever the blob does not decrypt, whatever the cause: it is not standard padded base64, it is not ciphertext under that key in either format, or the decrypted bytes are not UTF-8. `$encrypted:abcd` (base64 of 3 bytes), `$encrypted:secret` (unpadded) and `$encrypted:not!base64` all give this text;
         - `Internal: Failed to decrypt '$encrypted:' value: <serde message> @<loc>` when the decrypted text is not JSON.

         `<loc>` is one location suffix; at the pin it is `@variables.rs:519:9` for the first message and `@common.rs:366:29` for the second. The decrypted text, and the string inside it, are registered for log masking. An agent worker, which reaches the server over HTTP instead of the database, cannot decrypt, and fails with the `ExecutionErr` text `` `<name>` is an `$encrypted:` value, which an agent worker cannot decrypt: pass the secret as a `$var:` reference (in a flow, a static input or an exact `flow_env.<key>` read) and build the value inside the script ``, where `<name>` is the argument.
     - **Any other string starting with `$`,** within an argument that passed the pre-check: a lookup by name among the job's reserved variables (`WM_WORKSPACE`, `WM_JOB_ID` and others; [languages](languages.md) lists them). An unknown name is left as is. The same `$WM_JOB_ID` string in an argument *without* any marker is not replaced.
  3. **Depth limits.**
     - Arrays are walked only at nesting depth ≤ 2 (the top-level value is depth 0) and only when they have ≤ 1000 items. Deeper or larger arrays pass through unresolved.
     - **Any** value reached at depth 50 or more, of any type, fails the step; the check happens before the value's type is looked at. The message is ``Maximum resource/variable interpolation depth (50) exceeded for `<name>`; this usually indicates a circular `$res:` or `$var:` reference``. Since arrays beyond depth 2 are never walked, in practice the guard is reached only through nested objects.
  4. **Errors fail the step.** ``Variable <path> not found for `<name>`: <cause>`` and ``Resource <path> not found for `<name>`: <cause>`` are "not found" errors. `<name>` is the innermost object key, or the argument name at the top level.
  5. **Since `v1.901.0`** (not at the pin), a computed argument can fail before these rules run, when it holds a reference that its expression does not write and the flow's input does not hold ([JE-53](#je-53)). Its references are those of JE-53, which counts arrays at any depth.

  Resolved values are observed at O3.
- **Evidence:** `backend/windmill-worker/src/common.rs:162-210`, `:260-399` (depth guard `:273-280`); tests `:2275-2345`. Serde's positions: `serde_json` 1.0.151 (`backend/Cargo.lock:11151-11154`) `src/read.rs:421-430` (line and byte column of an index), `:573-581` (the position of the byte read last, or of the byte looked at). `$encrypted:`: `backend/windmill-worker/src/common.rs:320-358` (the key with the root job id, the parse, the masks, the HTTP refusal); `backend/windmill-common/src/variables.rs:150-161` (the key: workspace key, salt, suffix), `:263-271` (the decryption error texts); magic-crypt 3.1.13 (`backend/Cargo.lock:7284-7287`) `src/traits.rs:75-90` (base64 first, then decryption, then UTF-8), `src/errors.rs:50-61` (each cause's own message); base64 0.21.7 `src/engine/general_purpose/mod.rs:257-264`, `:332`, `:347` (canonical padding required), `src/decode.rs:30-41` (the messages); block-modes 0.8.1 `src/traits.rs:68-75` and block-padding 0.2.1 `src/lib.rs:167-182` (a length that is not a whole number of blocks, or bad padding, is the one decryption error). `CUSTOM_INSTANCE_DB/`: `backend/windmill-worker/src/common.rs:305`. `$encrypted:` at v1.862.0: `backend/windmill-worker/src/common.rs:340-378 @ v1.862.0` (the key with the root job id `:345-351`, the parse and its text `:365-369`, the masks `:353-364`, the agent-worker refusal `:372-376`); `backend/windmill-common/src/variables.rs:369-386 @ v1.862.0` (the key: workspace key, salt, suffix), `:511-521` (one text for every failure, the cause only logged); `backend/windmill-common/src/workspace_crypt.rs:9-18 @ v1.862.0` (the two formats), `:155-160` (standard base64, then decryption, then UTF-8), `:186-195` (the GCM format first, then CBC), `:217-235` (the GCM format's checks).
- **Conformance:** [JE-42/a–k](conformance.md#je-42)
- **Settled:** read from the source at `v1.767.0`: the `$encrypted:` key, its failure texts and the position rule of serde's messages.
  - windmill-lite had chosen its own texts for `$encrypted:` and for ciphertext, and had read serde's positions into messages where the recorded case [FX-51/c](conformance.md#fx-51) showed none.
  - The `CUSTOM_INSTANCE_DB/` exception of the `$res:` path check changes nothing: a path with that prefix always contains a `/`. What the server does with such a path is [WA-12](client-api.md#wa-12)'s. The `$res:` rule cites this source check for its prefix exception.
- **Settled:** [JE-42/i](conformance.md#je-42) and [JE-42/j](conformance.md#je-42) are recorded on the oracle on CE `v1.767.0` as predicted ([Q-JE-17](#q-je-17), answered; fixture `conformance/flows/je/je-20-providers`, oracle run 40994947681). The locations are ` @common.rs:299:17` for `$jsonvar:`, and ` @variables.rs:265:45` and ` @variables.rs:269:14` for `$encrypted:`; the CRLF variant gives the same position.
- **Settled:** read from the source at `v1.767.0` and checked by running serde_json 1.0.151 (`backend/Cargo.lock`): for an object that ends after a comma (`{"a":1,`), serde reports `EOF while parsing a value at line 1 column 7` ([JE-42/k](conformance.md#je-42)).
  - After a comma inside an object the parser looks for a key, and the end of text there is reported as a missing value, not an unclosed object (serde_json `src/de.rs:1990-2018`, the object member loop).
  - windmill-lite's OpenFlow parser and platform JSON parser had to choose this text themselves.
  - Where Windmill meets such text: a `$jsonvar:` value, interpolated JSON on the server, and a request body, which the web framework refuses with 400 `Failed to parse the request body as JSON: <message>` ([WA-42](client-api.md#wa-42)) before any flow decoding ([OF-2](openflow.md#of-2)).
- **Settled:** re-checked at `v1.862.0` for the `$encrypted:` details, and recorded on CE `v1.862.0`: their failure texts changed. The rest of the finding is not re-checked.
  - Since Windmill 1.829.0 every decryption failure gives the one text `Could not decrypt value. The value may have been encrypted with a different key.`, so the base64 decoder's messages (`Invalid padding`, `Invalid byte <b>, offset <i>.` and the others) and the UTF-8 messages no longer reach the step; the cause is only logged.
  - Its location is `@variables.rs:519:9` (it was `@variables.rs:265:45`, and `@variables.rs:269:14` for the decoder and UTF-8 messages). Since 1.831.0 values are written as AES-256-GCM, and CBC values are still read; the key material is unchanged.
  - The JSON parse error now reads `@common.rs:366:29` (`@common.rs:346:29`), and an agent worker's refusal is the `ExecutionErr` above (it was `Not found: Http connection not supported`).
  - The `$jsonvar:` parse error is raised at `backend/windmill-worker/src/common.rs:319 @ v1.862.0` and reads `@common.rs:319:17` (`@common.rs:299:17`).
  - CE v1.862.0 recorded [JE-42/i](conformance.md#je-42) and [JE-42/j](conformance.md#je-42) (fixture `conformance/flows/je/je-20-providers`): `i1` to `i5` with the new `$jsonvar:` location, and `j1`, `j2` and `j3` all with the one decryption text.

<a id="je-43"></a>
### JE-43 · Secrets, and where a host secret layer could plug in

**Scope:** later · **Confidence:** high · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - Windmill has no `$secret:` marker. Secrets are variables marked secret, read through `$var:` or `variable()`.
  - Secret variables register their values for log masking when they are read; `$encrypted:` values register masks too. Masking is best effort for each log transport: it is not a guarantee that every secret is masked everywhere.
- **Evidence:** `backend/windmill-worker/src/common.rs:162-164`, `:320-355` (where `$encrypted:` registers log masks); `backend/windmill-store/src/variables.rs:1476-1482`, `:1539`.
- **Conformance:** none (the extension point below is not Windmill behaviour).
- **Design note (not Windmill behaviour):** a windmill-lite host secret resolver would need to cover the leaf-step argument resolution of [JE-41](#je-41) and [JE-42](#je-42) (including the pre-check), `variable()` and `resource()` inside expressions ([JE-20](#je-20)), and `flow_env` resolution ([JE-38](#je-38)). A new prefix would be a windmill-lite extension and must not change how the existing markers behave.

<a id="je-53"></a>
### JE-53 · Since `v1.901.0`, a computed argument may hold only a written or input reference

**Scope:** later · **Confidence:** high (oracle-observed on CE `v1.917.0`) · **Status:** confirmed · not at the pin: Windmill `v1.901.0` and later, measured on CE `v1.917.0`

- **Version.** The pinned `v1.862.0` has no such rule: it resolves every reference that reaches a leaf step ([JE-41](#je-41)). The release notes of `v1.901.0` announce the rule as "resolve only written or input references in values computed during a flow run", and CE `v1.917.0` shows it. windmill-lite follows it only when a host turns it on ([D27](../design/0001-equivalence-contract.md#5-named-deviations)).
- **Rule:**
  - **What is checked.** Every value that an expression computes and that becomes a job's arguments:
    - an input transform of a `script`, `rawscript` or `flow` step, in a loop or branch body too, and of the failure module;
    - a for loop's `iterator`.
  - **What is not checked:**
    - static inputs, at any depth;
    - expressions whose value never becomes arguments: branch predicates, `skip_if`, `stop_after_if`, `sleep`, `timeout` and the flow's result. For `sleep` this is windmill-lite's reading: the observed sleep read `results`, which a sleep's scope lacks, and failed before it saw a reference;
    - an `identity` step, which passes its input on: the step that reads it is checked;
    - an input transform that reads a `flow_env` entry exactly, where [JE-38](#je-38) stores the entry unresolved: at any step, but into a subflow called by path only for a secret entry.
  - **Unmeasured.** An exact read of a non-secret entry into a subflow called by path stores the entry's resolved value (JE-38, step 2). windmill-lite checks that value, so an entry that resolves to a reference is refused. No observation covers it; `TestRefuseComputedReferencesEnvIntoSubflow` in `internal/engine` tests windmill-lite's choice.
  - **References.** A string value, at any depth of the computed value (object members' values and array items, never keys), that starts with `$res:`, `$var:`, `$jsonvar:`, `$encrypted:` or `$WM_`. Whatever follows the marker counts: `$res:` alone, `$res:x`, a missing resource, a path with `..`, a trailing newline, `$WM_NOPE`. Arrays count at any depth, deeper than [JE-42](#je-42)'s walk.
  - **Not references:** a marker inside a longer string (`"x $res:…"`, `"db=$res:…"`, a leading space), a reference inside a JSON-encoded string, an object key, `$RES:…`, `$wm_flow_path`, `$NAME`, `$` and `$res`.
  - **Two exceptions.** A reference passes when the expression's text writes it ([JE-54](#je-54)), or when it equals a string value anywhere in the current flow's input:
    - in a loop body the input includes `iter`, so the iteration's value passes;
    - a step result or a `JSON.parse` that equals an input string passes too;
    - `flow_env` values are not input: a step result equal to a `flow_env` entry is refused;
    - not enough: the reference as an input key, inside a longer input string or a JSON string, a sibling path or a folder prefix in the input, or a value sliced, trimmed or built from input.
  - **Subflows.** Each flow is checked against its own input. A static reference given to a subflow step reaches the child's `flow_input`, and passes there and in a grandchild. A reference in the parent's input does not help a child that computes it, and a computed reference given to a subflow step is refused at that step, so the child never starts.
  - **The refusal.** The step's job is created and fails before its script starts, with the stored arguments `{}`. Its result is `{"error":{"name":"ExecutionErr","message":"<text>"}}`, with no `step_id` and no location. `<text>` is ``Step `<id>`, input `<name>`: the expression produced `<ref>`, which is neither written in the expression nor passed as a flow input. References built at runtime are not resolved. Write it literally (at least up to its folder or user, as in `$res:f/folder/${...}`), pass it as a flow input, or <ending>``.
  - **The ending** names what to use instead, `<path>` being the reference without its marker:
    - `$res:`: ``fetch it in the script with `getResource("<path>")` (TypeScript) or `wmill.get_resource("<path>")` (Python).``;
    - `$var:` and `$jsonvar:`: the same with `getVariable` and `wmill.get_variable`;
    - `$WM_<NAME>`: ``read the `WM_<NAME>` environment variable in the script.``;
    - `$encrypted:`: `pass the original value through unchanged.`
  - **Several references.** With several bad inputs, one is named, and which one varies, as with [JE-23](#je-23)'s order.
  - **windmill-lite's choice** ([JE-53/s](conformance.md#je-53)), not observed: within one value, the first refused string in the value's text is named. The rule runs right after evaluation, before the iterator's array check and the storage checks of the arguments ([FX-48](execution.md#fx-48)).
  - **A collapsed loop body** ([JE-36](#je-36)) gives the text the prefix `could not transform input using an expr: ` and names the loop's id, as a failed transform there does.
  - **A refused iterator** fails as a throwing iterator does ([JE-30](#je-30), [JE-35](#je-35)), with the text ``Step `<loop id>`, iterator: …``. At a later transition the flow fails with the chaining `InternalError`; at the root's first module the loop step fails with `Anyhow` and `Error: <text>` plus a location, and the failure module runs.

**Handling.** A refused step fails like a step whose transform throws ([JE-23](#je-23), [FX-14](execution.md#fx-14)):

| Setting | What happens |
|---|---|
| none | the flow fails with the refusal |
| `retry`, constant or exponential | a retry runs the script with the stored `{}` ([JE-V2](#je-v2)), so its parameter is missing. A `flow` step whose own input was refused starts the subflow with an empty input on the retry. When a step inside the child is refused instead, the retry runs the child again, the step is refused again, and the flow fails |
| `retry` with `retry_if` false | no retry; the flow fails |
| `continue_on_error` | the next step gets the refusal as the step's result, and the flow goes on |
| `stop_after_if` | not evaluated on the failed step. Without `continue_on_error` the flow fails, `skip_if_stopped` or not; with it the flow goes on |
| failure module | runs, with the refusal as `error` and `previous_result`; its own inputs are checked, so an `error.message` that is a reference refuses it, unless the flow's input holds that reference |
| `skip_failures` in a loop body | the iteration's result is the refusal, and the loop goes on |
| `skip_failure` of a `branchall` branch | the branch's result is the refusal, and the other branches run |
| a refused iterator | `continue_on_error`, `skip_failures`, `retry` and a failure module on a later step do not catch it |
| a `whileloopflow` with `skip_failures` whose `stop_after_if` is on the refused step | **the loop never stops**: the condition is never evaluated. At `v1.862.0` the same loop stopped after one iteration. Without `skip_failures` the loop fails at its first iteration |

- **Evidence:** observed on unmodified CE `v1.917.0` images and compared with CE `v1.862.0`. The recordings of the fixtures `conformance/flows/je/je-53-values`, `je-53-inputs`, `je-53-sites`, `je-53-handling` and `je-53-sealed` (session `windmill_1917`, [OR-1](oracle.md#or-1)) hold every case but [JE-53/q](conformance.md#je-53), which a measurement observed: canceled after 12 s, the loop had run five iterations. Release notes of Windmill `v1.901.0`.
- **Conformance:** [JE-53/a–s](conformance.md#je-53)

<a id="je-54"></a>
### JE-54 · When a reference counts as written in the expression

**Scope:** later · **Confidence:** high (oracle-observed on CE `v1.917.0`) · **Status:** confirmed · not at the pin: Windmill `v1.901.0` and later, measured on CE `v1.917.0`

- **Rule:** the first exception of [JE-53](#je-53) reads the expression's text as written, not its value.
  - **A whole reference.** A quote character (`"`, `'` or a backtick) immediately followed by the whole reference covers it, wherever it stands: used or unused, as an object key, in a statement, or inside a comment.
  - **A folder or user prefix.** For `$res:`, `$var:` and `$jsonvar:`, a quote followed by the marker and the path's first two segments with the trailing slash covers every reference of **that marker** below them. `"$res:f/wl_refs/"` covers `$res:f/wl_refs/r`, so `` `$res:f/wl_refs/${name}` `` passes, and so does `"$res:u/admin/" + name`.
  - **Whole only.** `$encrypted:` and `$WM_` references are covered only whole: `"$encrypted:ab"` does not cover `$encrypted:abcd`, and `"$WM_"` covers nothing.
- **Not enough:**
  - an unquoted mention in a comment; a `\u0024` escape; a regular-expression literal;
  - text after `${…}` in a template literal (`` `${1}$res:…` ``), or a literal that starts with other text (`"x $res:f/wl_refs/"`);
  - too short a prefix: `$res:` alone, `$res:f/`, `$res:u/`, a folder without its trailing slash (`"$res:f/wl_refs" + "/r"`), a partial folder name, or the marker split across literals (`"$re" + "s:…"`);
  - another folder that shares a prefix (`$res:f/wl_refs2/`), or another marker (`"$var:f/x/"` does not cover `$jsonvar:f/x/…`);
  - a literal in another input of the same step, in that step's static input, or in another step.
- **Evidence:** observed on unmodified CE `v1.917.0` images; the recordings of the fixture `conformance/flows/je/je-54-written` (session `windmill_1917`, [OR-1](oracle.md#or-1)). Release notes of Windmill `v1.901.0`.
- **Conformance:** [JE-54/a–i](conformance.md#je-54)
- **Not observed:** what an escaped quote, a quote inside a literal that starts with other text, or a first path segment other than `f` and `u` do. [JE-54/i](conformance.md#je-54) states windmill-lite's choices for them.

## F. JSON at the database boundary

<a id="je-44"></a>
### JE-44 · Which reads go through `jsonb`

**Scope:** core · **Confidence:** medium (its cases oracle-observed) · **Status:** confirmed; drafted (the 2026-10-28 additions for design request 8, except the rows batch E3e recorded; the identity row of 2026-10-29; the decode failure of SC4) · verified at v1.767.0 only

- **Rule:**
  - **What `jsonb` does.** Windmill stores job arguments and job results in Postgres `jsonb` columns, which normalise them:
    - **object keys are reordered**: shorter keys first, then bytewise ([Q-JE-9](#q-je-9));
    - duplicate keys collapse, and the last one wins;
    - whitespace is normalised;
    - numbers keep their exact value but **not their spelling**: exponents are expanded (`1e3` becomes `1000`), while plain decimals keep their digits, including trailing zeros (`1.50`).
  - **Reads that go through the database:**
    - `results.<id>` for steps other than the previous one ([JE-18](#je-18) rules 2 and 3, and [JE-9](#je-9));
    - **any** qualifying [JE-9](#je-9) path, even for the previous step ([JE-V6](#je-v6));
    - P after a loop or `branchall` module;
    - the re-fetch fallback for P ([JE-36](#je-36));
    - the nested values of `flow_input`, because arguments are loaded from the job row;
    - P after an identity job (an `identity` module, a step that `skip_if` skipped, a mocked step): the job's result is its own `previous_result` argument as read back from the job row, though it then reaches the next step in memory.
  - **Reads that do not:**
    - P after an ordinary step, which is raw text held in memory;
    - `results.<previous id>` through the whole-result spellings of [JE-8](#je-8) or rule 1 of [JE-18](#je-18), which return P.
  - **Top-level key order** of `flow_input` and of a script's arguments is unstable ([JE-16](#je-16)); fixtures must not depend on it.
  - As a result, `Object.keys(previous_result)` and `Object.keys(results.<same step>)` can differ in order.
  - **The text a shortcut returns.** [JE-6](#je-6) to [JE-9](#je-9) hand their value on as text, without the engine, so its exact spelling is observable wherever a site quotes it (the `Value was:` of [JE-29](#je-29)) and wherever it becomes a step's arguments. That text depends on how the value reached the worker:

    | Value | Text |
    |---|---|
    | P after an ordinary step whose job completed in this transition | the producer's text, as the job returned it ([JE-8](#je-8), oracle-observed) |
    | a member of `flow_input` ([JE-7](#je-7)) | PostgreSQL's printed form of the stored `jsonb`: `": "` after each key and `", "` between members and items, keys in `jsonb` order, numbers in `numeric`'s spelling (oracle-observed for an object member, at the first module and after one, JE-44/d) |
    | P at the first module of a flow or body, and in the preprocessor | a compact object the worker writes from the flow arguments: no spaces at the top level, top-level keys in an unstable order ([JE-16](#je-16)), each member value in `jsonb`'s printed form as in the row above |
    | P after a loop or `branchall` | a compact array the worker writes after decoding each child's stored result: no spaces at any level, object keys in `jsonb` order (the decoder keeps insertion order), and numbers re-printed by the backend's JSON library. An integer that fits in 64 bits stays exact; any other number becomes the nearest double in its shortest form, so a stored `1.50` reads `1.5` ([FX-42](execution.md#fx-42) rule 2 gives the spelling, decimal or exponent). The compact text and the `jsonb` key order are oracle-observed (JE-44/e); the re-printed numbers are source-traced. A child result the decoder refuses (a number beyond a double, nesting past its depth limit) gives no text: a flow whose children are its own leaf jobs (a collapsed loop body) fails at once with `InternalErr`, and a flow whose children are child flows is left running until the zombie-flow monitor cancels it ([FX-42](execution.md#fx-42) rule 9; drafted) |
    | P after an identity job: an `identity` module, a step that `skip_if` skipped, a mocked step ([JE-23](#je-23)) | `jsonb`'s printed form of the value passed on (P, or the mock's `return_value`). The worker pushes the identity job with the arguments `{"previous_result": <that text>}`, the job row stores them as `jsonb`, the job is pulled with its arguments decoded member by member from that row, as for a flow input, and its result is the `previous_result` member's text as decoded. That text then travels in memory, so the next step sees it, not the producer's text (source-traced) |
    | P read back from storage: the re-fetch fallback ([JE-36](#je-36)), after a suspend or a restart from a step, and when a retry re-evaluates its predicates | that one job's stored result in `jsonb`'s printed form |
    | a [JE-9](#je-9) lookup | `jsonb`'s printed form (oracle-observed, the discriminator of [JE-8](#je-8)) |
    | P after an empty chosen branch | the JSON string `"{}"` ([OR-25](oracle.md#or-25)) |

    A static or JavaScript transform that passes one of these values on stores it as the step's arguments, where `jsonb` normalises it again, so the difference shows only where a text is quoted or compared before storage.
- **Evidence:** column types `backend/migrations/20220123221903_first.up.sql:130`, `:161-162`, `backend/migrations/20250201124431_v2_job.up.sql:31`; in-memory passing of the last result `backend/windmill-worker/src/worker_flow.rs:1477-1488`, `:2086-2099`; `backend/windmill-jseval/src/lib.rs:805-817`; `backend/windmill-worker/src/js_eval.rs:54-72`; [PostgreSQL JSON types](https://www.postgresql.org/docs/current/datatype-json.html) ("jsonb does not preserve white space, does not preserve the order of object keys, and does not keep duplicate object keys").
- **Conformance:** [JE-44/a–f](conformance.md#je-44)
- **Evidence (the text a shortcut returns):** the flow input decoded per member from `v2_job.args` `backend/windmill-queue/src/jobs.rs:2754-2758`, `:3231-3241`, and used as is `backend/windmill-worker/src/worker_flow.rs:3186-3194`; P at the first module `:3324-3331`, `:3779-3783` (the arguments written out again); P after a loop or `branchall` `:2299-2326` (each child's result decoded as a JSON value and the array written out again), used at `:1477-1488`, `:371`, `:695`; P read back from storage `:3333-3346`, `:3769-3792`, `:6234-6264` (one job's result decoded as raw text); the backend's JSON library with `preserve_order` and without `arbitrary_precision` `backend/Cargo.toml:435`. PostgreSQL prints `jsonb` with a space after `:` and `,` in its text output, which is also what its binary form carries after the version byte (outside Windmill; the spaced text is oracle-observed through JE-9). P after an identity job: the arguments built `backend/windmill-worker/src/worker_flow.rs:3874-3889` (a mock), `:3918-3926` (P written into `{"previous_result": …}` and read back as raw member texts), the identity payload pushed `:5106-5141`; the job pulled with its arguments decoded per member from `v2_job.args` `backend/windmill-queue/src/jobs.rs:2754-2758`, `:3231-3241` (a job handed to the same worker is still pulled by id, `:7271-7276`); its result is that member's text `backend/windmill-worker/src/worker.rs:4032-4038`, forwarded raw to the next transition `backend/windmill-worker/src/result_processor.rs:1490-1531`. Recorded: runs `fi_first`, `fi_later` and `loop_prev` of `conformance/flows/je/shortcut-texts` (oracle run 40794872025).
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 8](../design/README.md#requests-to-the-semantics-team): the table of returned texts.
  - windmill-lite's textual pipeline read every value from storage as the compact stored text. That reading is **corrected**: a `flow_input` member and a `previous_result` read back from storage are spaced, and a `previous_result` after a loop or `branchall` is compact but has its numbers re-printed.
  - Only the producer's text and the compact top level at the first module agree with that reading. When this was checked, windmill-lite's tests pinned these texts, so they had to change.
- **Settled:** recorded on the oracle on CE `v1.767.0` as the table gives it ([JE-44/d](conformance.md#je-44), [JE-44/e](conformance.md#je-44)).
  - `timeout: flow_input.o`, with `o` submitted as `{"b": 1, "a": 2}`, quotes `{"a": 2, "b": 1}`, spaced and in `jsonb` order, both at the first module and after a step.
  - `timeout: results.l` right after a loop whose iteration returns `{"b":1,"a":2}` quotes `[{"a":2,"b":1}]`, compact and in `jsonb` order.
- **Settled:** read from the source at `v1.767.0`: P after an identity job is `jsonb`'s printed form, because the identity job's result is its own argument read back from the job row ([JE-44/f](conformance.md#je-44)). This confirms windmill-lite's later reading ("decoded member by member, as a flow input's are"), and corrects its earlier one, a compact text.
- **Settled:** read from the source at `v1.767.0`, for the design README's [request 13](../design/README.md#requests-to-the-semantics-team): when a child's stored result cannot be decoded, no text is produced. [FX-42](execution.md#fx-42) rule 9 gives the message, the position and the outcome, with cases [FX-42/m and FX-42/n](conformance.md#fx-42).
  - The flow job running the container fails with `InternalErr` only when the container's children are the flow's own leaf jobs (a collapsed body, [FX-42/o](conformance.md#fx-42)).
  - With child flows, nothing is completed with the error, and the monitor ends the waiting flow ([FX-42](execution.md#fx-42) rule 9).
- **Settled:** the loop-aggregate text [Q-JE-13](#q-je-13) asked for is recorded on the oracle on CE `v1.767.0`, as the loop row of the table says (fixture `conformance/flows/execution/fx-42-notation`, run `aggregate`, oracle run 40994947681).
  - Identity iterations ran over the run input `{"items": [{"b": 1.50, "a": 1}]}`, sent as written, so `1.50` reached storage without a JavaScript parse.
  - The aggregate quoted by a `timeout: results.l` parse error read `[{"iter":{"index":0,"value":{"a":1,"b":1.5}},"items":[{"a":1,"b":1.5}]}]`: compact, keys in `jsonb` order, and `1.50` re-printed as `1.5`.
  - Each element is the identity body's whole input, since a child flow's identity returns its flow input ([CF-9](control-flow.md#cf-9)).

<a id="je-v6"></a>
### JE-V6 · The exact spelling, not the module id, decides memory or database

**Scope:** core · **Confidence:** high (oracle-observed) · **Status:** confirmed · verified at v1.767.0 only

- **Rule:** whether an expression reads the in-memory previous result, the database path lookup or the JavaScript proxy depends on its **exact spelling**, tested in the dispatch order JE-6 → JE-7 → JE-8 → JE-9 → QuickJS:
  - **a whole-result spelling** of the previous step ([JE-8](#je-8)'s four forms) returns raw P from memory;
  - **a longer qualifying path,** such as `results.a.n` with `a` the previous step, is not a JE-8 form and goes to the [JE-9](#je-9) **database** lookup;
  - **the same path in parentheses** goes to QuickJS, where the proxy supplies P from memory ([JE-18](#je-18) rule 1) and converts it to JavaScript values ([JE-16](#je-16)).

  "Previous step" alone therefore does not decide the read path in [JE-44](#je-44). This is not a new lookup mechanism.
- **Evidence:** ordered dispatch `backend/windmill-worker/src/js_eval.rs:44-85` (whole-result shortcut `:54-72` before path lookup `:74-79`); path lookup `backend/windmill-jseval/src/lib.rs:184-218`; previous-value proxy `:805-817`.
- **Conformance:** [JE-V6/a, JE-V6/b](conformance.md#je-v6)

## G. Other evaluators and runtimes (boundaries)

<a id="je-45"></a>
### JE-45 · The simple evaluator outside flows

**Scope:** later (standalone-script `retry_if`); out (batch rerun) · **Confidence:** high · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - A second, simpler evaluation mode serves two callers: **standalone-script `retry_if`** (outside flows) and the **batch-rerun** argument remapping in the API.
  - It is synchronous: no rewrites, no `await`, no `results`, no helpers, no `error` variable, no shortcuts. It uses a 32 MiB heap cap with no override, and the 20 s limit with no retry.
  - It evaluates `JSON.stringify((<expr>) ?? null)` with the given globals. For `retry_if` those are `result`, `previous_result` and `flow_input` = the job arguments, under a `Boolean(...)` wrapper.
  - If `retry_if` throws there, the script is **retried anyway**.
- **Evidence:** `backend/windmill-jseval/src/lib.rs:944-995` (timeout `:946-964`); `backend/windmill-queue/src/jobs.rs:1647-1690`; `backend/windmill-api/src/jobs.rs:4549-4560`.
- **Conformance:** none for flows.

<a id="je-46"></a>
### JE-46 · `windmill-runtime-nativets` is not the expression engine

**Scope:** out · **Confidence:** high · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - `backend/windmill-runtime-nativets/` embeds `deno_core` (V8) to run **`nativets` scripts**: the in-worker "native" TypeScript runtime, with its own `windmill-client.js` and fetch support. Its behaviour belongs to [languages](languages.md) ([WR-40](languages.md#wr-40) to [WR-46](languages.md#wr-46)); its stack limit is separate from the expression engine's ([JE-48](#je-48)).
  - Flow expressions never run there. The only overlap is the worker file name `js_eval.rs`, which hosts both the expression entry point ([JE-6](#je-6) to [JE-9](#je-9)) and the `nativets` script entry point.
- **Evidence:** `backend/windmill-runtime-nativets/src/lib.rs:9-13`; `backend/windmill-worker/src/js_eval.rs:110-210`.
- **Conformance:** none.

<a id="je-47"></a>
### JE-47 · JavaScript transforms of AI-agent modules

**Scope:** out · **Confidence:** medium · **Status:** confirmed · verified at v1.767.0 only

- **Rule:**
  - AI-agent modules accept `type: javascript` for their provider and memory configuration, through the same JavaScript transform shape (`ProviderTransform`, `MemoryTransform` in OpenFlow), and are listed as a transform-bearing module kind for their ordinary input transforms.
  - AI-agent tool calls evaluate a tool module's input transforms in a separate context ([JE-22](#je-22), boundary).
  - This is a schema and boundary finding; it does not establish the execution semantics of provider or memory transforms. AI-agent execution is out of scope.
- **Evidence:** `openflow.openapi.yaml:499-512`, `:600-613`; `backend/windmill-worker/src/worker_flow.rs:3930-3933`; `backend/windmill-worker/src/ai/tools.rs:337-368`.
- **Conformance:** none.

## Open questions

None of these blocks a source-derived core rule; they confirm exact text or end-to-end behaviour on a real Windmill v1.767.0. Answered questions keep their numbers, with the date and the evidence of each answer.

<a id="q-je-1"></a>
- **Q-JE-1** · affects [JE-12](#je-12), [JE-21](#je-21), [JE-9](#je-9) · **Re-scoped 2026-10-28.** The oracle recorded the stack text appended after `Error: <message>`, the syntax diagnostic for a rewritten `await` inside a non-async function (`Unexpected identifier 'results'`, JE-12/d) and the non-callable diagnostic of [JE-9/l](conformance.md#je-9) (`not a function`); [JE-21](#je-21) now states them. Still open: the display of a thrown non-Error value, the `Exception generated by quickjs: …` form. **Re-scoped again 2026-10-28:** the source now settles its form per type ([JE-21](#je-21)): `String(Ok("s"))`, `Int(1)`, `Float(1.5)`, `Bool(true)`, `BigInt"BigInt"`, and for objects, arrays, functions and symbols a type name with a memory address that no recording can reproduce. What remains is to record the primitive forms. *Settled by:* an oracle run of [JE-21/b](conformance.md#je-21) as an expression case, with `throw "s"`, `throw 1`, `throw 1.5` and `throw true`; a `throw {}` recorded beside them should match only `Exception generated by quickjs: Object(0x`. *2026-10-29:* a recording batch did not record this (its expression fixtures recorded the shortcut texts and the transform order); still open. *2026-10-29:* the source already gives every form; only the recording remains, requested from a future recording batch. **Answered 2026-10-30**. The oracle recorded [JE-21/b](conformance.md#je-21) (fixture `conformance/flows/je/je-open`, runs `je21b_s`, `je21b_1`, `je21b_15` and `je21b_true`, oracle run 40994947681): `String(Ok("s"))`, `Int(1)`, `Float(1.5)` and `Bool(true)`, as [JE-21](#je-21) gives them, and a thrown object's message is the address form, masked in its own fixture (`conformance/flows/je/je-21-object`). Status: closed.

<a id="q-je-2"></a>
- **Q-JE-2** · affects [JE-1](#je-1) · **Re-scoped 2026-10-28.** The oracle recorded `typeof` of `console`, `Intl`, `atob`, `btoa`, `TextEncoder`, `TextDecoder`, `URL`, `URLSearchParams`, `fetch`, `setTimeout`, `process` and `require`: all `"undefined"`, as [JE-1](#je-1) says (the `absent-host-apis` case of `conformance/exprs/je-1.yaml`). Still source-derived: `queueMicrotask`, `performance`, `DOMException`, `WeakRef`, `FinalizationRegistry` and `Iterator` present, `structuredClone` and `navigator` absent. *Settled by:* one oracle expression returning the `typeof` of each of these names. *2026-10-29:* a recording batch did not record this; still open. *2026-10-29:* oracle only; requested from a future recording batch. **Answered 2026-10-30**. The oracle recorded the `typeof` of all eight names in one expression (fixture `conformance/flows/je/je-open`, run `typeof`, oracle run 40994947681), exactly as [JE-1](#je-1) lists them. Status: closed.

<a id="q-je-3"></a>
- **Q-JE-3** · affects [JE-35](#je-35) · **Answered 2026-10-28.** The oracle recorded [JE-35/a–d](conformance.md#je-35) (`conformance/flows/je/errors`): the routes and which failure module runs hold as traced; the route-(b) envelope has two `Error: ` prefixes and two location suffixes, and [JE-35](#je-35) and JE-35/b were corrected.

<a id="q-je-4"></a>
- **Q-JE-4** · affects [JE-V2](#je-v2), [JE-23](#je-23) · **Answered 2026-10-28.** Yes: in the recording of [JE-V2/c](conformance.md#je-v2) (`conformance/flows/je/waits`, run `je-v2-c`) the first attempt failed with the transform error and the retry ran with `{}`.

<a id="q-je-5"></a>
- **Q-JE-5** · affects [JE-36](#je-36) · **Re-scoped 2026-10-28.** The oracle recorded [JE-36/a–f](conformance.md#je-36) on deployed flows, all as traced. Still open: the simple while loop of JE-36/d in a **preview** run. *Settled by:* running JE-36/d through the flow-preview API (a future recording batch). *2026-10-29:* a recording batch deferred the preview half with no milestone: windmill-lite has no preview mode, so the run is outside its equivalence contract. The question stays open for the reference's completeness only. *2026-10-29:* oracle only; listed for a future recording batch as optional, for completeness. **Answered 2026-10-30**. The oracle ran JE-36/d through the flow-preview API from a driver step on two workers (fixture `conformance/flows/client-api/driven`, run `previews`, oracle run 40994947681): the loop succeeded with `[9]`, so the simple while loop collapses in a preview too ([JE-36](#je-36)). The preview half stays outside windmill-lite's equivalence contract. Status: closed.

<a id="q-je-6"></a>
- **Q-JE-6** · affects [JE-V1](#je-v1) · What eventually happens to a parallel loop with `parallelism: 0` after every child is held at enqueue (held for 14 days, cancelled, or released by a monitor)? The initial hold is source-settled; a permanent stall is not asserted. *Settled by:* tracing the suspension timeout and monitor paths ([control flow](control-flow.md)), or an oracle run that observes the loop.

<a id="q-je-7"></a>
- **Q-JE-7** · affects [JE-33](#je-33) · What is the exact fractional-second format of `WM_SCHEDULED_FOR`? *Settled by:* scheduled oracle runs at known timestamps, one with no fraction and some with controlled fractional values, whose `skip_expr` compares `WM_SCHEDULED_FOR` against complete candidate strings (only `skip_expr` can read the name), or the pinned chrono `Display` source. Predicates such as `WM_SCHEDULED_FOR.endsWith(' UTC')` and `WM_SCHEDULED_FOR.includes('.')` show the suffix and whether a fraction is present, but not the digit count.

<a id="q-je-8"></a>
- **Q-JE-8** · affects [JE-19](#je-19) · **Answered 2026-10-29** from the source, for the reference's completeness ([JE-19](#je-19), new case [JE-19/f](conformance.md#je-19)): both, by route. The restarted run's status holds the modules before the restart point, copied with their original jobs, so a read the engine answers ([JE-18](#je-18) step 2) is served by those entries; its map of completed modules starts empty, so the line-anchored direct lookup and step 3 reach the original-run fallback for any module not completed again. An oracle restart would only corroborate; a recording batch deferred it as outside the contract. Original question: Do reads in a restarted run reach the original-run fallback, or are they already served by module statuses copied into the restarted run? *Settled by:* an oracle restart of [JE-19/e](conformance.md#je-19) in which `b` fails only in the original run and succeeds on restart, so `c` is reached, plus inspection of the restarted run's flow status through the API. The value `17` alone does not distinguish the two paths: to exercise the fallback itself, read a node absent from the restarted status, and keep the two assertions separate. *2026-10-29:* a recording batch deferred [JE-19/e](conformance.md#je-19) with no milestone: windmill-lite has no restart, so the run is outside its equivalence contract, and the harness drives no restart. (Closed by the answer above.) *2026-10-30:* the answer above holds for an enterprise build only. Restarting a flow is enterprise-only at the pin: on the CE image the documented route answered 500 `Wrong number of path arguments for `Path`. Expected 4 but got 2` (fixture `conformance/flows/client-api/driven`, run `restart`, oracle run 41003988171), because the CE build's stub handler extracts four path segments the route does not have ([JE-19](#je-19)). JE-19/e and JE-19/f are re-scoped to `EE`; no CE recording can be made.

<a id="q-je-9"></a>
- **Q-JE-9** · affects [JE-44](#je-44) · Does the `jsonb` key ordering (shorter keys first, then bytewise) hold for every key set the fixtures use? *Settled by:* Postgres alone (`SELECT '<json>'::jsonb`) on the oracle's Postgres version; no Windmill is needed. *2026-10-29:* recordings from a batch agree for the key sets they use: `{"bbb", "a", "cc"}` reads back as `a`, `cc`, `bbb` (`conformance/flows/oracle/probes`, run `key_order`; `conformance/flows/oracle/key-order`, run `pre_keys`), and `{"b", "a"}` as `a`, `b` (`conformance/flows/je/shortcut-texts`). Still open as a general claim. *2026-10-29:* the Windmill source cannot answer this: the order is PostgreSQL's, which Windmill never sorts itself. Requested from a future recording batch as a database-only check (multi-byte UTF-8 keys, keys that differ only in length, integer-like keys). *2026-10-30:* not run by the next recording batch, which kept to flow fixtures on the oracle; a database-only check still settles it. Unchanged.

<a id="q-je-10"></a>
- **Q-JE-10** · affects [JE-19](#je-19) · **Answered 2026-10-28.** Yes: in the recording of [JE-19/d](conformance.md#je-19) (`conformance/flows/je/scopes`, run `je19-d`) the subflow's step read the caller's result `7`.

<a id="q-je-11"></a>
- **Q-JE-11** · affects [JE-48](#je-48), [JE-49](#je-49) · **Answered 2026-10-28.** The oracle recorded [JE-48/a–d](conformance.md#je-48) and [JE-49/a–c](conformance.md#je-49). The overflow message is wrapped as JE-23 says, and a 128-level step result reaches the binding unchanged. Two corrections followed: a recursion of depth 1 000 already overflows on Windmill (depths up to 600 fit), and the catalogue's JE-48 expressions run in statement mode, so JE-48/c gives `null`. Whether another engine build must reproduce the depth-1 000 overflow is left to the equivalence contract ([JE-48](#je-48)'s design note).

<a id="q-je-12"></a>
- **Q-JE-12** · affects [JE-50](#je-50), [JE-51](#je-51), [JE-52](#je-52) · open (oracle) · Do strict mode, the job-queue rules and the unpaired-surrogate rules hold end to end? *Settled by:* recording [JE-50/a](conformance.md#je-50), [JE-51/a](conformance.md#je-51) and [JE-52/a](conformance.md#je-52) as expression cases on the oracle, together with an expression whose job chain never ends after its value settled (expected: the timeout of JE-2, or the monitor cancel), and the evaluator output (O1) of `"\ud83d"` from an evaluator-level check with rquickjs 0.11.0 outside Windmill. *2026-10-29:* a recording batch did not record these; still open. *2026-10-29:* the source half is already in the findings; the recordings are requested from a future recording batch. **Re-scoped 2026-10-30**. The oracle recorded [JE-50/a](conformance.md#je-50), [JE-51/a](conformance.md#je-51) and [JE-52/a](conformance.md#je-52) as predicted (fixture `conformance/flows/je/je-open`, oracle run 40994947681), and the never-ending job chain at the first module's transform, which the zombie-flow monitor canceled after 60.8 s, before JE-2's timeout could surface (`conformance/flows/je/je-51-chain`, the long session, oracle run 41000318656; new case [JE-2/b](conformance.md#je-2)). [JE-50](#je-50) and [JE-51](#je-51) are `confirmed`, [JE-52](#je-52) confirmed for its error half. What remains is outside the oracle and optional: the evaluator output of `"\ud83d"` from an evaluator-level check with rquickjs 0.11.0 (JE-52's results half). *2026-11-06 (retarget to v1.862.0):* on CE v1.862.0 the never-ending chain ends with JE-2's timeout error, since the monitor puts a root flow that has not started back in the queue instead of canceling it ([JE-2](#je-2); oracle run 42299716256).

<a id="q-je-13"></a>
- **Q-JE-13** · affects [JE-7](#je-7), [JE-8](#je-8), [JE-11](#je-11), [JE-44](#je-44) · open (oracle) · Do the texts the shortcuts return for values that reached the worker from storage match the source trace, and what does a non-ASCII argument do to the call rewrite? *Settled by:* oracle runs, as flow fixtures, that quote the text through the `timeout` site's parse error ([JE-29](#je-29)): `timeout: flow_input.o` with `o` an object of two keys and a nested array (expected: `jsonb`'s spaced text); `timeout: results.l` right after a loop `l` whose iterations return `{"b":1.50,"a":1}` (expected: a compact array, `1.5`, keys `a` before `b`); and transforms `variable("f/é")` and `variable("f/éé")` against existing variables (expected: a `SyntaxError` for the first and a worker panic for the second, whose job-level outcome the recording shows). **Re-scoped 2026-10-29.** Two parts are answered. (1) **The texts:** the oracle recorded the two discriminators (`conformance/flows/je/shortcut-texts`, runs `fi_first`, `fi_later` and `loop_prev`, oracle run 40794872025), and both agree with [JE-44](#je-44)'s table: a stored flow input's object member is quoted spaced and in `jsonb` order, at the first module and after a step, and the loop's aggregate right after the loop compact and in `jsonb` order ([JE-44/d](conformance.md#je-44), [JE-44/e](conformance.md#je-44)). The loop's iteration returned integers, so the re-printed `1.50` was not exercised. (2) **The panic's outcome** is now traced in the source ([JE-11](#je-11)): the runtime catches the panic, and the evaluation fails at once with `task <n> panicked with message "assertion failed: self.is_char_boundary(idx)"`, routed like any evaluation error of its site; the worker is unaffected. Still open (oracle): a loop aggregate whose iterations return `{"b":1.50,"a":1}` (expected `[{"a":1,"b":1.5}]`), and [JE-11/c](conformance.md#je-11) and [JE-11/e](conformance.md#je-11) end to end. *2026-10-29:* an earlier milestone asked whether the re-printed aggregate writes 10²¹ as `1e+21` or `1e21`. The backend writes `1e+21` (re-checked against the pinned float formatter, [FX-42](execution.md#fx-42) rule 9), and that spelling is already recorded: [FX-42/h](conformance.md#fx-42)'s arguments file, written by the same JSON library, holds `"b":1e+21` (oracle run 40686049913). So the spelling needs no run of its own; the loop site is [FX-42/j](conformance.md#fx-42), whose recording is requested with the rest for a future recording batch ([docs/design/README.md](../design/README.md)). A Bun iteration cannot return `1.50` (its `JSON.stringify` writes `1.5`), so the scale part of the aggregate run needs an iteration value that reaches storage without passing through a JavaScript or Python parse. **Answered 2026-10-30**. The oracle recorded the rest. The loop aggregate whose iterations carry `{"b":1.50,"a":1}` from the raw run input, through identity bodies, was quoted compact, keys in `jsonb` order, `1.50` re-printed as `1.5` (fixture `conformance/flows/execution/fx-42-notation`, run `aggregate`, oracle run 40994947681; each element is the body's whole input, [JE-44](#je-44)); and [JE-11/c](conformance.md#je-11) and [JE-11/e](conformance.md#je-11) end to end (`conformance/flows/je/je-11-rewrite`, oracle run 40990751153): `(await variable(é)a)`, and the panic failing `b` with `ExecutionErr`. Status: closed.

<a id="q-je-14"></a>
- **Q-JE-14** · affects [JE-15](#je-15) · open (oracle) · When an input transform replaces `JSON.stringify` so that the evaluator's result text is not JSON, what does the step do when its arguments are stored? The source shows the text kept unchecked; the storage outcome is not traced. *Settled by:* recording [JE-15/j](conformance.md#je-15) together with a second transform `x = (JSON.stringify = () => "hello", 1)` on a step, recording the step's and the flow's status and error. *2026-10-29:* a recording batch did not record this; still open. **Re-scoped 2026-10-29**. The storage outcome is now traced ([JE-15](#je-15), new case [JE-15/k](conformance.md#je-15)): the arguments are written with the text unchanged, PostgreSQL's `jsonb` input refuses `{"x":hello}` with `invalid input syntax for type json`, and the step's push fails, routed like [FX-48](execution.md#fx-48) case 2 (`Anyhow` at the root's first pickup, the chaining `InternalError` at a later transition). What remains is the recording of JE-15/j and JE-15/k, requested from a future recording batch. **Answered 2026-10-30**. The oracle recorded [JE-15/j](conformance.md#je-15) and [JE-15/k](conformance.md#je-15) as predicted (fixture `conformance/flows/je/je-15-stringify`, oracle runs 40990751153 and 40994947681): the push of `b`'s job fails at its insert with `invalid input syntax for type json @jobs.rs:6417:5`, as the chaining `InternalError` after a first step and as `Anyhow` at the root's first pickup ([JE-15](#je-15)). Status: closed.

<a id="q-je-15"></a>
- **Q-JE-15** · affects [JE-49](#je-49) · open (oracle) · Can a run reach the binding with a `flow_input` or a `flow_env` member deep enough to trip the 127-level limit, or does an earlier parse (the run request, the deployment) refuse it first; and does the reported position then count as [JE-49](#je-49) says? *Settled by:* an oracle run starting a one-step flow with input `{"k": <127 nested arrays>}` and a transform `x = flow_input.k.length` (expected, if the input is accepted: `recursion limit exceeded at line 1 column 132`), and a deployed flow with a `flow_env` member 128 levels deep read by `x = flow_env.K.length`. *2026-10-29:* a recording batch did not record this; still open. **Re-scoped 2026-10-29**. The first half is traced: no earlier parse refuses either value, since the run API and the deployment keep such members as raw text read without a depth budget, so both reach the binding ([JE-49](#je-49), new cases [JE-49/d](conformance.md#je-49) and [JE-49/e](conformance.md#je-49)). What remains is the recording of those two cases, requested from a future recording batch. **Re-scoped 2026-10-30**. The `flow_input` half is recorded: [JE-49/d](conformance.md#je-49) as predicted (fixture `conformance/flows/je/je-49-deep`, run `deep_input`, oracle run 40994947681). The `flow_env` half, [JE-49/e](conformance.md#je-49), was not: deploying the flow crashed the CE server (oracle run 40990751153), whose cause the source read does not show (the deployment keeps the member as raw text). Still open for JE-49/e alone; the design README's section of [recording requests](../design/README.md#recording-requests) requests it in a session of its own that keeps the server's log.

<a id="q-je-16"></a>
- **Q-JE-16** · affects [JE-1](#je-1), [JE-48](#je-48) · open (oracle) · Which C compiler, at which version, compiled the engine in the pinned CE image, and which glibc version does the runtime image ship? The source fixes the base image tags, the target, the `cc` crate's flags and that assertions are on ([JE-48](#je-48)), but not these. *Settled by:* an oracle run whose step prints `ldd --version` (the glibc version) and the compiler identifications in the `.comment` section of `/usr/src/app/windmill`, recorded on the pinned image digest (a Python step can read the ELF section without binutils; whether the build's `strip` kept that section is part of what the run shows). The engine's own compile flags beyond those the source fixes are only in the separate debug-information file of the build, not in the image. *2026-10-29:* a recording batch did not record this (its environment probe, `conformance/flows/oracle/probes` run `env`, reports the Bun version and the job's environment, not the compiler or the C library); still open. *2026-10-29:* the Windmill source cannot answer this: it names the builder and runtime base images, not the compiler or C library versions inside them. Oracle only; requested from a future recording batch. *2026-10-30:* not run by the next recording batch (optional, about the image rather than the semantics). Unchanged.

<a id="q-je-17"></a>
- **Q-JE-17** · affects [JE-20](#je-20), [JE-42](#je-42) · open (oracle) · Added 2026-10-29. Do the source-traced provider texts hold on the oracle: the `resource()` helper's read contract and error texts, the `$encrypted:` failures, and serde's positions in a `$jsonvar:` message? *Settled by:* recording [JE-20/c, JE-20/d](conformance.md#je-20) and [JE-42/i, JE-42/j](conformance.md#je-42) as flow fixtures in the style of the oracle's `je/providers` (variables and resources created after the push, [OR-31](oracle.md#or-31)), on one worker. JE-42/i's positions need nothing beyond the variables; JE-20/d compares a `resource()` read with a static `$res:` argument of the same resource. *2026-10-29:* re-checked against the pinned source; every expectation in these four cases is already traced (the helper's server-side read, the `$WM_*`-only job lookup, the `$encrypted:` texts, serde's positions), so nothing is left for the source. Still open, for the oracle; the request stands in the design README's section of [recording requests](../design/README.md#recording-requests). **Answered 2026-10-30**. The oracle recorded [JE-20/c, JE-20/d](conformance.md#je-20) (oracle run 40990751153) and [JE-42/i, JE-42/j](conformance.md#je-42) (oracle run 40994947681) as predicted, in fixture `conformance/flows/je/je-20-providers`, with the locations ` @common.rs:299:17`, ` @variables.rs:265:45` and ` @variables.rs:269:14`. Status: closed.
