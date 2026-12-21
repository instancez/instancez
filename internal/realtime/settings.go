package realtime

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Defaults shared with the engine.
const (
	DefaultLeaseTTL        = 30 * time.Second
	DefaultSweepEvery      = 15 * time.Second
	DefaultBindingCacheTTL = 5 * time.Second
	minLeaseTTL            = 16 * time.Second

	DefaultGatewayHeartbeatTimeout = 60 * time.Second
	DefaultGatewayIdleTimeout      = 10 * time.Minute
	DefaultGatewayOutboundQueue    = 1024
	minGatewayHeartbeatTimeout     = 30 * time.Second
	minGatewayOutboundQueue        = 16
)

const (
	defaultDBPoolMax       = 8
	defaultDispatchQueue   = 4096
	defaultDispatchBatch   = 500
	defaultDispatchTimeout = 3 * time.Second
)

// Settings are the operator knobs read from INSTANCEZ_REALTIME_* env.
type Settings struct {
	Enabled   bool
	Caps      Caps
	DBPoolMax int

	DispatchAsync   bool
	DispatchQueue   int
	DispatchBatch   int
	DispatchTimeout time.Duration

	LeaseTTL        time.Duration
	SweepEvery      time.Duration
	BindingCacheTTL time.Duration

	Gateway GatewaySettings

	GatewayURL            string // INSTANCEZ_REALTIME_GATEWAY_URL, trimmed, http(s)
	GatewaySecret         string // INSTANCEZ_REALTIME_GATEWAY_SECRET
	GatewaySecretPrevious string // INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS
	AdvertiseURL          string // INSTANCEZ_REALTIME_ADVERTISE_URL, trailing "/" trimmed
	Lambda                bool   // AWS_LAMBDA_FUNCTION_NAME is set
}

// GatewaySettings are the socket knobs shared by inz gateway and the in-process hub.
type GatewaySettings struct {
	HeartbeatTimeout, IdleTimeout time.Duration
	OutboundQueue                 int
}

// GatewaySettingsFromEnv reads the INSTANCEZ_GATEWAY_* socket knobs.
func GatewaySettingsFromEnv(getenv func(string) string) (GatewaySettings, error) {
	var g GatewaySettings
	var err error
	if g.HeartbeatTimeout, err = EnvDur(getenv, "INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT", DefaultGatewayHeartbeatTimeout, minGatewayHeartbeatTimeout); err != nil {
		return g, err
	}
	if g.IdleTimeout, err = EnvDur(getenv, "INSTANCEZ_GATEWAY_IDLE_TIMEOUT", DefaultGatewayIdleTimeout, time.Second); err != nil {
		return g, err
	}
	g.OutboundQueue, err = EnvInt(getenv, "INSTANCEZ_GATEWAY_OUTBOUND_QUEUE", DefaultGatewayOutboundQueue, minGatewayOutboundQueue)
	return g, err
}

func SettingsFromEnv(getenv func(string) string) (Settings, error) {
	s := Settings{Enabled: true}
	if v := getenv("INSTANCEZ_REALTIME_ENABLED"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Settings{}, fmt.Errorf("INSTANCEZ_REALTIME_ENABLED: want true or false, got %q", v)
		}
		s.Enabled = b
	}
	s.Lambda = getenv("AWS_LAMBDA_FUNCTION_NAME") != ""
	var err error
	if s.Caps, err = CapsFromEnv(getenv); err != nil {
		return Settings{}, err
	}
	if s.DBPoolMax, err = EnvInt(getenv, "INSTANCEZ_REALTIME_DB_POOL_MAX", defaultDBPoolMax, 1); err != nil {
		return Settings{}, err
	}
	if s.DispatchAsync, err = dispatchAsync(getenv, s.Lambda); err != nil {
		return Settings{}, err
	}
	if s.DispatchQueue, err = EnvInt(getenv, "INSTANCEZ_REALTIME_DISPATCH_QUEUE", defaultDispatchQueue, 1); err != nil {
		return Settings{}, err
	}
	if s.DispatchBatch, err = EnvInt(getenv, "INSTANCEZ_REALTIME_DISPATCH_BATCH", defaultDispatchBatch, 1); err != nil {
		return Settings{}, err
	}
	if s.DispatchTimeout, err = EnvDur(getenv, "INSTANCEZ_REALTIME_DISPATCH_TIMEOUT", defaultDispatchTimeout, 100*time.Millisecond); err != nil {
		return Settings{}, err
	}
	if s.LeaseTTL, err = EnvDur(getenv, "INSTANCEZ_REALTIME_LEASE_TTL", DefaultLeaseTTL, minLeaseTTL); err != nil {
		return Settings{}, err
	}
	if s.SweepEvery, err = EnvDur(getenv, "INSTANCEZ_REALTIME_SWEEP_INTERVAL", DefaultSweepEvery, time.Second); err != nil {
		return Settings{}, err
	}
	if s.BindingCacheTTL, err = EnvDur(getenv, "INSTANCEZ_REALTIME_BINDING_CACHE_TTL", DefaultBindingCacheTTL, time.Millisecond); err != nil {
		return Settings{}, err
	}
	if s.Gateway, err = GatewaySettingsFromEnv(getenv); err != nil {
		return Settings{}, err
	}
	s.GatewayURL = strings.TrimSpace(getenv("INSTANCEZ_REALTIME_GATEWAY_URL"))
	s.GatewaySecret = getenv("INSTANCEZ_REALTIME_GATEWAY_SECRET")
	s.GatewaySecretPrevious = getenv("INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS")
	s.AdvertiseURL = strings.TrimRight(getenv("INSTANCEZ_REALTIME_ADVERTISE_URL"), "/")
	if s.Enabled {
		if err := s.validateGateway(); err != nil {
			return Settings{}, err
		}
	}
	return s, nil
}

func (s Settings) validateGateway() error {
	if s.GatewayURL == "" {
		return nil
	}
	if strings.TrimSpace(s.GatewaySecret) == "" {
		return errors.New("INSTANCEZ_REALTIME_GATEWAY_URL needs INSTANCEZ_REALTIME_GATEWAY_SECRET: without it the gateway cannot reach this server")
	}
	if u, err := url.Parse(s.GatewayURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("INSTANCEZ_REALTIME_GATEWAY_URL: want an http(s) URL, got %q", s.GatewayURL)
	}
	return nil
}

func dispatchAsync(getenv func(string) string, lambda bool) (bool, error) {
	switch v := getenv("INSTANCEZ_REALTIME_DISPATCH_MODE"); v {
	case "":
		return !lambda, nil
	case "async":
		return true, nil
	case "sync":
		return false, nil
	default:
		return false, fmt.Errorf("INSTANCEZ_REALTIME_DISPATCH_MODE: want async or sync, got %q", v)
	}
}

// EnvInt reads an integer env var, returning def when unset and an error below lo.
func EnvInt(getenv func(string) string, name string, def, lo int) (int, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo {
		return 0, fmt.Errorf("%s: want an integer >= %d, got %q", name, lo, v)
	}
	return n, nil
}

// EnvDur reads a duration env var, returning def when unset and an error below lo.
func EnvDur(getenv func(string) string, name string, def, lo time.Duration) (time.Duration, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < lo {
		return 0, fmt.Errorf("%s: want a duration >= %s such as 30s, got %q", name, lo, v)
	}
	return d, nil
}
