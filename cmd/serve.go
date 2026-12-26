package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/boj/redistore"
	"github.com/gorilla/sessions"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/Bealvio/chihiro/internal/auth"
	"github.com/Bealvio/chihiro/internal/cluster"
	"github.com/Bealvio/chihiro/internal/lockdown"
	"github.com/Bealvio/chihiro/internal/server"
	"github.com/Bealvio/chihiro/internal/sveltos"
	"github.com/Bealvio/chihiro/internal/terminal"
	"github.com/Bealvio/chihiro/internal/watcher"
)

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the web server",
	Long: `Start the web server that watches Cluster API resources and serves
the dashboard web interface. The server will automatically connect to your
Kubernetes cluster and begin monitoring clusters in real-time.`,
	Run: func(cmd *cobra.Command, args []string) {
		runServer()
	},
}

func init() {
	rootCmd.AddCommand(serveCmd)
}

func runServer() {
	logLevel := slog.LevelInfo
	if os.Getenv("DEBUG") != "" || os.Getenv("CHIHIRO_DEBUG") != "" {
		logLevel = slog.LevelDebug
	}

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level:     logLevel,
		AddSource: true,
	})
	slog.SetDefault(slog.New(handler))

	slog.Info("Starting cluster watcher application", "version", Version, "commit", Commit, "log_level", logLevel.String())
	slog.Info("Loading configuration from environment variables and config file")

	if env := os.Getenv("CHIHIRO_CLUSTER_DOMAIN"); env != "" {
		viper.Set("cluster.domain", env)
	}
	if env := os.Getenv("CHIHIRO_CLUSTER_PORT"); env != "" {
		if port, err := strconv.Atoi(env); err == nil {
			viper.Set("cluster.port", port)
		}
	}
	if env := os.Getenv("CHIHIRO_ADMIN_GROUPS"); env != "" {
		var groups []string
		for _, item := range strings.Split(env, ",") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				groups = append(groups, trimmed)
			}
		}
		if len(groups) > 0 {
			viper.Set("cluster.admin_groups", groups)
		}
	}
	if env := os.Getenv("CHIHIRO_CREATOR_GROUPS"); env != "" {
		var groups []string
		for _, item := range strings.Split(env, ",") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				groups = append(groups, trimmed)
			}
		}
		if len(groups) > 0 {
			viper.Set("cluster.creator_groups", groups)
		}
	}
	if env := os.Getenv("CHIHIRO_AVAILABLE_VERSIONS"); env != "" {
		var versions []string
		for _, item := range strings.Split(env, ",") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				versions = append(versions, trimmed)
			}
		}
		if len(versions) > 0 {
			viper.Set("cluster.available_versions", versions)
		}
	}
	if env := os.Getenv("CHIHIRO_MAX_CLUSTERS"); env != "" {
		if maxClusters, err := strconv.Atoi(env); err == nil {
			viper.Set("cluster.limits.max_clusters", maxClusters)
		}
	}
	if env := os.Getenv("CHIHIRO_MAX_TOTAL_NODES"); env != "" {
		if maxNodes, err := strconv.Atoi(env); err == nil {
			viper.Set("cluster.limits.max_total_nodes", maxNodes)
		}
	}
	if env := os.Getenv("CHIHIRO_MAX_TOTAL_CP"); env != "" {
		if maxCP, err := strconv.Atoi(env); err == nil {
			viper.Set("cluster.limits.max_total_cp", maxCP)
		}
	}
	if env := os.Getenv("CHIHIRO_CLUSTER_CA_NAMESPACE"); env != "" {
		viper.Set("cluster.ca_namespace", env)
	}
	if env := os.Getenv("CHIHIRO_MCP_API_KEY"); env != "" {
		viper.Set("mcp.api_key", env)
	}
	if err := cluster.ValidateConfig(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}

	clusterDomain := viper.GetString("cluster.domain")
	clusterPort := viper.GetInt("cluster.port")
	adminGroups := viper.GetStringSlice("cluster.admin_groups")
	creatorGroups := viper.GetStringSlice("cluster.creator_groups")
	availableVersions := viper.GetStringSlice("cluster.available_versions")
	maxClusters := viper.GetInt("cluster.limits.max_clusters")
	maxTotalNodes := viper.GetInt("cluster.limits.max_total_nodes")
	maxTotalCP := viper.GetInt("cluster.limits.max_total_cp")

	slog.Info("Cluster configuration",
		"domain", clusterDomain,
		"port", clusterPort,
		"admin_groups", adminGroups,
		"creator_groups", creatorGroups,
		"available_versions", availableVersions,
		"max_clusters", maxClusters,
		"max_total_nodes", maxTotalNodes,
		"max_total_cp", maxTotalCP)

	kubeconfig := viper.GetString("kubeconfig")
	if kubeconfig == "" {
		kubeconfig = os.Getenv("KUBECONFIG")
	}

	host := getEnvOrConfig("CHIHIRO_HOST", "host", "0.0.0.0")
	port := getEnvOrConfigInt("CHIHIRO_PORT", "port", 8080)

	devmode := viper.GetBool("devmode")
	if env := os.Getenv("CHIHIRO_DEVMODE"); env != "" {
		devmode = parseBool(env)
	}

	if devmode {
		slog.Warn("DEVMODE ENABLED — authentication is disabled, do not use in production")
	}

	slog.Info("Server configuration", "host", host, "port", port, "devmode", devmode)

	var authConfig auth.Config
	viper.UnmarshalKey("oidc", &authConfig)

	if env := os.Getenv("CHIHIRO_OIDC_ISSUER_URL"); env != "" {
		authConfig.IssuerURL = env
	}
	if env := os.Getenv("CHIHIRO_OIDC_CLIENT_ID"); env != "" {
		authConfig.ClientID = env
	}
	if env := os.Getenv("CHIHIRO_OIDC_CLIENT_SECRET"); env != "" {
		authConfig.ClientSecret = env
	}
	if env := os.Getenv("CHIHIRO_SESSION_KEY"); env != "" {
		authConfig.SessionKey = env
	}

	// Placeholder — actual redirect URL is determined per-request from headers.
	if authConfig.RedirectURL == "" {
		authConfig.RedirectURL = "http://localhost:8080/auth/callback"
	}

	slog.Info(
		"OIDC configuration",
		"issuer_url",
		authConfig.IssuerURL,
		"client_id",
		authConfig.ClientID,
		"note",
		"redirect_url will be dynamically determined from request headers",
	)

	if authConfig.IssuerURL == "" || authConfig.ClientID == "" || authConfig.ClientSecret == "" {
		if !devmode {
			slog.Error("OIDC configuration incomplete", "missing_fields", "issuer-url, client-id, or client-secret")
			slog.Error("Set CHIHIRO_OIDC_ISSUER_URL, CHIHIRO_OIDC_CLIENT_ID, and CHIHIRO_OIDC_CLIENT_SECRET environment variables")
			os.Exit(1)
		}
		slog.Warn("OIDC not configured, running in devmode with default dev user")
	}

	if len(authConfig.SessionKey) < 32 {
		if !devmode {
			slog.Error("Session key must be at least 32 bytes", "current_length", len(authConfig.SessionKey))
			slog.Error("Set CHIHIRO_SESSION_KEY environment variable with a secure random key (openssl rand -base64 32)")
			os.Exit(1)
		}
		authConfig.SessionKey = "devmode-session-key-not-for-production-use-only"
		slog.Warn("Using default devmode session key (not for production)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clusterWatcher, err := watcher.NewClusterWatcher(kubeconfig)
	if err != nil {
		slog.Error("Failed to create cluster watcher", "error", err)
		os.Exit(1)
	}

	// Without a login there is no user to make changes as.
	ownAccount := devmode || viper.GetBool("cluster.write_with_own_account")
	if env := os.Getenv("CHIHIRO_WRITE_WITH_OWN_ACCOUNT"); env != "" && !devmode {
		ownAccount = parseBool(env)
	}
	clusterManager := cluster.NewManager(clusterWatcher.GetClient(), clusterWatcher.GetClusterGVR(), clusterWatcher.GetConfig(), ownAccount)

	redisAddr := getEnvOrConfig("CHIHIRO_REDIS_ADDR", "redis.addr", "localhost:6379")
	redisUsername := getEnvOrConfig("CHIHIRO_REDIS_USERNAME", "redis.username", "")
	redisPassword := getEnvOrConfig("CHIHIRO_REDIS_PASSWORD", "redis.password", "")
	sessionTTL := getEnvOrConfigInt("CHIHIRO_SESSION_TTL", "redis.session_ttl", 3600)

	var sessionStore sessions.Store

	if devmode {
		slog.Info("Using cookie-based session store (devmode, no Redis required)")
		sessionStore = sessions.NewCookieStore([]byte(authConfig.SessionKey))
	} else {
		slog.Info("Redis configuration", "addr", redisAddr, "username", redisUsername, "session_ttl", sessionTTL)
		slog.Info("Connecting to Redis for session storage")

		redisClient := redis.NewClient(&redis.Options{
			Addr:     redisAddr,
			Username: redisUsername,
			Password: redisPassword,
		})

		if _, err := redisClient.Ping(context.Background()).Result(); err != nil {
			slog.Error("Could not connect to Redis", "error", err)
			os.Exit(1)
		}
		redisClient.Close()

		sealed, err := auth.NewSealedSessions(authConfig.SessionKey)
		if err != nil {
			slog.Error("Could not set up session encryption", "error", err)
			os.Exit(1)
		}
		store, err := redistore.NewRediStore(10, "tcp", redisAddr, redisUsername, redisPassword, []byte(authConfig.SessionKey))
		if err != nil {
			slog.Error("Could not create Redis session store", "error", err)
			os.Exit(1)
		}
		store.SetSerializer(sealed)
		sessionStore = store
	}

	defer func() {
		if closer, ok := sessionStore.(interface{ Close() error }); ok {
			if err := closer.Close(); err != nil {
				slog.Error("Failed to close session store cleanly", "error", err)
			}
		}
	}()

	if cs, ok := sessionStore.(*redistore.RediStore); ok {
		cs.SetMaxAge(sessionTTL)
		// The default 4096 bytes are too few for a session holding an ID token.
		cs.SetMaxLength(32768)
		cs.Options.Path = "/"
		cs.Options.MaxAge = sessionTTL
		cs.Options.HttpOnly = true
		secureCookies := strings.HasPrefix(strings.ToLower(authConfig.RedirectURL), "https://")
		if env := os.Getenv("CHIHIRO_SESSION_SECURE"); env != "" {
			secureCookies = parseBool(env)
		} else if viper.IsSet("session.secure") {
			secureCookies = viper.GetBool("session.secure")
		}
		cs.Options.Secure = secureCookies
		cs.Options.SameSite = http.SameSiteLaxMode
		slog.Info("Session cookie security configured", "secure", secureCookies)
	} else if cs, ok := sessionStore.(*sessions.CookieStore); ok {
		cs.Options.Path = "/"
		cs.Options.HttpOnly = true
		cs.Options.SameSite = http.SameSiteLaxMode
		slog.Info("Cookie session store configured (devmode)")
	}

	slog.Info("Session store initialized successfully")

	var authMiddleware *auth.Middleware
	if devmode {
		authMiddleware = auth.NewDevModeMiddleware()
	} else {
		oidcProvider, err := auth.NewOIDCProvider(&authConfig, sessionStore)
		if err != nil {
			slog.Error("Failed to create OIDC provider", "error", err)
			os.Exit(1)
		}
		authMiddleware = auth.NewMiddleware(oidcProvider)
	}

	srv := server.NewServer(clusterWatcher, clusterManager, authMiddleware, devmode, Version, Commit)
	defer srv.Close()

	// Opt-in Sveltos integration: surface add-on deployment status from
	// Sveltos ClusterSummaries on each cluster card. Enabled before the
	// cluster watcher starts so the initial cluster list already carries it.
	sveltosEnabled := viper.GetBool("sveltos.enabled")
	if env := os.Getenv("CHIHIRO_SVELTOS_ENABLED"); env != "" {
		sveltosEnabled = parseBool(env)
	}
	slog.Info("Sveltos integration", "enabled", sveltosEnabled)
	if sveltosEnabled {
		clusterWatcher.EnableSveltos()
		sveltos.NewWatcher(clusterWatcher.GetClient(), clusterWatcher.GetResolver(), clusterWatcher.SetSveltosStatus).Start(ctx)
	}

	terminals := setupTerminals(ctx, srv, clusterWatcher, authConfig.IssuerURL)

	watcher.WarnAboutExcessRights(ctx, clusterWatcher.GetConfig(), ownAccount)
	if devmode {
		// A developer's kubeconfig may start a program to sign in.
		slog.Info("Process not locked down in devmode")
	} else if err := lockdown.Apply(); err != nil {
		slog.Warn("Could not lock the process down, it could still start programs and change files", "error", err)
	} else {
		slog.Info("Process locked down: it can no longer start programs or change files")
	}

	clusterWatcher.Start(ctx)

	address := fmt.Sprintf("%s:%d", host, port)

	httpServer := &http.Server{
		Addr:         address,
		Handler:      srv.Router(),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		slog.Info("Starting cluster watcher server", "address", address, "dashboard_url", fmt.Sprintf("http://%s", address))
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Server failed to start", "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	slog.Info("Shutting down server...")
	cancel()
	if terminals != nil {
		terminals.Wait()
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		slog.Error("Server forced to shutdown", "error", err)
		os.Exit(1)
	}

	slog.Info("Server exited successfully")
}

// setupTerminals enables the browser terminals when an image is configured. An
// image without a tag gets this build's own commit: both are built together.
func setupTerminals(ctx context.Context, srv *server.Server, w *watcher.ClusterWatcher, issuer string) *terminal.Manager {
	image := getEnvOrConfig("CHIHIRO_TERMINAL_IMAGE", "terminal.image", "")
	if image == "" {
		slog.Info("Browser terminals disabled: no terminal image configured")
		return nil
	}
	if !strings.Contains(image[strings.LastIndex(image, "/")+1:], ":") {
		image += ":" + Commit[:min(8, len(Commit))]
	}
	namespace := getEnvOrConfig("CHIHIRO_TERMINAL_NAMESPACE", "terminal.namespace", "chihiro-terminal")
	manager, err := terminal.NewManager(w.GetConfig(), namespace, image)
	if err != nil {
		slog.Error("Browser terminals disabled", "error", err)
		return nil
	}
	srv.EnableTerminals(ctx, manager, issuer)
	slog.Info("Browser terminals enabled", "namespace", namespace, "image", image)
	return manager
}

// parseBool interprets common truthy string values (1, t, true, yes, on)
// case-insensitively. Unrecognized values are treated as false.
func parseBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func getEnvOrConfig(envKey, configKey, defaultValue string) string {
	if env := os.Getenv(envKey); env != "" {
		return env
	}
	if val := viper.GetString(configKey); val != "" {
		return val
	}
	return defaultValue
}

func getEnvOrConfigInt(envKey, configKey string, defaultValue int) int {
	if env := os.Getenv(envKey); env != "" {
		if val, err := strconv.Atoi(env); err == nil {
			return val
		}
	}
	if val := viper.GetInt(configKey); val != 0 {
		return val
	}
	return defaultValue
}
