package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

const workflowPath = ".github/workflows/gh-offload.yml"

type step struct {
	ID         string            `json:"id,omitempty"`
	Background bool              `json:"background,omitempty"`
	If         string            `json:"if,omitempty"`
	Wait       string            `json:"wait,omitempty"`
	Name       string            `json:"name,omitempty"`
	Uses       string            `json:"uses,omitempty"`
	With       map[string]any    `json:"with,omitempty"`
	Run        string            `json:"run,omitempty"`
	Dir        string            `json:"working-directory,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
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

func (o options) workflow(dir string, createDir bool, modules []submodule) ([]byte, int, []string, error) {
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
		return nil, 0, problems, nil
	}
	if createDir {
		steps = append(steps, step{Name: "working directory", Run: literal("mkdir -p -- " + quote(dir))})
	}
	steps = append(steps,
		step{Name: "prepare output", ID: "prepare", Run: prepareOutput},
		step{Name: "offload", ID: "command", Background: true, Run: literal(captureOutput(o.command)), Dir: literal(dir), Env: env},
	)
	// The runner numbers steps starting with "Set up job" at 1.
	commandNumber := len(steps) + 1
	steps = append(steps, outputWindows()...)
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
	return data, commandNumber, problems, err
}

//go:embed show-window
var showWindow string

var prepareOutput = `d="$RUNNER_TEMP/offload"
mkdir "$d"
mkfifo "$d/pipe"
: > "$d/log"
echo '0 0' > "$d/pos"
cat > "$d/show-window" <<'OFFLOAD_EOF'
` + showWindow + "OFFLOAD_EOF\n"

func captureOutput(command []string) string {
	// Keep bash -e inside the command and quote even a leading keyword
	// or assignment. Redirect the group so the parent shell's signal
	// diagnostic follows the command's output through the same pipe.
	// If a descendant inherited the pipe, give tee the runner's five
	// seconds to drain, then close it and reap the reader.
	return `set +e
/usr/bin/tee "$RUNNER_TEMP/offload/log" < "$RUNNER_TEMP/offload/pipe" &
trap 'kill "$!" 2>/dev/null' EXIT
{ (set -e; ''` + shellCommand(command) + `); } > "$RUNNER_TEMP/offload/pipe" 2>&1
status=$?
for ((i=0; i<50; i++)); do
  kill -0 "$!" 2>/dev/null || break
  /bin/sleep 0.1
done
kill "$!" 2>/dev/null
wait "$!" 2>/dev/null
trap - EXIT
/usr/bin/touch "$RUNNER_TEMP/offload/done"
exit "$status"`
}

const windowCount = 124

func outputWindows() []step {
	const show = `bash "$RUNNER_TEMP/offload/show-window" `
	const unfinished = "env.OFFLOAD_DONE != '1'"
	var windows []step
	for n := 1; n <= windowCount; n++ {
		seconds := 60
		if n <= 6 {
			seconds = 10
		} else if n <= 24 {
			seconds = 30
		}
		windows = append(windows, step{
			Name: fmt.Sprintf("${{ env.OFFLOAD_LINE || 'Output %d' }}", n),
			Run:  show + fmt.Sprint(seconds), If: unfinished,
		})
	}
	return append(windows,
		step{Name: "wait", Wait: "command"},
		step{Name: "rest", If: "always() && steps.prepare.outcome == 'success' && " + unfinished, Run: show + "5 rest"},
	)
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
