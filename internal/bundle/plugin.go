package bundle

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"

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
	// Settings is the codebases entry that selects the script, or the
	// deepest one whose relative_path holds the file, as JSON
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
//     settings of the deepest such entry (outsideModule).
//
// The language comes first. A script of the folder that is not a bun
// script (a Deno, nativets or //native one) is refused whether or not an
// entry selects it, and so is a file outside the folder that the loader's
// rules would make one: by its name (syncfolder.InferLanguage), or by its
// native header annotation. A plain `.ts` name outside the folder counts
// as bun whatever wmill.yaml's defaultTs says, since defaultTs is the
// language of the folder's scripts, and that file is a module that the
// codebase's scripts, Bun scripts, import.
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
// the language other than bun that the loader would give it as a script of
// the folder, with what gave it ("name" or "//native header"), or "" when
// that language is bun or the name gives none, such as `.tsx` or `.js`,
// which esbuild loads by its own loaders. A plain `.ts` name counts as bun
// (resolvePlugin says why).
func outsideLanguage(abs string) (lang openflow.Language, by string, err error) {
	l, err := syncfolder.InferLanguage(abs, openflow.LangBun)
	switch {
	case err != nil:
		return "", "", nil
	case l != openflow.LangBun:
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
	// assets are the assets that the plugin's entry added to the bundle,
	// by their path in the working directory, with the source file each
	// was read from, relative to the folder.
	assets map[string]string
}

// buildCodebasePlugin bundles a host plugin that esbuild builds into
// plugins/<ID>.mjs under out. The plugin's file is the single entry,
// bundled with the settings of its codebases entry as a codebase script is
// (CLIOptions: external, inject, define, loader and banner, and the
// tsconfig.json that esbuild finds), in ES module format and with the env
// rewrite, as a host-provided module's copy is (esbuildRewritten). Every
// import of a listed module, hosts, resolves to its shim, so in each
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
	cc := &CodebaseConfig{Folder: root, HostModules: hosts}
	built, prob := cc.esbuildRewritten(CodebaseScript{ID: p.ID, Path: p.Key, File: p.Key}, s, shims, nil)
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
	res := &codebasePluginResult{metafile: built.metafile, assets: map[string]string{}}
	for to, a := range own {
		if err := writeFile(filepath.Join(out, "assets", filepath.FromSlash(to)), a.data); err != nil {
			return nil, nil, err
		}
		res.assets[to] = a.from
	}
	return res, nil, nil
}
