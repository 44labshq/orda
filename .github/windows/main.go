//go:build windows

// Command windows uses orda on Windows as its users do, and prints what
// happens. It's temporary: it leaves with the pull request that brought it.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const newConsole = 0x10

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	checkout = os.Getenv("GITHUB_WORKSPACE")
	base     = os.Getenv("RUNNER_TEMP")
	// The name of a home folder can have a space and an umlaut.
	work = filepath.Join(base, "Jörg Müller")
	orda = filepath.Join(work, "bin", "orda.exe")
	logs int
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "press" {
		press(os.Args[2])
		return
	}
	must(os.MkdirAll(filepath.Join(work, "bin"), 0o755))
	run(filepath.Join(checkout, "cmd", "orda"), nil, "go", "build", "-o", orda, ".")
	protocPaths()

	must(os.MkdirAll(filepath.Join(work, "Temp"), 0o755))
	os.Setenv("TEMP", filepath.Join(work, "Temp"))
	os.Setenv("TMP", filepath.Join(work, "Temp"))
	os.Setenv("GOBIN", filepath.Join(work, "bin"))
	os.Setenv("PATH", filepath.Join(work, "bin")+";"+os.Getenv("PATH"))
	run(work, nil, "go", "install", "github.com/air-verse/air@v1.68.0")

	title("Ctrl-C while orda new works")
	for _, delay := range []int{30, 60, 100, 150, 200, 250, 300} {
		name := "half" + strconv.Itoa(delay)
		p := start(work, orda, "new", name, "--module", "example.com/half", "--local", checkout)
		time.Sleep(time.Duration(delay) * time.Millisecond)
		p.pressCtrlC()
		p.wait(20 * time.Second)
		_, err := os.Stat(filepath.Join(work, name))
		fmt.Printf("== after %d ms: the folder is left: %v\n", delay, err == nil)
	}

	title("files in use while orda dev runs")
	shop := filepath.Join(work, "shop")
	run(work, nil, orda, "new", "shop", "--module", "example.com/shop", "--local", checkout)
	dev := start(shop, orda, "dev")
	generate(shop, 60, 1)
	generate(shop, 10, 8)
	fmt.Println("the last module answers:", answers("http://127.0.0.1:8080/w8n9/1", 90*time.Second))
	dev.pressCtrlC()
	dev.wait(50 * time.Second)
	run(shop, nil, "go", "build", "./...")

	title("gRPC, with Go's cache under the same home folder")
	os.Setenv("GOCACHE", filepath.Join(work, "cache"))
	run(shop, nil, orda, "gen", "module", "chat", "--transport", "grpc")
	run(shop, nil, "go", "mod", "tidy")
	run(shop, nil, "go", "build", "./...")
	run(shop, nil, orda, "gen", "proto")
	title("Ctrl-C while orda gen works on gRPC")
	for _, delay := range []int{50, 100, 200, 300, 400, 600, 800} {
		name := "talk" + strconv.Itoa(delay)
		p := start(shop, orda, "gen", "module", name, "--transport", "grpc")
		time.Sleep(time.Duration(delay) * time.Millisecond)
		p.pressCtrlC()
		p.wait(20 * time.Second)
		_, module := os.Stat(filepath.Join(shop, "internal", "modules", name))
		_, proto := os.Stat(filepath.Join(shop, "proto", name))
		list, _ := os.ReadFile(filepath.Join(shop, "internal", "modules", "modules.go"))
		stages, _ := filepath.Glob(filepath.Join(shop, ".orda-*"))
		fmt.Printf("== after %d ms: module left: %v, proto left: %v, listed: %v, stages left: %v\n",
			delay, module == nil, proto == nil, bytes.Contains(list, []byte(name)), stages)
	}
}

// protocPaths tries which paths protoc takes from its command line and from
// PATH.
func protocPaths() {
	title("which paths protoc takes")
	run(base, nil, "protoc", "--version")
	run(base, nil, "cmd", "/c", "chcp")
	plain := filepath.Join(base, "plain")
	project := filepath.Join(base, "protos")
	must(os.MkdirAll(plain, 0o755))
	must(os.MkdirAll(project, 0o755))
	must(os.WriteFile(filepath.Join(project, "x.proto"), []byte("syntax = \"proto3\";\npackage x;\noption go_package = \"example.com/x\";\nmessage X {}\n"), 0o644))
	run(base, []string{"GOBIN=" + plain}, "go", "install", "google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12")
	plugin, err := os.ReadFile(filepath.Join(plain, "protoc-gen-go.exe"))
	must(err)
	for _, name := range []string{"plain", "with space", "Jörg", "Łukasz"} {
		dir := filepath.Join(base, name)
		must(os.MkdirAll(filepath.Join(dir, "out"), 0o755))
		must(os.WriteFile(filepath.Join(dir, "protoc-gen-go.exe"), plugin, 0o755))
		title(name + ": --plugin, then PATH, then --go_out")
		run(project, nil, "protoc", "--plugin=protoc-gen-go="+filepath.Join(dir, "protoc-gen-go.exe"), "--go_out=.", "-I", ".", "x.proto")
		run(project, []string{"PATH=" + dir + ";" + os.Getenv("PATH")}, "protoc", "--go_out=.", "-I", ".", "x.proto")
		run(project, []string{"PATH=" + plain + ";" + os.Getenv("PATH")}, "protoc", "--go_out="+filepath.Join(dir, "out"), "-I", ".", "x.proto")
	}
}

// generate makes modules in rounds of as many commands at the same time, and
// counts the ones that orda couldn't finish.
func generate(shop string, rounds, commands int) {
	var mutex sync.Mutex
	var slowest time.Duration
	problems := 0
	for round := range rounds {
		var group sync.WaitGroup
		for command := range commands {
			group.Go(func() {
				name := fmt.Sprintf("w%dn%d", commands-command, round)
				cmd := exec.Command(orda, "gen", "module", name)
				cmd.Dir = shop
				begin := time.Now()
				output, err := cmd.CombinedOutput()
				mutex.Lock()
				defer mutex.Unlock()
				slowest = max(slowest, time.Since(begin))
				if err != nil || bytes.Contains(output, []byte("couldn't")) {
					if problems++; problems <= 4 {
						fmt.Printf("!! %s: %v\n%s", name, err, indent(output))
					}
				}
			})
		}
		group.Wait()
	}
	list, err := os.ReadFile(filepath.Join(shop, "internal", "modules", "modules.go"))
	check(err)
	entries, err := os.ReadDir(filepath.Join(shop, "internal", "modules"))
	check(err)
	fmt.Printf("== %d rounds of %d: %d problems, the slowest took %v; modules listed: %d, entries in internal/modules: %d\n",
		rounds, commands, problems, slowest.Round(time.Millisecond), bytes.Count(list, []byte(".New(),")), len(entries))
}

type process struct {
	cmd  *exec.Cmd
	log  string
	done chan error
}

// start runs a command in a console window of its own.
func start(dir, name string, args ...string) *process {
	logs++
	log := filepath.Join(work, fmt.Sprintf("log%d.txt", logs))
	file, err := os.Create(log)
	must(err)
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, file, file
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: newConsole, HideWindow: true}
	fmt.Printf("$ %s %s &\n", filepath.Base(name), strings.Join(args, " "))
	must(cmd.Start())
	p := &process{cmd, log, make(chan error, 1)}
	go func() {
		p.done <- cmd.Wait()
		file.Close()
	}()
	return p
}

// wait prints how the process ends and the end of what it wrote.
func (p *process) wait(limit time.Duration) {
	select {
	case err := <-p.done:
		fmt.Println("ended:", err)
	case <-time.After(limit):
		fmt.Println("!! still running after", limit)
		run(work, nil, "taskkill", "/T", "/F", "/PID", strconv.Itoa(p.cmd.Process.Pid))
	}
	output, _ := os.ReadFile(p.log)
	lines := strings.SplitAfter(indent(output), "\n")
	fmt.Print(strings.Join(lines[max(0, len(lines)-9):], ""))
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

func run(dir string, env []string, name string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	begin := time.Now()
	output, err := cmd.CombinedOutput()
	fmt.Printf("$ %s %s\n%s[%v, %v]\n", filepath.Base(name), strings.Join(args, " "), indent(output), err, time.Since(begin).Round(time.Millisecond))
}

func answers(url string, limit time.Duration) bool {
	client := http.Client{Timeout: 2 * time.Second}
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		response, err := client.Get(url)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if !bytes.Contains(body, []byte("404 page not found")) {
			return true
		}
	}
	return false
}

func title(text string) { fmt.Printf("\n===== %s\n", text) }

func indent(output []byte) string {
	var b strings.Builder
	for line := range strings.Lines(string(output)) {
		b.WriteString("    " + strings.TrimRight(line, "\r\n") + "\n")
	}
	return b.String()
}

func check(err error) {
	if err != nil {
		fmt.Println("!!", err)
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
