//go:build windows

// Command windows uses orda on Windows as its users do, and prints what
// happens. It's temporary: it leaves with the pull request that brought it.
package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	checkout = os.Getenv("GITHUB_WORKSPACE")
	work     = filepath.Join(os.Getenv("RUNNER_TEMP"), "look")
)

func main() {
	must(os.MkdirAll(work, 0o755))
	orda := filepath.Join(work, "orda.exe")
	run(filepath.Join(checkout, "cmd", "orda"), "go", "build", "-o", orda, ".")
	title("64 clients at the same time, then Ctrl-C")
	load(orda)
	title("eight commands at the same time")
	atTheSameTime(orda, "same")
	title("one command at a time, while a program keeps reading modules.go")
	whileRead(orda, "read")
}

// load calls an app from 64 clients at the same time, and interrupts it while
// they do.
func load(orda string) {
	project := create(orda, work, "load")
	run(project, orda, "gen", "module", "user")
	run(project, "go", "build", "-o", "app.exe", "./cmd")
	log, err := os.Create(filepath.Join(project, "log.txt"))
	must(err)
	defer log.Close()
	app := exec.Command(filepath.Join(project, "app.exe"))
	app.Dir, app.Stdout, app.Stderr = project, log, log
	app.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	must(app.Start())

	client := http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}, Timeout: 40 * time.Second}
	call := func(i int) error {
		var response *http.Response
		var err error
		if i%4 == 0 {
			response, err = client.Post("http://127.0.0.1:8080/user", "application/json", strings.NewReader("{}"))
		} else {
			response, err = client.Get("http://127.0.0.1:8080/health/ready")
		}
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			return err
		}
		if response.StatusCode >= 300 {
			return errors.New(response.Status)
		}
		return nil
	}
	for begin := time.Now(); call(1) != nil; time.Sleep(20 * time.Millisecond) {
		if time.Since(begin) > 20*time.Second {
			panic("the app doesn't answer")
		}
	}

	var stopping, ended atomic.Bool
	var answered atomic.Int64
	var mutex sync.Mutex
	problems := map[string]int{}
	var clients sync.WaitGroup
	for range 64 {
		clients.Go(func() {
			for i := 0; !ended.Load(); i++ {
				before := !stopping.Load()
				if err := call(i); err != nil {
					problem := numbers.ReplaceAllString(err.Error(), "#")
					if before && !stopping.Load() {
						problem = "BEFORE Ctrl-C: " + problem
					}
					mutex.Lock()
					problems[problem]++
					mutex.Unlock()
					time.Sleep(5 * time.Millisecond)
					continue
				}
				answered.Add(1)
			}
		})
	}
	time.Sleep(20 * time.Second)
	atStop := answered.Load()
	stopping.Store(true)
	begin := time.Now()
	sent, _, err := syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent").Call(syscall.CTRL_BREAK_EVENT, uintptr(app.Process.Pid))
	if sent == 0 {
		fmt.Println("!!", err)
	}
	err = app.Wait()
	fmt.Printf("== ended after %v: %v\n", time.Since(begin).Round(time.Millisecond), err)
	ended.Store(true)
	clients.Wait()
	fmt.Printf("== answered: %d before Ctrl-C, %d after\n", atStop, answered.Load()-atStop)
	for _, problem := range slices.Sorted(maps.Keys(problems)) {
		fmt.Printf("== %d times: %s\n", problems[problem], problem)
	}
	content, err := os.ReadFile(filepath.Join(project, "log.txt"))
	check(err)
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	fmt.Println(strings.Join(lines[max(0, len(lines)-7):], "\n"))
}

func create(orda, dir, name string) string {
	run(dir, orda, "new", name, "--module", "example.com/"+name, "--local", checkout)
	return filepath.Join(dir, name)
}

func atTheSameTime(orda, name string) {
	project := create(orda, work, name)
	results := newResults()
	for round := range 120 {
		var group sync.WaitGroup
		for command := range 8 {
			group.Go(func() { results.generate(orda, project, fmt.Sprintf("m%dn%d", round, command)) })
		}
		group.Wait()
	}
	results.print(project)
}

func whileRead(orda, name string) {
	project := create(orda, work, name)
	results := newResults()
	done := make(chan struct{})
	var reader sync.WaitGroup
	reader.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				_, _ = os.ReadFile(filepath.Join(project, "internal", "modules", "modules.go"))
				time.Sleep(time.Millisecond)
			}
		}
	})
	for i := range 400 {
		results.generate(orda, project, fmt.Sprintf("m%d", i))
	}
	close(done)
	reader.Wait()
	results.print(project)
}

// results counts what goes wrong, by message.
type results struct {
	sync.Mutex
	commands int
	slowest  time.Duration
	problems map[string]int
	first    map[string]string
}

func newResults() *results {
	return &results{problems: map[string]int{}, first: map[string]string{}}
}

var numbers = regexp.MustCompile(`\d+`)

func (r *results) generate(orda, project, name string) {
	cmd := exec.Command(orda, "gen", "module", name)
	cmd.Dir = project
	begin := time.Now()
	output, err := cmd.CombinedOutput()
	r.Lock()
	defer r.Unlock()
	r.commands++
	r.slowest = max(r.slowest, time.Since(begin))
	for line := range strings.Lines(string(output)) {
		if strings.HasPrefix(line, "Error") || strings.Contains(line, "couldn't") || strings.Contains(line, "Don't forget") {
			problem := fmt.Sprintf("[%v] %s", err, strings.TrimSpace(numbers.ReplaceAllString(line, "#")))
			r.problems[problem]++
			return
		}
	}
	if err != nil {
		r.problems[fmt.Sprintf("[%v] %s", err, output)]++
	}
}

func (r *results) print(project string) {
	list, err := os.ReadFile(filepath.Join(project, "internal", "modules", "modules.go"))
	check(err)
	entries, err := os.ReadDir(filepath.Join(project, "internal", "modules"))
	check(err)
	total := 0
	for _, problem := range slices.Sorted(maps.Keys(r.problems)) {
		total += r.problems[problem]
		fmt.Printf("!! %d times: %s\n", r.problems[problem], problem)
	}
	fmt.Printf("== %d commands, %d problems, the slowest took %v; modules listed: %d, entries in internal/modules: %d\n",
		r.commands, total, r.slowest.Round(time.Millisecond), strings.Count(string(list), ".New(),"), len(entries))
}

func run(dir, name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	begin := time.Now()
	output, err := cmd.CombinedOutput()
	lines := strings.SplitAfter(string(output), "\n")
	for i, line := range lines {
		lines[i] = "    " + strings.TrimRight(line, "\r\n") + "\n"
	}
	fmt.Printf("$ %s %s\n%s[%v, %v]\n", filepath.Base(name), strings.Join(args, " "), strings.Join(lines, ""), err, time.Since(begin).Round(time.Millisecond))
}

func title(text string) { fmt.Printf("\n===== %s\n", text) }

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
