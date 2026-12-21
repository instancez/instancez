package http

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
	"github.com/instancez/instancez/internal/realtime/gateway"
)

type deadSender struct{}

func (deadSender) Send(context.Context, string, realtime.Batch) (realtime.SendResp, error) {
	return realtime.SendResp{}, &realtime.StatusError{Code: http.StatusUnauthorized}
}

type localUp struct{ eng *engine.Engine }

func (u *localUp) Event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	return u.eng.Event(ctx, ev)
}

func (u *localUp) Lease(ctx context.Context, r realtime.LeaseReq) (realtime.LeaseResp, error) {
	return u.eng.Lease(ctx, r)
}

// newTestRealtime mirrors cli.BuildRealtime, which http tests cannot import; mut tweaks the default settings.
func newTestRealtime(t testing.TB, db domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, mut ...func(*realtime.Settings)) *RealtimeDeps {
	t.Helper()
	rs, err := realtime.SettingsFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mut {
		m(&rs)
	}
	return buildTestRealtime(rs, db, km, cfg)
}

func buildTestRealtime(rs realtime.Settings, db domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config) *RealtimeDeps {
	if !rs.Enabled {
		return &RealtimeDeps{}
	}
	var remote realtime.Sender = deadSender{}
	if rs.GatewaySecret != "" {
		remote = &realtime.HTTPSender{Secret: rs.GatewaySecret}
	}
	deps := engine.Deps{
		DB: db, Keys: km, Config: cfg, Caps: rs.Caps, Remote: remote, Metrics: realtime.Default,
		LeaseTTL: rs.LeaseTTL, SweepEvery: rs.SweepEvery, BindingCacheTTL: rs.BindingCacheTTL, InlineSweep: rs.Lambda,
	}
	parts := RealtimeParts{
		Secret: rs.GatewaySecret, PreviousSecret: rs.GatewaySecretPrevious, DispatchTimeout: rs.DispatchTimeout,
		LeaseEvery: realtime.DefaultLeaseTTL / 3, InlineSweep: rs.Lambda,
	}
	up := &localUp{}
	if rs.GatewayURL == "" {
		ref := realtime.GatewayRef{ID: "gw-" + realtime.NewConnID(), Boot: realtime.NewBoot(), URL: rs.AdvertiseURL + "/realtime/v1/_send"}
		parts.Hub = gateway.NewHub(gateway.Config{
			Ref: ref, Upstream: up, Hosts: realtime.HostPolicy{Open: true, Loose: true}, SingleProject: true,
			Logger: slog.Default(), Metrics: realtime.Default,
			HeartbeatTimeout: rs.Gateway.HeartbeatTimeout, IdleTimeout: rs.Gateway.IdleTimeout, OutboundQueue: rs.Gateway.OutboundQueue,
		})
		deps.Local, deps.LocalSender = ref, parts.Hub
	}
	parts.Engine = engine.New(deps)
	up.eng = parts.Engine
	if rs.DispatchAsync {
		o := engine.AsyncOptions{Workers: 2, Queue: rs.DispatchQueue, Batch: rs.DispatchBatch, Limit: parts.Engine.MaxChangesPerTx, Timeout: rs.DispatchTimeout, Metrics: realtime.Default}
		if rs.Lambda {
			o.After = parts.Engine.MaybeSweep
		}
		parts.Async = engine.NewAsyncDispatcher(parts.Engine, o)
	}
	return NewRealtimeDeps(parts)
}

// newRTFromEnv builds test deps from an env map.
func newRTFromEnv(getenv func(string) string, db domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, _ *slog.Logger) (*RealtimeDeps, error) {
	rs, err := realtime.SettingsFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	return buildTestRealtime(rs, db, km, cfg), nil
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
		Enabled: true, DispatchTimeout: time.Second, inlineSweep: inline,
		Engine: engine.New(engine.Deps{DB: db, InlineSweep: inline}),
	}
}
