package generator

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// DefaultRouter is used when orda new is called without --router.
	DefaultRouter = "chi"

	routerChi = "chi"
	routerGin = "gin"
)

type projectData struct {
	ModulePath string
	Router     string // chi or gin, for the HTTP transport
	Transport  string // http or grpc
	Port       string // the listen address, e.g. ":8080"
	Decoupled  bool   // whether it's a module of another project
}

// CheckNewProject reports what NewProject would refuse, apart from the module
// path, so that the CLI can say so before it asks for one.
func CheckNewProject(name, router, localOrdaPath string) error {
	if err := validateProjectName(name); err != nil {
		return err
	}
	if err := validateRouter(router); err != nil {
		return err
	}
	if localOrdaPath != "" {
		if err := checkLocalOrda(localOrdaPath, router); err != nil {
			return err
		}
	}
	return checkAbsent(name, fmt.Errorf("%s already exists", name))
}

// NewProject scaffolds a runnable project using the selected router adapter.
// If localOrdaPath is non-empty, replace directives point to the local
// framework and adapter modules.
func NewProject(w io.Writer, name, modulePath, router, localOrdaPath string) (err error) {
	if err := CheckNewProject(name, router, localOrdaPath); err != nil {
		return err
	}
	if err := validateModulePath(modulePath); err != nil {
		return err
	}
	const port = "8080"
	main, err := render(filepath.Join("cmd", "main.go"), projectMainTmpl, projectData{
		ModulePath: modulePath,
		Router:     router,
		Transport:  ModuleTransportHTTP,
		Port:       ":" + port,
	})
	if err != nil {
		return err
	}
	modules := &projectFile{path: modulesFile, content: []byte(modulesFileContent)}

	if err := createGeneratedDir(name); err != nil {
		return err
	}
	defer cleanupGeneratedDir(name, &err)
	if err := createFiles(w, name, main, modules); err != nil {
		return err
	}
	if err := writeDevelopmentFiles(w, name); err != nil {
		return err
	}
	if err := writeRouterMetadata(name, router); err != nil {
		return err
	}
	fmt.Fprintf(w, "  init   go mod\n")
	if err := runGo(name, "mod", "init", modulePath); err != nil {
		return fmt.Errorf("initialize go module: %w", err)
	}
	if err := requireOrda(w, name, router, localOrdaPath); err != nil {
		return err
	}
	fmt.Fprintf(w, "  tidy   go mod\n")
	if err := runGo(name, "mod", "tidy"); err != nil {
		return fmt.Errorf("tidy go module: %w", err)
	}
	if err := writeDockerFiles(w, name, port); err != nil {
		return err
	}

	fmt.Fprintf(w, "\nProject %q created successfully!\n", name)
	fmt.Fprintf(w, "\n")
	if inWorkspace() {
		fmt.Fprintf(w, "  go work use %s\n", name)
	}
	fmt.Fprintf(w, "  cd %s\n  orda gen module <name>\n  orda gen service <name>\n  orda dev\n\n", name)

	return nil
}

func validateRouter(router string) error {
	switch router {
	case routerChi, routerGin:
		return nil
	default:
		return fmt.Errorf("unsupported router %q: use chi or gin", router)
	}
}

// requireOrda makes the project in dir require orda and the module that serves
// it: the router's adapter, or the gRPC transport when router is empty. They
// come from the checkout at localOrdaPath if there is one, and otherwise have
// the CLI's own version.
func requireOrda(w io.Writer, dir, router, localOrdaPath string) error {
	if localOrdaPath != "" {
		return addLocalReplacements(w, dir, router, localOrdaPath)
	}
	server := grpcTransportModule
	if router != "" {
		server = adapterModule(router)
	}
	return pinOrdaModules(w, dir, ordaImportPath, server)
}

func addLocalReplacements(w io.Writer, projectDir, router, localOrdaPath string) error {
	args := []string{"mod", "edit", "-require=" + ordaImportPath + "@v0.0.0"}
	// A gRPC module added later builds against the local transport too.
	modules := []string{ordaImportPath, grpcTransportModule}
	if router != "" {
		args = append(args, "-require="+adapterModule(router)+"@v0.0.0")
		modules = append(modules, adapterModule(router))
	}
	for _, module := range modules {
		dir := filepath.Join(localOrdaPath, strings.TrimPrefix(module, ordaImportPath))
		path, err := relativeReplacementPath(projectDir, dir)
		if err != nil {
			return fmt.Errorf("locate %s from %s: %w", dir, projectDir, err)
		}
		args = append(args, "-replace="+module+"="+path)
	}
	fmt.Fprintf(w, "  edit   go mod (local replacements)\n")
	if err := runGo(projectDir, args...); err != nil {
		return fmt.Errorf("add local module replacements: %w", err)
	}
	return nil
}

// relativeReplacementPath returns the path to target for a replace directive in
// projectDir's go.mod. It's relative, so that both can move together, unless
// they're on different drives of a Windows computer.
func relativeReplacementPath(projectDir, target string) (string, error) {
	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(absProjectDir, absTarget)
	if err != nil {
		return filepath.ToSlash(absTarget), nil
	}
	separator := string(filepath.Separator)
	if relative != "." && relative != ".." &&
		!strings.HasPrefix(relative, "."+separator) &&
		!strings.HasPrefix(relative, ".."+separator) {
		relative = "." + separator + relative
	}
	return filepath.ToSlash(relative), nil
}

// checkLocalOrda reports an error unless the checkout at localOrdaPath has the
// modules that addLocalReplacements points to.
func checkLocalOrda(localOrdaPath, router string) error {
	root, err := filepath.Abs(localOrdaPath)
	if err != nil {
		return fmt.Errorf("resolve local orda path: %w", err)
	}
	if err := checkLocalModule(root, "orda"); err != nil {
		return err
	}
	if err := checkLocalModule(filepath.Join(root, "transport", "grpc"), "gRPC transport"); err != nil {
		return err
	}
	if router == "" {
		return nil
	}
	return checkLocalModule(filepath.Join(root, "adapters", router), router+" adapter")
}

// checkLocalModule reports an error unless dir holds a go.mod, naming the
// module as what.
func checkLocalModule(dir, what string) error {
	info, err := os.Lstat(filepath.Join(dir, "go.mod"))
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("go.mod is not a regular file")
	}
	if err != nil {
		return fmt.Errorf("local %s path %q does not contain go.mod: %w", what, dir, err)
	}
	return nil
}

func runGo(dir string, args ...string) error {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// projectMainTmpl is the cmd/main.go that orda new writes, and orda dec too,
// for an HTTP or a gRPC service. It registers the modules that
// internal/modules lists.
var projectMainTmpl = `package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/44labshq/orda"
{{- if eq .Transport "grpc" }}
	ordagrpc "github.com/44labshq/orda/transport/grpc"
{{- else if eq .Router "chi" }}
	ordarouter "github.com/44labshq/orda/adapters/chi"
	ordahttp "github.com/44labshq/orda/transport/http"
	"github.com/go-chi/chi/v5"
{{- else }}
	ordarouter "github.com/44labshq/orda/adapters/gin"
	ordahttp "github.com/44labshq/orda/transport/http"
	"github.com/gin-gonic/gin"
{{- end }}

	"{{ .ModulePath }}/internal/modules"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

{{- if eq .Router "chi" }}
	router := chi.NewRouter()
{{- else if eq .Router "gin" }}
	// Gin starts in debug mode, which prints a warning and every route.
	// Set GIN_MODE=debug to get that back.
	if os.Getenv(gin.EnvGinMode) == "" {
		gin.SetMode(gin.ReleaseMode)
	}
	router := gin.New()
{{- end }}
{{- if .Decoupled }}

	// This service has no authentication yet. Add what the original project's
	// cmd/main.go sets up, such as middleware, TLS and limits.
{{- end }}
{{- if eq .Transport "grpc" }}
	grpcTransport := ordagrpc.New(ordagrpc.Config{
		Addr: "{{ .Port }}",
	})
	app := orda.New(orda.Config{
		Transports: []orda.Transport{grpcTransport},
	})
{{- else }}
	httpTransport := ordahttp.New(ordarouter.NewAdapter(router), ordahttp.Config{
		Addr: "{{ .Port }}",
	})
	app := orda.New(orda.Config{
		Transports: []orda.Transport{httpTransport},
	})
{{- end }}

	// orda gen module adds each new module to modules.All.
	if err := app.RegisterModules(modules.All()...); err != nil {
		log.Fatal(err)
	}

	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
}
`
