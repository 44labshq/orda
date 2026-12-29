//go:build windows

// Command windows uses orda on Windows as its users do, and prints what
// happens. It's temporary: it leaves with the pull request that brought it.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const newConsole = 0x10

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	checkout = os.Getenv("GITHUB_WORKSPACE")
	work     = filepath.Join(os.Getenv("RUNNER_TEMP"), "look")
	orda     = filepath.Join(work, "orda.exe")
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "press" {
		press(os.Args[2])
		return
	}
	must(os.MkdirAll(work, 0o755))
	os.Setenv("GOBIN", work)
	os.Setenv("PATH", work+";"+os.Getenv("PATH"))
	run(filepath.Join(checkout, "cmd", "orda"), "go", "build", "-o", orda, ".")
	run(work, "go", "install", "github.com/air-verse/air@v1.68.0")
	run(work, orda, "new", "shop", "--module", "example.com/shop", "--local", checkout)
	shop := filepath.Join(work, "shop")

	title("arguments for the app")
	main := filepath.Join(shop, "cmd", "main.go")
	original, err := os.ReadFile(main)
	must(err)
	must(os.WriteFile(main, []byte(`package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	fmt.Printf("ARGUMENTS %q\n", os.Args[1:])
	time.Sleep(time.Minute)
}
`), 0o644))
	dev(shop, "ARGUMENTS", "--port", "9000", "--name=shop", "two words", `a "quote"`, "100%")

	title("a module that takes 3 seconds to stop: a reload, then Ctrl-C")
	must(os.WriteFile(main, original, 0o644))
	run(shop, orda, "gen", "module", "slow")
	stop := filepath.Join(shop, "internal", "modules", "slow", "slow_stop.go")
	must(os.WriteFile(stop, []byte(`package slow

import (
	"context"
	"log"
	"time"
)

func (m *Module) Stop(context.Context) error {
	log.Print("STOPPING")
	time.Sleep(3 * time.Second)
	log.Print("STOPPED")
	return nil
}
`), 0o644))
	p := start(shop, orda, "dev")
	p.waitFor("starting http server", 60*time.Second)
	content, err := os.ReadFile(stop)
	must(err)
	must(os.WriteFile(stop, append(content, "\n// changed\n"...), 0o644))
	p.waitFor("has changed", 30*time.Second)
	time.Sleep(6 * time.Second)
	begin := time.Now()
	p.pressCtrlC()
	p.wait(50 * time.Second)
	fmt.Println("== ended after", time.Since(begin).Round(time.Millisecond))

	title("code that doesn't compile, then a correction")
	must(os.WriteFile(main, []byte("package main\n\nfunc main() { missing() }\n"), 0o644))
	p = start(shop, orda, "dev")
	p.waitFor("missing", 60*time.Second)
	must(os.WriteFile(main, original, 0o644))
	p.waitFor("starting http server", 60*time.Second)
	p.pressCtrlC()
	p.wait(30 * time.Second)
}

// dev runs orda dev until the app writes text, and presses Ctrl-C.
func dev(shop, text string, args ...string) {
	arguments := []string{"dev"}
	if len(args) > 0 {
		arguments = append(append(arguments, "--"), args...)
	}
	p := start(shop, orda, arguments...)
	p.waitFor(text, 60*time.Second)
	begin := time.Now()
	p.pressCtrlC()
	p.wait(50 * time.Second)
	fmt.Println("== ended after", time.Since(begin).Round(time.Millisecond))
	output, _ := exec.Command("tasklist", "/FO", "CSV", "/NH").Output()
	for line := range strings.Lines(string(output)) {
		if strings.HasPrefix(line, `"main.exe"`) || strings.HasPrefix(line, `"air.exe"`) {
			fmt.Println("!! still running:", strings.TrimSpace(line))
		}
	}
}

type process struct {
	cmd  *exec.Cmd
	log  string
	done chan error
}

// start runs a command in a console window of its own.
func start(dir, name string, args ...string) *process {
	file, err := os.CreateTemp(work, "log*.txt")
	must(err)
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, file, file
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: newConsole, HideWindow: true}
	fmt.Printf("$ %s %q &\n", filepath.Base(name), args)
	must(cmd.Start())
	p := &process{cmd, file.Name(), make(chan error, 1)}
	go func() {
		p.done <- cmd.Wait()
		file.Close()
	}()
	return p
}

func (p *process) output() string {
	content, _ := os.ReadFile(p.log)
	return string(content)
}

func (p *process) waitFor(text string, limit time.Duration) {
	for end := time.Now().Add(limit); !strings.Contains(p.output(), text); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			fmt.Printf("!! %q didn't come\n", text)
			return
		}
	}
}

func (p *process) wait(limit time.Duration) {
	select {
	case err := <-p.done:
		fmt.Println("ended:", err)
	case <-time.After(limit):
		fmt.Println("!! still running after", limit)
		run(work, "taskkill", "/T", "/F", "/PID", strconv.Itoa(p.cmd.Process.Pid))
	}
	fmt.Println(p.output())
}

func (p *process) pressCtrlC() {
	self, err := os.Executable()
	must(err)
	output, err := exec.Command(self, "press", strconv.Itoa(p.cmd.Process.Pid)).CombinedOutput()
	if err != nil {
		fmt.Printf("(no Ctrl-C: %s)\n", strings.TrimSpace(string(output)))
	}
}

// press moves to the console of another process and presses Ctrl-C there.
func press(pid string) {
	number, err := strconv.Atoi(pid)
	must(err)
	_ = control("FreeConsole")
	for _, err := range []error{
		control("AttachConsole", uintptr(number)),
		control("SetConsoleCtrlHandler", 0, 1),
		control("GenerateConsoleCtrlEvent", syscall.CTRL_C_EVENT, 0),
	} {
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
	time.Sleep(200 * time.Millisecond)
}

func control(name string, args ...uintptr) error {
	if ok, _, err := kernel32.NewProc(name).Call(args...); ok == 0 {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func run(dir, name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	fmt.Printf("$ %s %s\n%s[%v]\n", filepath.Base(name), strings.Join(args, " "), output, err)
}

func title(text string) { fmt.Printf("\n===== %s\n", text) }

func must(err error) {
	if err != nil {
		panic(err)
	}
}
