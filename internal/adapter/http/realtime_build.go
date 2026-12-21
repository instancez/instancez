package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
	"github.com/instancez/instancez/internal/realtime/gateway"
)

const noSecretLogEvery = time.Minute

// NewRealtime wires the engine, the in-process hub (unless the gateway is remote) and the dispatcher onto db.
func NewRealtime(rs realtime.Settings, db domain.RequestDB, km *app.JWTKeyManager, cfg func() *domain.Config, logger *slog.Logger) *RealtimeDeps {
	if !rs.Enabled {
		return &RealtimeDeps{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	deps := engine.Deps{
		DB: db, Keys: km, Config: cfg, Caps: rs.Caps, Logger: logger, Metrics: realtime.Default,
		Remote:   remoteSender(rs.GatewaySecret, logger),
		LeaseTTL: rs.LeaseTTL, SweepEvery: rs.SweepEvery, BindingCacheTTL: rs.BindingCacheTTL,
		InlineSweep: rs.Lambda,
	}
	rd := &RealtimeDeps{
		Enabled: true, Secret: rs.GatewaySecret, PreviousSecret: rs.GatewaySecretPrevious,
		DispatchTimeout: rs.DispatchTimeout, leaseEvery: leaseInterval(rs.LeaseTTL),
	}
	up := &localUpstream{}
	if rs.GatewayURL != "" {
		logger.Info("realtime gateway is remote", "url", rs.GatewayURL)
	} else {
		port := 0
		if c := cfg(); c != nil {
			port = c.Server.Port
		}
		advertise := rs.AdvertiseURL
		if advertise == "" {
			advertise = fmt.Sprintf("http://%s:%d", realtime.FirstNonLoopbackIP(), port)
		}
		ref := realtime.GatewayRef{ID: "gw-" + realtime.NewConnID(), Boot: realtime.NewBoot(), URL: advertise + "/realtime/v1/_send"}
		rd.Hub = gateway.NewHub(gateway.Config{
			Ref: ref, Upstream: up, Hosts: realtime.HostPolicy{Open: true, Loose: true}, SingleProject: true, Logger: logger, Metrics: realtime.Default,
			HeartbeatTimeout: rs.Gateway.HeartbeatTimeout, IdleTimeout: rs.Gateway.IdleTimeout, OutboundQueue: rs.Gateway.OutboundQueue,
		})
		deps.Local, deps.LocalSender = ref, rd.Hub
	}
	rd.Engine = engine.New(deps)
	up.eng = rd.Engine
	rd.Dispatcher = rd.Engine
	if rs.DispatchAsync {
		o := engine.AsyncOptions{
			Workers: max(1, min(4, rs.DBPoolMax/2)), Queue: rs.DispatchQueue, Batch: rs.DispatchBatch,
			Limit: rd.Engine.MaxChangesPerTx, Timeout: rs.DispatchTimeout, Logger: logger, Metrics: realtime.Default,
		}
		if rs.Lambda {
			o.After = rd.Engine.MaybeSweep
		}
		rd.async = engine.NewAsyncDispatcher(rd.Engine, o)
		rd.Dispatcher = rd.async
	}
	return rd
}

// leaseInterval renews at a third of the TTL, falling back to the default when it is unset.
func leaseInterval(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		ttl = realtime.DefaultLeaseTTL
	}
	return ttl / 3
}

// localUpstream hands the in-process hub's forwards straight to the engine.
type localUpstream struct{ eng *engine.Engine }

func (u *localUpstream) Event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	return u.eng.Event(ctx, ev)
}

func (u *localUpstream) Lease(ctx context.Context, r realtime.LeaseReq) (realtime.LeaseResp, error) {
	return u.eng.Lease(ctx, r)
}

func remoteSender(secret string, logger *slog.Logger) realtime.Sender {
	if secret != "" {
		return &realtime.HTTPSender{Secret: secret}
	}
	return &noSecretSender{logger: logger}
}

// noSecretSender fails cross-replica sends when no gateway secret is configured; the engine counts the error.
type noSecretSender struct {
	logger  *slog.Logger
	lastLog atomic.Int64
}

func (s *noSecretSender) Send(context.Context, string, realtime.Batch) (realtime.SendResp, error) {
	if realtime.LogEvery(&s.lastLog, noSecretLogEvery) {
		s.logger.Error("realtime send to another gateway needs INSTANCEZ_REALTIME_GATEWAY_SECRET", "reason", "unauthorized")
	}
	return realtime.SendResp{}, &realtime.StatusError{Code: http.StatusUnauthorized}
}
