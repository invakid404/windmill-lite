package bundle

import (
	"errors"
	"fmt"
	"path"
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

// checkParts is ParseManifest's check of a bundle's parts: the contract's
// parts and the manifest's are the same names, each a valid part name whose
// program Files lists; each part's host-provided modules are modules of the
// bundle, in its registration order; a part that names a part of the
// plugin is in a bundle with a plugin, and so is the contract's own one.
func (m *Manifest) checkParts() error {
	if m.Parts == nil {
		if m.Contract.Parts != nil {
			return errors.New("its contract has parts, and it lists none")
		}
		return nil
	}
	if len(m.Parts) == 0 {
		return errors.New("it lists no parts in parts")
	}
	if !slices.Equal(m.PartNames(), m.Contract.PartNames()) {
		return fmt.Errorf("it lists the parts %s, and its contract %s", strings.Join(m.PartNames(), ", "), strings.Join(m.Contract.PartNames(), ", "))
	}
	order := map[string]int{}
	for i, h := range m.HostModules {
		order[h.Key] = i
	}
	for _, n := range m.PartNames() {
		e := m.Parts[n]
		if !ir.ValidPartName(n) {
			return fmt.Errorf("it lists the part %q, which is not a part name", n)
		}
		if _, ok := m.Files[PartProgramFile(n)]; !ok {
			return fmt.Errorf("it lists the part %q without its program %s", n, PartProgramFile(n))
		}
		last := -1
		for _, key := range e.HostModules {
			i, ok := order[key]
			if !ok || i <= last {
				return fmt.Errorf("the part %q lists the host-provided module %q, which is not the bundle's next module in registration order", n, key)
			}
			last = i
		}
		if e.PluginPart != "" && (m.Plugin == nil || !ir.ValidPartName(e.PluginPart)) {
			return fmt.Errorf("the part %q names the plugin's part %q, and the bundle has no host plugin or that is not a part name", n, e.PluginPart)
		}
		if e.PluginPart != m.Contract.Parts[n].PluginPart {
			return fmt.Errorf("the part %q names the plugin's part %q, and its contract %q", n, e.PluginPart, m.Contract.Parts[n].PluginPart)
		}
	}
	if _, ok := m.Files[ProgramFile]; ok {
		return fmt.Errorf("it lists parts and %s, the program of a bundle without parts", ProgramFile)
	}
	return nil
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
