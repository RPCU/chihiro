package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
)

// binDir is a variable for the tests only.
var binDir = "/bin"

var (
	clusterCommands = []string{"kubectl", "sofka", "flux", "sveltosctl"}
	filterCommands  = []string{"jq", "yq", "grep", "sed", "awk", "less", "head", "tail", "sort", "uniq", "wc", "cut", "tr"}
	builtins        = []string{"whoami", "ns", "help", "clear", "exit"}
)

// aliases save typing; k9s is what many people know, sofka is what runs.
var aliases = map[string]string{"k": "kubectl", "k9s": "sofka"}

func resolve(name string) string {
	if full, ok := aliases[name]; ok {
		return full
	}
	return name
}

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
		"KUBECACHEDIR=" + stateDir + "/kube",
		"XDG_STATE_HOME=" + stateDir,
		"XDG_CACHE_HOME=" + stateDir + "/cache",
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
		args[0] = resolve(args[0])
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
