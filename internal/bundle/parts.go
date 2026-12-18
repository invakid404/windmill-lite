package bundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/invakid404/windmill-lite/internal/engine"
	"github.com/invakid404/windmill-lite/internal/ir"
	"github.com/invakid404/windmill-lite/internal/syncfolder"
)

// ProgramFile is the bundle path of the program of a bundle without parts.
const ProgramFile = "ir.json"

// PartProgramFile is the bundle path of the program of the part name of a
// bundle with parts (ADR 0014): parts/<name>/ir.json.
func PartProgramFile(name string) string { return path.Join("parts", name, ProgramFile) }

// PartEntry is one part of a bundle with parts (ADR 0014). Its program is
// PartProgramFile of its name, which Files covers.
type PartEntry struct {
	// HostModules are the keys of the host-provided modules that the part
	// lists, in the bundle's registration order (Manifest.HostModules):
	// the modules that the part's processes register.
	HostModules []string `json:"host_modules"`
	// PluginPart is the part of the bundle's host plugin that the part's
	// processes load; empty when they load no plugin.
	PluginPart string `json:"plugin_part,omitempty"`
	// Deviations are the deviations in effect for the part, as the
	// manifest's Deviations lists the bundle's: those of the part's
	// program, of the module-state mode, and of every bundle.
	Deviations []string `json:"deviations"`
}

// ErrPart marks the error of Manifest.Program for a part selection that
// does not fit the bundle: none for a bundle with parts, an unknown part,
// or a part of a bundle without parts. errors.Is reports it.
var ErrPart = errors.New("bundle: no such part")

// partError is an ErrPart error with its own text.
type partError string

func (e partError) Error() string        { return string(e) }
func (e partError) Is(target error) bool { return target == ErrPart }

// Program returns the bundle path of the program that a runtime opening
// the part part runs, and the part's entry: ProgramFile and nil for a
// bundle without parts, whose only selection is "". A bundle with parts
// needs one of its parts. Every refusal is an ErrPart error that names the
// bundle's parts.
func (m *Manifest) Program(part string) (string, *PartEntry, error) {
	if m.Parts == nil {
		if part != "" {
			return "", nil, partError(fmt.Sprintf("bundle: the part %q is selected, and the bundle has no parts", part))
		}
		return ProgramFile, nil, nil
	}
	names := m.PartNames()
	if part == "" {
		return "", nil, partError(fmt.Sprintf("bundle: the bundle has the parts %s, and none is selected", strings.Join(names, ", ")))
	}
	e, ok := m.Parts[part]
	if !ok {
		return "", nil, partError(fmt.Sprintf("bundle: the bundle has no part %q; its parts are %s", part, strings.Join(names, ", ")))
	}
	return PartProgramFile(part), &e, nil
}

// PartNames returns the names of the bundle's parts, sorted; nil for a
// bundle without parts.
func (m *Manifest) PartNames() []string {
	if m.Parts == nil {
		return nil
	}
	names := make([]string, 0, len(m.Parts))
	for n := range m.Parts {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// checkParts is ParseManifest's check of a bundle's parts, given the
// manifest's bytes, data. A manifest with parts is the encoding of its own
// fields, so no field name differs in case and no value is null where a
// part's field has a type. Its contract is a valid contract whose parts
// are the manifest's, each a valid part name whose program Files lists. Its
// host plugin is the contract's. Its host-provided modules are each listed
// once, by key and by ID, and are exactly the modules that the parts list.
// Each part lists the modules that its contract lists, in the bundle's
// registration order, and the plugin part that its contract names.
func (m *Manifest) checkParts(data []byte) error {
	if m.Parts == nil {
		if m.Contract.Parts != nil {
			return errors.New("its contract has parts, and it lists none")
		}
		return nil
	}
	if len(m.Parts) == 0 {
		return errors.New("it lists no parts in parts")
	}
	if canon, err := m.Canonical(); err != nil || !bytes.Equal(canon, data) {
		return errors.New("it lists parts, and it is not the encoding of a manifest's fields: a field's name or a value's type is not the manifest's")
	}
	if m.Contract.Parts == nil {
		return errors.New("it lists parts, and its contract has none")
	}
	if err := m.Contract.Validate(); err != nil {
		return fmt.Errorf("its contract: %w", err)
	}
	if !slices.Equal(m.PartNames(), m.Contract.PartNames()) {
		return fmt.Errorf("it lists the parts %s, and its contract %s", strings.Join(m.PartNames(), ", "), strings.Join(m.Contract.PartNames(), ", "))
	}
	switch {
	case m.Contract.Plugin == "" && m.Plugin != nil:
		return fmt.Errorf("it lists the host plugin %q, and its contract names none", m.Plugin.Key)
	case m.Contract.Plugin != "" && (m.Plugin == nil || m.Plugin.Key != m.Contract.Plugin):
		return fmt.Errorf("its contract names the host plugin %q, and it does not list that plugin", m.Contract.Plugin)
	}
	order := map[string]int{}
	ids := map[string]bool{}
	for i, h := range m.HostModules {
		if _, dup := order[h.Key]; dup || ids[h.ID] {
			return fmt.Errorf("it lists the host-provided module %q (%s) twice, by key or by ID", h.Key, h.ID)
		}
		// A part's processes register the copy of the ID under the key, so
		// the ID is the key's own.
		if want := hostModuleID(h.Key); h.ID != want {
			return fmt.Errorf("it lists the host-provided module %q with the ID %q, and its ID is %q", h.Key, h.ID, want)
		}
		order[h.Key], ids[h.ID] = i, true
	}
	listed := map[string]bool{}
	for _, n := range m.PartNames() {
		e := m.Parts[n]
		if !ir.ValidPartName(n) {
			return fmt.Errorf("it lists the part %q, which is not a part name", n)
		}
		if _, ok := m.Files[PartProgramFile(n)]; !ok {
			return fmt.Errorf("it lists the part %q without its program %s", n, PartProgramFile(n))
		}
		if e.HostModules == nil || e.Deviations == nil {
			return fmt.Errorf("the part %q lists its host_modules or its deviations as null, not as a list", n)
		}
		last := -1
		for _, key := range e.HostModules {
			i, ok := order[key]
			if !ok || i <= last {
				return fmt.Errorf("the part %q lists the host-provided module %q, which is not the bundle's next module in registration order", n, key)
			}
			last = i
			listed[key] = true
		}
		if want := m.Contract.Parts[n].HostModules; !slices.Equal(slices.Sorted(slices.Values(e.HostModules)), slices.Sorted(slices.Values(want))) {
			return fmt.Errorf("the part %q lists the host-provided modules %s, and its contract %s", n, strings.Join(e.HostModules, ", "), strings.Join(want, ", "))
		}
		if e.PluginPart != "" && (m.Plugin == nil || !ir.ValidPartName(e.PluginPart)) {
			return fmt.Errorf("the part %q names the plugin's part %q, and the bundle has no host plugin or that is not a part name", n, e.PluginPart)
		}
		if e.PluginPart != m.Contract.Parts[n].PluginPart {
			return fmt.Errorf("the part %q names the plugin's part %q, and its contract %q", n, e.PluginPart, m.Contract.Parts[n].PluginPart)
		}
	}
	for _, h := range m.HostModules {
		if !listed[h.Key] {
			return fmt.Errorf("it lists the host-provided module %q, which no part lists", h.Key)
		}
	}
	if _, ok := m.Files[ProgramFile]; ok {
		return fmt.Errorf("it lists parts and %s, the program of a bundle without parts", ProgramFile)
	}
	return nil
}

// CheckProgram checks that prog, read from the file that Program gives
// for part, is the program of that part. In a bundle with parts, the
// program's contract is the part's contract (ir.Contract.Part of the
// manifest's contract), and its roots are that contract's roots, flows and
// scripts apart, in contract order. A program that another part's file
// holds, whose digest the manifest lists, passes Verify without a pinned
// digest; a runtime checks the program before any process starts. A
// bundle without parts is not checked.
func (m *Manifest) CheckProgram(part string, prog *ir.Program) error {
	if m.Parts == nil {
		return nil
	}
	want := m.Contract.Part(part)
	if want == nil {
		_, _, err := m.Program(part)
		return err
	}
	file := PartProgramFile(part)
	got, err := canonicalJSON(prog.Contract)
	if err != nil {
		return fmt.Errorf("bundle: %s: %w", file, err)
	}
	exp, err := canonicalJSON(*want)
	if err != nil {
		return fmt.Errorf("bundle: %s: %w", file, err)
	}
	if !bytes.Equal(got, exp) {
		return fmt.Errorf("bundle: %s is not the program of the part %s: its contract is not the part's", file, part)
	}
	flows, scripts := []string{}, []string{}
	for _, r := range want.Roots {
		if r.Flow != "" {
			flows = append(flows, r.Flow)
		} else {
			scripts = append(scripts, r.Script)
		}
	}
	if !slices.Equal(prog.Roots.Flows, flows) || !slices.Equal(prog.Roots.Scripts, scripts) {
		return fmt.Errorf("bundle: %s is not the program of the part %s: its roots are not the part's", file, part)
	}
	return nil
}

// canonicalJSON is the canonical encoding of v (Canonicalize).
func canonicalJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return Canonicalize(b)
}

// plan is what a build makes a bundle of: the program of a bundle without
// parts, or the program of each part (ADR 0014), and the union of what
// they need, each once: the scripts of every program, the host-provided
// modules that any part lists, and the plugin.
type plan struct {
	// program is the program of a bundle without parts; nil with parts.
	program *ir.Program
	// parts holds each part's program by name; nil without parts.
	parts map[string]*ir.Program
	// contract is the contract that the manifest records: the program's,
	// or the whole contract with its parts.
	contract ir.Contract
	// scripts are the scripts of every program, by inventory id.
	scripts map[string]*ir.Script
	// hostModules are the keys of the listed modules, each once, in the
	// order of the contract, or of the parts by name and then each part's.
	hostModules []string
	// plugin is the key of the host plugin, or "".
	plugin string
	// deviations are those of every program, each once.
	deviations []string
}

// compilePlan compiles the contract: as one program without parts, or one
// program for each part. A part's errors name the part.
func compilePlan(folder *syncfolder.Folder, contract *ir.Contract, opts ir.Options) (*plan, error) {
	if contract == nil || contract.Parts == nil {
		prog, err := ir.Compile(folder, contract, opts)
		if err != nil {
			return nil, err
		}
		return &plan{program: prog, contract: prog.Contract, scripts: prog.Scripts,
			hostModules: prog.Contract.HostModules, plugin: prog.Contract.Plugin, deviations: prog.Deviations}, nil
	}
	if err := contract.Validate(); err != nil {
		return nil, err
	}
	p := &plan{parts: map[string]*ir.Program{}, contract: *contract, scripts: map[string]*ir.Script{}, plugin: contract.Plugin}
	var errs []error
	seenModule, seenDeviation := map[string]bool{}, map[string]bool{}
	for _, name := range contract.PartNames() {
		prog, err := ir.Compile(folder, contract.Part(name), opts)
		if err != nil {
			errs = append(errs, partErrors(name, err)...)
			continue
		}
		p.parts[name] = prog
		for id, s := range prog.Scripts {
			if other, ok := p.scripts[id]; ok && (other.ContentDigest != s.ContentDigest || other.ImportBase != s.ImportBase || other.Bundling != s.Bundling) {
				// One id is one script of the folder, so the parts compile
				// it alike.
				return nil, fmt.Errorf("bundle: two parts compile the script %s differently", id)
			}
			p.scripts[id] = s
		}
		for _, key := range prog.Contract.HostModules {
			if !seenModule[key] {
				seenModule[key] = true
				p.hostModules = append(p.hostModules, key)
			}
		}
		for _, d := range prog.Deviations {
			if !seenDeviation[d] {
				seenDeviation[d] = true
				p.deviations = append(p.deviations, d)
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return p, nil
}

// partErrors names the part in each of its compile errors, which Compile
// joins.
func partErrors(name string, err error) []error {
	var each []error
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		each = j.Unwrap()
	} else {
		each = []error{err}
	}
	out := make([]error, len(each))
	for i, e := range each {
		out[i] = fmt.Errorf("part %s: %w", name, e)
	}
	return out
}

// programs returns the programs to write, by bundle path.
func (p *plan) programs() map[string]*ir.Program {
	if p.parts == nil {
		return map[string]*ir.Program{ProgramFile: p.program}
	}
	out := make(map[string]*ir.Program, len(p.parts))
	for n, prog := range p.parts {
		out[PartProgramFile(n)] = prog
	}
	return out
}

// manifestParts returns the manifest's parts, with each part's modules in
// the bundle's registration order (registered); nil without parts.
func (p *plan) manifestParts(registered []HostModuleEntry, mode engine.ModuleState, shared bool) map[string]PartEntry {
	if p.parts == nil {
		return nil
	}
	out := make(map[string]PartEntry, len(p.parts))
	for n, prog := range p.parts {
		listed := map[string]bool{}
		for _, key := range prog.Contract.HostModules {
			listed[key] = true
		}
		e := PartEntry{HostModules: []string{}, PluginPart: p.contract.Parts[n].PluginPart,
			Deviations: manifestDeviations(prog.Deviations, mode, shared)}
		for _, h := range registered {
			if listed[h.Key] {
				e.HostModules = append(e.HostModules, h.Key)
			}
		}
		out[n] = e
	}
	return out
}

// partHostModuleProblems refuses what a part's processes would load
// without its registration (ProblemPartHostModule): a script that the part
// reaches and that imports a host-provided module that the part does not
// list, and a module that the part lists and that imports one. Each
// script and module has one copy in the bundle, in which every module
// that any part lists is a shim that reads the registry, and a part's
// processes register only the part's modules. metaOf gives a script's
// metadata, nil for none; byKey a listed module's, by key.
func partHostModuleProblems(parts map[string]*ir.Program, names map[string]string, metaOf func(id string) *ScriptMeta, byKey map[string]*HostModuleMeta) []ItemProblem {
	var problems []ItemProblem
	partNames := make([]string, 0, len(parts))
	for n := range parts {
		partNames = append(partNames, n)
	}
	slices.Sort(partNames)
	for _, n := range partNames {
		prog := parts[n]
		listed := map[string]bool{}
		for _, key := range prog.Contract.HostModules {
			listed[key] = true
		}
		ids := make([]string, 0, len(prog.Scripts))
		for id := range prog.Scripts {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			meta := metaOf(id)
			if meta == nil {
				continue
			}
			for _, key := range meta.HostModules {
				if !listed[key] {
					problems = append(problems, ItemProblem{names[id], Problem{ProblemPartHostModule,
						"the part " + n + " reaches this script, which imports the host-provided module " + key +
							", and the part does not list it: add it to the part's host_modules"}})
				}
			}
		}
		for _, key := range prog.Contract.HostModules {
			meta := byKey[key]
			if meta == nil {
				continue
			}
			for _, other := range meta.HostModules {
				if !listed[other] {
					problems = append(problems, ItemProblem{"host module " + key, Problem{ProblemPartHostModule,
						"the part " + n + " lists this module, which imports the host-provided module " + other +
							", and the part does not list it: add it to the part's host_modules"}})
				}
			}
		}
	}
	return problems
}

// hostModuleID is the ID that Build gives the host-provided module of key,
// by which the bundle names its copy: OutsideID's for a file outside the
// folder, else the Windmill path of the folder's script whose source file
// key is, by the sync folder's rule (syncfolder.ScriptPath), which names
// the scripts that Build reads.
func hostModuleID(key string) string {
	if strings.HasPrefix(key, "../") {
		return OutsideID(key)
	}
	return syncfolder.ScriptPath(key)
}

// partPluginProblems refuses, in a bundle with parts, every use of the
// host plugin's module other than as the plugin (ProblemPartPlugin): a
// script of a part that is the module, a host-provided module that is it,
// and a script or a host-provided module whose copy inlines it, directly
// or through other modules. Such a copy would run the plugin's top level
// in every process that loads it, whichever part of the plugin the process
// selects, or none. Files are compared by their identity (os.SameFile), so
// a symbolic or hard link to the module is the module. root is the sync
// root and file the module's path from it. names gives how problems name a
// script. scripts gives the files that a Bun script's copy inlined, by
// script ID; hostModules a Bun host-provided module's own file and the
// files that its copy inlined, by key; read the files that an esbuild copy
// read (readInputs), by script ID or by "host module <key>". All are paths
// from the sync root.
func partPluginProblems(root, file string, prog map[string]*ir.Script, names map[string]string, scripts, hostModules, read map[string][]string) []ItemProblem {
	plugin, err := os.Stat(filepath.Join(root, filepath.FromSlash(file)))
	if err != nil {
		// resolvePlugin has refused a plugin that is no file.
		return nil
	}
	seen := map[string]bool{}
	isPlugin := func(rel string) bool {
		same, ok := seen[rel]
		if !ok {
			fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
			same = err == nil && os.SameFile(fi, plugin)
			seen[rel] = same
		}
		return same
	}
	var problems []ItemProblem
	add := func(item, why string) {
		problems = append(problems, ItemProblem{item, Problem{ProblemPartPlugin,
			"the bundle has parts, and " + why + " the host plugin's module " + file +
				": a part's processes load that module only as its plugin, so move what is shared into a module of its own"}})
	}
	for _, id := range slices.Sorted(maps.Keys(prog)) {
		if s := prog[id]; s.Kind == ir.PathScript && s.File != "" && isPlugin(s.File) {
			add(names[id], "this script is")
		}
	}
	for _, id := range slices.Sorted(maps.Keys(scripts)) {
		if slices.ContainsFunc(scripts[id], isPlugin) {
			add(names[id], "this script imports")
		}
	}
	for _, key := range slices.Sorted(maps.Keys(hostModules)) {
		switch files := hostModules[key]; {
		case len(files) > 0 && isPlugin(files[0]):
			add("host module "+key, "this module is")
		case slices.ContainsFunc(files, isPlugin):
			add("host module "+key, "this module imports")
		}
	}
	for _, item := range slices.Sorted(maps.Keys(read)) {
		if slices.ContainsFunc(read[item], isPlugin) {
			if n, ok := names[item]; ok {
				item = n
			}
			add(item, "this copy includes")
		}
	}
	return problems
}

// readInputs are the files that an esbuild bundle read, from its
// metafile, inside the folder or outside it, by their paths from the sync
// root: every input that is a file, a package's under node_modules
// included, and not esbuild's own. The part_plugin check reads them all;
// the sources that a bundle records are chosen apart (folderInputs).
func readInputs(metafile json.RawMessage) []string {
	var mf struct {
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if json.Unmarshal(metafile, &mf) != nil {
		return nil
	}
	var out []string
	for p := range mf.Inputs {
		if strings.HasPrefix(p, pluginNamespace+":") || strings.HasPrefix(p, "<") && strings.HasSuffix(p, ">") {
			continue
		}
		out = append(out, path.Clean(p))
	}
	slices.Sort(out)
	return out
}
