package bundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

// A group's module (groupModule) reaches each of its modules through an
// import(), so esbuild wraps every ES module of the build in a function
// that evaluates it once, when it is first needed. A module that uses
// top-level await, and every module that imports one statically, gets an
// async function, which the module importing it awaits. Where such modules
// import each other, the functions await each other, and the group's
// module never finishes loading: a module whose evaluation is still
// waiting is awaited again by a module on the cycle. A bundle of one copy,
// which esbuild does not wrap, loads the same modules as one ES module
// does, in order.
//
// asyncCycles finds that shape in the build's metafile and the modules of
// the group that it would stop, which are then built as bundles of their
// own. Its reading orders more than esbuild's: it counts an import() and a
// require() in a cycle too, and a file that esbuild refuses to emit as
// CommonJS for any reason as one that uses top-level await.

// cycleInput is an input of a metafile, as asyncCycles reads it.
type cycleInput struct {
	Format  string `json:"format"`
	Imports []struct {
		Path     string `json:"path"`
		Kind     string `json:"kind"`
		External bool   `json:"external"`
	} `json:"imports"`
}

// cycleGraph is the import graph of a build's metafile: every input, and
// its imports of other inputs, all of them (edges) and the static ones
// (static), each a module whose evaluation waits for the one it imports.
type cycleGraph struct {
	inputs        map[string]cycleInput
	nodes         []string
	edges, static map[string][]string
}

// readCycleGraph reads the import graph of a build's metafile, whose
// inputs are named relative to folder. esbuild 0.28.2 records an import by
// the input it resolved to, except for these, which it marks external:
//
//   - an import that an inject file adds to every module: by the file's
//     absolute path, or, for a module of a plugin's namespace, by its path
//     in the namespace without the namespace's name;
//   - an import that TypeScript elides, whose bindings the module never
//     uses: by its specifier as written.
//
// So an import counts by the input that its path names, whether or not it
// is external: as written, by its path relative to folder when absolute,
// or as the one input of a plugin's namespace with that path. An import
// that names no input, such as an elided import or a package that the
// build leaves external, adds no edge. An import() and a require() are
// edges; an import statement, an export from and an inject file's import
// are static edges too.
func readCycleGraph(folder string, metafile json.RawMessage) (*cycleGraph, error) {
	var mf struct {
		Inputs map[string]cycleInput `json:"inputs"`
	}
	if err := json.Unmarshal(metafile, &mf); err != nil {
		return nil, fmt.Errorf("bundle: esbuild's metafile: %w", err)
	}
	g := &cycleGraph{inputs: mf.Inputs, nodes: slices.Sorted(maps.Keys(mf.Inputs)), edges: map[string][]string{}, static: map[string][]string{}}
	byReal := map[string]string{}        // real path → input, of the inputs that are files
	inNamespace := map[string][]string{} // path in its namespace → inputs of a plugin's namespace
	for _, n := range g.nodes {
		if ns, p, ok := strings.Cut(n, ":"); ok && !filepath.IsAbs(n) && !strings.HasPrefix(n, "<") && ns != "" {
			inNamespace[p] = append(inNamespace[p], n)
			continue
		}
		if fileInput(n) {
			full := n
			if !filepath.IsAbs(full) {
				full = filepath.Join(folder, filepath.FromSlash(n))
			}
			byReal[realPath(full)] = n
		}
	}
	input := func(p string) (string, bool) {
		if _, ok := mf.Inputs[p]; ok {
			return p, true
		}
		if filepath.IsAbs(p) {
			if n, ok := byReal[realPath(p)]; ok {
				return n, true
			}
			return "", false
		}
		if ns := inNamespace[p]; len(ns) == 1 {
			return ns[0], true
		}
		return "", false
	}
	for _, n := range g.nodes {
		for _, im := range mf.Inputs[n].Imports {
			d, ok := input(im.Path)
			if !ok {
				continue
			}
			switch im.Kind {
			case "import-statement":
				g.static[n] = append(g.static[n], d)
				g.edges[n] = append(g.edges[n], d)
			case "require-call", "dynamic-import":
				g.edges[n] = append(g.edges[n], d)
			}
		}
	}
	return g, nil
}

// asyncCycles reads the metafile of g's module and returns, by ID, the
// modules of g that reach, through any import, a cycle of files of which
// one is async: it uses top-level await, or imports statically a file that
// is async, an inject file included. why names one such cycle and the file
// that uses top-level await. When no module of g reaches one, but the
// build has one, every module of g is returned. Whether a file uses
// top-level await is read from what the build loads for it: a listed
// module that is not one of g's loads as its shim, which does not. scan
// keeps what topLevelAwait said of each file's content, across the builds
// of one call of BuildEsbuildHostModules.
func (cfg *CodebaseConfig) asyncCycles(g *hostGroup, metafile json.RawMessage, scan map[string]bool) (stuck map[string]bool, why string, err error) {
	gr, err := readCycleGraph(cfg.Folder, metafile)
	if err != nil {
		return nil, "", err
	}
	nodes, edges, static := gr.nodes, gr.edges, gr.static
	cycle := map[string]int{} // file → its cycle, a component of more than one file or one that imports itself
	var cycles [][]string
	for _, c := range components(nodes, edges) {
		if len(c) > 1 || slices.Contains(edges[c[0]], c[0]) {
			for _, n := range c {
				cycle[n] = len(cycles)
			}
			cycles = append(cycles, c)
		}
	}
	if len(cycles) == 0 {
		return nil, "", nil
	}
	// The files that load as a shim: the listed modules that are not g's.
	shimmed := map[string]bool{}
	for _, m := range cfg.HostModules {
		if m.Package == "" && g.byKey(m.Key) == nil {
			shimmed[realPath(filepath.Join(cfg.Folder, filepath.FromSlash(m.File)))] = true
		}
	}
	// The files that use top-level await, among those that the cycles'
	// files import statically, which alone can make them async.
	tla := map[string]bool{}
	for _, n := range closure(slices.Sorted(maps.Keys(cycle)), static) {
		uses, err := cfg.usesTopLevelAwait(g.settings, n, gr.inputs[n], shimmed, scan)
		if err != nil {
			return nil, "", err
		}
		tla[n] = uses
	}
	from := map[string][]string{} // file → the files that import it statically
	for p, ds := range static {
		for _, d := range ds {
			from[d] = append(from[d], p)
		}
	}
	async := map[string]bool{}
	for _, n := range closure(slices.Sorted(keysWhere(tla)), from) {
		async[n] = true
	}
	bad := map[string]bool{} // the files of a cycle with an async file
	first := -1
	for i, c := range cycles {
		if slices.ContainsFunc(c, func(n string) bool { return async[n] }) {
			for _, n := range c {
				bad[n] = true
			}
			if first < 0 {
				first = i
			}
		}
	}
	if first < 0 {
		return nil, "", nil
	}
	c := cycles[first]
	waits := ""
	for _, n := range closure(c, static) {
		if tla[n] {
			waits = n
			break
		}
	}
	shown := c
	if len(shown) > 3 {
		shown = append(slices.Clone(shown[:3]), "…")
	}
	why = fmt.Sprintf("the files %s import each other, and %s uses top-level await, so their group's module would wait for itself while it loads",
		strings.Join(shown, ", "), waits)
	// The input of each module's own file.
	byReal := map[string]string{}
	for _, n := range nodes {
		if fileInput(n) {
			byReal[realPath(cfg.inputFile(n))] = n
		}
	}
	stuck = map[string]bool{}
	for _, m := range g.members {
		start, ok := byReal[realPath(filepath.Join(cfg.Folder, filepath.FromSlash(m.Key)))]
		if !ok || slices.ContainsFunc(closure([]string{start}, edges), func(n string) bool { return bad[n] }) {
			stuck[m.ID] = true
		}
	}
	if len(stuck) == 0 {
		for _, m := range g.members {
			stuck[m.ID] = true
		}
	}
	return stuck, why, nil
}

// usesTopLevelAwait reports whether the metafile input n, a file read with
// the loader that the settings s give it, uses top-level await, by
// topLevelAwait. A CommonJS file, a file of another loader, a module of a
// plugin's namespace and a file in shimmed (real paths), which the build
// loads as its shim, never does. scan keeps the answer by real path and
// content, and a content that never spells await needs no parse.
func (cfg *CodebaseConfig) usesTopLevelAwait(s *CodebaseSettings, n string, in cycleInput, shimmed, scan map[string]bool) (bool, error) {
	if in.Format == "cjs" || !fileInput(n) {
		return false, nil
	}
	real := realPath(cfg.inputFile(n))
	if shimmed[real] {
		return false, nil
	}
	name := s.loaderFor(n)
	if name != "js" && name != "jsx" && name != "ts" && name != "tsx" {
		return false, nil
	}
	b, err := os.ReadFile(cfg.inputFile(n))
	if err != nil {
		return false, err
	}
	if !bytes.Contains(b, []byte("await")) {
		return false, nil
	}
	sum := sha256.Sum256(b)
	key := name + "\x00" + real + "\x00" + hex.EncodeToString(sum[:])
	if uses, ok := scan[key]; ok {
		return uses, nil
	}
	uses := topLevelAwait(string(b), loaders[name])
	scan[key] = uses
	return uses, nil
}

// topLevelAwait reports whether src, read with loader, awaits at its top
// level: a top-level await, a top-level for await, or an await of an
// import(). esbuild refuses to emit such a module as CommonJS. A source
// that it refuses for any other reason counts as one too, the reading that
// keeps a group's module from waiting for itself.
func topLevelAwait(src string, loader api.Loader) bool {
	r := api.Transform(src, api.TransformOptions{Loader: loader, Format: api.FormatCommonJS, LogLevel: api.LogLevelSilent})
	return len(r.Errors) > 0
}

// keysWhere returns the keys of m whose value is true.
func keysWhere(m map[string]bool) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k, v := range m {
			if v && !yield(k) {
				return
			}
		}
	}
}

// closure returns from and every node that edges lead to from them, in
// the order first reached.
func closure(from []string, edges map[string][]string) []string {
	seen := map[string]bool{}
	var out []string
	stack := slices.Clone(from)
	slices.Reverse(stack)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
		next := slices.Clone(edges[n])
		slices.Reverse(next)
		stack = append(stack, next...)
	}
	return out
}

// components returns the strongly connected components of the graph of
// nodes and edges (Tarjan's algorithm), each sorted.
func components(nodes []string, edges map[string][]string) [][]string {
	index, low := map[string]int{}, map[string]int{}
	on := map[string]bool{}
	var stack []string
	var out [][]string
	next := 0
	var visit func(n string)
	visit = func(n string) {
		index[n], low[n] = next, next
		next++
		stack = append(stack, n)
		on[n] = true
		for _, d := range edges[n] {
			if _, seen := index[d]; !seen {
				visit(d)
				low[n] = min(low[n], low[d])
			} else if on[d] {
				low[n] = min(low[n], index[d])
			}
		}
		if low[n] == index[n] {
			var c []string
			for {
				d := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				on[d] = false
				c = append(c, d)
				if d == n {
					break
				}
			}
			slices.Sort(c)
			out = append(out, c)
		}
	}
	for _, n := range nodes {
		if _, seen := index[n]; !seen {
			visit(n)
		}
	}
	return out
}
