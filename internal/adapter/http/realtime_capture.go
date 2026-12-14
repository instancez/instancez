package http

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
)

const (
	realtimeDepsKey = "realtime_deps"
	dispatchBudget  = 3 * time.Second
	noDrainerLogGap = int64(time.Minute)
)

var lastNoDrainerLog atomic.Int64

// captureNeeds is the per-config answer to "can a write here produce realtime changes".
type captureNeeds struct {
	cfg  *domain.Config
	crud bool
	rpc  bool
}

// ponytail: rpcs reaching realtime.* through other functions are not detected.
func newCaptureNeeds(cfg *domain.Config) *captureNeeds {
	crud := slices.ContainsFunc(slices.Collect(maps.Values(cfg.Tables)), domain.Table.RealtimeEnabled)
	rpc := crud || slices.ContainsFunc(slices.Collect(maps.Values(cfg.RPC)), func(f domain.Function) bool {
		return strings.Contains(f.Body, "realtime.")
	})
	return &captureNeeds{cfg: cfg, crud: crud, rpc: rpc}
}

// needsFor returns the cached decision for cfg, recomputing only when the config changed.
func (h *CRUDHandler) needsFor(cfg *domain.Config) *captureNeeds {
	if n := h.captures.Load(); n != nil && n.cfg == cfg {
		return n
	}
	n := newCaptureNeeds(cfg)
	h.captures.Store(n)
	return n
}

// captureMaxChanges returns the per-tx change cap, or 0 when the request must not capture.
func captureMaxChanges(rd *RealtimeDeps, cfg *domain.Config, needed bool, method string) int {
	if rd == nil || !rd.Enabled || !needed || method == http.MethodGet || method == http.MethodHead {
		return 0
	}
	return cfg.Realtime.EffectiveLimits().MaxChangesPerTx
}

// realtimeCapture marks write requests so their transactions buffer row changes.
func (h *CRUDHandler) realtimeCapture() gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := h.config()
		needs := h.needsFor(cfg)
		needed := needs.crud
		if c.Param("name") != "" && c.Param("table") == "" {
			needed = needs.rpc
		}
		if n := captureMaxChanges(h.realtime, cfg, needed, c.Request.Method); n > 0 {
			c.Set(realtimeDepsKey, h.realtime)
			c.Request = c.Request.WithContext(domain.WithRealtimeCapture(c.Request.Context(), n))
		}
		c.Next()
	}
}

// realtimeCommit drains the change buffer, commits, then dispatches; replaces finishTx on capture paths.
func realtimeCommit(c *gin.Context, ctx context.Context, tx domain.Tx, prefer string) bool {
	_, capturing := domain.RealtimeCaptureFromContext(ctx)
	if !capturing || prefer == "rollback" {
		return finishTx(c, tx, ctx, prefer)
	}
	drainer, canDrain := tx.(domain.CaptureDrainer)
	if !canDrain {
		warnNoDrainer()
		return finishTx(c, tx, ctx, prefer)
	}
	rows, gens, err := drainer.DrainCapture(ctx)
	var skipped *domain.DrainSkipped
	if errors.As(err, &skipped) {
		slog.Warn("realtime drain failed, committing the write without dispatch", "err", skipped.Err)
		realtime.Default.Inc("instancez_realtime_drain_errors_total")
		rows, gens, err = nil, nil, nil
	}
	if err != nil {
		problemJSON(c, 500, "internal", "Transaction commit failed")
		return false
	}
	if err := tx.Commit(ctx); err != nil {
		problemJSON(c, 500, "internal", "Transaction commit failed")
		return false
	}
	afterCommit(c, rows, gens)
	return true
}

func warnNoDrainer() {
	now := time.Now().UnixNano()
	if last := lastNoDrainerLog.Load(); now-last >= noDrainerLogGap && lastNoDrainerLog.CompareAndSwap(last, now) {
		slog.Warn("realtime capture is on but the transaction cannot drain; changes are not dispatched")
	}
}

// afterCommit dispatches the drained rows, then runs the throttled sweep; it never fails the write.
func afterCommit(c *gin.Context, rows []domain.Captured, gens []domain.Gen) {
	v, _ := c.Get(realtimeDepsKey)
	rd, _ := v.(*RealtimeDeps)
	if rd == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), dispatchBudget)
	defer cancel()
	if host, err := realtime.NormalizeServeHost(c.Request.Host); err == nil {
		ctx = engine.WithHost(ctx, host)
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("realtime dispatch panic", "panic", r)
		}
	}()
	if len(rows) > 0 && rd.Dispatcher != nil {
		rd.Dispatcher.Dispatch(ctx, rows, gens)
	}
	rd.maybeSweep(ctx)
}
