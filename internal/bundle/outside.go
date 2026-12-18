package bundle

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/invakid404/windmill-lite/internal/harness"
	"github.com/invakid404/windmill-lite/internal/syncfolder"
)

// ProblemUnknownHostModule: the host contract lists a module that is
// neither the file of a Bun script of the folder nor a file of a codebase
// entry's relative_path outside it.
const ProblemUnknownHostModule = "host_module_unknown"

// EsbuildHostModule is a host-provided module that esbuild builds, as it
// builds the codebase scripts that import it (ADR 0010), rather than the
// Bun build. It is one of two kinds:
//
//   - a file outside the sync folder, in a codebase entry's relative_path,
//     which may lie outside the sync root ([WR-49]). The host contract names
//     it by its path relative to the sync root, such as ../lib/ctx.ts. Only
//     codebase scripts, the copies of the other modules that esbuild
//     builds, and a host plugin that esbuild builds, can import it, since a
//     Bun script's relative imports stay in the folder ([WR-28]);
//   - a codebase script of the folder, which a codebases entry selects. Its
//     shared copy is built with that entry's settings, as the script's own
//     bundle is ([WR-47]), so a Bun script cannot import it.
//
// Its code is built with the entry's settings, in ES module format, with
// the env rewrite, in one build with the other modules whose copies take
// the same options (its group, hostGroups): it imports the group's modules
// directly, but for an import() that the order sets aside, and every other
// listed module through its shim.
//
// [WR-28]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/languages.md#wr-28
// [WR-47]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/languages.md#wr-47
// [WR-49]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/languages.md#wr-49
type EsbuildHostModule struct {
	// ID names its files, as HostModule.ID does: OutsideID's for a file
	// outside the folder, and the script's Windmill path for a codebase
	// script.
	ID string
	// Key is the module as the host contract names it: its path relative
	// to the sync root; it is also its file.
	Key string
	// Settings is the codebases entry that selects the script, or, for a
	// file outside the folder, the entry that outsideModule picks, as JSON
	// (syncfolder.Codebase.Settings).
	Settings json.RawMessage
}

// OutsideID returns the id of the host-provided module at rel, a clean
// slash path relative to the sync root that leaves it: "outside/<n>/" and
// the rest of rel, where n is the number of leading "..", so that ids stay
// distinct and never take the form of a Windmill path (u/, f/, g/).
func OutsideID(rel string) string {
	n := 0
	for strings.HasPrefix(rel, "../") {
		rel, n = rel[3:], n+1
	}
	return "outside/" + strconv.Itoa(n) + "/" + rel
}

// EsbuildHostConfig describes the build of the host-provided modules that
// esbuild builds.
type EsbuildHostConfig struct {
	// Bun, Helper, AllowBunMismatch, Env, Diagnostics and Timeout are those
	// of BunConfig: the build helper parses each module's source.
	Bun              string
	Helper           string
	AllowBunMismatch bool
	Env              []string
	Diagnostics      io.Writer
	Timeout          time.Duration
	// Folder is the sync root; Out the bundle directory, where each
	// module's copy and shim go (scripts/bun/provided/<ID>.mjs and
	// scripts/bun/provided/shims/<ID>.mjs), and each group's module
	// (scripts/bun/provided/groups/<n>.mjs); Work a scratch directory.
	Folder string
	Out    string
	Work   string

	Modules []EsbuildHostModule
	// Inside are the host-provided modules of the Bun build, with the shims
	// BuildBun generated, which the modules' imports of them resolve to.
	Inside []CodebaseHostModule
}

// EsbuildHostResult is what the build of the modules produced.
type EsbuildHostResult struct {
	// HostModules holds each module's metadata, by ID, and Order the IDs
	// in the order a harness registers them: a module after the modules of
	// this build that it imports. The modules of the Bun build never import
	// one of these, and are all registered before.
	HostModules map[string]*HostModuleMeta
	Order       []string
	// Inputs are the files of the folder the copies read (folderInputs),
	// sorted: sources of the bundle, as a codebase script's are. The files
	// of modules outside the folder are not among them.
	Inputs []string
	// Read holds, by module key, every file that the module's copy read
	// (readInputs), those outside the folder included: for a module of a
	// group, what the group's module read.
	Read map[string][]string
	// Warnings name the modules built as bundles of their own
	// (WarningHostModulesUnshared).
	Warnings []Warning
}

// BuildEsbuildHostModules builds the host-provided modules that esbuild
// builds. It checks each module's source with the build helper (an export
// a shim cannot follow, host_module_live_binding; a file with no loader is
// not read, and esbuild's refusal of it is its problem), and learns which
// other listed modules each imports, from a bundle of each with the other
// listed modules left out, which gives the registration order.
//
// It then builds the modules by group (hostGroups): the modules whose
// copies esbuild builds with the same options. A build of the group with
// code splitting, one entry point per module, gives each module's export
// names (an entry that is CommonJS source has none a shim can take,
// host_module_commonjs), from which it generates the module's shim. A
// second build gives the group's module (groupModule), which holds the
// code of the group's modules, and of each package and file of the folder
// they import, once. Each module's copy (GroupCopy) loads its module from
// there, so that a process that registers the copies holds one instance of
// each, as the host's one module graph does; the modules of a group import
// each other directly, and every other listed module through its shim.
// An import() that the order sets aside goes through its module's late
// shim, so no module loads before its copy registers it. A module that
// reaches an import cycle through top-level await, which would keep the
// group's module from loading (asyncCycles), is built as a bundle of its
// own instead, with a warning. Problems are returned in a *BuildError, by
// item "host module <key>", or "host modules" for the order and the export
// names.
func BuildEsbuildHostModules(ctx context.Context, cfg EsbuildHostConfig) (*EsbuildHostResult, error) {
	res := &EsbuildHostResult{HostModules: map[string]*HostModuleMeta{}, Read: map[string][]string{}}
	if len(cfg.Modules) == 0 {
		return res, nil
	}
	var err error
	for _, p := range []*string{&cfg.Folder, &cfg.Out, &cfg.Helper} {
		if *p, err = filepath.Abs(*p); err != nil {
			return nil, err
		}
	}
	if cfg.Work == "" {
		if cfg.Work, err = os.MkdirTemp("", "windmill-lite-esbuild-host-"); err != nil {
			return nil, err
		}
		defer os.RemoveAll(cfg.Work)
	} else if cfg.Work, err = filepath.Abs(cfg.Work); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Work, 0o755); err != nil {
		return nil, err
	}
	item := func(m EsbuildHostModule) string { return "host module " + m.Key }

	// The helper's parse of each source.
	bc := BunConfig{
		Bun: cfg.Bun, Helper: cfg.Helper, AllowBunMismatch: cfg.AllowBunMismatch, Folder: cfg.Folder,
		Out: cfg.Out, Work: cfg.Work, Env: cfg.Env, Diagnostics: cfg.Diagnostics, Timeout: cfg.Timeout,
	}
	req := helperRequest{
		Version: 1, Op: "parse", Folder: cfg.Folder, Work: cfg.Work, Out: cfg.Out,
		Scripts: map[string]string{}, Deps: map[string]string{}, Define: map[string]string{},
		HostModules: []helperHostModule{}, Entries: []helperEntry{},
	}
	if !cfg.AllowBunMismatch {
		req.RequireBun = harness.PinnedBun
	}
	// Each module's settings, and the syntax of its source: that of the
	// loader esbuild bundles it with.
	var problems []ItemProblem
	settings := map[string]*CodebaseSettings{}
	for _, m := range cfg.Modules {
		s, err := ParseCodebaseSettings(m.Settings)
		if err != nil {
			problems = append(problems, ItemProblem{item(m), Problem{ProblemBundleFailed, err.Error()}})
			continue
		}
		// The copy is an ES module, as every bundled copy is
		// (scripts/bun/provided/<ID>.mjs).
		s.Format = ESM
		settings[m.ID] = s
		req.HostModules = append(req.HostModules, helperHostModule{ID: m.ID, Key: m.Key,
			Source: filepath.Join(cfg.Folder, filepath.FromSlash(m.Key)), Loader: s.loaderFor(m.Key)})
	}
	if len(problems) > 0 {
		return res, &BuildError{Problems: problems}
	}
	resp, err := runHelper(ctx, &bc, &req)
	if err != nil {
		return nil, err
	}
	for _, m := range cfg.Modules {
		r, ok := resp.HostModules[m.ID]
		switch {
		case !ok:
			problems = append(problems, ItemProblem{item(m), Problem{"internal", "the parse did not report it"}})
			continue
		case r.Error != nil:
			problems = append(problems, ItemProblem{item(m), *r.Error})
			continue
		}
		res.HostModules[m.ID] = &HostModuleMeta{Key: m.Key, Packages: nonNilStrings(r.Packages)}
	}
	if len(problems) > 0 {
		return res, &BuildError{Problems: problems}
	}

	// Which listed modules each imports, from a build in which the shims
	// of this build's modules are not generated yet: each is a CommonJS
	// placeholder, from which esbuild lets an import take any name.
	all := append([]CodebaseHostModule(nil), cfg.Inside...)
	shims := map[string]string{}
	for _, m := range cfg.Inside {
		b, err := os.ReadFile(m.Shim)
		if err != nil {
			return nil, err
		}
		shims[m.Key] = string(b)
	}
	for _, m := range cfg.Modules {
		all = append(all, CodebaseHostModule{Key: m.Key, File: m.Key, Shim: shimFile(cfg.Out, m.ID)})
		shims[m.Key] = "module.exports = {};\n"
	}
	cc := &CodebaseConfig{Folder: cfg.Folder, HostModules: all}
	mods := make([]HostModule, 0, len(cfg.Modules))
	graphs := map[string]*importGraph{}
	// The files of each module's own bundle, by their names in its
	// metafile: those that it bundles from their source, not the other
	// listed modules' files, which load as placeholders there. A listed
	// file that esbuild names otherwise (through a symbolic link) counts
	// as bundled, the reading that builds more modules alone.
	listedFiles := map[string]bool{}
	for _, m := range all {
		if m.Package == "" {
			listedFiles[path.Clean(m.File)] = true
		}
	}
	bundleFiles := map[string]map[string]bool{}
	for _, m := range cfg.Modules {
		out, _, used, _, p := cc.esbuild(CodebaseScript{ID: m.ID, Path: m.Key, File: m.Key}, settings[m.ID], "", shims, nil)
		if p != nil {
			problems = append(problems, ItemProblem{item(m), *p})
			continue
		}
		var mf struct {
			Inputs map[string]json.RawMessage `json:"inputs"`
		}
		if err := json.Unmarshal(out.metafile, &mf); err != nil {
			return nil, fmt.Errorf("bundle: esbuild's metafile: %w", err)
		}
		bundleFiles[m.ID] = map[string]bool{}
		for n := range mf.Inputs {
			if fileInput(n) && (n == path.Clean(m.Key) || !listedFiles[n]) {
				bundleFiles[m.ID][n] = true
			}
		}
		res.HostModules[m.ID].HostModules = nonNilStrings(used)
		res.HostModules[m.ID].LoadHostModules = []string{}
		if len(used) > 0 {
			g, err := esbuildGraph(cfg.Folder, m.Key, out.metafile, all)
			if err != nil {
				return nil, err
			}
			graphs[m.ID] = &g
		}
		mods = append(mods, HostModule{ID: m.ID, Key: m.Key})
	}
	if len(problems) > 0 {
		return res, &BuildError{Problems: problems}
	}
	if err := lazyOfGraphs(ctx, &bc, &req, graphs, settings); err != nil {
		return nil, err
	}
	for id, g := range graphs {
		res.HostModules[id].LoadHostModules = loadTimeHostModules(*g, res.HostModules[id].HostModules)
	}
	order, late, err := hostModuleOrder(mods, res.HostModules)
	if err != nil {
		return res, &BuildError{Problems: []ItemProblem{{"host modules", Problem{ProblemHostModuleCycle, err.Error()}}}}
	}
	res.Order = order

	// The copies, by group: the modules whose copies esbuild builds with
	// the same options (hostGroups). Each group is one build, in which its
	// modules import each other directly, and reach the modules of other
	// groups, and those of the Bun build, through their shims. An import()
	// that the order sets aside goes through its module's late shim, within
	// a group too, so that no module loads before its copy registers it.
	groups := hostGroups(cfg.Modules, order, settings)
	ids := map[string]string{} // key → ID, of this build's modules
	for _, m := range cfg.Modules {
		ids[m.Key] = m.ID
	}
	inside := map[string]string{} // key → shim, of the Bun build's modules
	for _, m := range cfg.Inside {
		inside[m.Key] = shims[m.Key]
	}
	// The shims a group's builds take: the shim of each module of another
	// group whose export names are known, and a CommonJS placeholder, from
	// which esbuild lets an import take any name, while they are not.
	shimsOf := func(g *hostGroup, names map[string][]string) (map[string]string, error) {
		with := maps.Clone(inside)
		for _, m := range cfg.Modules {
			n, known := names[m.ID]
			switch {
			case g.byID[m.ID] != nil:
				// Bundled from its source: the plugin never loads its shim.
				continue
			case !known:
				with[m.Key] = "module.exports = {};\n"
			default:
				shim, err := Shim(m.Key, n)
				if err != nil {
					return nil, err
				}
				with[m.Key] = string(shim)
			}
		}
		return with, nil
	}
	// The imports that the order sets aside in a group's modules: each
	// import() of a listed module that registers after the module whose
	// bundle holds it (late), by the file that holds it and its specifier,
	// as the module's import graph recorded them. Only these import()
	// calls can run before the module they import registers.
	lateOf := func(g *hostGroup) map[lateImport]string {
		out := map[lateImport]string{}
		for _, m := range g.members {
			gr := graphs[m.ID]
			if gr == nil {
				continue
			}
			for _, im := range gr.Imports {
				if im.Kind != "dynamic-import" || !fileInput(im.From) || !slices.Contains(late[m.ID], im.Host) {
					continue
				}
				file := im.From
				if !filepath.IsAbs(file) {
					file = filepath.Join(cfg.Folder, filepath.FromSlash(file))
				}
				out[lateImport{realPath(file), im.Specifier}] = im.Host
			}
		}
		return out
	}
	// Each module's export names, from a build of its group with code
	// splitting (groupNames), which takes the names of the modules of other
	// groups that it imports. A group is built again while those names
	// change. Only an export * of a module of another group changes them;
	// that is a load-time import, which the order puts after that module,
	// so the names settle, though each round may carry them only one step
	// along a chain of such re-exports that crosses between groups. A
	// round per module, and one that builds nothing, is enough.
	names := map[string][]string{}
	builtWith := map[*hostGroup]map[string]string{} // the names of other groups' modules each group last took ("?" while unknown)
	settled := false
	for round := 0; round <= len(cfg.Modules)+1 && !settled; round++ {
		settled = true
		for _, g := range groups {
			took := map[string]string{}
			for _, m := range g.members {
				for _, k := range res.HostModules[m.ID].HostModules {
					if id, ok := ids[k]; ok && g.byID[id] == nil {
						took[k] = "?"
						if n, known := names[id]; known {
							took[k] = "=" + strings.Join(n, "\x00")
						}
					}
				}
			}
			if prev, ok := builtWith[g]; ok && maps.Equal(prev, took) {
				continue
			}
			settled = false
			builtWith[g] = took
			with, err := shimsOf(g, names)
			if err != nil {
				return nil, err
			}
			got, ps := cc.groupNames(g, with)
			if len(ps) > 0 {
				problems = append(problems, ps...)
				continue
			}
			for id, n := range got {
				names[id] = n
			}
		}
		if len(problems) > 0 {
			return res, &BuildError{Problems: problems}
		}
	}
	if !settled {
		return res, &BuildError{Problems: []ItemProblem{{"host modules", Problem{ProblemBundleFailed, fmt.Sprintf(
			"the export names of the host-provided modules that esbuild builds did not settle after %d rounds of builds", len(cfg.Modules)+2)}}}}
	}

	// Each module's shim, from its names; then each group's module, with
	// the final shims of the other groups' modules, and each module's copy,
	// which loads it from its group's module.
	for _, m := range cfg.Modules {
		res.HostModules[m.ID].Exports = names[m.ID]
		shim, err := Shim(m.Key, names[m.ID])
		if err != nil {
			return nil, err
		}
		if err := writeFile(shimFile(cfg.Out, m.ID), shim); err != nil {
			return nil, err
		}
	}
	addInputs := func(metafile json.RawMessage) {
		for _, p := range folderInputs(metafile) {
			if !slices.Contains(res.Inputs, p) {
				res.Inputs = append(res.Inputs, p)
			}
		}
	}
	// A module built as a bundle of its own, as before groups: with the
	// shim of every other listed module, the late shim of each that it
	// imports late (LateShim), and the export names of its group's build.
	unsharedCopy := func(m EsbuildHostModule) (*esbuildOutput, *Problem, error) {
		with := maps.Clone(inside)
		for _, o := range cfg.Modules {
			if o.ID == m.ID {
				continue
			}
			shim, err := Shim(o.Key, names[o.ID])
			if err != nil {
				return nil, nil, err
			}
			with[o.Key] = string(shim)
		}
		helpers := map[string]string{}
		for _, k := range late[m.ID] {
			esm, cjs, err := LateShim(k, names[ids[k]])
			if err != nil {
				return nil, nil, err
			}
			with[k], helpers[k] = string(esm), string(cjs)
		}
		var extra *api.Plugin
		if len(helpers) > 0 {
			extra = latePlugin(helpers)
		}
		out, p := cc.esbuildRewritten(CodebaseScript{ID: m.ID, Path: m.Key, File: m.Key}, settings[m.ID], with, extra)
		switch {
		case p != nil:
			return nil, p, nil
		case out.commonJS:
			return nil, &Problem{ProblemHostModuleCommonJS, fmt.Sprintf(
				"host-provided module %s is CommonJS; a host-provided module must be an ES module", m.Key)}, nil
		case !sameNames(out.exports, names[m.ID]):
			return nil, &Problem{ProblemExportsDiffer, fmt.Sprintf(
				"its bundle exports %v, its group's build %v", out.exports, names[m.ID])}, nil
		}
		return out, nil, nil
	}
	for _, g := range groups {
		// The group's module, without the modules that it cannot hold as a
		// bundle of their own holds them, which are built so; the rest reach
		// them through their shims.
		//
		// First, a module whose own bundle holds a file with an import() of
		// it that the order sets aside for another module of the group. In
		// its own bundle that import() is its import of itself, which loads
		// it; in the group's module the file is one module, whose import()
		// resolves to the late shim, which rejects before the module
		// registers, even when the module itself runs it while it loads.
		shared := g
		var unshared []EsbuildHostModule
		var reasons []string
		selfLate := map[string]string{} // ID → why
		for _, m := range g.members {
			gr := graphs[m.ID]
			if gr == nil {
				continue
			}
			for _, im := range gr.Imports {
				if im.Kind != "dynamic-import" || !fileInput(im.From) || !slices.Contains(late[m.ID], im.Host) {
					continue
				}
				if id := ids[im.Host]; g.byID[id] != nil && bundleFiles[id][im.From] && selfLate[id] == "" {
					selfLate[id] = fmt.Sprintf("%s imports itself with an import() in %s, which a module registered before it in its group imports too, lazily, so in the group's module that import() would go through its late shim",
						im.Host, im.From)
				}
			}
		}
		if len(selfLate) > 0 {
			var keep []EsbuildHostModule
			for _, m := range g.members {
				if why, ok := selfLate[m.ID]; ok {
					unshared = append(unshared, m)
					reasons = append(reasons, why)
				} else {
					keep = append(keep, m)
				}
			}
			shared = g.only(keep)
		}
		// Then, until the build keeps none, the modules that reach a cycle
		// through top-level await (asyncCycles).
		var out *esbuildOutput
		failed := false
		for len(shared.members) > 0 {
			with, err := shimsOf(shared, names)
			if err != nil {
				return nil, err
			}
			extra, err := lateImportsPlugins(lateOf(shared), names, ids)
			if err != nil {
				return nil, err
			}
			o, ps := cc.groupModule(shared, with, extra)
			if len(ps) > 0 {
				problems = append(problems, ps...)
				failed = true
				break
			}
			stuck, why, err := cc.asyncCycles(shared, o)
			if err != nil {
				return nil, err
			}
			if len(stuck) == 0 {
				out = o
				break
			}
			reasons = append(reasons, why)
			var keep []EsbuildHostModule
			for _, m := range shared.members {
				if stuck[m.ID] {
					unshared = append(unshared, m)
				} else {
					keep = append(keep, m)
				}
			}
			shared = g.only(keep)
		}
		if failed {
			continue
		}
		if len(unshared) > 0 {
			var keys []string
			for _, m := range unshared {
				keys = append(keys, m.Key)
			}
			res.Warnings = append(res.Warnings, Warning{WarningHostModulesUnshared, fmt.Sprintf(
				"the host-provided modules %s are each built as a bundle of their own, which shares no package with the other modules of their group: %s",
				strings.Join(keys, ", "), strings.Join(reasons, "; "))})
		}
		for _, m := range unshared {
			o, p, err := unsharedCopy(m)
			if err != nil {
				return nil, err
			}
			if p != nil {
				problems = append(problems, ItemProblem{item(m), *p})
				continue
			}
			addInputs(o.metafile)
			res.Read[m.Key] = readInputs(o.metafile)
			if err := writeFile(filepath.Join(cfg.Out, "scripts", "bun", "provided", filepath.FromSlash(m.ID)+".mjs"), o.text); err != nil {
				return nil, err
			}
		}
		if out == nil {
			continue
		}
		addInputs(out.metafile)
		if err := writeFile(filepath.Join(cfg.Out, "scripts", "bun", "provided", filepath.FromSlash(shared.file())), out.text); err != nil {
			return nil, err
		}
		for i, m := range shared.members {
			res.Read[m.Key] = readInputs(out.metafile)
			// The group's module, relative to the copy: an ID never starts
			// with groups/, so the copy is never beside it.
			up := strings.Count(m.ID, "/")
			module := strings.Repeat("../", up) + shared.file()
			if up == 0 {
				module = "./" + module
			}
			text, err := GroupCopy(m.Key, module, groupLoader(i), names[m.ID])
			if err != nil {
				return nil, err
			}
			if err := writeFile(filepath.Join(cfg.Out, "scripts", "bun", "provided", filepath.FromSlash(m.ID)+".mjs"), text); err != nil {
				return nil, err
			}
		}
	}
	if len(problems) > 0 {
		return res, &BuildError{Problems: problems}
	}
	slices.Sort(res.Inputs)
	return res, nil
}

// hostGroup is a group of the host-provided modules that esbuild builds:
// those whose copies it builds with the same options (groupKey), which one
// build holds, so that the group's copies hold one instance of each
// package and each file of the folder that they import, as the host's one
// module graph does (ADR 0010).
type hostGroup struct {
	// index numbers the groups in the order of their first module in the
	// registration order, from 0.
	index    int
	settings *CodebaseSettings
	// members are its modules in the registration order; byID the same by
	// ID.
	members []EsbuildHostModule
	byID    map[string]*EsbuildHostModule
}

// only is g with its members cut to members, a subset of them in the
// same order, under the same index.
func (g *hostGroup) only(members []EsbuildHostModule) *hostGroup {
	h := &hostGroup{index: g.index, settings: g.settings, members: members, byID: map[string]*EsbuildHostModule{}}
	for i := range members {
		h.byID[members[i].ID] = &members[i]
	}
	return h
}

// byKey returns the member of g whose key is key, or nil.
func (g *hostGroup) byKey(key string) *EsbuildHostModule {
	for i := range g.members {
		if g.members[i].Key == key {
			return &g.members[i]
		}
	}
	return nil
}

// file is where the group's module goes below scripts/bun/provided/.
func (g *hostGroup) file() string {
	return fmt.Sprintf("groups/%d.mjs", g.index)
}

// groupLoader is the export of a group's module that loads its i-th
// module.
func groupLoader(i int) string {
	return "m" + strconv.Itoa(i)
}

// hostGroups groups the modules by the options that esbuild builds their
// copies with, each group's modules in the registration order, and the
// groups in the order of their first module.
func hostGroups(mods []EsbuildHostModule, order []string, settings map[string]*CodebaseSettings) []*hostGroup {
	byID := map[string]EsbuildHostModule{}
	for _, m := range mods {
		byID[m.ID] = m
	}
	byKey := map[string]*hostGroup{}
	var groups []*hostGroup
	for _, id := range order {
		k := groupKey(settings[id])
		g := byKey[k]
		if g == nil {
			g = &hostGroup{index: len(groups), settings: settings[id], byID: map[string]*EsbuildHostModule{}}
			byKey[k] = g
			groups = append(groups, g)
		}
		m := byID[id]
		g.members = append(g.members, m)
		g.byID[id] = &m
	}
	return groups
}

// groupKey is what decides the group of a module that esbuild builds: the
// settings of its codebase entry that shape the build of its copy, which
// is always an ES module (the entry's external, inject, define, banner and
// loader map). Two entries that agree on them, whatever their
// relative_path, includes or assets, put their modules in one group. An
// empty list or table is the same as none; an empty loader map is not the
// same as none, which keeps esbuild's default {".node": "file"}.
func groupKey(s *CodebaseSettings) string {
	orNil := func(m map[string]string) map[string]string {
		if len(m) == 0 {
			return nil
		}
		return m
	}
	k := struct {
		External, Inject []string
		Define, Banner   map[string]string
		Loader           map[string]string
		DefaultLoader    bool
	}{slices.Clip(s.External), slices.Clip(s.Inject), orNil(s.Define), orNil(s.Banner), s.Loader, s.Loader == nil}
	if len(k.External) == 0 {
		k.External = nil
	}
	if len(k.Inject) == 0 {
		k.Inject = nil
	}
	b, err := json.Marshal(k)
	if err != nil {
		panic(err) // strings only
	}
	return string(b)
}

// groupOptions are the options of a build of g's modules: their codebase
// entry's (CLIOptions), with the env rewrite under binding when not empty,
// and the plugin that bundles every module of the group from its source
// and resolves every other listed module to its shim in shims, with extra
// ahead of it.
func (cfg *CodebaseConfig) groupOptions(g *hostGroup, binding string, shims map[string]string, extra []api.Plugin) (api.BuildOptions, error) {
	o, err := g.settings.CLIOptions(cfg.Folder, g.members[0].Key)
	if err != nil {
		return api.BuildOptions{}, err
	}
	o.EntryPoints = nil
	o.Metafile = true
	support, err := envOptions(&o, g.settings.Format, binding)
	if err != nil {
		return api.BuildOptions{}, err
	}
	own := make([]string, 0, len(g.members))
	for _, m := range g.members {
		own = append(own, m.Key)
	}
	o.Plugins = append(slices.Clone(extra), cfg.plugin(support, binding, shims, own, nil))
	return o, nil
}

// groupProblems attributes the errors of a build of g to its modules: an
// error located in a module's own file to that module, and, when any error
// lies elsewhere, every error to every module of the group, whose build it
// stopped.
func (cfg *CodebaseConfig) groupProblems(g *hostGroup, errs []api.Message) []ItemProblem {
	byFile := map[string][]string{} // real path → keys
	for _, m := range g.members {
		p := realPath(filepath.Join(cfg.Folder, filepath.FromSlash(m.Key)))
		byFile[p] = append(byFile[p], m.Key)
	}
	mine := map[string][]api.Message{}
	elsewhere := false
	for _, e := range errs {
		var keys []string
		if e.Location != nil {
			keys = byFile[realPath(filepath.Join(cfg.Folder, filepath.FromSlash(e.Location.File)))]
		}
		if len(keys) == 0 {
			elsewhere = true
			break
		}
		for _, k := range keys {
			mine[k] = append(mine[k], e)
		}
	}
	var out []ItemProblem
	for _, m := range g.members {
		ms := mine[m.Key]
		if elsewhere {
			ms = errs
		}
		if len(ms) > 0 {
			out = append(out, ItemProblem{"host module " + m.Key, Problem{ProblemBundleFailed, esbuildMessages(ms)}})
		}
	}
	return out
}

// groupNames builds g's modules together, one entry point per file, with
// code splitting and without writing anything, with the shims of the other
// listed modules. It returns, by ID, the export names esbuild links each
// module to, sorted, or the problems of the build. A module whose source is
// CommonJS has none a shim can take: it is refused
// (host_module_commonjs). Two keys whose files are one file, through a
// symbolic link, are one module, with one entry point and one set of names.
func (cfg *CodebaseConfig) groupNames(g *hostGroup, shims map[string]string) (map[string][]string, []ItemProblem) {
	item := func(m EsbuildHostModule) string { return "host module " + m.Key }
	o, err := cfg.groupOptions(g, "", shims, nil)
	if err != nil {
		var out []ItemProblem
		for _, m := range g.members {
			out = append(out, ItemProblem{item(m), Problem{ProblemBundleFailed, err.Error()}})
		}
		return nil, out
	}
	byFile := map[string][]EsbuildHostModule{} // real path → modules
	for _, m := range g.members {
		p := realPath(filepath.Join(cfg.Folder, filepath.FromSlash(m.Key)))
		if len(byFile[p]) == 0 {
			o.EntryPointsAdvanced = append(o.EntryPointsAdvanced, api.EntryPoint{InputPath: m.Key, OutputPath: m.ID})
		}
		byFile[p] = append(byFile[p], m)
	}
	o.Splitting = true
	r := api.Build(o)
	if len(r.Errors) > 0 {
		return nil, cfg.groupProblems(g, r.Errors)
	}
	var mf struct {
		Inputs map[string]struct {
			Format string `json:"format"`
		} `json:"inputs"`
		Outputs map[string]struct {
			EntryPoint string   `json:"entryPoint"`
			Exports    []string `json:"exports"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal([]byte(r.Metafile), &mf); err != nil {
		return nil, []ItemProblem{{"host modules", Problem{"internal", "esbuild's metafile: " + err.Error()}}}
	}
	names := map[string][]string{}
	var problems []ItemProblem
	for _, out := range mf.Outputs {
		if out.EntryPoint == "" {
			continue
		}
		for _, m := range byFile[realPath(filepath.Join(cfg.Folder, filepath.FromSlash(out.EntryPoint)))] {
			if mf.Inputs[out.EntryPoint].Format == "cjs" {
				problems = append(problems, ItemProblem{item(m), Problem{ProblemHostModuleCommonJS, fmt.Sprintf(
					"host-provided module %s is CommonJS; a host-provided module must be an ES module", m.Key)}})
				continue
			}
			names[m.ID] = nonNilStrings(slices.Sorted(slices.Values(out.Exports)))
		}
	}
	for _, m := range g.members {
		if _, ok := names[m.ID]; !ok && !slices.ContainsFunc(problems, func(p ItemProblem) bool { return p.Item == item(m) }) {
			problems = append(problems, ItemProblem{item(m), Problem{"internal", "esbuild's metafile has no output of it"}})
		}
	}
	slices.SortFunc(problems, func(a, b ItemProblem) int { return strings.Compare(a.Item, b.Item) })
	return names, problems
}

// groupSpecifier starts the specifier by which the entry of a group's
// module imports the module of the group whose index follows.
const groupSpecifier = "windmill-lite:group/"

// lateImport is an import() that the order sets aside, by the real path of
// the file that holds it and its specifier.
type lateImport struct{ file, spec string }

// lateImportsPlugins are the plugins of a group's module that resolve each
// import() of lates, which the order sets aside, to the late shim of the
// listed module that it imports (LateShim, from its export names in names,
// by ID through ids), and the late shim's own import of its CommonJS
// module (latePlugin). Every other import of that module, a static one
// included, resolves as without them: to the module's source when it is
// a module of the group, else to its shim. So no import() can load a
// module of the group before its copy registers it, and a late shim's
// then export reaches only the import() that it answers.
func lateImportsPlugins(lates map[lateImport]string, names map[string][]string, ids map[string]string) ([]api.Plugin, error) {
	if len(lates) == 0 {
		return nil, nil
	}
	esm, cjs := map[string]string{}, map[string]string{}
	var specs []string
	for li, key := range lates {
		specs = append(specs, regexp.QuoteMeta(li.spec))
		if _, ok := esm[key]; ok {
			continue
		}
		e, c, err := LateShim(key, names[ids[key]])
		if err != nil {
			return nil, err
		}
		esm[key], cjs[key] = string(e), string(c)
	}
	slices.Sort(specs)
	specs = slices.Compact(specs)
	redirect := api.Plugin{Name: "windmill-lite-late-imports", Setup: func(b api.PluginBuild) {
		b.OnResolve(api.OnResolveOptions{Filter: "^(?:" + strings.Join(specs, "|") + ")$"}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			if a.Kind != api.ResolveJSDynamicImport || a.Namespace != "file" {
				return api.OnResolveResult{}, nil
			}
			key, ok := lates[lateImport{realPath(a.Importer), a.Path}]
			if !ok {
				return api.OnResolveResult{}, nil
			}
			return api.OnResolveResult{Path: "late-import/" + key, Namespace: pluginNamespace}, nil
		})
		b.OnLoad(api.OnLoadOptions{Filter: "^late-import/", Namespace: pluginNamespace}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			text, ok := esm[strings.TrimPrefix(a.Path, "late-import/")]
			if !ok {
				return api.OnLoadResult{}, fmt.Errorf("no late shim of %s", a.Path)
			}
			return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
		})
	}}
	return []api.Plugin{redirect, *latePlugin(cjs)}, nil
}

// groupModule builds g's module: one ES module, without code splitting,
// whose entry, generated here, exports one loader per module of the group
// (groupLoader), `() => import(<the module's file>)`. The entry names each
// file by its index (groupSpecifier), which a plugin of the build resolves
// to the file, ahead of the entry's external rules, as an entry point
// escapes them. esbuild therefore holds each module of the group, and each
// package and file they import, once, and wraps each so that it is
// evaluated when it is first needed: a module of the group when its loader
// is first called or when a module of the group imports it, each after its
// imports, in their order, as in one module graph. Two keys whose files
// are one file load one module. The other listed modules resolve to their
// shims in shims; extra, ahead of the build's plugin, resolves the
// imports that the order sets aside to late shims (lateImportsPlugins).
// The env rewrite is applied once, under the first binding that no input
// of the build spells (EnvBinding or EnvBinding with a suffix), and its
// support module, the entry's inject files and its banner run when the
// group's module loads, before any of its modules.
func (cfg *CodebaseConfig) groupModule(g *hostGroup, shims map[string]string, extra []api.Plugin) (*esbuildOutput, []ItemProblem) {
	var entry strings.Builder
	entry.WriteString("// windmill-lite: the loaders of a group of host-provided modules (ADR 0010).\n")
	files := make([]string, len(g.members))
	for i, m := range g.members {
		files[i] = realPath(filepath.Join(cfg.Folder, filepath.FromSlash(m.Key)))
		fmt.Fprintf(&entry, "export const %s = () => import(%s);\n", groupLoader(i), jsString(groupSpecifier+strconv.Itoa(i)))
	}
	loaders := api.Plugin{Name: "windmill-lite-group", Setup: func(b api.PluginBuild) {
		b.OnResolve(api.OnResolveOptions{Filter: "^" + regexp.QuoteMeta(groupSpecifier) + "[0-9]+$"}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			i, err := strconv.Atoi(strings.TrimPrefix(a.Path, groupSpecifier))
			if err != nil || i < 0 || i >= len(files) {
				return api.OnResolveResult{}, fmt.Errorf("no module %s in the group", a.Path)
			}
			return api.OnResolveResult{Path: files[i], Namespace: "file"}, nil
		})
	}}
	all := func(p Problem) []ItemProblem {
		var out []ItemProblem
		for _, m := range g.members {
			out = append(out, ItemProblem{"host module " + m.Key, p})
		}
		return out
	}
	for n := 1; n <= 20; n++ {
		binding := EnvBinding
		if n > 1 {
			binding = fmt.Sprintf("%s_%d", EnvBinding, n)
		}
		o, err := cfg.groupOptions(g, binding, shims, extra)
		if err != nil {
			return nil, all(Problem{ProblemBundleFailed, err.Error()})
		}
		o.Plugins = append([]api.Plugin{loaders}, o.Plugins...)
		o.Stdin = &api.StdinOptions{Contents: entry.String(), ResolveDir: cfg.Folder, Loader: api.LoaderJS}
		r := api.Build(o)
		if len(r.Errors) > 0 {
			return nil, cfg.groupProblems(g, r.Errors)
		}
		if len(r.OutputFiles) != 1 {
			var names []string
			for _, f := range r.OutputFiles {
				names = append(names, filepath.ToSlash(f.Path))
			}
			return nil, all(Problem{ProblemUnsupported, fmt.Sprintf(
				"unsupported: a group of host-provided modules with %d output files (%s); only a single module is supported", len(r.OutputFiles), strings.Join(names, ", "))})
		}
		var meta struct {
			Inputs  map[string]json.RawMessage `json:"inputs"`
			Outputs map[string]struct {
				Inputs map[string]struct {
					BytesInOutput int `json:"bytesInOutput"`
				} `json:"inputs"`
			} `json:"outputs"`
		}
		if err := json.Unmarshal([]byte(r.Metafile), &meta); err != nil {
			return nil, all(Problem{"internal", "esbuild's metafile: " + err.Error()})
		}
		emitted := map[string]bool{}
		for _, o := range meta.Outputs {
			for n, in := range o.Inputs {
				if in.BytesInOutput > 0 {
					emitted[n] = true
				}
			}
		}
		inputs, err := cfg.inputTexts(meta.Inputs)
		if err != nil {
			return nil, all(Problem{"internal", err.Error()})
		}
		if slices.ContainsFunc(inputs, func(in string) bool { return spells(in, binding) }) {
			continue
		}
		mf, err := json.Marshal(map[string]any{"inputs": meta.Inputs})
		if err != nil {
			return nil, all(Problem{"internal", err.Error()})
		}
		return &esbuildOutput{text: r.OutputFiles[0].Contents, metafile: mf, emitted: emitted}, nil
	}
	return nil, all(Problem{ProblemBundleFailed, fmt.Sprintf("every candidate name for %s occurs in the bundle's sources", EnvBinding)})
}

// latePlugin resolves the specifier by which a late shim's ES module
// imports its CommonJS module (lateSpecifier) to that module's source,
// helpers, by the key of the host-provided module. It goes before the
// build's own plugin, which resolves nothing that its modules import.
func latePlugin(helpers map[string]string) *api.Plugin {
	return &api.Plugin{Name: "windmill-lite-late", Setup: func(b api.PluginBuild) {
		b.OnResolve(api.OnResolveOptions{Filter: "^" + regexp.QuoteMeta(lateSpecifier)}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			key := strings.TrimPrefix(a.Path, lateSpecifier)
			if _, ok := helpers[key]; !ok {
				return api.OnResolveResult{}, fmt.Errorf("no late shim of the host-provided module %s", key)
			}
			return api.OnResolveResult{Path: "late/" + key, Namespace: pluginNamespace}, nil
		})
		b.OnLoad(api.OnLoadOptions{Filter: "^late/", Namespace: pluginNamespace}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			text := helpers[strings.TrimPrefix(a.Path, "late/")]
			return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
		})
	}}
}

// esbuildGraph is what the load-order analysis reads of an esbuild bundle
// of the listed module whose file is entry (relative to the folder): its
// imports of other listed modules, from the bundle's metafile. esbuild
// names each file by its path relative to the folder, and resolves each
// import to the file it names, with the specifier as original when the two
// differ.
//
// An import resolves to a listed module when it names that module's file
// (whose source the build's plugin replaced with the module's shim) or its
// plugin path (host/<key>, a package). The lazy imports are filled in by
// lazyOfGraphs.
func esbuildGraph(folder, entry string, metafile json.RawMessage, listed []CodebaseHostModule) (importGraph, error) {
	var mf struct {
		Inputs map[string]struct {
			Imports []struct {
				Path     string `json:"path"`
				Kind     string `json:"kind"`
				Original string `json:"original"`
				External bool   `json:"external"`
			} `json:"imports"`
		} `json:"inputs"`
	}
	if err := json.Unmarshal(metafile, &mf); err != nil {
		return importGraph{}, fmt.Errorf("bundle: esbuild's metafile: %w", err)
	}
	real := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(folder, filepath.FromSlash(p))
		}
		return realPath(p)
	}
	own := real(entry)
	byFile, byPlugin := map[string]string{}, map[string]string{}
	for _, m := range listed {
		if m.Package != "" {
			byPlugin[pluginNamespace+":host/"+m.Key] = m.Key
		} else if p := real(m.File); p != own {
			byFile[p] = m.Key
		}
	}
	g := importGraph{Imports: []hostImport{}, Lazy: map[string][]string{}}
	for _, from := range slices.Sorted(maps.Keys(mf.Inputs)) {
		for _, im := range mf.Inputs[from].Imports {
			if im.External {
				continue
			}
			key, ok := byPlugin[im.Path]
			if !ok && fileInput(im.Path) {
				key, ok = byFile[real(im.Path)]
			}
			if !ok {
				continue
			}
			spec := im.Original
			if spec == "" {
				spec = im.Path
			}
			g.Imports = append(g.Imports, hostImport{From: from, Kind: im.Kind, Specifier: spec, Host: key})
		}
	}
	return g, nil
}

// lazyOfGraphs fills in each graph's lazy imports: the build helper parses
// every module of the folder or its packages that holds an import() of a
// listed module, with the syntax of the loader esbuild read it with (that of the codebase entry
// whose settings built the graph's module).
//
// A module of another loader holds no JavaScript to parse. A module that
// two graphs read with two syntaxes is parsed with the first: the other
// graph takes it as importing nothing lazily, the reading that orders more.
func lazyOfGraphs(ctx context.Context, bc *BunConfig, base *helperRequest, graphs map[string]*importGraph, settings map[string]*CodebaseSettings) error {
	type use struct{ id, input, file string }
	var uses []use
	syntaxes := map[string]string{} // absolute path → the syntax it is parsed with
	var mods []helperLazyModule
	for _, id := range slices.Sorted(maps.Keys(graphs)) {
		seen := map[string]bool{}
		for _, im := range graphs[id].Imports {
			if im.Kind != "dynamic-import" || seen[im.From] || !fileInput(im.From) {
				continue
			}
			seen[im.From] = true
			syntax := settings[id].loaderFor(im.From)
			if syntax != "ts" && syntax != "tsx" && syntax != "js" && syntax != "jsx" {
				continue
			}
			file := im.From
			if !filepath.IsAbs(file) {
				file = filepath.Join(bc.Folder, filepath.FromSlash(file))
			}
			switch had, ok := syntaxes[file]; {
			case !ok:
				syntaxes[file] = syntax
				mods = append(mods, helperLazyModule{File: file, Syntax: syntax})
			case had != syntax:
				continue
			}
			uses = append(uses, use{id, im.From, file})
		}
	}
	if len(mods) == 0 {
		return nil
	}
	req := *base
	req.Op, req.HostModules, req.Lazy = "lazy", []helperHostModule{}, mods
	resp, err := runHelper(ctx, bc, &req)
	if err != nil {
		return err
	}
	for _, u := range uses {
		graphs[u.id].Lazy[u.input] = resp.Lazy[u.file]
	}
	return nil
}

// esbuildRewritten bundles e with the env rewrite under the first binding
// that no input of the bundle spells, EnvBinding or EnvBinding with a
// suffix, and with the shims of the listed modules (and extra, when not
// nil): the build of a host plugin that esbuild builds.
func (cfg *CodebaseConfig) esbuildRewritten(e CodebaseScript, s *CodebaseSettings, shims map[string]string, extra *api.Plugin) (*esbuildOutput, *Problem) {
	for n := 1; n <= 20; n++ {
		binding := EnvBinding
		if n > 1 {
			binding = fmt.Sprintf("%s_%d", EnvBinding, n)
		}
		out, inputs, _, _, p := cfg.esbuild(e, s, binding, shims, extra)
		if p != nil {
			return nil, p
		}
		spelled := false
		for _, in := range inputs {
			if spells(in, binding) {
				spelled = true
				break
			}
		}
		if spelled {
			continue
		}
		return out, nil
	}
	return nil, &Problem{ProblemBundleFailed, fmt.Sprintf("every candidate name for %s occurs in the bundle's sources", EnvBinding)}
}

// shimFile is where the shim of the host-provided module id goes below the
// bundle directory out.
func shimFile(out, id string) string {
	return filepath.Join(out, "scripts", "bun", "provided", "shims", filepath.FromSlash(id)+".mjs")
}

// outsideModule resolves key, a host contract's host_modules entry or its
// plugin, as a module outside the folder root: a clean relative path that
// leaves the root, of a regular file inside the relative_path directory of
// one of codebases (relative to the root, as wmill.yaml gives it). It
// returns the module, or why key is not one, as a clause such as "it leaves
// the folder, and it is not a file"; ok is false when key does not leave
// the root, so it is something else.
//
// The module takes the settings of the deepest entry whose relative_path
// holds the file. When several entries share that relative_path, it takes
// those of the first catch-all among them (isCatchAll), or of the first of
// them when none is one.
func outsideModule(root, key string, codebases []syncfolder.Codebase) (m EsbuildHostModule, ok bool, why string) {
	rel := path.Clean(key)
	if rel != key || !strings.HasPrefix(rel, "../") {
		return EsbuildHostModule{}, false, ""
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Stat(abs)
	if err != nil {
		return EsbuildHostModule{}, true, fmt.Sprintf("it leaves the folder, and %v", err)
	}
	if !fi.Mode().IsRegular() {
		return EsbuildHostModule{}, true, "it leaves the folder, and it is not a file"
	}
	// A directory's depth is the length of its clean path (filepath.Join
	// cleans it): every candidate holds the file, so a deeper one has a
	// longer path, even the filesystem root's child against the root. Two
	// of one length are one directory, a tie, which the first catch-all
	// wins.
	best, depth, catchAll := -1, -1, false
	for i, c := range codebases {
		if c.RelativePath == "" {
			continue
		}
		dir := filepath.Join(root, filepath.FromSlash(c.RelativePath))
		r, err := filepath.Rel(dir, abs)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			continue
		}
		switch d := len(dir); {
		case d > depth:
			best, depth, catchAll = i, d, isCatchAll(c)
		case d == depth && !catchAll && isCatchAll(c):
			best, catchAll = i, true
		}
	}
	if best < 0 {
		return EsbuildHostModule{}, true, "it leaves the folder, and no codebases entry's relative_path holds it"
	}
	return EsbuildHostModule{ID: OutsideID(rel), Key: key, Settings: codebases[best].Settings}, true, ""
}

// isCatchAll reports whether the codebases entry c is a catch-all: it has
// no includes, or an includes glob that is exactly `**`, and no excludes.
// Only those fields decide it, not the scripts that the folder holds.
//
// Windmill gives a script the first entry that selects it ([SY-8]). So a
// folder lists its carve-outs, the entries for scripts that need other
// settings such as extra assets, before its catch-all. When a catch-all
// and a carve-out tie at the deepest directory that holds a file outside
// the folder, the file is built with the catch-all's settings, so a host
// plugin brings the catch-all's assets, not the carve-out's. A deeper
// carve-out still wins over a catch-all, and brings its own assets.
//
// [SY-8]: https://github.com/invakid404/windmill-lite/blob/main/docs/semantics/openflow.md#sy-8
func isCatchAll(c syncfolder.Codebase) bool {
	return (c.Includes == nil || slices.Contains(c.Includes, "**")) && len(c.Excludes) == 0
}
