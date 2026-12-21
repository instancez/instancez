package cli

import (
	"context"
	"log/slog"

	instancezhttp "github.com/instancez/instancez/internal/adapter/http"
	"github.com/instancez/instancez/internal/adapter/postgres"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

// newRealtime builds realtime deps on their own lazy pool; the returned func closes it.
func newRealtime(ctx context.Context, rs realtime.Settings, authDB domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, logger *slog.Logger) (*instancezhttp.RealtimeDeps, func(), error) {
	if !rs.Enabled {
		return &instancezhttp.RealtimeDeps{}, func() {}, nil
	}
	pool, err := postgres.NewRealtime(ctx, authDB, rs.DBPoolMax)
	if err != nil {
		return nil, nil, err
	}
	return instancezhttp.NewRealtime(rs, pool, km, cfg, logger), func() { _ = pool.Close() }, nil
}
