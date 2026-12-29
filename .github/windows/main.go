//go:build windows

// Command windows uses orda on Windows as its users do, and prints what
// happens. It's temporary: it leaves with the pull request that brought it.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	newConsole = 0x10
	newGroup   = syscall.CREATE_NEW_PROCESS_GROUP
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	checkout = os.Getenv("GITHUB_WORKSPACE")
	// The name of a home folder can have a space and an umlaut.
	work = filepath.Join(os.Getenv("RUNNER_TEMP"), "Jörg Müller")
	orda = filepath.Join(work, "bin", "orda.exe")
	logs int
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "press" {
		press(os.Args[2])
		return
	}
	must(os.MkdirAll(filepath.Join(work, "bin"), 0o755))
	must(os.MkdirAll(filepath.Join(work, "Temp"), 0o755))
	os.Setenv("TEMP", filepath.Join(work, "Temp"))
	os.Setenv("TMP", filepath.Join(work, "Temp"))
	os.Setenv("GOBIN", filepath.Join(work, "bin"))
	os.Setenv("PATH", filepath.Join(work, "bin")+";"+os.Getenv("PATH"))

	title("the machine")
	run(work, "cmd", "/c", "ver")
	fmt.Println("checkout:", checkout, " work:", work)
	run(checkout, "git", "config", "core.autocrlf")
	content, _ := os.ReadFile(filepath.Join(checkout, "go.mod"))
	fmt.Println("the checkout has Windows line endings:", bytes.Contains(content, []byte("\r\n")))
	run(filepath.Join(checkout, "cmd", "orda"), "go", "build", "-o", orda, ".")

	title("orda dev without Air, then its advice")
	must(os.MkdirAll(filepath.Join(work, "empty"), 0o755))
	must(os.WriteFile(filepath.Join(work, "empty", "go.mod"), []byte("module example.com/empty\n"), 0o644))
	advice, _ := run(filepath.Join(work, "empty"), orda, "dev")
	if install := regexp.MustCompile(`go install (\S+)`).FindStringSubmatch(advice); install != nil {
		run(work, "go", "install", install[1])
	}

	title("a project")
	shop := filepath.Join(work, "shop")
	run(work, orda, "new", "shop", "--module", "example.com/shop", "--local", checkout)
	run(shop, orda, "gen", "module", "user")
	run(shop, orda, "gen", "service", "mailer")
	run(shop, "cmd", "/c", "type", "go.mod")
	run(shop, "go", "vet", "./...")
	run(shop, "go", "test", "./...")

	title("orda dev, a change, and Ctrl-Break")
	develop(shop, newGroup, "order", func(p *process) {
		check(control("GenerateConsoleCtrlEvent", syscall.CTRL_BREAK_EVENT, uintptr(p.cmd.Process.Pid)))
	})
	title("orda dev in a window of its own, a change, and Ctrl-C")
	develop(shop, newConsole, "invoice", func(p *process) { pressCtrlC(p) })

	title("Ctrl-C while orda new works")
	for i, delay := range []time.Duration{100, 400, 1000, 2000, 3500} {
		name := "half" + strconv.Itoa(i)
		p := start(work, newConsole, orda, "new", name, "--module", "example.com/half", "--local", checkout)
		time.Sleep(delay * time.Millisecond)
		pressCtrlC(p)
		p.wait(20 * time.Second)
		_, err := os.Stat(filepath.Join(work, name))
		fmt.Printf("after %v ms: the folder is left: %v\n", int(delay), err == nil)
	}
	processes()

	title("gRPC, with Go's cache under the same home folder")
	os.Setenv("GOCACHE", filepath.Join(work, "cache"))
	run(shop, orda, "gen", "module", "chat", "--transport", "grpc")
	run(shop, "go", "mod", "tidy")
	run(shop, "go", "build", "./...")
	run(shop, orda, "gen", "proto")
	title("Ctrl-C while orda gen works on gRPC")
	for i, delay := range []time.Duration{100, 500, 1500} {
		name := "talk" + strconv.Itoa(i)
		p := start(shop, newConsole, orda, "gen", "module", name, "--transport", "grpc")
		time.Sleep(delay * time.Millisecond)
		pressCtrlC(p)
		p.wait(20 * time.Second)
		_, module := os.Stat(filepath.Join(shop, "internal", "modules", name))
		_, proto := os.Stat(filepath.Join(shop, "proto", name))
		list, _ := os.ReadFile(filepath.Join(shop, "internal", "modules", "modules.go"))
		fmt.Printf("after %v ms: module left: %v, proto left: %v, listed: %v\n", int(delay), module == nil, proto == nil, bytes.Contains(list, []byte(name)))
	}
	processes()

	title("orda dec")
	run(shop, orda, "dec", "user", "--module", "example.com/user-service", "--local", checkout)
	run(filepath.Join(shop, "microservices", "user"), "go", "mod", "tidy")
	run(filepath.Join(shop, "microservices", "user"), "go", "build", "./...")

	title("modules.go is open in a program that locks it")
	path, _ := syscall.UTF16PtrFromString(filepath.Join(shop, "internal", "modules", "modules.go"))
	lock, err := syscall.CreateFile(path, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
	check(err)
	run(shop, orda, "gen", "module", "locked")
	check(syscall.CloseHandle(lock))
	entries, _ := os.ReadDir(filepath.Join(shop, "internal", "modules"))
	for _, entry := range entries {
		fmt.Println("  left in internal/modules:", entry.Name())
	}
}

// develop runs orda dev, adds a module while the app runs, and stops it all.
func develop(shop string, flags uint32, module string, stop func(*process)) {
	p := start(shop, flags, orda, "dev")
	begin := time.Now()
	if !answers("http://127.0.0.1:8080/health/live", "", 60*time.Second) {
		fmt.Println("!! the app doesn't answer")
	}
	fmt.Println("first answer after", time.Since(begin).Round(time.Millisecond))
	_, before := get("http://127.0.0.1:8080/" + module + "/1")
	run(shop, orda, "gen", "module", module)
	begin = time.Now()
	if !answers("http://127.0.0.1:8080/"+module+"/1", before, 60*time.Second) {
		fmt.Println("!! the app doesn't take the change")
	}
	fmt.Println("the new module answers after", time.Since(begin).Round(time.Millisecond))
	processes()
	begin = time.Now()
	stop(p)
	p.wait(50 * time.Second)
	fmt.Println("ended after", time.Since(begin).Round(time.Millisecond))
	processes()
	listener, err := net.Listen("tcp", "127.0.0.1:8080")
	fmt.Println("the port is free:", err == nil, err)
	if err == nil {
		listener.Close()
	}
	left, _ := filepath.Glob(filepath.Join(shop, "tmp", "*"))
	fmt.Println("left in tmp:", left)
}

type process struct {
	cmd  *exec.Cmd
	log  string
	done chan error
}

func start(dir string, flags uint32, name string, args ...string) *process {
	logs++
	log := filepath.Join(work, fmt.Sprintf("log%d.txt", logs))
	file, err := os.Create(log)
	must(err)
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, file, file
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
	fmt.Printf("$ %s %s &\n", filepath.Base(name), strings.Join(args, " "))
	must(cmd.Start())
	p := &process{cmd, log, make(chan error, 1)}
	go func() {
		p.done <- cmd.Wait()
		file.Close()
	}()
	return p
}

// wait prints how the process ends and what it wrote.
func (p *process) wait(limit time.Duration) {
	select {
	case err := <-p.done:
		fmt.Println("ended:", err)
	case <-time.After(limit):
		fmt.Println("!! still running after", limit)
		run(work, "taskkill", "/T", "/F", "/PID", strconv.Itoa(p.cmd.Process.Pid))
	}
	output, _ := os.ReadFile(p.log)
	fmt.Print(indent(output))
}

func pressCtrlC(p *process) {
	self, err := os.Executable()
	must(err)
	output, err := exec.Command(self, "press", strconv.Itoa(p.cmd.Process.Pid)).CombinedOutput()
	if err != nil {
		fmt.Printf("!! press: %v %s\n", err, output)
	}
}

// press moves to the console of another process and presses Ctrl-C there.
func press(pid string) {
	number, err := strconv.Atoi(pid)
	must(err)
	_ = control("FreeConsole")
	must(control("AttachConsole", uintptr(number)))
	must(control("SetConsoleCtrlHandler", 0, 1))
	must(control("GenerateConsoleCtrlEvent", syscall.CTRL_C_EVENT, 0))
	time.Sleep(200 * time.Millisecond)
}

func control(name string, args ...uintptr) error {
	if ok, _, err := kernel32.NewProc(name).Call(args...); ok == 0 {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func run(dir, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	begin := time.Now()
	output, err := cmd.CombinedOutput()
	fmt.Printf("$ %s %s\n%s[%v, %v]\n", filepath.Base(name), strings.Join(args, " "), indent(output), err, time.Since(begin).Round(time.Millisecond))
	return string(output), err
}

// answers waits until url gives a 200, or an answer other than before.
func answers(url, before string, limit time.Duration) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if status, body := get(url); status == http.StatusOK || status != 0 && before != "" && body != before {
			return true
		}
	}
	return false
}

func get(url string) (int, string) {
	client := http.Client{Timeout: 2 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		return 0, ""
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// processes prints which of orda's processes run.
func processes() {
	output, _ := exec.Command("tasklist", "/FO", "CSV", "/NH").Output()
	for _, line := range strings.Split(string(output), "\n") {
		for _, name := range []string{"orda.exe", "air.exe", "main.exe", "go.exe", "protoc"} {
			if strings.HasPrefix(line, `"`+name) {
				fmt.Println("  running:", strings.TrimSpace(line))
			}
		}
	}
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
