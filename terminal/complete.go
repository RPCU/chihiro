package main

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const completeTimeout = 5 * time.Second

// complete returns the last word of the line and its possible endings. The
// tools answer themselves, so names come from the cluster, with the user's
// rights.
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

	ask := func(env string, args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), completeTimeout)
		defer cancel()
		cmd := command(ctx, args, kubeconfig)
		if env != "" {
			cmd.Env = append(cmd.Env, env)
		}
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	namespaces := func() []string {
		return candidates(ask("", "kubectl", "__complete", "get", "namespaces", ""))
	}

	var found []string
	switch name := resolve(args[0]); name {
	case "kubectl", "flux", "yq":
		found = candidates(ask("", slices.Concat([]string{name, "__complete"}, args[1:])...))
	case "sofka":
		found = candidates(ask("SOFKA_COMPLETE=fish", slices.Concat([]string{name, "--", name}, args[1:])...))
	case "ns":
		if last == 1 {
			found = namespaces()
		}
	case "sveltosctl":
		if strings.HasPrefix(word, "--namespace=") {
			for _, ns := range namespaces() {
				found = append(found, "--namespace="+ns)
			}
			break
		}
		path := []string{name}
		for _, a := range args[1:last] {
			if strings.HasPrefix(a, "-") {
				break
			}
			path = append(path, a)
		}
		help := ask("", append(path, "--help")...)
		if strings.HasPrefix(word, "-") {
			found = flagsIn(help)
		} else {
			found = subcommandsIn(help)
		}
	default:
		if strings.HasPrefix(word, "-") && allowed(name) {
			found = flagsIn(ask("", name, "--help"))
		}
	}
	return word, withPrefix(found, word)
}

// candidates reads "value<TAB>description" lines. Cobra adds a ":<number>" line
// at the end, and what follows is not for us.
func candidates(out string) []string {
	var found []string
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, ":") {
			break
		}
		name, _, _ := strings.Cut(line, "\t")
		if !strings.Contains(name, " ") { // a message, not a value
			found = append(found, name)
		}
	}
	return found
}

var (
	longFlagRegex   = regexp.MustCompile(`(?:^|[\s,|(\[])(--[A-Za-z][A-Za-z0-9-]*=?)`)
	shortFlagRegex  = regexp.MustCompile(`(?m)^\s+(-[A-Za-z0-9])\b`)
	subcommandRegex = regexp.MustCompile(`(?m)^\s+([a-z][a-z-]*)\.?\s{2,}\S`)
)

// flagsIn finds the options in a --help text.
func flagsIn(help string) []string {
	var found []string
	for _, r := range []*regexp.Regexp{shortFlagRegex, longFlagRegex} {
		for _, m := range r.FindAllStringSubmatch(help, -1) {
			found = append(found, m[1])
		}
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// subcommandsIn finds the commands sveltosctl lists between "Usage" and
// "Options"; a command without subcommands says so in its usage line.
func subcommandsIn(help string) []string {
	help, _, _ = strings.Cut(help, "Options:")
	if !strings.Contains(help, "<command>") && !strings.Contains(help, "<subcommand>") {
		return nil
	}
	var found []string
	for _, m := range subcommandRegex.FindAllStringSubmatch(help, -1) {
		found = append(found, m[1])
	}
	return found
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
