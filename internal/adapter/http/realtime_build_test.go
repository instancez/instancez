package http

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

func buildCfg() *domain.Config { return &domain.Config{} }

func settingsOf(t *testing.T, env map[string]string) realtime.Settings {
	t.Helper()
	rs, err := realtime.SettingsFromEnv(func(k string) string { return env[k] })
	require.NoError(t, err)
	return rs
}

func TestNewRealtimeDisabledReturnsEmptyDeps(t *testing.T) {
	rd := NewRealtime(settingsOf(t, map[string]string{"INSTANCEZ_REALTIME_ENABLED": "false"}), domain.RequestDB{}, nil, buildCfg, nil)
	require.False(t, rd.Enabled)
	require.Nil(t, rd.Engine)
	require.Nil(t, rd.Hub)
	require.Nil(t, rd.Dispatcher)
	require.Empty(t, rd.Secret)
}

func TestLeaseIntervalFallsBackOnZeroTTL(t *testing.T) {
	require.Equal(t, realtime.DefaultLeaseTTL/3, leaseInterval(0))
	require.Equal(t, realtime.DefaultLeaseTTL/3, leaseInterval(-time.Second))
	require.Equal(t, 10*time.Second, leaseInterval(30*time.Second))
}

func TestNewRealtimeGatewayModes(t *testing.T) {
	local := NewRealtime(settingsOf(t, nil), domain.RequestDB{}, nil, buildCfg, nil)
	require.True(t, local.Enabled)
	require.NotNil(t, local.Engine)
	require.NotNil(t, local.Hub, "no gateway URL means an in-process hub")

	remote := NewRealtime(settingsOf(t, map[string]string{
		"INSTANCEZ_REALTIME_GATEWAY_URL": "http://gw:4001", "INSTANCEZ_REALTIME_GATEWAY_SECRET": "s", "INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS": "p",
	}), domain.RequestDB{}, nil, buildCfg, nil)
	require.Nil(t, remote.Hub)
	require.Equal(t, "s", remote.Secret)
	require.Equal(t, "p", remote.PreviousSecret)
}

func TestNewRealtimeDispatchAndSweepModes(t *testing.T) {
	for name, tc := range map[string]struct {
		env    map[string]string
		async  bool
		inline bool
	}{
		"server is async":     {nil, true, false},
		"lambda is sync":      {map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn"}, false, true},
		"lambda forced async": {map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn", "INSTANCEZ_REALTIME_DISPATCH_MODE": "async"}, true, true},
		"server forced sync":  {map[string]string{"INSTANCEZ_REALTIME_DISPATCH_MODE": "sync"}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			rd := NewRealtime(settingsOf(t, tc.env), domain.RequestDB{}, nil, buildCfg, nil)
			a, isAsync := rd.Dispatcher.(*engine.AsyncDispatcher)
			require.Equal(t, tc.async, isAsync, "dispatcher %T", rd.Dispatcher)
			require.Equal(t, tc.inline, rd.Engine.InlineSweep())
			if isAsync {
				require.NoError(t, a.Close(context.Background()))
			}
		})
	}
}

func TestNoSecretSenderCountsUnauthorizedOnce(t *testing.T) {
	rd := NewRealtime(settingsOf(t, nil), domain.RequestDB{}, nil, buildCfg, nil)
	t.Cleanup(func() { rd.closeDispatch(context.Background()) })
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
