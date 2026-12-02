package bundle

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/invakid404/windmill-lite/internal/harness"
)

// heavyFolder writes a folder whose host contract lists n modules outside
// the sync root, in one codebase entry, that each import one package of
// heavyModules modules: each module of the package holds a string of 4 KiB
// and makes a table of 200 objects when it loads, so that an instance of
// the package costs both code to parse and heap. A codebase script, the
// contract's root, imports the first listed module.
func heavyFolder(t testing.TB, n int) (folder string, contract []byte) {
	t.Helper()
	const heavyModules = 200
	files := map[string]string{
		"windmill/wmill.yaml":             "defaultTs: bun\nincludes: [\"f/**\"]\ncodebases:\n  - relative_path: ../lib\n    includes: [\"f/cb/**\"]\n",
		"windmill/f/cb/s.ts":              "import { v0 } from \"../../../lib/m0.ts\";\nexport function main() { return v0(); }\n",
		"node_modules/heavy/package.json": `{"name":"heavy","version":"1.0.0","main":"index.js","type":"module"}`,
	}
	var index strings.Builder
	var all []string
	for j := range heavyModules {
		fmt.Fprintf(&index, "import { t%d } from \"./m%d.js\";\n", j, j)
		all = append(all, fmt.Sprintf("t%d", j))
		files[fmt.Sprintf("node_modules/heavy/m%d.js", j)] = fmt.Sprintf(
			"const text = %q;\nexport const t%d = Array.from({ length: 200 }, (_, i) => ({ i, text, n: %d }));\n",
			strings.Repeat(fmt.Sprintf("m%d ", j), 4096/len(fmt.Sprintf("m%d ", j))), j, j)
	}
	fmt.Fprintf(&index, "export const all = [%s];\n", strings.Join(all, ", "))
	files["node_modules/heavy/index.js"] = index.String()
	var keys []string
	for i := range n {
		files[fmt.Sprintf("lib/m%d.ts", i)] = fmt.Sprintf("import { all } from \"heavy\";\nexport const v%d = () => all.length + %d;\n", i, i)
		keys = append(keys, fmt.Sprintf("../lib/m%d.ts", i))
	}
	dir := writeFolder(t, files)
	return filepath.Join(dir, "windmill"), []byte("roots:\n  - {script: f/cb/s}\nhost_modules: [" + strings.Join(keys, ", ") + "]\n")
}

// BenchmarkHostModuleStart measures what a bundle's host-provided modules
// cost a harness that the engine spawns, which registers their copies
// before it says hello (ADR 0010): for n modules that each import one
// heavy package (heavyFolder), the time from the spawn to the hello
// (ms-to-hello), the harness's resident memory just after it
// (rss-MiB, from its health report) and the size of the copies'
// files (provided-MiB). It is not run by CI; docs/benchmarks.md records
// its figures. Run it with -benchtime 5x or so: each iteration spawns one
// harness.
func BenchmarkHostModuleStart(b *testing.B) {
	bun := bunPath(b)
	for _, n := range []int{1, 5, 10, 20, 40} {
		b.Run(fmt.Sprintf("modules=%d", n), func(b *testing.B) {
			folder, contract := heavyFolder(b, n)
			out := filepath.Join(b.TempDir(), "bundle")
			res, err := Build(context.Background(), Config{
				Folder: folder, Contract: contract, EngineVersion: fixtureEngine,
				Bun: bun, Helper: repoPath(b, "harnesses/bun/build/main.ts"), HarnessRuntime: repoPath(b, "harnesses/bun/runtime"),
				Out: out, Work: b.TempDir(),
			})
			if err != nil {
				b.Fatalf("Build: %v", err)
			}
			if len(res.Warnings) > 0 {
				b.Fatalf("the modules share no group: %q", res.Warnings)
			}
			var provided int64
			err = filepath.WalkDir(filepath.Join(out, "scripts", "bun", "provided"), func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				fi, err := d.Info()
				if err == nil {
					provided += fi.Size()
				}
				return err
			})
			if err != nil {
				b.Fatal(err)
			}
			path, args := harness.BunCommand(bun, repoPath(b, "harnesses/bun/runtime/main.ts"), out)
			var hello time.Duration
			var rss int64
			runs := 0
			for b.Loop() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				start := time.Now()
				p, err := harness.Spawn(ctx, harness.ProcessConfig{
					Path: path, Args: args, WorkRoot: b.TempDir(), Kind: "bun", Runtime: harness.PinnedBun,
					Bundle: res.Digest, EngineVersion: fixtureEngine, HandshakeTimeout: 2 * time.Minute, Diagnostics: io.Discard,
				})
				if err != nil {
					cancel()
					b.Fatalf("Spawn: %v", err)
				}
				hello += time.Since(start)
				h, err := p.Ping(ctx)
				p.Kill()
				<-p.Done()
				cancel()
				if err != nil {
					b.Fatalf("Ping: %v", err)
				}
				rss += h.RSS
				runs++
			}
			b.ReportMetric(float64(hello.Milliseconds())/float64(runs), "ms-to-hello")
			b.ReportMetric(float64(rss)/float64(runs)/(1<<20), "rss-MiB")
			b.ReportMetric(float64(provided)/(1<<20), "provided-MiB")
		})
	}
}
