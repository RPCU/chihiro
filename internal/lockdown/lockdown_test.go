//go:build linux

package lockdown

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestApply(t *testing.T) {
	dir := os.Getenv("LOCKDOWN_TEST_DIR")
	if dir == "" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(self, "-test.run=^TestApply$", "-test.v")
		cmd.Env = append(os.Environ(), "LOCKDOWN_TEST_DIR="+t.TempDir())
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "SKIP") {
			t.Skip(string(out))
		}
		if err != nil {
			t.Fatal(string(out))
		}
		return
	}

	existing := filepath.Join(dir, "existing")
	if err := os.WriteFile(existing, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Apply(); err != nil {
		t.Skip(err)
	}
	self, _ := os.Executable()
	// Several threads: the rule must hold on all of them.
	var wait sync.WaitGroup
	for range 20 {
		wait.Go(func() {
			if err := exec.Command(self, "-test.run=^$").Run(); err == nil {
				t.Error("a program could be started")
			}
			if os.WriteFile(filepath.Join(dir, "new"), nil, 0o600) == nil || os.WriteFile(existing, nil, 0o600) == nil || os.Remove(existing) == nil {
				t.Error("a file could be changed")
			}
		})
	}
	wait.Wait()
	if content, err := os.ReadFile(existing); err != nil || string(content) != "x" {
		t.Errorf("reading must keep working: %q %v", content, err)
	}
	if l, err := net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Errorf("the network must keep working: %v", err)
	} else {
		l.Close()
	}
}
