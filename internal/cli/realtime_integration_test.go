//go:build integration

package cli

import (
	"bytes"
	"context"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

func testCfg() *domain.Config { return &domain.Config{} }

func TestNewRealtimeEnabledOpensSeparatePool(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	rd, closeFn, err := newRealtime(context.Background(), realtime.Settings{Enabled: true, DBPoolMax: 2}, auth, nil, testCfg, nil)
	require.NoError(t, err)
	require.True(t, rd.Enabled)
	require.NotNil(t, closeFn)
	closeFn()
	require.NoError(t, auth.Ping(context.Background()), "closing the realtime pool must not touch the auth pool")
}

func TestNewRealtimeEnabledRejectsBadPoolMax(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	_, _, err := newRealtime(context.Background(), realtime.Settings{Enabled: true, DBPoolMax: 0}, auth, nil, testCfg, nil)
	require.Error(t, err)
}

func healthCheckGoroutines() int {
	var buf bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
	return strings.Count(buf.String(), "pgxpool.(*Pool).backgroundHealthCheck")
}

func TestNewRealtimeClosesPoolOnWiringError(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	t.Setenv("INSTANCEZ_REALTIME_GATEWAY_URL", "ftp://x")
	t.Setenv("INSTANCEZ_REALTIME_GATEWAY_SECRET", "s")
	before := healthCheckGoroutines()
	rd, closeFn, err := newRealtime(context.Background(), realtime.Settings{Enabled: true, DBPoolMax: 2}, auth, nil, testCfg, nil)
	require.Error(t, err)
	require.Nil(t, rd)
	require.Nil(t, closeFn)
	require.Eventually(t, func() bool { return healthCheckGoroutines() <= before }, 5*time.Second, 20*time.Millisecond, "realtime pool leaked after wiring error")
}
