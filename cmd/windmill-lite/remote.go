package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/invakid404/windmill-lite/wl"
)

// remoteTokenEnv is the default environment variable that holds the token
// of a real Windmill (-remote-windmill-token-env). The token is never a
// flag: a command line shows in ps.
const remoteTokenEnv = "WL_REMOTE_WINDMILL_TOKEN"

// remoteFlags are the flags of run and host that set wl.Options.
// RemoteWindmill.
type remoteFlags struct {
	url      *string
	targets  []string
	reads    *bool
	timeout  *time.Duration
	tokenEnv *string
}

// defineRemoteFlags defines the remote dispatch and remote reads flags on
// fs.
func defineRemoteFlags(fs *flag.FlagSet) *remoteFlags {
	r := &remoteFlags{}
	r.url = fs.String("remote-windmill", "", "the base `URL` of a real Windmill on which steps' dispatches to targets outside the bundle start, such as https://windmill.example.com; its token comes from the environment variable that -remote-windmill-token-env names")
	fs.Func("remote-windmill-target", "a `pattern` of the dispatch targets that go to -remote-windmill: a script's or a flow's path, in which * stands for any characters but /, or * alone for every target outside the bundle; repeat it for each", func(v string) error {
		r.targets = append(r.targets, v)
		return nil
	})
	r.reads = fs.Bool("remote-windmill-reads", false, "read on -remote-windmill each resource and variable that no local source holds, in place of the bundle's own")
	r.timeout = fs.Duration("remote-windmill-timeout", 0, "how long each request to -remote-windmill waits for its answer (default 30s)")
	r.tokenEnv = fs.String("remote-windmill-token-env", remoteTokenEnv, "the environment `variable` that holds the token of -remote-windmill, which the engine reads once and unsets")
	return r
}

// options returns the wl.RemoteWindmill that the flags give, nil without
// -remote-windmill. It reads the token from the environment variable that
// -remote-windmill-token-env names, once, and unsets it, so that no process
// that the engine starts inherits it. An error never repeats the URL or
// the token.
func (r *remoteFlags) options() (*wl.RemoteWindmill, error) {
	if *r.url == "" {
		if len(r.targets) > 0 || *r.reads || *r.timeout != 0 {
			return nil, errors.New("-remote-windmill-target, -remote-windmill-reads and -remote-windmill-timeout need -remote-windmill")
		}
		return nil, nil
	}
	if *r.tokenEnv == "" {
		return nil, errors.New("-remote-windmill-token-env: empty; name the environment variable that holds the token")
	}
	token := os.Getenv(*r.tokenEnv)
	os.Unsetenv(*r.tokenEnv)
	if token == "" {
		return nil, fmt.Errorf("-remote-windmill: %s is not set; it holds the token, which no flag takes", *r.tokenEnv)
	}
	return &wl.RemoteWindmill{URL: *r.url, Token: token, DispatchTargets: r.targets, Reads: *r.reads, Timeout: *r.timeout}, nil
}
