package generator

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/module"
)

// sharedPackage is a package that a module shares with the rest of its
// project, such as the project's database code. It can also be one below
// another module's own, such as user/pb.
type sharedPackage struct {
	files  []*projectFile
	assets []string // the paths of its other files
	stays  error    // why the new project can't have a copy, if it can't
}

// copyShared adds the shared packages that files import to what the new
// project gets, with those that they import in turn. Each one that has to stay
// gets a warning.
func (p *decoupledProject) copyShared(files []*projectFile) {
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			importPath := importedPath(spec)
			dir, ok := packageDir(importPath, p.source)
			if !ok || p.has(dir) || isModule(dir) {
				continue
			}
			shared := p.sharedPackage(dir)
			if shared.stays != nil {
				warning := fmt.Sprintf("no copy of %s: %v", importPath, shared.stays)
				if !slices.Contains(p.warnings, warning) {
					p.warnings = append(p.warnings, warning)
				}
				continue
			}
			p.shared = append(p.shared, dir)
			p.copied = append(p.copied, shared.files...)
			p.assets = append(p.assets, shared.assets...)
			p.copyShared(shared.files)
		}
	}
}

// sharedPackage returns the source project's package in dir, which it reads
// the first time. The package has to stay if its code imports one that does.
// Its tests don't count, because the new project builds without them.
func (p *decoupledProject) sharedPackage(dir string) *sharedPackage {
	if shared, ok := p.packages[dir]; ok {
		return shared
	}
	shared := &sharedPackage{}
	p.packages[dir] = shared
	if shared.files, shared.assets, shared.stays = readPackage(dir); shared.stays != nil {
		return shared
	}
	for _, file := range shared.files {
		if strings.HasSuffix(file.path, "_test.go") {
			continue
		}
		for _, spec := range file.syntax.Imports {
			if shared.stays = p.checkImport(importedPath(spec)); shared.stays != nil {
				return shared
			}
		}
	}
	return shared
}

// checkImport reports a package that the new project can't have, because it's
// that of a module without a stand-in, or a shared one that has to stay.
func (p *decoupledProject) checkImport(importPath string) error {
	dir, ok := packageDir(importPath, p.source)
	switch {
	case !ok || underPath(dir, modulesDir+p.module.Dir):
		return nil
	case !isModule(dir):
		if shared := p.sharedPackage(dir); shared.stays != nil {
			return fmt.Errorf("it uses %s: %w", importPath, shared.stays)
		}
		return nil
	case !slices.Contains(p.deps, path.Base(dir)):
		return fmt.Errorf("it uses %s, which has no stand-in", importPath)
	default:
		return nil
	}
}

// readPackage reads the package in dir as readTree does, without the packages
// below it. It refuses one that a copy wouldn't work for.
func readPackage(dir string) (files []*projectFile, others []string, err error) {
	switch dir {
	case "", "cmd", "internal/modules":
		return nil, nil, errors.New("the new project has files of its own there")
	}
	if err := module.CheckImportPath(dir); err != nil {
		return nil, nil, err
	}
	for at := dir; at != "."; at = path.Dir(at) {
		// Its go.mod would keep the copy out of the new project's Go module.
		if err := checkAbsent(filepath.Join(at, "go.mod"), fmt.Errorf("%s is a Go module of its own", at)); err != nil {
			return nil, nil, err
		}
	}
	if err := validateLocalDirectoryPath(dir); err != nil {
		return nil, nil, err
	}
	return readTree(filepath.FromSlash(dir), false)
}

// setupLines returns the lines of the source project's cmd that use shared
// packages, such as those that create a service and register it, because the
// new project's cmd/main.go may need the same. It leaves out a line that also
// uses a package that stays.
func (p *decoupledProject) setupLines() []string {
	files, _, err := readTree("cmd", true)
	if err != nil {
		return nil // the lines are only a hint
	}
	var found []string
	for _, file := range files {
		if strings.HasSuffix(file.path, "_test.go") {
			continue
		}
		setup := map[int]bool{} // by line number, whether all its packages come along
		for qualifier := range file.qualified() {
			imported, err := file.importFor(qualifier.Name)
			if err != nil {
				continue
			}
			if dir, ok := packageDir(imported.path, p.source); ok {
				line := file.line(qualifier.Pos())
				all, seen := setup[line]
				setup[line] = (all || !seen) && slices.Contains(p.shared, dir)
			}
		}
		content := strings.Split(string(file.content), "\n")
		for _, line := range slices.Sorted(maps.Keys(setup)) {
			if setup[line] {
				found = append(found, fmt.Sprintf("%s:%d: %s", file.path, line, strings.TrimSpace(content[line-1])))
			}
		}
	}
	return found
}
