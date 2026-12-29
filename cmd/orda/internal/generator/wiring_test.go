package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
)

func TestModulesFileContentIsFormatted(t *testing.T) {
	formatted, err := format.Source([]byte(modulesFileContent))
	if err != nil {
		t.Fatal(err)
	}
	if string(formatted) != modulesFileContent {
		t.Fatalf("modules.go template isn't gofmt-formatted:\n%s", modulesFileContent)
	}
}

func TestNewModuleAddsItselfToTheModulesFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, modulesFileContent)
	if err := os.Chmod(modulesFile, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"order-item", "category"} {
		var output bytes.Buffer
		if err := NewModule(&output, name, "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
			t.Fatalf("NewModule(%q) error = %v", name, err)
		}
		if !strings.Contains(filepath.ToSlash(output.String()), "  update internal/modules/modules.go\n") {
			t.Errorf("NewModule(%q) output doesn't report the update:\n%s", name, output.String())
		}
		if strings.Contains(output.String(), "import") {
			t.Errorf("NewModule(%q) output asks for wiring by hand:\n%s", name, output.String())
		}
	}

	content, err := os.ReadFile(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	want := `// Package modules lists the application's modules.
package modules

import (
	"github.com/44labshq/orda"

	"example.com/app/internal/modules/category"
	"example.com/app/internal/modules/orderitem"
)

// All returns the modules that cmd/main.go registers. orda gen module adds each
// new module to the list.
func All() []orda.Module {
	return []orda.Module{
		orderitem.New(),
		category.New(),
	}
}
`
	if string(content) != want {
		t.Fatalf("modules.go =\n%s\nwant\n%s", content, want)
	}
	info, err := os.Stat(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 && runtime.GOOS != "windows" {
		t.Errorf("modules.go permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestModulesFileListsModulesMadeAtTheSameTime(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, modulesFileContent)
	var want []string
	var commands sync.WaitGroup
	for i := range 16 {
		name := fmt.Sprintf("module%d", i)
		want = append(want, name+".New()")
		commands.Go(func() {
			if err := NewModule(io.Discard, name, "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
				t.Errorf("NewModule(%q) error = %v", name, err)
			}
		})
	}
	commands.Wait()

	content, err := os.ReadFile(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	_, list := readModulesList(t, content)
	slices.Sort(list)
	slices.Sort(want)
	if !slices.Equal(list, want) {
		t.Errorf("modules.go lists %v, want %v", list, want)
	}
	if _, err := os.Lstat(modulesFile + ".lock"); !os.IsNotExist(err) {
		t.Errorf("the lock is still there; stat error = %v", err)
	}
}

func TestNewModuleExplainsALockThatWasLeftBehind(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, modulesFileContent)
	writeFixture(t, modulesFile+".lock", "")
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
			t.Fatalf("NewModule() error = %v", err)
		}
		for _, want := range []string{
			"if none is running, delete " + modulesFile + ".lock. Add it by hand:",
			"  user.New(),",
		} {
			if !strings.Contains(output.String(), want) {
				t.Errorf("output is missing %q:\n%s", want, output.String())
			}
		}
	})
}

func TestNewModuleLeavesAModulesFileThatListsIt(t *testing.T) {
	const content = `package modules

import (
	"github.com/44labshq/orda"

	"example.com/app/internal/modules/user"
)

func All() []orda.Module { return []orda.Module{user.New()} }
`
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, content)

	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if strings.Contains(output.String(), "modules.go") {
		t.Errorf("output mentions the modules file, which needs no change:\n%s", output.String())
	}
	if got, err := os.ReadFile(modulesFile); err != nil || string(got) != content {
		t.Fatalf("modules.go changed to %q (error %v)", got, err)
	}
}

func TestAddToModulesFileKeepsTheRestOfTheFile(t *testing.T) {
	const importPath = "example.com/app/internal/modules/orderitem"
	tests := []struct {
		name        string
		content     string
		wantImports []string
		wantList    []string
		wantKept    []string
	}{
		{
			name: "edited by the user",
			content: `// Package modules is ours now.
package modules

import (
	"os"

	"github.com/44labshq/orda"

	"example.com/app/internal/modules/payment"
)

// All returns our modules.
func All() []orda.Module {
	return []orda.Module{
		payment.New(os.Getenv("PAYMENT_KEY")), // keys come from the environment
	}
}
`,
			wantImports: []string{"os", ordaImportPath, importPath, "example.com/app/internal/modules/payment"},
			wantList:    []string{`payment.New(os.Getenv("PAYMENT_KEY"))`, "orderitem.New()"},
			wantKept: []string{
				"// Package modules is ours now.",
				"// All returns our modules.",
				`payment.New(os.Getenv("PAYMENT_KEY")), // keys come from the environment` + "\n",
			},
		},
		{
			name: "one line without a trailing comma",
			content: `package modules

import "github.com/44labshq/orda"

import "example.com/app/internal/modules/payment"

func All() []orda.Module { return []orda.Module{payment.New()} }
`,
			wantImports: []string{ordaImportPath, importPath, "example.com/app/internal/modules/payment"},
			wantList:    []string{"payment.New()", "orderitem.New()"},
			wantKept:    []string{"[]orda.Module{\n\t\tpayment.New(),\n\t\torderitem.New(),\n\t}"},
		},
		{
			name: "one line with a trailing comma",
			content: `package modules

import "github.com/44labshq/orda"

func All() []orda.Module { return []orda.Module{payment.New(),} }
`,
			wantImports: []string{ordaImportPath, importPath},
			wantList:    []string{"payment.New()", "orderitem.New()"},
		},
		{
			name: "an empty list on one line",
			content: `package modules

import "github.com/44labshq/orda"

func All() []orda.Module { return []orda.Module{} }
`,
			wantImports: []string{ordaImportPath, importPath},
			wantList:    []string{"orderitem.New()"},
		},
		{
			name: "orda under another name, and the list in a variable",
			content: `package modules

import (
	framework "github.com/44labshq/orda"
)

func All() []framework.Module {
	list := []framework.Module{
		/* first */ payment.New(),
	}
	return list
}
`,
			wantImports: []string{ordaImportPath, importPath},
			wantList:    []string{"payment.New()", "orderitem.New()"},
			wantKept:    []string{"/* first */"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updated, err := addToModulesFile([]byte(tt.content), importPath, "orderitem")
			if err != nil {
				t.Fatalf("addToModulesFile() error = %v", err)
			}
			imports, list := readModulesList(t, updated)
			if !slices.Equal(slices.Sorted(slices.Values(imports)), slices.Sorted(slices.Values(tt.wantImports))) {
				t.Errorf("imports = %q, want %q", imports, tt.wantImports)
			}
			if strings.Join(list, "|") != strings.Join(tt.wantList, "|") {
				t.Errorf("list = %q, want %q", list, tt.wantList)
			}
			for _, kept := range tt.wantKept {
				if !strings.Contains(string(updated), kept) {
					t.Errorf("updated file lost %q:\n%s", kept, updated)
				}
			}
		})
	}
}

func TestAddToModulesFileSaysWhyItCant(t *testing.T) {
	const importPath = "example.com/app/internal/modules/orderitem"
	tests := []struct {
		name, content, want string
	}{
		{
			name:    "no list",
			content: "package modules\n\nimport \"github.com/44labshq/orda\"\n\nfunc All() []orda.Module { return nil }\n",
			want:    "its function All doesn't build exactly one []orda.Module list",
		},
		{
			name: "two lists",
			content: "package modules\n\nimport \"github.com/44labshq/orda\"\n\n" +
				"func All() []orda.Module {\n\tif debug {\n\t\treturn []orda.Module{}\n\t}\n\treturn []orda.Module{}\n}\n",
			want: "its function All doesn't build exactly one []orda.Module list",
		},
		{
			name:    "no orda import",
			content: "package modules\n\nfunc All() []any { return []any{} }\n",
			want:    "it doesn't import github.com/44labshq/orda",
		},
		{
			name:    "invalid Go",
			content: "package modules\n\nfunc All( {\n",
			want:    "it doesn't parse",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := addToModulesFile([]byte(tt.content), importPath, "orderitem")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("addToModulesFile() error = %v, want %q", err, tt.want)
			}
		})
	}

	t.Run("already imported", func(t *testing.T) {
		content := "package modules\n\nimport (\n\t\"github.com/44labshq/orda\"\n\t\"" + importPath + "\"\n)\n\n" +
			"func All() []orda.Module { return []orda.Module{orderitem.New()} }\n"
		if _, err := addToModulesFile([]byte(content), importPath, "orderitem"); !errors.Is(err, errAlreadyImported) {
			t.Fatalf("addToModulesFile() error = %v, want errAlreadyImported", err)
		}
	})
}

func TestNewModuleExplainsAModulesFileItCantUpdate(t *testing.T) {
	const content = "package modules\n\nimport \"github.com/44labshq/orda\"\n\nfunc All() []orda.Module { return nil }\n"
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, content)

	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	for _, want := range []string{
		"orda couldn't add it to internal/modules/modules.go, because its function All doesn't build exactly one []orda.Module list. Add it by hand:",
		`  import "example.com/app/internal/modules/user"`,
		"  user.New(),",
	} {
		if !strings.Contains(filepath.ToSlash(output.String()), want) {
			t.Errorf("output is missing %q:\n%s", want, output.String())
		}
	}
	if got, err := os.ReadFile(modulesFile); err != nil || string(got) != content {
		t.Fatalf("modules.go changed to %q (error %v)", got, err)
	}
}

func TestNewModuleDoesntWriteThroughASymlinkedModulesFile(t *testing.T) {
	target := filepath.Join(t.TempDir(), "modules.go")
	writeFixture(t, target, modulesFileContent)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(modulesFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, modulesFile); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if !strings.Contains(output.String(), "because it isn't a regular file") {
		t.Errorf("output doesn't explain the symlink:\n%s", output.String())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != modulesFileContent {
		t.Fatalf("symlink target changed to %q (error %v)", got, err)
	}
}

func TestNewModuleWithoutAModulesFileAsksForMainWiring(t *testing.T) {
	t.Chdir(t.TempDir())
	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if !strings.Contains(output.String(), "Don't forget to register it in cmd/main.go") {
		t.Errorf("output doesn't ask for wiring in cmd/main.go:\n%s", output.String())
	}
	if _, err := os.Lstat(modulesFile); !os.IsNotExist(err) {
		t.Fatalf("NewModule() created %s in a project without one; stat error = %v", modulesFile, err)
	}
}

func TestModuleNamesAreCheckedAgainstTheModulesFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, strings.Replace(modulesFileContent,
		"import (\n", "import (\n\t\"os\"\n\n", 1))

	// cmd/main.go doesn't import modules, so names it uses are free.
	for _, name := range []string{"log", "app"} {
		if err := NewModule(io.Discard, name, "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
			t.Errorf("NewModule(%q) error = %v", name, err)
		}
	}
	for _, name := range []string{"orda", "os"} {
		err := NewModule(io.Discard, name, "example.com/app", ModuleConfig{Router: routerChi})
		want := "internal/modules/modules.go already uses the name " + name
		if err == nil || !strings.Contains(filepath.ToSlash(err.Error()), want) {
			t.Errorf("NewModule(%q) error = %v, want %q", name, err, want)
		}
	}
}

// readModulesList returns a modules file's import paths and the source of
// each element of the list in All.
func readModulesList(t *testing.T, content []byte) (imports, list []string) {
	t.Helper()
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, "modules.go", content, parser.ParseComments)
	if err != nil {
		t.Fatalf("updated modules file doesn't parse: %v\n%s", err, content)
	}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		imports = append(imports, path)
	}
	ordaName := "orda"
	for _, spec := range file.Imports {
		if spec.Path.Value == strconv.Quote(ordaImportPath) && spec.Name != nil {
			ordaName = spec.Name.Name
		}
	}
	lists, err := moduleList(file, ordaName)
	if err != nil {
		t.Fatalf("updated modules file has no list: %v\n%s", err, content)
	}
	offset := fileSet.File(file.Pos()).Offset
	for _, element := range lists.Elts {
		list = append(list, string(content[offset(element.Pos()):offset(element.End())]))
	}
	return imports, list
}
