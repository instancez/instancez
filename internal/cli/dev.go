package cli

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/instancez/instancez/dashboard"
	"github.com/instancez/instancez/internal/adapter/funcs"
	instancezhttp "github.com/instancez/instancez/internal/adapter/http"
	otel "github.com/instancez/instancez/internal/adapter/otel"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/cli/preflight"
	"github.com/instancez/instancez/internal/config"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/telemetry"
	"github.com/spf13/cobra"
)

func newDevCmd() *cobra.Command {
	fs := newDevFlagSet()
	cmd := &cobra.Command{
		Use:   "dev",
		Short: "Start local development server with hot-reload",
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := resolveDevFlags(fs, os.Getenv)
			if err != nil {
				return err
			}
			return runDev(opts)
		},
	}
	cmd.Flags().AddFlagSet(fs.flags)
	return cmd
}

func failPreflight(r preflight.Result) error {
	fmt.Fprintf(os.Stderr, "  ✗ %s — %s\n    hint: %s\n", r.Name, r.Detail, r.FixHint)
	return reported("preflight:" + r.Name)
}

func runDev(opts devOptions) error {
	config.DefaultLocalStorage = true

	// dev runs against a local file + local DB; reject remote config sources
	// before any preflight work so the failure is clear and immediate.
	if err := requireLocalConfig(opts.configPath); err != nil {
		return err
	}

	// Preflight: load dev dotenv first so DSN env vars are visible, then run
	// fail-fast checks before any expensive work.
	_ = config.LoadDotenv(".development.env")

	if generated, err := ensureAPIKeys(".development.env"); err != nil {
		return fmt.Errorf("ensure api keys: %w", err)
	} else if generated {
		fmt.Println("generated INSTANCEZ_PUBLISHABLE_KEY + INSTANCEZ_SECRET_KEY — see .development.env")
	}

	// The superuser-DSN presence check only applies to the env-driven DSN path;
	// embedded Postgres supplies its own DSN directly.
	checks := []preflight.Check{preflight.ConfigValidCheck(opts.configPath)}
	if opts.dbSrc != DevDBSourceEmbedded {
		checks = append(checks, preflight.SuperuserDSNPresentCheck(os.Getenv))
	}
	if r, failed := preflight.RunUntilFail(checks); failed {
		return failPreflight(r)
	}

	cfg, blanked, err := config.LoadLocalWithDotenv(opts.configPath, ".development.env")
	src := readSrc(opts.configPath)
	raw := src.raw
	warnBlanked(os.Stderr, src, blanked)
	if errs := missingEnvReport(raw, err); errs != nil {
		return printPrettyErrors(src, errs)
	}
	if err != nil {
		return err
	}

	errs := config.ValidateLocal(cfg)
	errs = append(errs, config.ValidateEnvNamespace(raw)...)
	if errs != nil {
		return printPrettyErrors(src, errs)
	}
	printWarnings(os.Stderr, src, config.Warnings(cfg))
	printWarnings(os.Stderr, src, config.LocalWarnings(cfg))

	// Build a Source handle for the engine + http deps.
	// In dev mode we also watch .development.env so changes to env vars are
	// picked up without a server restart.
	source := config.NewFileSourceWithEnv(opts.configPath, ".development.env")
	source.Local = true

	if opts.port > 0 {
		cfg.Server.Port = opts.port
	}

	if r := preflight.PortFreeCheck(cfg.Server.Port)(); !r.OK {
		return failPreflight(r)
	}

	// The embedded DSN goes straight to dbConnections, never through env vars.
	var embeddedSuperuserDSN string
	if opts.dbSrc == DevDBSourceEmbedded {
		fmt.Printf("  Starting embedded Postgres 16...\n")
		if cfg.Server.Port > 0 {
			opts.avoidPort = uint32(cfg.Server.Port)
		}
		stop, superuserDSN, err := startEmbeddedPostgres(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  ✗ embedded Postgres failed to start: %v\n    hint: %s\n", err, embeddedPGHint(err))
			return reported("embedded_pg")
		}
		defer stop()
		embeddedSuperuserDSN = superuserDSN
	}

	// Set up logger
	level := slog.LevelInfo
	if opts.verbose {
		level = slog.LevelDebug
	}
	// The OTel bridge (nil unless OTEL_* env is set) fans out the same records
	// to an OTLP exporter without touching stdout. ctx isn't built yet at this
	// point in dev's boot sequence, so Setup gets its own background context —
	// it only uses it for resource/exporter init, not for request lifetime.
	base := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})
	otelHandler, otelShutdown, err := otel.Setup(context.Background())
	if err != nil {
		return fmt.Errorf("telemetry setup: %w", err)
	}
	logger := otel.ComposeLogger(base, otelHandler)

	// Gather startup facts for the sectioned banner printed just before serving.
	banner := newDevBanner(embeddedSuperuserDSN, cfg, opts)

	ctx := context.Background()
	ownerDB, authDB, roles, err := dbConnections(ctx, cfg.Database.Pool, embeddedSuperuserDSN)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}

	// Initialize providers
	email, storage, err := initProviders(ctx, cfg)
	if err != nil {
		return err
	}
	if email != nil {
		banner.email = cfg.Providers.Email.Type
	}
	if storage != nil {
		banner.storage = cfg.Providers.Storage.Type
	}

	km := app.NewJWTKeyManager(ownerDB)
	if d, err := time.ParseDuration(cfg.Auth.JWTExpiry); err == nil {
		km.SetMaxTokenLifetime(d)
	}

	// Function runtime (dev builds: `npm ci` runs in functions/ when a
	// package.json is present, then a worker pool is spawned pointing at the
	// project tree). Nil when no functions are declared.
	funcRT, err := buildDevFuncRuntime(ctx, cfg, opts.configPath, km, logger)
	if err != nil {
		return err
	}
	swap := funcs.NewSwapRuntime(funcRT)
	defer func() { _ = swap.Close() }()
	var funcRuntime domain.FunctionRuntime = swap
	if funcRT != nil {
		banner.functions = len(cfg.Functions)
	}

	// reloadFuncs rebuilds workers from updated code/config without npm ci.
	reloadFuncs := func(newCfg *domain.Config) {
		newCfg = withServerPort(newCfg, cfg.Server.Port)
		rt, err := buildDevFuncRuntimeFast(ctx, newCfg, opts.configPath, km, logger)
		if err != nil {
			logger.Error("functions: reload failed", "error", err)
			return
		}
		prev := swap.Swap(rt)
		if prev != nil {
			_ = prev.Close()
		}
		logger.Info("functions: reloaded", "count", len(newCfg.Functions))
	}

	// Create HTTP server. The Drift/Config closures capture `engine` (declared
	// below) so handlers see live engine state once Start has run; before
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
		DevMode:         true,
		Email:           email,
		Storage:         storage,
		JWTKeys:         km,
		FunctionRuntime: funcRuntime,
		Realtime:        realtimeDeps,
		ConfigPath:      opts.configPath,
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

	// Create and start engine with HTTP server
	engine = app.NewEngine(cfg, ownerDB, authDB, roles,
		app.WithMode(app.ModeDev),
		app.WithMigrate(true),
		app.WithWatch(opts.watch),
		app.WithWatchInterval(opts.watchInterval),
		app.WithConfigPath(opts.configPath),
		app.WithConfigSource(source),
		app.WithLogger(logger),
		app.WithHTTPServer(httpServer),
		app.WithFunctionReload(reloadFuncs),
		app.WithOTelShutdown(otelShutdown),
		app.WithOnReady(func() { captureDevReady(banner.dbURL != "", len(cfg.Functions), len(cfg.Tables)) }),
		app.WithOnRuntimeError(captureDevRuntimeError),
	)

	banner.print()

	if opts.watch {
		// Watch the functions/ directory for JS/TS code edits that don't
		// touch instancez.yaml — those won't trigger the config watcher.
		// The folder may not exist yet; the watcher arms when it appears. Reload
		// against the engine's live config (not the boot snapshot) so a function
		// added at runtime is picked up: the create path adds the config entry
		// via PUT /config before the write.
		functionsDir := filepath.Join(filepath.Dir(opts.configPath), "functions")
		go watchFunctionsDir(ctx, functionsDir, engine.Config, reloadFuncs, logger)
	}

	// Start engine (blocks until shutdown signal)
	return engine.Start(ctx)
}

// processStart approximates process start for dev_ready's duration_ms.
var processStart = time.Now()

func captureDevReady(embedded bool, functions, tables int) {
	if tele == nil {
		return
	}
	props := map[string]any{"duration_ms": time.Since(processStart).Milliseconds(), "embedded_pg": embedded, "functions": functions, "tables": tables}
	tele.Capture("dev_ready", props)
}

const maxDevRuntimeErrors = 10

var devErrs = struct {
	sync.Mutex
	seen map[string]bool
}{seen: map[string]bool{}}

// captureDevRuntimeError sends each distinct failure once, at most maxDevRuntimeErrors per run.
func captureDevRuntimeError(err error) {
	if tele == nil || err == nil {
		return
	}
	class, expected, msg := classifyErr(err)
	msg = telemetry.Sanitize(msg, teleEnv{}.homeDir())
	devErrs.Lock()
	key := class + "\x00" + msg
	send := !devErrs.seen[key] && len(devErrs.seen) < maxDevRuntimeErrors
	if send {
		devErrs.seen[key] = true
	}
	devErrs.Unlock()
	if send {
		tele.Capture("dev_runtime_error", map[string]any{"error_class": class, "expected": expected, "error_message": msg})
	}
}

// devBanner holds the facts gathered during startup so the human-facing
// summary can be printed as one grouped, sectioned block rather than a running
// commentary interleaved with the structured logger.
type devBanner struct {
	dbURL     string // embedded superuser DSN; "" when Postgres is external
	email     string // email provider type, "" if none
	storage   string // storage provider type, "" if none
	functions int    // code functions loaded, -1 if the runtime is absent
	cfg       *domain.Config
	opts      devOptions
}

// newDevBanner takes only the embedded DSN, so an external DSN can never reach the banner.
func newDevBanner(embeddedDSN string, cfg *domain.Config, opts devOptions) devBanner {
	return devBanner{dbURL: embeddedDSN, functions: -1, cfg: cfg, opts: opts}
}

// print writes the sectioned dev startup summary to stdout.
func (b devBanner) print() { b.write(os.Stdout) }

// write renders the sectioned dev startup summary to w.
func (b devBanner) write(w io.Writer) {
	port := b.cfg.Server.Port
	// The banner is a best-effort write to stdout; a write error here isn't
	// actionable, so swallow it once here rather than at every line.
	pf := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

	pf("\n  instancez v%s\n", version)

	pf("\n  Database\n")
	if b.dbURL != "" {
		pf("    ✓ Embedded Postgres 16 ready\n")
		pf("    URL        %s\n", b.dbURL)
	}
	pf("    ✓ Connected (owner + authenticator)\n")

	pf("\n  Schema\n")
	pf("    ✓ Valid\n")
	pf("    Tables           %d\n", len(b.cfg.Tables))
	pf("    Storage buckets  %d\n", len(b.cfg.Storage))
	pf("    RPC functions    %d\n", len(b.cfg.RPC))
	if b.cfg.Auth != nil {
		pf("    Auth             enabled\n")
	} else {
		pf("    Auth             disabled\n")
	}

	if b.storage != "" || b.email != "" {
		pf("\n  Providers\n")
		if b.storage != "" {
			pf("    ✓ Storage: %s\n", b.storage)
		}
		if b.email != "" {
			pf("    ✓ Email: %s\n", b.email)
		}
	}

	if b.functions >= 0 {
		pf("\n  Functions\n")
		pf("    ✓ %d function(s) · runtime ready\n", b.functions)
	}

	pf("\n  API Keys\n")
	pf("    Publishable  %s\n", os.Getenv("INSTANCEZ_PUBLISHABLE_KEY"))
	pf("    Secret       %s\n", os.Getenv("INSTANCEZ_SECRET_KEY"))

	pf("\n  Server\n")
	pf("    API        http://localhost:%d\n", port)
	if b.opts.dashboard != DashboardDisabled {
		pf("    Dashboard  http://localhost:%d/dashboard\n", port)
	}
	if b.opts.dashboard != DashboardReadwrite {
		pf("    Dashboard mode: %s\n", b.opts.dashboard)
	}

	if b.opts.watch {
		pf("\n  Watching for changes… (Ctrl+C to stop)\n")
	} else {
		pf("\n  Watch disabled\n")
	}
}

// isFunctionRuntimeShim reports whether name is a runtime worker shim
// (".inz-worker-<rand>.mjs"). The runtime writes a fresh shim into functions/
// on every reload, so the dev watcher must ignore it; otherwise each reload
// triggers another. Mirrors the skip in bundle.go.
func isFunctionRuntimeShim(name string) bool {
	return strings.HasPrefix(name, ".inz-worker-") && strings.HasSuffix(name, ".mjs")
}

// isUnder reports whether name is root itself or sits below it.
func isUnder(root, name string) bool {
	root, name = filepath.Clean(root), filepath.Clean(name)
	return name == root || strings.HasPrefix(name, root+string(filepath.Separator))
}

// inSkippedDir reports whether name sits under a dependency or dot directory
// below root, whose churn (npm installs, caches) must not trigger reloads.
func inSkippedDir(root, name string) bool {
	rel, err := filepath.Rel(root, filepath.Dir(name))
	// root itself has Dir(root) outside root, so Rel yields ".." and must not count as a dot dir.
	if err != nil || rel == "." || filepath.Clean(name) == filepath.Clean(root) {
		return false
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "node_modules" || strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

// addWatchTree watches root and every subdirectory except node_modules and
// dot directories. A root that is not a directory is ignored.
func addWatchTree(w *fsnotify.Watcher, root string) error {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if path != root && (d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
			return filepath.SkipDir
		}
		return w.Add(path)
	})
}

// watchFunctionsDir watches a functions directory and calls reload whenever a
// source file inside it changes. getConfig supplies the live engine config so a
// function added at runtime is picked up. A 300ms debounce coalesces saves.
func watchFunctionsDir(
	ctx context.Context,
	dir string,
	getConfig func() *domain.Config,
	reload func(*domain.Config),
	logger *slog.Logger,
) {
	watchFunctionsDirReady(ctx, dir, getConfig, reload, logger, nil)
}

// watchFunctionsDirReady closes ready (when non-nil) once the parent-dir watch is armed, plus the tree watch if functions/ exists.
func watchFunctionsDirReady(
	ctx context.Context,
	dir string,
	getConfig func() *domain.Config,
	reload func(*domain.Config),
	logger *slog.Logger,
	ready chan<- struct{},
) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		logger.Warn("functions watcher: init failed", "error", err)
		return
	}
	defer func() { _ = w.Close() }()

	// Parent first, so a folder created during the tree scan still fires an event.
	if err := w.Add(filepath.Dir(dir)); err != nil {
		logger.Warn("functions watcher: watch failed", "dir", filepath.Dir(dir), "error", err)
		return
	}
	if err := addWatchTree(w, dir); err != nil {
		logger.Warn("functions watcher: watch failed", "dir", dir, "error", err)
		return
	}
	if ready != nil {
		close(ready)
	}

	var debounce *time.Timer
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
				continue
			}
			if !isUnder(dir, ev.Name) || isFunctionRuntimeShim(filepath.Base(ev.Name)) || inSkippedDir(dir, ev.Name) {
				continue
			}
			if ev.Op&fsnotify.Create != 0 {
				_ = addWatchTree(w, ev.Name) // new subdirectory; no-op for files
			}
			if debounce != nil {
				debounce.Stop()
			}
			debounce = time.AfterFunc(300*time.Millisecond, func() {
				logger.Info("functions: code change detected, reloading", "file", filepath.Base(ev.Name))
				reload(getConfig())
			})
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			logger.Warn("functions watcher: error", "error", err)
		}
	}
}

// withServerPort returns a copy of cfg listening on port. A reloaded config is
// parsed fresh, so it would otherwise lose the --port override.
func withServerPort(cfg *domain.Config, port int) *domain.Config {
	c := *cfg
	c.Server.Port = port
	return &c
}
