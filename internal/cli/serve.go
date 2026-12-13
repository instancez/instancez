package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/instancez/instancez/dashboard"
	"github.com/instancez/instancez/internal/adapter/funcs"
	instancezhttp "github.com/instancez/instancez/internal/adapter/http"
	otel "github.com/instancez/instancez/internal/adapter/otel"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/cli/preflight"
	"github.com/instancez/instancez/internal/config"
	"github.com/instancez/instancez/internal/domain"
	"github.com/spf13/cobra"
)

func newServeCmd() *cobra.Command {
	fs := newServeFlagSet()
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start production server",
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := resolveServeFlags(fs, os.Getenv)
			if err != nil {
				return err
			}
			return runServe(opts)
		},
	}
	cmd.Flags().AddFlagSet(fs.flags)
	return cmd
}

// requireServeAPIKeys enforces that both API keys are configured before serve
// boots. Flag values take precedence and are written into the env the rest of
// the process reads (middleware and the function runtime look them up there).
func requireServeAPIKeys(publishable, secret string) error {
	if publishable != "" {
		_ = os.Setenv("INSTANCEZ_PUBLISHABLE_KEY", publishable)
	}
	if secret != "" {
		_ = os.Setenv("INSTANCEZ_SECRET_KEY", secret)
	}
	var missing []string
	if os.Getenv("INSTANCEZ_PUBLISHABLE_KEY") == "" {
		missing = append(missing, "INSTANCEZ_PUBLISHABLE_KEY (or --publishable-key)")
	}
	if os.Getenv("INSTANCEZ_SECRET_KEY") == "" {
		missing = append(missing, "INSTANCEZ_SECRET_KEY (or --secret-key)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("serve requires the API keys: set %s", strings.Join(missing, " and "))
	}
	// The two keys must differ. keyTier checks the secret first, so identical
	// values would make the client-shipped publishable key resolve to
	// service_role (BYPASSRLS) on every request — a total RLS bypass.
	if os.Getenv("INSTANCEZ_PUBLISHABLE_KEY") == os.Getenv("INSTANCEZ_SECRET_KEY") {
		return fmt.Errorf("INSTANCEZ_PUBLISHABLE_KEY and INSTANCEZ_SECRET_KEY must be different values")
	}
	return nil
}

func runServe(opts serveOptions) error {
	ctx := context.Background()

	extractParent := filepath.Join(os.TempDir(), "instancez-functions")

	// --- config source ---
	//
	// Bundle mode (--bundle): config comes from the bundle archive. A single
	// S3 object is both config source and function code, eliminating the
	// ordering race between config and bundle files. No local instancez.yaml
	// required.
	//
	// Standard mode (--config): the existing file/S3 source path.

	var bundleSource *BundleSource
	var source config.Source

	if opts.bundlePath != "" {
		bundleSource = NewBundleSource(opts.bundlePath, extractParent)
		source = bundleSource
	} else {
		if r, failed := preflight.RunUntilFail([]preflight.Check{
			preflight.ConfigValidCheck(opts.configPath),
		}); failed {
			return failPreflight(r)
		}

		if err := requireConfigFile(opts.configPath); err != nil {
			return err
		}

		var err error
		source, err = config.NewSource(opts.configPath)
		if err != nil {
			return err
		}

		// Honor a local .env even for s3:// config sources. LoadDotenv never
		// overrides an already-set key, so injected/orchestrator env always
		// wins; in the managed Lambda no .env ships, so this is a no-op.
		if err := config.LoadDotenv(".production.env"); err != nil {
			return err
		}
	}

	// Enforce the INSTANCEZ_ENV_ namespace only for local (user-authored)
	// configs; s3:// sources are generator-produced and reference platform vars.
	var src cfgSrc
	if _, ok := source.(*config.FileSource); ok {
		src = readSrc(opts.configPath)
		if errs := config.ValidateEnvNamespace(src.raw); errs != nil {
			return printPrettyErrors(src, errs)
		}
	}

	cfg, err := source.Load(ctx)
	if err != nil {
		return err
	}

	// API keys are mandatory in production. Accept them from the
	// --publishable-key/--secret-key flags (which take precedence) or the
	// matching env vars (process env or a loaded .production.env).
	if err := requireServeAPIKeys(opts.publishableKey, opts.secretKey); err != nil {
		return err
	}

	errs := config.Validate(cfg)
	if errs != nil {
		return printPrettyErrors(src, errs)
	}

	if opts.port > 0 {
		cfg.Server.Port = opts.port
	}

	// Structured JSON logger for production. All startup output goes through
	// the logger so prod stdout stays a single parseable JSON stream. The OTel
	// bridge (nil unless OTEL_* env is set) fans out the same records to an
	// OTLP exporter without touching stdout.
	base := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	otelHandler, otelShutdown, err := otel.Setup(ctx)
	if err != nil {
		return fmt.Errorf("telemetry setup: %w", err)
	}
	logger := otel.ComposeLogger(base, otelHandler)
	config.LogWarnings(logger, cfg)

	logger.Info("starting instancez",
		"version", version,
		"mode", "production",
		"config_source", source.Describe())
	logger.Info("schema valid")
	logger.Info("config resolved",
		"watch", opts.watch,
		"watch_interval", opts.watchInterval.String(),
		"dashboard", opts.dashboard.String())

	logger.Warn("instancez is designed for single-replica deployments; multi-replica support is planned")

	// Connect to database (owner + authenticator pools).
	ownerDB, authDB, roles, err := dbConnections(ctx, cfg.Database.Pool, "")
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	logger.Info("connected to postgres", "pools", "owner+authenticator")

	// Initialize providers
	email, storage, err := initProviders(ctx, cfg)
	if err != nil {
		return err
	}

	// Provider health checks
	if storage != nil && len(cfg.Storage) > 0 {
		if err := checkStorageHealth(ctx, storage, cfg, logger); err != nil {
			return fmt.Errorf("storage health: %w", err)
		}
		logger.Info("storage buckets verified")
	}

	// Only expose a local config path to the admin handler when the source is
	// a local file. For S3 and bundle sources the admin config endpoints return
	// 501.
	var adminConfigPath string
	if fs, ok := source.(*config.FileSource); ok {
		adminConfigPath = fs.Path
	}

	km := app.NewJWTKeyManager(ownerDB)
	if d, err := time.ParseDuration(cfg.Auth.JWTExpiry); err == nil {
		km.SetMaxTokenLifetime(d)
	}

	// Function runtime (serve consumes the pre-built bundle; it NEVER builds).
	// The runtime is wrapped in a SwapRuntime so the config watcher can
	// hot-swap a new bundle version without recreating the HTTP handler.
	var funcRuntime domain.FunctionRuntime
	var swapRT *funcs.SwapRuntime
	if bundleSource != nil {
		// Bundle mode: always create a SwapRuntime even when the initial bundle
		// has no functions, so a reload that adds functions can start the runtime
		// without requiring a restart.
		var rt *funcs.Runtime
		if len(cfg.Functions) > 0 {
			bundleDir := bundleSource.ExtractedDir()
			rt, err = buildBundleFuncRuntime(ctx, cfg, bundleDir, km, logger)
			if err != nil {
				return err
			}
			logger.Info("function runtime ready", "functions", len(cfg.Functions), "bundle_dir", bundleDir)
		}
		swapRT = funcs.NewSwapRuntime(rt)
		funcRuntime = swapRT
		defer func() { _ = swapRT.Close() }()
	} else if len(cfg.Functions) > 0 {
		var rt *funcs.Runtime
		rt, _, err = buildServeFuncRuntime(ctx, cfg, filepath.Dir(adminConfigPath), extractParent, km, logger)
		if err != nil {
			return err
		}
		logger.Info("function runtime ready", "functions", len(cfg.Functions), "bundle", cfg.FunctionsBundle)
		swapRT = funcs.NewSwapRuntime(rt)
		funcRuntime = swapRT
		defer func() { _ = swapRT.Close() }()
	}

	// Create HTTP server. The Drift/Config closures capture `engine` (declared
	// below) so the handlers see live engine state once Start has run; before
	// Start they fall back to nil/cfg.
	var engine *app.Engine
	realtimeDeps, err := instancezhttp.NewRealtimeFromEnv(ctx, os.Getenv, authDB, km, func() *domain.Config {
		if engine == nil {
			return cfg
		}
		return engine.Config()
	}, logger)
	if err != nil {
		return err
	}
	if realtimeDeps.GatewayURL != "" {
		logger.Info("realtime gateway is remote", "url", realtimeDeps.GatewayURL)
	}
	httpServer := instancezhttp.NewServer(instancezhttp.ServerDeps{
		Config:          cfg,
		DB:              authDB,
		OwnerDB:         ownerDB,
		Logger:          logger,
		OTelLogHandler:  otelHandler,
		DevMode:         false,
		Email:           email,
		Storage:         storage,
		JWTKeys:         km,
		FunctionRuntime: funcRuntime,
		Realtime:        realtimeDeps,
		ConfigPath:      adminConfigPath,
		DashboardMode:   opts.dashboard.HTTP(),
		DashboardAssets: dashboard.Assets(),
		ConfigSource:    source,
		DriftFn: func() *app.DriftTracker {
			if engine == nil {
				return nil
			}
			return engine.Drift()
		},
		ConfigFn: func() *domain.Config {
			if engine == nil {
				return cfg
			}
			return engine.Config()
		},
		UpdateConfigFn: func(c *domain.Config) {
			if engine != nil {
				engine.SetConfig(c)
			}
		},
		DotenvWritable: opts.dotenvWritable,
		DotenvPath:     opts.dotenvPath,
	})

	engineOpts := []app.EngineOption{
		app.WithMode(app.ModeProd),
		app.WithMigrate(opts.migrate),
		app.WithAllowDestructive(opts.allowDestructive),
		app.WithMigrateLockTimeout(opts.migrateLockTimeout),
		app.WithWatch(opts.watch),
		app.WithWatchInterval(opts.watchInterval),
		app.WithLogger(logger),
		app.WithHTTPServer(httpServer),
		app.WithConfigSource(source),
		app.WithOTelShutdown(otelShutdown),
	}

	// Hot-reload: when the watcher detects a new bundle version, rebuild the
	// function runtime and atomically swap it in.
	if swapRT != nil {
		if bundleSource != nil {
			// Bundle mode: Watch has already extracted the new bundle before
			// emitting the WatchEvent, so ExtractedDir() points at the new tree
			// by the time onFunctionReload is called.
			engineOpts = append(engineOpts, app.WithFunctionReload(func(newCfg *domain.Config) {
				newDir := bundleSource.ExtractedDir()
				logger.Info("function bundle changed; reloading runtime", "new_dir", newDir)
				newRT, rerr := buildBundleFuncRuntime(ctx, newCfg, newDir, km, logger)
				if rerr != nil {
					logger.Error("function bundle reload failed; keeping previous runtime", "error", rerr)
					return
				}
				if old := swapRT.Swap(newRT); old != nil {
					if cerr := old.Close(); cerr != nil {
						logger.Warn("closing previous function runtime", "error", cerr)
					}
				}
				logger.Info("function runtime reloaded", "bundle_dir", newDir)
			}))
		} else {
			// Standard mode: the functions bundle pointer is embedded in the config.
			// Reload when the pointer changes.
			lastBundle := cfg.FunctionsBundle
			engineOpts = append(engineOpts, app.WithFunctionReload(func(newCfg *domain.Config) {
				if newCfg.FunctionsBundle == "" || newCfg.FunctionsBundle == lastBundle {
					return
				}
				logger.Info("function bundle changed; reloading", "old", lastBundle, "new", newCfg.FunctionsBundle)
				newRT, _, rerr := buildServeFuncRuntime(ctx, newCfg, filepath.Dir(adminConfigPath), extractParent, km, logger)
				if rerr != nil {
					logger.Error("function bundle reload failed; keeping previous runtime", "error", rerr)
					return
				}
				lastBundle = newCfg.FunctionsBundle
				if old := swapRT.Swap(newRT); old != nil {
					if cerr := old.Close(); cerr != nil {
						logger.Warn("closing previous function runtime", "error", cerr)
					}
				}
				logger.Info("function runtime reloaded", "bundle", newCfg.FunctionsBundle)
			}))
		}
	}

	// Create engine with HTTP server
	engine = app.NewEngine(cfg, ownerDB, authDB, roles, engineOpts...)

	logger.Info("listening", "port", cfg.Server.Port)

	return engine.Start(ctx)
}
