//go:build windows

// Command windows uses orda on Windows as its users do, and prints what
// happens. It's temporary: it leaves with the pull request that brought it.
package main

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	checkout = os.Getenv("GITHUB_WORKSPACE")
	work     = filepath.Join(os.Getenv("RUNNER_TEMP"), "look")
)

func main() {
	must(os.MkdirAll(work, 0o755))
	// The commit before orda waited for files that are in use.
	run(checkout, "git", "worktree", "add", filepath.Join(work, "old"), "fa2c1b0")
	versions := map[string]string{}
	for name, source := range map[string]string{"before": filepath.Join(work, "old"), "after": checkout} {
		versions[name] = filepath.Join(work, "orda-"+name+".exe")
		run(filepath.Join(source, "cmd", "orda"), "go", "build", "-o", versions[name], ".")
	}

	for _, name := range []string{"before", "after"} {
		title(name + ": eight commands at the same time")
		atTheSameTime(versions[name], "same-"+name)
		title(name + ": one command at a time, while a program keeps reading modules.go")
		whileRead(versions[name], "read-"+name)
	}

	orda := versions["after"]
	title("names that Windows reserves for devices")
	project := create(orda, work, "devices")
	for _, name := range []string{"aux", "con", "nul", "com1"} {
		run(project, orda, "gen", "module", name)
	}
	run(project, "go", "build", "./...")

	title("a project on a network drive")
	share := `\\localhost\` + strings.Replace(work, ":", "$", 1)
	project = create(orda, share, "shared")
	run(project, "cmd", "/c", "type", filepath.Join(project, "go.mod"))
	run(project, orda, "gen", "module", "user")
	run(project, orda, "gen", "module", "chat", "--transport", "grpc")
	run(project, "go", "mod", "tidy")
	run(project, "go", "build", "./...")
	run(project, orda, "gen", "proto")
	run(project, orda, "dec", "user", "--module", "example.com/user-service", "--local", checkout)
}

func create(orda, dir, name string) string {
	run(dir, orda, "new", name, "--module", "example.com/"+name, "--local", checkout)
	return filepath.Join(dir, name)
}

func atTheSameTime(orda, name string) {
	project := create(orda, work, name)
	results := newResults()
	for round := range 60 {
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
	for i := range 150 {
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
	run(project, "go", "build", "./...")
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
