//go:build integration

package http_test

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	instancezhttp "github.com/instancez/instancez/internal/adapter/http"
	"github.com/instancez/instancez/internal/config"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

type captureSource struct{ written []byte }

func (s *captureSource) Load(context.Context) (*domain.Config, error) { return nil, nil }
func (s *captureSource) Read(context.Context) ([]byte, string, error) { return nil, "v1", nil }
func (s *captureSource) Write(_ context.Context, data []byte, _ string) (string, error) {
	s.written = data
	return "v2", nil
}
func (s *captureSource) Describe() string { return "capture://" }
func (s *captureSource) Watch(ctx context.Context, _ time.Duration) (<-chan config.WatchEvent, error) {
	ch := make(chan config.WatchEvent)
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}

func TestHandlePutConfig_RealtimeRoundTrip(t *testing.T) {
	owner, req := dbboot.StartContainer(t)
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_putrt")
	src := &captureSource{}
	srv := instancezhttp.NewServer(instancezhttp.ServerDeps{
		Config: &domain.Config{Version: 1}, DB: req, OwnerDB: owner, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DevMode: true, DashboardMode: instancezhttp.DashboardReadwrite, ConfigSource: src,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	put := func(realtime string) string {
		body := `{"version":1,"tables":{"items":{"fields":[{"name":"id","type":"bigserial","primary_key":true}]` + realtime + `}}}`
		code, _, raw := doJSON(t, "PUT", ts.URL+"/_admin/config", body, map[string]string{"apikey": "inz_secret_putrt"})
		require.Equal(t, 200, code, raw)
		return string(src.written)
	}
	triggers := func() int64 {
		row, err := owner.QueryRow(context.Background(),
			`SELECT count(*) AS n FROM pg_trigger WHERE tgrelid = 'items'::regclass AND tgname LIKE 'inz_rt_%' AND NOT tgisinternal`)
		require.NoError(t, err)
		return row["n"].(int64)
	}

	yml := put(`,"realtime":true`)
	assert.Contains(t, yml, "realtime: true")
	assert.EqualValues(t, 4, triggers())

	yml = put(`,"realtime":{"old":"full"}`)
	assert.Contains(t, yml, "old: full")
	assert.EqualValues(t, 4, triggers())

	yml = put(``)
	assert.NotContains(t, yml, "realtime")
	assert.EqualValues(t, 0, triggers())
}
