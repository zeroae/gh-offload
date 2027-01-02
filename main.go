package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type clock interface {
	Now() time.Time
	Sleep(time.Duration)
}

type realClock struct{}

func (realClock) Now() time.Time        { return time.Now() }
func (realClock) Sleep(d time.Duration) { time.Sleep(d) }

func main() {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(125)
	}
	os.Exit(run(os.Args[1:], dir, os.Stdout, os.Stderr, ghTransport{}, realClock{}))
}

func run(args []string, dir string, stdout, stderr io.Writer, transport http.RoundTripper, clock clock) int {
	g := gitRepo{dir: dir}
	o, problems := parse(args)
	if _, err := destination(g, transport); err != nil {
		problems = append(problems, err.Error())
	}
	snap, issues, err := g.snapshot(o)
	if len(snap.omitted) > 0 {
		fmt.Fprintln(stderr, "offload: left out", strings.Join(snap.omitted, ", "))
	}
	problems = append(problems, issues...)
	if err != nil {
		problems = append(problems, fmt.Sprintf("cannot prepare the Snapshot (%v). Check the working tree and Git configuration.", err))
	}
	if len(problems) > 0 {
		fmt.Fprintln(stderr, "offload: refused, nothing was sent:", strings.Join(problems, "\n"))
		return 125
	}
	fmt.Fprintln(stderr, "offload: no result, sending is not implemented")
	return 125
}

type options struct {
	allow   map[string]bool
	command []string
	env     []string
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)

func parse(args []string) (options, []string) {
	o := options{allow: make(map[string]bool)}
	envIndex := 0
	var problems []string
	for len(args) > 0 {
		if args[0] == "--" {
			o.command = args[1:]
			break
		}
		flag, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		switch flag {
		case "--allow", "--env":
			if !inline && len(args) > 0 && !strings.HasPrefix(args[0], "--") {
				value, args = args[0], args[1:]
			}
			if flag == "--env" {
				envIndex++
				name, _, ok := strings.Cut(value, "=")
				if !ok || !envName.MatchString(name) {
					problems = append(problems, fmt.Sprintf("Invalid --env %d. Use --env NAME=value with a shell variable name.", envIndex))
				} else {
					o.env = append(o.env, value)
				}
				continue
			}
			if value == "" {
				problems = append(problems, "--allow needs one repository-relative path. Use --allow <path>.")
				continue
			}
			o.allow[filepath.Clean(value)] = true
		default:
			problems = append(problems, "Unknown option. Use gh offload [--allow <path>] [--env NAME=value] -- <command>.")
		}
	}
	if len(o.command) == 0 {
		problems = append(problems, "Missing command. Use gh offload -- <command>.")
	}
	return o, problems
}
