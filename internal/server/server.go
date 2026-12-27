package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"

	"github.com/Bealvio/chihiro/internal/auth"
	"github.com/Bealvio/chihiro/internal/cluster"
	"github.com/Bealvio/chihiro/internal/kubeconfig"
	"github.com/Bealvio/chihiro/internal/mcp"
	"github.com/Bealvio/chihiro/internal/middleware"
	"github.com/Bealvio/chihiro/internal/terminal"
	"github.com/Bealvio/chihiro/internal/watcher"
)

type Server struct {
	watcher       *watcher.ClusterWatcher
	manager       *cluster.Manager
	auth          *auth.Middleware
	kubeconfigGen *kubeconfig.Generator
	router        *gin.Engine
	stopCleanup   chan struct{}
	devmode       bool
	version       string
	commit        string
	mcpHandler    *mcp.Handler

	// Set by EnableTerminals; terminals is nil when the feature is off.
	terminals       *terminal.Manager
	terminalAccess  *terminal.AccessChecker
	terminalIssuer  string
	terminalContext context.Context
}

var clusterNameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// groupNameRegex restricts access-group names to a conservative charset as
// defense-in-depth against stored XSS via cluster annotations.
var groupNameRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@-]{0,253}$`)

func validateGroupNames(groups []string) string {
	for _, g := range groups {
		if !groupNameRegex.MatchString(g) {
			return g
		}
	}
	return ""
}

func NewServer(w *watcher.ClusterWatcher, m *cluster.Manager, authMiddleware *auth.Middleware, devmode bool, version, commit string) *Server {
	slog.Info("Initializing server with routes and middleware", "devmode", devmode)

	gin.SetMode(gin.ReleaseMode)

	if os.Getenv("DEBUG") == "" {
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
	}

	kubeconfigGen := kubeconfig.NewGenerator(w.GetClient(), w.GetResolver())
	w.SetOIDCProber(kubeconfigGen)

	s := &Server{
		watcher:       w,
		manager:       m,
		auth:          authMiddleware,
		kubeconfigGen: kubeconfigGen,
		router:        newRouter(),
		stopCleanup:   make(chan struct{}),
		devmode:       devmode,
		version:       version,
		commit:        commit,
		mcpHandler:    mcp.NewHandler(w, m, version),
	}

	s.setupRoutes()

	slog.Info("Server initialized successfully with all routes configured")
	return s
}

func (s *Server) Router() *gin.Engine {
	return s.router
}

// Close stops background goroutines started by the server. Safe to call once
// during shutdown.
func (s *Server) Close() {
	if s.stopCleanup != nil {
		close(s.stopCleanup)
	}
}

func (s *Server) setupRoutes() {
	s.router.Use(recoverPanics())
	s.router.Use(s.loggingMiddleware())
	s.router.Use(s.securityHeadersMiddleware())
	s.router.Use(sameOriginOnly())
	s.router.Use(s.requestSizeLimitMiddleware())

	s.router.LoadHTMLGlob("web/templates/*")
	s.router.Static("/static", "web/static")

	authRateLimiter := middleware.AuthRateLimiter()
	apiRateLimiter := middleware.APIRateLimiter()
	authRateLimiter.StartCleanup(5*time.Minute, 15*time.Minute, s.stopCleanup)
	apiRateLimiter.StartCleanup(5*time.Minute, 15*time.Minute, s.stopCleanup)

	s.router.GET("/login", s.handleLoginPage)
	s.router.GET("/auth/login", middleware.RateLimitMiddleware(authRateLimiter), s.auth.HandleLogin)
	s.router.GET("/auth/callback", middleware.RateLimitMiddleware(authRateLimiter), s.auth.HandleCallback)
	s.router.GET("/auth/logout", s.auth.HandleLogout)
	s.router.GET("/health", s.handleHealth)
	s.router.GET("/favicon.ico", s.handleFavicon)

	// MCP endpoint — uses its own API key auth, not the OIDC session.
	// Only mounted when an API key is configured or devmode is active.
	mcpEnabled := s.devmode || viper.GetString("mcp.api_key") != ""
	if mcpEnabled {
		s.router.POST("/mcp", gin.WrapF(s.mcpHandler.ServeHTTP))
		s.router.GET("/mcp", gin.WrapF(s.mcpHandler.ServeHTTP))
		slog.Info("MCP endpoint enabled", "devmode", s.devmode)
	} else {
		slog.Info("MCP endpoint disabled: no API key configured")
	}

	protected := s.router.Group("/")
	protected.Use(s.auth.RequireAuth())
	protected.Use(middleware.RateLimitMiddleware(apiRateLimiter))

	protected.GET("/", s.handleHome)
	// Dedicated cluster page: same dashboard shell, rendered client-side for a
	// single cluster from the already access-filtered WebSocket/API data.
	protected.GET("/clusters/:namespace/:name", s.handleHome)
	protected.GET("/api/user", s.handleUserInfo)
	protected.GET("/api/config", s.handleGetConfig)
	protected.GET("/api/clusters", s.handleAPI)
	protected.POST("/api/clusters", s.handleCreateCluster)
	protected.POST("/api/clusters/preview", s.handlePreviewCluster)
	protected.DELETE("/api/clusters/:name", s.handleDeleteCluster)
	protected.PUT("/api/clusters/:name/groups", s.handleEditClusterGroups)
	protected.PUT("/api/clusters/:name/nodes", s.handleEditClusterNodes)
	protected.PUT("/api/clusters/:name/worker-groups", s.handleEditWorkerGroups)
	protected.PUT("/api/clusters/:name/control-plane", s.handleEditClusterControlPlane)
	protected.PUT("/api/clusters/:name/version", s.handleEditClusterVersion)
	protected.PUT("/api/clusters/:name/parameter", s.handleEditClusterParameter)
	protected.GET("/api/clusters/:name/kubeconfig", s.handleDownloadKubeconfig)
	protected.GET("/api/clusters/:name/details", s.handleClusterDetails)
	protected.GET("/api/versions", s.handleGetVersions)
	protected.GET("/api/user/groups", s.handleGetUserGroups)
	protected.GET("/api/user/permissions", s.handleGetUserPermissions)
	protected.GET("/api/limits", s.handleGetLimits)
	protected.GET("/api/cluster/parameters", s.handleGetClusterParameters)
	protected.GET("/api/cluster/editable", s.handleGetEditableFields)
	protected.GET("/api/cluster/worker-group-fields", s.handleGetWorkerGroupFields)
	protected.GET("/api/terminals", s.handleTerminals)
	protected.GET("/api/clusters/:name/terminal", s.handleTerminal)
	protected.GET("/ws", s.handleWebSocket)
}

// recoverPanics answers 500 and logs what happened. Gin's own writes to its error
// writer, which is off.
func recoverPanics() gin.HandlerFunc {
	return gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, reason any) {
		slog.Error("Request failed unexpectedly", "method", c.Request.Method, "path", c.Request.URL.Path, "error", reason, "stack", string(debug.Stack()))
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Internal server error"})
	})
}

// allowSlowAnswer lifts the server's write timeout for a request that may take
// this long to answer.
func allowSlowAnswer(c *gin.Context, longest time.Duration) {
	if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(longest)); err != nil {
		slog.Debug("Could not extend the write timeout", "path", c.Request.URL.Path, "error", err)
	}
}

func (s *Server) loggingMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		slog.Debug(
			"HTTP request",
			"method",
			c.Request.Method,
			"path",
			c.Request.URL.Path,
			"remote_addr",
			c.ClientIP(),
			"user_agent",
			c.Request.Header.Get("User-Agent"),
		)
		c.Next()
	}
}

func (s *Server) securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header(
			"Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; "+
				"font-src 'self' https://fonts.gstatic.com; img-src 'self' data:; connect-src 'self'"+webSocketSource(c.Request.Host)+"; "+
				"object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'",
		)
		// What a user saw is not kept after signing out. Scripts and styles are
		// asked for again (usually "not modified"), or a browser could combine
		// the ones it has with the page of a newer version.
		if strings.HasPrefix(c.Request.URL.Path, "/static/") {
			c.Header("Cache-Control", "no-cache")
		} else {
			c.Header("Cache-Control", "no-store")
		}
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("X-XSS-Protection", "1; mode=block")
		if c.Request.TLS != nil || c.Request.Header.Get("X-Forwarded-Proto") == "https" {
			c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		c.Next()
	}
}

var hostRegex = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)

// webSocketSource allows WebSockets to this host only. Older browsers do not
// count them as 'self'.
func webSocketSource(host string) string {
	if !hostRegex.MatchString(host) {
		return ""
	}
	return " ws://" + host + " wss://" + host
}

// newRouter believes X-Forwarded-For only from private addresses, where a
// gateway sits. Otherwise anyone picks the address that is rate limited and logged.
func newRouter() *gin.Engine {
	router := gin.New()
	proxies := viper.GetStringSlice("trusted_proxies")
	if len(proxies) == 0 {
		proxies = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "127.0.0.0/8", "fc00::/7", "::1/128"}
	}
	if err := router.SetTrustedProxies(proxies); err != nil {
		slog.Error("Invalid trusted_proxies, trusting none", "error", err)
		_ = router.SetTrustedProxies(nil)
	}
	return router
}

// sameOriginOnly refuses changes another website asks for in the user's name,
// also from a neighbor under the same domain, which the cookie does not stop.
func sameOriginOnly() gin.HandlerFunc {
	protection := http.NewCrossOriginProtection()
	return func(c *gin.Context) {
		if err := protection.Check(c.Request); err != nil {
			slog.Warn("Refused a request from another site", "path", c.Request.URL.Path, "origin", c.Request.Header.Get("Origin"), "remote_addr", c.ClientIP())
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "Forbidden: request from another site"})
			return
		}
		c.Next()
	}
}

func (s *Server) requestSizeLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1048576)
		c.Next()
	}
}

func getUsernameOrAnon(user *auth.UserInfo) string {
	if user != nil && user.Username != "" {
		return user.Username
	}
	return "anonymous"
}

// fieldEditable reports whether the given cluster field is opt-in editable per
// the editable flag on the matching cluster.parameters entry.
func (s *Server) fieldEditable(c *gin.Context, user *auth.UserInfo, field string) bool {
	f, ok := cluster.GetEditableField(viper.GetString("cluster.template"), field)
	if !ok || !f.Enabled {
		slog.Warn("Edit blocked: field is not editable in config", "username", user.Username, "field", field)
		c.JSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("editing %q is disabled", field)})
		return false
	}
	if !cluster.UserCanEditField(f.VisibleGroups, user.Groups) {
		slog.Warn(
			"Edit blocked: user not in visible_groups",
			"username",
			user.Username,
			"field",
			field,
			"user_groups",
			user.Groups,
			"visible_groups",
			f.VisibleGroups,
		)
		c.JSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("editing %q is not permitted for your groups", field)})
		return false
	}
	return true
}

// canUserModifyCluster reports whether the user may mutate the given cluster.
// Every mutating endpoint funnels through here after resolving the target via
// watcher.GetClustersForUser, so it is the single place that can veto a write.
func (s *Server) canUserModifyCluster(user *auth.UserInfo, target *watcher.ClusterInfo) bool {
	// Read-only clusters are visible but not managed by chihiro. Nobody may
	// mutate them, not even an admin and not in devmode: the label states that
	// another system owns the object, so writing to it would fight that owner.
	// The check is deliberately first and unconditional, and lives here rather
	// than in each handler so a future mutating endpoint inherits it for free.
	if target.ReadOnly {
		slog.Warn(
			"Mutation blocked: cluster is marked read-only",
			"username", user.Username,
			"cluster", target.Name,
			"namespace", target.Namespace,
			"label", cluster.ReadOnlyLabel,
		)
		return false
	}

	adminGroups := auth.AdminGroups()
	isAdmin := auth.CheckUserGroups(user.Groups, adminGroups)

	if isAdmin {
		return true
	}

	creatorGroups := auth.CreatorGroups()

	isCreatorGroupMember := auth.CheckUserGroups(user.Groups, creatorGroups)
	if !isCreatorGroupMember {
		return false
	}

	// Both can be empty: that is nobody's cluster, not everybody's.
	isCreator := target.Creator != "" && target.Creator == user.Username
	sharesGroup := false
	for _, userGroup := range user.Groups {
		if slices.Contains(target.Groups, userGroup) {
			sharesGroup = true
		}
		if sharesGroup {
			break
		}
	}

	return isCreator || sharesGroup
}

func parseGroupsString(groupsStr string) []string {
	if groupsStr == "" {
		return nil
	}

	var groups []string
	for group := range strings.SplitSeq(groupsStr, ",") {
		trimmed := strings.TrimSpace(group)
		if trimmed != "" {
			groups = append(groups, trimmed)
		}
	}
	return groups
}
