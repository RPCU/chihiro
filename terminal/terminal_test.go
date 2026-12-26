package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Bealvio/chihiro/internal/terminal/handshake"
)

func TestParseLine(t *testing.T) {
	good := map[string][][]string{
		"":                       nil,
		"  kubectl  get pods ":   {{"kubectl", "get", "pods"}},
		"kubectl get po|grep a":  {{"kubectl", "get", "po"}, {"grep", "a"}},
		`jq '.a | .b' `:          {{"jq", ".a | .b"}},
		`jq ".a[\"x\"]"`:         {{"jq", `.a["x"]`}},
		`grep a\ b`:              {{"grep", "a b"}},
		`grep ''`:                {{"grep", ""}},
		`sed 's/$(x);/&/'`:       {{"sed", "s/$(x);/&/"}},
		`grep foo$`:              {{"grep", "foo$"}},
		"kubectl get -o a={.b}c": {{"kubectl", "get", "-o", "a={.b}c"}},
	}
	for in, want := range good {
		got, err := parseLine(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	for _, in := range []string{
		"a; b", "a && b", "a & b", "a || b", "a > f", "a 2>f", "a < f", "a `b`", "a $(b)", "a ${B}",
		"| a", "a |", "a | | b", "a 'b", `a "b`, `a \`,
	} {
		if got, err := parseLine(in); err == nil {
			t.Errorf("%q: should be refused, got %q", in, got)
		}
	}
}

func TestOnlyListedCommandsRun(t *testing.T) {
	for _, name := range []string{
		"sh", "bash", "busybox", "terminal", "/bin/kubectl", "../bin/kubectl", "./kubectl", "cat", "env", "",
	} {
		if err := runPipeline([][]string{{"head"}, {name}}, nil, nil, nil, nil); err == nil {
			t.Errorf("%q: should be refused", name)
		}
	}
}

func TestPipelineEndsAndPassesData(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"kubectl": "#!/bin/sh\nwhile echo line; do :; done\n",
		"head":    "#!/bin/sh\nread a; echo got $a\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := binDir
	binDir = dir
	t.Cleanup(func() { binDir = old })

	r, w, _ := os.Pipe()
	if err := runPipeline([][]string{{"kubectl"}, {"head"}}, nil, nil, w, nil); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if out, _ := io.ReadAll(r); string(out) != "got line\n" {
		t.Fatalf("got %q", out)
	}
}

func TestKubeconfigIsSealed(t *testing.T) {
	content, err := renderKubeconfig(&handshake.Connection{Cluster: "c", User: "u", Token: "t"}, "ns")
	if err != nil || !strings.Contains(string(content), `"namespace":"ns"`) {
		t.Fatalf("%s %v", content, err)
	}
	f, err := sealedFile(content)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("x"), 0); err == nil {
		t.Fatal("a command could change the kubeconfig")
	}
	if err := f.Chmod(0o777); err == nil {
		t.Fatal("the kubeconfig could be made executable")
	}
}

func TestAliasesRunTheRealCommand(t *testing.T) {
	for alias, want := range map[string]string{"k": "kubectl", "k9s": "sofka", "jq": "jq"} {
		if got := resolve(alias); got != want || !allowed(got) {
			t.Errorf("%s: %s", alias, got)
		}
	}
}

func TestReadingHelpTexts(t *testing.T) {
	help := "Usage:\n  x show [options] <subcommand> [<args>...]\n\n    addons    Shows add-ons\n              and more\n    redeploy.   Again\n\n" +
		"Options:\n  -h --help   Show this.\n     --cluster=<name>  One. [--verbose]\n"
	if got := subcommandsIn(help); !reflect.DeepEqual(got, []string{"addons", "redeploy"}) {
		t.Errorf("%q", got)
	}
	if got := flagsIn(help); !reflect.DeepEqual(got, []string{"--cluster=", "--help", "--verbose", "-h"}) {
		t.Errorf("%q", got)
	}
	if got := candidates("default\tActive\nkube-system\n:4\nCompletion ended\n"); !reflect.DeepEqual(got, []string{"default", "kube-system"}) {
		t.Errorf("%q", got)
	}
}

// Under the rule, a program outside the allowed folder must not start.
func TestOnlyTheAllowedFolderCanRun(t *testing.T) {
	if os.Getenv("TERMINAL_TEST_RESTRICT") != "" {
		err := allowOnlyBinaries(os.Getenv("TERMINAL_TEST_RESTRICT"), os.Getenv("TERMINAL_TEST_RUN"), []string{"x", "-test.run=^$"})
		os.Stderr.WriteString(err.Error())
		os.Exit(3)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	allowedDir, otherDir := t.TempDir(), t.TempDir()
	for _, dir := range []string{allowedDir, otherDir} {
		if err := os.WriteFile(filepath.Join(dir, "p"), program, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(path string) (string, error) {
		cmd := exec.Command(self, "-test.run=^TestOnlyTheAllowedFolderCanRun$")
		cmd.Env = append(os.Environ(), "TERMINAL_TEST_RESTRICT="+allowedDir, "TERMINAL_TEST_RUN="+path)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run(filepath.Join(otherDir, "p"))
	if strings.Contains(out, "cannot lock") {
		t.Skip("no Landlock on this kernel")
	}
	if err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("a program outside the folder ran: %v %s", err, out)
	}
	if out, err := run(filepath.Join(allowedDir, "p")); err != nil && strings.Contains(out, "permission denied") {
		t.Fatalf("a program inside the folder was refused: %v %s", err, out)
	}
}

func TestDescribeIdentity(t *testing.T) {
	review := []byte(`{"status":{"userInfo":{"username":"https://issuer#1","groups":["kube-user","system:authenticated"]}}}`)
	got := describeIdentity(review, "no")
	if !strings.Contains(got, "https://issuer#1") || !strings.Contains(got, "kube-user, system:authenticated") || !strings.Contains(got, "limited") {
		t.Fatal(got)
	}
	if got := describeIdentity(review, "yes"); !strings.Contains(got, "full administrator") {
		t.Fatal(got)
	}
	if got := describeIdentity([]byte("oops"), "yes"); strings.Contains(got, "administrator") {
		t.Fatal(got)
	}
}
