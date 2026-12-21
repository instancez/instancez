package http

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
)

// newTestRealtime builds deps through the production builder; mut tweaks the default settings.
func newTestRealtime(t testing.TB, db domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, mut ...func(*realtime.Settings)) *RealtimeDeps {
	t.Helper()
	rs, err := realtime.SettingsFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mut {
		m(&rs)
	}
	return NewRealtime(rs, db, km, cfg, slog.New(slog.DiscardHandler))
}

// newRTFromEnv builds test deps from an env map.
func newRTFromEnv(getenv func(string) string, db domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, logger *slog.Logger) (*RealtimeDeps, error) {
	rs, err := realtime.SettingsFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	return NewRealtime(rs, db, km, cfg, logger), nil
}

// sweepingRD has an engine whose dead-row sweeps call onSweep; inline sets Lambda-style request sweeps.
func sweepingRD(inline bool, onSweep func()) *RealtimeDeps {
	tx := &stubTx{queryFn: func(_ context.Context, q string, _ ...any) ([]map[string]any, error) {
		if strings.Contains(q, "g.id IS NULL") {
			onSweep()
		}
		return nil, nil
	}}
	db := domain.RequestDB{Database: &stubDB{beginFn: func(context.Context) (domain.Tx, error) { return tx, nil }}}
	return &RealtimeDeps{
		Enabled: true, DispatchTimeout: time.Second,
		Engine: engine.New(engine.Deps{DB: db, InlineSweep: inline}),
	}
}
