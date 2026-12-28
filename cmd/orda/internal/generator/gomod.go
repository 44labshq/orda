package generator

import (
	"errors"
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
)

// readGoMod parses the go.mod file at path.
func readGoMod(path string) (*modfile.File, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	file, err := modfile.Parse(path, content, nil)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return file, nil
}

// DetectModulePath returns the module path of the project in dir. It needs
// only the module line of go.mod, so a directive that is newer than orda
// doesn't stop orda from generating code.
func DetectModulePath(dir string) (string, error) {
	content, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	path := modfile.ModulePath(content)
	if path == "" {
		return "", errors.New("module directive not found in go.mod")
	}
	if err := validateModulePath(path); err != nil {
		return "", err
	}
	return path, nil
}

// readGoVersion returns the Go version that the go.mod file at path names.
func readGoVersion(path string) (string, error) {
	file, err := readGoMod(path)
	if err != nil {
		return "", err
	}
	if file.Go == nil {
		return "", fmt.Errorf("go directive not found in %s", path)
	}
	if !version.IsValid("go" + file.Go.Version) {
		return "", fmt.Errorf("invalid Go version %q in %s", file.Go.Version, path)
	}
	return file.Go.Version, nil
}

// decoupledGoMod returns the go.mod file of the project at modulePath that orda
// dec writes to dir. It has the Go version of the project in the current
// directory, and its dependencies with their versions and replacements, so
// that the module builds with what it was tested with. Those on orda are left
// to requireOrda, and go mod tidy removes what the module doesn't use.
func decoupledGoMod(dir, modulePath string) (*projectFile, error) {
	goVersion, err := readGoVersion("go.mod")
	if err != nil {
		return nil, err
	}
	source, err := readGoMod("go.mod")
	if err != nil {
		return nil, err
	}
	file := new(modfile.File)
	err = errors.Join(file.AddModuleStmt(modulePath), file.AddGoStmt(goVersion))
	for _, require := range source.Require {
		if !underPath(require.Mod.Path, ordaImportPath) {
			file.AddNewRequire(require.Mod.Path, require.Mod.Version, require.Indirect)
		}
	}
	for _, exclude := range source.Exclude {
		err = errors.Join(err, file.AddExclude(exclude.Mod.Path, exclude.Mod.Version))
	}
	for _, replace := range source.Replace {
		path := replace.New.Path
		if modfile.IsDirectoryPath(path) && !filepath.IsAbs(path) {
			moved, locateErr := relativeReplacementPath(dir, path)
			path, err = moved, errors.Join(err, locateErr)
		}
		err = errors.Join(err, file.AddReplace(replace.Old.Path, replace.Old.Version, path, replace.New.Version))
	}
	content, formatErr := file.Format()
	if err := errors.Join(err, formatErr); err != nil {
		return nil, fmt.Errorf("work out the new go.mod: %w", err)
	}
	return &projectFile{path: "go.mod", content: content}, nil
}

// inWorkspace reports whether a go.work file applies in the current directory.
// Go then builds only the modules that it lists.
func inWorkspace() bool {
	output, err := exec.Command("go", "env", "GOWORK").Output()
	file := strings.TrimSpace(string(output))
	return err == nil && file != "" && file != "off"
}
