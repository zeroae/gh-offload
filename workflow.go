package main

import (
	"encoding/json"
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

func (o options) workflow(dir string, modules []submodule) ([]byte, []string, error) {
	env := map[string]string{}
	for _, assignment := range o.env {
		name, value, _ := strings.Cut(assignment, "=")
		env[name] = literal(value)
	}
	steps := []step{
		{Uses: "actions/checkout@v4", With: map[string]any{"persist-credentials": false}},
	}
	if len(modules) > 0 {
		steps = append(steps, step{Name: "submodules", Run: literal(submoduleScript(modules))})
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
	var problems []string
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
