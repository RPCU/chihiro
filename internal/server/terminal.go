package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/Bealvio/chihiro/internal/auth"
	"github.com/Bealvio/chihiro/internal/terminal"
	"github.com/Bealvio/chihiro/internal/terminal/handshake"
	"github.com/Bealvio/chihiro/internal/watcher"
)

const (
	terminalIdle      = 30 * time.Minute
	terminalWriteWait = 10 * time.Second
	terminalMaxInput  = 1 << 20

	// How soon a terminal ends after its user signed out.
	terminalSessionCheck = 20 * time.Second
)

// EnableTerminals turns the browser terminals on. issuer is Chihiro's own OIDC
// issuer: a user's token is only ever sent to clusters that trust it too.
func (s *Server) EnableTerminals(ctx context.Context, m *terminal.Manager, issuer string) {
	s.terminals = m
	s.terminalAccess = terminal.NewAccessChecker()
	s.terminalIssuer = issuer
	s.terminalContext = ctx
	m.StartCleanup(ctx)
}

// terminalConnection returns how this user reaches the cluster, or nil when a
// terminal is not possible: nothing to connect to, no usable token, or the
// cluster itself grants the user nothing.
func (s *Server) terminalConnection(ctx context.Context, user *auth.UserInfo, target *watcher.ClusterInfo) *handshake.Connection {
	if s.terminals == nil || user.IDToken == "" || target.APIEndpoint == "" || !target.KubeconfigReady {
		return nil
	}
	if expiry, err := terminal.TokenExpiry(user.IDToken); err != nil || time.Until(expiry) <= 0 {
		return nil
	}
	info, err := s.kubeconfigGen.ConnectionInfo(ctx, target)
	if err != nil {
		slog.Warn("Terminal: no connection details", "cluster_name", target.Name, "error", err)
		return nil
	}
	if !s.devmode && info.OIDCConfig.IssuerURL != s.terminalIssuer {
		slog.Debug("Terminal: cluster uses another issuer", "cluster_name", target.Name)
		return nil
	}
	conn := &handshake.Connection{
		Cluster: target.Name,
		Server:  info.ServerURL,
		CAData:  info.CertificateData,
		User:    cmp.Or(user.Username, user.Name, user.Email, user.Sub),
		Token:   user.IDToken,
	}
	allowed, err := s.terminalAccess.Allowed(ctx, conn)
	if err != nil {
		slog.Warn("Terminal: access check failed", "username", user.Username, "cluster_name", target.Name, "error", err)
		return nil
	}
	if !allowed {
		return nil
	}
	return conn
}

// handleTerminals lists the clusters this user may open a terminal on.
func (s *Server) handleTerminals(c *gin.Context) {
	user, ok := auth.GetUserFromContext(c.Request.Context())
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	names := []string{}
	if s.terminals != nil {
		var mutex sync.Mutex
		var wait sync.WaitGroup
		for _, target := range s.watcher.GetClustersForUser(user.Groups) {
			wait.Go(func() {
				if s.terminalConnection(c.Request.Context(), user, target) == nil {
					return
				}
				mutex.Lock()
				defer mutex.Unlock()
				names = append(names, target.Namespace+"/"+target.Name)
			})
		}
		wait.Wait()
		slices.Sort(names)
	}
	c.JSON(http.StatusOK, gin.H{"clusters": names})
}

// handleTerminal is one terminal session over a WebSocket. Binary messages are
// what is typed and printed; text messages from the browser are JSON sizes.
func (s *Server) handleTerminal(c *gin.Context) {
	user, ok := auth.GetUserFromContext(c.Request.Context())
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	name, namespace := c.Param("name"), c.Query("namespace")
	clusters := s.watcher.GetClustersForUser(user.Groups)
	i := slices.IndexFunc(clusters, func(cluster *watcher.ClusterInfo) bool {
		return cluster.Name == name && cluster.Namespace == namespace
	})
	var conn *handshake.Connection
	if i >= 0 {
		conn = s.terminalConnection(c.Request.Context(), user, clusters[i])
	}
	if conn == nil {
		slog.Warn("Terminal refused", "username", user.Username, "cluster_name", name, "namespace", namespace, "remote_addr", c.ClientIP())
		c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden: no terminal for you on this cluster"})
		return
	}
	expiry, err := terminal.TokenExpiry(user.IDToken)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden"})
		return
	}

	ws, err := s.watcher.GetUpgrader().Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		slog.Error("Failed to upgrade terminal WebSocket", "username", user.Username, "error", err)
		return
	}
	defer ws.Close()

	// The request's own context does not follow a hijacked connection.
	ctx, cancel := context.WithCancelCause(s.terminalContext)
	defer cancel(nil)
	browser := newTerminalSocket(ws, cancel)
	go browser.readLoop()
	go browser.pingLoop(ctx)
	request := c.Request // gin reuses c once this returns
	go func() {
		ticker := time.NewTicker(terminalSessionCheck)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !s.auth.StillSignedIn(request, user.Sub) {
					cancel(errTerminalSignedOut)
					return
				}
			}
		}
	}()
	// Nothing below reads the socket, so a user who leaves is noticed here.
	go func() {
		<-ctx.Done()
		browser.input.CloseWithError(io.EOF)
	}()

	log := slog.With("username", user.Username, "cluster_name", name, "namespace", namespace, "remote_addr", c.ClientIP())
	log.Info("Terminal opened")
	started := time.Now()
	err = s.terminals.Run(ctx, &terminal.Request{
		Sub: user.Sub, Username: user.Username, Connection: conn, Expiry: expiry,
	}, terminal.Stream{Stdin: browser.output, Stdout: browser, Sizes: browser})
	reason := "Session ended."
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errTerminalIdle):
		reason = "Closed after 30 minutes without typing."
	case errors.Is(cause, errTerminalSignedOut):
		reason = "You are signed out. Sign in again to continue."
	case errors.Is(cause, errTerminalLeft):
		reason = "Browser closed."
	case cause != nil:
		reason = "Chihiro is restarting, open the terminal again in a moment."
	case errors.Is(err, terminal.ErrTooMany):
		reason = "Too many terminals are open. Close one and try again."
	case errors.Is(err, context.DeadlineExceeded):
		reason = "The time limit was reached."
	case err != nil:
		reason = "The terminal could not be started or was cut off."
		log.Error("Terminal failed", "error", err)
	}
	log.Info("Terminal closed", "duration", time.Since(started).Round(time.Second).String(), "reason", reason)
	browser.close(reason)
}

var (
	errTerminalIdle = errors.New("idle")
	errTerminalLeft = errors.New("the browser left")

	errTerminalSignedOut = errors.New("signed out")
)

type terminalSocket struct {
	ws     *websocket.Conn
	stop   context.CancelCauseFunc
	input  *io.PipeWriter
	output *io.PipeReader
	sizes  chan remotecommand.TerminalSize
	done   chan struct{}
	idle   *time.Timer
	mutex  sync.Mutex // gorilla allows one writer at a time
}

func newTerminalSocket(ws *websocket.Conn, stop context.CancelCauseFunc) *terminalSocket {
	r, w := io.Pipe()
	return &terminalSocket{
		ws: ws, stop: stop, input: w, output: r,
		sizes: make(chan remotecommand.TerminalSize, 1),
		done:  make(chan struct{}),
		idle:  time.AfterFunc(terminalIdle, func() { stop(errTerminalIdle) }),
	}
}

func (t *terminalSocket) readLoop() {
	defer close(t.done)
	defer t.idle.Stop()
	defer t.stop(errTerminalLeft)
	t.ws.SetReadLimit(terminalMaxInput)
	alive := func(string) error { return t.ws.SetReadDeadline(time.Now().Add(watcher.WSPongWait())) }
	_ = alive("")
	t.ws.SetPongHandler(alive)
	for {
		kind, data, err := t.ws.ReadMessage()
		if err != nil {
			return
		}
		if kind == websocket.TextMessage {
			var size struct{ Cols, Rows uint16 }
			if json.Unmarshal(data, &size) == nil && size.Cols > 0 && size.Rows > 0 {
				t.resize(remotecommand.TerminalSize{Width: size.Cols, Height: size.Rows})
			}
			continue
		}
		t.idle.Reset(terminalIdle)
		if _, err := t.input.Write(data); err != nil {
			return
		}
	}
}

// resize keeps only the latest size. Only readLoop calls it.
func (t *terminalSocket) resize(size remotecommand.TerminalSize) {
	select {
	case <-t.sizes:
	default:
	}
	t.sizes <- size
}

// Next implements remotecommand.TerminalSizeQueue.
func (t *terminalSocket) Next() *remotecommand.TerminalSize {
	select {
	case size := <-t.sizes:
		return &size
	case <-t.done:
		return nil
	}
}

func (t *terminalSocket) send(kind int, data []byte) error {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	_ = t.ws.SetWriteDeadline(time.Now().Add(terminalWriteWait))
	return t.ws.WriteMessage(kind, data)
}

func (t *terminalSocket) Write(p []byte) (int, error) {
	if err := t.send(websocket.BinaryMessage, p); err != nil {
		t.stop(errTerminalLeft)
		return 0, err
	}
	return len(p), nil
}

func (t *terminalSocket) pingLoop(ctx context.Context) {
	ticker := time.NewTicker(watcher.WSPingPeriod())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if t.send(websocket.PingMessage, nil) != nil {
				t.stop(errTerminalLeft)
				return
			}
		}
	}
}

func (t *terminalSocket) close(reason string) {
	_ = t.send(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, reason))
}
