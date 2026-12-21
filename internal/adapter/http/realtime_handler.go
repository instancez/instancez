package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
	"github.com/instancez/instancez/internal/realtime/gateway"
)

const maxRealtimeBody = 16 << 20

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
	inlineSweep     bool
	restRate        restLimiter
}

// RealtimeParts are the built pieces NewRealtimeDeps assembles.
type RealtimeParts struct {
	Engine                 *engine.Engine
	Hub                    *gateway.Hub            // nil when the gateway is remote
	Async                  *engine.AsyncDispatcher // nil in sync mode
	Secret, PreviousSecret string
	DispatchTimeout        time.Duration
	LeaseEvery             time.Duration
	InlineSweep            bool
}

// NewRealtimeDeps wires enabled realtime deps; the dispatcher is Async when set, else the engine.
func NewRealtimeDeps(p RealtimeParts) *RealtimeDeps {
	r := &RealtimeDeps{
		Engine: p.Engine, Hub: p.Hub, Secret: p.Secret, PreviousSecret: p.PreviousSecret, Enabled: true,
		async: p.Async, DispatchTimeout: p.DispatchTimeout, leaseEvery: p.LeaseEvery, inlineSweep: p.InlineSweep,
	}
	switch {
	case p.Async != nil:
		r.Dispatcher = p.Async
	case p.Engine != nil:
		r.Dispatcher = p.Engine
	}
	return r
}

// maybeSweep sweeps in the request only in Lambda, where no background sweeper runs.
func (r *RealtimeDeps) maybeSweep(ctx context.Context) {
	if r.inlineSweep && r.Engine != nil {
		r.Engine.MaybeSweep(ctx)
	}
}

// startSweeper runs the engine's background sweeper until the returned stop func is called.
func (r *RealtimeDeps) startSweeper() (stop func()) {
	if r == nil || r.inlineSweep || r.Engine == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Engine.RunSweeper(ctx) }()
	return func() { cancel(); <-done }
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
