package generator

import (
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// moduleSource is the code of a module in internal/modules.
type moduleSource struct {
	names
	files []*projectFile // its package's files, apart from its tests

	// What they declare by name, with a method as Tier.Discount.
	decls   map[string]declaration
	types   map[string]typeDecl // the types among them
	members map[string][]string // the methods and constants of each type
}

// projectFile is a file of a project, in memory: one that orda read, or one
// that it's about to write.
type projectFile struct {
	path    string
	content []byte
	mode    fs.FileMode // its permissions, or 0 for the usual 0o644

	// Only a Go file has these.
	fset   *token.FileSet
	syntax *ast.File
}

// typeDecl is a type declaration, and the file it's in.
type typeDecl struct {
	file *projectFile
	spec *ast.TypeSpec
}

// declaration is the declaration of one or more names, and the file it's in.
type declaration struct {
	file *projectFile
	decl ast.Decl
	spec ast.Spec // the one in decl, or nil for a function or method
}

// node returns the syntax that has the whole declaration. A constant whose
// value comes from its place in a group needs the group.
func (d declaration) node() ast.Node {
	general, ok := d.decl.(*ast.GenDecl)
	if !ok {
		return d.decl
	}
	if general.Tok == token.CONST && len(general.Specs) > 1 && slices.ContainsFunc(general.Specs, usesPlace) {
		return general
	}
	return d.spec
}

// usesPlace reports whether a constant uses iota, or repeats the value before
// it.
func usesPlace(spec ast.Spec) bool {
	uses := len(spec.(*ast.ValueSpec).Values) == 0
	ast.Inspect(spec, func(node ast.Node) bool {
		ident, ok := node.(*ast.Ident)
		uses = uses || ok && ident.Name == "iota"
		return !uses
	})
	return uses
}

// existingModule finds the module that input names and reads it. Input is
// the module's directory, or a name whose package form or underscore form is
// the directory, so order-item finds orderitem, and order_item from an older
// orda.
func existingModule(input string) (*moduleSource, error) {
	n, err := parseName(input)
	if err != nil {
		return nil, err
	}
	var found []string
	seen := map[string]bool{}
	for _, dir := range []string{input, n.Package, strings.ReplaceAll(n.Kebab, "-", "_"), n.Kebab} {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		path := moduleDir(dir)
		if err := validateLocalDirectoryPath(path); err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect module directory %s: %w", path, err)
		}
		if !info.IsDir() {
			continue
		}
		if dir == input {
			return readModule(dir)
		}
		found = append(found, dir)
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("module %q not found at %s: run 'orda gen module %s' first", input, moduleDir(n.Dir), input)
	case 1:
		return readModule(found[0])
	default:
		return nil, fmt.Errorf("module %q could be any of %s: give its directory's name", input, strings.Join(found, ", "))
	}
}

// readModule reads the module in internal/modules/<dir>. Its package is that
// of its first file.
func readModule(dir string) (*moduleSource, error) {
	path := moduleDir(dir)
	files, err := readGoDir(path, false)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("module %s has no Go files", path)
	}
	pkg := files[0].syntax.Name.Name
	m := &moduleSource{decls: map[string]declaration{}, types: map[string]typeDecl{}, members: map[string][]string{}}
	for _, file := range files {
		if file.syntax.Name.Name == pkg {
			m.files = append(m.files, file)
		}
	}
	for file, decl := range m.declarations() {
		m.declare(file, decl)
	}
	m.names = moduleNames(dir, pkg, m.entityType())
	return m, nil
}

// declare records what decl, in file, declares.
func (m *moduleSource) declare(file *projectFile, decl ast.Decl) {
	// typ is the type that name belongs to, if any.
	add := func(name, typ string, spec ast.Spec) {
		if name == "_" || name == "init" {
			return
		}
		m.decls[name] = declaration{file: file, decl: decl, spec: spec}
		if typ != "" {
			m.members[typ] = append(m.members[typ], name)
		}
	}
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		name, receiver := decl.Name.Name, ""
		if decl.Recv.NumFields() > 0 {
			receiver = typeName(decl.Recv.List[0].Type)
			name = receiver + "." + name
		}
		add(name, receiver, nil)
	case *ast.GenDecl:
		var typ string
		for _, spec := range decl.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				add(spec.Name.Name, "", spec)
				m.types[spec.Name.Name] = typeDecl{file: file, spec: spec}
			case *ast.ValueSpec:
				// A constant without a value repeats the type before it.
				if decl.Tok == token.CONST && len(spec.Values) > 0 {
					typ = typeName(spec.Type)
					if call, ok := spec.Values[0].(*ast.CallExpr); ok && spec.Type == nil {
						typ = typeName(call.Fun)
					}
				}
				for _, name := range spec.Names {
					add(name.Name, typ, spec)
				}
			}
		}
	}
}

// interfaceNamed returns the interface that the module's package declares as
// name, if there is one.
func (m *moduleSource) interfaceNamed(name string) (*ast.InterfaceType, bool) {
	decl, ok := m.types[name]
	if !ok {
		return nil, false
	}
	declared, ok := decl.spec.Type.(*ast.InterfaceType)
	return declared, ok
}

// functions yields the functions and methods that the module's package
// declares, each with its file.
func (m *moduleSource) functions() iter.Seq2[*projectFile, *ast.FuncDecl] {
	return func(yield func(*projectFile, *ast.FuncDecl) bool) {
		for file, decl := range m.declarations() {
			if function, ok := decl.(*ast.FuncDecl); ok && !yield(file, function) {
				return
			}
		}
	}
}

// declarations yields the declarations in the module's package, each with its
// file.
func (m *moduleSource) declarations() iter.Seq2[*projectFile, ast.Decl] {
	return func(yield func(*projectFile, ast.Decl) bool) {
		for _, file := range m.files {
			for _, decl := range file.syntax.Decls {
				if !yield(file, decl) {
					return
				}
			}
		}
	}
}

// readGoDir reads the Go files directly in dir, either its tests or the rest.
// It leaves out those that Go wouldn't build on this machine: files for other
// platforms can declare the same names again.
func readGoDir(dir string, tests bool) ([]*projectFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read module directory %s: %w", dir, err)
	}
	var files []*projectFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") != tests {
			continue
		}
		if built, err := build.Default.MatchFile(dir, name); err == nil && !built {
			continue
		}
		file, err := readFile(filepath.Join(dir, name), entry)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// readTree reads the Go files in dir and its subdirectories, and lists the
// paths of the other files there. Those include the files that Go ignores, in
// testdata and under names that start with _ or a dot, which may not parse.
// Unless packages is true, it leaves out each subdirectory that has a package
// or a Go module of its own.
func readTree(dir string, packages bool) (files []*projectFile, others []string, err error) {
	ignored := func(element string) bool {
		return element == "testdata" || element[0] == '_' || element[0] == '.'
	}
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		relative, _ := filepath.Rel(dir, path)
		switch {
		case err != nil:
			return err
		case entry.IsDir():
			if !packages && path != dir && hasPackage(path) {
				return fs.SkipDir
			}
			return nil
		case filepath.Ext(path) == ".go" && !slices.ContainsFunc(strings.Split(relative, string(filepath.Separator)), ignored):
			file, err := readFile(path, entry)
			files = append(files, file)
			return err
		default:
			others = append(others, path)
			return checkRegular(path, entry)
		}
	})
	return files, others, err
}

// hasPackage reports whether a Go package or a Go module starts in dir.
func hasPackage(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
		return filepath.Ext(entry.Name()) == ".go" || entry.Name() == "go.mod"
	})
}

// readFile reads the file at path, and parses it if it's a Go file.
func readFile(path string, entry fs.DirEntry) (*projectFile, error) {
	if err := checkRegular(path, entry); err != nil {
		return nil, err
	}
	info, err := entry.Info()
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	file := &projectFile{path: path, content: content}
	if filepath.Ext(path) == ".go" {
		if file, err = parseGo(path, content); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	file.mode = info.Mode().Perm()
	return file, nil
}

// checkRegular refuses a symlink, which could lead out of the project, and
// anything else that isn't a regular file.
func checkRegular(path string, entry fs.DirEntry) error {
	if !entry.Type().IsRegular() {
		return fmt.Errorf("refuse to read non-regular file %s", path)
	}
	return nil
}

// parseGo returns the Go file with that path and content.
func parseGo(path string, content []byte) (*projectFile, error) {
	fset := token.NewFileSet()
	syntax, err := parser.ParseFile(fset, path, content, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	return &projectFile{path: path, content: content, fset: fset, syntax: syntax}, nil
}

// offset returns the place of pos in the file's content.
func (f *projectFile) offset(pos token.Pos) int {
	return f.fset.PositionFor(pos, false).Offset
}

// text returns the source between two positions.
func (f *projectFile) text(from, to token.Pos) string {
	return string(f.content[f.offset(from):f.offset(to)])
}

// line returns the line of the file that pos is on, whatever its //line
// comments say.
func (f *projectFile) line(pos token.Pos) int {
	return f.fset.PositionFor(pos, false).Line
}

// qualified yields the uses of other packages in the file, such as
// user.NewService, each after the name that stands for the package.
func (f *projectFile) qualified() iter.Seq2[*ast.Ident, *ast.SelectorExpr] {
	return func(yield func(*ast.Ident, *ast.SelectorExpr) bool) {
		for node := range ast.Preorder(f.syntax) {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			// A variable named like a package has an object.
			qualifier, ok := selector.X.(*ast.Ident)
			if ok && qualifier.Obj == nil && !yield(qualifier, selector) {
				return
			}
		}
	}
}

// typeName returns the name of the type that expr refers to, such as User for
// *User and Page for Page[User]. It's empty for a type without a name of its
// own, and for one of another package.
func typeName(expr ast.Expr) string {
	switch expr := expr.(type) {
	case *ast.Ident:
		return expr.Name
	case *ast.StarExpr:
		return typeName(expr.X)
	case *ast.ParenExpr:
		return typeName(expr.X)
	case *ast.IndexExpr:
		return typeName(expr.X)
	case *ast.IndexListExpr:
		return typeName(expr.X)
	default:
		return ""
	}
}

// declares reports whether one of files declares name in its package.
func declares(files []*projectFile, name string) bool {
	return slices.ContainsFunc(files, func(file *projectFile) bool {
		return slices.Contains(packageDeclarations(file.syntax), name)
	})
}

// importedPath returns the path that spec imports. A file that parses has
// only valid ones.
func importedPath(spec *ast.ImportSpec) string {
	path, _ := strconv.Unquote(spec.Path.Value)
	return path
}
