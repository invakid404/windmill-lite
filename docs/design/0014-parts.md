# One package, several parts

**Status:** Accepted · **Topic:** how one bundle serves hosts that run
different roots with different host plugins, so that each host's processes
load only what its own roots use.

A [host contract](../glossary.md#host-contract) can split a bundle into
named [parts](../glossary.md#part). Each part has its own roots, provided
sites and host-provided modules, and uses one part of the bundle's
[host plugin](../glossary.md#host-plugin), or none. A host opens one part
of the bundle. Its processes run that part's roots and load that part's
setup alone, while the bundle stores the code that the parts share once.

## Context

A host contract names a bundle's roots, its provided sites, its
host-provided modules and its host plugin
([IR and loader](0002-ir-and-loader.md#host-contract-and-mandatory-host-provided-call-sites)).
Every host that opens the bundle runs with all of them. Two hosts that
share code but run different roots then fit badly in one bundle:

- **Host A** has three roots, provided sites, host-provided modules and a
  host plugin.
- **Host B** has one root, and no provided sites or plugin.
- **Built as one bundle,** every process of B loads A's plugin. Its hooks
  serve A's runs alone, and they fail B's: a `resource` hook that throws
  latches B's run ([host hooks](0008-host-hooks.md#the-hooks)).
- **Built as two bundles,** the shared code is built, stored and verified
  twice, and the two packages are released apart.

The aim is one package with one plugin module, which each host opens for
its own roots:

- each host selects what it runs, and nothing else runs in its processes:
  not another host's hooks, providers or `around` wrappers, and not what
  that host's plugin does when it loads, such as wrapping `fetch`;
- a host whose roots use no plugin never loads the plugin module;
- a bundle, contract, manifest or host without parts behaves as before.

## Options considered

### The bundle

1. **Two bundles from two contracts.** Each host gets what it needs, but
   the package is no longer one: two digests, two releases and the shared
   code twice.
2. **One program of every part's roots, with the roots filtered per
   host.** A part's provided sites change how its flows compile: a
   mandatory provided site makes its target opaque, and the check of the
   providers is per program. So one program cannot hold two parts whose
   sites differ, and a host would need every part's providers.
3. **One program per part, in one bundle.** Each part compiles as a
   contract of its own; the scripts, the host-provided module copies and
   the plugin are built once for all the parts. This is the decision.

### The plugin

1. **A plugin module per part.** It meets the isolation aim, but splits one
   plugin's shared helpers across modules, and the aim is one module.
2. **One plugin whose hooks read the part at run time.** Every hook must
   guard itself, and what the module does when it loads still runs in
   every host's processes.
3. **One module that maps each part to a function that returns the part's
   plugin.** A process calls its own part's function alone, so a part's
   setup, in its function, never runs in another part's processes. This
   is the decision.

### The selection

1. **A default part,** such as the first. A host that forgets to select
   would load another host's plugin, the failure that parts exist to
   prevent. No reason strong enough for a default was found.
2. **A required selection.** A bundle with parts needs one, and a bundle
   without parts refuses one. This is the decision.

## Decision

### The contract

A host contract with `parts` maps each part's name to the part. It lists
its roots, provided sites and host-provided modules in each part, and none
at the top level. Its top-level `plugin` names the one plugin module, and
each part that uses it names its part of the plugin in `plugin_part`:

```yaml
plugin: f/app/plugin.ts
parts:
  ingest:
    roots: [{flow: f/app/ingest}]
    provided:
      - selector: {flow: f/app/ingest, module: fetch}
        provider: fetchRecords
        mandatory: true
    host_modules: [f/app/scope.ts]
    plugin_part: ingest
  notify:
    roots: [{flow: f/app/notify}]
```

- **A part's name** matches `^[a-z0-9][a-z0-9_-]*$` and is at most 64
  bytes, so that it is a path segment of the bundle and a flag value.
- **Each part** is checked as a contract of its own: its roots, sites and
  modules follow the rules of a contract without parts.
- **The plugin** must be used by a part: a `plugin_part` needs the
  top-level `plugin`, and a `plugin` that no part uses is refused. The
  plugin module is not one of a part's host-provided modules.
- **A contract without parts** is read and built exactly as before.

### The bundle

The build compiles each part as its own [program](../glossary.md#program),
`parts/<name>/ir.json`, and writes no `ir.json`. It builds every script,
host-provided module copy and the plugin once, for all the parts together.

- **A shared script** is stored once. The build refuses parts that would
  compile one script two ways.
- **Host-provided modules.** The build makes a shim for every module that
  a part lists. A part's processes register the part's own modules alone,
  so the build refuses (`part_host_module`) a part that reaches a script,
  or lists a module, that imports a host-provided module that the part
  does not list.
- **The plugin's module is the plugin's alone.** The build refuses
  (`part_plugin`) a script that is the module, and a script or
  host-provided module whose copy imports it, directly or through other
  modules. Such a copy would run the plugin's top level in the processes
  of every part that loads it.
- **The plugin's own imports** of host-provided modules are checked when
  a process loads the plugin, as before.

### The manifest

The manifest's `parts` field records each part: its host-provided modules
in registration order, its `plugin_part`, and its deviations. The
manifest's contract keeps the parts as written. The bundle's digest and its
verification cover every part's program and every file, as before.

- **Reading a manifest with parts** checks that it is the encoding of its
  own fields, and that its parts agree with its contract, its plugin, its
  modules and its files. Each module is listed once, and the parts list
  exactly the bundle's modules.
- **Opening a part** checks, before any process starts, that the part's
  program is that part's: its contract and its roots are the part's. A
  program that another part's file holds verifies under the manifest's
  digests, and is refused here.

### The plugin module

The module's default export, or its export named `plugin`, is a plain
object whose one own key is `parts`. That key maps each part's name to a
function that returns the part's plugin, at once or as a promise:

```ts
const shared = { onRunEnd: () => [] };

export default {
  parts: {
    // Runs in the processes of the part ingest alone.
    ingest: async () => {
      // A module that wraps globalThis.fetch when it loads.
      await import("./ingest_setup.ts");
      return { ...shared, providers: { fetchRecords: () => ({ result: [] }) } };
    },
    notify: () => shared,
  },
};
```

- **A process calls its part's function alone,** once, when it loads the
  plugin, where it loads a plugin without parts today. A second load in
  the process, as a host's second `connect()` makes, gives the same
  plugin back, also while the first load is in progress.
- **The module's top level** runs in every process that loads the plugin.
  A part's setup, such as a `fetch` wrapper or an `import()` of a module
  with load-time effects, belongs in its function.
- **A part without `plugin_part`:** its processes never load the module.
- **The one-key rule** keeps a plugin without parts working. The export is
  a plugin of parts only when its prototype is `Object.prototype` or none,
  and `parts` is its one own key by `Reflect.ownKeys`. A hook beside
  `parts`, enumerable or not, a symbol key, or a class instance makes a
  plugin without parts.

### Selecting a part

A host selects a part wherever it opens a bundle:

| Host | Selection |
|---|---|
| Go (`wl`) | `Options.Part` |
| The CLI | `windmill-lite run -part <name>` |
| Host mode | the host SDK's `connect({ part })`, which passes `-part` to `windmill-lite host` |
| The go-plugin adapter | the configuration's `part` field |

- **A bundle with parts** needs a selection, and a bundle without parts
  refuses one. An unknown part is refused with the bundle's parts named.
  In Go, each of these errors wraps `wl.ErrPart`.
- **The part's program alone** reaches the engine. A host's run starts
  only at one of the part's roots. A run of another part's root, or of a
  flow that a root calls, is refused as a run of a path that names no
  root, before anything of the run is prepared.
- **Inside a run,** a flow that a root calls runs as before, and so does a
  bundle without parts, whose program's flows a host can still run.
- **The CLI's `run -part`** checks its target against the part's roots
  before it starts any process, and then opens the bundle that it checked,
  by its digest.
- **The result cache** keys of a bundle with parts hold the part, so a
  cache that two parts' runtimes share keeps their entries apart. The keys
  of a bundle without parts are unchanged.
- **The existing checks apply per part.** Each of the part's providers is
  in `Options.Providers` or in its plugin part, not both. A host's own
  plugin (`Options.Plugin`, or `connect()`'s `plugin` option) beside the
  part's plugin part is refused.
- **A part without a plugin part** takes the host's plugin. `Options.Plugin`
  that is the bundle's own plugin module, by its path, a link or a copy of
  its bytes, is refused before any process starts.
- **A spawned harness** gets the part (`--part`), whose host-provided
  modules it registers, and the plugin part (`--plugin-part`), whose
  function it calls. The plugin part must be the part's own in the
  manifest, checked before anything is imported.
- **The handshake binds the part.** A harness's `hello`, and a host's,
  names the part that it loaded. The engine refuses one that names
  another part, or none, as a harness runtime of an earlier release does.
- **A host-mode process serves one part of one bundle.** Its first
  `connect()` binds the process to the bundle's digest, the part and the
  plugin part, or to bundles without parts. Every copy of the SDK in the
  process shares the binding, and a later `connect()` that differs is
  refused.
- **The host-mode SDK** reads its part-related options once. The engine's
  flags cannot set the part, and `hostModules` holds only the part's own
  modules.

### Compatibility

A contract without parts builds the bundle that it built before: no
`parts` key in the manifest and one `ir.json`. Its manifest has no field
that parts add, so the same sources, engine and harness runtime give the
same digest. A bundle without parts opens, verifies and loads its plugin
as before, and a host that selects no part sees no change.

## Consequences

- **Repeated flows.** A flow that two parts both reach is compiled into
  each part's program. Its built code is stored once.
- **One part per host process.** A host that serves two parts, or two
  releases of a bundle with parts, runs a process for each.
- **Provider checks after setup.** A plugin part's providers are known
  only once its function has run. So a provider that both
  `Options.Providers` and the plugin part give, or that neither gives, is
  refused after the part's setup, as for a plugin without parts.
- **An earlier harness runtime** is refused at its handshake, after it has
  loaded the bundle's modules and the plugin's top level. No run reaches
  it.
- **A plugin module's top level** runs in every process that loads it, so
  setup with effects moves into the part functions.
- **Each part's deviations** are its own: `wl`'s `BuildInfo` gives the
  part's, and the manifest's top-level deviations cover every part.
- **Another part's roots** are, to a part's runtime, paths that its program
  does not hold, also when a step dispatches one.
