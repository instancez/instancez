package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
)

func TestNewRealtimeDisabledReusesAuthDB(t *testing.T) {
	auth := domain.RequestDB{}
	rd, closeFn, err := newRealtime(context.Background(), realtime.Settings{}, auth, nil, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, rd)
	require.False(t, rd.Enabled)
	require.NotNil(t, closeFn)
	closeFn()
}

func TestLeaseIntervalFallsBackOnZeroTTL(t *testing.T) {
	require.Equal(t, realtime.DefaultLeaseTTL/3, leaseInterval(0))
	require.Equal(t, realtime.DefaultLeaseTTL/3, leaseInterval(-time.Second))
	require.Equal(t, 10*time.Second, leaseInterval(30*time.Second))
}

func testRealtimeSettings(t *testing.T, env map[string]string) realtime.Settings {
	t.Helper()
	rs, err := realtime.SettingsFromEnv(func(k string) string { return env[k] })
	require.NoError(t, err)
	return rs
}

func TestBuildRealtimeGatewayModes(t *testing.T) {
	cfg := func() *domain.Config { return &domain.Config{} }
	local := BuildRealtime(testRealtimeSettings(t, nil), domain.RequestDB{}, nil, cfg, nil)
	require.True(t, local.Enabled)
	require.NotNil(t, local.Engine)
	require.NotNil(t, local.Hub, "no gateway URL means an in-process hub")

	remote := BuildRealtime(testRealtimeSettings(t, map[string]string{
		"INSTANCEZ_REALTIME_GATEWAY_URL": "http://gw:4001", "INSTANCEZ_REALTIME_GATEWAY_SECRET": "s", "INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS": "p",
	}), domain.RequestDB{}, nil, cfg, nil)
	require.Nil(t, remote.Hub)
	require.Equal(t, "s", remote.Secret)
	require.Equal(t, "p", remote.PreviousSecret)
}

func TestBuildRealtimeDispatchModes(t *testing.T) {
	cfg := func() *domain.Config { return &domain.Config{} }
	for name, tc := range map[string]struct {
		env   map[string]string
		async bool
	}{
		"server is async":      {nil, true},
		"lambda is sync":       {map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn"}, false},
		"lambda forced async":  {map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn", "INSTANCEZ_REALTIME_DISPATCH_MODE": "async"}, true},
		"server forced sync":   {map[string]string{"INSTANCEZ_REALTIME_DISPATCH_MODE": "sync"}, false},
		"disabled has no deps": {map[string]string{"INSTANCEZ_REALTIME_ENABLED": "false"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			rs := testRealtimeSettings(t, tc.env)
			if !rs.Enabled {
				rd, closeFn, err := newRealtime(context.Background(), rs, domain.RequestDB{}, nil, cfg, nil)
				require.NoError(t, err)
				require.False(t, rd.Enabled)
				closeFn()
				return
			}
			rd := BuildRealtime(rs, domain.RequestDB{}, nil, cfg, nil)
			a, isAsync := rd.Dispatcher.(*engine.AsyncDispatcher)
			require.Equal(t, tc.async, isAsync, "dispatcher %T", rd.Dispatcher)
			if isAsync {
				require.NoError(t, a.Close(context.Background()))
			}
		})
	}
}

func TestNoSecretSenderCountsUnauthorizedOnce(t *testing.T) {
	rd := BuildRealtime(testRealtimeSettings(t, nil), domain.RequestDB{}, nil, func() *domain.Config { return &domain.Config{} }, nil)
	before := sendErrors("unauthorized")
	_, err := rd.Engine.Route(engine.WithHost(context.Background(), "app.test"), "", []engine.RoutedMsg{{
		Event: "broadcast", Data: []byte(`{}`),
		To: []engine.Target{{Recipient: realtime.Recipient{Conn: "c", Topic: "realtime:r", JoinRef: "1"}, GatewayID: "other", URL: "http://other:1/realtime/v1/_send"}},
	}})
	require.NoError(t, err)
	require.Equal(t, before+1, sendErrors("unauthorized"))
}

func sendErrors(reason string) int {
	var sb strings.Builder
	realtime.Default.WriteProm(&sb)
	for _, l := range strings.Split(sb.String(), "\n") {
		if strings.HasPrefix(l, `instancez_realtime_send_errors_total{reason="`+reason+`"}`) {
			var n int
			_, _ = fmt.Sscanf(l[strings.LastIndex(l, " ")+1:], "%d", &n)
			return n
		}
	}
	return 0
}
