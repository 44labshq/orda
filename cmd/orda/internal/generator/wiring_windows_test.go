package generator

import (
	"os"
	"slices"
	"syscall"
	"testing"
	"time"
)

// Nobody can read the modules file while another orda command replaces it.
func TestNewModuleWaitsForTheModulesFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, modulesFileContent)
	path, err := syscall.UTF16PtrFromString(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	const shareNothing = 0
	file, err := syscall.CreateFile(path, syscall.GENERIC_READ, shareNothing, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, func() { _ = syscall.CloseHandle(file) })

	addModule(t, "user", ModuleConfig{Router: routerChi})
	content, err := os.ReadFile(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, list := readModulesList(t, content); !slices.Equal(list, []string{"user.New()"}) {
		t.Errorf("modules.go lists %v, want user.New()", list)
	}
}
