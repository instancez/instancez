package http

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/instancez/instancez/internal/domain"
)

const (
	realtimeDepsKey = "realtime_deps"
	dispatchBudget  = 3 * time.Second
)

// captureMaxChanges returns the per-tx change cap, or 0 when the request must not capture.
func captureMaxChanges(rd *RealtimeDeps, cfg *domain.Config, method string, rpc bool) int {
	if rd == nil || !rd.Enabled || cfg == nil {
		return 0
	}
	write := method != http.MethodGet && method != http.MethodHead
	if !write {
		return 0
	}
	if !rpc {
		any := false
		for _, t := range cfg.Tables {
			if t.RealtimeEnabled() {
				any = true
				break
			}
		}
		if !any {
			return 0
		}
	}
	return cfg.Realtime.EffectiveLimits().MaxChangesPerTx
}

// realtimeCapture marks write requests so their transactions buffer row changes.
func (h *CRUDHandler) realtimeCapture() gin.HandlerFunc {
	return func(c *gin.Context) {
		rpc := c.Param("name") != "" && c.Param("table") == ""
		if n := captureMaxChanges(h.realtime, h.config(), c.Request.Method, rpc); n > 0 {
			c.Set(realtimeDepsKey, h.realtime)
			c.Request = c.Request.WithContext(domain.WithRealtimeCapture(c.Request.Context(), n))
		}
		c.Next()
	}
}

// realtimeCommit drains the change buffer, commits, then dispatches; replaces finishTx on capture paths.
func realtimeCommit(c *gin.Context, ctx context.Context, tx domain.Tx, prefer string) bool {
	_, capturing := domain.RealtimeCaptureFromContext(ctx)
	drainer, canDrain := tx.(domain.CaptureDrainer)
	if !capturing || !canDrain || prefer == "rollback" {
		return finishTx(c, tx, ctx, prefer)
	}
	rows, gens, err := drainer.DrainCapture(ctx)
	if err != nil {
		problemJSON(c, 500, "internal", "Transaction commit failed")
		return false
	}
	if err := tx.Commit(ctx); err != nil {
		problemJSON(c, 500, "internal", "Transaction commit failed")
		return false
	}
	if len(rows) > 0 {
		dispatchCaptured(c, rows, gens)
	}
	return true
}

func dispatchCaptured(c *gin.Context, rows []domain.Captured, gens []domain.Gen) {
	v, _ := c.Get(realtimeDepsKey)
	rd, _ := v.(*RealtimeDeps)
	if rd == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), dispatchBudget)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("realtime dispatch panic", "panic", r)
		}
	}()
	if rd.Dispatcher != nil {
		rd.Dispatcher.Dispatch(ctx, rows, gens)
	}
	if rd.Engine != nil {
		rd.Engine.MaybeSweep(ctx)
	}
}
