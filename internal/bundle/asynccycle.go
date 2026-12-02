package bundle

import (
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

// asyncCycles reads the metafile of g's module and returns, by ID, the
// modules of g that reach, through any import, a cycle of files of which
// one is async: it uses top-level await, or imports statically a file that
// is async. why names one such cycle and the file that uses top-level
// await. When no module of g reaches one, but the build has one (through
// an inject file, say), every module of g is returned.
func (cfg *CodebaseConfig) asyncCycles(g *hostGroup, metafile json.RawMessage) (stuck map[string]bool, why string, err error) {
	var mf struct {
		Inputs map[string]cycleInput `json:"inputs"`
	}
	if err := json.Unmarshal(metafile, &mf); err != nil {
		return nil, "", fmt.Errorf("bundle: esbuild's metafile: %w", err)
	}
	nodes := slices.Sorted(maps.Keys(mf.Inputs))
	edges, static := map[string][]string{}, map[string][]string{}
	for _, p := range nodes {
		for _, im := range mf.Inputs[p].Imports {
			if _, ok := mf.Inputs[im.Path]; !ok || im.External {
				continue
			}
			switch im.Kind {
			case "import-statement":
				static[p] = append(static[p], im.Path)
				edges[p] = append(edges[p], im.Path)
			case "require-call", "dynamic-import":
				edges[p] = append(edges[p], im.Path)
			}
		}
	}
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
	// The files that use top-level await, among those that the cycles'
	// files import statically, which alone can make them async.
	tla := map[string]bool{}
	for _, n := range closure(slices.Sorted(maps.Keys(cycle)), static) {
		uses, err := cfg.usesTopLevelAwait(g.settings, n, mf.Inputs[n])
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
// topLevelAwait. A CommonJS file, a file of another loader, and a module
// of a plugin's namespace never does.
func (cfg *CodebaseConfig) usesTopLevelAwait(s *CodebaseSettings, n string, in cycleInput) (bool, error) {
	if in.Format == "cjs" || !fileInput(n) {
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
	return topLevelAwait(string(b), loaders[name]), nil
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
