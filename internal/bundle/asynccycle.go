package bundle

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
// asyncCycles finds that shape, and the modules of the group that it would
// stop, which are then built as bundles of their own. The cycles come from
// the build's metafile; which files load asynchronously comes from the
// module that esbuild emitted, whose wrapper functions say it (asyncInits),
// so the check follows what the build loaded, dead code that awaits
// included. Its reading orders more than esbuild's: it counts an import()
// and a require() in a cycle too, and an emitted module that it cannot
// read as making every file async. A file that esbuild loads as CommonJS,
// such as a package's package.json that a cycle of its CommonJS files
// requires, is never async, so it never counts.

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
	inNamespace := map[string][]string{} // path in its namespace → inputs of a plugin's namespace
	for _, n := range g.nodes {
		if namespaced(n) {
			_, p, _ := strings.Cut(n, ":")
			inNamespace[p] = append(inNamespace[p], n)
		}
	}
	// The inputs by real path, made only when an absolute path names no
	// input by its path relative to folder.
	var byReal map[string]string
	input := func(p string) (string, bool) {
		if _, ok := mf.Inputs[p]; ok {
			return p, true
		}
		if filepath.IsAbs(p) {
			if rel, err := filepath.Rel(folder, p); err == nil {
				if n := filepath.ToSlash(rel); hasInput(mf.Inputs, n) {
					return n, true
				}
			}
			if byReal == nil {
				byReal = map[string]string{}
				for _, n := range g.nodes {
					if fileInput(n) {
						full := n
						if !filepath.IsAbs(full) {
							full = filepath.Join(folder, filepath.FromSlash(n))
						}
						byReal[realPath(full)] = n
					}
				}
			}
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

// asyncCycles reads the metafile of g's module and the module that esbuild
// emitted, text, and returns, by ID, the modules of g that reach, through
// any import, a cycle of files of which one is async: esbuild gave its
// wrapper an async function (asyncInits), because it awaits at its top
// level, in dead code too, or imports statically a file that does, an
// inject file included. why names one such cycle and a file that awaits.
// When no module of g reaches one, but the build has one, every module of
// g is returned. A listed module that is not one of g's loads as its shim,
// and its wrapper says so. Only a build with a cycle reads text.
func (cfg *CodebaseConfig) asyncCycles(g *hostGroup, out *esbuildOutput) (stuck map[string]bool, why string, err error) {
	gr, err := readCycleGraph(cfg.Folder, out.metafile)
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
	// Which files are async, from the wrappers of the emitted module. It
	// fails closed: a wrapper that names no input, or a file that a cycle
	// reaches, which the output holds, which has no wrapper and which
	// might be an ES module, is doubt, which counts every file of a cycle
	// as async.
	//
	// A file whose metafile format is "cjs" or none is never async:
	// esbuild 0.28.2 gives the format "esm" to every file that awaits at
	// its top level, in dead code too, whatever its extension, or that
	// imports statically, and loads the others, which hold no import
	// statement, as CommonJS or in a function that is not async
	// (TestAsyncFormats). Such a file may require() an async file; it
	// calls its function without waiting for it, so it never waits.
	async, ok := asyncInits(out.text)
	for n := range async {
		if _, known := gr.inputs[n]; !known {
			ok = false
		}
	}
	for _, n := range closure(slices.Sorted(maps.Keys(cycle)), edges) {
		f := gr.inputs[n].Format
		if _, wrapped := async[n]; !wrapped && n != "<stdin>" && out.emitted[n] && f != "cjs" && f != "" {
			ok = false
		}
	}
	bad := map[string]bool{} // the files of a cycle with an async file
	first := -1
	for i, c := range cycles {
		if !ok || slices.ContainsFunc(c, func(n string) bool { return async[n] }) {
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
	shown := c
	if len(shown) > 3 {
		shown = append(slices.Clone(shown[:3]), "…")
	}
	if !ok {
		why = fmt.Sprintf("the files %s import each other, and the build could not read which of its files esbuild loads asynchronously, so their group's module might wait for itself while it loads",
			strings.Join(shown, ", "))
	} else {
		// The file whose own await makes the cycle async: one that the
		// cycle reaches statically, async, and that imports no async file
		// statically.
		waits := ""
		for _, n := range closure(c, static) {
			if async[n] && !slices.ContainsFunc(static[n], func(d string) bool { return async[d] }) {
				waits = n
				break
			}
		}
		if waits == "" {
			waits = c[slices.IndexFunc(c, func(n string) bool { return async[n] })]
		}
		why = fmt.Sprintf("the files %s import each other, and esbuild loads %s asynchronously, since it awaits at its top level, so their group's module would wait for itself while it loads",
			strings.Join(shown, ", "), waits)
	}
	// The input of each module's own file: its key, or the input of its
	// real path.
	var byReal map[string]string
	inputOf := func(key string) (string, bool) {
		if hasInput(gr.inputs, path.Clean(key)) {
			return path.Clean(key), true
		}
		if byReal == nil {
			byReal = map[string]string{}
			for _, n := range nodes {
				if fileInput(n) {
					byReal[realPath(cfg.inputFile(n))] = n
				}
			}
		}
		n, ok := byReal[realPath(filepath.Join(cfg.Folder, filepath.FromSlash(key)))]
		return n, ok
	}
	// A module is stuck when its files reach a bad one, up to the files of
	// the other modules of g: a module that only imports one that is
	// stuck stays, and loads it as its shim when the group is built again
	// without it, which asyncCycles then reads again.
	own := map[string]bool{}
	for _, m := range g.members {
		if n, ok := inputOf(m.Key); ok {
			own[n] = true
		}
	}
	stuck = map[string]bool{}
	for _, m := range g.members {
		start, ok := inputOf(m.Key)
		if !ok {
			stuck[m.ID] = true
			continue
		}
		other := func(n string) bool { return own[n] && n != start }
		if slices.ContainsFunc(closureWithout([]string{start}, edges, other), func(n string) bool { return bad[n] }) {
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

// esmHelper matches the definition of esbuild 0.28.2's helper that wraps a
// module in a function evaluated once, in its unminified output:
//
//	var __esm = (fn, res, err) => function __init() {
//
// esbuild names it __esm, or __esm2 and so on when a module of the build
// refers to a global __esm.
var esmHelper = regexp.MustCompile(`(?m)^var (__esm[0-9]*) = \(fn, res\b`)

// esmName is the name of a wrapped module: a string in double or single
// quotes, or an identifier.
const esmName = `(?:"((?:[^"\\\n]|\\.)*)"|'((?:[^'\\\n]|\\.)*)'|([A-Za-z_$][A-Za-z0-9_$]*))`

// asyncInits reads the module that esbuild emitted, text, and returns, by
// the metafile's name of each module that esbuild wrapped, whether it made
// the module's function async: for a top-level await in the module, dead
// code included, or in what it imports statically. A wrapper reads
//
//	var init_x = <helper>({
//	  async "../lib/x.ts"() {
//
// where <helper> is the name that the one definition of the helper
// (esmHelper) gives. ok is false when it cannot read them all: more than
// one definition, a call of the helper that the form does not match, a
// name that does not decode, or a name that two wrappers give. A text
// without a definition wraps no module. TestAsyncInits pins the form.
func asyncInits(text []byte) (async map[string]bool, ok bool) {
	async = map[string]bool{}
	defs := esmHelper.FindAllSubmatch(text, -1)
	switch len(defs) {
	case 0:
		return async, true
	case 1:
	default:
		return async, false
	}
	helper := regexp.QuoteMeta(string(defs[0][1]))
	wrapper := regexp.MustCompile(`(?:^|[^A-Za-z0-9_$])` + helper + `\(\{\s*(async\s+)?` + esmName + `\s*\(\)\s*\{`)
	calls := regexp.MustCompile(`(?:^|[^A-Za-z0-9_$])` + helper + `\(`)
	matches := wrapper.FindAllSubmatch(text, -1)
	if len(matches) != len(calls.FindAllIndex(text, -1)) {
		return async, false
	}
	for _, m := range matches {
		name := string(m[4])
		for _, quoted := range [][]byte{m[2], m[3]} {
			if quoted != nil {
				n, err := jsUnquote(string(quoted))
				if err != nil {
					return async, false
				}
				name = n
			}
		}
		if _, twice := async[name]; twice {
			return async, false
		}
		async[name] = m[1] != nil
	}
	return async, true
}

// hasInput reports whether inputs names n.
func hasInput(inputs map[string]cycleInput, n string) bool {
	_, ok := inputs[n]
	return ok
}

// jsUnquote decodes the body of a JavaScript string literal: the escapes
// \b \f \n \r \t \v \0, \xHH, \uHHHH, \u{H…}, a line continuation, and
// a backslash before any other character, which stands for that
// character.
func jsUnquote(s string) (string, error) {
	if !strings.Contains(s, `\`) {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i >= len(s) {
			return "", fmt.Errorf("a trailing backslash")
		}
		switch c := s[i]; c {
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '0':
			b.WriteByte(0)
		case '\n':
		case 'x', 'u':
			var hex string
			switch {
			case c == 'x' && i+2 < len(s):
				hex, i = s[i+1:i+3], i+2
			case c == 'u' && i+1 < len(s) && s[i+1] == '{':
				end := strings.IndexByte(s[i:], '}')
				if end < 0 {
					return "", fmt.Errorf("an unterminated escape")
				}
				hex, i = s[i+2:i+end], i+end
			case c == 'u' && i+4 < len(s):
				hex, i = s[i+1:i+5], i+4
			default:
				return "", fmt.Errorf("a short escape")
			}
			r, err := strconv.ParseUint(hex, 16, 32)
			if err != nil || r > 0x10ffff {
				return "", fmt.Errorf("an invalid escape %q", hex)
			}
			b.WriteRune(rune(r))
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

// closure returns from and every node that edges lead to from them, in
// the order first reached.
func closure(from []string, edges map[string][]string) []string {
	return closureWithout(from, edges, nil)
}

// closureWithout is closure without the nodes for which skip, when not
// nil, reports true, and what is reached only through them.
func closureWithout(from []string, edges map[string][]string, skip func(string) bool) []string {
	seen := map[string]bool{}
	var out []string
	stack := slices.Clone(from)
	slices.Reverse(stack)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[n] || (skip != nil && skip(n)) {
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
