package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

const workflowPath = ".github/workflows/gh-offload.yml"

type step struct {
	Name string            `json:"name,omitempty"`
	Uses string            `json:"uses,omitempty"`
	With map[string]any    `json:"with,omitempty"`
	Run  string            `json:"run,omitempty"`
	Dir  string            `json:"working-directory,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

func shellCommand(command []string) string {
	words := make([]string, len(command))
	for i, arg := range command {
		words[i] = quote(arg)
	}
	return strings.Join(words, " ")
}

func architecture() string {
	if runtime.GOARCH == "amd64" {
		return "x64"
	}
	return runtime.GOARCH
}

func (o options) workflow(dir string, createDir bool, modules []submodule) ([]byte, []string, error) {
	var problems []string
	checkUTF8 := func(input, value string) {
		if !utf8.ValidString(value) {
			problems = append(problems, "Invalid "+input+". Use UTF-8 for workflow inputs.")
		}
	}
	checkUTF8("working directory", dir)
	for i, word := range o.command {
		checkUTF8(fmt.Sprintf("command argument %d", i+1), word)
	}
	env := map[string]string{}
	names := map[string]string{}
	for _, assignment := range o.env {
		name, value, _ := strings.Cut(assignment, "=")
		checkUTF8("--env "+name, value)
		key := strings.ToUpper(name)
		if old := names[key]; old != "" && old != name {
			problems = append(problems, "--env "+old+" and "+name+" differ only by case. Use distinct names for GitHub Actions.")
		}
		names[key] = name
		env[name] = literal(value)
	}
	steps := []step{
		{Uses: "actions/checkout@v4", With: map[string]any{"persist-credentials": false}},
	}
	if len(modules) > 0 {
		script := submoduleScript(modules)
		checkUTF8("submodule configuration", script)
		steps = append(steps, step{Name: "submodules", Run: literal(script)})
	}
	if len(problems) > 0 {
		return nil, problems, nil
	}
	if createDir {
		steps = append(steps, step{Name: "working directory", Run: literal("mkdir -p -- " + quote(dir))})
	}
	steps = append(steps, step{Name: "offload", Run: literal(shellCommand(o.command)), Dir: literal(dir), Env: env})
	job := map[string]any{
		"runs-on": []string{"self-hosted", "ci-" + o.capacity, "ci-cpu-" + o.cpu, o.arch,
			"ci-job-${{ github.run_id }}-${{ github.run_attempt }}-piece-${{ strategy.job-index }}"},
		"timeout-minutes": o.timeout,
		"strategy":        map[string]any{"fail-fast": false, "matrix": map[string]any{"piece": []int{1}}},
		"steps":           steps,
	}
	data, err := json.MarshalIndent(map[string]any{
		"name":        "gh-offload",
		"on":          map[string]any{"push": map[string]any{"branches": []string{"offload/**"}}},
		"permissions": map[string]string{"contents": "read"},
		"jobs":        map[string]any{"piece": job},
	}, "", "  ")
	if len(data) > 500*1024 {
		problems = append(problems, workflowPath+" exceeds 500 KB. Shorten the command or reduce the environment.")
	}
	for _, s := range steps {
		if utf8.RuneCountInString(s.Run) > 21000 {
			problems = append(problems, workflowPath+" has a run block over 21,000 characters ("+s.Name+"). Shorten it or run a script from the repository.")
		}
	}
	return data, problems, err
}

// GitHub evaluates expressions before the shell sees the script.
func literal(s string) string { return strings.ReplaceAll(s, "${{", "${{ '${{' }}") }

var simpleWord = regexp.MustCompile(`^[a-zA-Z0-9_@%+=:,./-]+$`)

func quote(arg string) string {
	if simpleWord.MatchString(arg) {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}
