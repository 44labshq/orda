package generator

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"os"
	"slices"
)

// AddTransport adds a transport to a module that exists: an HTTP handler for
// the project's router, or a proto file, its Go code and a gRPC handler. It
// checks the new files together with the module's own before it writes any,
// and prints what it did to w.
func AddTransport(w io.Writer, name, modPath string, config ModuleConfig) (err error) {
	var router string
	switch config.Transport {
	case ModuleTransportHTTP:
		if router, err = ResolveRouter(".", config.Router); err != nil {
			return err
		}
	case ModuleTransportGRPC:
	default:
		return fmt.Errorf("unsupported transport %q: use http or grpc", config.Transport)
	}
	m, err := existingModule(name)
	if err != nil {
		return err
	}
	if err := cmp.Or(checkTransportAbsent(m, config.Transport), checkTransportNeeds(m, config.Transport)); err != nil {
		return err
	}
	if config.Transport == ModuleTransportGRPC {
		if err := checkProtoTools(); err != nil {
			return err
		}
	}

	data := templateData{names: m.names, ModulePath: modPath}
	handler, err := renderHandler(m, transportTemplate(config.Transport, router), data)
	if err != nil {
		return fmt.Errorf("can't add %s to module %q: %w", transportLabel(config.Transport), m.Kebab, err)
	}
	var proto *projectFile
	if config.Transport == ModuleTransportGRPC {
		if proto, err = renderProto(data); err != nil {
			return err
		}
	}

	if err := createFiles(w, "", handler); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(handler.path))
		}
	}()
	if config.Transport == ModuleTransportGRPC {
		if err := writeProto(w, proto, modPath); err != nil {
			return err
		}
		requireGRPCTransport(w)
		fmt.Fprintf(w, "\nModule %q now serves gRPC as %s.v1.%sService\n", m.Kebab, m.Package, m.Pascal)
		printGRPCSteps(w)
		return nil
	}
	fmt.Fprintf(w, "\nModule %q now serves HTTP at /%s\n\n", m.Kebab, m.Kebab)
	return nil
}

// printGRPCSteps says what's left to do once a module serves gRPC.
func printGRPCSteps(w io.Writer) {
	fmt.Fprintf(w, "Ensure cmd/main.go configures a %s transport.\n", grpcTransportModule)
	fmt.Fprintf(w, "Run 'go mod tidy' to add the generated gRPC dependencies.\n\n")
}

// renderHandler renders the file that serves m over a transport. It refuses
// one that exists, and one that declares a name the module's own files, or
// their tests, declare already.
func renderHandler(m *moduleSource, template fileTemplate, data templateData) (*projectFile, error) {
	handler, err := render(modulePrefix(m.names)+template.suffix, template.tmpl, data)
	if err != nil {
		return nil, err
	}
	if err := checkAbsent(handler.path, fmt.Errorf("%s already exists", handler.path)); err != nil {
		return nil, err
	}
	tests, err := readGoDir(moduleDir(m.Dir), true)
	if err != nil {
		return nil, err
	}
	return handler, checkGenerated(slices.Concat(m.files, tests, []*projectFile{handler}))
}

func transportLabel(transport string) string {
	if transport == ModuleTransportGRPC {
		return "gRPC"
	}
	return "HTTP"
}

// registerMethod returns the name of the method that serves a module over
// transport.
func registerMethod(transport string) string {
	if transport == ModuleTransportGRPC {
		return "RegisterGRPC"
	}
	return "RegisterRoutes"
}

// transportFile returns the file that serves the module over transport, or
// nil if it doesn't. Any type of its package may declare the method, since
// Module can get it from a handler that it embeds.
func (m *moduleSource) transportFile(transport string) *projectFile {
	for file, function := range m.functions() {
		if function.Recv != nil && function.Name.Name == registerMethod(transport) {
			return file
		}
	}
	return nil
}

// checkTransportAbsent refuses a module that already has the transport.
func checkTransportAbsent(m *moduleSource, transport string) error {
	if file := m.transportFile(transport); file != nil {
		return fmt.Errorf("module %q already has %s: %s declares %s", m.Kebab, transportLabel(transport), file.path, registerMethod(transport))
	}
	return nil
}

// checkTransportNeeds refuses a module that lacks what a transport file
// uses, and says what to add: a Module struct with service and logger
// fields, a Service interface with Create and GetByID as orda gen module
// writes them, ErrNotFound, and an ID for gRPC. Everything else about the
// module is up to its author. A module made by orda v0.5 lacks the logger
// field.
func checkTransportNeeds(m *moduleSource, transport string) error {
	module, ok := m.types["Module"]
	var structure *ast.StructType
	if ok {
		structure, _ = module.spec.Type.(*ast.StructType)
	}
	if structure == nil {
		return fmt.Errorf("module %q declares no Module struct, which the new file adds methods to", m.Kebab)
	}
	for _, field := range []struct{ name, declaration, assignment string }{
		{"service", "service Service", "m.service = NewService(...)"},
		{"logger", "logger *slog.Logger", "m.logger = deps.Logger"},
	} {
		if fieldType(structure.Fields, field.name) == nil {
			return fmt.Errorf(
				"module %q has no %s field, which the new file uses: add %q to the Module struct in %s and set it in Register with %q, as orda gen module does",
				m.Kebab, field.name, field.declaration, module.file.path, field.assignment,
			)
		}
	}
	if logger := fieldType(structure.Fields, "logger"); !isLogger(module.file, logger) {
		return fmt.Errorf(
			"module %q has another logger than the new file uses: it's %s in %s, not *slog.Logger. Write this transport by hand",
			m.Kebab, types.ExprString(logger), module.file.path,
		)
	}

	if _, ok := m.interfaceNamed("Service"); !ok {
		return fmt.Errorf("module %q declares no Service interface, which the new file calls: add one with Create and GetByID, as orda gen module does", m.Kebab)
	}
	for _, call := range []struct{ method, signature string }{
		{"Create", "func(context.Context, *" + m.Pascal + ") error"},
		{"GetByID", "func(context.Context, string) (*" + m.Pascal + ", error)"},
	} {
		method, ok := m.serviceMethod(call.method)
		if !ok {
			return fmt.Errorf("module %q has no %s method in its Service interface in %s, which the new file calls", m.Kebab, call.method, m.types["Service"].file.path)
		}
		if signature := signatureText(method.typ); signature != call.signature {
			return fmt.Errorf(
				"module %q has another %s than the new file calls: it's %s in %s, not %s. Write this transport by hand",
				m.Kebab, call.method, signature, method.file.path, call.signature,
			)
		}
	}
	if entity, ok := m.types[m.Pascal]; ok && transport == ModuleTransportGRPC && !m.hasStringID(m.Pascal, 0) {
		return fmt.Errorf("module %q has no string field ID in %s in %s, which the new file uses", m.Kebab, m.Pascal, entity.file.path)
	}

	if decl, ok := m.decls["ErrNotFound"].decl.(*ast.GenDecl); !ok || decl.Tok != token.VAR {
		return fmt.Errorf("module %q has no variable ErrNotFound, which the new file checks for: add var ErrNotFound = errors.New(%q)", m.Kebab, m.Kebab+" not found")
	}
	return nil
}

// signatureText renders a method's signature without its parameters' names,
// such as func(context.Context, string) (*User, error).
func signatureText(signature *ast.FuncType) string {
	unnamed := func(fields *ast.FieldList) *ast.FieldList {
		list := &ast.FieldList{}
		for _, typ := range fieldTypes(fields) {
			list.List = append(list.List, &ast.Field{Type: typ})
		}
		return list
	}
	return types.ExprString(&ast.FuncType{Params: unnamed(signature.Params), Results: unnamed(signature.Results)})
}

// isLogger reports whether typ, in file, is the type of orda.Deps.Logger.
func isLogger(file *projectFile, typ ast.Expr) bool {
	if pointer, ok := typ.(*ast.StarExpr); ok {
		return file.refersTo(pointer.X, "log/slog", "Logger")
	}
	return file.refersTo(typ, ordaImportPath, "Logger")
}

// hasStringID reports whether the module's type called name is a struct with a
// string field ID, its own or that of a type it embeds. One that it embeds
// from another package may have the field.
func (m *moduleSource) hasStringID(name string, depth int) bool {
	decl, ok := m.types[name]
	if !ok {
		return true
	}
	structure, ok := decl.spec.Type.(*ast.StructType)
	if !ok || depth > 8 {
		return false
	}
	if id := fieldType(structure.Fields, "ID"); id != nil {
		return types.ExprString(id) == "string"
	}
	return slices.ContainsFunc(structure.Fields.List, func(field *ast.Field) bool {
		return len(field.Names) == 0 && m.hasStringID(typeName(field.Type), depth+1)
	})
}

// fieldType returns the type of the field called name, or nil if fields
// doesn't declare it.
func fieldType(fields *ast.FieldList, name string) ast.Expr {
	for _, field := range fields.List {
		if slices.ContainsFunc(field.Names, func(ident *ast.Ident) bool { return ident.Name == name }) {
			return field.Type
		}
	}
	return nil
}
