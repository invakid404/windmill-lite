# Packaging, build identity and drift guard

**Status:** Accepted · **Topic:** the bundle format, the single executable
for single-harness selections, the OCI image, build identity, and the guards
that keep what runs equal to what was built.

A [bundle](../glossary.md#bundle), a directory or a `.wlb` archive, carries a
manifest of the engine version that built it and the digests of its other
files and inputs; the SHA-256 of that manifest's canonical bytes, the
bundle digest, identifies the build. A runtime opens only a bundle that its
own engine version built, and
[host-provided modules](../glossary.md#host-provided-module) give the host
and every script in a process one shared instance of a listed module
([D12](0001-equivalence-contract.md#5-named-deviations)).

**Not built yet:** the single executable (`windmill-lite pack --single`) and
the OCI image (`windmill-lite image`).

## Context

Once flows are data, a deployed worker must prove which flows, scripts,
locks and runtimes it carries. A Windmill job runs on a pinned Bun
(`1.4.4` in the `v1.862.0` image, [WR-3](../semantics/languages.md#wr-3)) and
bundles each script with fixed settings ([WR-27](../semantics/languages.md#wr-27)).
Practices that worked for a compiled Bun worker carry over: refuse to build on
an unpinned Bun, keep the bundler's metafile, write a release manifest with
digests, answer health checks and a build-info call, and let the host pin the
executable by digest.

## Decision

### The bundle

A bundle is a directory, or the same tree as one `.wlb` file (a tar archive):

| Path | Content |
|---|---|
| `manifest.json` | format version; the exact engine version that built it; the digest of every other file; the source inventory (every input file of the sync folder with its digest, locks included); the host contract (roots, provided sites, host-provided modules); the Bun and esbuild versions; deviations in effect ([equivalence contract](0001-equivalence-contract.md#5-named-deviations)); module-state mode; harness runtime digest |
| `ir.json` | the compiled program ([IR, loader and validation](0002-ir-and-loader.md)), a cache for that exact engine version, not an exchange format |
| `parts/<name>/ir.json` | in place of `ir.json`, for a host contract with parts, each part's compiled program; the manifest records each part ([one package, several parts](0014-parts.md)) |
| `scripts/bun/<id>.mjs` | one bundled module per Bun script (`<id>.cjs` for a codebase script built as CommonJS), plus `<id>.meta.json` (the bundler's metafile and the parsed signatures of every export) |
| `scripts/bun/provided/<id>.mjs` | a bundled copy of each host-provided module, used when no host registers its own. The copy of a module that esbuild builds loads the module from its group's module, `scripts/bun/provided/groups/<n>.mjs`, which holds the code of the group's modules and of what they import once ([host-provided modules](#host-provided-modules), item 3) |
| `assets/` | codebase assets, extracted into a harness process's working directory at start ([IR, loader and validation](0002-ir-and-loader.md)) |
| `data/` | resources, resource types and non-secret variables from the folder |
| `plugins/` | the host plugin that the host contract's `plugin` field names, bundled to `plugins/<id>.mjs`, which the manifest's `plugin` records. The Bun build helper bundles a Bun script of the folder, and esbuild a codebase script or a file of a codebase entry outside the folder, with the entry's settings ([harness protocol](0004-harness-protocol.md#host-plugins), item 7) |

Secrets are never written into a bundle unless the host passes them
explicitly. A runtime opens a bundle only if the manifest's engine version is
its own; `ir.json` carries no compatibility promise across versions, so a
host upgrades the engine and rebuilds the bundle together.

### The build

`windmill-lite build <folder> -o <bundle>`:

1. loads and compiles the folder ([IR, loader and validation](0002-ir-and-loader.md));
2. runs the **Bun build helper** on the pinned Bun, refusing any other
   version unless `--bun-mismatch` is given, which marks the manifest
   `nonconformant_runtime`;
3. bundles each script with Windmill's settings: target `bun`, ESM,
   syntax-only minification, `electron` external
   ([WR-27](../semantics/languages.md#wr-27)); pinned-version removal and the
   `.ts` import rewrite as textual passes ([WR-26](../semantics/languages.md#wr-26),
   [WR-28](../semantics/languages.md#wr-28)); the inline import base
   ([WR-29](../semantics/languages.md#wr-29)); relative imports resolved from
   the folder; `//nobundling` scripts bundled too (deviation D7). Codebase
   scripts are bundled with esbuild instead, through its Go API, with the
   settings of [IR, loader and validation](0002-ir-and-loader.md) (WR-30, SY-8);
4. parses each script's signature and annotations into its metafile
   ([WR-6](../semantics/languages.md#wr-6), [WR-8](../semantics/languages.md#wr-8),
   [WR-31](../semantics/languages.md#wr-31), [WR-32](../semantics/languages.md#wr-32),
   [WR-39](../semantics/languages.md#wr-39)), and warns about each static
   import of a native script that the native runtime cannot load
   (`native_import_unavailable`, D5): the step still builds, since Windmill
   fails it only when it runs. A missing global is not checked; it fails at
   the reference, as on Windmill;
5. applies the **env rewrite** for per-invocation environments
   ([WA-31](../semantics/client-api.md#wa-31)) in both bundlers, from one
   define table and one support module owned by the Go build. The support
   module defines, once per process, a global proxy of the real `Bun` whose
   `env` is `process.env`. Every reference to the global `Bun`, also through
   `globalThis`, `global` or `self` (so an alias, or destructuring such as
   `const { env } = Bun`), becomes that global; `Bun.env` (also written
   `Bun["env"]`) becomes its `env` in every output, and `import.meta.env`
   does only in ESM output. In CommonJS output `import.meta` stays empty, as
   it does in the CLI's esbuild bundles, so code that reads
   `import.meta.env` there fails as it would on Windmill. A rewrite at run
   time cannot do this: on Bun 1.4.3 the global `Bun` and its `env` are
   read-only and non-configurable. Every bundle imports the support module
   before its own code; being a module of its own, its references to the
   real globals are kept apart from a script's bindings by the bundler,
   which renames those. The global's name is one that no input of the
   bundle spells, so no binding of a script can capture a replaced
   reference. What a define cannot see
   reads the real environment: imports of the `bun` module, optional
   chaining or reflection through the global object, and code built at run
   time. The Bun helper applies the rewrite to Bun-target bundles only. A
   `//native` script runs at the native boundary, whose `process.env`
   is its preamble's; a `//nodejs` one runs on Node on Windmill, with Bun's
   environment ([WR-50](../semantics/languages.md#wr-50)), and on the Bun
   harness in windmill-lite, whose environment view covers it at run time
   (D13);
6. resolves imports of **host-provided modules** (below) to generated shims,
   in both bundlers;
7. writes the manifest last.

**One implementation for both bundlers.** Ordinary scripts are bundled by
`Bun.build` in the Bun helper and codebase scripts by esbuild in Go
([IR, loader and validation](0002-ir-and-loader.md)). The windmill-lite-specific transforms are
written once: the Bun helper scans the export names of each host-provided
module (`Bun.Transpiler().scan`, the one scanner); the Go build generates
one shim source file per module into the bundle tree; and each bundler
resolves imports of a listed module to that same file through a plugin that
only maps paths, so neither plugin has logic of its own. The define table of
step 5 is passed to both bundlers. Measured (prototype outside the
repository): an esbuild bundle of the synthetic step, in CJS and in ESM,
resolving the module to the generated shim, read the host's store in 16 of
16 concurrent invocations on Bun 1.3.10 and 1.4.2, and the define table
rewrote `Bun.env` in both outputs and `import.meta.env` in ESM only.

The order in which the listed modules register (item 1 of
[Host-provided modules](#host-provided-modules)) is decided once for both
bundlers. The Bun helper's parse says which `import()` calls sit inside
functions, and the Go build reads both bundlers' import records and orders
the modules.

### Host-provided modules

The host contract can list module paths (source files of the folder or its
codebase, or package specifiers) whose one instance the host and every
script must share. A codebase entry's `relative_path` may lie outside the
sync root ([WR-49](../semantics/languages.md#wr-49)), and its scripts may
import files there, which esbuild bundles
([WR-47](../semantics/languages.md#wr-47)); the contract names such a file
by its path relative to the sync root, such as `../lib/ctx.ts`. Listed
modules typically hold an `AsyncLocalStorage` the host enters, or a
registry the host fills. Without this, each step bundle inlines
its own copy, and a scope the host enters is invisible to step code. Measured
on Bun 1.3.10 and 1.4.2 (prototype outside the repository): a host and a
step built separately from the same module, in one process, with the host
entering the module's `AsyncLocalStorage` and re-entering a snapshot for the
step, read `undefined` in the step; with the mechanism below they read the
host's value in 16 of 16 concurrent invocations of two runs, including when
the host was a compiled Bun executable.

1. **Build.** The build helper resolves each import of a listed module, by
   a script or by one of its dependencies, to a generated shim that takes
   every export, by name, from a process-wide registry: a `Map` at
   `globalThis[Symbol.for("windmill-lite.hostModules")]` from the module's
   key in the host contract to its exports. Export names come from the one
   scan above, so a host-provided module must be an ES module: a CommonJS
   module's names are its exports object's properties, known only when it
   runs, and it is refused with `host_module_commonjs`. A shim cannot follow
   a live binding, so a module that declares
   `export let` or `export var` is refused with `host_module_live_binding`;
   other ways of exporting a binding that is later reassigned are not
   detected, and the shim then sees the value as it was when the step's
   module loaded.

   A listed module is registered after each listed module that it imports
   while it loads. A shim takes its module's exports from the registry when
   it is evaluated, so an import that runs while a module loads must find
   its module registered. The build orders the listed modules of each
   bundler's build by these rules:

   - **A lazy import** is an `import()` of a listed module inside a
     function body (a function, an arrow, a method or a class method), in
     any module of the importer's bundle. It runs only when the function is
     called, normally after every listed module has registered. It orders
     modules only where it closes no cycle, so a list without such a cycle
     keeps the order that counting every import gives.
   - **Every other import of a listed module orders modules,** wherever its
     module sits in the bundle. That is a static import or re-export
     (`import`, `export … from`, `export * from`), a `require()` call, or an
     `import()` evaluated at module top level, outside every function, such
     as a top-level `await import(…)`.
   - **That includes a module loaded lazily:** a module that is not listed,
     which the bundle loads only through an `import()` inside a function,
     still orders the listed modules it imports statically. It reads them
     while it is initialised, and both bundlers initialise a module once, so
     a read before their registration would fail its initialisation, and
     with it every later import of it.
   - **A cycle of load-time imports** fails the build with
     `host_module_cycle`, which names the cycle by module ID.
   - **Where the build cannot tell,** it counts an import as a load-time
     one. That covers an `import()` in a module that does not parse, and an
     import that the bundler's records do not show. It also covers every
     `import()` of a module with a top-level `import()` whose specifier is
     not a literal, since a bundler can fold `"./" + "a.ts"` into any
     module's specifier. That reading can refuse a list but never lets a
     load-time import find its module unregistered.
   - **A lazy import set aside to break a cycle** resolves, in the
     importer's copy, to the imported module's late shim, which reads the
     registry each time one of its values is read. Before that module is
     registered, every `import()` of it rejects with
     `host-provided module not registered: <key> (…)`, and so does every
     read of its values. Once it is registered, both work.
   - **Within a group** of copies that esbuild builds (item 3) too, the
     `import()` that the order sets aside goes through the late shim.
     Every other import of the module there reaches it directly.
   - **The late shim's `then`:** an `import()` reads `then` on the
     namespace it resolves to, and the late shim answers it from the
     registry: the module's own `then`, or none. So an `import()` made only
     to wait for a module's load effects fails before they ran, a module
     without exports included. The namespace an import gets therefore lists
     a `then` key even when the module exports none.
   - **Unless Bun drops the namespace:** Bun 1.4.3 gives an `import()`
     whose value goes unused, or only has exports read, an empty object in
     place of the namespace. Nothing then reads the late shim's `then`, so
     in a Bun-built copy such an `import()` resolves before the module
     registers, without its load effects; a read of an export still fails,
     and esbuild's copies still reject. A module that waits for another's
     load effects keeps the namespace its `import()` gives (D12 cases
     `lazy-import-no-exports` and `lazy-import-unused-result`).
   - **A module whose own loading awaits such an import** at its top level
     fails to load, with the same error. The bundlers keep that failure, so
     every later import of the module fails the same way, as an ES module
     whose evaluation threw stays failed. No import of it gets undefined
     exports.
   - **A late shim, not the plain one:** both bundlers run a module's
     initialisation once, so a plain shim that failed can never yield the
     registered values. esbuild 0.28.2 and Bun 1.4.3 both throw the first
     failure again on every later `import()` or `require()`, so the module
     never loads, even once it is registered. Earlier, on esbuild 0.28.0
     and Bun 1.3.10, a later import got undefined exports, or seemed to
     succeed for a module without exports.
   - Rejected: counting every import. It refuses a cycle that closes only
     through an `import()` in a function, such as a hook that loads a
     module lazily. A host then leaves those modules unlisted, and every
     step bundle holds its own copy of each.
   - Rejected: guarding the `import()` of a lazily loaded module that
     imports a listed one statically, so that it loads only once that
     module is registered. The guard would have to load it synchronously,
     which a module with top-level `await` cannot do. Another module that
     imports it statically could still see it half initialised.
   - Rejected: following the functions that a module calls while it loads.
     That needs a call graph. An `import()` in such a function fails with
     the error above instead.

   - **A module outside the folder** is out of reach of a Bun script,
     whose relative imports stay in the folder
     ([WR-28](../semantics/languages.md#wr-28)). Codebase scripts, the
     other copies that esbuild builds and a host plugin that esbuild builds
     can import it, so it is built as they are.
   - **esbuild bundles it** as an ES module, with the settings of its
     codebase entry (the next item), in one build with the other modules
     of its group (item 3). It imports the modules of its group directly,
     and every other listed module through its shim.
   - **Its codebase entry** is the deepest entry whose `relative_path`
     holds the file. When several entries share that `relative_path`, it
     is the first catch-all among them. When none of them is a catch-all,
     it is the first of them. A host plugin outside the folder takes its
     entry by the same rule.
   - **A catch-all** is a codebase entry with no `includes`, or with an
     `includes` glob that is exactly `**`, and with no `excludes`. Those
     fields alone decide it, not the scripts that the folder holds. So an
     entry with `includes: ["f/**"]` is no catch-all, even in a folder
     whose scripts are all under `f/`.
   - **Depth** is the length of the clean path of the entry's directory.
     Every candidate directory holds the file, so a deeper one has a
     longer path, and two of one length are one directory. Measured so,
     the filesystem root, `/`, is shallower than its child, such as
     `/work`.
   - **Why a catch-all wins the tie.** A script takes the first entry that
     selects it ([SY-8](../semantics/openflow.md#sy-8)). So a folder lists
     its carve-outs, the entries for scripts that need other settings such
     as extra assets, before its catch-all. The first tied entry would
     give the module and the plugin a carve-out's settings.
   - **A host plugin brings its entry's assets** into the bundle. When a
     catch-all wins the tie, a plugin that reads a file that only a
     carve-out's `assets` supply finds it only when the bundle also builds
     a script of that carve-out.
   - Rejected: the first tied entry, as for scripts. It gives a file
     outside the folder a carve-out's settings whenever a folder lists its
     carve-outs before its catch-all, as the first-match rule for scripts
     requires.
   - Rejected: depth as the number of the path's segments. The filesystem
     root's path splits into two empty segments, so it counts `/` as deep
     as `/work`, and an entry at the root would tie with one at its child.
   - **Compatibility:** for each file outside the folder, with every other
     build input the same, this rule and one that takes the first tied
     entry, counting depth in path segments, pick different entries exactly
     when one of these holds:
     - the first entry at the deepest directory is not a catch-all, and a
       later entry at that directory is one;
     - the deepest directory is an immediate child of the filesystem root,
       and the first entry at the root comes before the first entry at that
       child.
   - **Directories are compared after cleaning,** so `relative_path` values
     that are spelled differently but clean to one directory, such as
     `../lib` and `../lib/core/../`, are entries at one directory. Either
     condition can change the bundle's bytes. A changed pick can still give
     the same bytes when the two entries' bundling settings and assets are
     the same.
   - **Its live-binding check** reads its source with the syntax of the
     loader that esbuild bundles it with, picked as esbuild picks it. That
     is the loader of the longest suffix of the file's name that starts at
     a dot, over esbuild's own loaders with the entry's `loader` map on
     top, so `.module.ts` wins over `.ts`. TSX and JSX modules can be
     listed, and a file whose loader is not a JavaScript one is not read as
     code.
   - **Its files** are named by the id `outside/<n>/` and the rest of its
     path, where `n` counts the leading `../`. It is registered after the
     modules that the Bun build makes, which cannot import it, and after
     each listed module that it imports while it loads. Its export names
     come from the metafile of a build of its group. The files of the
     folder that its group's build reads are sources of the bundle, as a
     codebase script's are.
   - **An entry that leaves the root** but names no file of a codebase
     entry's `relative_path` fails the build with `host_module_unknown`,
     naming the entry.
   - **Only imports of a listed module** resolve to its shim: a listed
     codebase script that is itself a root is bundled from its own source,
     with its entry's settings ([WR-47](../semantics/languages.md#wr-47)),
     as is the copy of an outside module.
   - esbuild builds the shared copy of a listed codebase script inside the
     folder, as it builds an outside module's copy. It uses the entry's
     settings (`define`, `loader`, `inject`, `banner`) and the folder's
     `node_modules`, so a step that reaches the module through its shim
     runs the code that the script's own bundle runs.
   - The copy takes no `assets` from the entry. On Windmill, an importing
     script's upload carries that script's entry's assets
     ([WR-49](../semantics/languages.md#wr-49)). Here a step finds the
     assets of the scripts that the bundle runs, and those of the entry of
     a host plugin that esbuild builds.
   - These copies register after the modules that the Bun build makes, so
     only codebase scripts, the other copies that esbuild builds, and a
     host plugin that esbuild builds, can import them. A Bun script, a
     listed module of the Bun build, or a plugin of the Bun build that
     imports a listed codebase script fails the build with
     `unsupported_feature`. The Bun build has no shim for
     it, so it would inline a second instance.
   - The shared copy of any other listed module inside the folder is the
     Bun build's.
   - Rejected: the Bun build's copy for every listed module inside the
     folder. It lets a Bun script import a listed codebase script. But the
     entry's settings and packages do not reach that copy, so a step that
     reaches the module through its shim runs other code than the script's
     own bundle. A host that must share such a module with Bun scripts
     leaves its file out of the codebase entry's `includes`.
2. **Host mode.** The Bun host SDK registers the host's own instances (the
   modules the host's program imported) before any step module loads.
3. **Elsewhere.** The harness loads the bundled copy from
   `scripts/bun/provided/` once per process and registers it, so every
   script in the process shares that one instance.
   - **Groups.** The copies that esbuild builds, of files outside the
     folder and of listed codebase scripts, are built by group. A group
     is the modules whose codebase entries agree on the settings that
     shape the build: `external`, `inject`, `define`, `banner` and
     `loader`, never `relative_path`, `includes` or `assets`. A folder
     with one catch-all entry has one group.
   - **One build per group.** It holds each module of the group, and each
     package and file of the folder that they import, once, in the
     group's module, `scripts/bun/provided/groups/<n>.mjs`. The groups are
     numbered from 0 in the order of their first module in the
     registration order.
   - **The copies.** Each module's copy, `scripts/bun/provided/<id>.mjs`,
     loads its module from the group's module. So a process that
     registers the copies holds one instance of each package and file
     among a group's copies, as the host's one module graph does.
   - **What the registry holds.** A copy exports a view of its module's
     exports, under the name `windmill-lite.exports` and nothing else, and
     the harness registers that view in place of the copy's namespace when
     it is the copy's one export. The view is shaped as the runtime's
     namespace objects are: their prototype, the tag `Module`, the
     module's export names sorted, closed to additions.
   - **The view's names** are those of the group's build, which the
     module's own bundle exports too, and every other name that the
     module's object in the group's module holds when the copy loads,
     except `default`. `default` is a name only when the build lists it.
   - **Names the build does not list** come from an `export *` of a module
     that the build leaves external, such as a Node builtin or a package
     of the entry's `external`, or of a CommonJS module. esbuild copies
     them onto the object at run time, so the view holds them, as the
     host's namespace does.
   - **`default` is left out** for a module without import or export
     statements. esbuild loads it as CommonJS in the group's module, whose
     object holds `default` (its `module.exports`); its namespace has no
     names.
   - **The view reads the module's bindings,** as a namespace does. So a
     binding that the module exports by name and reassigns later, which
     the build does not detect, reads its new value in a step that loads
     after the reassignment.
   - **Two keys for one file,** the second through a symbolic link, are
     one module of the group, which both keys register, as a host's
     module graph that follows the link holds one.
   - **Within a group,** modules import each other directly. The modules
     of other groups, and the copies that the Bun build makes, are
     reached through their shims, in the order of item 1.
   - **An `import()` that the order sets aside,** within a group or
     between groups, goes through the late shim of the module that it
     imports, as in a copy built alone. The build matches it by its file
     and specifier, so another import of the module, or an `export *` of
     it, keeps the module itself or its shim.
   - **A file holds that `import()` once** in the group's module, for every
     module of the group that bundles the file. So a module that registers
     after the imported one, and runs it, reads the registered module
     through the late shim.
   - **An import of itself through such a file.** Where the imported module
     bundles that file too, the `import()` is, in its own bundle, its import
     of itself, which loads it. The group's module would give it the late
     shim, which rejects before it registers, so that module is built as a
     bundle of its own instead, with the warning below.
   - **The order** is decided as before, from a bundle of each module with
     every other listed module left out. So the order, the late shims and
     `host_module_cycle` keep their meaning, within a group and between
     groups.
   - **When a module loads.** esbuild wraps each module of the group's
     module in a function that evaluates it once, after its own imports,
     in their order. Every module loads when its copy registers it: an
     import of it comes from a module after it in the order, or is an
     `import()` set aside, which goes through its late shim.
   - **What loads with the group's module.** Its own top level runs when
     the group's first copy registers. That is the env rewrite's support
     module, the entry's `inject` files and `banner`, and every static
     import of a package that the entry's `external` keeps out of the
     bundle, which esbuild hoists there. So such a package loads before the
     module that imports it registers, where a copy built alone loads it
     with that module.
   - **Top-level await in an import cycle.** A module that awaits at its
     top level, and every module that imports it statically, gets an async
     function, which its importers await. Where such files import each
     other, the functions await each other, and the group's module never
     finishes loading. On esbuild 0.28.2 and Bun 1.4.3 that hung a harness
     whose one listed module a copy built alone loads.
   - **The build finds that shape** from the group's build itself. The
     cycles of files come from its metafile, through any import (an
     `import()` or a `require()` included). Which files are async comes
     from the module that esbuild emitted, whose wrapper functions it marks
     async. A cycle with an async file is the shape.
   - **So the check follows what the build loaded.** An await in dead
     code, such as `if (false)`, which esbuild keeps in an ES module, makes
     a file async, as does an inject file that awaits. A listed module of
     another group, or of the Bun build, loads as its shim, which is not
     async.
   - **It fails closed on the output's form.** It finds esbuild's wrapper
     helper by its one definition, whatever esbuild names it (`__esm`, or
     `__esm2` when a module refers to a global `__esm`), and reads every
     call of it. Doubt counts every file of a cycle as async.
   - **What is doubt:** a second definition, a call that it cannot read, a
     name that two wrappers give, or a file that the output holds and a
     cycle reaches, that has no wrapper and that might be an ES module.
   - **A file that is not an ES module is never async.** esbuild gives the
     metafile format `esm` to every file that awaits at its top level, in
     dead code too and whatever its extension. So it does to every file
     that imports statically. It loads the rest, CommonJS, JSON, text and
     plain scripts, as CommonJS or in a function that never awaits.
   - **So a file of the format `cjs` or of none is never doubt.** A
     CommonJS file that requires an async one calls its function without
     waiting for it, so a cycle of CommonJS files never waits for itself.
     Tests pin this on esbuild 0.28.2.
   - **Where it falls back in practice.** Only where a cycle holds a file
     that awaits, or imports statically one that does. The common shape is
     a module whose files import each other and reach one that awaits
     while it loads, such as a database module whose top level awaits its
     connection, imported by models that import each other.
   - **There sharing would help most,** but those modules are built alone,
     as before groups, and the build warns. CommonJS packages whose files
     require each other and their `package.json` or JSON tables, as many
     clients of cloud services do, keep sharing.
   - **An inject file's import** of every module counts as an edge:
     esbuild records it with the file's absolute path, marked external.
   - **The modules that reach such a cycle** are each built as a bundle of
     their own, as a copy built alone is, and share no package with the
     rest of their group. A module counts only the files that no other
     module of the group owns. The build warns (`host_module_unshared`),
     naming the modules and why: the cycle and the file that awaits, or
     the import of itself.
   - **The rest of the group** is built again without them, reaches them
     through their shims, and is checked again. So a module that imports
     one of them stays in the group.
   - **Why one build.** A copy that is a bundle of its own inlines every
     package and file that it imports. Two such copies that import one
     package each hold an instance of it, with its own state, classes and
     configuration. So an `instanceof` across them fails, and a client
     configured through one stays unconfigured in the other.
   - **What separate copies cost.** Each also runs the package's load
     effects again. Each instance costs its code and heap again in every
     harness process, and the time to register it before the harness says
     hello ([benchmarks](../benchmarks.md#host-provided-modules-at-start-up)).
   - **What one instance changes.** A package that refuses to be set up
     twice now fails where two copies of a group each set it up, at the
     second copy's load: for example a client whose initialisation throws
     when an app of that name exists. Copies built one by one each held an
     instance of their own, so each set up its own. Host mode, with one
     module graph, fails the same way.
   - **Steps are unchanged.** A step's bundle still inlines its own
     packages and reaches listed modules only through their shims. So a
     step never shares a package instance with a copy, and
     `host_module_shared_dependency` still warns about a package that
     both import.
   - **Also unchanged:** host-provided packages stay refused, and the host
     plugin and the copies that the Bun build makes are built as before.
   - **Locations.** A stack trace, and `import.meta.url` in a module of a
     group, name the group's module, not the module's copy.
   - **Bindings read before they are set.** esbuild's bundle declares a
     module's top-level `let` and `const` bindings with `var`, in a
     group's module as in a copy built alone. So a cycle among the files of
     a group that reads such a binding before its module has set it reads
     `undefined`, where an ES module, as in host mode, throws a
     `ReferenceError` (measured on esbuild 0.28.2 and Bun 1.4.3).
   - Rejected: one copy per module, each a bundle of its own, for the
     reasons above. A longer wait for the harness's hello shortens none of
     them.
   - Rejected: an `import()` set aside within a group that loads its
     module directly, as host mode does. Run while the modules register,
     it would load the module before its copy registers it, and before the
     modules of other groups that the module imports. The module would
     then fail to load for good, its registration with it, and the
     harness would not start where copies built one by one start.
   - Rejected: a copy that re-exports its module's names. Each name would
     hold the value it had when the copy loaded, so a binding that the
     module reassigns later would read its old value from the registry.
   - Rejected for now: a group's module that loads all its modules at once,
     without esbuild's wrappers, when the group's copies register one
     after another. It would keep sharing where top-level await meets a
     cycle, but it loads each module before its copy registers, which
     changes what a module sees of the modules registered before it.
   - Rejected: one build of the group with esbuild's code splitting, one
     entry point per module, and the shared code in chunks. esbuild
     evaluates a chunk that an entry imports before the entry's own
     modules. So a file that only one module imports, which sets a global,
     ran after a package of the group that reads it while it loads.
   - On esbuild 0.28.2 and Bun 1.4.3 that package read `unset` where host
     mode read the value (D12 case `codebase-outside-load-order`). The
     build still uses code splitting to learn each module's export names,
     but not for the code that runs.
   - Rejected: one module per group that evaluates every module of the
     group when it loads, which the harness would register at once. Every
     module of another group that one of them imports would have to
     register before the whole group, so two groups that import each
     other could not be ordered, and the manifest and the harness would
     need a new form.
   - Rejected: packages left out of the copies and loaded once from a
     directory of the bundle, as `packages: external` does. Bun's loading
     of CommonJS and ES modules would replace esbuild's, so the code that
     runs would no longer be what a step's bundle runs, and a step that
     keeps a package external could resolve into that directory.
4. **Missing.** A step that imports a host-provided module the registry
   lacks fails at module load with `host-provided module not registered: <path>`.
5. **Not listed** means per-script, as on Windmill. A host lists only modules
   that must be shared; a client library that must stay per step (so that
   its import-time configuration is the facade's, not the host's) is not
   listed.
6. **Transitive imports.** A listed module's own imports come with it: in
   host mode they are the host's instances, elsewhere the bundled copy's,
   which the copies of one group share (item 3). So
   a library that a listed module imports reaches steps with the host's
   import-time configuration whenever steps call through the listed module.
   The build warns (`host_module_shared_dependency`) when a listed module
   imports a package that a step also imports directly, since that package
   then exists twice with different configuration.
   - In a spawned harness, the host's process-only variables give the
     bundled copy's libraries their import-time configuration, as the
     host's own instances have it in host mode. Each step's view of the
     environment hides them
     ([harness protocol](0004-harness-protocol.md#per-invocation-identity-logs-and-environment)).
7. **Load effects.** Listing modules changes only where imports of the
   listed modules go. Each bundler resolves and prunes every other import
   as it would without the list. So a step bundle runs the load effects of
   every module it still inlines, those of modules in packages marked
   `sideEffects: false` included.
   - **What differs is D12's own.** A listed module, and what only it
     imports, loads once per process, when it is registered: by the
     host's own import in host mode, from the bundled copy elsewhere, not
     when a step's module loads.
   - So a listed module that a step imports without using, which
     `sideEffects: false` prunes from a plain bundle, still runs its load
     effects.
   - A package that the copies of one group import loads once per process
     too, as in host mode (item 3).
8. **The resolve filter.** The Bun helper's filter matches only the
   specifiers it resolves, for a reason measured on Bun 1.3.10. It drops a
   module that a `sideEffects: false` package re-exports
   (`export { x } from "./x.js"`) whenever a plugin's resolve filter
   matches the import of that package, even when the callback resolves
   nothing, so the bundle references a binding it never defines. Bun 1.4.3
   keeps the module
   ([measurements](README.md#measurements-behind-the-decisions)), and the
   filter is unchanged.
9. **Bare imports that end in `.ts`.** At `v1.767.0` Windmill's own Bun
   build filters every specifier that ends in `.ts`. So it drops such a
   module behind a package's bare import that ends in `.ts`, a package
   named `*.ts` or a deep `pkg/index.ts`, where windmill-lite keeps it
   ([WR-27](../semantics/languages.md#wr-27)): deviation D19 of the
   [equivalence contract](0001-equivalence-contract.md#5-named-deviations).
   Whether CE `v1.862.0`, whose image
   runs Bun 1.4.4, still drops it is open until WR-27 is checked at that
   release.

This departs from Windmill, which inlines every import into each script's
bundle ([WR-27](../semantics/languages.md#wr-27)): it is deviation D12, and the
manifest lists the modules it applies to.

The same inputs and pins produce the same bundle digest; CI builds a fixture
bundle twice and compares.

### Build identity

The **bundle digest** is the SHA-256 of the canonical `manifest.json`. Since
the manifest lists the digest of the IR, of every built script, of every
source file and lock, of the host contract and of the harness runtime, any
change to a flow (one `stop_after_if`, say), a script, a lock, a pin or the
host contract changes the digest. It appears in:

- `GetBuildInfo` and `/healthz`, with engine, harness and Bun versions;
- the harness handshake, which fails on a mismatch ([harness protocol](0004-harness-protocol.md));
- every run trace;
- generated typed clients ([host adapters](0009-host-adapters.md#typed-methods)).

### Single executable

For a bundle with one harness class, `windmill-lite pack --single` is
planned to write one file per platform (`linux/amd64`, `linux/arm64`, `darwin/arm64`):

- the Go engine with the bundle appended;
- the Bun harness compiled with `bun build --compile`, the script modules
  embedded, appended as well.

On start the executable extracts the harness into a private directory
(mode `0700`), checks its digest against the manifest, and spawns it. `pack
--single --host bun` builds the mirror image for host mode: a compiled Bun
host program that carries the engine binary and starts it
([host adapters](0009-host-adapters.md)).

### OCI image

`windmill-lite image <bundle>` is planned to write an OCI image layout (or
push it) with a pure-Go image library, so that no Docker daemon is needed.
The image holds the single executable and its manifest, with the chosen
adapter as entrypoint, on the smallest base that runs it.

An empty base is enough for the static engine, while the compiled Bun
harness inside the single executable links a C library, so the base must
provide one. A check is to run the image on its base and record the base
in the manifest.

No windmill-lite image is ever based on, or contains, a Windmill image
([OR-3](../semantics/oracle.md#or-3)); a CI lint enforces it
([differential testing](0011-differential-testing.md#ci)).

### Drift guard

1. The build refuses an unpinned Bun.
2. The harness and the engine refuse each other on a protocol, runtime or
   bundle-digest mismatch.
3. `windmill-lite verify <artifact>` recomputes every digest against a
   release manifest, for release jobs and for hosts that pin artifacts.
4. A host that pins the executable by digest (go-plugin `SecureConfig`) and
   compares `GetBuildInfo` with its release record catches a swapped binary
   and a swapped bundle.
5. The Linux engine binaries are static (built with `zig cc` against musl,
   [where semantics live](0003-semantics-placement.md)); a check starts each
   one on an empty base and fails the release if it does not run there.

## Consequences

- A deployed worker can prove which flows it runs, not just which code.
- **The Bun side** of the build is `internal/bundle` and
  `harnesses/bun/build`.
  - Step 5 needs its support module because the global `Bun` and its `env`
    are read-only and non-configurable, as Bun 1.3.10 showed, so the define
    table alone misses aliases and destructuring of `Bun`.
  - A proxy in a banner is rejected: a script's own `Object`, `process` or
    `globalThis` captured its names. The support module and a binding name
    that no input spells replace it.
  - A script that Windmill would fail to bundle at every run fails the
    build instead (`bundle_failed`,
    [§5a of the equivalence contract](0001-equivalence-contract.md#5a-restrictions)).
  - The build helper's TypeScript parser is `@babel/parser` (MIT),
    installed from its lockfile. The signature parse needs an AST, and Bun
    exposes none.
  - `Bun.build` inlines `process.env.NODE_ENV` from its own environment, so
    the helper runs without one, and every bundle reads `"development"`
    there. The reference states the same for Windmill's bundled mode, whose
    builds run without `NODE_ENV` ([WR-53](../semantics/languages.md#wr-53),
    drafted and verified at `v1.767.0` only; Bun's inlining was observed on
    Bun 1.3.10 outside Windmill).
- The pinned Bun is the reference's; a host on another Bun gets a visible
  `nonconformant_runtime` flag, not a silent difference.
- One-file deployment is planned for the common case of a single language.
- **Bundle format and checks** (`internal/bundle`, `windmill-lite build`,
  `verify` and `selfcheck`). These points settle what the decision above
  leaves open: the file names, the manifest's canonical form and contents,
  the source inventory, the data files, the archive, verification, the
  build's refusals and the static-engine check:
  - **Names.** A script's files are named by its inventory id
    ([IR, loader and validation](0002-ir-and-loader.md)), whose `/`-separated segments become
    directories (`scripts/bun/f/app/report.mjs`), as the harness runtime
    already resolved an id; a host-provided module's by its script path.
  - **Canonical form.** `manifest.json` is written in its canonical form:
    keys sorted by their UTF-8 bytes, numbers as written, minimal string
    escapes, two-space indentation and a final newline. The bundle digest is
    the SHA-256 of those bytes, which the harness computes from the file. A
    manifest in any other form is refused.
  - **Manifest.** Beyond the table above, it records the expression
    engine's stack limit ([where semantics live](0003-semantics-placement.md)), the
    host-provided modules in registration order, and the harness runtime
    as the digest of its directory tree, which refuses a symbolic link
    below the runtime's directory. Its deviations are the program's,
    those of the module-state mode (D1, D2, D9 to D11 in `warm`) and those
    every bundle has (D3, D8, D14, D16, D17, D22, D23).
  - **Source inventory.** It lists the files the build read: what the
    compiler read through a recording file system, the workspace scripts
    the bundles inline, and each host-provided module's file, metadata and
    lock. A file nothing reaches is not an input, so editing it leaves the
    digest. Nor is a secret variable's file: with `plainSecrets` its digest
    would let a reader of the manifest test guesses of the value.
  - **`data/`** holds one JSON file per kind: resources, resource types,
    and variables without secrets, whose values a folder holds as
    ciphertext or, with `plainSecrets`, plain text; the host supplies
    secrets.
  - **Archive.** A `.wlb` is a tar file with `manifest.json` first, then the
    listed files in path order, with fixed headers, so one bundle gives one
    archive, byte for byte. Reading one, `verify` accepts only regular files
    and the bundle's own directories, with clean relative names that form
    one tree even where names compare without case (as on macOS), so an
    archive that verifies extracts to the tree its manifest lists; a
    manifest whose paths would collide that way is refused.
  - **`verify`** checks the files against a release manifest when given one
    (and the bundle's own manifest must then be its bytes), otherwise
    against the bundle's own: alone, that proves a bundle intact, not that
    it is the one released.
  - **Refusals.** The build applies validation rule 5 of
    [IR, loader and validation](0002-ir-and-loader.md) (`missing_lock`) and
    refuses workflow-as-code (`unsupported: workflow_as_code`, from the
    helper's markers). It also refuses host-provided packages: a package
    needs a lock to install from, and the host contract has no place for
    one.
  - **Drift guard 5** is the `Static Linux engine` CI job: it builds the
    engine with `zig cc` against musl for `amd64` and `arm64`, checks that
    it is static, and runs `windmill-lite selfcheck`, which starts the
    expression engine, and `verify` in an image built `FROM scratch`.
- **The esbuild side** (`internal/bundle`, `BuildCodebase`) settles what
  step 3 leaves to it:
  - **The CLI's settings** are WR-47's table, through esbuild 0.28.0's Go
    API, from the sync root as the CLI's working directory (so `inject`
    paths and asset sources resolve as they do for the CLI). The parity
    check found the pinned CLI's uploads the same bytes as this
    reproduction; a single-file upload is a multipart text field, whose
    line breaks the form-data encoding sends as CRLF.
  - Since the retarget to Windmill 1.862.0 the build uses esbuild 0.28.2,
    the version `windmill-cli@1.862.0` bundles with. The parity check
    finds that CLI's uploads the same bytes too.
  - **The transforms** reach esbuild through a plugin that only maps
    paths. The env rewrite's support module is injected, before the
    entry's own `inject` files, from the plugin's `windmill-lite`
    namespace, as are the shims of listed packages, so no codebase bundle
    depends on where it was built. The define table's keys take precedence
    over the entry's own `define`.
  - **A listed file's shim.** The plugin loads a listed file's shim in
    place of the file, under its path from the sync root, when esbuild
    loads it. Mapping each import to the shim by resolving it a second
    time, outside esbuild's directory cache, is rejected: it made a build
    that imports a package of many modules 16 to 60 times slower.
  - **The module** of a CommonJS codebase script is `<id>.cjs`. The
    harness loads a codebase module from a copy in its working directory,
    as Windmill places the bundle as `main.js` in the job directory beside
    its assets (WR-50), so its `__dirname`, `__filename`, `import.meta`
    and run-time `require` of relative paths agree with Windmill's; a
    spawned harness extracts `assets/` there before any module loads (in
    host mode, the Bun host SDK does). The metadata records `bundler: "esbuild"` and the
    `format`; the signatures cover every export of the bundle (those an
    entry re-exports with `export *` included, read from an ES module build
    with the same plugin, so imports of host-provided modules resolve to
    their shims there too), each with the parameters the Bun helper parses
    from the entry's own source, as Windmill parses a codebase script's
    content, or none when the source does not declare it. CommonJS source
    has no static export list, and a build that cannot read the names
    warns; in both cases the harness calls a callable export the metadata
    does not sign with an empty parameter list ([harness protocol](0004-harness-protocol.md)).
  - **Refusals:** several output files (`unsupported_feature`), an asset
    that leaves the working directory or does not read (`invalid_asset`),
    and a `format` other than `cjs` and `esm`
    ([§5a of the equivalence contract](0001-equivalence-contract.md#5a-restrictions)).
    A codebase script needs no lock: esbuild inlines its packages from the
    folder's `node_modules`.
  - **The groups of copies** ([host-provided modules](#host-provided-modules),
    item 3). The order still takes one esbuild build of each module that
    esbuild builds. The copies then take two builds per group, one with
    code splitting that gives the export names and one that gives the
    group's module, where they took one or two builds per module.
  - A group whose export names depend on another group's (an `export *`
    of one of its modules) is built again until they settle.
  - A bundle with such copies gets a new digest. A runtime opens only
    bundles that its own engine version built, so no runtime meets the
    other layout.
- Native scripts are built in their **native form**,
  `scripts/bun/<id>.native.js`: the source of one async function, which the
  harness compiles in the invocation's realm with the environment preamble
  inserted at a recorded offset, and calls with the static imports it
  resolved and linked. An ES module could not be evaluated in such a realm:
  Bun 1.3.10's `vm.SourceTextModule` ends the process on top-level `await`.
  The script's metadata records the form (`boundary`, `native`).
  - A **nativets** script is transpiled, not bundled
    ([WR-40](../semantics/languages.md#wr-40)); one that does not transpile
    builds, and its diagnostic fails the step when it runs
    ([WR-43](../semantics/languages.md#wr-43)). Its metadata records its
    transpile's line map, which the build derives because the transpiler
    writes no source map, and in which the harness reads a stack's source
    line as Windmill 1.862.0's native runtime does through its transpiler's
    map ([WR-43](../semantics/languages.md#wr-43)).
  - A **`//native`** script is bundled for the browser target, without the
    env rewrite, and inlines host-provided modules instead of using their
    shims: a realm does not reach the process-wide registry, so D12 does not
    extend to native steps.
  - A **`//native` codebase script** runs esbuild's bundle in the native
    runtime ([WR-50](../semantics/languages.md#wr-50)): `BuildCodebase`
    bundles it without the env rewrite and with host-provided modules
    inlined, and the Bun helper's `native` op writes the bundle's native
    form, so a CommonJS bundle fails on its first use of `module`, as on
    Windmill.
  - The **embedded client** that a nativets script imports as
    `./windmill.ts` is `windmill-client@1.326.0` (Apache-2.0), pinned in the
    Bun helper's lock, bundled as CommonJS for the browser target into
    `scripts/native/windmill.js` when the bundle has a nativets script.
    Like Windmill 1.862.0's bundle of that version, it lacks
    `WorkspaceService.editDeployTo` ([WR-40](../semantics/languages.md#wr-40)).
- A measurement on Bun 1.3.10 showed that the harness's environment view
  isolates `Bun.env` and `import.meta.env` reads at run time even without
  the env rewrite of step 5
  ([harness protocol](0004-harness-protocol.md#per-invocation-identity-logs-and-environment)),
  including in unbundled code. Step 5 stays: it keeps a bundle's reads on
  `process.env`, the one name the view replaces, so their isolation does
  not depend on the run-time mechanism alone.
- The retarget to Bun 1.4.3 measured that its `process.env` object takes
  only data properties. So the view's third path moves a variable that an
  invocation claims out of that object, into the view's own store, instead
  of making it an accessor, and reads by name stay isolated through every
  name. Code the rewrite does not reach that enumerates `Bun.env` no longer
  lists a claimed variable; step 5 makes a bundle enumerate `process.env`,
  the view, instead.
- The [shared module code](0013-shared-module-code.md) record adds
  **shared code**, a build setting. With it, the bundle carries one closure
  per build group (the Bun-built scripts, and each codebase entry) and a
  module per script whose imports of dependency modules resolve to its own
  instance of that closure. Both are built from the same sources and
  settings, through a plugin that only maps paths. The per-script bundles
  stay byte for byte as without it, so the parity check is unchanged.
  Host-provided packages stay refused: that record weighed them and chose
  not to add them. Its probes found two limits of host-provided modules as they
  stand:
  - a listed Bun script inside the folder that imports packages fails to
    build. Its shared copy is the Bun build's, which resolves no package
    from the folder's `node_modules`. A listed codebase script and a file
    outside the folder, which esbuild builds, do build;
  - a host compiled with `bun build --compile` resolves no package from
    disk at run time, so a listed module that imports packages must be
    compiled into the host.
- **Shared code in the bundle** ([shared module code](0013-shared-module-code.md#decision)).
  - A bundle built with shared code holds one closure per group,
    `scripts/bun/closures/<id>.cjs` (`<id>.mjs` for an ES module codebase
    group). Beside each script's per-script bundle it holds the script's
    shared-layout module, `scripts/bun/<id>.shared.mjs` (or `.shared.cjs`).
  - The manifest records `shared_code` and the closures' ids, and each
    script's metadata its `shared` record.
  - **Codebase groups** are built in Go with esbuild.
  - **Bun-built groups** are built by the helper. Its `kept` and
    `namespaces` ops also parse the codebase closures for kept imports and
    the codebase modules for namespace imports. `kept` also lists the
    modules the runtime has built in, from its own Bun.
- **Virtual inputs.** esbuild names an object or array value of a codebase
  entry's `define` as an input of its own, `<define:NAME>`. The source
  inventory and the env rewrite's binding check read only the inputs that
  are files.

- The manifest sets `no_args_file_reader` when no script of the bundle
  can read `args.json` ([WR-5](../semantics/languages.md#wr-5)). Host
  mode leaves the file out only for such a bundle, and only when its host
  opts in ([host mode](0004-harness-protocol.md#host-mode), item 7).
  - The search is conservative. It reads each script's built module after
    the build's own leading sections, and counts the script as no reader
    only when the module holds no way to a file, a process or code made
    at run time. One script that does not qualify makes the bundle a
    reader.
  - A script calling a host-provided module, a shared closure, a codebase
    script or a native one always makes the bundle a reader.

## Spec IDs relied on

WR-3, WR-6, WR-8, WR-25 to WR-32, WR-38 to WR-40, WR-43, WR-45, WA-31, WA-33,
SY-8, OR-3.
