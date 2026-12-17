package ir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/invakid404/windmill-lite/internal/yamlx"
)

// Contract is the host contract, the build's second input beside the sync
// folder (0002): the bundle's roots, its mandatory host-provided call sites,
// its host-provided modules and its host plugin. A contract with Parts
// declares them in its parts instead (0014), and keeps only Plugin.
type Contract struct {
	// Roots are the flows and scripts the host runs, and every by-path
	// target that steps dispatch locally with runScript* or runFlow*.
	// A contract with Parts has none: each part lists its own.
	Roots []Root `json:"roots,omitempty"`
	// Provided are the mandatory host-provided call sites. Each site's
	// target is opaque to the compiler: it is not loaded, validated or
	// bundled unless another path reaches it.
	Provided []ProvidedSite `json:"provided,omitempty"`
	// HostModules are the module paths whose one instance the host and
	// every script share (0010, deviation D12). The build resolves them;
	// the compiler only records them.
	HostModules []string `json:"host_modules,omitempty"`
	// Plugin, when set, is the module path of the host plugin (0008) that
	// the build bundles into the bundle's plugins/ directory, named as a
	// host-provided module is in HostModules: the file of a Bun script of
	// the folder, a codebase script included, or a file of a codebase
	// entry outside the folder, by its path from the sync root. A warm
	// runtime loads it as it loads the plugin that wl.Options.Plugin names
	// (0004, host plugins). The compiler only records it. In a contract
	// with Parts it is the one plugin module that defines the plugin's
	// parts, which each part names in its PluginPart.
	Plugin string `json:"plugin,omitempty"`
	// Parts, when set, split the bundle into named parts (0014): each part
	// has its own roots, provided sites and host-provided modules, and
	// uses one part of the plugin, or none. A host opens one part of the
	// bundle. Without Parts, the contract is the bundle's one implicit
	// part.
	Parts map[string]Part `json:"parts,omitempty"`
}

// Part is one part of a contract with parts (0014): the fields of a
// contract without parts, and the part of the plugin that it uses.
type Part struct {
	Roots       []Root         `json:"roots"`
	Provided    []ProvidedSite `json:"provided,omitempty"`
	HostModules []string       `json:"host_modules,omitempty"`
	// PluginPart names the part of the contract's plugin that the part's
	// processes load; empty means none, and they load no plugin.
	PluginPart string `json:"plugin_part,omitempty"`
}

// MaxPartName is the longest part name, in bytes.
const MaxPartName = 64

// ValidPartName reports whether name can name a part, of a contract or of
// a plugin: 1 to MaxPartName lower-case ASCII letters, digits, '-' and
// '_', starting with a letter or a digit. A part's program is a file of
// the bundle named by its part, so the name is a path segment that no
// file system folds.
func ValidPartName(name string) bool {
	if name == "" || len(name) > MaxPartName || name[0] == '-' || name[0] == '_' {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// PartNames returns the names of the contract's parts, sorted; nil for a
// contract without parts.
func (c *Contract) PartNames() []string {
	if len(c.Parts) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Parts))
	for n := range c.Parts {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Part returns the contract that the part name compiles against: its
// roots, provided sites and host-provided modules, and the contract's
// plugin when the part uses a part of it. It returns nil when the
// contract has no such part.
func (c *Contract) Part(name string) *Contract {
	p, ok := c.Parts[name]
	if !ok {
		return nil
	}
	pc := &Contract{Roots: p.Roots, Provided: p.Provided, HostModules: p.HostModules}
	if p.PluginPart != "" {
		pc.Plugin = c.Plugin
	}
	return pc
}

// Root is one root of the bundle: exactly one of Flow and Script is set.
type Root struct {
	Flow   string `json:"flow,omitempty"`
	Script string `json:"script,omitempty"`
}

// ProvidedSite is a mandatory host-provided call site: the site a selector
// names, and its provider, which is a static value or a provider the host
// registers by name at run time.
type ProvidedSite struct {
	Selector Selector `json:"selector"`
	// Static is the provider's value as JSON text, verbatim; nil when the
	// provider is named.
	Static json.RawMessage `json:"static,omitempty"`
	// Provider is the name of the provider the host registers.
	Provider string `json:"provider,omitempty"`
	// Mandatory is always true: the contract lists only mandatory sites.
	Mandatory bool `json:"mandatory"`
}

// Selector names call sites (0008). It is either a module selector (Flow and
// Module, with an optional Occurrence, Iterations or Branches) or a script
// selector (Script).
type Selector struct {
	// Flow is the path of a flow: the root or a by-path flow. Body modules
	// of containers belong to their enclosing flow.
	Flow string `json:"flow,omitempty"`
	// Module is a module id in any module list of Flow. It is a pointer
	// because a module id may be "" (OF-2): nil means the selector has no
	// module field.
	Module *string `json:"module,omitempty"`
	// Occurrence selects the occurrence k, from 0 in list order, of an id
	// that occurs more than once in one module list. It is required for
	// such an id; a unique id is its own occurrence 0.
	Occurrence *int `json:"occurrence,omitempty"`
	// Iterations and Branches narrow a body module to some iterations or
	// branches. Branches holds indexes as decimal text, and "default".
	Iterations []int    `json:"iterations,omitempty"`
	Branches   []string `json:"branches,omitempty"`
	// Script selects every call of a script: a script step by its path, or
	// an inline step by `<flow path>/<module id>`.
	Script string `json:"script,omitempty"`
}

// String returns the selector as compact text, for messages.
func (s Selector) String() string {
	if s.Script != "" {
		return "{script: " + s.Script + "}"
	}
	module := "<none>"
	if s.Module != nil {
		module = strconv.Quote(*s.Module)
	}
	t := "{flow: " + s.Flow + ", module: " + module
	if s.Occurrence != nil {
		t += ", occurrence: " + strconv.Itoa(*s.Occurrence)
	}
	return t + "}"
}

// ParseContract reads a host contract from YAML or JSON. The YAML is read
// with the sync folder's dialect (internal/yamlx). Every object is decoded
// strictly: unknown and repeated keys are errors, and names are
// case-sensitive.
func ParseContract(src []byte) (*Contract, error) {
	text, err := yamlx.ToJSON(src)
	if err != nil {
		return nil, contractError("%v", err)
	}
	var c Contract
	top, err := object(text, "contract", "roots", "provided", "host_modules", "plugin", "parts")
	if err != nil {
		return nil, err
	}
	if raw, ok := top["parts"]; ok {
		for _, k := range []string{"roots", "provided", "host_modules"} {
			if _, ok := top[k]; ok {
				return nil, contractError("%s: a contract with parts lists its %s in each part", k, k)
			}
		}
		if c.Parts, err = parseParts(raw); err != nil {
			return nil, err
		}
	} else if c.Roots, c.Provided, c.HostModules, err = parseBody(top, ""); err != nil {
		return nil, err
	}
	if raw, ok := top["plugin"]; ok {
		s, err := str(raw, "plugin")
		if err != nil {
			return nil, err
		}
		if s == "" {
			return nil, contractError("plugin: empty path")
		}
		c.Plugin = s
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// parseBody reads the roots, the provided sites and the host-provided
// modules of a contract, or of one of its parts, from its object m. at
// prefixes each field's name in errors: "" for a contract, "parts.<name>."
// for a part.
func parseBody(m map[string]json.RawMessage, at string) (roots []Root, provided []ProvidedSite, hostModules []string, err error) {
	items, err := array(m["roots"], at+"roots")
	if err != nil {
		return nil, nil, nil, err
	}
	for i, r := range items {
		root, err := parseRoot(r, fmt.Sprintf("%sroots[%d]", at, i))
		if err != nil {
			return nil, nil, nil, err
		}
		roots = append(roots, root)
	}
	if raw, ok := m["provided"]; ok {
		items, err := array(raw, at+"provided")
		if err != nil {
			return nil, nil, nil, err
		}
		for i, item := range items {
			p, err := parseProvided(item, fmt.Sprintf("%sprovided[%d]", at, i))
			if err != nil {
				return nil, nil, nil, err
			}
			provided = append(provided, p)
		}
	}
	if raw, ok := m["host_modules"]; ok {
		items, err := array(raw, at+"host_modules")
		if err != nil {
			return nil, nil, nil, err
		}
		for i, item := range items {
			s, err := str(item, fmt.Sprintf("%shost_modules[%d]", at, i))
			if err != nil {
				return nil, nil, nil, err
			}
			hostModules = append(hostModules, s)
		}
	}
	return roots, provided, hostModules, nil
}

// parseParts reads the parts field: an object from each part's name to
// the part.
func parseParts(raw json.RawMessage) (map[string]Part, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return nil, contractError("parts: expected an object of parts by name")
	}
	var byName map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byName); err != nil {
		return nil, contractError("parts: %v", err)
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	slices.Sort(names)
	parts := make(map[string]Part, len(byName))
	for _, n := range names {
		at := "parts." + n + "."
		if !ValidPartName(n) {
			return nil, partNameError(n)
		}
		m, err := object(byName[n], "parts."+n, "roots", "provided", "host_modules", "plugin_part")
		if err != nil {
			return nil, err
		}
		var p Part
		if p.Roots, p.Provided, p.HostModules, err = parseBody(m, at); err != nil {
			return nil, err
		}
		if v, ok := m["plugin_part"]; ok {
			if p.PluginPart, err = str(v, at+"plugin_part"); err != nil {
				return nil, err
			}
			if p.PluginPart == "" {
				return nil, contractError("%splugin_part: empty name; leave plugin_part out for a part that uses no plugin", at)
			}
		}
		parts[n] = p
	}
	return parts, nil
}

func partNameError(name string) *Error {
	return contractError("parts: %q is not a part name: 1 to %d lower-case letters, digits, '-' and '_', starting with a letter or a digit", name, MaxPartName)
}

// Validate checks a contract built in Go as ParseContract checks a file:
// at least one root, each root naming exactly one flow or script, once;
// each provided site with a valid selector, exactly one provider form and
// `mandatory: true`; host modules non-empty and listed once; the plugin,
// when set, none of them. A contract with parts (0014) has no roots,
// provided sites or host modules of its own, and at least one part; each
// part has a valid name and passes those checks, and names a part of the
// plugin only when the contract has a plugin, which at least one part then
// uses.
func (c *Contract) Validate() error {
	if c.Parts == nil {
		return validateBody(c.Roots, c.Provided, c.HostModules, c.Plugin, "")
	}
	for _, f := range []struct {
		name string
		n    int
	}{{"roots", len(c.Roots)}, {"provided", len(c.Provided)}, {"host_modules", len(c.HostModules)}} {
		if f.n > 0 {
			return contractError("%s: a contract with parts lists its %s in each part", f.name, f.name)
		}
	}
	if len(c.Parts) == 0 {
		return contractError("parts: at least one part is required")
	}
	used := false
	for _, n := range c.PartNames() {
		at := "parts." + n + "."
		if !ValidPartName(n) {
			return partNameError(n)
		}
		p := c.Parts[n]
		if p.PluginPart != "" {
			if c.Plugin == "" {
				return contractError("%splugin_part: the contract names no plugin", at)
			}
			if !ValidPartName(p.PluginPart) {
				return contractError("%splugin_part: %q is not a part name: 1 to %d lower-case letters, digits, '-' and '_', starting with a letter or a digit", at, p.PluginPart, MaxPartName)
			}
			used = true
		}
		if err := validateBody(p.Roots, p.Provided, p.HostModules, c.Plugin, at); err != nil {
			return err
		}
	}
	if c.Plugin != "" && !used {
		return contractError("plugin: no part uses it: a part names the plugin's part that it uses in plugin_part")
	}
	return nil
}

// validateBody checks the roots, provided sites and host-provided modules
// of a contract, or of one of its parts, against the contract's plugin.
// at prefixes each field's name in errors, as in parseBody.
func validateBody(roots []Root, provided []ProvidedSite, hostModules []string, plugin, at string) error {
	if len(roots) == 0 {
		return contractError("%sroots: at least one root is required", at)
	}
	seen := map[Root]bool{}
	for i, r := range roots {
		where := fmt.Sprintf("%sroots[%d]", at, i)
		if (r.Flow == "") == (r.Script == "") {
			return contractError("%s: give exactly one of flow and script", where)
		}
		if seen[r] {
			return contractError("%s: %s is listed twice", where, r)
		}
		seen[r] = true
	}
	for i, p := range provided {
		where := fmt.Sprintf("%sprovided[%d]", at, i)
		if err := p.Selector.validate(where + ".selector"); err != nil {
			return err
		}
		if (p.Static == nil) == (p.Provider == "") {
			return contractError("%s: give exactly one of static and provider", where)
		}
		if p.Static != nil && !json.Valid(p.Static) {
			return contractError("%s.static: not a JSON value", where)
		}
		if !p.Mandatory {
			return contractError("%s: a provided site must be mandatory (`mandatory: true`); optional interception is a run-time hook", where)
		}
		if len(p.Selector.Iterations) > 0 || len(p.Selector.Branches) > 0 {
			return contractError("%s.selector: a provided site replaces its module in every iteration and branch, so iterations and branches cannot narrow it", where)
		}
	}
	mods := map[string]bool{}
	for i, m := range hostModules {
		if m == "" {
			return contractError("%shost_modules[%d]: empty path", at, i)
		}
		if mods[m] {
			return contractError("%shost_modules[%d]: %s is listed twice", at, i, m)
		}
		mods[m] = true
	}
	if mods[plugin] {
		if at != "" {
			return contractError("%shost_modules: %s is the plugin too; a plugin shares host-provided modules with the steps, and is not one", at, plugin)
		}
		return contractError("plugin: %s is a host-provided module too; a plugin shares host-provided modules with the steps, and is not one", plugin)
	}
	return nil
}

func (r Root) String() string {
	if r.Flow != "" {
		return "flow " + r.Flow
	}
	return "script " + r.Script
}

func (s Selector) validate(where string) error {
	if s.Script != "" {
		if s.Flow != "" || s.Module != nil || s.Occurrence != nil || len(s.Iterations) > 0 || len(s.Branches) > 0 {
			return contractError("%s: a script selector has only `script`", where)
		}
		return nil
	}
	if s.Flow == "" || s.Module == nil {
		return contractError("%s: give `flow` and `module`, or `script`", where)
	}
	if s.Occurrence != nil && *s.Occurrence < 0 {
		return contractError("%s: occurrence must not be negative", where)
	}
	for _, n := range s.Iterations {
		if n < 0 {
			return contractError("%s: iterations must not be negative", where)
		}
	}
	for _, b := range s.Branches {
		if b != "default" {
			if n, err := strconv.Atoi(b); err != nil || n < 0 || strconv.Itoa(n) != b {
				return contractError("%s: branch %q is neither an index nor default", where, b)
			}
		}
	}
	return nil
}

func parseRoot(raw json.RawMessage, where string) (Root, error) {
	m, err := object(raw, where, "flow", "script")
	if err != nil {
		return Root{}, err
	}
	var r Root
	if v, ok := m["flow"]; ok {
		if r.Flow, err = str(v, where+".flow"); err != nil {
			return Root{}, err
		}
	}
	if v, ok := m["script"]; ok {
		if r.Script, err = str(v, where+".script"); err != nil {
			return Root{}, err
		}
	}
	return r, nil
}

func parseProvided(raw json.RawMessage, where string) (ProvidedSite, error) {
	m, err := object(raw, where, "selector", "static", "provider", "mandatory")
	if err != nil {
		return ProvidedSite{}, err
	}
	var p ProvidedSite
	sel, ok := m["selector"]
	if !ok {
		return ProvidedSite{}, contractError("%s: missing selector", where)
	}
	if p.Selector, err = parseSelector(sel, where+".selector"); err != nil {
		return ProvidedSite{}, err
	}
	if v, ok := m["static"]; ok {
		p.Static = slices.Clone(v)
	}
	if v, ok := m["provider"]; ok {
		if p.Provider, err = str(v, where+".provider"); err != nil {
			return ProvidedSite{}, err
		}
		if p.Provider == "" {
			return ProvidedSite{}, contractError("%s.provider: empty name", where)
		}
	}
	if v, ok := m["mandatory"]; ok {
		if err := json.Unmarshal(v, &p.Mandatory); err != nil {
			return ProvidedSite{}, contractError("%s.mandatory: expected a boolean", where)
		}
	}
	return p, nil
}

func parseSelector(raw json.RawMessage, where string) (Selector, error) {
	m, err := object(raw, where, "flow", "module", "occurrence", "iterations", "branches", "script")
	if err != nil {
		return Selector{}, err
	}
	var s Selector
	for _, f := range []struct {
		name string
		to   *string
	}{{"flow", &s.Flow}, {"script", &s.Script}} {
		if v, ok := m[f.name]; ok {
			if *f.to, err = str(v, where+"."+f.name); err != nil {
				return Selector{}, err
			}
		}
	}
	if v, ok := m["module"]; ok {
		id, err := str(v, where+".module")
		if err != nil {
			return Selector{}, err
		}
		s.Module = &id
	}
	if v, ok := m["occurrence"]; ok {
		n, err := index(v, where+".occurrence")
		if err != nil {
			return Selector{}, err
		}
		s.Occurrence = &n
	}
	if v, ok := m["iterations"]; ok {
		items, err := array(v, where+".iterations")
		if err != nil {
			return Selector{}, err
		}
		for i, it := range items {
			n, err := index(it, fmt.Sprintf("%s.iterations[%d]", where, i))
			if err != nil {
				return Selector{}, err
			}
			s.Iterations = append(s.Iterations, n)
		}
	}
	if v, ok := m["branches"]; ok {
		items, err := array(v, where+".branches")
		if err != nil {
			return Selector{}, err
		}
		for i, it := range items {
			at := fmt.Sprintf("%s.branches[%d]", where, i)
			if bytes.HasPrefix(it, []byte(`"`)) {
				b, err := str(it, at)
				if err != nil {
					return Selector{}, err
				}
				if b != "default" {
					return Selector{}, contractError("%s: expected an index or \"default\"", at)
				}
				s.Branches = append(s.Branches, b)
				continue
			}
			n, err := index(it, at)
			if err != nil {
				return Selector{}, err
			}
			s.Branches = append(s.Branches, strconv.Itoa(n))
		}
	}
	return s, nil
}

// object decodes a JSON object whose keys must be among names.
func object(raw json.RawMessage, where string, names ...string) (map[string]json.RawMessage, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return nil, contractError("%s: expected an object", where)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, contractError("%s: %v", where, err)
	}
	var unknown []string
	for k := range m {
		if !slices.Contains(names, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, contractError("%s: unknown key %q (expected %s)", where, unknown[0], strings.Join(names, ", "))
	}
	return m, nil
}

func array(raw json.RawMessage, where string) ([]json.RawMessage, error) {
	var a []json.RawMessage
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) || json.Unmarshal(raw, &a) != nil {
		return nil, contractError("%s: expected a list", where)
	}
	return a, nil
}

func str(raw json.RawMessage, where string) (string, error) {
	var s string
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte(`"`)) || json.Unmarshal(raw, &s) != nil {
		return "", contractError("%s: expected a string", where)
	}
	return s, nil
}

func index(raw json.RawMessage, where string) (int, error) {
	t := string(bytes.TrimSpace(raw))
	n, err := strconv.Atoi(t)
	if err != nil || n < 0 || strconv.Itoa(n) != t {
		return 0, contractError("%s: expected a non-negative integer", where)
	}
	return n, nil
}

func contractError(format string, args ...any) *Error {
	return &Error{Kind: ErrContract, Selector: -1, Msg: fmt.Sprintf(format, args...)}
}
