package bundle

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/invakid404/windmill-lite/internal/openflow"
	"github.com/invakid404/windmill-lite/internal/syncfolder"
)

// codebasePlugin is a host plugin that esbuild builds rather than the Bun
// build helper: a codebase script of the folder, or a file of a codebases
// entry outside it, the two places of a host-provided module that esbuild
// builds (EsbuildHostModule).
type codebasePlugin struct {
	// ID names its module, plugins/<ID>.mjs: the script's Windmill path,
	// or OutsideID's for a file outside the folder.
	ID string
	// Key is the plugin as the host contract names it: its path from the
	// sync root, which is also its file.
	Key string
	// Path is the script's Windmill path; it is empty for a file outside
	// the folder, which is no script.
	Path string
	// Settings is the codebases entry that selects the script, or, for a
	// file outside the folder, the entry that outsideModule picks, as JSON
	// (syncfolder.Codebase.Settings).
	Settings json.RawMessage
}

// pluginRealm is why a plugin must be a Bun script: the harness loads it
// into its own realm, where a Deno, nativets or //native script does not
// run.
const pluginRealm = "a plugin is a Bun script, which runs in the harness's own realm"

// resolvePlugin finds the host plugin that the host contract names, key,
// in one of three places, or returns why it is none
// (unsupported_feature):
//
//   - a Bun script of the folder that no codebases entry selects, which
//     the Bun build helper bundles (BunPlugin);
//   - a codebase script of the folder, which esbuild bundles with the
//     settings of the codebases entry that selects it;
//   - a file outside the folder in a codebases entry's relative_path, named
//     by its path from the sync root, which esbuild bundles with the
//     settings of the deepest such entry; of several entries with that
//     relative_path, the first catch-all (isCatchAll), or else the first
//     (outsideModule). So when a catch-all ties at the deepest directory
//     with a carve-out entry listed before it, the plugin brings the
//     catch-all's assets into the bundle, not the carve-out's. A deeper
//     carve-out still wins, and brings its own assets.
//
// The language comes first. A script of the folder that is not a bun
// script (a Deno, nativets or //native one) is refused whether or not an
// entry selects it. So is a file outside the folder whose name gives
// another language (syncfolder.InferLanguage), or whose source has the
// native header annotation, whatever its extension (outsideLanguage). A
// plain `.ts` name outside the folder counts as bun whatever wmill.yaml's
// defaultTs says, since defaultTs is the language of the folder's scripts,
// and that file is a module that the codebase's scripts, Bun scripts,
// import.
func resolvePlugin(root, key string, scripts map[string]*syncfolder.Script, byFile map[string]string, codebases []syncfolder.Codebase) (*BunPlugin, *codebasePlugin, *ItemProblem) {
	refuse := func(why string) (*BunPlugin, *codebasePlugin, *ItemProblem) {
		return nil, nil, &ItemProblem{"plugin " + key, Problem{ProblemUnsupportedFeature, "unsupported: plugin " + key + ": " + why}}
	}
	p, ok := byFile[key]
	if !ok {
		m, isOutside, why := outsideModule(root, key, codebases)
		switch {
		case !isOutside:
			return refuse("it is not the file of a Bun script of the folder, nor a file of a codebase entry outside it")
		case why != "":
			return refuse(why)
		}
		if lang, by, err := outsideLanguage(filepath.Join(root, filepath.FromSlash(key))); err != nil {
			return refuse(fmt.Sprintf("it leaves the folder, and %v", err))
		} else if lang != "" {
			return refuse(fmt.Sprintf("by its %s it is a %s file; %s", by, lang, pluginRealm))
		}
		return nil, &codebasePlugin{ID: m.ID, Key: key, Settings: m.Settings}, nil
	}
	s := scripts[p]
	switch {
	case s.Language != openflow.LangBun:
		// The loader reads every .ts file of the folder: a Deno, nativets
		// or //native script is one too.
		return refuse(fmt.Sprintf("it is a %s script; %s", s.Language, pluginRealm))
	case s.Codebase != nil:
		return nil, &codebasePlugin{ID: p, Key: key, Path: p, Settings: s.Codebase.Settings}, nil
	}
	return &BunPlugin{ID: p, Key: key, Path: p, File: s.File, Lock: lockText(s.Lock)}, nil, nil
}

// outsideLanguage reads the file at abs, outside the folder, and returns
// a language other than bun that it has, with what gave it ("name" or
// "//native header"), or "" for none. A name gives a language by the
// loader's rule for the folder's scripts, and a plain `.ts` name counts as
// bun (resolvePlugin says why). Any file that its name does not make
// another language is read for the native header annotation, one whose
// name gives no language too, such as `.tsx` or `.mjs`, which esbuild
// loads by its own loaders.
func outsideLanguage(abs string) (lang openflow.Language, by string, err error) {
	if l, err := syncfolder.InferLanguage(abs, openflow.LangBun); err == nil && l != openflow.LangBun {
		return l, "name", nil
	}
	src, err := os.ReadFile(abs)
	if err != nil {
		return "", "", err
	}
	if syncfolder.HasNativeAnnotation(string(src)) {
		return openflow.LangBunNative, "//native header", nil
	}
	return "", "", nil
}

// codebasePluginResult is what the esbuild build of the host plugin
// produced.
type codebasePluginResult struct {
	// metafile holds the inputs of the plugin's bundle (folderInputs).
	metafile json.RawMessage
	// assetFiles are the files that the plugin's entry lists as assets, as
	// the entry names them (relative to the folder, or absolute), each one
	// read: those that the plugin wrote, and those whose content a codebase
	// script's entry had already written at the same path. Those inside the
	// folder, however spelled, are sources (folderPath).
	assetFiles []string
}

// buildCodebasePlugin bundles a host plugin that esbuild builds into
// plugins/<ID>.mjs under out. The plugin's file is the single entry,
// bundled with the settings of its codebases entry as a codebase script is
// (CLIOptions: external, inject, define, loader and banner, and the
// tsconfig.json that esbuild finds), in ES module format and with the env
// rewrite, as a host-provided module's copy is (esbuildRewritten). Every
// import of a listed module, hosts, resolves to its shim, one that the
// entry's external rules catch included (listedPastExternals), so in each
// process the plugin, the steps and a host share each module's instance. A
// module of the codebase that is not listed is inlined, as in a codebase
// step's bundle. The entry's exports are kept, its default and plugin
// exports included, which the harness loads.
//
// A CommonJS entry is refused: its names are known only when it runs, and
// esbuild's ES module output of it exports only its exports object, as its
// default.
//
// The entry's assets join taken, the codebase scripts' assets, by
// entryAssets's rules: one content at one path is shared, and different
// content at one path collides. The new ones are written under assets/,
// where every process extracts them before it loads its plugin. It returns
// the build, or the plugin's problem, by item "plugin <key>" ("assets"
// for paths that do not extract to one tree).
func buildCodebasePlugin(root, out string, p *codebasePlugin, hosts []CodebaseHostModule, taken map[string]assetSource) (*codebasePluginResult, *ItemProblem, error) {
	item := "plugin " + p.Key
	if !validID(p.ID) {
		return nil, nil, fmt.Errorf("bundle: plugin id %q", p.ID)
	}
	s, err := ParseCodebaseSettings(p.Settings)
	if err != nil {
		return nil, &ItemProblem{item, Problem{ProblemBundleFailed, err.Error()}}, nil
	}
	s.Format = ESM
	shims := map[string]string{}
	for _, m := range hosts {
		b, err := os.ReadFile(m.Shim)
		if err != nil {
			return nil, nil, err
		}
		shims[m.Key] = string(b)
	}
	extra, done, err := listedPastExternals(root, p.Key, s, hosts)
	if err != nil {
		return nil, &ItemProblem{item, Problem{ProblemBundleFailed, err.Error()}}, nil
	}
	defer done()
	cc := &CodebaseConfig{Folder: root, HostModules: hosts}
	built, prob := cc.esbuildRewritten(CodebaseScript{ID: p.ID, Path: p.Key, File: p.Key}, s, shims, extra)
	if prob != nil {
		return nil, &ItemProblem{item, *prob}, nil
	}
	if built.commonJS {
		return nil, &ItemProblem{item, Problem{ProblemUnsupportedFeature, "unsupported: plugin " + p.Key +
			": it is CommonJS source; a plugin is an ES module, whose default or plugin export the harness loads"}}, nil
	}
	own, prob := entryAssets(root, p.ID, s.Assets, taken)
	if prob != nil {
		return nil, &ItemProblem{item, *prob}, nil
	}
	tree := map[string]string{}
	for to := range maps.Keys(taken) {
		tree[to] = ""
	}
	for to := range maps.Keys(own) {
		tree[to] = ""
	}
	if err := portablePaths(tree); err != nil {
		return nil, &ItemProblem{"assets", Problem{ProblemAssetCollision, err.Error()}}, nil
	}
	if err := writeFile(filepath.Join(out, "plugins", filepath.FromSlash(p.ID)+".mjs"), built.text); err != nil {
		return nil, nil, err
	}
	res := &codebasePluginResult{metafile: built.metafile}
	for to, a := range own {
		if err := writeFile(filepath.Join(out, "assets", filepath.FromSlash(to)), a.data); err != nil {
			return nil, nil, err
		}
	}
	for _, a := range s.Assets {
		res.assetFiles = append(res.assetFiles, a.From)
	}
	return res, nil, nil
}

// folderPath returns file, an asset's source as the entry names it
// (relative to the folder, or absolute), as a clean slash path relative to
// the folder root, root, and whether the file lies inside the folder. An
// absolute path is taken from root as given, and then from both paths
// with their symbolic links resolved, since the entry may spell the root
// either way.
func folderPath(root, file string) (string, bool) {
	if filepath.IsAbs(file) {
		rel, err := filepath.Rel(root, file)
		if err != nil || !inside(filepath.ToSlash(rel)) {
			if rel, err = filepath.Rel(realPath(root), realPath(file)); err != nil {
				return "", false
			}
		}
		file = rel
	}
	p := path.Clean(filepath.ToSlash(file))
	return p, inside(p)
}

// listedPastExternals returns, for the esbuild build of the host plugin
// whose file is entry, a plugin that resolves each import that the entry's
// external rules catch, and that resolves to a listed module's file
// without them, to that file. The shim plugin then loads the module's shim
// in its place (CodebaseConfig.plugin), so the plugin never imports a
// listed module from its own file, past the host's registry. esbuild runs
// the plugins' resolve callbacks before it applies external, so their
// answer stands. It returns nil when the entry has no external rules or no
// listed module is a file: the build is then the one without it.
//
// The second resolution is a resolver with the build's options but no
// external rules, and it reads directories without esbuild's cache
// (CodebaseConfig.plugin). So it runs only for an import that a rule can
// catch (externalRules.catches), or for every import when a path rule
// names a listed file itself, which any import may resolve to. done
// releases the resolver.
func listedPastExternals(root, entry string, s *CodebaseSettings, hosts []CodebaseHostModule) (plugin *api.Plugin, done func(), err error) {
	done = func() {}
	if len(s.External) == 0 {
		return nil, done, nil
	}
	rules := newExternalRules(root, s.External)
	own := realPath(filepath.Join(root, filepath.FromSlash(entry)))
	listed := map[string]bool{} // real paths
	all := false
	for _, m := range hosts {
		if m.Package != "" {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(m.File))
		real := realPath(p)
		if real == own {
			continue
		}
		listed[real] = true
		all = all || rules.post.match(p) || rules.post.match(real)
	}
	if len(listed) == 0 {
		return nil, done, nil
	}
	o, err := s.CLIOptions(root, entry)
	if err != nil {
		return nil, done, err
	}
	o.External, o.Inject, o.Define, o.Banner, o.Metafile = nil, nil, nil, nil, false
	var resolver api.PluginBuild
	o.Plugins = []api.Plugin{{Name: "windmill-lite-resolver", Setup: func(b api.PluginBuild) { resolver = b }}}
	ctx, cerr := api.Context(o)
	if cerr != nil {
		return nil, done, fmt.Errorf("bundle: a resolver for the plugin %s: %s", entry, esbuildMessages(cerr.Errors))
	}
	return &api.Plugin{Name: "windmill-lite-listed", Setup: func(b api.PluginBuild) {
		b.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			if a.Kind == api.ResolveEntryPoint || a.Namespace != "file" || a.ResolveDir == "" ||
				!all && !rules.catches(a.Path, a.ResolveDir) {
				return api.OnResolveResult{}, nil
			}
			r := resolver.Resolve(a.Path, api.ResolveOptions{
				Importer: a.Importer, Namespace: a.Namespace, ResolveDir: a.ResolveDir, Kind: a.Kind, With: a.With,
			})
			if len(r.Errors) > 0 || r.External || r.Namespace != "file" {
				return api.OnResolveResult{}, nil
			}
			if real := realPath(r.Path); listed[real] {
				return api.OnResolveResult{Path: real}, nil
			}
			return api.OnResolveResult{}, nil
		})
	}}, ctx.Dispose, nil
}

// externalRules are a codebase entry's external rules as esbuild sorts
// them. A rule before resolution matches an import path as written: the
// rule itself, its one `*` wildcard, or, for a package path, the package's
// subpaths. A path rule (one that is no package path) also matches an
// absolute path, the rule taken from the folder.
type externalRules struct {
	pre, post externalMatchers
}

type externalMatchers struct {
	exact    map[string]bool
	patterns [][2]string // prefix and suffix around the wildcard
}

func (m externalMatchers) match(p string) bool {
	if m.exact[p] {
		return true
	}
	for _, w := range m.patterns {
		if len(p) >= len(w[0])+len(w[1]) && strings.HasPrefix(p, w[0]) && strings.HasSuffix(p, w[1]) {
			return true
		}
	}
	return false
}

func newExternalRules(root string, external []string) externalRules {
	r := externalRules{
		pre:  externalMatchers{exact: map[string]bool{}},
		post: externalMatchers{exact: map[string]bool{}},
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(root, p)
	}
	for _, p := range external {
		i := strings.IndexByte(p, '*')
		switch {
		case i >= 0 && strings.Contains(p[i+1:], "*"):
			// esbuild refuses a rule of two wildcards.
		case i >= 0:
			r.pre.patterns = append(r.pre.patterns, [2]string{p[:i], p[i+1:]})
			if !isPackagePath(p) {
				a := abs(p)
				if j := strings.IndexByte(a, '*'); j >= 0 && !strings.Contains(a[j+1:], "*") {
					r.post.patterns = append(r.post.patterns, [2]string{a[:j], a[j+1:]})
				}
			}
		default:
			r.pre.exact[p] = true
			if isPackagePath(p) {
				r.pre.patterns = append(r.pre.patterns, [2]string{p + "/", ""})
			} else {
				r.post.exact[abs(p)] = true
			}
		}
	}
	return r
}

// catches reports whether a rule can make the import of p from the
// directory dir external before it resolves: a rule matches p as written,
// or, for a path that is no package path, the absolute path it names. A
// path rule also matches the path an import resolves to, which catches
// does not know (listedPastExternals).
func (r externalRules) catches(p, dir string) bool {
	return r.pre.match(p) || !isPackagePath(p) && r.post.match(filepath.Join(dir, p))
}

// isPackagePath is esbuild's test of an import path that names a package.
func isPackagePath(p string) bool {
	return !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "./") && !strings.HasPrefix(p, "../") && p != "." && p != ".."
}
