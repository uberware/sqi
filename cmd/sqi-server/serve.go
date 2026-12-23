// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/uberware/sqi/internal/config"
	"github.com/uberware/sqi/internal/diag"
	sqilog "github.com/uberware/sqi/internal/log"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/server"
	"github.com/uberware/sqi/internal/winsvc"
)

// serveFlags holds values for flags specific to the serve subcommand.
var serveFlags struct {
	HTTPAddr             string
	HTTPCORSOrigins      []string
	OpenJDEnforceLimits  bool
	AuthEnabled          bool
	AuthValidateJobOwner bool
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the sqi-server",
	Long: `Start the sqi-server, running the scheduler, REST API, WebSocket gateway,
embedded NATS JetStream broker, and embedded web UI.

The server runs until it receives SIGINT or SIGTERM (or, when started by the
Windows Service Control Manager, a service stop), then shuts down gracefully:
it drains in-flight NATS messages, waits for active HTTP requests to complete,
and flushes the state store.`,
	RunE: runServe,
}

func init() {
	serveCmd.Flags().StringVar(
		&serveFlags.HTTPAddr,
		"http-addr", "",
		"HTTP listen address (overrides config file and SQI_HTTP_ADDR)",
	)
	serveCmd.Flags().StringSliceVar(
		&serveFlags.HTTPCORSOrigins,
		"http-cors-origins", nil,
		"comma-separated browser origins allowed by CORS "+
			"(overrides config file and SQI_HTTP_CORS_ORIGINS)",
	)
	serveCmd.Flags().BoolVar(
		&serveFlags.OpenJDEnforceLimits,
		"openjd-enforce-limits", true,
		"enforce OpenJD quantitative limits during submission (overrides config file and SQI_OPENJD_ENFORCE_LIMITS)",
	)
	serveCmd.Flags().BoolVar(
		&serveFlags.AuthEnabled,
		"auth-enabled", false,
		"enable the authentication gate (overrides config file and SQI_AUTH_ENABLED)",
	)
	serveCmd.Flags().BoolVar(
		&serveFlags.AuthValidateJobOwner,
		"auth-validate-job-owner", true,
		"reject a job submission whose owner names no known user "+
			"(overrides config file and SQI_AUTH_VALIDATE_JOB_OWNER)",
	)
}

func runServe(cmd *cobra.Command, _ []string) error {
	overrides := persistentFlagOverrides()
	if cmd.Flags().Changed("http-addr") {
		overrides.HTTPAddr = serveFlags.HTTPAddr
	}
	if cmd.Flags().Changed("http-cors-origins") {
		overrides.HTTPCORSOrigins = serveFlags.HTTPCORSOrigins
	}
	if cmd.Flags().Changed("openjd-enforce-limits") {
		overrides.EnforceLimits = &serveFlags.OpenJDEnforceLimits
	}
	if cmd.Flags().Changed("auth-enabled") {
		overrides.AuthEnabled = &serveFlags.AuthEnabled
	}
	if cmd.Flags().Changed("auth-validate-job-owner") {
		overrides.ValidateJobOwner = &serveFlags.AuthValidateJobOwner
	}
	// winsvc.Run cancels ctx on SIGINT/SIGTERM in a console, or on a service
	// Stop/PreShutdown when the Windows SCM started us. A service runs in its
	// config file's directory (Run makes --config absolute first, and refuses to
	// start without one), and config is loaded inside so a load failure reaches
	// the service's log.
	return winsvc.Run("sqi-server", &persistentFlags.ConfigFile, func(ctx context.Context) error {
		return serve(ctx, overrides)
	})
}

// serve loads configuration, builds the logger and runs the server until ctx
// is canceled.
func serve(ctx context.Context, overrides config.FlagOverrides) error {
	cfg, src, err := config.LoadWithSources(persistentFlags.ConfigFile, overrides)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if errs := config.Validate(cfg); len(errs) > 0 {
		var b strings.Builder
		for _, e := range errs {
			fmt.Fprintf(&b, "  %s\n", e)
		}
		return fmt.Errorf("%d configuration error(s):\n%s", len(errs), b.String())
	}

	// ── Diagnostic buffer ─────────────────────────────────────────────────────
	// Created before the logger (when enabled) so the server's own logs are
	// captured from the very first line via the server sink wired into the
	// logger below. Remains nil when diagnostics are disabled, in which case the
	// logger is built without a sink and the diagnostics endpoint returns 503.
	var diagBuf *diag.Buffer
	if cfg.Diagnostics.BufferSize > 0 {
		diagBuf = diag.NewBuffer(cfg.Diagnostics.BufferSize, nil)
	}

	// ── Logger ────────────────────────────────────────────────────────────────
	out, err := winsvc.LogOutput(ctx, cfg.Log.File, cfg.Log.MaxSizeMB, cfg.Log.MaxBackups)
	if err != nil {
		return fmt.Errorf("open log output: %w", err)
	}
	defer out.Close()
	var sink sqilog.Sink
	if diagBuf != nil {
		sink = diag.NewServerSink(diagBuf)
	}
	logger, err := sqilog.NewWithSink(cfg.Log.Level, cfg.Log.Format, out, sink)
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}

	warnIgnoredStoreKeys(ctx, logger, cfg, src)
	warnRateLimitOff(ctx, logger, cfg)

	// ── Run ───────────────────────────────────────────────────────────────────
	// Map the layered config into the scheduler's tuning parameters. Other
	// scheduler fields keep their normalized defaults.
	schedCfg := scheduler.DefaultConfig()
	schedCfg.WorkerTimeout = cfg.Scheduler.HeartbeatTimeout
	schedCfg.OfflineWorkerRetention = cfg.Scheduler.OfflineWorkerRetention
	schedCfg.JobRetention = cfg.Scheduler.JobRetention
	schedCfg.JobRetentionIncludeFailed = cfg.Scheduler.JobRetentionIncludeFailed
	schedCfg.UnschedulableGrace = cfg.Scheduler.UnschedulableGrace
	schedCfg.HoldWorkerAfter = cfg.Scheduler.HoldWorkerAfter
	schedCfg.ReconcileGrace = cfg.Scheduler.ReconcileGrace
	schedCfg.DefaultMaxAttempts = cfg.Scheduler.DefaultMaxAttempts
	schedCfg.RetryDelay = cfg.Scheduler.RetryDelay
	schedCfg.DefaultStallTimeout = cfg.Scheduler.DefaultStallTimeout
	schedCfg.DefaultFailureLimit = cfg.Scheduler.DefaultFailureLimit
	schedCfg.DefaultWorkerFailureLimit = cfg.Scheduler.DefaultWorkerFailureLimit
	schedCfg.DefaultWorkerFailureCooldown = cfg.Scheduler.DefaultWorkerFailureCooldown
	schedCfg.WorkerFailureMaxCooldown = cfg.Scheduler.WorkerFailureMaxCooldown
	schedCfg.QuarantineJobs = cfg.Scheduler.WorkerQuarantine.Jobs
	schedCfg.QuarantineWindow = cfg.Scheduler.WorkerQuarantine.Window
	schedCfg.QuarantineMaxFraction = cfg.Scheduler.WorkerQuarantine.MaxFraction

	srv := server.New(serverConfig(cfg, schedCfg), logger, diagBuf)
	if err := srv.Run(ctx); err != nil {
		// A demotion's loss was logged at ERROR where it was found, and the
		// exit at INFO by the server; a second ERROR would read as a crash.
		if !errors.Is(err, server.ErrDemoted) {
			logger.ErrorContext(ctx, "sqi-server exited with error", slog.Any("error", err))
		}
		return err
	}
	return nil
}

// ignoredStoreKeys names the SQLite-only store keys (store.sqlite_path,
// store.checkpoint_interval, store.wal_size_limit) that the operator set
// although store.driver is postgres, where they do nothing. It is empty on the
// SQLite driver, and for a key nobody set: src records what the config file or
// environment decided, so a value that only equals its default is not
// reported.
func ignoredStoreKeys(cfg config.Config, src config.Sources) []string {
	if cfg.Store.Driver != config.StoreDriverPostgres {
		return nil
	}
	var keys []string
	if src.StoreSQLitePath {
		keys = append(keys, "store.sqlite_path")
	}
	if src.StoreCheckpointInterval {
		keys = append(keys, "store.checkpoint_interval")
	}
	if src.StoreWALSizeLimit {
		keys = append(keys, "store.wal_size_limit")
	}
	return keys
}

// warnIgnoredStoreKeys logs one warning per [ignoredStoreKeys] entry, so an
// operator who moved to PostgreSQL and left the SQLite settings in place is
// told they have no effect.
func warnIgnoredStoreKeys(ctx context.Context, logger *slog.Logger, cfg config.Config, src config.Sources) {
	for _, key := range ignoredStoreKeys(cfg, src) {
		logger.WarnContext(ctx, key+" is ignored when store.driver is postgres")
	}
}

// warnRateLimitOff warns when auth is on and the HTTP rate limiter is off:
// the limiter is the only capacity guard in front of /auth/login and
// /workers/enroll (see docs/auth.md).
func warnRateLimitOff(ctx context.Context, logger *slog.Logger, cfg config.Config) {
	if cfg.Auth.Enabled && !cfg.HTTP.RateLimit.Enabled {
		logger.WarnContext(ctx, "http.rate_limit.enabled is false with auth enabled: nothing limits requests to /auth/login or /workers/enroll")
	}
}

// serverConfig maps the layered [config.Config] the CLI loaded onto the
// [server.Config] the server runs with.
//
// It is separate from runServe so the mapping can be tested: runServe boots
// NATS, the store and a listening socket and then blocks on signals. Every
// field here is a hand-written assignment between two structs with matching
// field types, where a dropped or transposed line still compiles and starts
// (see TestServerConfig_CarriesTheExprCostBounds).
func serverConfig(cfg config.Config, schedCfg scheduler.Config) server.Config {
	return server.Config{
		HTTPAddr:                     cfg.HTTP.Addr,
		HTTPTLS:                      cfg.HTTP.TLS,
		CORSOrigins:                  cfg.HTTP.CORSOrigins,
		NATS:                         cfg.NATS,
		SQLitePath:                   cfg.Store.SQLitePath,
		EnablePprof:                  cfg.HTTP.EnablePprof,
		DisableRateLimit:             !cfg.HTTP.RateLimit.Enabled,
		WSMaxSubscriptions:           cfg.HTTP.WebSocket.MaxSubscriptions,
		CheckpointInterval:           cfg.Store.CheckpointInterval,
		SQLiteWALSizeLimit:           cfg.Store.WALSizeLimitBytes(),
		StoreDriver:                  cfg.Store.Driver,
		PostgresDSN:                  cfg.Store.Postgres.DSN,
		PostgresMaxConns:             cfg.Store.Postgres.MaxConns,
		PostgresReadMaxConns:         cfg.Store.Postgres.ReadMaxConns,
		DiscoveryEnabled:             cfg.Discovery.Enabled,
		DiscoveryInstanceName:        cfg.Discovery.InstanceName,
		EnforceOpenJDLimits:          cfg.OpenJD.EnforceLimits,
		OpenJDExprLimits:             server.ExprLimitsFromConfig(cfg.OpenJD),
		OpenJDExprSubmissionDeadline: cfg.OpenJD.ExprSubmissionDeadline,
		PresetLibraryURL:             cfg.PresetLibrary.URL,
		AuthEnabled:                  cfg.Auth.Enabled,
		AuthValidateJobOwner:         cfg.Auth.ValidateJobOwner,
		AuthSessionTTL:               cfg.Auth.Session.TTL,
		AuthCookieName:               cfg.Auth.Session.CookieName,
		AuthCookieSecure:             cfg.Auth.Session.CookieSecure,
		AuthBootstrapUsername:        cfg.Auth.Bootstrap.Username,
		AuthBootstrapPassword:        cfg.Auth.Bootstrap.Password,
		AuthLDAP:                     cfg.Auth.LDAP,
		AuthOIDC:                     cfg.Auth.OIDC,
		Scheduler:                    schedCfg,
		Capacity:                     cfg.Capacity,
		HA:                           cfg.HA,
		// Always seed: internal/config has no setting for it.
		SeedDefaults: true,
	}
}
