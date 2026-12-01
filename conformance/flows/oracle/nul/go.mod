// This go.mod holds no Go code. The paths of this recorded fixture are ones
// that Go refuses in a module zip, because nul is a reserved name on
// Windows. A directory with a go.mod is a module of its own, which the zip
// of the repository's module, the one that go get and go install download,
// leaves out. See conformance/README.md, "File names that Go refuses".
module github.com/invakid404/windmill-lite/conformance/flows/oracle/nul-fixture

go 1.27.3
