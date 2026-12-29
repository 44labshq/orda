package generator

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectModulePathUsesGoModSyntax(t *testing.T) {
	dir := t.TempDir()
	// A later Go release can add directives that orda doesn't know.
	writeFixture(t, filepath.Join(dir, "go.mod"), "module example.com/acme/app\n\ngo 1.25\n\nnewer directive\n")

	got, err := DetectModulePath(dir)
	if err != nil {
		t.Fatalf("DetectModulePath() error = %v", err)
	}
	if got != "example.com/acme/app" {
		t.Fatalf("DetectModulePath() = %q, want example.com/acme/app", got)
	}
}

func TestDetectModulePathRejectsUnsafePath(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "go.mod"), "module example.com/acme/../app\n")

	_, err := DetectModulePath(dir)
	if err == nil || !strings.Contains(err.Error(), "invalid Go module path") {
		t.Fatalf("DetectModulePath() error = %v, want invalid module path error", err)
	}
}

func TestDecoupleKeepsTheDependencies(t *testing.T) {
	startProject(t, "user")
	writeFixture(t, "go.mod", `module example.com/app

go 1.26.9

toolchain go1.26.12

require (
	example.com/lib v1.2.3
	example.com/local v0.0.0
	github.com/44labshq/orda v0.5.0
	github.com/44labshq/orda/adapters/chi v0.5.0
)

require example.com/indirect v1.0.0 // indirect

exclude example.com/lib v1.2.4

replace (
	example.com/lib => example.com/fork v1.2.5
	example.com/local v0.0.0 => ../local
	github.com/44labshq/orda => ./third_party/orda
)

tool example.com/lib/cmd/tool
`)
	const sums = "example.com/lib v1.2.3 h1:abc=\n"
	writeFixture(t, "go.sum", sums)
	writeFixture(t, "go.work", "go 1.26.9\n\nuse .\n")
	t.Setenv("GOWORK", "")

	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	if want := "  2. Build it:\n       go work use microservices/user\n       cd microservices/user\n       go mod tidy\n"; !strings.Contains(filepath.ToSlash(summary.String()), want) {
		t.Errorf("summary missing %q:\n%s", want, summary.String())
	}
	for path, want := range map[string]string{
		"go.sum": sums,
		"go.mod": `module example.com/user-service

go 1.26.9

require (
	example.com/lib v1.2.3
	example.com/local v0.0.0
	example.com/indirect v1.0.0 // indirect
)

exclude example.com/lib v1.2.4

replace example.com/lib => example.com/fork v1.2.5

replace example.com/local v0.0.0 => ../../../local

replace github.com/44labshq/orda => ../../third_party/orda
`,
	} {
		got, err := os.ReadFile(filepath.Join("microservices", "user", path))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %s\nwant %s", path, got, want)
		}
	}
}
