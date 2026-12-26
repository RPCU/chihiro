package terminal

import (
	"bytes"
	"context"
	"io"
	"sync"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Bealvio/chihiro/internal/terminal/handshake"
)

// gate holds everything back until the pod prints the ready marker. Before
// that its terminal still echoes, and would show the token.
type gate struct {
	out    io.Writer
	seen   []byte
	opened chan struct{}
	once   sync.Once
}

func newGate(out io.Writer) *gate {
	return &gate{out: out, opened: make(chan struct{})}
}

func (g *gate) isOpen() bool {
	select {
	case <-g.opened:
		return true
	default:
		return false
	}
}

// Write is only called from the stream's single output goroutine.
func (g *gate) Write(p []byte) (int, error) {
	if g.isOpen() {
		return g.out.Write(p)
	}
	g.seen = append(g.seen, p...)
	_, rest, found := bytes.Cut(g.seen, []byte(handshake.Ready))
	if !found {
		if len(g.seen) > 4096 {
			return 0, io.ErrShortBuffer
		}
		return len(p), nil
	}
	g.seen = nil
	g.once.Do(func() { close(g.opened) })
	if len(rest) > 0 {
		if _, err := g.out.Write(rest); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

type gatedReader struct {
	ctx  context.Context
	gate *gate
	next io.Reader
}

func (r *gatedReader) Read(p []byte) (int, error) {
	select {
	case <-r.gate.opened:
		return r.next.Read(p)
	case <-r.ctx.Done():
		return 0, io.EOF
	}
}

func resourceQuantity(s string) resource.Quantity { return resource.MustParse(s) }
