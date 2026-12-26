// Command terminal is the only program a user can talk to in a Chihiro
// terminal. It is not a shell: it starts a fixed list of tools, optionally
// joined with "|", and nothing else. The image it ships in has no shell either.
//
//	terminal hold     keeps the pod alive until it is stopped
//	terminal session  one user's prompt, started by Chihiro with pods/exec
//	terminal prompt   the same, once session has locked itself down
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/Bealvio/chihiro/internal/terminal/handshake"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: terminal hold|session")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "hold":
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
		<-stop
	case "session":
		err := allowOnlyBinaries("/bin", "/bin/terminal", []string{"terminal", "prompt"})
		fmt.Fprintf(os.Stderr, "\r\n%v\r\n", err)
		os.Exit(1)
	case "prompt":
		if err := prompt(); err != nil {
			fmt.Fprintf(os.Stderr, "\r\n%v\r\n", err)
			os.Exit(1)
		}
	default:
		os.Exit(2)
	}
}

// keyReader turns Ctrl+C into "erase the line": x/term treats it as the end of
// the input, which would close the terminal.
type keyReader struct{ io.Reader }

func (k keyReader) Read(p []byte) (int, error) {
	n, err := k.Reader.Read(p)
	for i := range p[:n] {
		if p[i] == 0x03 {
			p[i] = 0x15
		}
	}
	return n, err
}

func prompt() error {
	tty := int(os.Stdin.Fd())

	// Ctrl+Z would stop a command with no way to resume it.
	if t, err := unix.IoctlGetTermios(tty, unix.TCGETS); err == nil {
		t.Cc[unix.VSUSP] = 0
		_ = unix.IoctlSetTermios(tty, unix.TCSETS, t)
	}
	// Raw before the marker: the token must not be echoed back.
	cooked, err := term.MakeRaw(tty)
	if err != nil {
		return errors.New("a terminal is required")
	}
	defer term.Restore(tty, cooked)

	// Ctrl+C reaches the running commands, not this program.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, syscall.SIGINT, syscall.SIGQUIT)
	go func() {
		for range interrupts {
		}
	}()

	fmt.Print(handshake.Ready)
	conn, err := readConnection(os.Stdin)
	if err != nil {
		return err
	}

	namespace := "default"
	var kubeconfig *os.File
	setNamespace := func(ns string) error {
		content, err := renderKubeconfig(conn, ns)
		if err != nil {
			return err
		}
		f, err := sealedFile(content)
		if err != nil {
			return err
		}
		if kubeconfig != nil {
			kubeconfig.Close()
		}
		kubeconfig, namespace = f, ns
		return nil
	}
	if err := setNamespace(namespace); err != nil {
		return err
	}

	screen := term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{keyReader{os.Stdin}, os.Stdout}, "")
	resize := func() {
		if w, h, err := term.GetSize(tty); err == nil && w > 0 && h > 0 {
			_ = screen.SetSize(w, h)
		}
	}
	resizes := make(chan os.Signal, 1)
	signal.Notify(resizes, syscall.SIGWINCH)
	go func() {
		for range resizes {
			resize()
		}
	}()

	screen.AutoCompleteCallback = func(line string, pos int, key rune) (string, int, bool) {
		if key != '\t' {
			return "", 0, false
		}
		word, options := complete(line[:pos], kubeconfig)
		if len(options) == 0 {
			return line, pos, true
		}
		add := strings.TrimPrefix(commonPrefix(options), word)
		if len(options) == 1 && !strings.HasSuffix(options[0], "=") && !strings.HasSuffix(options[0], "/") {
			add += " "
		}
		if add == "" {
			const most = 60
			more := ""
			if len(options) > most {
				more = fmt.Sprintf("  … %d more", len(options)-most)
				options = options[:most]
			}
			fmt.Fprintf(screen, "%s%s\n", strings.Join(options, "  "), more)
		}
		return line[:pos] + add + line[pos:], pos + len(add), true
	}

	fmt.Fprintf(screen, "Connected to \x1b[1m%s\x1b[0m as %s, with your own permissions. Type help to start.\n", conn.Cluster, conn.User)
	fmt.Fprint(screen, whoami(kubeconfig))
	for {
		resize()
		screen.SetPrompt(fmt.Sprintf("\x1b[36m%s\x1b[0m:\x1b[35m%s\x1b[0m> ", conn.Cluster, namespace))
		line, err := screen.ReadLine()
		if err != nil && !errors.Is(err, term.ErrPasteIndicator) {
			return nil // Ctrl+D or the browser left
		}
		stages, err := parseLine(line)
		if err != nil {
			fmt.Fprintln(screen, err)
			continue
		}
		if len(stages) == 0 {
			continue
		}
		switch args := stages[0]; args[0] {
		case "exit", "quit":
			return nil
		case "clear":
			fmt.Fprint(os.Stdout, "\x1b[H\x1b[2J\x1b[3J")
			continue
		case "help":
			fmt.Fprint(screen, help())
			continue
		case "whoami":
			fmt.Fprint(screen, whoami(kubeconfig))
			continue
		case "ns":
			switch {
			case len(args) != 2 || len(stages) > 1 || !namespaceRegex.MatchString(args[1]):
				fmt.Fprintln(screen, "usage: ns <namespace>")
			default:
				if err := setNamespace(args[1]); err != nil {
					fmt.Fprintln(screen, "could not change the namespace")
				}
			}
			continue
		}

		_ = term.Restore(tty, cooked)
		runErr := runPipeline(stages, kubeconfig, os.Stdin, os.Stdout, os.Stderr)
		if _, err := term.MakeRaw(tty); err != nil {
			return err
		}
		if runErr != nil {
			fmt.Fprintln(screen, runErr)
		}
	}
}

func help() string {
	return "Cluster:   " + strings.Join(clusterCommands, ", ") + "\n" +
		"Filters:   " + strings.Join(filterCommands, ", ") + "   (join with |)\n" +
		"Short:     k for kubectl, k9s for sofka. Tab completes commands, names and options\n" +
		"Here:      whoami (who the cluster says you are), ns <namespace>, clear, exit\n" +
		"Example:   kubectl get pods -A -o json | jq -r '.items[].metadata.name' | sort | less\n" +
		"There is no editor here: use kubectl apply -f - and paste, then Ctrl+D.\n"
}
