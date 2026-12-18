// Command windmill-lite is the windmill-lite command-line entry point.
//
// It reports its version, builds a bundle from a Windmill sync folder,
// verifies a bundle against its manifest or a release manifest, checks that
// its expression engine starts, and serves host mode for a host such as
// the Bun host SDK with package wl (`windmill-lite host`).
// It runs a bundle's flow or script with package wl and prints the outcome
// as JSON (`windmill-lite run`, ADR 0009), and serves a bundle to a Go host
// as a go-plugin plugin (`windmill-lite plugin`, ADR 0009).
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"runtime/pprof"
)

// version is set at link time with -ldflags "-X main.version=<version>".
// When it is empty, the module version from the build info is used.
var version string

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `usage: windmill-lite [version]
       windmill-lite build <folder> -o <bundle> [flags]
       windmill-lite verify <bundle> [-manifest <release manifest>] [-digest <digest>]
       windmill-lite run <path> --bundle <bundle> [--args <json|@file>] [-cpuprofile <file>] [flags]
       windmill-lite selfcheck
       windmill-lite host --bundle <dir> --workdir <dir> [--kill-after <duration>] [-cpuprofile <file>] [flags]
       windmill-lite plugin -config <file>`

// run executes the command with args (without the program name) and returns
// the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (len(args) == 1 && isVersionArg(args[0])) {
		fmt.Fprintf(stdout, "windmill-lite %s\n", resolveVersion())
		return 0
	}
	switch args[0] {
	case "build":
		return runBuild(args[1:], stdout, stderr)
	case "verify":
		return runVerify(args[1:], stdout, stderr)
	case "run":
		return runRun(args[1:], stdout, stderr)
	case "selfcheck":
		return runSelfcheck(args[1:], stdout, stderr)
	case "host":
		return runHost(args[1:], stderr)
	case "plugin":
		return runPlugin(args[1:], stderr)
	}
	fmt.Fprintln(stderr, usage)
	return 2
}

func isVersionArg(arg string) bool {
	switch arg {
	case "version", "-version", "--version", "-v":
		return true
	}
	return false
}

func resolveVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}

// parse parses a command's flags, which may come before or after its
// positional arguments, and returns the positional arguments. It returns
// false, having printed why, when the arguments do not parse.
func parse(fs *flag.FlagSet, args []string) ([]string, bool) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, false
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, true
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

// partFlag defines -part, which selects a part of a bundle with parts
// (ADR 0014), once: a second -part, such as one among the Bun host SDK's
// engineFlags after the part option's, is a usage error, so the part
// served is the one the caller selected. A value that only reads like the
// flag, such as -data's in "-data -part", is the other flag's.
func partFlag(fs *flag.FlagSet, usage string) *string {
	part, set := new(string), false
	fs.Func("part", usage, func(v string) error {
		if set {
			return errors.New("the part is selected once")
		}
		set, *part = true, v
		return nil
	})
	return part
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// startCPUProfile writes a CPU profile of this process, the engine, into
// file (Go's pprof format, for `go tool pprof`) until the returned stop is
// called; with no file it does nothing. It is the -cpuprofile switch of
// `run` and `host`, which profiles the engine on a real
// workload: the harness or the host is another process, which it does not
// cover.
func startCPUProfile(file string, stderr io.Writer) (stop func(), err error) {
	if file == "" {
		return func() {}, nil
	}
	f, err := os.Create(file)
	if err != nil {
		return nil, fmt.Errorf("the CPU profile: %w", err)
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("the CPU profile: %w", err)
	}
	return func() {
		pprof.StopCPUProfile()
		if err := f.Close(); err != nil {
			fmt.Fprintf(stderr, "windmill-lite: the CPU profile %s: %v\n", file, err)
		}
	}, nil
}
