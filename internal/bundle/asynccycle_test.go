package bundle

import (
	"slices"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
)

// TestTopLevelAwait pins how esbuild 0.28.2 tells a module that awaits at
// its top level: it refuses to emit it as CommonJS. An await inside a
// function is not one, and an import() that is not awaited is not either.
func TestTopLevelAwait(t *testing.T) {
	for src, want := range map[string]bool{
		"await Promise.resolve(); export const a = 1;":       true,
		"export const a = await Promise.resolve(1);":         true,
		"for await (const x of []) {} export {};":            true,
		"if (true) { await 1; } export {};":                  true,
		"const v = await import('./x'); export { v };":       true,
		"async function f() { await 1 } export const a = f;": false,
		"export const a = () => import('./x');":              false,
		"export const a = 1;":                                false,
		"const x = 1; module.exports = x;":                   false,
	} {
		if got := topLevelAwait(src, api.LoaderTS); got != want {
			t.Errorf("topLevelAwait(%q) = %v, want %v", src, got, want)
		}
	}
}

// TestComponents checks the strongly connected components that
// asyncCycles reads cycles from: a cycle, a file that imports itself, and
// files on no cycle.
func TestComponents(t *testing.T) {
	edges := map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"b", "d"}, "d": {"d"}, "e": {"a"}}
	got := components([]string{"a", "b", "c", "d", "e"}, edges)
	var cycles [][]string
	for _, c := range got {
		if len(c) > 1 || slices.Contains(edges[c[0]], c[0]) {
			cycles = append(cycles, c)
		}
	}
	slices.SortFunc(cycles, func(x, y []string) int { return slices.Compare(x, y) })
	if want := [][]string{{"b", "c"}, {"d"}}; !slices.EqualFunc(cycles, want, slices.Equal) {
		t.Errorf("cycles %q, want %q", cycles, want)
	}
	if c := closure([]string{"e"}, edges); !slices.Equal(c, []string{"e", "a", "b", "c", "d"}) {
		t.Errorf("closure %q", c)
	}
}
