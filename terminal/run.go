package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// binDir is a variable for the tests only.
var binDir = "/bin"

var (
	clusterCommands = []string{"kubectl", "sofka", "flux", "sveltosctl"}
	filterCommands  = []string{"jq", "yq", "grep", "sed", "awk", "less", "head", "tail", "sort", "uniq", "wc", "cut", "tr"}
	builtins        = []string{"ns", "help", "clear", "exit"}
)

func allowed(name string) bool {
	return slices.Contains(clusterCommands, name) || slices.Contains(filterCommands, name)
}

func childEnv() []string {
	return []string{
		"PATH=" + binDir,
		"HOME=/",
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"LANG=C.UTF-8",
		"KUBECONFIG=/proc/self/fd/3",
	}
}

func command(ctx context.Context, args []string, kubeconfig *os.File) *exec.Cmd {
	cmd := exec.CommandContext(ctx, filepath.Join(binDir, args[0]), args[1:]...)
	cmd.Env = childEnv()
	cmd.Dir = "/"
	if kubeconfig != nil {
		cmd.ExtraFiles = []*os.File{kubeconfig} // fd 3
	}
	return cmd
}

// runPipeline starts every command directly (there is no shell) and waits for
// all of them. The names are checked before anything starts.
func runPipeline(stages [][]string, kubeconfig, stdin, stdout, stderr *os.File) error {
	for _, args := range stages {
		if !allowed(args[0]) {
			return fmt.Errorf("%s: not available here, type help for the list", args[0])
		}
	}

	var cmds []*exec.Cmd
	var ends []io.Closer
	closeEnds := func() {
		for _, e := range ends {
			e.Close()
		}
	}
	in := stdin
	for i, args := range stages {
		cmd := command(context.Background(), args, kubeconfig)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = in, stdout, stderr
		if i < len(stages)-1 {
			r, w, err := os.Pipe()
			if err != nil {
				closeEnds()
				return err
			}
			ends = append(ends, r, w)
			cmd.Stdout = w
			in = r
		}
		cmds = append(cmds, cmd)
	}

	var startErr error
	started := 0
	for _, cmd := range cmds {
		if startErr = cmd.Start(); startErr != nil {
			break
		}
		started++
	}
	// Our copies must go, or a reader never sees the end of its input.
	closeEnds()
	for _, cmd := range cmds[:started] {
		_ = cmd.Wait()
	}
	return startErr
}

// complete asks the tool itself (kubectl, flux and sveltosctl all answer
// "__complete") and returns the possible endings of the last word.
func complete(line string, kubeconfig *os.File) (word string, options []string) {
	stages, err := parseLine(line + "x") // the x keeps a trailing empty word
	if err != nil || len(stages) == 0 {
		return "", nil
	}
	args := stages[len(stages)-1]
	last := len(args) - 1
	args[last] = strings.TrimSuffix(args[last], "x")
	word = args[last]

	if last == 0 {
		names := slices.Concat(clusterCommands, filterCommands)
		if len(stages) == 1 {
			names = append(names, builtins...)
		}
		return word, withPrefix(names, word)
	}
	switch args[0] {
	case "kubectl", "flux", "sveltosctl":
	case "ns":
		args = []string{"kubectl", "get", "namespaces", word}
	default:
		return word, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := command(ctx, slices.Concat(args[:1], []string{"__complete"}, args[1:]), kubeconfig).Output()
	if err != nil {
		return word, nil
	}
	var found []string
	for l := range strings.Lines(string(out)) {
		l = strings.TrimRight(l, "\r\n")
		if strings.HasPrefix(l, ":") { // directive line, always last
			break
		}
		name, _, _ := strings.Cut(l, "\t")
		found = append(found, name)
	}
	return word, withPrefix(found, word)
}

func withPrefix(names []string, prefix string) []string {
	var out []string
	for _, n := range names {
		if n != "" && strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	return out
}

func commonPrefix(names []string) string {
	p := names[0]
	for _, n := range names[1:] {
		for !strings.HasPrefix(n, p) {
			p = p[:len(p)-1]
		}
	}
	return p
}
