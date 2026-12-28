package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

func TestProtectEngine(t *testing.T) {
	const marker = "EXAMPLE_INITIAL=synthetic"
	switch os.Getenv("EXAMPLE_ROLE") {
	case "engine":
		for _, mode := range []string{"control", "protected"} {
			if mode == "protected" {
				if err := protectEngine(); err != nil {
					t.Fatal(err)
				}
			}
			child := exec.Command(os.Args[0], "-test.run=^TestProtectEngine$")
			child.Env = []string{"EXAMPLE_ROLE=" + mode}
			if out, err := child.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v: %s", mode, err, out)
			}
		}
	case "control", "protected":
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", os.Getppid()))
		if os.Getenv("EXAMPLE_ROLE") == "control" {
			if err != nil || !bytes.Contains(b, []byte(marker)) {
				t.Fatalf("positive control could not see marker: %v", err)
			}
		} else if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("want permission denied, got %v", err)
		}
	default:
		engine := exec.Command(os.Args[0], "-test.run=^TestProtectEngine$")
		engine.Env = []string{"EXAMPLE_ROLE=engine", marker}
		if out, err := engine.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}
