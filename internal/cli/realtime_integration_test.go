//go:build integration

package cli

import (
	"context"
	"testing"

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
	require.NotNil(t, rd.Engine)
	require.NotNil(t, rd.Hub, "no gateway URL means an in-process hub")
	require.NotNil(t, closeFn)
	closeFn()
	require.NoError(t, auth.Ping(context.Background()), "closing the realtime pool must not touch the auth pool")
}

func TestNewRealtimeEnabledRejectsBadPoolMax(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	_, _, err := newRealtime(context.Background(), realtime.Settings{Enabled: true, DBPoolMax: 0}, auth, nil, testCfg, nil)
	require.Error(t, err)
}
