package http

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
)

// newRTFromEnv builds test deps through the production builder from an env map.
func newRTFromEnv(env map[string]string, db domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, logger *slog.Logger) (*RealtimeDeps, error) {
	rs, err := realtime.SettingsFromEnv(func(k string) string { return env[k] })
	if err != nil {
		return nil, err
	}
	return NewRealtime(rs, db, km, cfg, logger), nil
}

// sweepingRD has an engine that calls onSweep on its first database begin; inline sets Lambda-style request sweeps.
func sweepingRD(inline bool, onSweep func()) *RealtimeDeps {
	var once sync.Once
	db := domain.RequestDB{Database: &stubDB{beginFn: func(context.Context) (domain.Tx, error) {
		once.Do(onSweep)
		return &stubTx{}, nil
	}}}
	return &RealtimeDeps{
		Enabled: true, DispatchTimeout: time.Second,
		Engine: engine.New(engine.Deps{DB: db, InlineSweep: inline}),
	}
}
