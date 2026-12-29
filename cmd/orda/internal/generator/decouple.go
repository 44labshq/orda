package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/module"
)

// DecoupleConfig says what orda dec generates.
type DecoupleConfig struct {
	ModulePath string // the new service's Go module path
	Output     string // its directory; empty means microservices/<name>
	Port       string // its listen address
	Transport  string // http or grpc
	Router     string // chi or gin, for HTTP; empty reads .orda.json
	LocalOrda  string // a local orda checkout to build against, if any
}

// Check reports what DecoupleModule would refuse, apart from the module path,
// so that the CLI can say so before it asks for one.
func (cfg DecoupleConfig) Check(name string) error {
	return (&decoupledProject{DecoupleConfig: cfg}).resolve(name)
}

// DecoupleModule generates a standalone project for the module name of the
// project at modPath. It works out every Go file before it writes any, and
// prints to w what it did and what's left to do.
func DecoupleModule(w io.Writer, name, modPath string, cfg DecoupleConfig) error {
	p := &decoupledProject{DecoupleConfig: cfg, source: modPath, packages: map[string]*sharedPackage{}}
	if err := p.resolve(name); err != nil {
		return err
	}
	if p.ModulePath == "" {
		return errors.New("the new service's module path is required: pass --module")
	}
	if err := validateModulePath(p.ModulePath); err != nil {
		return err
	}
	if err := p.plan(); err != nil {
		return err
	}
	if err := p.write(w); err != nil {
		return err
	}
	p.report(w)
	return nil
}

// decoupledProject is the project that orda dec makes of a module. Its files'
// paths are relative to Output.
type decoupledProject struct {
	DecoupleConfig
	source   string // the module path of the project that has the module
	module   names
	deps     []string                  // the directories of the modules it imports
	packages map[string]*sharedPackage // by directory, those that orda has read

	copied    []*projectFile // the Go files of the module and the shared packages
	assets    []string       // the paths of their other files
	shared    []string       // the directories of the shared packages that come along
	protos    []*projectFile // the proto files of what's copied, and those that they import
	standIns  []standIn      // for the modules in deps
	warnings  []string       // about what stays in the source project
	generated []*projectFile // cmd/main.go and the modules file
	goMod     *projectFile
}

// resolve finds the module that name refers to, and fills in the router and
// the output directory. It refuses what orda can't decouple.
func (p *decoupledProject) resolve(name string) (err error) {
	if p.Transport != ModuleTransportHTTP && p.Transport != ModuleTransportGRPC {
		return fmt.Errorf("unsupported transport %q: use http or grpc", p.Transport)
	}
	if err := validatePort(p.Port); err != nil {
		return err
	}
	if p.Transport == ModuleTransportGRPC {
		p.Router = "" // it has none
	} else if p.Router, err = ResolveRouter(".", p.Router); err != nil {
		return err
	}
	if p.LocalOrda != "" {
		if err := checkLocalOrda(p.LocalOrda, p.Router); err != nil {
			return err
		}
	}

	m, err := existingModule(name)
	if err != nil {
		return err
	}
	if err := checkServable(m, name, p.Transport, p.Router); err != nil {
		return err
	}
	p.module = m.names
	if p.Output == "" {
		p.Output = filepath.Join("microservices", m.Kebab)
	}
	return validateOutputPath(p.Output, moduleDir(m.Dir))
}

// plan works out the project's Go files and proto files in memory. The module
// and the shared packages that it uses keep their directories. Each module
// that it imports becomes a stand-in, which keeps that module's contract and
// calls its service remotely.
func (p *decoupledProject) plan() error {
	files, assets, err := readTree(moduleDir(p.module.Dir), true)
	if err != nil {
		return err
	}
	p.copied, p.assets = files, assets
	if p.deps, err = detectDeps(files, p.source, p.module.Dir); err != nil {
		return err
	}
	p.makeStandIns()
	p.copyShared(files)
	for _, s := range p.standIns {
		p.copyShared(s.files)
	}
	for _, s := range p.standIns {
		for i, file := range s.files {
			if s.files[i], err = p.moveImports(file); err != nil {
				return err
			}
		}
	}
	for i, file := range p.copied {
		if p.copied[i], err = p.moveImports(file); err != nil {
			return err
		}
	}
	if p.protos, err = p.copyProtos(); err != nil {
		return fmt.Errorf("find the module's proto files: %w", err)
	}
	// A package in proto/ has its proto files beside its Go code.
	p.assets = slices.DeleteFunc(p.assets, func(path string) bool {
		return slices.ContainsFunc(p.protos, func(proto *projectFile) bool { return proto.path == path })
	})
	if p.goMod, err = decoupledGoMod(p.Output, p.ModulePath); err != nil {
		return err
	}

	// The project starts with the files of orda new: the same cmd/main.go, and
	// a modules file that lists the module and its stand-ins.
	main, err := render(filepath.Join("cmd", "main.go"), projectMainTmpl, projectData{
		ModulePath: p.ModulePath,
		Router:     p.Router,
		Transport:  p.Transport,
		Port:       p.Port,
		Decoupled:  true,
	})
	if err != nil {
		return err
	}
	listed := []names{p.module}
	for _, s := range p.standIns {
		listed = append(listed, s.names)
	}
	modules := &projectFile{path: modulesFile, content: []byte(modulesFileContent)}
	for _, n := range listed {
		modules.content, err = addToModulesFile(modules.content, moduleImportPath(p.ModulePath, n.Dir), n.Package)
		if err != nil {
			return fmt.Errorf("list %s in %s: %w", n.Dir, modulesFile, err)
		}
	}
	p.generated = []*projectFile{main, modules}
	return nil
}

// write creates the project, or nothing if a step fails.
func (p *decoupledProject) write(w io.Writer) (err error) {
	if err := createGeneratedDir(p.Output); err != nil {
		return err
	}
	defer cleanupGeneratedDir(p.Output, &err)

	for _, file := range p.copied {
		if err := file.write(p.Output); err != nil {
			return err
		}
	}
	for _, path := range p.assets {
		if err := copyFile(path, p.Output); err != nil {
			return err
		}
	}
	dir := moduleDir(p.module.Dir)
	fmt.Fprintf(w, "  copy   %s → %s\n", dir, filepath.Join(p.Output, dir))
	for _, dir := range p.shared {
		fmt.Fprintf(w, "  copy   %s\n", filepath.FromSlash(dir))
	}
	for _, proto := range p.protos {
		if err := proto.write(p.Output); err != nil {
			return err
		}
		fmt.Fprintf(w, "  copy   %s\n", proto.path)
	}
	for _, warning := range p.warnings {
		fmt.Fprintf(w, "  warn   %s\n", warning)
	}
	for _, s := range p.standIns {
		if err := createFiles(w, p.Output, s.files...); err != nil {
			return err
		}
	}
	if err := createFiles(w, p.Output, p.generated...); err != nil {
		return err
	}
	if err := writeDevelopmentFiles(w, p.Output); err != nil {
		return err
	}
	if p.Router != "" {
		if err := writeRouterMetadata(p.Output, p.Router); err != nil {
			return err
		}
	}
	if err := createFiles(w, p.Output, p.goMod); err != nil {
		return err
	}
	if err := copyFile("go.sum", p.Output); err == nil {
		fmt.Fprintf(w, "  copy   go.sum\n")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := requireOrda(w, p.Output, p.Router, p.LocalOrda); err != nil {
		return err
	}
	return writeDockerFiles(w, p.Output, strings.TrimPrefix(p.Port, ":"))
}

// report prints the lines that won't compile yet, and the steps that are
// left.
func (p *decoupledProject) report(w io.Writer) {
	fmt.Fprintf(w, "\nModule %q scaffolded → %s\n\n", p.module.Kebab, p.Output)
	imports, missing := p.sourceImports(), p.missingUses()
	if len(imports) > 0 {
		fmt.Fprintln(w, "  warn   copied Go files still import source-project packages:")
		p.printLines(w, imports)
		fmt.Fprintln(w, "         These imports were not migrated. Wire shared dependencies or remote clients explicitly.")
		fmt.Fprintln(w, "         A replace directive does not bypass Go's internal-package visibility rules.")
		fmt.Fprintln(w)
	}
	if len(missing) > 0 {
		fmt.Fprintln(w, "  warn   copied Go files use what the stand-ins don't declare:")
		p.printLines(w, missing)
		fmt.Fprintln(w, "         A stand-in copies only Service and the exported errors, with what they use.")
		fmt.Fprintln(w)
	}

	// Nobody notices a missing login check, so that comes first.
	steps := []string{"Copy what this project's cmd/main.go sets up, such as authentication middleware, TLS and limits: the new service starts without it."}
	for _, s := range p.standIns {
		steps = append(steps, fmt.Sprintf(
			"Write the calls to the %s service in %s, and set %s to its address.",
			s.display, filepath.Join(p.Output, s.clientFile()), s.envVar,
		))
	}
	if lines := p.setupLines(); len(lines) > 0 {
		steps = append(steps, fmt.Sprintf(
			"Set up the copied packages in %s, as this project does in these lines:\n       %s",
			filepath.Join(p.Output, "cmd", "main.go"), strings.Join(lines, "\n       "),
		))
	}
	if len(imports) > 0 {
		steps = append(steps, "Resolve the source-project imports listed above and wire application services.")
	}
	if len(missing) > 0 {
		steps = append(steps, "Add what the lines listed above use to the stand-ins, or change those lines.")
	}
	// The PowerShell that comes with Windows doesn't know &&.
	build := []string{"Build it:", "cd " + p.Output, "go mod tidy", "go build ./..."}
	if inWorkspace() {
		build = slices.Insert(build, 1, "go work use "+p.Output)
	}
	steps = append(steps, strings.Join(build, "\n       "))
	fmt.Fprintf(w, "Next steps:\n\n")
	for i, step := range steps {
		fmt.Fprintf(w, "  %d. %s\n", i+1, step)
	}
	fmt.Fprintf(w, "\n  Run standalone:  orda dev\n")
	fmt.Fprintf(w, "  Build image:     docker build -t %s-service .\n\n", p.module.Kebab)
}

// brokenLine is a line of the project that won't compile yet, because of what
// it imports or uses.
type brokenLine struct {
	file string
	line int
	name string // an import path, or a use, such as user.NewMemoryRepository
}

func (p *decoupledProject) printLines(w io.Writer, lines []brokenLine) {
	for _, l := range lines {
		fmt.Fprintf(w, "         %s:%d: %s\n", filepath.Join(p.Output, l.file), l.line, l.name)
	}
}

// sourceImports finds the imports of packages that only the source project
// has, in the copied files, tests and files for other platforms included, and
// in the stand-ins, whose contract can use any package.
func (p *decoupledProject) sourceImports() []brokenLine {
	files := p.copied
	for _, s := range p.standIns {
		files = slices.Concat(files, s.files)
	}
	var found []brokenLine
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			path := importedPath(spec)
			// The project's own module path can be inside the source's.
			dir, ok := packageDir(path, p.ModulePath)
			if underPath(path, p.source) && !(ok && p.has(dir)) {
				found = append(found, brokenLine{file: file.path, line: file.line(spec.Pos()), name: path})
			}
		}
	}
	return found
}

// missingUses finds the uses, in the copied files, of what a stand-in doesn't
// declare.
func (p *decoupledProject) missingUses() []brokenLine {
	var found []brokenLine
	for _, file := range p.copied {
		imported := map[string]standIn{} // by the name that the file uses
		for _, spec := range file.syntax.Imports {
			for _, s := range p.standIns {
				if importedPath(spec) != moduleImportPath(p.ModulePath, s.Dir) {
					continue
				}
				if spec.Name != nil {
					imported[spec.Name.Name] = s
				} else {
					imported[s.Package] = s
				}
			}
		}
		for qualifier, selector := range file.qualified() {
			if s, ok := imported[qualifier.Name]; ok && !declares(s.files, selector.Sel.Name) {
				found = append(found, brokenLine{
					file: file.path,
					line: file.line(selector.Pos()),
					name: qualifier.Name + "." + selector.Sel.Name,
				})
			}
		}
	}
	return found
}

// has reports whether the new project has the source project's package in dir:
// a copy of it, or a stand-in.
func (p *decoupledProject) has(dir string) bool {
	return p.copies(dir) || slices.ContainsFunc(p.standIns, func(s standIn) bool { return dir == modulesDir+s.Dir })
}

// copies reports whether the new project gets a copy of the source project's
// package in dir: one of the module's own packages, or a shared one.
func (p *decoupledProject) copies(dir string) bool {
	return underPath(dir, modulesDir+p.module.Dir) || slices.Contains(p.shared, dir)
}

// moveImports returns file with each import of a package that the new project
// has too changed to that project's module path. The others stay.
func (p *decoupledProject) moveImports(file *projectFile) (*projectFile, error) {
	changed := false
	for _, spec := range file.syntax.Imports {
		if dir, ok := packageDir(importedPath(spec), p.source); ok && p.has(dir) {
			spec.Path.Value = strconv.Quote(p.ModulePath + "/" + dir)
			changed = true
		}
	}
	if !changed {
		return file, nil
	}
	var content bytes.Buffer
	if err := format.Node(&content, file.fset, file.syntax); err != nil {
		return nil, fmt.Errorf("format rewritten file %s: %w", file.path, err)
	}
	// Formatting sorts the imports, so their lines can change.
	moved, err := parseGo(file.path, content.Bytes())
	if err != nil {
		return nil, fmt.Errorf("parse rewritten file: %w", err)
	}
	moved.mode = file.mode
	return moved, nil
}

// checkServable refuses a module that a project of its own couldn't serve
// over transport. Its package needs the method that takes the router or the
// server, on any type, since Module can get it from a handler that it
// embeds. And its New has to be one that the project's modules file can call.
func checkServable(m *moduleSource, input, transport, router string) error {
	method := registerMethod(transport)
	served, created := false, false
	for file, function := range m.functions() {
		signature := function.Type
		switch {
		case function.Recv != nil && function.Name.Name == method:
			served = served || takesTransport(file, signature, transport, router)
		case function.Recv == nil && function.Name.Name == "New":
			created = signature.Params.NumFields() == 0 && signature.Results.NumFields() == 1
		}
	}
	if !served {
		contract := "orda" + router + ".Module"
		if transport == ModuleTransportGRPC {
			contract = "ordagrpc.Module"
		}
		return fmt.Errorf("module %q does not implement %s: add %s before decoupling with --transport %s", input, contract, method, transport)
	}
	if !created {
		return fmt.Errorf("module %q needs a New function that takes no arguments and returns only the module, because the new project calls %s.New()", input, m.Package)
	}
	return nil
}

// takesTransport reports whether a method in file takes what transport
// passes to a module: a chi.Router, a gin.IRouter or a *grpc.Server.
func takesTransport(file *projectFile, method *ast.FuncType, transport, router string) bool {
	if method.Params.NumFields() != 1 || method.Results.NumFields() != 0 {
		return false
	}
	parameter := method.Params.List[0].Type
	path, name := "github.com/go-chi/chi/v5", "Router"
	switch {
	case transport == ModuleTransportGRPC:
		pointer, ok := parameter.(*ast.StarExpr)
		if !ok {
			return false
		}
		parameter = pointer.X
		path, name = "google.golang.org/grpc", "Server"
	case router == routerGin:
		path, name = "github.com/gin-gonic/gin", "IRouter"
	}
	return file.refersTo(parameter, path, name)
}

// detectDeps returns the modules whose package one of files imports, such as
// user for <modPath>/internal/modules/user. The files are those of the module
// in internal/modules/<own>. An import of only a module's subpackages, such
// as user/pb, doesn't make it one: those are shared packages.
func detectDeps(files []*projectFile, modPath, own string) ([]string, error) {
	var deps []string
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			path := importedPath(spec)
			dep, ok := strings.CutPrefix(path, moduleImportPath(modPath, ""))
			if !ok {
				continue
			}
			if err := module.CheckImportPath(path); err != nil {
				return nil, fmt.Errorf("invalid import %q in %s: %w", path, file.path, err)
			}
			if dep != own && !strings.Contains(dep, "/") {
				deps = append(deps, dep)
			}
		}
	}
	slices.Sort(deps)
	return slices.Compact(deps), nil
}

// copyProtos returns the proto files under proto/ that orda gen proto needs to
// regenerate code in the new project. They are the ones whose go_package is a
// package that the project gets a copy of, with that moved to the new module
// path, and those that they import, as they are. A project without proto/ has
// none.
func (p *decoupledProject) copyProtos() ([]*projectFile, error) {
	protos, err := readProtos()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var copied []*projectFile
	byImport := map[string]*projectFile{} // by the path that others import
	for _, proto := range protos {
		byImport[strings.TrimPrefix(filepath.ToSlash(proto.path), "proto/")] = proto
		dir, ok := packageDir(goPackagePath(proto.content), p.source)
		if !ok || !p.copies(dir) {
			continue
		}
		at := goPackagePattern.FindSubmatchIndex(proto.content)
		proto.content = slices.Concat(proto.content[:at[2]], []byte(p.ModulePath+"/"+dir), proto.content[at[3]:])
		copied = append(copied, proto)
	}
	for i := 0; i < len(copied); i++ {
		for _, match := range protoImportPattern.FindAllSubmatch(copied[i].content, -1) {
			imported, ok := byImport[string(match[1])]
			if ok && !slices.Contains(copied, imported) {
				copied = append(copied, imported)
			}
		}
	}
	return copied, nil
}
