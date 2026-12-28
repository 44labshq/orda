package generator

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// constName returns the value of the module's const Name, or "" when it isn't
// a string literal.
func (m *moduleSource) constName() string {
	for _, file := range m.files {
		for _, decl := range file.syntax.Decls {
			general, ok := decl.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, spec := range general.Specs {
				value := spec.(*ast.ValueSpec)
				for i, name := range value.Names {
					if name.Name != "Name" || i >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[i].(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						return ""
					}
					unquoted, err := strconv.Unquote(literal.Value)
					if err != nil {
						return ""
					}
					return unquoted
				}
			}
		}
	}
	return ""
}

// contract renders the copy of the module's contract that its stand-in keeps:
// its Service interface and its exported errors, with everything they use. The
// types among that bring their methods and constants. Each declaration keeps
// its comments, and they keep their order in the module.
//
// checkImport reports a package that the new project can't have. leftOut says
// which exported methods the types lost, and why.
func (m *moduleSource) contract(checkImport func(importPath string) error) (file *projectFile, leftOut []string, err error) {
	if _, ok := m.types["Service"]; !ok {
		return nil, nil, errors.New("it has no Service interface")
	}
	if _, ok := m.interfaceNamed("Service"); !ok {
		return nil, nil, errors.New("its Service is not an interface")
	}
	c := &contractCopy{module: m, copied: map[ast.Node]bool{}, imports: importSet{}, lost: map[string]error{}}
	err = c.add("Service")
	for file, decl := range m.declarations() {
		if general, ok := decl.(*ast.GenDecl); ok && general.Tok == token.VAR {
			for _, spec := range general.Specs {
				if value := spec.(*ast.ValueSpec); isSentinelError(file, value) {
					err = cmp.Or(err, c.add(value.Names[0].Name))
				}
			}
		}
	}
	if err != nil {
		return nil, nil, err
	}

	c.checkImport = checkImport
	needed := c.clone()
	// What uses a method that can't be copied has to go too, and by then it may
	// be in the copy. So this starts again until it loses no more methods.
	for again := true; again; {
		c, leftOut, again = needed.clone(), nil, false
		for _, name := range slices.Sorted(maps.Keys(m.decls)) {
			// An exported error type, such as LimitError, comes with its method.
			if receiver, method, _ := strings.Cut(name, "."); method == "Error" && ast.IsExported(receiver) {
				_ = c.try(name)
			}
		}
		for i := 0; i < len(c.types); i++ {
			for _, name := range m.members[c.types[i]] {
				err := c.try(name)
				if err == nil {
					continue
				}
				_, method, isMethod := strings.Cut(name, ".")
				if isMethod && c.lost[method] == nil {
					c.lost[method] = fmt.Errorf("it uses %s, which can't be copied: %w", name, err)
					again = true
				}
				if ast.IsExported(method) {
					leftOut = append(leftOut, fmt.Sprintf("%s: %v", name, err))
				}
			}
		}
	}

	var decls []string
	for file, decl := range m.declarations() {
		if c.copied[decl] {
			decls = append(decls, file.declText(decl))
			continue
		}
		if general, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range general.Specs {
				if c.copied[spec] {
					decls = append(decls, file.specText(general, spec))
				}
			}
		}
	}
	source := "package " + m.Package + "\n\n" + c.imports.declaration() + "\n" + strings.Join(decls, "\n\n") + "\n"
	formatted, err := format.Source([]byte(source))
	if err != nil {
		return nil, nil, fmt.Errorf("format the copy of its contract: %w", err)
	}
	file, err = parseGo(modulePrefix(m.names)+"_service.go", formatted)
	return file, leftOut, err
}

// contractCopy is what a stand-in copies from a module.
type contractCopy struct {
	module      *moduleSource
	copied      map[ast.Node]bool // declarations, or specs of them
	types       []string          // the types among them
	imports     importSet
	checkImport func(importPath string) error // nil while adding what it can't do without
	lost        map[string]error              // by the name of a method that can't be copied, why its users can't
}

// add adds the declaration of name and everything that it uses.
func (c *contractCopy) add(name string) error {
	if name == "Name" { // the stand-in declares it
		return nil
	}
	d := c.module.decls[name]
	node := d.node()
	if c.copied[node] {
		return nil
	}
	c.copied[node] = true
	switch spec := d.spec.(type) {
	case *ast.TypeSpec:
		c.types = append(c.types, name)
	case *ast.ValueSpec:
		if c.checkImport != nil && d.decl.(*ast.GenDecl).Tok == token.VAR && len(spec.Values) == 0 {
			return fmt.Errorf("it uses %s, which has no initial value", name)
		}
	}
	declared, imported, selected := c.module.uses(d.file, node)
	for _, name := range imported {
		if spec, err := d.file.importFor(name); err == nil && c.checkImport != nil {
			if err := c.checkImport(spec.path); err != nil {
				return err
			}
		}
		if err := c.imports.add(d.file, name); err != nil {
			return err
		}
	}
	for _, name := range selected {
		if err := c.lost[name]; err != nil {
			return err
		}
	}
	for _, name := range declared {
		if err := c.add(name); err != nil {
			return err
		}
	}
	return nil
}

// try adds the declaration of name and everything that it uses, or nothing.
func (c *contractCopy) try(name string) error {
	before := c.clone()
	err := c.add(name)
	if err != nil {
		*c = *before
	}
	return err
}

// clone returns a copy of c that adding to c doesn't change, apart from lost.
func (c *contractCopy) clone() *contractCopy {
	clone := *c
	clone.copied, clone.imports = maps.Clone(c.copied), maps.Clone(c.imports)
	return &clone
}

// declText returns the source of decl with its doc comment.
func (f *projectFile) declText(decl ast.Decl) string {
	var doc *ast.CommentGroup
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		doc = decl.Doc
	case *ast.GenDecl:
		doc = decl.Doc
	}
	if doc != nil {
		return f.text(doc.Pos(), decl.End())
	}
	return f.text(decl.Pos(), decl.End())
}

// specText returns the source of spec, which decl declares, as a declaration
// of its own, with its comments.
func (f *projectFile) specText(decl *ast.GenDecl, spec ast.Spec) string {
	var doc, comment *ast.CommentGroup
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		doc, comment = spec.Doc, spec.Comment
	case *ast.ValueSpec:
		doc, comment = spec.Doc, spec.Comment
	}
	end := spec.End()
	if comment != nil {
		end = comment.End()
	}
	if !decl.Lparen.IsValid() {
		start := decl.Pos()
		if decl.Doc != nil {
			start = decl.Doc.Pos()
		}
		return f.text(start, end)
	}
	text := decl.Tok.String() + " " + f.text(spec.Pos(), end)
	if doc != nil {
		text = f.text(doc.Pos(), doc.End()) + "\n" + text
	}
	return text
}

// isSentinelError reports whether spec declares exported errors made with
// errors.New or fmt.Errorf, such as ErrNotFound.
func isSentinelError(file *projectFile, spec *ast.ValueSpec) bool {
	if len(spec.Values) != len(spec.Names) {
		return false
	}
	for i, name := range spec.Names {
		if !name.IsExported() || !strings.HasPrefix(name.Name, "Err") {
			return false
		}
		call, ok := spec.Values[i].(*ast.CallExpr)
		if !ok || !file.refersTo(call.Fun, "errors", "New") && !file.refersTo(call.Fun, "fmt", "Errorf") {
			return false
		}
	}
	return true
}

// serviceMethod is a method of a module's Service.
type serviceMethod struct {
	name string
	typ  *ast.FuncType
	file *projectFile
}

// serviceMethod returns the method of the module's Service called name, if it
// has one that orda can read.
func (m *moduleSource) serviceMethod(name string) (method serviceMethod, ok bool) {
	methods, _ := m.serviceMethods()
	i := slices.IndexFunc(methods, func(method serviceMethod) bool { return method.name == name })
	if i < 0 {
		return serviceMethod{}, false
	}
	return methods[i], true
}

// serviceMethods returns the methods of the module's Service and of the
// interfaces it embeds, apart from orda.Service's, which the client always
// implements. With an error, for an interface it can't read, it returns the
// methods before that one.
func (m *moduleSource) serviceMethods() ([]serviceMethod, error) {
	var methods []serviceMethod
	seen := map[string]bool{"Name": true, "Health": true, "Close": true}
	visited := map[string]bool{}
	var collect func(name string) error
	collect = func(name string) error {
		if visited[name] {
			return nil
		}
		visited[name] = true
		decl := m.types[name]
		iface, ok := m.interfaceNamed(name)
		if !ok || decl.spec.TypeParams != nil {
			return fmt.Errorf("its Service embeds %s, which isn't an interface orda can read", name)
		}
		for _, field := range iface.Methods.List {
			if function, ok := field.Type.(*ast.FuncType); ok && len(field.Names) > 0 {
				for _, method := range field.Names {
					if !seen[method.Name] {
						seen[method.Name] = true
						methods = append(methods, serviceMethod{name: method.Name, typ: function, file: decl.file})
					}
				}
				continue
			}
			switch embedded := field.Type.(type) {
			case *ast.Ident:
				if _, ok := m.types[embedded.Name]; ok {
					if err := collect(embedded.Name); err != nil {
						return err
					}
					continue
				}
			case *ast.SelectorExpr:
				if decl.file.refersTo(embedded, ordaImportPath, "Service") {
					continue
				}
			}
			return fmt.Errorf("its Service embeds %s, whose methods orda can't read", decl.file.text(field.Type.Pos(), field.Type.End()))
		}
		return nil
	}
	return methods, collect("Service")
}

// fieldTypes returns the type of each parameter or result in fields.
func fieldTypes(fields *ast.FieldList) []ast.Expr {
	var types []ast.Expr
	if fields != nil {
		for _, field := range fields.List {
			for range max(len(field.Names), 1) {
				types = append(types, field.Type)
			}
		}
	}
	return types
}

// uses returns the names that node, in file, uses: those that the module's
// package declares, those of imports, and those that select a method or field.
// It leaves out local names, and what it uses of an import.
func (m *moduleSource) uses(file *projectFile, node ast.Node) (declared, imported, selected []string) {
	isDeclared := func(ident *ast.Ident) bool {
		// The parser resolves names within a file: one from another file has no
		// object, and a local one has an object that isn't the file's.
		_, ok := m.decls[ident.Name]
		return ok && (ident.Obj == nil || ident.Obj == file.syntax.Scope.Lookup(ident.Name))
	}
	var visit func(node ast.Node) bool
	visit = func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			// The name of a method isn't one of the package's.
			if node.Recv != nil {
				ast.Inspect(node.Recv, visit)
			}
			ast.Inspect(node.Type, visit)
			if node.Body != nil {
				ast.Inspect(node.Body, visit)
			}
			return false
		case *ast.SelectorExpr:
			if x, ok := node.X.(*ast.Ident); ok && x.Obj == nil && !isDeclared(x) {
				imported = append(imported, x.Name)
			} else {
				selected = append(selected, node.Sel.Name)
				ast.Inspect(node.X, visit)
			}
			return false
		case *ast.KeyValueExpr:
			// In a struct, a key named like a type is a field.
			if key, ok := node.Key.(*ast.Ident); ok && m.types[key.Name].spec != nil {
				ast.Inspect(node.Value, visit)
				return false
			}
		case *ast.Ident:
			if isDeclared(node) {
				declared = append(declared, node.Name)
			}
		}
		return true
	}
	ast.Inspect(node, visit)
	return declared, imported, selected
}

// importSet holds the imports of a generated file, by the name the file
// uses for each.
type importSet map[string]importSpec

// importSpec is an import, and whether a file names it explicitly.
type importSpec struct {
	path    string
	aliased bool
}

// add adds the import that file refers to as name.
func (s importSet) add(file *projectFile, name string) error {
	imported, err := file.importFor(name)
	if err != nil {
		return err
	}
	if other, ok := s[name]; ok {
		if other.path != imported.path {
			return fmt.Errorf("it imports %s and %s under one name, %s", other.path, imported.path, name)
		}
		imported.aliased = imported.aliased || other.aliased
	}
	s[name] = imported
	return nil
}

// declaration renders the set as an import declaration, with the standard
// library first.
func (s importSet) declaration() string {
	var standard, other []string
	for name, imported := range s {
		line := strconv.Quote(imported.path)
		if imported.aliased {
			line = name + " " + line
		}
		if first, _, _ := strings.Cut(imported.path, "/"); strings.Contains(first, ".") {
			other = append(other, line)
		} else {
			standard = append(standard, line)
		}
	}
	if len(standard)+len(other) == 0 {
		return ""
	}
	slices.Sort(standard)
	slices.Sort(other)
	var b strings.Builder
	b.WriteString("import (\n")
	for _, line := range standard {
		b.WriteString("\t" + line + "\n")
	}
	if len(standard) > 0 && len(other) > 0 {
		b.WriteString("\n")
	}
	for _, line := range other {
		b.WriteString("\t" + line + "\n")
	}
	b.WriteString(")\n")
	return b.String()
}

// importFor returns the import that the file refers to as name.
func (f *projectFile) importFor(name string) (importSpec, error) {
	var guesses []importSpec
	for _, spec := range f.syntax.Imports {
		importPath := importedPath(spec)
		switch {
		case spec.Name != nil:
			if spec.Name.Name == name {
				return importSpec{path: importPath, aliased: true}, nil
			}
		case importName(spec) == name:
			return importSpec{path: importPath}, nil
		case strings.Contains(path.Base(importPath), name):
			// A package named unlike the end of its path, such as yaml for
			// gopkg.in/yaml.v3. The copy names it explicitly.
			guesses = append(guesses, importSpec{path: importPath, aliased: true})
		}
	}
	if len(guesses) == 1 {
		return guesses[0], nil
	}
	return importSpec{}, fmt.Errorf("%s uses %s, but orda can't tell which import that is", filepath.Base(f.path), name)
}

// refersTo reports whether expr is a name of the package at importPath, such
// as errors.New.
func (f *projectFile) refersTo(expr ast.Expr, importPath, name string) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	qualifier, ok := selector.X.(*ast.Ident)
	if !ok {
		return false
	}
	imported, err := f.importFor(qualifier.Name)
	return err == nil && imported.path == importPath
}
