package wl_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/invakid404/windmill-lite/wl"
)

// This example is the one in the package README: it opens a bundle, runs
// its flow f/app/main and prints the run's status and result. It has no
// Output comment, so go test compiles it and does not run it: it needs a
// built bundle, Bun 1.4.3 and the harness runtime of the same version.
func Example() {
	rt, err := wl.Open("fixture.wlb", wl.Options{
		Bun:            "/path/to/bun-1.4.3/bun",
		HarnessRuntime: "windmill-lite/harnesses/bun/runtime",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	args := json.RawMessage(`{"name": "lite"}`)
	res, err := rt.Run(context.Background(), "f/app/main", args, wl.RunOptions{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(res.Status, string(res.Result))
}

// This example is the one in the README's Remote dispatch section: a
// runtime whose steps' dispatches of f/jobs/* and u/admin/report start on a
// real Windmill, in its workspace prod. go test compiles it and does not
// run it.
func ExampleRemoteWindmill() {
	rt, err := wl.Open("fixture.wlb", wl.Options{
		Identity: wl.Identity{Workspace: "prod"}, // the real Windmill's workspace
		RemoteWindmill: &wl.RemoteWindmill{
			URL:             "https://windmill.example.com",
			Token:           os.Getenv("WINDMILL_TOKEN"),
			DispatchTargets: []string{"f/jobs/*", "u/admin/report"},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()
}

// This example is the one in the README's Remote reads section: a runtime
// that reads on a real Windmill, in its workspace prod, each resource and
// variable that no local source holds. go test compiles it and does not
// run it.
func ExampleRemoteWindmill_reads() {
	rt, err := wl.Open("fixture.wlb", wl.Options{
		Identity: wl.Identity{Workspace: "prod"},
		RemoteWindmill: &wl.RemoteWindmill{
			URL:   "https://windmill.example.com",
			Token: os.Getenv("WINDMILL_TOKEN"),
			Reads: true,
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()
}

// This example is the one in the README's Parts section: a runtime of the
// part ingest of a bundle with parts. go test compiles it and does not run
// it.
func ExampleOptions_part() {
	rt, err := wl.Open("app.wlb", wl.Options{HarnessRuntime: "harness-runtime", Part: "ingest"})
	if errors.Is(err, wl.ErrPart) {
		log.Fatal(err) // it names the bundle's parts
	}
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()
}
