package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestMain runs orda itself in the processes that runInterrupted starts.
func TestMain(m *testing.M) {
	if os.Getenv("RUN_ORDA") == "" {
		os.Exit(m.Run())
	}
	if Execute() != nil {
		os.Exit(1)
	}
}

// runInterrupted runs orda in a process of its own. The command called fake,
// which orda starts, is a shell script that interrupts orda, its parent
// process, as a terminal does on Ctrl-C.
func runInterrupted(t *testing.T, fake, script string, args ...string) error {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake command is a shell script")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, fake), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, args...)
	cmd.Env = append(os.Environ(), "RUN_ORDA=1", "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return cmd.Run()
}

func TestNewCleansUpAfterCtrlC(t *testing.T) {
	t.Chdir(t.TempDir())
	err := runInterrupted(t, "go", "kill -INT $PPID $$\n", "new", "shop", "--module", "example.com/shop")
	if exit := (*exec.ExitError)(nil); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("orda new = %v, want exit status 1", err)
	}
	if _, err := os.Lstat("shop"); !os.IsNotExist(err) {
		t.Errorf("orda new left its directory behind; stat error = %v", err)
	}
}

func TestDevStopsAirAndWaitsForIt(t *testing.T) {
	for _, signal := range []string{"INT", "TERM"} {
		t.Run(signal, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeCLIFile(t, "go.mod", "module example.com/app\n")
			script := "trap 'sleep 0.3; touch stopped; kill $!; exit 0' INT\nkill -" + signal + " $PPID\nsleep 5 & wait\n"
			if err := runInterrupted(t, "air", script, "dev"); err != nil {
				t.Errorf("orda dev = %v", err)
			}
			if _, err := os.Lstat("stopped"); err != nil {
				t.Errorf("orda dev didn't stop Air, or ended before it did: %v", err)
			}
		})
	}
}

func TestDevEndsOnASecondCtrlC(t *testing.T) {
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n")
	err := runInterrupted(t, "air", "trap '' INT\nkill -INT $PPID\nsleep 1\nkill -INT $PPID\nsleep 5\ntouch ended\n", "dev")
	if err == nil {
		t.Error("orda dev = nil, want it interrupted")
	}
	if _, err := os.Lstat("ended"); !os.IsNotExist(err) {
		t.Errorf("orda dev waited for Air after a second Ctrl-C; stat error = %v", err)
	}
}
