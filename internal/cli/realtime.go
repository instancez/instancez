package cli

import (
	"context"
	"log/slog"
	"os"

	instancezhttp "github.com/instancez/instancez/internal/adapter/http"
	"github.com/instancez/instancez/internal/adapter/postgres"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

// newRealtime builds realtime deps on their own lazy pool; the returned func closes it.
func newRealtime(ctx context.Context, rs realtime.Settings, authDB domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, logger *slog.Logger) (*instancezhttp.RealtimeDeps, func(), error) {
	db, closeFn := authDB, func() {}
	if rs.Enabled {
		pool, err := postgres.NewRealtime(ctx, authDB, rs.DBPoolMax)
		if err != nil {
			return nil, nil, err
		}
		db, closeFn = pool, func() { _ = pool.Close() }
	}
	rd, err := instancezhttp.NewRealtimeFromEnv(ctx, os.Getenv, rs, db, km, cfg, logger)
	if err != nil {
		closeFn()
		return nil, nil, err
	}
	return rd, closeFn, nil
}
