package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	otel "github.com/instancez/instancez/internal/adapter/otel"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/gateway"
)

type gatewayFlags struct {
	port                    int
	upstream, advertise, id string
}

type gatewayConfig struct {
	port                      int
	id, advertise, upstream   string
	master, previous          string
	hosts                     realtime.HostPolicy
	forwardHost               bool
	forwardTimeout            time.Duration
	maxConns, maxConnsPerHost int
	drain                     time.Duration
	socket                    realtime.GatewaySettings
}

var hostname = os.Hostname

func (c gatewayConfig) sendURL() string { return strings.TrimRight(c.advertise, "/") + "/send" }

func newGatewayCmd() *cobra.Command {
	var f gatewayFlags
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Run the realtime WebSocket gateway",
		Long: `Run a standalone realtime gateway. It holds client WebSockets and forwards
their frames to an inz serve upstream; it needs no database or YAML config.
inz serve and inz dev already run a gateway in process, so use this only when
sockets need their own process (serverless serve, many sockets).

Configure it with INSTANCEZ_GATEWAY_* environment variables. The upstream
(INSTANCEZ_GATEWAY_UPSTREAM) and master secret (INSTANCEZ_GATEWAY_MASTER_SECRET)
are required. Print the secret serve needs for a host with:

  inz gateway secret --host api.example.com

It serves /realtime/v1/websocket, /send, /metrics, /live and /ready.
SIGTERM drains sockets gracefully; a second SIGTERM closes the rest at once.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := resolveGatewayConfig(os.Getenv, f)
			if err != nil {
				return err
			}
			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.port))
			if err != nil {
				return err
			}
			sigs := make(chan os.Signal, 2)
			signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
			defer signal.Stop(sigs)
			return runGatewayWithTelemetry(cmd.Context(), cfg, ln, sigs)
		},
	}
	cmd.Flags().IntVar(&f.port, "port", 0, "listen port (env PORT, default 4001)")
	cmd.Flags().StringVar(&f.upstream, "upstream", "", "serve base URL, may contain {host} (env INSTANCEZ_GATEWAY_UPSTREAM)")
	cmd.Flags().StringVar(&f.advertise, "advertise-url", "", "callback URL serve uses for /send (env INSTANCEZ_GATEWAY_ADVERTISE_URL)")
	cmd.Flags().StringVar(&f.id, "id", "", "replica id (env INSTANCEZ_GATEWAY_ID, default hostname)")
	cmd.AddCommand(newGatewaySecretCmd())
	return cmd
}

func newGatewaySecretCmd() *cobra.Command {
	var host string
	cmd := &cobra.Command{
		Use:   "secret --host <host>",
		Short: "Print the serve-side secret for a host",
		Long:  "Print the secret to set as INSTANCEZ_REALTIME_GATEWAY_SECRET on the serve instance for a host. Reads INSTANCEZ_GATEWAY_MASTER_SECRET.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			secret, err := realtime.DeriveHostSecret(os.Getenv("INSTANCEZ_GATEWAY_MASTER_SECRET"), host)
			if err != nil {
				return fmt.Errorf("INSTANCEZ_GATEWAY_MASTER_SECRET and a valid --host are required: %w", err)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), secret)
			return err
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "project host the secret is for")
	return cmd
}

func resolveGatewayConfig(getenv func(string) string, f gatewayFlags) (gatewayConfig, error) {
	c := gatewayConfig{
		upstream: firstNonEmpty(f.upstream, getenv("INSTANCEZ_GATEWAY_UPSTREAM")),
		master:   getenv("INSTANCEZ_GATEWAY_MASTER_SECRET"),
		previous: getenv("INSTANCEZ_GATEWAY_MASTER_SECRET_PREVIOUS"),
	}
	if c.upstream == "" {
		return c, errors.New("INSTANCEZ_GATEWAY_UPSTREAM (or --upstream) is required")
	}
	if c.master == "" {
		return c, errors.New("INSTANCEZ_GATEWAY_MASTER_SECRET is required")
	}
	if err := requireHTTPURL("INSTANCEZ_GATEWAY_UPSTREAM", strings.ReplaceAll(c.upstream, "{host}", "x.example.com")); err != nil {
		return c, err
	}
	var err error
	if v := getenv("INSTANCEZ_GATEWAY_FORWARD_HOST"); v != "" {
		if c.forwardHost, err = parseBool(v); err != nil {
			return c, fmt.Errorf("INSTANCEZ_GATEWAY_FORWARD_HOST: %w", err)
		}
	}
	if c.hosts, err = gatewayHostPolicy(getenv, strings.Contains(c.upstream, "{host}") || c.forwardHost); err != nil {
		return c, err
	}
	if c.port, err = gatewayPort(getenv, f.port); err != nil {
		return c, err
	}
	if c.id = firstNonEmpty(f.id, getenv("INSTANCEZ_GATEWAY_ID")); c.id == "" {
		if c.id, _ = hostname(); c.id == "" {
			c.id = "gw-" + realtime.NewConnID()
		}
	}
	c.advertise = strings.TrimRight(firstNonEmpty(f.advertise, getenv("INSTANCEZ_GATEWAY_ADVERTISE_URL")), "/")
	if c.advertise == "" {
		c.advertise = fmt.Sprintf("http://%s:%d", realtime.FirstNonLoopbackIP(), c.port)
	}
	if err := requireHTTPURL("INSTANCEZ_GATEWAY_ADVERTISE_URL", c.advertise); err != nil {
		return c, err
	}
	if c.forwardTimeout, err = envDuration(getenv, "INSTANCEZ_GATEWAY_FORWARD_TIMEOUT", 30*time.Second); err != nil {
		return c, err
	}
	if c.maxConns, err = envLimit(getenv, "INSTANCEZ_GATEWAY_MAX_CONNECTIONS", 20000); err != nil {
		return c, err
	}
	if c.maxConnsPerHost, err = envLimit(getenv, "INSTANCEZ_GATEWAY_MAX_CONNECTIONS_PER_HOST", 0); err != nil {
		return c, err
	}
	if c.socket, err = realtime.GatewaySettingsFromEnv(getenv); err != nil {
		return c, err
	}
	secs, err := envCount(getenv, "INSTANCEZ_GATEWAY_DRAIN_SECONDS", 60)
	c.drain = time.Duration(secs) * time.Second
	return c, err
}

// gatewayHostPolicy opens the gateway to any valid host only when nothing restricts or depends on it.
func gatewayHostPolicy(getenv func(string) string, hostDependent bool) (realtime.HostPolicy, error) {
	suffixes := splitList(getenv("INSTANCEZ_GATEWAY_ALLOWED_HOST_SUFFIXES"))
	exact := splitList(getenv("INSTANCEZ_GATEWAY_ALLOWED_HOSTS"))
	single := strings.TrimSpace(getenv("INSTANCEZ_GATEWAY_SINGLE_HOST"))
	if hostDependent && len(suffixes) == 0 && len(exact) == 0 {
		return realtime.HostPolicy{}, errors.New("a {host} upstream or INSTANCEZ_GATEWAY_FORWARD_HOST=true needs INSTANCEZ_GATEWAY_ALLOWED_HOST_SUFFIXES or INSTANCEZ_GATEWAY_ALLOWED_HOSTS")
	}
	p, err := realtime.NewHostPolicy(suffixes, exact, single)
	if err != nil {
		return p, err
	}
	p.Open = !hostDependent && single == "" && len(suffixes) == 0 && len(exact) == 0
	return p, nil
}

func gatewayPort(getenv func(string) string, flag int) (int, error) {
	port := flag
	if port == 0 {
		port = 4001
		if v := getenv("PORT"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return 0, fmt.Errorf("PORT: want a port number, got %q", v)
			}
			port = n
		}
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("port %d out of range", port)
	}
	return port, nil
}

func requireHTTPURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s: want an http(s) URL, got %q", name, raw)
	}
	return nil
}

func envDuration(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: want a positive duration like 30s, got %q", name, v)
	}
	return d, nil
}

func envCount(getenv func(string) string, name string, def int) (int, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: want a non-negative integer, got %q", name, v)
	}
	return n, nil
}

// envLimit is envCount but a set value must be at least 1.
func envLimit(getenv func(string) string, name string, def int) (int, error) {
	n, err := envCount(getenv, name, def)
	if err == nil && getenv(name) != "" && n == 0 {
		return 0, fmt.Errorf("%s: must be at least 1 when set", name)
	}
	return n, err
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func runGatewayWithTelemetry(ctx context.Context, cfg gatewayConfig, ln net.Listener, sigs <-chan os.Signal) error {
	if ctx == nil {
		ctx = context.Background()
	}
	base := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	otelHandler, otelShutdown, err := otel.Setup(ctx)
	if err != nil {
		return fmt.Errorf("telemetry setup: %w", err)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = otelShutdown(sctx)
	}()
	return runGateway(ctx, cfg, ln, sigs, otel.ComposeLogger(base, otelHandler))
}

// runGateway serves until the first signal, drains, and exits; a second signal closes the rest at once.
func runGateway(ctx context.Context, cfg gatewayConfig, ln net.Listener, sigs <-chan os.Signal, logger *slog.Logger) error {
	hub := gateway.NewHub(gateway.Config{
		Ref: realtime.GatewayRef{ID: cfg.id, Boot: realtime.NewBoot(), URL: cfg.sendURL()},
		Upstream: &realtime.HTTPUpstream{
			Base: cfg.upstream, ForwardHost: cfg.forwardHost, Timeout: cfg.forwardTimeout,
			Secret: func(host string) string { s, _ := realtime.DeriveHostSecret(cfg.master, host); return s },
		},
		Hosts: cfg.hosts, SingleProject: !cfg.forwardHost && !strings.Contains(cfg.upstream, "{host}"), MaxConns: cfg.maxConns, MaxConnsPerHost: cfg.maxConnsPerHost,
		ForwardTimeout: cfg.forwardTimeout, Logger: logger,
		HeartbeatTimeout: cfg.socket.HeartbeatTimeout, IdleTimeout: cfg.socket.IdleTimeout, OutboundQueue: cfg.socket.OutboundQueue,
	})
	srv := &http.Server{Handler: hub.Handler(cfg.master, cfg.previous), ReadHeaderTimeout: 10 * time.Second}
	leaseCtx, stopLeases := context.WithCancel(ctx)
	defer stopLeases()
	go hub.RunLeases(leaseCtx, 10*time.Second)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	logger.Info("gateway listening", "addr", ln.Addr().String(), "id", cfg.id, "advertise", cfg.sendURL())

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	case <-sigs:
	}
	logger.Info("gateway draining", "seconds", cfg.drain.Seconds())
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.drain)
	defer cancel()
	go func() {
		select {
		case <-sigs:
			cancel()
		case <-drainCtx.Done():
		}
	}()
	hub.Drain(drainCtx, cfg.drain)
	stopLeases()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}
