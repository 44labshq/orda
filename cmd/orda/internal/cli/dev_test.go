package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fakeAir puts an air on PATH that records its arguments, one per line, and
// returns the file it records them in.
func fakeAir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake air is a shell script")
	}
	bin, record := t.TempDir(), filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + record + "\n"
	if err := os.WriteFile(filepath.Join(bin, "air"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

func TestDevReportsWhatGoesWrong(t *testing.T) {
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n")
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	dev := func() (string, error) {
		cmd := newRootCommand()
		var output bytes.Buffer
		cmd.SetIn(strings.NewReader("hello\n"))
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs([]string{"dev"})
		err := cmd.Execute()
		return output.String(), err
	}

	output, err := dev()
	if err == nil || err.Error() != "air not found in PATH" {
		t.Errorf("orda dev without Air = %v", err)
	}
	if want := "go install " + airRelease; !strings.Contains(output, want) {
		t.Errorf("orda dev printed %q, want %q", output, want)
	}

	if runtime.GOOS == "windows" {
		t.Skip("the fake air is a shell script")
	}
	script := "#!/bin/sh\nread line\necho \"$line\"\necho oops >&2\nexit 3\n"
	if err := os.WriteFile(filepath.Join(bin, "air"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	output, err = dev()
	if err == nil || err.Error() != "run Air: exit status 3" {
		t.Errorf("orda dev with an Air that fails = %v", err)
	}
	if want := "hello\noops\n"; !strings.Contains(output, want) {
		t.Errorf("orda dev printed %q, want Air's %q", output, want)
	}
}

func TestDevPassesArgumentsAfterDashToTheApp(t *testing.T) {
	record := fakeAir(t)
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n")
	for _, tt := range []struct {
		args, want []string
		printed    string
	}{
		{[]string{"dev"}, []string{"-c", ".air.toml"}, "  create .air.toml\n"},
		// Without the --, Air would take -port for one of its own flags.
		{[]string{"dev", "--", "-port", "9000"}, []string{"-c", ".air.toml", "--", "-port", "9000"}, ""},
	} {
		cmd := newRootCommand()
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(tt.args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("orda %s: %v", strings.Join(tt.args, " "), err)
		}
		recorded, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Fields(string(recorded)); !slices.Equal(got, tt.want) {
			t.Errorf("orda %s ran air %q, want %q", strings.Join(tt.args, " "), got, tt.want)
		}
		if stdout.String() != tt.printed {
			t.Errorf("orda %s printed %q, want %q", strings.Join(tt.args, " "), stdout.String(), tt.printed)
		}
	}
}
