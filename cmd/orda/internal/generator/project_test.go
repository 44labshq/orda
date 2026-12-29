package generator

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestProjectMainTemplateSupportsRouters(t *testing.T) {
	tests := []struct {
		name       string
		router     string
		wantImport string
		wantSetup  string
		wantConfig string
	}{
		{
			name:       "chi",
			router:     routerChi,
			wantImport: `"github.com/go-chi/chi/v5"`,
			wantSetup:  "router := chi.NewRouter()",
			wantConfig: "app := orda.New(orda.Config{",
		},
		{
			name:       "gin",
			router:     routerGin,
			wantImport: `"github.com/gin-gonic/gin"`,
			wantSetup:  "router := gin.New()",
			wantConfig: "app := orda.New(orda.Config{",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			main, err := render("main.go", projectMainTmpl, projectData{ModulePath: "example.com/app", Router: tt.router})
			if err != nil {
				t.Fatalf("render() error = %v", err)
			}
			content := main.content
			if !strings.Contains(string(content), tt.wantImport) {
				t.Errorf("generated main missing import %s:\n%s", tt.wantImport, content)
			}
			if !strings.Contains(string(content), tt.wantSetup) {
				t.Errorf("generated main missing setup %q:\n%s", tt.wantSetup, content)
			}
			if !strings.Contains(string(content), tt.wantConfig) {
				t.Errorf("generated main missing config %q:\n%s", tt.wantConfig, content)
			}
			for _, want := range []string{`"example.com/app/internal/modules"`, "app.RegisterModules(modules.All()...)"} {
				if !strings.Contains(string(content), want) {
					t.Errorf("generated main doesn't register the modules file's modules; missing %q:\n%s", want, content)
				}
			}
			releaseMode := "if os.Getenv(gin.EnvGinMode) == \"\" {\n\t\tgin.SetMode(gin.ReleaseMode)\n\t}\n\trouter := gin.New()"
			if got := strings.Contains(string(content), releaseMode); got != (tt.router == routerGin) {
				t.Errorf("generated main sets gin's release mode = %v, want %v:\n%s", got, tt.router == routerGin, content)
			}
		})
	}
}

func TestValidateRouter(t *testing.T) {
	for _, router := range []string{routerChi, routerGin} {
		if err := validateRouter(router); err != nil {
			t.Errorf("validateRouter(%q) error = %v", router, err)
		}
	}
	if err := validateRouter("echo"); err == nil {
		t.Fatal("validateRouter(echo) error = nil, want unsupported router error")
	}
}

func TestNewProjectCompilesAndServesNativeRoutes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)

	for _, router := range []string{routerChi, routerGin} {
		t.Run(router, func(t *testing.T) {
			workspace := t.TempDir()
			t.Chdir(workspace)

			project := router + "-app"
			inWorkspace := router == routerChi
			if inWorkspace {
				t.Setenv("GOWORK", "")
				writeFixture(t, "go.work", "go 1.26.10\n")
			}
			var summary bytes.Buffer
			if err := NewProject(&summary, project, "example.com/"+project, router, root); err != nil {
				t.Fatalf("NewProject() error = %v", err)
			}
			if want := "  create cmd/main.go\n  create internal/modules/modules.go\n  create .air.toml\n"; !strings.Contains(filepath.ToSlash(summary.String()), want) {
				t.Errorf("NewProject() doesn't print its files relative to the project:\n%s", summary.String())
			}
			if got := strings.Contains(summary.String(), "  go work use "+project+"\n  cd "+project+"\n"); got != inWorkspace {
				t.Errorf("NewProject() says to run go work use = %t, want %t:\n%s", got, inWorkspace, summary.String())
			}
			if inWorkspace {
				if err := runGo(".", "work", "use", project); err != nil {
					t.Fatal(err)
				}
			}
			assertPortableLocalReplacements(t, project, router, root)
			modules, err := os.ReadFile(filepath.Join(project, modulesFile))
			if err != nil || string(modules) != modulesFileContent {
				t.Fatalf("NewProject() wrote %s = %q (error %v), want the modules file template", modulesFile, modules, err)
			}

			t.Chdir(filepath.Join(workspace, project))
			assertDevelopmentFiles(t, ".")
			if err := NewService(io.Discard, "mailer", "example.com/"+project); err != nil {
				t.Fatalf("NewService() error = %v", err)
			}
			if err := NewModule(io.Discard, "user", "example.com/"+project, ModuleConfig{}); err != nil {
				t.Fatalf("NewModule() error = %v", err)
			}
			writeNativeRouteTest(t, ".", "example.com/"+project+"/internal/modules/user", router)
			if got, err := ResolveRouter(".", ""); err != nil || got != router {
				t.Fatalf("project router = %q, %v; want %q", got, err, router)
			}
			if err := runGo(".", "test", "./..."); err != nil {
				t.Fatalf("generated %s project does not compile: %v", router, err)
			}
			// An HTTP app's module graph holds orda, the adapter and the
			// router, but not the CLI's cobra or the gRPC transport's grpc.
			// (x/mod, the CLI's other dependency, reaches gin's graph
			// through gin's own dependencies.)
			graph, err := exec.Command("go", "list", "-m", "all").Output()
			if err != nil {
				t.Fatalf("go list -m all: %v", err)
			}
			for _, line := range strings.Split(string(graph), "\n") {
				switch module, _, _ := strings.Cut(line, " "); module {
				case "github.com/spf13/cobra", "google.golang.org/grpc":
					t.Errorf("generated %s project's module graph has %s", router, module)
				}
			}
			assertRunsUntilInterrupted(t)
		})
	}
}

// assertRunsUntilInterrupted uses the app of the project in the current
// directory as people do: it starts the app, calls it and presses Ctrl-C.
func assertRunsUntilInterrupted(t *testing.T) {
	t.Helper()
	main := filepath.Join("cmd", "main.go")
	source, err := os.ReadFile(main)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, main, strings.Replace(string(source), `Addr: ":8080"`, `Addr: "127.0.0.1:0"`, 1))
	app := filepath.Join(t.TempDir(), "app.exe")
	if err := runGo(".", "build", "-o", app, "./cmd"); err != nil {
		t.Fatalf("build the app: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, app)
	allowInterrupt(cmd)
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	for lines := bufio.NewScanner(output); lines.Scan(); {
		logs.WriteString(lines.Text() + "\n")
		var entry struct{ Addr string }
		if _ = json.Unmarshal(lines.Bytes(), &entry); entry.Addr == "" {
			continue
		}
		if response, err := http.Get("http://" + entry.Addr + "/health/ready"); err != nil {
			t.Errorf("call the app: %v", err)
		} else if response.Body.Close(); response.StatusCode != http.StatusOK {
			t.Errorf("GET /health/ready = %s", response.Status)
		}
		if err := interrupt(cmd); err != nil {
			t.Fatalf("interrupt the app: %v", err)
		}
	}
	if err := cmd.Wait(); err != nil || !strings.Contains(logs.String(), "http server stopped gracefully") {
		t.Errorf("the app didn't stop as it should: %v\n%s", err, logs.String())
	}
}

func writeNativeRouteTest(t *testing.T, dir, userImport, router string) {
	t.Helper()
	data := struct{ UserImport, Router string }{userImport, router}
	writeTemplateFixture(t, filepath.Join(dir, "native_routes_test.go"), nativeRoutesTestTmpl, data)
}

const nativeRoutesTestTmpl = `package application_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	user "{{ .UserImport }}"
	"github.com/44labshq/orda"
	ordarouter "github.com/44labshq/orda/adapters/{{ .Router }}"
	{{- if eq .Router "gin" }}
	"github.com/gin-gonic/gin"
	{{- else }}
	"github.com/go-chi/chi/v5"
	{{- end }}
)

func TestNativeUserRoute(t *testing.T) {
	deps := &orda.Deps{Services: orda.NewServiceRegistry()}
	module := user.New()
	if err := module.Register(deps); err != nil { t.Fatal(err) }
	t.Cleanup(func() { if err := module.Close(); err != nil { t.Error(err) } })
	if err := module.Init(t.Context(), deps); err != nil { t.Fatal(err) }
	service, err := orda.GetService[user.Service](deps.Services)
	if err != nil { t.Fatal(err) }
	entity := &user.User{}
	if err := service.Create(t.Context(), entity); err != nil { t.Fatal(err) }
	{{- if eq .Router "gin" }}
	gin.SetMode(gin.TestMode)
	adapter := ordarouter.NewAdapter(gin.New())
	{{- else }}
	adapter := ordarouter.NewAdapter(chi.NewRouter())
	{{- end }}
	if err := adapter.RegisterModules([]orda.Module{module}); err != nil { t.Fatal(err) }
	recorder := httptest.NewRecorder()
	adapter.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/user/"+entity.ID, nil))
	if recorder.Code != http.StatusOK { t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body) }
	var got user.User
	if err := json.NewDecoder(recorder.Body).Decode(&got); err != nil { t.Fatal(err) }
	if got.ID != entity.ID { t.Fatalf("ID = %q, want %q", got.ID, entity.ID) }
}
`

func TestRelativeReplacementPath(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "apps", "todo")

	tests := []struct{ name, target, want string }{
		{name: "sibling", target: filepath.Join(root, "apps", "orda"), want: "../orda"},
		{name: "child", target: filepath.Join(project, "local", "orda"), want: "./local/orda"},
		{name: "same directory", target: project, want: "."},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests, struct{ name, target, want string }{"another drive", `Z:\src\orda`, "Z:/src/orda"})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := relativeReplacementPath(project, tt.target)
			if err != nil {
				t.Fatalf("relativeReplacementPath() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("relativeReplacementPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGeneratedAlternativeModuleTransportsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)

	for _, transport := range []string{ModuleTransportNone, ModuleTransportGRPC} {
		t.Run(transport, func(t *testing.T) {
			if transport == ModuleTransportGRPC {
				if err := checkProtoTools(); err != nil {
					t.Skip(err)
				}
			}

			workspace := t.TempDir()
			t.Chdir(workspace)
			project := transport + "-app"
			modulePath := "example.com/" + project
			if err := NewProject(io.Discard, project, modulePath, routerChi, root); err != nil {
				t.Fatalf("NewProject() error = %v", err)
			}

			t.Chdir(filepath.Join(workspace, project))
			if err := NewModule(io.Discard, "user", modulePath, ModuleConfig{Transport: transport}); err != nil {
				t.Fatalf("NewModule() error = %v", err)
			}
			if err := runGo(".", "mod", "tidy"); err != nil {
				t.Fatalf("tidy generated %s module dependencies: %v", transport, err)
			}
			if err := runGo(".", "test", "./..."); err != nil {
				t.Fatalf("generated %s module does not compile: %v", transport, err)
			}
		})
	}
}

func TestNewProjectRejectsUnsafeInputBeforeCreatingFiles(t *testing.T) {
	workspace := t.TempDir()
	t.Chdir(workspace)

	if err := NewProject(io.Discard, "../escape", "example.com/app", routerChi, ""); err == nil {
		t.Fatal("NewProject() error = nil, want invalid project name error")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(workspace), "escape")); !os.IsNotExist(err) {
		t.Fatalf("unsafe project path was created; stat error = %v", err)
	}

	if err := NewProject(io.Discard, "todo", "example.com/app\nreplace evil.invalid => /tmp", routerChi, ""); err == nil {
		t.Fatal("NewProject() error = nil, want invalid module path error")
	}
	if _, err := os.Lstat("todo"); !os.IsNotExist(err) {
		t.Fatalf("project was created for invalid module path; stat error = %v", err)
	}
}

// A local orda has to have every module that go.mod's replace directives name.
func TestLocalOrdaNeedsItsModules(t *testing.T) {
	startProject(t, "user")
	for _, tt := range []struct{ missing, add string }{
		{"local orda path", "go.mod"},
		{"local gRPC transport path", "transport/grpc/go.mod"},
		{"local chi adapter path", "adapters/chi/go.mod"},
	} {
		err := NewProject(io.Discard, "todo", "example.com/todo", routerChi, "orda")
		if err == nil || !strings.Contains(err.Error(), tt.missing) {
			t.Errorf("NewProject() error = %v, want %q", err, tt.missing)
		}
		err = DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user", Output: "todo", Port: ":8081", Transport: "http", Router: routerChi, LocalOrda: "orda"})
		if err == nil || !strings.Contains(err.Error(), tt.missing) {
			t.Errorf("DecoupleModule() error = %v, want %q", err, tt.missing)
		}
		if _, err := os.Lstat("todo"); !os.IsNotExist(err) {
			t.Fatalf("project was created without a local orda; stat error = %v", err)
		}
		writeFixture(t, filepath.Join("orda", filepath.FromSlash(tt.add)), "")
	}
	if err := checkLocalOrda("orda", routerChi); err != nil {
		t.Errorf("checkLocalOrda() = %v, want nil for a complete checkout", err)
	}
}

func TestNewProjectRollsBackFailedGeneration(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())

	err := NewProject(io.Discard, "todo", "example.com/todo", routerChi, "")
	if err == nil || !strings.Contains(err.Error(), "initialize go module") {
		t.Fatalf("NewProject() error = %v, want go mod initialization error", err)
	}
	if _, statErr := os.Lstat("todo"); !os.IsNotExist(statErr) {
		t.Fatalf("incomplete project was not removed; stat error = %v", statErr)
	}
}

func frameworkRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not determine generator test path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
}

func assertPortableLocalReplacements(t *testing.T, projectDir, router, ordaPath string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(projectDir, "go.mod"))
	if err != nil {
		t.Fatalf("ReadFile(go.mod) error = %v", err)
	}
	goMod := string(content)
	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	// Windows has no relative path between two drives.
	sameDrive := filepath.VolumeName(absProjectDir) == filepath.VolumeName(ordaPath)

	relOrdaPath, err := relativeReplacementPath(projectDir, ordaPath)
	if err != nil {
		t.Fatalf("relativeReplacementPath(orda) error = %v", err)
	}
	if sameDrive && filepath.IsAbs(filepath.FromSlash(relOrdaPath)) {
		t.Fatalf("orda replacement path is absolute: %q", relOrdaPath)
	}
	wantOrda := "replace github.com/44labshq/orda => " + relOrdaPath
	if !strings.Contains(goMod, wantOrda) {
		t.Fatalf("go.mod missing relative orda replacement %q:\n%s", wantOrda, goMod)
	}

	relGRPCPath, err := relativeReplacementPath(projectDir, filepath.Join(ordaPath, "transport", "grpc"))
	if err != nil {
		t.Fatalf("relativeReplacementPath(gRPC transport) error = %v", err)
	}
	wantGRPC := "replace github.com/44labshq/orda/transport/grpc => " + relGRPCPath
	if !strings.Contains(goMod, wantGRPC) {
		t.Fatalf("go.mod missing relative gRPC transport replacement %q:\n%s", wantGRPC, goMod)
	}

	if router == "" {
		return
	}
	relAdapterPath, err := relativeReplacementPath(projectDir, filepath.Join(ordaPath, "adapters", router))
	if err != nil {
		t.Fatalf("relativeReplacementPath(adapter) error = %v", err)
	}
	if sameDrive && filepath.IsAbs(filepath.FromSlash(relAdapterPath)) {
		t.Fatalf("adapter replacement path is absolute: %q", relAdapterPath)
	}
	wantAdapter := "replace github.com/44labshq/orda/adapters/" + router + " => " + relAdapterPath
	if !strings.Contains(goMod, wantAdapter) {
		t.Fatalf("go.mod missing relative adapter replacement %q:\n%s", wantAdapter, goMod)
	}
}
