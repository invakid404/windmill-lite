package bundle

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ScriptMeta is what the build records for one Bun script, written beside
// its module as scripts/bun/<id>.meta.json (ADR 0010).
type ScriptMeta struct {
	// Path is the script's import base (WR-29).
	Path string `json:"path"`
	// Target is the bundler target its annotations selected (WR-40):
	// "bun", "browser" for `//native`, "node" for `//nodejs`; "none" for a
	// nativets script, which is transpiled and not bundled.
	Target string `json:"target"`
	// Boundary is the boundary mode the script runs in: "bun", or "native"
	// for a nativets script or a Bun-family one with the `//native` header
	// (WR-40, deviation D5), whose module is scripts/bun/<id>.native.js.
	Boundary       string         `json:"boundary"`
	Annotations    Annotations    `json:"annotations"`
	WorkflowAsCode WorkflowAsCode `json:"workflow_as_code"`
	// Exports are the bundled module's export names.
	Exports []string `json:"exports"`
	// Signatures holds the parsed signature of every export, and of every
	// other top-level function declaration, by name (ADR 0002, WR-7).
	Signatures map[string]Signature `json:"signatures"`
	// Imports is the closure of workspace scripts the bundle inlined, by
	// Windmill path (WR-28).
	Imports []string `json:"imports"`
	// Packages are the npm packages the script's own source imports.
	Packages []string `json:"packages"`
	// HostModules are the keys of the host-provided modules whose shims the
	// bundle uses (D12).
	HostModules []string `json:"host_modules"`
	// Metafile is the bundler's metafile, with paths relative to the
	// dependency set's directory; for a codebase script, esbuild's inputs,
	// with paths relative to the sync root.
	Metafile json.RawMessage `json:"metafile,omitempty"`
	// Native is the record of a native-boundary script's native form.
	Native *NativeMeta `json:"native,omitempty"`
	// Bundler is "esbuild" for a codebase script (BuildCodebase), whose
	// module the harness loads from its working directory; empty for a
	// module of the Bun build.
	Bundler string `json:"bundler,omitempty"`
	// Format is a codebase script's module format: "cjs", whose module is
	// scripts/bun/<id>.cjs, or "esm". Empty means ESM, the Bun build's.
	Format Format `json:"format,omitempty"`
	// Shared is the script's record under shared code (ADR 0013), when the
	// bundle is built with it and the script is not native.
	Shared *SharedMeta `json:"shared,omitempty"`

	esbuildWarnings []string
	// nativeBundle is where a //native codebase script's bundle waits for
	// its native form (BuildCodebase).
	nativeBundle string
	// binding is the env rewrite's binding its bundle uses, or "" for a
	// bundle without the rewrite (BuildCodebase).
	binding string
}

// SharedMeta is a script's record under shared code (ADR 0013): the
// closure of its build group, of which its shared-layout module
// (scripts/bun/<id>.shared.mjs, or .shared.cjs for a CommonJS codebase
// script) makes an instance of its own, or the reason it keeps its
// per-script bundle in every mode (one of the Fallback constants).
type SharedMeta struct {
	Closure  string `json:"closure,omitempty"`
	Fallback string `json:"fallback,omitempty"`
}

// The reasons a script keeps its per-script bundle under shared code
// (ADR 0013, decision item 5), as SharedMeta.Fallback and the
// shared_code_fallback warning name them.
const (
	// FallbackBanner: its codebase entry sets a banner, which runs at the
	// top of each output and declares bindings the entry and its
	// dependencies may both read.
	FallbackBanner = "banner"
	// FallbackDefineObject: its codebase entry's define gives an object or
	// array value, of which esbuild makes one per bundle, shared by the
	// script's code and its dependencies.
	FallbackDefineObject = "define_object"
	// FallbackTopLevelAwait: a dependency module it reaches uses top-level
	// await, which a CommonJS closure cannot initialise.
	FallbackTopLevelAwait = "top_level_await"
	// FallbackExternalImport: in an ES module group, a dependency module it
	// reaches imports an external module statically, which the closure
	// would turn into a synchronous require. A module the runtime has
	// built in is not an external module here.
	FallbackExternalImport = "external_import"
	// FallbackDynamicImport: a dependency module it reaches keeps an
	// import() the bundler did not resolve, which resolves from the file
	// that holds it. An import() whose specifier is a literal naming a
	// module the runtime has built in does not count: it loads the same
	// module from every file.
	FallbackDynamicImport = "dynamic_import"
	// FallbackEntryCycle: a dependency module it reaches imports its own
	// entry file.
	FallbackEntryCycle = "entry_cycle"
	// FallbackNamespaceImport: its entry and a dependency module it reaches
	// both take the namespace object of one ES module dependency, which is
	// one object in its per-script bundle and would be two in the shared
	// layout.
	FallbackNamespaceImport = "namespace_import"
	// FallbackExportNames: its entry imports an ES module dependency whose
	// namespace its reference module cannot reproduce: one whose namespace
	// object the entry takes while the build cannot list all its export
	// names (a star re-export of a module the build leaves external), or
	// one that exports a binding named __esModule, which the CommonJS
	// interop marker of the reference's CommonJS module would shadow.
	FallbackExportNames = "export_names"
)

// WarningSharedCodeFallback: under shared code, a script keeps its
// per-script bundle in warm and host mode too (ADR 0013).
const WarningSharedCodeFallback = "shared_code_fallback"

// NativeMeta is what the harness needs to run a native-boundary script
// besides its module's text (harnesses/bun/build/native.ts): the module is
// the source of one async function, into which the harness inserts the
// environment preamble (WR-45), and which it calls with the static imports
// it resolved against file:///eval.ts and linked (WR-40).
type NativeMeta struct {
	// Kind is "nativets" or "bunnative".
	Kind string `json:"kind"`
	// Param is the function's parameter, a name the module never spells;
	// PreambleAt the offset in the module's text where the preamble goes.
	Param      string `json:"param,omitempty"`
	PreambleAt int    `json:"preamble_at,omitempty"`
	// Imports are the static import specifiers, in order; Links the named
	// imports and re-exports that must exist in the module imported.
	Imports []string     `json:"imports"`
	Links   []NativeLink `json:"links"`
	// UserAgent and Proxy are the `//useragent` and `//proxy` header
	// annotations (WR-45).
	UserAgent string `json:"user_agent,omitempty"`
	Proxy     string `json:"proxy,omitempty"`
	// TranspileError is the transpiler's diagnostic for a nativets script
	// that does not transpile: such a step fails when it runs, before
	// anything loads (WR-43), and has no module.
	TranspileError string `json:"transpile_error,omitempty"`
	// LineMap is a nativets script's transpile's line map: triples of a
	// line and a column of its JavaScript and the source line there, in
	// which the harness reads the source line of an error's stack as the
	// native runtime does (WR-43).
	LineMap []int `json:"line_map,omitempty"`
}

// NativeLink is one named import or re-export: the name must be an export
// of the module of the Import-th specifier.
type NativeLink struct {
	Import int    `json:"import"`
	Name   string `json:"name"`
}

// Annotations are a script's leading-comment flags (WR-31).
type Annotations struct {
	Npm        bool `json:"npm"`
	Nodejs     bool `json:"nodejs"`
	Native     bool `json:"native"`
	Nobundling bool `json:"nobundling"`
	Sandbox    bool `json:"sandbox"`
}

// WorkflowAsCode records each way Windmill would treat a script as
// workflow-as-code, which windmill-lite refuses at load (ADR 0001 §3):
// the worker's wrapper scan (WR-32) and the parser's two detection paths
// (WA-33).
type WorkflowAsCode struct {
	Wrapper   bool `json:"wrapper"`
	Parsed    bool `json:"parsed"`
	Substring bool `json:"substring"`
}

// Any reports whether any detection fired.
func (w WorkflowAsCode) Any() bool { return w.Wrapper || w.Parsed || w.Substring }

// Signature is one export's parsed parameter list (WR-6 to WR-8), or the
// parse failure that fails a job calling it as its entrypoint (WR-7).
type Signature struct {
	Params []Param
	Error  string
}

// Param is one parameter: its name (`anonN` for a destructured object) and
// whether its value is hydrated as a Date (WR-8).
type Param struct {
	Name string `json:"name"`
	Date bool   `json:"date"`
}

func (s Signature) MarshalJSON() ([]byte, error) {
	if s.Error != "" {
		return json.Marshal(struct {
			Error string `json:"error"`
		}{s.Error})
	}
	params := s.Params
	if params == nil {
		params = []Param{}
	}
	return json.Marshal(struct {
		Params []Param `json:"params"`
	}{params})
}

func (s *Signature) UnmarshalJSON(b []byte) error {
	var v struct {
		Params *[]Param `json:"params"`
		Error  *string  `json:"error"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch {
	case v.Error != nil && v.Params == nil:
		*s = Signature{Error: *v.Error}
	case v.Params != nil && v.Error == nil:
		*s = Signature{Params: *v.Params}
		if s.Params == nil {
			s.Params = []Param{}
		}
	default:
		return fmt.Errorf("bundle: a signature has either params or an error: %s", b)
	}
	return nil
}

// HostModuleMeta is what the build records for one host-provided module.
type HostModuleMeta struct {
	Key string
	// Exports are its export names, from the scan; its shim takes these.
	Exports []string
	// HostModules are the keys of other host-provided modules it imports,
	// lazily or not, sorted.
	HostModules []string
	// LoadHostModules are those of HostModules it imports at load time,
	// which must be registered before it (loadTimeHostModules); the others
	// it imports only through import() calls inside functions.
	LoadHostModules []string
	// Packages are the npm packages its own source imports.
	Packages []string
	// Imports is the closure of workspace scripts its bundled copy
	// inlined, by Windmill path (WR-28).
	Imports []string
}

// Problem is something the build could not do for one script or module.
type Problem struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// Problem kinds.
const (
	// ProblemBundleFailed: the bundler failed, for example on an import
	// that resolves to no script or one that a `.ts` rewrite collision
	// corrupted (WR-38). Windmill fails such a script at every run; the
	// build refuses it (ADR 0001 §5a).
	ProblemBundleFailed = "bundle_failed"
	// ProblemParseFailed: the source does not parse as TypeScript.
	ProblemParseFailed = "parse_failed"
	// ProblemInvalidLock: the lock is not in the format of WR-25.
	ProblemInvalidLock = "invalid_lock"
	// ProblemInstallFailed: installing the lock's dependencies failed.
	ProblemInstallFailed = "install_failed"
	// ProblemUnsupported: a feature windmill-lite does not run (`//npm`).
	ProblemUnsupported = "unsupported_feature"
	// ProblemLiveBinding: a host-provided module exports a binding it can
	// reassign (ADR 0001 §5a).
	ProblemLiveBinding = "host_module_live_binding"
	// ProblemExportsDiffer: a host-provided module's bundled copy exports
	// other names than its scan found, which happens when it re-exports
	// another host-provided module with `export *`.
	ProblemExportsDiffer = "host_module_exports_differ"
	// ProblemHostModuleCycle: host-provided modules import each other at
	// load time in a cycle, so none can be registered first.
	ProblemHostModuleCycle = "host_module_cycle"
	// ProblemHostModuleCommonJS: a host-provided module is CommonJS. Its
	// export names are its exports object's properties, known only when it
	// runs, so a shim cannot take them by name (ADR 0001 §5a).
	ProblemHostModuleCommonJS = "host_module_commonjs"
	// ProblemPartHostModule: a part of the bundle (ADR 0014) reaches a
	// script, or lists a host-provided module, that imports a host-provided
	// module that the part does not list. The build makes one copy of each
	// script and module, in which every module that any part lists is a
	// shim, and a part's processes register only the part's modules.
	ProblemPartHostModule = "part_host_module"
	// ProblemPartPlugin: in a bundle with parts (ADR 0014), a script is the
	// host plugin's module, or a script or host-provided module imports it.
	// Its copy would run the plugin's top level in a process of every part
	// that loads it, outside the selection of plugin parts.
	ProblemPartPlugin = "part_plugin"
)

// ItemProblem is a Problem of one script or host-provided module.
type ItemProblem struct {
	// Item is "script <id>" or "host module <id>"; Build names a script
	// by ScriptItem instead.
	Item string
	Problem
}

// BuildError lists every problem of a build.
type BuildError struct {
	Problems []ItemProblem
}

func (e *BuildError) Error() string {
	var b strings.Builder
	b.WriteString("bundle: build failed:")
	for _, p := range e.Problems {
		fmt.Fprintf(&b, "\n  %s: %s: %s", p.Item, p.Kind, p.Message)
	}
	return b.String()
}

// HelperError is a request the build helper could not serve at all, such
// as one run on a Bun other than the pin (kind "runtime_mismatch").
type HelperError struct {
	Kind    string
	Message string
}

func (e *HelperError) Error() string {
	return fmt.Sprintf("bundle: build helper: %s: %s", e.Kind, e.Message)
}

// Warning is a build diagnostic that does not fail the build.
type Warning struct {
	Code    string
	Message string
}

// WarningSharedDependency: a host-provided module imports a package that a
// script using it also imports directly, so that package exists twice in
// the process with different configuration (ADR 0010).
const WarningSharedDependency = "host_module_shared_dependency"

// WarningHostModulesUnshared: host-provided modules that esbuild builds
// are each built as a bundle of their own, sharing no package with the
// other modules of their group, because the group's module could not
// finish loading: an import cycle among its files reaches a file that
// uses top-level await (ADR 0010).
const WarningHostModulesUnshared = "host_module_unshared"

// WarningNativeImport: a native-boundary script imports a module the native
// runtime cannot load, so the step fails when it runs (WR-40, D5).
const WarningNativeImport = "native_import_unavailable"
