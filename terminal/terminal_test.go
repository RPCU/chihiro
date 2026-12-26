package main

import (
	"io"
	"os"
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
