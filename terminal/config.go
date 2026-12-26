package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"golang.org/x/sys/unix"

	"github.com/Bealvio/chihiro/internal/terminal/handshake"
)

var namespaceRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// readConnection waits for the one line Chihiro sends after the ready marker.
// It reads byte by byte so nothing the user typed early is swallowed.
func readConnection(r io.Reader) (*handshake.Connection, error) {
	line := make([]byte, 0, 4096)
	buf := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, errors.New("no connection details received")
		}
		if buf[0] == '\n' {
			break
		}
		if len(line) >= bufio.MaxScanTokenSize {
			return nil, errors.New("connection details too long")
		}
		line = append(line, buf[0])
	}
	raw, err := base64.StdEncoding.DecodeString(string(line))
	if err != nil {
		return nil, errors.New("unreadable connection details")
	}
	var conn handshake.Connection
	if err := json.Unmarshal(raw, &conn); err != nil {
		return nil, errors.New("unreadable connection details")
	}
	return &conn, nil
}

func renderKubeconfig(conn *handshake.Connection, namespace string) ([]byte, error) {
	type m = map[string]any
	return json.Marshal(m{
		"apiVersion": "v1",
		"kind":       "Config",
		"clusters": []m{{"name": conn.Cluster, "cluster": m{
			"server": conn.Server, "certificate-authority-data": conn.CAData,
		}}},
		"users": []m{{"name": conn.User, "user": m{"token": conn.Token}}},
		"contexts": []m{{"name": conn.Cluster, "context": m{
			"cluster": conn.Cluster, "user": conn.User, "namespace": namespace,
		}}},
		"current-context": conn.Cluster,
	})
}

// sealedFile keeps the kubeconfig in memory only: the container has no
// writable path, and the seals stop commands from changing it.
func sealedFile(content []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("kubeconfig", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING|unix.MFD_NOEXEC_SEAL)
	if err != nil {
		return nil, fmt.Errorf("memfd: %w", err)
	}
	f := os.NewFile(uintptr(fd), "kubeconfig")
	if _, err := f.Write(content); err != nil {
		f.Close()
		return nil, err
	}
	seals := unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, seals); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
