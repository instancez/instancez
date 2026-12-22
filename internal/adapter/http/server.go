// Package http implements the HTTP adapter (handlers, middleware, routing).
package http

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	otelpkg "github.com/instancez/instancez/internal/adapter/otel"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/config"
	"github.com/instancez/instancez/internal/domain"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// Server wraps the gin engine and HTTP server.
type Server struct {
	engine     *gin.Engine
	httpServer *http.Server
	cfg        *domain.Config
	logger     *slog.Logger
	db         domain.Database
	devMode    bool
	realtime   *RealtimeDeps
	leaseMu    sync.Mutex
	stopLeases func()
	shutDown   bool
}

// ServerDeps holds all dependencies for the HTTP server.
//
// DB must be a domain.RequestDB (the per-request authenticator pool). The
// distinct named type prevents callers from accidentally passing the
// privileged owner pool — that's a compile error.
type ServerDeps struct {
	Config          *domain.Config
	DB              domain.RequestDB
	OwnerDB         domain.OwnerDB // privileged pool used for migrations from the dashboard
	Logger          *slog.Logger
	OTelLogHandler  slog.Handler // OTLP slog bridge (nil when OTel is off); lets dev export per-request logs
	DevMode         bool
	Email           domain.EmailSender
	Storage         domain.ObjectStore
	JWTKeys         *app.JWTKeyManager // signing/verification keys (managed in DB)
	ConfigPath      string             // path to instancez.yaml (for dashboard config editing)
	DashboardAssets fs.FS              // embedded SPA assets (nil in dev mode)

	DashboardMode  DashboardMode            // disabled | readonly | readwrite
	ConfigSource   config.Source            // for the watch + admin PUT
	DriftFn        func() *app.DriftTracker // engine drift state (live closure; nil before Start)
	ConfigFn       func() *domain.Config    // engine running config (lastGood when drifted)
	UpdateConfigFn func(*domain.Config)     // called after a successful PUT so GET reflects it immediately

	DotenvWritable bool   // true → PUT /config/dotenv is enabled
	DotenvPath     string // path to the .env file to write

	FunctionRuntime domain.FunctionRuntime // nil → /functions/v1 returns 501

	Realtime *RealtimeDeps // nil or disabled → /realtime/v1/* returns 404
}

// NewServer creates a new HTTP server with all routes mounted.
func NewServer(deps ServerDeps) *Server {
	// ReleaseMode even in dev: DebugMode's only real payload is the ~140-line
	// route table it dumps to stderr at startup, which drowns the dev banner.
	// We run our own requestLogger, so gin's debug logging buys us nothing.
	// ponytail: if the route table is ever wanted back, flip this on --verbose.
	gin.SetMode(gin.ReleaseMode)

	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(apiDeadline(deps.Config.Server.Timeouts.Request))
	r.Use(requestIDMiddleware())
	r.Use(statementTimeout(deps.Config))
	r.Use(requestLogger(deps.Logger, deps.DevMode, deps.OTelLogHandler))

	s := &Server{
		engine:   r,
		cfg:      deps.Config,
		logger:   deps.Logger,
		db:       deps.DB.Database,
		devMode:  deps.DevMode,
		realtime: deps.Realtime,
	}

	// Metrics middleware
	r.Use(metricsMiddleware())

	liveCfg := func() *domain.Config {
		if deps.ConfigFn != nil {
			if c := deps.ConfigFn(); c != nil {
				return c
			}
		}
		return deps.Config
	}

	// CORS
	r.Use(corsMiddleware(func() domain.CORS { return liveCfg().Server.CORS }, deps.DevMode))

	// Body size limit
	r.Use(bodySizeLimit(func() string { return liveCfg().Server.MaxBodySize }))

	// Health endpoints are unauthenticated (load balancer / orchestrator
	// probes). /metrics exposes request/latency internals, so it sits behind
	// the same admin key as /_admin/*.
	r.GET("/live", s.handleLive)
	r.GET("/health", s.handleHealth)
	r.GET("/ready", s.handleReady)
	r.GET("/metrics", adminKeyAuth(), handleMetrics)

	// Root router group — all handlers mount on absolute paths like /auth/v1
	// and /rest/v1.
	root := r.Group("")

	// Auth endpoints at /auth/v1/* (GoTrue-compatible, consumed by supabase-js)
	if deps.Config.Auth != nil {
		authHandler := NewAuthHandler(deps)
		authHandler.Mount(root)
	}

	// Table CRUD at /rest/v1/* (PostgREST-compatible)
	crudHandler := NewCRUDHandler(deps)
	crudHandler.Mount(root)

	// Code functions at /functions/v1/:name. apiKeyOptional (not apiKeyGuard) so
	// keyless webhook senders get in, but a present-but-bad key is still 401'd;
	// per-function auth_required gates the rest.
	functionsV1 := root.Group("/functions/v1")
	functionsV1.Use(apiKeyOptional(deps.JWTKeys))
	functionsV1.Use(jwtAuth(deps.JWTKeys, false))
	NewFunctionsHandler(deps.FunctionRuntime).Mount(functionsV1)

	// Storage endpoints — supabase-js compatible at /storage/v1/*,
	// plus serverless-friendly presigned URL endpoints at /storage/<bucket>/*.
	if len(deps.Config.Storage) > 0 && deps.Storage != nil {
		storageV1 := NewStorageV1Handler(deps)
		storageV1.Mount(root)

		storageHandler := NewStorageHandler(deps)
		storageHandler.Mount(root)
	}

	deps.Realtime.mount(root, deps.Logger)

	// Admin endpoints at /_admin/*, gated by adminKeyAuth.
	NewAdminHandler(deps).Mount(root)

	// Dashboard SPA
	MountDashboard(r, deps.DashboardAssets, deps.DevMode, deps.DashboardMode)

	return s
}

// Handler returns the underlying gin engine as an http.Handler so callers
// (typically tests) can serve it with httptest.NewServer.
func (s *Server) Handler() http.Handler {
	return s.engine
}

// apiDeadline bounds body reads and response writes on the JSON APIs; streaming routes are exempt.
func apiDeadline(timeout string) gin.HandlerFunc {
	d, _ := time.ParseDuration(timeout)
	return func(c *gin.Context) {
		p := c.Request.URL.Path
		if d > 0 && (strings.HasPrefix(p, "/rest/v1/") || strings.HasPrefix(p, "/auth/v1/")) {
			rc := http.NewResponseController(c.Writer)
			deadline := time.Now().Add(d)
			_ = rc.SetReadDeadline(deadline)
			_ = rc.SetWriteDeadline(deadline)
		}
		c.Next()
	}
}

// buildHTTPServer constructs the net/http server with connection timeouts.
// IdleTimeout must stay below 350s: instancez deploys behind L4 load
// balancers (AWS NLB) that silently expire idle flows at 350s, and the
// server closing first avoids client-visible RSTs on keepalive reuse.
// ReadHeaderTimeout bounds slowloris-style partial-header holds, which an
// L4 balancer passes straight through.
func buildHTTPServer(port int, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           handler,
		IdleTimeout:       300 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
	}
}

// Start begins listening. Blocks until the server is stopped.
func (s *Server) Start() error {
	var handler http.Handler = s.engine
	if otelpkg.Enabled() {
		// Server span per request; picks up an inbound traceparent and roots
		// the trace that the DB/HTTP/S3 child spans attach to.
		handler = otelhttp.NewHandler(handler, "instancez.http")
	}
	s.httpServer = buildHTTPServer(s.cfg.Server.Port, handler)
	s.beginLeases()

	// In dev the human banner already prints the API URL, so keep this to the
	// debug stream; in prod it's part of the single JSON startup record.
	if s.devMode {
		s.logger.Debug("HTTP server listening", "addr", s.httpServer.Addr)
	} else {
		s.logger.Info("HTTP server listening", "addr", s.httpServer.Addr)
	}
	if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("http server: %w", err)
	}
	return nil
}

// beginLeases starts the in-process hub's lease loop and the background sweeper unless Shutdown already ran.
func (s *Server) beginLeases() {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	if !s.shutDown {
		stopLeases, stopSweeper := s.realtime.startLeases(), s.realtime.startSweeper()
		s.stopLeases = func() { stopLeases(); stopSweeper() }
	}
}

// Shutdown gracefully stops the server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.leaseMu.Lock()
	s.shutDown = true
	if s.stopLeases != nil {
		s.stopLeases()
		s.stopLeases = nil
	}
	s.leaseMu.Unlock()
	s.realtime.closeDispatch(ctx)
	s.realtime.drain(ctx)
	if s.httpServer == nil {
		return nil
	}
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) handleLive(c *gin.Context) {
	c.JSON(200, gin.H{"status": "ok"})
}

func (s *Server) handleHealth(c *gin.Context) {
	c.JSON(200, gin.H{"status": "ok"})
}

func (s *Server) handleReady(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()

	if err := s.db.Ping(ctx); err != nil {
		c.JSON(503, gin.H{"status": "unavailable", "detail": "database not reachable"})
		return
	}
	c.JSON(200, gin.H{"status": "ok"})
}
