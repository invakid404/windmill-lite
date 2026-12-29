# cmd/windmill-lite

**Current state:** the `windmill-lite` command builds, verifies and runs
[bundles](../../docs/glossary.md#bundle), checks that its expression engine
starts, serves [host mode](../../docs/glossary.md#host-mode) for a host,
and prints its version. It serves a bundle to a Go host as a go-plugin
plugin, with the runs' hooks that the host answers on go-plugin's broker. The planned subcommands
that serve a bundle over the network (`serve`), pack it (`pack`, `image`)
or generate clients (`gen`) do not exist yet.

This README covers the command in this directory and its `testdata/`.

The command is the [engine](../../docs/glossary.md#engine): each release
ships it as one binary per platform. The first part of this README is the
command reference. [Work on the command](#work-on-the-command) is for
contributors: the files, the tests and the benchmarks.

## Usage

```text
windmill-lite build <folder> -o <bundle> [flags]
windmill-lite verify <bundle> [-manifest <release manifest>] [-digest <digest>]
windmill-lite run <path> --bundle <bundle> [--args <json|@file>] [flags]
windmill-lite selfcheck
windmill-lite host --bundle <dir> --workdir <dir> [flags]
windmill-lite plugin -config <file>
windmill-lite version
```

### Get the command

- **A release's engine:** download it for your platform and check it
  against the release's sums
  ([Get the engine](../../harnesses/README.md#get-the-engine)). Its
  version is the release's, such as `v0.2.0`.
- **From a checkout:** run `go run ./cmd/windmill-lite <subcommand>`, or
  build a binary with `go build -o windmill-lite ./cmd/windmill-lite`. You
  need Go 1.27.3 or later and a C compiler, because the expression engine
  is C code that cgo compiles.

An engine opens only the bundles that the same engine version built
([version](#version)). So build and run a bundle with one engine.

### Rules for every subcommand

- Flags may come before or after the positional argument.
- A flag takes one dash or two: `-bundle` and `--bundle` are the same
  flag.
- `-h` after `build`, `verify`, `run`, `host` or `plugin` lists that subcommand's
  flags and their defaults, and exits with status 2. `selfcheck` and
  `version` take no flags: an argument is a usage error.
- A usage error prints the usage line on standard error and exits with
  status 2. Usage errors are an unknown subcommand, a missing or extra
  argument, an unknown flag, and a missing required flag.

| Exit status | Meaning |
|---|---|
| 0 | The subcommand did its work. |
| 1 | The subcommand failed: an input, a file or the bundle did not work. Each subcommand's section says when. |
| 2 | A usage error. |

Three environment variables give the defaults of flags:

| Variable | Flag | Subcommands | Value |
|---|---|---|---|
| `WL_BUN` | `-bun` | `build`, `run` | The [Bun](../../docs/glossary.md#bun) 1.4.3 executable. Without it, the command runs `bun` from the `PATH`. |
| `WL_BUILD_HELPER` | `-helper` | `build` | The [build helper](../../docs/glossary.md#build-helper), `harnesses/bun/build/main.ts` of a checkout |
| `WL_HARNESS_RUNTIME` | `-harness-runtime` | `build`, `run` | The directory of the [harness runtime](../../docs/glossary.md#harness-runtime), `harnesses/bun/runtime` of a checkout |

## build

```text
windmill-lite build <folder> -o <bundle> [flags]
```

`build` compiles a [sync folder](../../docs/glossary.md#sync-folder) and an
optional [host contract](../../docs/glossary.md#host-contract) into a
bundle. It reads the folder from its root: the nearest directory at or
above `<folder>` that holds `wmill.yaml`. It bundles each Bun
[script](../../docs/glossary.md#script) with the build helper on Bun 1.4.3,
and writes the bundle with a manifest of its files' digests.

It prints the bundle's digest on standard output, and each warning on
standard error. The [packaging ADR](../../docs/design/0010-packaging.md)
gives the bundle's format, and
[internal/bundle](../../internal/bundle/README.md) describes the build.

| Flag | Value | Default | Meaning |
|---|---|---|---|
| `-o` | A path | None: required | The bundle to write. A path that ends in `.wlb` is an archive file, which must not exist. Any other path is a directory, which must not exist or must be empty. |
| `-contract` | A file | None | The host contract, in YAML or JSON. Without one, every [flow](../../docs/glossary.md#flow) and script of the folder is a [root](../../docs/glossary.md#root). |
| `-helper` | A file | `$WL_BUILD_HELPER` | The build helper, with its dependencies installed. Required. |
| `-bun` | An executable | `$WL_BUN`, else `bun` | The Bun that bundles the scripts: Bun 1.4.3 |
| `-harness-runtime` | A directory | `$WL_HARNESS_RUNTIME`, else `runtime/` beside the helper's directory | The harness runtime that the bundle is built for. The manifest records its digest. |
| `-module-state` | `warm` or `fresh` | `warm` | The bundle's [module state](../../docs/glossary.md#module-state), which `run` uses unless its own flag overrides it |
| `-shared-code` | None | Off | Builds with shared code ([shared module code ADR](../../docs/design/0013-shared-module-code.md)). A `warm` or host-mode process then compiles the dependency modules of each build group once, and gives each step module its own instance of them. The bundle keeps each script's own bundle too, which `fresh` runs. |
| `-strict` | None | Off | Refuses a for-loop without `skip_failures` and a `branchall` without `skip_failure`, in place of their default values |
| `-bun-mismatch` | None | Off | Builds on a Bun other than 1.4.3, and marks the bundle `nonconformant_runtime` |
| `-work` | A directory | A temporary directory | The scratch directory for dependency installs |
| `-verbose` | None | Off | Copies the build helper's output to standard error |

| Exit status | When |
|---|---|
| 0 | The bundle is written, and its digest is on standard output. |
| 1 | The build failed: the contract does not read, the folder does not compile, a script does not bundle, or the `.wlb` file exists. |
| 2 | A usage error, or no build helper is set. |

This example builds the synthetic build [fixture](../../docs/glossary.md#fixture)
of `internal/bundle`, from the root of a checkout:

1. Install the build helper's dependencies:
   `(cd harnesses/bun/build && bun install --frozen-lockfile)`.
2. Point `WL_BUILD_HELPER` at the helper:
   `export WL_BUILD_HELPER=$PWD/harnesses/bun/build/main.ts`.
3. Build the bundle into a file that does not exist yet:

   ```sh
   windmill-lite build internal/bundle/testdata/fixture/windmill \
     -contract internal/bundle/testdata/fixture/contract.yaml -o /tmp/fixture.wlb
   ```

The command prints the digest, such as `sha256:f2ebb0f7…`. Each engine
version gives its own digest, because the manifest records the version.

## verify

```text
windmill-lite verify <bundle> [-manifest <release manifest>] [-digest <digest>]
```

`verify` recomputes the digest of every file of a bundle directory or a
`.wlb` archive. It checks them against the bundle's own manifest, or
against a release manifest. The bundle must hold exactly the files that
the manifest lists.

It prints the bundle's digest when everything matches. Otherwise it lists
each difference on standard error. A bundle that another engine version
built still verifies, with a note that this engine would not open it.

| Flag | Value | Default | Meaning |
|---|---|---|---|
| `-manifest` | A file | None | A release manifest. The bundle's files must match it, and the bundle's own manifest must have the same digest. |
| `-digest` | A digest | None | The digest that the bundle must have |

| Exit status | When |
|---|---|
| 0 | Every digest matches. The bundle's digest is on standard output. |
| 1 | A file, the manifest or the digest differs, or the bundle or the release manifest does not read. |
| 2 | A usage error |

With the bundle of the `build` example:

```sh
windmill-lite verify /tmp/fixture.wlb
```

It prints the same digest as `build`. With `-digest sha256:0000`, it exits
with status 1 and prints:

```text
windmill-lite verify: /tmp/fixture.wlb does not match:
  bundle digest sha256:f2ebb0f7…, want sha256:0000
```

## run

```text
windmill-lite run <path> --bundle <bundle> [--args <json|@file>] [flags]
```

`run` opens a bundle with the [wl](../../wl/README.md) package, runs the
flow at `<path>` once, and prints the outcome as JSON on standard output.
With `-kind script`, `<path>` names a root script instead. The
[steps](../../docs/glossary.md#step) run in Bun
[harness](../../docs/glossary.md#harness) processes that the command
starts. SIGINT and SIGTERM cancel the run.

| Flag | Value | Default | Meaning |
|---|---|---|---|
| `--bundle` | A directory or a `.wlb` file | None: required | The bundle. An archive is extracted into a directory of its own under the data directory, and removed afterwards. |
| `--args` | A JSON object, or `@` and a file that holds one | `{}` | The run's arguments |
| `-kind` | `flow` or `script` | `flow` | What `<path>` names: a flow, or a root script |
| `-id` | A UUID | A new UUID | The [job](../../docs/glossary.md#job) id of the run |
| `-identity` | A file | None: windmill-lite's placeholders | The job identity of every job, as `host -identity` takes it: a JSON object of the optional strings `workspace`, `username`, `email`, `permissioned_as`, `base_url` and `worker_group` ([job identity](../../wl/README.md#job-identity)). A file that does not open, or is not an identity, fails the command. |
| `-bun` | An executable | `$WL_BUN`, else `bun` | The Bun that runs the steps: Bun 1.4.3 |
| `-harness-runtime` | A directory | `$WL_HARNESS_RUNTIME` | The harness runtime that the bundle was built for. Its digest must be the one in the manifest. Required for a bundle with steps. |
| `-module-state` | `warm` or `fresh` | The bundle's | Runs the steps [`warm`](../../docs/glossary.md#warm) or [`fresh`](../../docs/glossary.md#fresh) |
| `-harness-hello-timeout` | A duration, such as `30s` | `10s` | How long the engine waits for each harness process's hello, which comes once the process has loaded the bundle's host-provided modules and host plugin (`HarnessHelloTimeout` in [wl](../../wl/README.md#the-hello-bound)). A process that misses it fails the open of a bundle with a host plugin, or else the run before its step starts, with an error that names `Options.HarnessHelloTimeout`. A negative value is a usage error. |
| `-data` | A directory | A temporary directory, removed afterwards | The data directory that the run writes into |
| `-digest` | A digest | None | The digest that the bundle must have |
| `-part` | A part's name | None | The [part](../../docs/glossary.md#part) of a bundle with parts to open, whose roots, providers, host-provided modules and plugin part alone it runs (`Options.Part` in [wl](../../wl/README.md#parts)). A bundle with parts needs it, and a bundle without parts refuses it. It is given once. The command checks that the path names one of the part's roots before it starts any process. |
| `-variables` | A file | None | The host's variables, keyed by path (below). Secrets go here: a bundle never holds a secret's value. |
| `-resources` | A file | None | The host's resources, keyed by path (below) |
| `-resource-store` | `memory` or `redis` | `memory` | The store of the resources that steps write, such as the stock client's state. `memory` keeps them for the run only, a named [deviation](../../docs/design/0001-equivalence-contract.md#5-named-deviations) of the equivalence contract. `redis` keeps them on the Redis that the environment variable `WL_REDIS_URL` names ([Choosing a resource store](../../docs/resource-stores.md)). |
| `-redis-prefix` | A prefix | `windmill-lite:` | The prefix of the Redis store's keys, so deployments can share one Redis: one or more characters without a colon, then a colon, such as `app-1:` |
| `-redis-allow-eviction` | None | Off | Starts on a Redis whose `maxmemory-policy` is `allkeys-*`, which can evict the store's entries, with a warning |
| `-remote-windmill` | A base URL, such as `https://windmill.example.com` | None | A real [Windmill](../../docs/glossary.md#windmill) on which the steps' dispatches of targets outside the bundle start ([Remote dispatch](#remote-dispatch)) |
| `-remote-windmill-target` | A target pattern, such as `f/jobs/*`, or `*`; repeat the flag for each | None | The targets that go to `-remote-windmill` |
| `-remote-windmill-reads` | None | Off | Read on `-remote-windmill` each resource and variable that no local source holds, in place of the bundle's own ([Remote reads](#remote-reads)) |
| `-remote-windmill-timeout` | A duration | `30s` | How long each request to `-remote-windmill` waits for its answer |
| `-remote-windmill-token-env` | An environment variable's name | `WL_REMOTE_WINDMILL_TOKEN` | The variable that holds the token of `-remote-windmill`, which the command reads once and unsets |
| `-trace` | None | Off | Adds a summary of the [trace](../../docs/glossary.md#trace) to the outcome |
| `-quickjs-only` | None | Off | Turns the Go evaluator of [expressions](../../docs/glossary.md#expression) off: every expression that the shortcuts and member paths do not answer runs in QuickJS-ng |
| `-refuse-computed-references` | None | Off | Refuses a computed step input or for loop iterator that holds a `$res:`, `$var:`, `$jsonvar:`, `$encrypted:` or `$WM_` reference that its expression does not write and the flow's input does not hold. Windmill 1.901.0 and later do the same ([JE-53](../../docs/semantics/expressions.md#je-53)). Off, the default, such a reference resolves, as on the pinned Windmill 1.862.0. On, each run lists [deviation](../../docs/glossary.md#deviation) D27 of the [equivalence contract](../../docs/design/0001-equivalence-contract.md#d27-the-reference-rule). |
| `-cpuprofile` | A file | None | Writes a CPU profile of the engine to the file ([Profiling](#profiling)) |

The outcome's fields:

| Field | Meaning |
|---|---|
| `id` | The run's job id |
| `status` | The run's status, such as `success`, `failure`, `canceled` or `skipped` ([wl](../../wl/README.md#result)) |
| `result` | The run's final result, in its stored form |
| `may_have_mutated` | Whether the run may have made a write ([wl](../../wl/README.md#result)): for a flow, its `MayHaveMutated`; for a script, `true` once its invocation was sent, since windmill-lite cannot see what a script writes, a dispatch to a real Windmill included |
| `warnings` | Each warning's `code` and `message`, or `[]` |
| `trace` | With `-trace` only: the module state, each step's `site`, `job`, `status`, `module` and `result`, and each platform call's `site`, `job`, `method`, `path`, `route` and `status`. It is a summary for debugging, not the trace's wire form. |

| Exit status | When |
|---|---|
| 0 | The run's status is `success` or `skipped`. |
| 1 | The run has another status, and the outcome is on standard output. Or the run did not start: standard output is empty, and standard error gives the reason. |
| 2 | A usage error |

With the bundle of the `build` example, from the root of the same
checkout:

```sh
windmill-lite run f/app/main --bundle /tmp/fixture.wlb \
  --args '{"name": "lite"}' -harness-runtime harnesses/bun/runtime
```

It prints the outcome, with `"status": "success"`, and exits with status 0.

### Variables and resources files

A variables file maps each path to the variable's `value`, `is_secret` and
`encrypted`. `encrypted` is `true` when `value` is Windmill's ciphertext.
A resources file maps each path to the resource's `resource_type` and
`value`. These are the forms of a bundle's `data/variables.json` and
`data/resources.json`.

```json
{
  "f/app/token": { "value": "a-secret-value", "is_secret": true, "encrypted": false }
}
```

```json
{
  "f/app/settings": { "resource_type": "c_settings", "value": { "greeting": "hi", "retries": 1 } }
}
```

### Why a run does not start

- Another engine version built the bundle. The error names both versions.
- A file of the bundle does not match the manifest, or the bundle's digest
  is not the one that `-digest` gives.
- The bundle has steps, and `-harness-runtime` is not set, or names a
  runtime with another digest than the bundle's.
- The bundle has parts, and `-part` names none of them, or the bundle has
  no parts, and `-part` is set. The error names the bundle's parts.
  `-part` given twice is a usage error.
- `--args`, `-variables` or `-resources` does not read as JSON, or `<path>`
  names no flow or root script of the bundle, or no root of the part
  that `-part` names.
- `-kind` is neither `flow` nor `script`. With `-part`, this is checked
  before any process starts; without it, after the bundle opens.
- For a part, the command checks the bundle and `<path>` before any
  process starts, and any failure of that check refuses the run.
- `-resource-store` names a store other than `memory` or `redis`.
- `-resource-store redis`, and `WL_REDIS_URL` is not set or does not parse,
  Redis cannot be reached, or its `maxmemory-policy` is `allkeys-*` without
  `-redis-allow-eviction`. The error names the server by its address,
  never by the URL, which holds the password.
- `-remote-windmill` is set and its token's variable is not, or
  `-remote-windmill-target`, `-remote-windmill-reads` or
  `-remote-windmill-timeout` is set without it, or it has neither a
  target nor `-remote-windmill-reads`, or wl refuses one of its settings
  ([Remote dispatch](#remote-dispatch)).

### Remote dispatch

With `-remote-windmill`, a step's dispatch of a target that is not a root
of the bundle, and that a `-remote-windmill-target` pattern matches,
starts on that Windmill, as `RemoteWindmill` in
[wl](../../wl/README.md#remote-dispatch) does. `run` and `host` take the
same flags.

```sh
export WL_REMOTE_WINDMILL_TOKEN=...   # the Windmill token, never a flag
windmill-lite run f/app/main --bundle app.wlb -identity identity.json \
  -remote-windmill https://windmill.example.com \
  -remote-windmill-target 'f/jobs/*' -remote-windmill-target u/admin/report
```

- **The token** comes from the environment variable that
  `-remote-windmill-token-env` names, `WL_REMOTE_WINDMILL_TOKEN` by
  default: a command line shows in `ps`. The command reads it once and
  unsets it before it opens the bundle or starts any process, so no
  process that it starts inherits it. No error, outcome or diagnostic
  line holds it.
- **The token's scopes.** On Windmill 1.898.0 and later, the references in
  a dispatched job's arguments resolve with the token's own access. For
  general dispatch, give it `resources:read` and `variables:read` beside
  its run scope; with such a token only a `$res:` argument whose value
  holds a `$var:` was measured. With the run scope alone, each reference
  silently becomes a "not resolved" text and the job still succeeds, while
  a path-scoped grant covers only some arguments
  ([WA-51](../../docs/semantics/client-api.md#wa-51)).
- **The workspace** of each request is the run's, so `-identity` sets the
  real Windmill's workspace, for `run` and `host` alike
  ([job identity](../../wl/README.md#job-identity)).
- **A pattern** is `*`, for every target that is not a root, or a path in
  which `*` stands for any characters but `/`. Quote it in the shell.

### Remote reads

With `-remote-windmill-reads` beside `-remote-windmill`, each resource and
variable that no local source holds is read on that Windmill, with the
same token, as `RemoteWindmill.Reads` in
[wl](../../wl/README.md#remote-reads) does. The bundle's copy of the sync
folder's resources and variables is not read. Target patterns are not
needed, and the flag goes with them too. `run` and `host` take it alike.

```sh
export WL_REMOTE_WINDMILL_TOKEN=...
windmill-lite run f/app/main --bundle app.wlb -identity identity.json \
  -remote-windmill https://windmill.example.com -remote-windmill-reads
```

- The local sources answer first: the plugin's providers and the host
  values, then the resource store's state.
- Each run keeps one record lookup of each path there, found or missing; a
  failed lookup is not kept. The resource listing goes there at each call,
  and so does an exists check of a path that no local source holds.
- A secret variable's value read there is masked in the run's trace,
  hooks' records, warnings and errors, as wl does.
- No write goes there: an update of a variable or a state that only the
  real Windmill holds answers 404.

## selfcheck

```text
windmill-lite selfcheck
```

`selfcheck` starts the expression engine, QuickJS-ng
([internal/expr/quickjs](../../internal/expr/quickjs/README.md)), and
evaluates three probes. Their results do not depend on the C library:

- the language core: arithmetic, strings, a regular expression, JSON and a
  sort;
- a string that the engine passes in from Go;
- a recursion 800 calls deep, which needs the engine's own thread stacks.

`selfcheck` takes no flags and no arguments.

| Flag | Value | Default | Meaning |
|---|---|---|---|
| None | — | — | `selfcheck` has no flags. |

It prints one line, which also gives the C stack that one JavaScript call
takes in this build, and the stack limit that the engine scaled from it
([stack limit](../../internal/expr/quickjs/README.md#stack-limit)).
CI runs it from the static Linux engine in an empty image
([docs/ci.md](../../docs/ci.md#the-static-linux-engine)).

| Exit status | When |
|---|---|
| 0 | Every probe gave its expected result. |
| 1 | The engine did not start, or a probe failed. Standard error names the probe. |
| 2 | An argument was given. |

The `v0.2.0` engine for macOS arm64 prints:

```text
windmill-lite v0.2.0 (darwin/arm64): expression engine ok, 3 probes in 2ms; 960 bytes of C stack per call, stack limit 1310720 bytes
```

## host

```text
windmill-lite host --bundle <dir> --workdir <dir> [flags]
```

Do not run `host` by hand: a host SDK starts it. It is the engine side of
host mode. The [Bun host SDK](../../docs/glossary.md#bun-host-sdk)'s
`connect()` starts it as a child process
([harnesses/bun](../../harnesses/bun/README.md#host-mode-and-the-host-sdk)).

`host` opens a bundle directory, which the host loads too, and completes
the handshake with the [host](../../docs/glossary.md#host) that started it.
Then it serves the host's runs, whose steps run in the host's process. It
stops when the host's connection ends, or on SIGTERM or SIGINT, which
cancel the runs in flight.

The host that starts it passes:

- its socket, as file descriptor 3;
- optionally, as file descriptor 4, the channel on which it announces the
  process groups of its steps' child processes. A host that passes none
  announces them on its socket;
- its own working directory, as `--workdir`.

| Flag | Value | Default | Meaning |
|---|---|---|---|
| `--bundle` | A directory | None: required | The bundle directory. Host mode does not open a `.wlb` archive. |
| `--workdir` | A directory | None: required | The host's working directory. It must be writable, and it must be the directory that the host's hello names. |
| `--kill-after` | A duration, such as `30s` | `30s` | The watchdog's limit of silence from the host. After it, the engine kills the host. `0` turns the watchdog off. |
| `-data` | A directory | A temporary directory, removed afterwards | The data directory that the runtime writes into |
| `-digest` | A digest | None | The digest that the bundle must have |
| `-part` | A part's name | None | The part of a bundle with parts that the host serves, as for `run`, given once. The Bun host SDK passes its `part` option, so `-part` among its `engineFlags` is a usage error. |
| `-host-parts` | None | Off | The host serves bundles with parts: it registers the part's host-provided modules alone, and loads the bundle's plugin only for the part's plugin part (`Host.Parts` in [wl](../../wl/README.md#host-mode)). A bundle with parts needs it, in the check and at start. The Bun host SDK passes it for a bundle with parts. An SDK of an earlier release does not, so its check fails before it loads the plugin. |
| `-variables`, `-resources` | A file | None | The host's variables and resources, as for [`run`](#variables-and-resources-files) |
| `-plugin-timeout` | A duration | `1m` | How long a call to the host's [host plugin](../../docs/glossary.md#host-plugin) waits for its reply |
| `-resource-store` | `memory` or `redis` | `memory` | The store of the resources that steps write, as for `run`. `memory` keeps them while the host's connection lasts, for every run of the host. `redis` keeps them on the Redis that `WL_REDIS_URL` names. |
| `-redis-prefix`, `-redis-allow-eviction` | As for `run` | As for `run` | The Redis store's key prefix, and its start on an evicting policy |
| `-read-cache` | None | Off | Each run keeps the answer of its first read of a host's or bundle's resource or variable, and answers its later reads of that path from it. An error is not kept, and a variable that a step updates and a stored state are read again ([the read cache](../../internal/platform/README.md#the-read-cache)). Windmill reads each time, so this is a named [deviation](../../docs/glossary.md#deviation) of the [equivalence contract](../../docs/design/0001-equivalence-contract.md#5-named-deviations). |
| `-skip-args-file` | None | Off | The host states that its own code never reads `args.json`. Then, for a bundle none of whose scripts can read it, the engine writes no `args.json` for a step. |
| `-identity` | A file | None: windmill-lite's placeholders | The job identity of every job, a JSON object of the optional strings `workspace`, `username`, `email`, `permissioned_as`, `base_url` and `worker_group` ([job identity](../../wl/README.md#job-identity)). A run frame's `identity` replaces the fields that it sets for that run. |
| `-foreign-windmill` | An origin, such as `https://windmill.example.com`; repeat the flag for each | None | A real [Windmill](../../docs/glossary.md#windmill) that the host's steps call through their own client. A step's dispatch there loses its links to the step's own job ids ([wl](../../wl/README.md#job-ids-on-a-real-windmill)). |
| `-remote-windmill`, `-remote-windmill-target`, `-remote-windmill-reads`, `-remote-windmill-timeout`, `-remote-windmill-token-env` | As for `run` | As for `run` | A real Windmill on which the host's steps' dispatches of targets outside the bundle start, and which answers their reads that no local source holds, as for `run` ([Remote dispatch](#remote-dispatch), [Remote reads](#remote-reads)). The Bun host SDK's `remoteWindmill` sets them, and passes the token in `WL_REMOTE_WINDMILL_TOKEN`. |
| `-result-polls-for-all-jobs` | None | Off | The host's steps' result polls answer for every job of a live run that its job read answers for, as Windmill answers them, and not only for the runs that steps dispatched (`ResultPollsForAllJobs` in [wl](../../wl/README.md#options)). |
| `-quickjs-only` | None | Off | As for `run`: the Go evaluator of expressions is off |
| `-refuse-computed-references` | None | Off | As for `run`: the reference rule of Windmill 1.901.0 and later |
| `-check-bundle` | A digest | None | Checks the bundle directory as host mode opens it, before the handshake: a directory, not an archive, against its manifest, `-digest`, this digest, this engine's version, `-host-parts` and `-part`, whose program must be the part's. Then it exits, 0 or 1, without connecting. The Bun host SDK runs it, with its other flags, before it loads a bundle's own plugin. |
| `-cpuprofile` | A file | None | Writes a CPU profile of the engine to the file ([Profiling](#profiling)) |

The engine refuses the host in the handshake, with one of these codes:

| Code | When |
|---|---|
| `workdir_not_writable` | `--workdir` is not a directory that the engine can write. |
| `workdir_mismatch` | `--workdir` is not the directory that the host's hello names. |
| `engine_refused` | The bundle does not open, another engine version built it, or a file of `-variables`, `-resources`, `-identity` or `-cpuprofile` does not open, or the `-identity` file is not an identity. Or the resource store does not start: `-resource-store` names a store other than `memory` or `redis`, or the Redis store fails as for `run`. Or `wl` refuses a `-foreign-windmill` [origin](../../wl/README.md#job-ids-on-a-real-windmill) or a [remote dispatch](#remote-dispatch) flag. The message gives the reason, never an origin, URL or token. |

The other codes of the handshake, such as `version_mismatch`, are the
host SDK's errors
([harnesses/bun](../../harnesses/bun/README.md#errors-and-refusals)). The
[harness protocol ADR](../../docs/design/0004-harness-protocol.md#host-mode)
and [internal/harness](../../internal/harness/README.md#host-mode)
describe the handshake and the frames.

| Exit status | When |
|---|---|
| 0 | The host's connection ended, or a signal stopped the engine. |
| 1 | The socket is not usable, or the engine refused the host. |
| 2 | A usage error, or a negative `--kill-after` |

The example of [Profiling](#profiling) passes a flag to `host` through
the Bun host SDK.

## plugin

```text
windmill-lite plugin -config <file>
```

Do not run `plugin` by hand: a Go host launches it with
[wl/plugin](../../wl/plugin/README.md), through
[hashicorp/go-plugin](https://github.com/hashicorp/go-plugin). It is the
engine's side of the
[go-plugin adapter](../../docs/design/0009-host-adapters.md#the-go-plugin-adapter).

`plugin` reads and checks its configuration and the bundle, and completes
go-plugin's handshake. It then serves the `windmill_lite.v1.Runner` gRPC
service ([internal/host](../../internal/host/README.md)) and gRPC health
while it opens the bundle with [wl](../../wl/README.md), with the pool's
warm start when the configuration asks for it, until the host stops it or
the engine drains.

- **Starting and serving.** The open starts once go-plugin's handshake
  line is written. Until it completes, health answers `NOT_SERVING`, `Run`
  answers `UNAVAILABLE` with the `RUN_NOT_STARTED` detail, and
  `GetBuildInfo` and `Cancel` answer `UNAVAILABLE`; then health answers
  `SERVING` and the calls run. An open that fails writes its reason to
  standard error and exits with status 1.
- **The bundle's host plugin.** A
  [host plugin](../../docs/glossary.md#host-plugin) that the bundle's
  manifest names loads with the bundle, as `wl.Open` loads it. The
  configuration names no plugin of its own.
- **Health.** The engine answers `Check`, `List` and `Watch` of
  `grpc.health.v1.Health` itself, for the empty service name, `plugin`
  and `windmill_lite.v1.Runner`. `Check` of another name answers
  `NOT_FOUND`, `Watch` of one streams `SERVICE_UNKNOWN`, and an open
  `Watch` sends each change. go-plugin's own health service never answers.
- **The handshake.** Started without go-plugin's handshake variables, the
  engine exits with status 1 before it opens anything. go-plugin's
  handshake line is the first line of its standard output.
- **Sockets.** It sets its umask to `0077` before it opens the bundle, so
  its socket has no group or other permission. Each harness process sets
  the umask that the engine was started with, so steps create files as
  they do under `wl`.
- **Shutdown.** go-plugin's shutdown call, which the host's `Kill` sends,
  stops the server, which ends the calls in flight and so cancels their
  runs. The engine then closes the runtime, which cancels any run left
  with the cause `closing` and removes a temporary data directory. An open
  still running at shutdown gets a second to complete, and its runtime is
  then closed too; past that second, the runtime ends with the process and
  leaves its temporary data directory behind.
- **Drain.** The engine drains, for good, on SIGTERM, on its resident set
  at or over `engine_recycle_rss` on two consecutive samples a second
  apart, or when the warm pool fails to start a harness process once the
  engine serves. It writes the reason to standard error. Health answers
  `NOT_SERVING`, and a new `Run` answers `UNAVAILABLE` (`draining`) with
  the `RUN_NOT_STARTED` detail.
- **The token bound.** The engine also drains once it keeps 65,536 tokens
  that `GetRun` answered `gone` for, so that no engine that still takes
  runs forgets one
  ([internal/host](../../internal/host/README.md#a-runs-hooks-on-the-broker)).
- **The end of a drain.** The `Run` calls in flight, then the runs that
  steps dispatched, go on for up to `drain_timeout_ms` in all. The engine
  then closes the runtime: a `Run` call's run left ends `canceled` with
  the cause `closing`, and a dispatched one as the runtime's close always
  cancels it.
- **The exit.** Once the calls have answered, or 2 seconds after the close
  if one does not, the engine gives the answers up to a second to reach
  the host and exits with status 0.
- **A drain while the runtime opens.** SIGTERM before the engine serves
  drains too, without serving. The open gets `drain_timeout_ms` to
  complete, and its runtime is then closed; past it, the runtime ends with
  the process. `GetBuildInfo` and `Cancel` answer `UNAVAILABLE` meanwhile.
- **Signals.** go-plugin ignores SIGINT. SIGTERM drains, as above, while
  the runtime opens too.
- **Diagnostics.** The harness processes' output that no step owns, and
  the reason of a start that fails, go to the engine's standard error,
  which go-plugin passes to the host's logger.

### The configuration

The configuration is one JSON object, which the host writes. A field that
the engine does not know refuses the start. Its digest, the SHA-256 of the
file's bytes, is `config_digest` in `GetBuildInfo`. The engine verifies the
bundle against its manifest before it opens it, and opens only the bundle
whose digest passed.

| Field | Value | Default | Meaning |
|---|---|---|---|
| `bundle` | A directory or a `.wlb` file | None: required | The bundle |
| `digest` | A digest | None | The digest that the bundle must have |
| `part` | A part's name | None | The part of a bundle with parts to open (`Options.Part` in [wl](../../wl/README.md#parts)). A bundle with parts needs it, and a bundle without parts refuses it. |
| `bun` | A path | `bun` on the engine's `PATH` | The Bun 1.4.3 executable of the harness processes |
| `harness_runtime` | A directory | None | The [harness runtime](../../docs/glossary.md#harness-runtime) that the bundle was built for, needed by a bundle with steps |
| `data_dir` | A directory | A temporary directory, which the runtime's close removes after go-plugin's shutdown call or a drain. A kill leaves it behind, as does a shutdown call that comes over a second before the runtime's open completes, or a drain while the open outlasts `drain_timeout_ms` | The data directory that the runtime writes into |
| `resources` | An object of `{"resource_type", "value"}` by path | None | The host's resources, as in a bundle's `data/resources.json` |
| `variables` | An object of variables by path | None | The host's variables: each `value` or `value_env`, and `is_secret` and `encrypted` ([Secrets by reference](#secrets-by-reference)) |
| `resource_store` | `{"kind": "memory"}`, or `{"kind": "redis", "url_env", "prefix", "allow_eviction"}` | `memory` | The store of the resources that steps write, as `run`'s `-resource-store` and its Redis flags |
| `identity` | An object of optional strings | windmill-lite's placeholders | The job identity, as `host -identity` takes it |
| `providers` | An object of `{"value": <JSON>}` or `"broker"` by provider name | None | A static answer for each named [provider](../../docs/glossary.md#provider) of the host contract, or `broker`: the hooks of the run that reaches it answer |
| `plugin_timeout_ms` | A number from 1 to 9,223,372,036,854 | 60000 | How long a call to the bundle's host plugin, or to a run's hooks on the broker, waits for its reply |
| `read_cache` | `true` or `false` | `false` | As `host -read-cache` |
| `pool` | An object of `min`, `max`, `cap`, `lag_threshold_ms`, `recycle_timeout_ms`, `recycle` (`rss`, `samples`, `modules`, `unsettled_run_ms`, `held_age_ms`), `max_live`, `pin_runs` and `warm_start` | One process, no cap | A warm runtime's pool (`Pool` in [wl](../../wl/README.md#options)), with its bound on live processes (`MaxLive`) and pinned runs for every run (`PinRuns`). Its settings in milliseconds lie between −9,223,372,036,854 and 9,223,372,036,854, and `unsettled_run_ms` and `held_age_ms` are 0 or more. A process that trips `unsettled_run_ms` or `held_age_ms` writes a line on standard error that names it and the bound. The line is best effort: one that would wait behind 64 others, of any pool, is dropped, and a later line counts it |
| `result_polls_for_all_jobs` | `true` or `false` | `false` | As `host -result-polls-for-all-jobs` |
| `refuse_computed_references` | `true` or `false` | `false` | As `host -refuse-computed-references` |
| `foreign_windmill_origins` | An array of origins, such as `https://windmill.example.com` | None | As `host -foreign-windmill`: a step's dispatch to one of them loses windmill-lite's job ids (`ForeignWindmillOrigins` in `wl`) |
| `remote_windmill` | `{"url", "server_version", "token_env", "dispatch_targets", "reads", "guard", "timeout_ms"}` | None | A real Windmill for steps' dispatches and reads ([Guarding the connection](#guarding-the-connection)). `url` and `token_env`, the variable of the engine's environment that holds the token, are required. Give `dispatch_targets` unless `reads` is `true`. `timeout_ms` is from 0 to 9,223,372,036,854, 0 or none meaning 30000 |
| `max_message_bytes` | A positive number | 536870912 | The largest gRPC message that the engine sends or receives |
| `bytes_total` | A number of bytes, 0 or more | 0: none | The runtime's byte total, which every run's reservations share, beside each run's own budget (`Limits.Bytes` in `wl`) |
| `labels` | An object of strings | None | Names and values that `GetBuildInfo` echoes |
| `engine_recycle_rss` | A number of bytes, 0 or more | 0: off | The engine's own resident set at which it drains, read on Linux from `/proc/self/status` (`VmRSS`) and on macOS with `task_info` (its current, not its peak, resident size) |
| `drain_timeout_ms` | A number from 0 to 9,223,372,036,854 | 60000 | How long a drain lets the `Run` calls in flight go on |
| `harness_env` | An object of `{"value"}` or `{"value_env"}` by name, each with `is_secret` and `process_only` | None | Environment variables of every harness process, which steps and the bundle's host plugin read (`HarnessEnv` in [wl](../../wl/README.md#the-harness-environment)). A name that `wl` refuses, such as a `WM_*` name, `BASE_URL` or `PATH`, refuses the start, naming the entry ([Secrets by reference](#secrets-by-reference)). A process-only entry is hidden from every step that does not set the name itself ([Process-only entries](#process-only-entries)) |
| `harness_hello_timeout_ms` | A number from 0 to 9,223,372,036,854 | 10000, which 0 also sets | How long the engine waits for the hello of each harness process that it spawns, which comes once the process has loaded the bundle's host-provided modules and host plugin (`HarnessHelloTimeout` in [wl](../../wl/README.md#the-hello-bound)). A process that misses it fails the open, with `pool.warm_start` or the bundle's host plugin, or else the run that needed it. The error names `Options.HarnessHelloTimeout` |

A provider set to `"broker"` is answered by the hooks of the run that
reaches it, on go-plugin's broker, and a run whose hooks do not serve it
latches there. One that the bundle's host plugin also declares refuses the
start, naming the provider.

An open that starts harness processes, with `pool.warm_start` or the
bundle's host plugin, completes only after those processes have said
hello, and the engine serves only then. So a host that raises
`harness_hello_timeout_ms` raises the admission bound of its supervisor by
as much (`AdmissionTimeout` in
[wl/plugin](../../wl/plugin/README.md#the-configuration)).

### Guarding the connection

To limit remote reads, include `guard` in `remote_windmill`. Give the
exact versions you validated and the paths the flow needs. For example:

```json
{
  "remote_windmill": {
    "url": "https://windmill.example.com",
    "token_env": "WINDMILL_TOKEN",
    "reads": true,
    "guard": {
      "resources": ["f/demo/settings"],
      "variables": ["f/demo/region"],
      "versions": ["CE v1.2.3"]
    }
  }
}
```

Omit `guard` to leave it off. A guarded plugin serves only after the
[checks at open](../../wl/README.md#guarding-the-connection) pass.
With a token limited to a workspace, `/api/version` can return just
the edition ([OR-1](../../docs/semantics/oracle.md#or-1)).

windmill-lite 0.14.1 is the first version with `remote_windmill.server_version`.
Set `server_version` beside `url` to the exact entry in `guard.versions`,
such as `"CE v1.2.3"`. Set `identity.workspace` and turn on `reads`.

The first listed resource must exist in that workspace, or the first
variable if you list no resources.
The plugin checks that path with the token before accepting the matching
edition alone.

**The operator vouches for the version.** With only the edition,
windmill-lite cannot detect a Windmill upgrade within that edition.
Check the version before each start and change `server_version` with
each upgrade. The plugin reports on standard error when it starts on
the operator's word.

A recheck that gets an unlisted version or contradicts `server_version`
starts a drain. If the check fails for another reason, the plugin keeps
serving and retries every 5 s. Remote reads and starts resume on success.
Runs can still poll jobs the engine started.

On Linux, after decoding the configuration and before reading the token,
the guarded plugin makes itself non-dumpable (`PR_SET_DUMPABLE`).
This blocks an ordinary step running as the same user from reading the
engine's memory or `/proc/<pid>/environ`. It also disables core dumps.
Failure to set it refuses startup.

This protection does not cover privileged tracers (`CAP_SYS_PTRACE`), the
launching host, other copies of the token, or the time before the call.
It does not apply on other systems or to `run`, `host` or an embedded `wl`.

### Secrets by reference

- **A secret is never in the file.** A secret variable, or a secret entry
  of `harness_env`, gives `value_env`, the name of a variable of the
  engine's environment. A secret `value`
  refuses the start, naming the field and not the value, and so does a
  store's `url`, which may hold a password: a Redis store gives `url_env`.
  The token of `remote_windmill` is always a reference, `token_env`, and a
  `token` field refuses the start the same way.
- **Read once.** The engine reads each named variable once, at start,
  however many references name it, and then unsets it. A variable that is
  not set fails the start, naming it.
- **Not repeated.** The value is in no build information and in no line
  of the engine's standard error. The engine masks a secret entry of
  `harness_env` in what it passes on from a harness process, such as the
  process's output, which goes to standard error
  ([wl](../../wl/README.md#the-harness-environment)).
- **The command's own output.** Each line that the command writes to
  standard error, its own, the runtime's and go-plugin's logger's, goes
  through one writer that masks it whole, as written. It masks each secret
  value from its first read, by any entry that names its reference. A
  refusal while the values resolve masks those read before it.
- **What the server sends.** The message of each gRPC status that the
  engine's server returns is masked whole, and, with a secret entry, so
  is that of a method that it does not have. So is each string field of
  each response, such as a run's id, but for the fields whose values the
  protocol fixes, such as a run's status. A run's result, trace and
  run-end answer, JSON bytes, are masked by the runtime.
- **Its limits.** Those that
  [wl](../../wl/README.md#the-harness-environment) states apply here
  too, the replies that grpc-go writes itself among them.
- **The launch environment.** `wl/plugin` starts the engine with a
  literal environment, so the host puts exactly the named variables there.

### Process-only entries

An entry of `harness_env` with `"process_only": true` belongs to the
harness processes alone. Code outside every step's invocation reads it,
and every step's view of the environment hides it
([wl](../../wl/README.md#process-only-entries)).

- **The use.** A host-provided module that wraps a platform client, such
  as the stock `windmill-client`, reads its base URL and token once, as
  the bundle's copy loads at the process's start. Process-only
  `BASE_INTERNAL_URL`, `WM_TOKEN` and `WM_WORKSPACE` point that copy at
  the real platform, while each step's own client keeps the platform
  facade.
- **The names.** A process-only entry may also be named
  `BASE_INTERNAL_URL`, or start with `WM_`. `BASE_URL`, a name of the
  base environment such as `PATH`, and a malformed name or value still
  refuse the start, naming the entry.
- **The field.** `process_only` is `true` or `false`, and any other
  value, `null` included, refuses the start, naming the field. `value`,
  `value_env` and `is_secret` work as for every entry
  ([Secrets by reference](#secrets-by-reference)).
- **What reads it.** The bundle's host plugin and host-provided modules
  as they load, the plugin's hooks, and other code that runs outside
  every invocation. An `around` wrapper is the exception among the hooks:
  it runs inside its step's invocation, and sees the step's view.
- **What a step reads instead.** Its invocation's own `WM_TOKEN` and
  `WM_WORKSPACE`, and no `BASE_INTERNAL_URL` of the process: a value that
  the invocation sets itself is its own, and a native step reads the
  facade's origin there.
- **The harness runtime.** `harness_runtime` must be a runtime that
  hides process-only entries, as this release's does. The engine refuses
  a harness process that does not say so in its hello, with
  `harness_mismatch`, as it refuses a runtime of an earlier release.
  - The start fails when it starts a harness process, as for a bundle
    with a host plugin.
  - Otherwise each run that needs a harness process fails. A run that
    needs none, such as a flow of identity steps, is served.
- **Its limits.** Code that a step runs outside its invocation sees the
  value. So does a read that bypasses the step's view: on Linux, a step's
  read of `/proc/self/environ`, and another process of the same user
  reading `/proc/<pid>/environ` of the harness
  ([The Bun harness](../../harnesses/bun/README.md#process-only-variables)).
- **External packages.** A package that the build keeps external, which a
  step and a host-provided module or the plugin resolve to the same file,
  is one instance, configured by whichever loads it first. The build's
  `host_module_shared_dependency` warning does not cover such packages.
  Keep the platform client inlined in steps, as the build does by
  default.

| Exit status | When |
|---|---|
| 0 | go-plugin's shutdown call stopped the server, or a drain ended. |
| 1 | The start failed. The handshake variables are missing, or the configuration does not decode, or a rule above refuses it. Or a variable is not set, the bundle does not open, or the resource store does not start. Or go-plugin did not serve, such as in a socket directory where it cannot listen. |
| 2 | A usage error |

## version

```text
windmill-lite version
```

`version` prints `windmill-lite` and the engine's version. `windmill-lite`
with no argument, `-version`, `--version` and `-v` do the same. These are
whole commands, not flags: `version` takes no flags and no arguments.

| Flag | Value | Default | Meaning |
|---|---|---|---|
| None | — | — | `version` has no flags. |

| Exit status | When |
|---|---|
| 0 | The version is printed on standard output. |
| 2 | An argument follows, such as `windmill-lite version extra`. The command prints the usage of every subcommand. |

```sh
windmill-lite version
```

The `v0.2.0` engine prints `windmill-lite v0.2.0`.

The version is the first of these that the binary has:

1. the value linked in with `-ldflags "-X main.version=<version>"`, as a
   release's engine has;
2. the module version from the binary's build information: the version
   of `go install github.com/invakid404/windmill-lite/cmd/windmill-lite@<version>`,
   or the pseudo-version that `go build` stamps from the checkout's commit,
   with `+dirty` when the tree has changes;
3. `(devel)`, for `go run` and test binaries.

`build` records this version in the bundle's manifest, and `run` and
`host` open only a bundle with their own version. An engine whose version
is `(devel)` records `(devel)`, and `build` warns about it on standard
error.

## Profiling

`-cpuprofile <file>` on `run` and `host` writes a CPU profile of the
engine process in Go's pprof format. It covers the engine only: the Bun
harness or the host is another process.

- `run` writes the profile when the run ends.
- `host` writes it when the host's connection ends, or when the engine
  gets SIGTERM or SIGINT.
- A profile file that cannot be created fails the command before it opens
  the bundle. `host` then refuses the host with `engine_refused`.

A Bun host passes the flag in `connect()`'s `engineFlags`. This fragment
shows the option only:

```ts
await connect({ engine, bundle, workdir, engineFlags: ["-cpuprofile", "/tmp/engine.pprof"] });
```

Read the profile with Go's pprof tool:

```sh
go tool pprof -top /tmp/engine.pprof
```

## Work on the command

This part is for contributors who change the command, its tests or its
benchmarks.

### Files

| File | What it holds |
|---|---|
| `main.go` | The subcommand switch, the version, the flag parser that takes flags after the positional argument, and `-cpuprofile` |
| `build.go` | `build` and `verify`, through [internal/bundle](../../internal/bundle/README.md) |
| `runcmd.go` | `run`, through [wl](../../wl/README.md), and the outcome's JSON form; the resource store's flags and `-identity`, which `host` shares, and the store they open |
| `selfcheck.go` | `selfcheck` and its three probes |
| `host.go` | `host`, through `wl` in host mode |
| `remote.go` | The remote dispatch flags of `run` and `host`, and the token's read from the environment |
| `plugin.go` | `plugin`: its configuration, its checks, and the go-plugin server of [internal/host](../../internal/host/README.md) |
| `protect_linux.go`, `protect_other.go` | The guarded plugin's process protection on Linux, a no-op elsewhere |
| `umask_unix.go`, `umask_other.go` | `plugin`'s umask of `0077` on Unix, and its refusal on other systems |
| `rss_linux.go`, `rss_darwin.go`, `rss_other.go` | The engine's current resident set size, for `engine_recycle_rss`: `VmRSS` on Linux, `task_info` through cgo on macOS, and an error elsewhere |
| `*_test.go` | The tests and the benchmarks ([Tests](#tests), [Benchmarks](#benchmarks)) |
| `testdata/` | The synthetic sync folders and the Bun hosts of the tests ([Test data](#test-data)) |

## Tests

Most tests need Bun 1.4.3 in `WL_BUN` and the build helper's
dependencies. Without `WL_BUN` they skip, unless `WL_REQUIRE_BUN` is set,
as in CI. [Run the tests locally](../../docs/ci.md#run-the-tests-locally)
gives the setup.

| File | What it checks |
|---|---|
| `main_test.go` | The version output, the link-time version, the usage errors and `selfcheck`. `build` and `verify` end to end: the fixture of `internal/bundle`, built as a directory and as an archive, gives one digest. `verify` confirms it against the release manifest, a changed file fails verification, and `build` does not overwrite an archive. |
| `runcmd_test.go` | `run`'s usage errors, which exit with status 2. Arguments, a bundle or a profile file that do not open exit with status 1, and print nothing on standard output. A synthetic folder's flow, run `warm` and `fresh`, reads a host's secret through its arguments. A run that succeeds exits 0 with its result, trace and CPU profile, a run that fails exits 1, and a run without the harness runtime does not start. |
| `runcmd_test.go`, the reference rule | A flow that computes a reference succeeds without `-refuse-computed-references` and fails with it, the error naming the reference. |
| `runcmd_test.go`, the hello bound | A negative `-harness-hello-timeout`, or one that is not a duration, is a usage error. With a bound of 1 ms, which no harness process meets, a run exits with status 1, `warm` and `fresh`, and the error names the setting. |
| `runcmd_test.go`, the resource store | On `-resource-store memory`, each run starts without the state the last one wrote. An unknown store, `redis` without `WL_REDIS_URL`, an unreachable Redis or Sentinel, and URLs that do not parse do not start; each runs in an engine process of its own, whose whole standard error holds no password. With `WL_TEST_REDIS_URL` ([wl/redisstore](../../wl/redisstore/README.md#tests)), two engine processes on one Redis share the state: the second's create is refused as taken, and it reads the first's value. |
| `remote_test.go`, the flags and `run` | `TestRemoteFlags`, without Bun: the token comes from its variable, unset once read, and `-remote-windmill-reads` needs no target. A missing token, and another flag without `-remote-windmill`, are refused, naming no value; `run` unsets the variable even when it fails. |
| | `TestRunRemoteWindmill`, with Bun and the stock client: `run -identity` on `wl/testdata/remote` sends every request to a stand-in, in the identity's workspace, with the token. The run, and a dispatching root script's, report `may_have_mutated`; no token is printed; a root as a pattern fails. |
| `host_test.go`, `argsfile_test.go`, `readcache_test.go`, `tracedetail_test.go`, `foreign_test.go`, `remote_test.go`, `resultpolls_test.go` | Host mode end to end, on the Bun host `testdata/host/host.ts` ([Host-mode tests](#host-mode-tests)) |
| `plugin_test.go`, `runoptions_test.go`, `drain_test.go`, `broker_test.go`, `harnessenv_test.go`, `processonly_test.go`, `lifetime_test.go` | `plugin` end to end, through `wl/plugin` ([Plugin tests](#plugin-tests)) |
| `runendanswer_test.go` | The run-end answer of a host plugin's `onRunEnd`: through `plugin` and `wl/plugin` ([Plugin tests](#plugin-tests)), and in host mode on `testdata/pluginhost/host.ts` ([Host-mode tests](#host-mode-tests)) |
| `codebaseplugin_test.go` | A bundle whose plugin esbuild built from `internal/bundle`'s fixture `testdata/codebaseplugin`: a codebase script, and a file of a codebase entry outside the folder. `run` of its flow returns the value that the plugin's wrapper put into the host-provided module, made with the entry's path alias, `define` and asset (`TestRunCodebasePlugin`). Host mode on `testdata/pluginhost/host.ts`: `TestHostBundledCodebasePlugin` ([Host-mode tests](#host-mode-tests)) |
| `parts_test.go` | A bundle of three [parts](../../docs/glossary.md#part): host mode on `testdata/pluginhost/host.ts` and `host -check-bundle -part` ([Host-mode tests](#host-mode-tests)), and `run -part` (`TestRunCommandParts`). A part's root runs. A missing or unknown part, another part's root, an unknown root, an invalid kind, `-part` twice and a check that fails do not start, and start no harness process; without a part, the digest is checked before the kind. The configuration's `part` (`TestPluginConfigPart`), and a run through the plugin command (`TestPluginPart`) |
| `memory_test.go` | What `warm` step modules cost a host process ([Memory tests](#memory-tests)) |
| `realm_test.go` | What native invocations leave in a long-lived Bun process ([Native realm tests](#native-realm-tests)) |
| `retain_test.go` | `TestSettledRunLetsGoOfItsValuesOnHosts`: on the plain host and on the plugin host, a run's step results are unreachable once the run has settled, while the runtime and its host go on |
| `bench_test.go`, `bench_large_test.go`, `bench_embed_test.go`, `benchfresh_test.go` | The benchmarks, and the tests that keep them working ([Benchmarks](#benchmarks)) |

### Test data

| Directory | What it is |
|---|---|
| `testdata/hostfolder/` | A synthetic sync folder and its host contract (`contract.yaml`). The tests build it once with `bundle.Build`. |
| `testdata/hostlib/` | `tenant.ts`, a host-provided module outside the sync folder. It is the `relative_path` of a codebases entry, whose script `f/hostout/read.ts` imports it. |
| `testdata/host/` | `host.ts`, a Bun host that embeds the SDK and registers its instances of the folder's host-provided modules. It serves its callers over HTTP on a Unix socket, and submits each run inside the caller's tenant scope. With `WL_SKIP_ARGS_FILE=1`, it connects with `skipArgsFile`, with origins in `WL_FOREIGN_WINDMILL`, with `foreignWindmillOrigins`, and with `WL_IDENTITY` set to a JSON object, with that `identity`. |
| `testdata/haltfolder/`, `testdata/halthost/` | A two-step flow `f/repro/prefix`, and a Bun host that `bun run` starts, for `TestHostRunHalts` |
| `testdata/pluginhost/` | A Bun host that `bun run` starts, for the bundled-plugin host tests: a reconnect, one connect, two releases at one path, runs with data, runs whose plugin answers their end, and runs with the host's own instance of a host-provided module. It also serves a part of a bundle with parts, from changing options, other directories and a second copy of the SDK, tries the refusals of the `part` option, and runs the check of an earlier release's SDK |
| `testdata/memhost/` | A Bun host for the memory tests: it answers its resident set and peak (`/rss`) and the outcome of runs that it submits (`/run`) |
| `testdata/memory/` | `closure.package.json` and `closure.bun.lock`, which pin the packages of `TestModuleMemoryClosure`'s closure |
| `testdata/benchhost/` | `host.ts`, the benchmarks' warm host; `inproc.ts`, the in-process side of `BenchmarkEmbedder`; `threadcpu_darwin.c`, which reads CPU time by thread on macOS |

The [host-provided modules](../../docs/glossary.md#host-provided-module)
of `testdata/hostfolder/` are:

- `f/host/scopes.ts`, which holds the tenant scope;
- `f/host/pool.ts`, a pool of leases that the host releases at a run's
  `onSettled`;
- `../hostlib/tenant.ts`, outside the sync root;
- `f/host/lazy/a.ts` and `f/host/lazy/b.ts`: `a.ts` imports `b.ts` while
  it loads, and `b.ts` imports `a.ts` back only from a function.

### Host-mode tests

How these tests run:

1. The test compiles `testdata/host/host.ts` with `bun build --compile`.
2. The host's engine is the test binary itself: `TestMain` runs the
   command when `WL_TEST_ENGINE` is `1`.
3. A supervisor runs the host, and restarts it only when it exits.

| Test | What it shows |
|---|---|
| `TestHostScopesThroughAHostProvidedModule` | 16 concurrent runs, each in its own tenant scope, read their scope through the host-provided module, through the shim that the build generated: 16 of 16. A separately bundled copy of the module reads nothing. |
| `TestHostScopesThroughACodebaseScript` | `f/hostcb/cb_scope.ts`, a CommonJS codebase script, imports `f/host/scopes.ts`, which resolves to the module's generated shim. It reads the host's scope in 16 of 16 concurrent runs on Bun's CommonJS loader, and reads `Bun.env` through the env rewrite. |
| `TestHostScopesThroughAnOutsideModule` | `f/hostout/read.ts`, a codebase script, reads the host's scope through `../hostlib/tenant.ts`, a host-provided module outside the sync folder, in 16 of 16 concurrent runs. |
| `TestHostCodebaseAsset` | The codebase script `f/hostcb/cb_asset.ts` reads its asset, which the SDK extracted into the host's working directory, by a relative path and beside its module. It also reads the `args.json` that the engine wrote there. |
| `TestHostWorkdirRefusedBySDK` | The SDK refuses to connect with `workdir_mismatch` for a directory other than the host's own, and with `workdir_not_writable` for a read-only one. |
| `TestHostWorkdirRefusedByEngine` | The test plays the host: it starts `windmill-lite host` with a socket pair as file descriptor 3, and none as 4. It checks the welcome in the host's own working directory and the refusals `workdir_mismatch` and `workdir_not_writable`. It checks `engine_refused` for a bad bundle or store: an unknown store, or Redis without `WL_REDIS_URL`, unreachable, or with a bad URL, never showing its password. A malformed plugin selector gets `plugin_mismatch`; a usable one is welcomed. |
| | Each `-identity` file that does not open, or is not an identity (null, a second value, a null field, a key in another case), gets `engine_refused`; a usable one is welcomed. |
| `TestHostWorkdirRefusedByEngine`, origins of a real Windmill | It checks `engine_refused` for a `-foreign-windmill` origin with user information, a query or a fragment, or whose host the harness's URL parser refuses. Neither the refusal nor the engine's output shows the origin. |
| `TestHostDrain` | `drain` refuses a new run (`draining`), and waits for the run in flight, which completes. The host lives on. |
| `TestHostDrainAfterALargeOutcome` | A drain that starts while a run with a 3 MiB outcome is in flight (`f/host/big`) ends only after that run's caller has its whole outcome. |
| `TestHostRunSettled` | A step that its timeout abandons runs on: the run's outcome comes at about 1 s, and its `onSettled` at about 1.5 s, in the run's own tenant scope. A run that abandons nothing settles with its outcome. |
| `TestHostPassedDeadline` | A deadline that has already passed, which the SDK sends as 0 for a negative one, ends only its run, canceled with its cause: the hard deadline of a flow and of a root script, and a flow's pre-write deadline. The next run succeeds, and the host is never restarted. |
| `TestHostScriptOutcomeWithDeadline` | A root script's run that fails on its own, before its step or in it, ends `failure` with no cause, though its deadline is far off. A run past its deadline ends `canceled`, cause `deadline`, and one that the host cancels, with no deadline, cause `canceled`. Every run keeps its stored failure value: its own error, before its job or in it, or the killed job's `ExecutionErr` when the cancellation stopped its job. |
| `TestHostScriptRun` | A root script runs as a script job. A run of no target is refused. |
| `TestHostIdentity` | The SDK's connect `identity` reaches every job's environment, through `-identity`, in `f/host/identity`. A run's own `identity` replaces the fields it sets for that run. An identity field that is not a string refuses the run, and the next run on the same host succeeds. The host is never restarted. |
| `TestHostLazyImportCycle` | Two host-provided modules, whose cycle closes only through an `import()` inside a function, build. The root script `f/host/lazy_cycle.ts` reads both through their shims, gets `["ab", "ab"]` from the host's instances, and each module loads once in the process. |
| `TestHostFacade` | A step reads a variable of the bundle through the job API, at the `BASE_URL` that its invocation carries. |
| `TestHostRecycleModules` | The modules recycle trigger trips once a second module loads, in `health()` and `onRecycle`. |
| `TestHostRecycleRetired` | The retired-entry recycle trigger trips once the host's count of pooled entries that retired and were not released passes its maximum, in `health()` and `onRecycle`. The host lives on. |
| `TestHostPluginCases` | The cases of `conformance/plugins/hooks.yaml` in host mode, answered over `host_call` by the host's case plugin (`WL_PLUGIN_CASES`), except those with a `pool` of their own (`PluginCase.RunsHost`), which run in `go test ./wl`. Each run carries its own hooks and budgets in its run frame, and every hook runs in the run's tenant scope. The sites that ran come from the trace that the plugin's `onRunEnd` got. The plugin's report file (`WL_PLUGIN_REPORT`) shows every run settling after its hooks. |
| `TestHostBundledPluginCases` | The same cases with the case plugin built into the bundle and no `plugin` option: the SDK loads the bundle's plugin, and every case and every run's settlement hold. |
| `TestHostBundledPluginFetchOrder` | A `fetch` wrapper that the bundle's plugin installs at load reaches an ordinary step and not a native one: the SDK loads it after the runtime's hooks, as a spawned harness does. |
| `TestHostBundledCodebasePlugin` | A bundle whose plugin esbuild built, a codebase script or a file outside the folder, through `connect()` with no `plugin` option and the host's own instance of the host-provided module. In 16 concurrent runs, the plugin's wrapper puts each run's value into that instance, made with the entry's path alias, `define` and asset. The step and the host's own code both read it. |
| `TestHostReconnectKeepsNativeFetch` | A host that connects on a bundle whose plugin wraps `fetch` at load, closes, and connects again on a bundle with no plugin: the native step never gets the wrapper, which the ordinary step still goes through. |
| `TestHostRunData` | The `data` of three concurrent runs reaches the bundled plugin's `around` wrapper as `wl.run.data`, each run's own, or `undefined` for the run without; an intercept hook reads its run's data. A run that a hook submits through the host with no `data` reads none, in its unwrapped step and its `onSettled`. Once every run has settled, the host holds no run's data. |
| `TestHostRunEndAnswer` | The bundled plugin's `onRunEnd` answers by each run's `data`. The SDK's run result has the answer of a successful run and of one whose deadline had passed, `null` for an answer of null, and no `answer` field for a run whose hook returns warnings alone. |
| `TestHostReconnectKeepsHostFetch` | A host with no bundled plugin that wraps `fetch` itself between two connections: the second connection's native and ordinary steps both go through its wrapper. |
| `TestHostVerifiesBundleBeforePlugin` | The bundle's plugin runs on the bundle as built, with no `-digest` pin, a matching one, or an empty `-digest=`. With a pin that the bundle does not match, also after `-data --`, or once another file of the bundle changes, `connect()` rejects with `bundle` and the plugin never runs. |
| `TestHostCheckBundle` | `host -check-bundle` exits 0 or 1 for a matching digest, a pin, an empty pin, a pin after `-data --`, another digest, an archive and another engine version. |
| `TestHostCheckBundleParts` | `host -check-bundle` with `-part` exits 0 for a part of the bundle, and 1 for no part, an unknown part, and a part of a bundle without parts, naming the bundle's parts. A bundle with parts needs `-host-parts`; one without takes it or not. |
| `TestHostPartLegacyCheck` | The check that a host SDK of an earlier release runs, with the part among its flags and no `-host-parts`, fails, so the plugin module it would then import never loads. With `-host-parts`, the same check passes and the import runs. |
| `TestHostParts` | Each part of a bundle of three, in a host process of its own, loads its own plugin part, named otherwise, and none of another part's: provider, `around` wrapper, `onRunEnd`, `fetch` wrapper and imported module. A part without a plugin part never loads the plugin module, and takes the host's `plugin` option. A run of another part's root is refused as an unknown path's is. A second `connect()` may take the same part of the same bundle. |
| `TestHostPartRefusals` | `connect()` refuses with `options` before the plugin loads. It refuses no part for a bundle with parts, an unknown part, a part that is not a string, and a `plugin` option beside the part's plugin part. It refuses a part of a bundle without parts, and a module that the part does not list. `engineFlags` that set the part again, in four spellings, fail the engine's check (`rejected`). |
| `TestHostPartFlagValue` | A bundle without parts connects with the `engineFlags` `-data -part`, whose second word is `-data`'s value. |
| `TestHostPartDirs` | One part served three times in one process. The first two connects start at once, with the part's setup held: one through options whose `bundle` changes after its first read, and one from a second SDK copy on a bundle copy elsewhere. A third connects on the copy. The bundle option is read once, and the plugin module and its part's function run once, while held and after. |
| `TestHostOverlappingPluginStarts` | Of two overlapping connects on one bundle path with different plugin bytes, the later is refused before it changes anything in the process, and the earlier still serves a platform call. |
| `TestHostRefusesStalePluginRelease` | After a second release, with another plugin file, replaces the bundle at the same path, a reconnect in the same process rejects with `bundle`, asking for a restart. |
| `TestHostSurvivesADetachedRejection` | One detached promise rejection does not end the host. Health counts it. |
| `TestHostNeverSettlingStep` | After one run's step times out, the other run's next step completes, a new run succeeds, and health reports one abandoned invocation. The host is never restarted. |
| `TestHostChildUnderBackpressure` | A step fills the host's socket, starts a child process and blocks the event loop. Its timeout still kills the child, which the host announced on the child channel. |
| `TestHostWatchdog` | A step spins forever, with a second run active. The engine kills the host within `killAfter` plus 1 s and names both runs. The second run's caller sees the exit, and a run on the restarted host succeeds. |
| `TestHostWatchdogFiniteCPU` | A step computes for 2 s, with `killAfter` 1 s and a step timeout of 10 s. The engine kills the host after about 1 s, and a run on the restarted host succeeds. With the watchdog off, the step completes. |
| `TestHostResourceRelease` | A step holds a lease of `f/host/pool.ts`, and uses it after its timeout abandons it. The host releases the run's leases at its `onSettled`, which comes only after the step's last use. |
| `TestHostVersionPairing` | An SDK stamped with another release (`bun run --define WL_RELEASE`) is refused with `version_mismatch` by an engine stamped through `WL_TEST_ENGINE_VERSION`. The SDK refuses a welcome from an engine of another release that does not check. The engine's own release is welcomed and runs. |
| `TestHostStaticIntercept` | The static form of the intercept hook, through the run frame |
| `TestHostStepLatency` | Reports the latency of each step in host mode |
| `TestHostReadCacheOption` | The SDK's `readCache` reaches the engine: the run lists the read-cache deviation, and without the option it does not. |
| `TestHostRefuseComputedReferencesOption` | The SDK's `refuseComputedReferences` reaches the engine: the run lists the reference rule's deviation, D27, and without the option it does not. `f/host/refs`, which computes a reference, succeeds without the option and is refused with it. |
| `TestHostResourceStoreOption` | The SDK's `resourceStore` of kind `memory` reaches the engine, and the run lists the memory store's deviation, as it does without the option. |
| `TestReadCacheHostCalls` | On the plugin host, the read cache makes one call of the plugin's hook for each run and path, and every step sees the first read's value. Without it, each read is a call, as on Windmill. A value that holds `$WM_JOB_ID` resolves for each step's own job either way. |
| `TestHostArgsFileSharedReader`, `TestHostArgsFileHookReader` | By default, a step that reads `args.json` while the eight-step chain runs reads the chain's latest arguments, and a plugin's `onRunEnd` reads the run's last invocation's arguments. |
| `TestHostForeignWindmillLinks` | The SDK's `foreignWindmillOrigins` reach the host's steps through the engine. On the cases of [wl's fixture](../../wl/README.md#tests), a step's dispatch to the listed loopback server loses the step's own job ids, from the stock client and from a native step, and every other request keeps them. Without the option, every request keeps them. It also needs `WL_WINDMILL_CLIENT`. |
| `TestHostRemoteDispatch` | The SDK's `remoteWindmill` reaches the engine as the `-remote-windmill` flags, with the token in its environment. On the cases of [wl's fixture](../../wl/README.md#tests) `wl/testdata/remote`, the host's steps' dispatches, polls and job reads reach a stand-in for the real Windmill as in `warm`. Each run lists `D25` and its `mayHaveMutated`. |
| | No step's environment, result or host output holds the token. The test host deletes the token's variable before `connect()`, as the SDK's README shows, so neither an ordinary Bun step nor a native one sees it. It also needs `WL_WINDMILL_CLIENT`. |
| `TestHostRemoteReads` | The SDK's `remoteWindmill` with `reads` reaches the engine. On [wl's fixture](../../wl/README.md#tests) `wl/testdata/reads`, in the identity's workspace, the host's steps look each path up on a stand-in once, with the token, and never the bundle's copies. The listing keeps its query, an update stays a local 404, the stock client's listing and `setState` get real answers' shapes, the run lists `D26` alone, and no step's environment or result holds the token. It also needs `WL_WINDMILL_CLIENT`. |
| `TestHostSkipArgsFile`, `TestHostSkipArgsFileOption` | The engine leaves `args.json` out only for a bundle with no reader whose host opted in. The SDK's `skipArgsFile` reaches the engine. |
| `TestHostResultPollsOption` | The SDK's `resultPollsForAllJobs` reaches the engine: on the result-polls fixture's flow, a step's polls of its run's jobs get the recorded answers, and without the option they answer 501, which fails the step. |
| `TestHostArgsFileReaders` | Steps that read `args.json` through a host-provided module, or by a file name that they build, read their own arguments back. |
| `TestPluginTraceDetailHost` | The plugin's `onRunEnd` gets the trace detail that it declares through `WL_BENCH_TRACE`: the whole trace by default and for `full`, the run's own fields for `summary`, and its id and status for `none`. |
| `TestHostCPUProfile` | `-cpuprofile`, passed among the SDK's engine flags, writes a whole profile of the engine once the host exits, and none before. |
| `TestHostRunHalts` | On one connection, the halt host runs `f/repro/prefix` with `haltAfter` its first module, then without. The first run ends `halted` after one module, and the second succeeds after two. A malformed halt is refused, and the next run succeeds. |

### Plugin tests

`plugin_test.go`, `runoptions_test.go`, `broker_test.go`, `harnessenv_test.go`, `processonly_test.go`, `runendanswer_test.go` and `lifetime_test.go` launch the test binary as the engine through
`wl/plugin`'s `ClientConfig`, with its SHA-256 and a literal environment
in which `WL_TEST_ENGINE` is `1`, and call it through `plugin.Client`
over go-plugin's connection. `supervisor_test.go` runs `wl/plugin`'s
`Supervisor` on that engine. The tests build their bundles from
synthetic folders in the test files, and `processonly_test.go` from wl's
synthetic fixture `wl/testdata/processonly`.

`drain_test.go` starts the engine as go-plugin would, connects to the
socket that its handshake line names, and so sees its exit status and can
signal it.

| Test | What it shows |
|---|---|
| `TestPluginDeadlineOnlyItsRun` | While a run is in its step, which signals its entry and waits for the test's release, one with `deadline_ms` 0 ends `canceled` with the cause `deadline`, and the first, released, succeeds. A run without `deadline_ms`, whose call has no deadline either, runs to its end. |
| `TestPluginDeadlineFromReceipt` | In the test's own process, a server whose clock stamps the receipt 10 s early ends a run with `deadline_ms` 5000 `canceled` with the cause `deadline`, and one stamped now succeeds. |
| `TestPluginScriptRun` | A root script's run with `deadline_ms` 0 ends `canceled` with `may_have_mutated` false. A script that fails after a write ends `failure` with `may_have_mutated` true. `pre_write_deadline_ms`, `hooks`, `write_capable`, a trace level and `limits` refuse a script's run, naming the field, and a script reads the run's own identity. |
| `TestPluginCancelReason` | `Cancel` ends a run in flight `canceled`, with the cause `canceled` and an error that names the reason and the canceler. An id of no run answers `NOT_FOUND`. |
| `TestPluginErrorCodes` | `UNAVAILABLE` for a run while the engine starts. `ALREADY_EXISTS` for a second run with the id of a run in its step. `NOT_FOUND` for a path that names no flow or root script. `INVALID_ARGUMENT` for the request's other refusals, such as unknown fields at the top or in `identity`, `limits` or a resource, and selectors that are `null` or followed by more JSON. |
| `TestPluginDispatchedID` | The id of a run that a step dispatched refuses a run with `ALREADY_EXISTS` and the `RUN_NOT_STARTED` detail. One run is dispatched to start in a day, which the test cannot outlast, so it waits for its start; another runs its step. The second then goes on to its end. |
| `TestPluginServesBundle` | With the runtime's open held by the engine's test hook (`WL_TEST_PLUGIN_HOLD_OPEN`), the engine has completed the handshake, health answers `NOT_SERVING` and `GetBuildInfo` `UNAVAILABLE`. Released, health answers `SERVING`, and `GetBuildInfo` returns `wl`'s build information with the labels, the configuration's digest and the protocol version. With a Bun that cannot start a harness process, the engine serves without a warm start; with one, it never serves, and exits with status 1 after the handshake, naming the warm start. |
| `TestPluginShutdownWhileStarting` | go-plugin's shutdown call, with the runtime's open held, ends the engine within 10 seconds of the call's start. With the runtime opened and the engine held before it serves (`WL_TEST_PLUGIN_HOLD_PUBLISH`), the engine closes the runtime, whose temporary data directory is then gone, before it exits. |
| `TestPluginHealthMethods` | `Check` and `List` answer the engine's state for the three names, while it starts and once it serves. Another name answers `NOT_FOUND` to `Check` and `SERVICE_UNKNOWN` to `Watch`. A `Watch` opened while the engine starts receives `NOT_SERVING`, then `SERVING`, then `NOT_SERVING` after SIGTERM, which the test sends to the process id that the engine's test hook writes (`WL_TEST_PLUGIN_PID`). |
| `TestPluginNonRootFlow` | A flow that only a root calls by path runs, as `wl`'s `Runtime.Run` runs it. |
| `TestPluginRemoteWindmill` | A matched dispatch reaches a stand-in with the token from `token_env`, and the run has `may_have_mutated` and `D25`. An unmatched target keeps the 501, as does a dispatch with `reads` alone, whose reads reach the stand-in (`D26`). `config_digest` is the file's, and no report or output holds the token. A `token` field, a missing or unknown field, a negative timeout and an unset variable refuse the start; a root pattern or a URL query fail it later. |
| `TestPluginRefusalDetail` | Each of those refusals, the one while the engine starts included, carries the `RUN_NOT_STARTED` detail, so `Client.Run` reports `ErrNotStarted`. A run that started and failed, or was canceled, answers its result. |
| `TestPluginBrokerHooks` | A configuration with a provider set to `broker` starts. Through `RunWithHooks`, the provider's mandatory site gets the answer of the run's hooks, and so does an interception. |
| `TestPluginRemoteGuard`, `TestProtectEngine` | The plugin refuses an unlisted version and serves a listed one. An edition alone requires `server_version` and a successful workspace check. On Linux a child can read its parent's initial environment before protection and gets permission denied after it. |
| `TestPluginTokenBoundDrains` | With the bound of gone tokens lowered to 2 (`WL_TEST_PLUGIN_TOKEN_BOUND`), the engine serves after one `gone` answer, and after the second answers health `NOT_SERVING` and names its bound on standard error. |
| `TestPluginConfigHarnessHelloTimeout` | The command's decoding alone: `harness_hello_timeout_ms` in milliseconds is the runtime's `HarnessHelloTimeout`, and 0 or no field leaves the runtime's default. A negative value, one past what a duration holds, a string and a fraction refuse the configuration, naming the field. |
| `TestPluginHarnessHelloTimeout` | With `harness_hello_timeout_ms` 1 and a warm start, no harness process says hello in time: the engine exits with status 1 after the handshake line, naming `Options.HarnessHelloTimeout`. |
| `TestPluginConfigRefusals` | Settings in milliseconds beyond what a duration holds, and negative `drain_timeout_ms`, `harness_hello_timeout_ms` and `engine_recycle_rss`, refuse the start, naming the field. A socket directory that is a file ends the engine with status 1 and no handshake. A bundle that a test hook replaces with another after its check does not open: the engine exits with status 1 after the handshake line, which a test hook delays (`WL_TEST_PLUGIN_DELAY_HANDSHAKE`) past the failing open's time. |
| `TestPluginSecretsByReference` | A secret's value comes from `value_env` and reaches the step that reads it, but no stderr line or build information. Two variables may name one environment variable. The configuration's digest changes with the reference's name, not with the value. An unset variable, a secret `value` and a store's `url` refuse the start without the value. |
| `TestPluginHarnessEnvSecrets` | A step reads each `harness_env` entry: a value, an empty one, and a secret by `value_env` that two entries and a variable share. One whose `value_env` is `TZ` gets the engine's, which the engine then unsets. The secret is in no stderr line or build information. A secret `value`, a reserved name, both or neither field, an empty `value_env`, a `null`, an unset reference, a bad `process_only` and a process-only `BASE_URL` or base name refuse the start. |
| `TestPluginProcessOnlyEnv` | Process-only `BASE_INTERNAL_URL`, the origin of a loopback stand-in for the real Windmill, `WM_TOKEN`, a secret by `value_env`, and `WM_WORKSPACE`. A step's dispatch through the host-provided module, and the plugin's `resource` hook, reach the stand-in with the token, under the invocation's and the process's workspace. The step's own client reads the configured variable through the facade. No path, child or worker of the step shows the entries' values, and no output holds the token. |
| `TestPluginHarnessEnvSecretMasked` | The bundle's host plugin prints a secret entry at load, throws with it in a rewrite and returns it in a warning and an answer: the run results and the engine's whole standard error hold `[secret]` instead. A step's run returns the secret, and its trace the mask; a failed run's result holds the mask. A plugin that throws with a quoted secret at load, or declares it as a branch, fails the start, with the secret in no form. |
| `TestPluginHarnessEnvSecretBoundaries` | Four secrets by reference, each the words that the command, the runtime or the server put beside a text, and what follows them. The cases: a reference not set after the secrets resolved, a warm start whose Bun is missing, the Cancel of an id of no run, and the drain after a replacement fails to start. The refusal names its entry; the status and standard error hold no secret. |
| `TestPluginOptionsMaskRefusal` | The command's resolver alone: a reference not set after a secret resolved, whose message would make that secret, is refused naming its entry and with no secret. |
| `TestPluginPoolRecycleTriggers` | `pool.recycle`'s two triggers reach the pool. With `held_age_ms`, once the bundle's plugin reports an age at the bound, the next runs reach a new process, and standard error says why the first left. With `unsettled_run_ms`, once a run's `onRunEnd` never returns past the plugin timeout, the next runs reach a new process. A negative value of either refuses the start, naming the field. |
| `TestPluginSocketPrivate` | Started under the umask `0027`, the engine serves on a socket of mode `0700`, and a step creates a file of mode `0640`. |
| `TestRunnerResultPolls` | `result_polls_for_all_jobs`, through `Client.Run` on the result-polls fixture: on, the run gets the recorded answers; off, the default, the polls answer 501, which fails the step. |
| `TestPluginConfigRefuseComputedReferences` | `refuse_computed_references`: `true` sets the runtime's `RefuseComputedReferences`, and `false` or no field leaves it off. |
| `TestPluginHandshakeFirstLine` | With a configuration whose warm start starts a harness process, go-plugin's handshake line is the first line of the engine's standard output. |
| `TestPluginHandshakeUnwritable` | With a standard output open read-only, the engine exits with status 1 within 30 seconds, naming the handshake line. |
| `TestPluginDrainOnSIGTERM` | While a run waits in its step for the test's release, SIGTERM makes health answer `NOT_SERVING`, and a new run answers `UNAVAILABLE` with the `RUN_NOT_STARTED` detail, naming draining, while the first call is still in flight. Released, the first run succeeds, and the engine exits with status 0. |
| `TestPluginDrainTimeout` | With the drain's timer in the test's hands (`WL_TEST_PLUGIN_DRAIN_TIMER`), the drain asks for `drain_timeout_ms`, 12345. Until the timer fires, a run whose step is never released is still in flight. Once it fires, the run ends `canceled` with the cause `closing`, which its caller receives, and the engine exits with status 0. |
| `TestPluginEngineRecycle` | With the open held until a `Watch` is open and the samples in the test's hands (`WL_TEST_PLUGIN_RSS_TICKS`), two samples of the real resident set over an `engine_recycle_rss` of one byte drain the engine: the `Watch` receives `SERVING`, then `NOT_SERVING`. A new run answers `UNAVAILABLE` (draining), the run in flight succeeds, and the engine exits with status 0, naming the trigger. |
| `TestPluginDrainWhileStarting` | SIGTERM while the open is held: released, the engine never serves, and exits with status 0. |
| `TestPluginDrainDispatchedRun` | A run that a step dispatched, with no `Run` call in flight, goes on through a drain. The test releases it once the engine says that the drain waits for it; its step ends, the runtime closes only after (`WL_TEST_PLUGIN_CLOSE_MARK`), and the engine exits with status 0. |
| `TestPluginDrainDispatchedTimeout` | A dispatched run whose step is never released: once the drain's timer fires, the runtime's close cancels it, and the engine exits with status 0, saying that the drain's time is up. |
| `TestPluginDrainAtPublication` | SIGTERM while a test hook holds the engine just before it serves (`WL_TEST_PLUGIN_HOLD_SERVE`): the engine never serves, a run answers `UNAVAILABLE` (draining), and it exits with status 0. |
| `TestPluginDrainAnswerGrace` | A test hook holds one call from answering (`WL_TEST_PLUGIN_HOLD_ANSWER`). Once the drain's time is up, the other call's caller receives `canceled` (cause `closing`), and the engine exits with status 0 after the 2 seconds' bound, reporting the call that did not answer. |
| `TestPluginWatchTransition` | A `Watch` opened while the engine serves receives `SERVING`, then `NOT_SERVING` after SIGTERM, and ends with the engine. |
| `TestPluginReplacementFailure` | The engine's Bun is a fake that runs the real one until the test creates a marker file. With the marker, a canceled run whose step ignores its cancellation taints the only process, and the next run needs a replacement, which fails to start. The engine drains, naming the failed start, a `Watch` ends with `NOT_SERVING`, and the engine exits with status 0. |
| `TestEngineRSSTrigger` | The memory trigger trips at the second consecutive sample at or over its threshold, and never on samples that alternate around it. |
| `TestEngineRSS` | After the test has touched 256 MiB of an anonymous mapping and unmapped it, the resident set that the engine reads agrees with `ps`'s, not with the peak. |
| `TestPluginFlowRequest` | A flow run's `intercept` stands in for its module, `trace` gives the `summary` and `full` traces of a host plugin's run-end hook, and the run's own `variables` replace the runtime's. |
| `TestRunnerPinnedState` | The pool's module recycle threshold is one, so a process trips when a second distinct script is dispatched to it. Two concurrent runs of a flow of three scripts each keep their process with `pin`, and with `pool.pin_runs`: the bundle's host plugin holds each run's state whole. One unpinned run, the control, runs its third step in the replacement process, without that state. |
| `TestRunnerLimits` | With `max_in_flight` 2, no more than two of four parallel branches are inside at once while the test holds them, and the result's deviations list the cap ([D15](../../docs/design/0001-equivalence-contract.md#5-named-deviations)). Without it, all four are inside together. Arguments past `max_args_bytes`, and a negative limit, refuse the run. Stored values past `max_held_bytes` latch `run_memory_limit`, and a reservation past the byte budget fails its step with a `RangeError`. |
| `TestRunnerBytesTotal` | Under a `bytes_total` of 64 MiB, a second run's reservation of 48 MiB rejects in its step while the first holds 48 MiB, and a third run's succeeds once the first's step has settled. A negative total refuses the start. |
| `TestRunnerRunData` | The bundle's host plugin reads each concurrent run's own `run_data` in its `around` wrapper, a root script's included, and undefined for a run without it. Data that is not JSON refuses the run. |
| `TestRunnerRunEndAnswer` | `RunResult.answer` holds the JSON text of the bundle's host plugin's answer for a successful, a failed and a canceled run, `null` for an answer of null, and nothing for warnings alone or a root script's run. A run's hooks on the broker add their `on_run_end` warnings, and their answer is ignored. |
| `TestRunnerMaxLive` | A `pool.max_live` of 1 with a `pool.max` of 2 refuses the start, naming the bound, and a `max_live` of 2 serves runs. |
| `TestRunnerForeignOrigins` | A step's dispatch to the loopback origin that `foreign_windmill_origins` lists loses its `parent_job` and `root_job`, and the same dispatch to another origin keeps them. An origin with the path `/api` refuses the start. |
| `TestSupervisorAdmissionRefusesWrongBundle` | The supervisor pins the build identity of one bundle, and the configured path then holds another. Each launch is refused at its admission, naming the pinned bundle's digest, and no [generation](../../docs/glossary.md#generation) serves. With the pinned bundle back at that path, a later launch is admitted and runs a flow. |
| `TestSupervisorAdmissionConfigMismatch` | A configuration that differs from the pinned one only in `identity.workspace` has another digest, so the supervisor refuses each launch at its admission, naming both digests. The pinned configuration is admitted. |
| `TestSupervisorWithdrawsOnNotServing` | SIGTERM makes the engine answer `NOT_SERVING`, and the supervisor withdraws the generation. Its call in flight, held in its step by the test, completes once released. A call made after the withdrawal waits, then runs on the next generation, whose engine is a new process, once the first process has gone. |

### Memory tests

`memory_test.go` runs `testdata/memhost/host.ts`, compiled, under the
supervisor of the host-mode tests. It builds generated sync folders with
`bundle.Build`, each in three layouts:

| Layout | What runs |
|---|---|
| per-script | Each step's bundle inlines its own copy of the shared module. |
| shared-instance | The shared module is host-provided, so the host's one instance serves every step. |
| shared-code | The build's shared code (`Config.SharedCode`): one closure for each build group, compiled once for each process, and an instance of it for each step module. A build that leaves a script on its own bundle (`shared_code_fallback`) fails the test. |

| Test | What it shows |
|---|---|
| `TestModuleMemory` | The public synthetic reproduction of the [shared module code ADR](../../docs/design/0013-shared-module-code.md): six scripts that each import one generated module of 40,000 distinct strings. Per script, each further module costs at least 3 MiB; with one shared instance or with shared code, at most 1.5 MiB. Per script and with shared code, each step counts its own calls in the module's state, as on Windmill. |
| `TestModuleMemoryClosure` | Only with `WL_MEMORY_PROBE` set. The resident set and the peak at connect, with one module, with all 34, with eight concurrent runs, and after a soak of 1,000 runs. With shared code, at most 16 MiB for each further module, and a peak of at most 768 MiB after the soak (`closurePeakBudget`), half of a container limited to 1,536 MiB. |

- `TestModuleMemoryClosure`'s closure has 34 CommonJS codebase scripts of
  about 6.9 MB each. They import one module outside the sync folder, which
  imports mongoose, `windmill-client`, js-yaml, Babel's parser and types,
  and a generated package shaped like an API client.
- The test installs those packages, so it needs the network once. Its
  shared module and the generated package load `node:` built-in modules by
  `import()`, as published packages do.
- It logs each budget on a line of its own:
  `Budget <name>: <value> MiB, at most <limit> MiB`. With
  `WL_MEMORY_VERDICT=median`, it fails on neither, and the caller judges
  the median of several runs, as the `Benchmarks` workflow does.

`WL_MEMHOST_COLLECT` sets the memory host's
[collect trigger](../../harnesses/bun/README.md#collect-garbage). Unset
or empty, the host has no trigger. `<mark>` and `<cooldown>` are decimal
digits:

| Value | The trigger |
|---|---|
| `<mark>` | A mark of `<mark>` bytes, with the SDK's default cooldown and policy |
| `<mark>,<cooldown>` | A cooldown of `<cooldown>` ms as well |
| `<mark>,<cooldown>,<policy>` | A policy as well: `heartbeat` or `idle`. Without one, the SDK's default, `idle`, applies. |

- Any other value, or a mark of 0, stops the host before it starts the
  engine. The value holds no `:`, so a build of the `Benchmarks` workflow
  can set it
  ([Comparing builds on GitHub's runners](../../docs/benchmarks.md#comparing-builds-on-githubs-runners)).
- `/rss` also gives the trigger's collections so far (`collections`, 0
  without the trigger) and how long they took in all, in ms (`collectMs`).
- `TestModuleMemoryClosure` logs them for each layout on a line of its
  own: `<layout>: collections of the collect trigger <n> at connect, …`.

The host reads its own peak: `VmHWM` from `/proc/self/status` on Linux,
and `getrusage`'s peak on macOS. On Linux, `getrusage`'s peak keeps the
peak of the process before its `execve`, the Go test process. A peak below
the resident set fails the test.

### Native realm tests

`realm_test.go` checks what native invocations leave in a long-lived Bun
process: in the host in host mode, and in the `warm` harness otherwise.
Its synthetic flows each run ten native steps that return their argument:

- `f/native/steps`: `bunnative` and `nativets` steps in turn, one of them
  a `nativets` step that imports the embedded client;
- `f/native/varying`: the same, with a `nativets` step that returns its
  argument through a direct `eval` in place of the `bunnative` one.

The probe step `f/native/probe` reads, after a full collection, the
process's count of JavaScriptCore `Script` objects, its JavaScript heap and
its resident set.

| Test | What it shows |
|---|---|
| `TestNativeInvocationsKeepNoScript` | After runs that load every module, 200 and then 400 native invocations leave fewer than 5 more `Script` objects. `f/native/varying` gets a new variable in each invocation from the environment hook ([host hooks ADR](../../docs/design/0008-host-hooks.md)); its 16 runs after the first may keep at most 16 more. |
| `TestNativeVariableNames` | A variable whose name is not a usable identifier, such as `process`, `while`, `WL-DASHED` or a name that is not plain ASCII, gets no `const` ([WR-45](../../docs/semantics/languages.md#wr-45)), so the run returns its input. A variable named `arguments` gets one, so each of 20 runs fails at the step that uses `eval`, with `Cannot declare a variable named arguments in strict mode.` |

CI runs the native realm tests by name, so that a skip fails the job
([docs/ci.md](../../docs/ci.md#the-go-jobs)).

## Benchmarks

Most benchmarks measure the step boundary end to end: synthetic flows run
with the engine in the benchmark's own process, so that the benchmark
reads each run's trace and the engine's CPU time. `BenchmarkArgsFileOps`
measures file writes alone.
[docs/benchmarks.md](../../docs/benchmarks.md) describes each benchmark,
the topologies, the stages and metrics, and how to compare builds. The
recorded baseline is in the
[JSON at step boundaries ADR](../../docs/design/0005-json-step-boundaries.md#baseline).

| Benchmark | File | What it measures |
|---|---|---|
| `BenchmarkStepBoundary` | `bench_test.go` | An eight-step chain, with payloads from 26 B to 4 MiB |
| `BenchmarkHostShapes` | `bench_test.go` | Flows shaped like a host-mode embedder's, 50 to 600 steps |
| `BenchmarkRetainedHeap` | `bench_test.go` | The average net growth of the engine's Go heap per finished run, which can be negative and stays near zero when runs are released |
| `BenchmarkPassThrough` | `bench_large_test.go` | A large value passed on unchanged through steps and subflows |
| `BenchmarkExpressions` | `bench_large_test.go` | Expressions on a large value |
| `BenchmarkRunPeaks` | `bench_large_test.go` | The peak memory of the engine and the host over one run, on Linux |
| `BenchmarkEmbedder` | `bench_embed_test.go` | Twelve workloads on windmill-lite against the same steps in one Bun process |
| `BenchmarkArgsFileOps` | `bench_embed_test.go` | The CPU of writing a step's `args.json` |
| `BenchmarkNativeRealm` | `realm_test.go` | What each native invocation leaves in a long-lived process |

Every benchmark but `BenchmarkArgsFileOps` needs Bun 1.4.3 in `WL_BUN`
and the build helper's dependencies, and fails without `WL_BUN`. One run
of two of them, in one process:

```sh
WL_BUN=/path/to/bun-1.4.3/bun go test ./cmd/windmill-lite -run '^$' \
  -bench 'BenchmarkStepBoundary|BenchmarkHostShapes' -benchtime 3s -count 3
```
