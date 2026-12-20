package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
	"github.com/instancez/instancez/internal/realtime/gateway"
)

const (
	maxRealtimeBody  = 16 << 20
	noSecretLogEvery = time.Minute
)

// RealtimeDeps is the serve-side realtime wiring: the engine, plus an in-process hub unless a remote gateway is declared.
type RealtimeDeps struct {
	Engine          *engine.Engine
	Hub             *gateway.Hub // nil when INSTANCEZ_REALTIME_GATEWAY_URL is set
	Secret          string
	PreviousSecret  string
	Enabled         bool
	Dispatcher      domain.Dispatcher
	async           *engine.AsyncDispatcher // nil in sync mode
	DispatchTimeout time.Duration
	leaseEvery      time.Duration
	onHubDrain      func()
	sweeper         func(context.Context)
	restRate        restLimiter
}

func (r *RealtimeDeps) maybeSweep(ctx context.Context) {
	switch {
	case r.sweeper != nil:
		r.sweeper(ctx)
	case r.Engine != nil:
		r.Engine.MaybeSweep(ctx)
	}
}

// leaseInterval renews at a third of the TTL, falling back to the default when it is unset.
func leaseInterval(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		ttl = realtime.DefaultLeaseTTL
	}
	return ttl / 3
}

// NewRealtimeFromEnv reads the INSTANCEZ_REALTIME_* env and builds the engine and, when no remote gateway is declared, the in-process hub.
func NewRealtimeFromEnv(_ context.Context, getenv func(string) string, rs realtime.Settings, db domain.RequestDB, keys *app.JWTKeyManager, cfg func() *domain.Config, logger *slog.Logger) (*RealtimeDeps, error) {
	if !rs.Enabled {
		return &RealtimeDeps{}, nil
	}
	rd := &RealtimeDeps{
		Enabled:        true,
		Secret:         getenv("INSTANCEZ_REALTIME_GATEWAY_SECRET"),
		PreviousSecret: getenv("INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS"),

		DispatchTimeout: rs.DispatchTimeout,
		leaseEvery:      leaseInterval(rs.LeaseTTL),
	}
	gatewayURL := strings.TrimSpace(getenv("INSTANCEZ_REALTIME_GATEWAY_URL"))
	if gatewayURL != "" {
		if strings.TrimSpace(rd.Secret) == "" {
			return nil, errors.New("INSTANCEZ_REALTIME_GATEWAY_URL needs INSTANCEZ_REALTIME_GATEWAY_SECRET: without it the gateway cannot reach this server")
		}
		if u, err := url.Parse(gatewayURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("INSTANCEZ_REALTIME_GATEWAY_URL: want an http(s) URL, got %q", gatewayURL)
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	deps := engine.Deps{
		DB: db, Keys: keys, Config: cfg, Caps: rs.Caps, Logger: logger, Metrics: realtime.Default,
		Remote:   remoteSender(rd.Secret, logger),
		LeaseTTL: rs.LeaseTTL, SweepEvery: rs.SweepEvery, BindingCacheTTL: rs.BindingCacheTTL,
	}
	if gatewayURL != "" {
		logger.Info("realtime gateway is remote", "url", gatewayURL)
		rd.Engine = engine.New(deps)
		rd.startDispatch(rs, logger)
		return rd, nil
	}
	port := 0
	if c := cfg(); c != nil {
		port = c.Server.Port
	}
	advertise := strings.TrimRight(getenv("INSTANCEZ_REALTIME_ADVERTISE_URL"), "/")
	if advertise == "" {
		advertise = fmt.Sprintf("http://%s:%d", realtime.FirstNonLoopbackIP(), port)
	}
	ref := realtime.GatewayRef{ID: "gw-" + realtime.NewConnID(), Boot: realtime.NewBoot(), URL: advertise + "/realtime/v1/_send"}
	up := &localUpstream{}
	rd.Hub = gateway.NewHub(gateway.Config{
		Ref: ref, Upstream: up, Hosts: realtime.HostPolicy{Open: true, Loose: true}, SingleProject: true, Logger: logger, Metrics: realtime.Default,
		HeartbeatTimeout: rs.Gateway.HeartbeatTimeout, IdleTimeout: rs.Gateway.IdleTimeout, OutboundQueue: rs.Gateway.OutboundQueue,
	})
	deps.Local, deps.LocalSender = ref, rd.Hub
	rd.Engine = engine.New(deps)
	rd.startDispatch(rs, logger)
	up.eng = rd.Engine
	return rd, nil
}

// startDispatch sets the dispatcher: the engine itself in sync mode, else a sharded async queue in front of it.
func (r *RealtimeDeps) startDispatch(rs realtime.Settings, logger *slog.Logger) {
	r.Dispatcher = r.Engine
	if !rs.DispatchAsync {
		return
	}
	workers := max(1, min(4, rs.DBPoolMax/2))
	r.async = engine.NewAsyncDispatcher(r.Engine, r.maybeSweep, workers, rs.DispatchQueue, rs.DispatchBatch, r.Engine.MaxChangesPerTx, rs.DispatchTimeout, logger, realtime.Default)
	r.Dispatcher = r.async
}

// closeDispatch drains queued dispatches within half the remaining budget.
func (r *RealtimeDeps) closeDispatch(ctx context.Context) {
	if r == nil || r.async == nil {
		return
	}
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(dl)/2)
		defer cancel()
	}
	if err := r.async.Close(ctx); err != nil {
		slog.Warn("realtime dispatch queue did not drain before shutdown", "err", err)
	}
}

// localUpstream hands the in-process hub's forwards straight to the engine.
type localUpstream struct{ eng *engine.Engine }

func (u *localUpstream) Event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	return u.eng.Event(ctx, ev)
}

func (u *localUpstream) Lease(ctx context.Context, r realtime.LeaseReq) (realtime.LeaseResp, error) {
	return u.eng.Lease(ctx, r)
}

func remoteSender(secret string, logger *slog.Logger) realtime.Sender {
	if secret != "" {
		return &realtime.HTTPSender{Secret: secret}
	}
	return &noSecretSender{logger: logger}
}

// noSecretSender fails cross-replica sends when no gateway secret is configured; the engine counts the error.
type noSecretSender struct {
	logger  *slog.Logger
	lastLog atomic.Int64
}

func (s *noSecretSender) Send(context.Context, string, realtime.Batch) (realtime.SendResp, error) {
	if realtime.LogEvery(&s.lastLog, noSecretLogEvery) {
		s.logger.Error("realtime send to another gateway needs INSTANCEZ_REALTIME_GATEWAY_SECRET", "reason", "unauthorized")
	}
	return realtime.SendResp{}, &realtime.StatusError{Code: http.StatusUnauthorized}
}

// startLeases renews the in-process hub's leases until the returned stop func is called.
func (r *RealtimeDeps) startLeases() (stop func()) {
	if r == nil || r.Hub == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Hub.RunLeases(ctx, r.leaseEvery) }()
	return func() { cancel(); <-done }
}

// drain closes the hub's sockets with 1001, spread over half the remaining shutdown budget.
func (r *RealtimeDeps) drain(ctx context.Context) {
	if r != nil && r.onHubDrain != nil {
		r.onHubDrain()
	}
	if r == nil || r.Hub == nil {
		return
	}
	var spread time.Duration
	if dl, ok := ctx.Deadline(); ok {
		spread = time.Until(dl) / 2
	}
	r.Hub.Drain(ctx, spread)
}

func (r *RealtimeDeps) mount(root *gin.RouterGroup, logger *slog.Logger) {
	if r == nil || !r.Enabled {
		return
	}
	g := root.Group("/realtime/v1")
	if r.Hub != nil {
		g.GET("/websocket", gin.WrapF(r.Hub.ServeWS))
	}
	r.mountBroadcast(g, logger)
	if r.Secret == "" {
		return
	}
	secrets := []string{r.Secret, r.PreviousSecret}
	auth := func(c *gin.Context) {
		if !gateway.AnyEqual(gateway.Bearer(c.Request), secrets) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		}
	}
	g.POST("/_events", auth, func(c *gin.Context) {
		var ev realtime.Event
		if !readContract(c, &ev, &ev.Host) {
			return
		}
		res, err := r.Engine.Event(c.Request.Context(), ev)
		respond(c, logger, "event", ev.Host, res, err)
	})
	g.POST("/_lease", auth, func(c *gin.Context) {
		var req realtime.LeaseReq
		if !readContract(c, &req, &req.Host) {
			return
		}
		res, err := r.Engine.Lease(c.Request.Context(), req)
		respond(c, logger, "lease", req.Host, res, err)
	})
	if r.Hub != nil {
		g.POST("/_send", auth, func(c *gin.Context) {
			var b realtime.Batch
			if !readContract(c, &b, &b.Host) {
				return
			}
			res, err := r.Hub.Send(c.Request.Context(), "", b)
			respond(c, logger, "send", b.Host, res, err)
		})
	}
}

// readContract decodes the body into dst and validates the host; the version is checked downstream.
func readContract(c *gin.Context, dst any, host *string) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxRealtimeBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request too large"})
		} else {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "bad request"})
		}
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "bad request"})
		return false
	}
	h, err := realtime.NormalizeServeHost(*host)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid host"})
		return false
	}
	*host = h
	return true
}

func abortVersion(c *gin.Context) {
	c.Abort()
	c.Data(http.StatusBadRequest, "application/json", []byte(`{"error":"unsupported contract version","v":1}`))
}

func respond(c *gin.Context, logger *slog.Logger, what, host string, res any, err error) {
	switch {
	case errors.Is(err, realtime.ErrContractVersion):
		abortVersion(c)
	case err != nil && c.Request.Context().Err() != nil:
		logger.Debug("realtime "+what+" canceled", "host", host)
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	case err != nil:
		logger.Warn("realtime "+what+" failed", "host", host, "reason", "engine_error", "error_type", fmt.Sprintf("%T", err))
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	default:
		c.JSON(http.StatusOK, res)
	}
}
