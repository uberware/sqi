// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uberware/sqi/internal/auth/oidc"
	"github.com/uberware/sqi/internal/auth/policy"
	"github.com/uberware/sqi/internal/auth/rolemap"
	sqilog "github.com/uberware/sqi/internal/log"
)

// ValidationError describes a single configuration error with the field path
// that is invalid and an actionable message explaining how to fix it.
type ValidationError struct {
	// Field is the dot-separated config path, e.g. "http.addr" or
	// "scheduler.max_tasks_per_worker". It mirrors the YAML key hierarchy.
	Field string
	// Message describes what is wrong and how to correct it.
	Message string
}

func (e ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// Validate checks cfg for missing or invalid values. It returns all violations
// found in a single pass so callers can report every problem at once rather
// than failing on the first one.
//
// A nil or empty slice means the configuration is valid.
func Validate(cfg Config) []ValidationError {
	var errs []ValidationError
	errs = append(errs, validateHTTP(cfg.HTTP)...)
	errs = append(errs, validateNATS(cfg.NATS, cfg.Discovery.Enabled)...)
	errs = append(errs, validateStore(cfg.Store)...)
	errs = append(errs, validateLog(cfg.Log)...)
	errs = append(errs, validateScheduler(cfg.Scheduler)...)
	errs = append(errs, validateDiscovery(cfg.Discovery)...)
	errs = append(errs, validateDiagnostics(cfg.Diagnostics)...)
	errs = append(errs, validateOpenJD(cfg.OpenJD)...)
	errs = append(errs, validateAuth(cfg.Auth)...)
	errs = append(errs, validateHA(cfg)...)
	errs = append(errs, validateCapacity(cfg.Capacity)...)
	return errs
}

func validateHTTP(cfg HTTPConfig) []ValidationError {
	if cfg.Addr == "" {
		return []ValidationError{{
			Field:   "http.addr",
			Message: "must not be empty; set SQI_HTTP_ADDR or http.addr in the config file",
		}}
	}
	if err := validateTCPAddr(cfg.Addr); err != nil {
		return []ValidationError{{
			Field:   "http.addr",
			Message: fmt.Sprintf("invalid address %q: %s", cfg.Addr, err),
		}}
	}
	errs := validateCORSOrigins(cfg.CORSOrigins)
	errs = append(errs, validateWebSocket(cfg.WebSocket)...)
	return append(errs, validateHTTPTLS(cfg.TLS)...)
}

// validateWebSocket rejects a negative subscription cap; 0 means no cap.
func validateWebSocket(cfg WebSocketConfig) []ValidationError {
	if cfg.MaxSubscriptions < 0 {
		return []ValidationError{{
			Field:   "http.websocket.max_subscriptions",
			Message: fmt.Sprintf("must be 0 (no cap) or more, got %d", cfg.MaxSubscriptions),
		}}
	}
	return nil
}

// validateCORSOrigins rejects origins go-chi/cors can never match, so a typo
// fails loudly at boot instead of silently at request time.
func validateCORSOrigins(origins []string) []ValidationError {
	var errs []ValidationError
	for _, o := range origins {
		if o == "*" {
			continue
		}
		if strings.ContainsAny(o, " \t") {
			errs = append(errs, ValidationError{
				Field:   "http.cors_origins",
				Message: fmt.Sprintf("origin %q must not contain whitespace", o),
			})
			continue
		}
		if strings.Contains(o, "*") {
			// go-chi/cors treats any embedded '*' as a prefix/suffix wildcard,
			// so "https://*.example.com" or "https://app.example.com*" would be
			// honored, with credentials when auth is enabled, letting an
			// attacker-registrable origin use the victim's session cookie. Only
			// the bare "*" (handled above) is supported.
			errs = append(errs, ValidationError{
				Field:   "http.cors_origins",
				Message: fmt.Sprintf("origin %q must not contain a wildcard %q; wildcard patterns are not supported — name explicit origins (only a bare %q is allowed)", o, "*", "*"),
			})
			continue
		}
		u, err := url.Parse(o)
		if err != nil || u.Scheme == "" || u.Host == "" {
			errs = append(errs, ValidationError{
				Field:   "http.cors_origins",
				Message: fmt.Sprintf("origin %q must be scheme://host[:port] or %q", o, "*"),
			})
			continue
		}
		if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, ValidationError{
				Field:   "http.cors_origins",
				Message: fmt.Sprintf("origin %q must not include a path, query, or fragment (drop the trailing slash)", o),
			})
		}
	}
	return errs
}

// validateNATS checks the nats block. discoveryEnabled says whether the
// broker URL is advertised over mDNS, which decides whether
// nats.external.urls[0] is held to the rules for an advertised URL.
func validateNATS(cfg NATSConfig, discoveryEnabled bool) []ValidationError {
	var errs []ValidationError
	switch cfg.Mode {
	case "", NATSModeEmbedded:
		errs = append(errs, validateNATSEmbedded(cfg.Embedded)...)
	case NATSModeExternal:
		errs = append(errs, validateNATSExternal(cfg, discoveryEnabled)...)
	default:
		errs = append(errs, ValidationError{
			Field:   "nats.mode",
			Message: fmt.Sprintf("must be embedded or external, got %q; set SQI_NATS_MODE or nats.mode", cfg.Mode),
		})
	}
	return append(errs, validateNATSAuth(cfg.Auth)...)
}

func validateNATSEmbedded(cfg NATSEmbeddedConfig) []ValidationError {
	var errs []ValidationError
	if cfg.Addr == "" {
		errs = append(errs, ValidationError{
			Field:   "nats.embedded.addr",
			Message: "must not be empty; set SQI_NATS_EMBEDDED_ADDR or nats.embedded.addr in the config file",
		})
	} else if err := validateTCPAddr(cfg.Addr); err != nil {
		errs = append(errs, ValidationError{
			Field:   "nats.embedded.addr",
			Message: fmt.Sprintf("invalid address %q: %s", cfg.Addr, err),
		})
	}
	if cfg.DataDir == "" {
		errs = append(errs, ValidationError{
			Field:   "nats.embedded.data_dir",
			Message: "must not be empty; set SQI_NATS_EMBEDDED_DATA_DIR or nats.embedded.data_dir in the config file",
		})
	}
	if cfg.MaxStoreMB <= 0 {
		errs = append(errs, ValidationError{
			Field:   "nats.embedded.max_store_mb",
			Message: fmt.Sprintf("must be > 0, got %d; set SQI_NATS_EMBEDDED_MAX_STORE_MB or nats.embedded.max_store_mb", cfg.MaxStoreMB),
		})
	}
	// TLS is validated independently of auth: a farm running TLS with broker
	// authentication off must still have its certificates checked at load.
	errs = append(errs, validateNATSTLS(cfg.TLS)...)
	return append(errs, validateEmbeddedAdvertiseURL(cfg)...)
}

// validateNATSAuth checks the settings shared by both broker modes.
func validateNATSAuth(cfg NATSAuthConfig) []ValidationError {
	var errs []ValidationError
	if d := cfg.UserTTL; d < MinNATSAuthUserTTL || d > MaxNATSAuthUserTTL {
		errs = append(errs, ValidationError{
			Field: "nats.auth.user_ttl",
			Message: fmt.Sprintf(
				"must be between %s and %s, got %s; set SQI_NATS_AUTH_USER_TTL or nats.auth.user_ttl",
				MinNATSAuthUserTTL, MaxNATSAuthUserTTL, d,
			),
		})
	}
	// A disabled auth block produces no join-token errors, the same rule
	// validateAuth follows: turning a feature off must not stop a server from
	// starting over a value nothing reads.
	if !cfg.Enabled {
		return errs
	}
	if d := cfg.JoinTokenTTL; d < MinNATSAuthJoinTokenTTL || d > MaxNATSAuthJoinTokenTTL {
		errs = append(errs, ValidationError{
			Field: "nats.auth.join_token_ttl",
			Message: fmt.Sprintf(
				"must be between %s and %s, got %s; set %s or %s",
				MinNATSAuthJoinTokenTTL, MaxNATSAuthJoinTokenTTL, d,
				"SQI_NATS_AUTH_JOIN_TOKEN_TTL", "nats.auth.join_token_ttl",
			),
		})
	}
	return errs
}

// validateStore checks the selected driver's settings. An empty driver is the
// SQLite default, so a zero Config still reports store.sqlite_path.
func validateStore(cfg StoreConfig) []ValidationError {
	switch cfg.Driver {
	case "", StoreDriverSQLite:
		return validateSQLiteStore(cfg)
	case StoreDriverPostgres:
		return validatePostgresStore(cfg.Postgres)
	default:
		return []ValidationError{{
			Field:   "store.driver",
			Message: fmt.Sprintf("must be sqlite or postgres, got %q; set SQI_STORE_DRIVER or store.driver", cfg.Driver),
		}}
	}
}

func validatePostgresStore(cfg PostgresStoreConfig) []ValidationError {
	var errs []ValidationError
	if cfg.DSN == "" {
		errs = append(errs, ValidationError{
			Field:   "store.postgres.dsn",
			Message: "must not be empty when store.driver is postgres; set SQI_STORE_POSTGRES_DSN or store.postgres.dsn",
		})
	}
	if cfg.MaxConns < 2 || cfg.MaxConns > 1000 {
		errs = append(errs, ValidationError{
			Field:   "store.postgres.max_conns",
			Message: fmt.Sprintf("must be between 2 and 1000, got %d; set SQI_STORE_POSTGRES_MAX_CONNS or store.postgres.max_conns", cfg.MaxConns),
		})
	}
	if cfg.ReadMaxConns < 1 || cfg.ReadMaxConns > 1000 {
		errs = append(errs, ValidationError{
			Field:   "store.postgres.read_max_conns",
			Message: fmt.Sprintf("must be between 1 and 1000, got %d; set SQI_STORE_POSTGRES_READ_MAX_CONNS or store.postgres.read_max_conns", cfg.ReadMaxConns),
		})
	}
	return errs
}

// SQLitePathIsURI reports whether path is a SQLite "file:" URI. A SQLite path
// is a file path: backup, restore, store copy and the server's lock file all
// read it as one, so a URI is refused wherever the path is given. It matches
// internal/store/sqlite's isURI, which config cannot import without pulling in
// the SQLite driver.
func SQLitePathIsURI(path string) bool {
	return len(path) >= 5 && strings.EqualFold(path[:5], "file:")
}

func validateSQLiteStore(cfg StoreConfig) []ValidationError {
	var errs []ValidationError
	if cfg.SQLitePath == "" {
		errs = append(errs, ValidationError{
			Field:   "store.sqlite_path",
			Message: "must not be empty; set SQI_STORE_SQLITE_PATH or store.sqlite_path in the config file",
		})
	}
	if SQLitePathIsURI(cfg.SQLitePath) {
		errs = append(errs, ValidationError{
			Field:   "store.sqlite_path",
			Message: fmt.Sprintf("must be a file path, not a file: URI, got %q", cfg.SQLitePath),
		})
	}
	if cfg.CheckpointInterval <= 0 {
		errs = append(errs, ValidationError{
			Field: "store.checkpoint_interval",
			Message: fmt.Sprintf(
				"must be > 0, got %s; set SQI_STORE_CHECKPOINT_INTERVAL or store.checkpoint_interval",
				cfg.CheckpointInterval,
			),
		})
	}
	if m := cfg.WALSizeLimit.MaxMB; m < 1 || m > MaxWALSizeLimitMB {
		errs = append(errs, ValidationError{
			Field: "store.wal_size_limit.max_mb",
			Message: fmt.Sprintf(
				"must be between 1 and %d, got %d; set SQI_STORE_WAL_SIZE_LIMIT_MAX_MB or store.wal_size_limit.max_mb",
				MaxWALSizeLimitMB, m,
			),
		})
	}
	return errs
}

func validateLog(cfg LogConfig) []ValidationError {
	var errs []ValidationError
	switch strings.ToLower(cfg.Level) {
	case "debug", "info", "warn", "error":
		// valid
	case "":
		errs = append(errs, ValidationError{
			Field:   "log.level",
			Message: "must not be empty; accepted values: debug, info, warn, error",
		})
	default:
		errs = append(errs, ValidationError{
			Field:   "log.level",
			Message: fmt.Sprintf("unknown level %q; accepted values: debug, info, warn, error", cfg.Level),
		})
	}
	switch strings.ToLower(cfg.Format) {
	case "json", "text":
		// valid
	case "":
		errs = append(errs, ValidationError{
			Field:   "log.format",
			Message: "must not be empty; accepted values: json, text",
		})
	default:
		errs = append(errs, ValidationError{
			Field:   "log.format",
			Message: fmt.Sprintf("unknown format %q; accepted values: json, text", cfg.Format),
		})
	}
	errs = append(errs, validateLogFile(cfg)...)
	return errs
}

// validateLogFile checks log.file and its rotation limits. An explicitly
// configured file's directory must already exist: the server does not create
// directories on an operator's behalf (the Windows service-mode default is the
// exception, created by internal/winsvc).
func validateLogFile(cfg LogConfig) []ValidationError {
	var errs []ValidationError
	if cfg.MaxSizeMB <= 0 {
		errs = append(errs, ValidationError{
			Field:   "log.max_size_mb",
			Message: fmt.Sprintf("must be greater than 0, got %d", cfg.MaxSizeMB),
		})
	}
	if cfg.MaxBackups < 0 {
		errs = append(errs, ValidationError{
			Field:   "log.max_backups",
			Message: fmt.Sprintf("must not be negative, got %d", cfg.MaxBackups),
		})
	}
	if msg := sqilog.FileProblem(cfg.File, "sqi-server.log"); msg != "" {
		errs = append(errs, ValidationError{Field: "log.file", Message: msg})
	}
	return errs
}

func validateScheduler(cfg SchedulerConfig) []ValidationError {
	var errs []ValidationError
	if cfg.HeartbeatTimeout <= 0 {
		errs = append(errs, ValidationError{
			Field: "scheduler.heartbeat_timeout",
			Message: fmt.Sprintf(
				"must be > 0, got %s; set SQI_SCHEDULER_HEARTBEAT_TIMEOUT or scheduler.heartbeat_timeout",
				cfg.HeartbeatTimeout,
			),
		})
	}
	if cfg.TickInterval <= 0 {
		errs = append(errs, ValidationError{
			Field: "scheduler.tick_interval",
			Message: fmt.Sprintf(
				"must be > 0, got %s; set SQI_SCHEDULER_TICK_INTERVAL or scheduler.tick_interval",
				cfg.TickInterval,
			),
		})
	}
	if cfg.MaxTasksPerWorker < 1 {
		errs = append(errs, ValidationError{
			Field: "scheduler.max_tasks_per_worker",
			Message: fmt.Sprintf(
				"must be ≥ 1, got %d; set SQI_SCHEDULER_MAX_TASKS_PER_WORKER or scheduler.max_tasks_per_worker",
				cfg.MaxTasksPerWorker,
			),
		})
	}
	if cfg.UnschedulableGrace < 0 {
		errs = append(errs, ValidationError{
			Field: "scheduler.unschedulable_grace",
			Message: fmt.Sprintf(
				"must be >= 0 (0 disables the sweep), got %s; set SQI_SCHEDULER_UNSCHEDULABLE_GRACE or scheduler.unschedulable_grace",
				cfg.UnschedulableGrace,
			),
		})
	}
	if cfg.HoldWorkerAfter < 0 {
		errs = append(errs, ValidationError{
			Field: "scheduler.hold_worker_after",
			Message: fmt.Sprintf(
				"must be >= 0 (0 never holds a worker), got %s; set SQI_SCHEDULER_HOLD_WORKER_AFTER or scheduler.hold_worker_after",
				cfg.HoldWorkerAfter,
			),
		})
	}
	if cfg.ReconcileGrace < 0 || (cfg.ReconcileGrace > 0 && cfg.ReconcileGrace < cfg.HeartbeatTimeout) {
		errs = append(errs, ValidationError{
			Field: "scheduler.reconcile_grace",
			Message: fmt.Sprintf(
				"must be 0 (disabled) or at least scheduler.heartbeat_timeout (%s), got %s; "+
					"set SQI_SCHEDULER_RECONCILE_GRACE or scheduler.reconcile_grace",
				cfg.HeartbeatTimeout, cfg.ReconcileGrace,
			),
		})
	}
	if cfg.DefaultMaxAttempts < 1 {
		errs = append(errs, ValidationError{
			Field: "scheduler.default_max_attempts",
			Message: fmt.Sprintf(
				"must be >= 1 (1 disables auto-retry), got %d; set SQI_SCHEDULER_DEFAULT_MAX_ATTEMPTS or scheduler.default_max_attempts",
				cfg.DefaultMaxAttempts,
			),
		})
	}
	if cfg.RetryDelay < 0 {
		errs = append(errs, ValidationError{
			Field: "scheduler.retry_delay",
			Message: fmt.Sprintf(
				"must be >= 0 (0 = immediate), got %s; set SQI_SCHEDULER_RETRY_DELAY or scheduler.retry_delay",
				cfg.RetryDelay,
			),
		})
	}
	if cfg.DefaultStallTimeout != 0 && (cfg.DefaultStallTimeout < time.Minute || cfg.DefaultStallTimeout > 24*time.Hour) {
		errs = append(errs, ValidationError{
			Field: "scheduler.default_stall_timeout",
			Message: fmt.Sprintf(
				"must be 0 (stall detection off) or between 1m and 24h, got %s; "+
					"set SQI_SCHEDULER_DEFAULT_STALL_TIMEOUT or scheduler.default_stall_timeout",
				cfg.DefaultStallTimeout,
			),
		})
	}
	if cfg.DefaultFailureLimit < 0 {
		errs = append(errs, ValidationError{
			Field: "scheduler.default_failure_limit",
			Message: fmt.Sprintf(
				"must be >= 0 (0 disables the job-level failure ceiling), got %d; set SQI_SCHEDULER_DEFAULT_FAILURE_LIMIT or scheduler.default_failure_limit",
				cfg.DefaultFailureLimit,
			),
		})
	}
	return append(errs, validateWorkerFailure(cfg)...)
}

// validateWorkerFailure checks the worker-failure exclusion defaults and the
// quarantine block.
func validateWorkerFailure(cfg SchedulerConfig) []ValidationError {
	var errs []ValidationError
	add := func(field, env, msg string, got any) {
		errs = append(errs, ValidationError{
			Field:   field,
			Message: fmt.Sprintf("%s, got %v; set %s or %s", msg, got, env, field),
		})
	}
	const minCool, maxCool = time.Minute, 24 * time.Hour
	if cfg.DefaultWorkerFailureLimit < 0 {
		add("scheduler.default_worker_failure_limit", "SQI_SCHEDULER_DEFAULT_WORKER_FAILURE_LIMIT",
			"must be >= 0 (0 turns worker exclusion off)", cfg.DefaultWorkerFailureLimit)
	}
	if cfg.DefaultWorkerFailureCooldown < minCool || cfg.DefaultWorkerFailureCooldown > maxCool {
		add("scheduler.default_worker_failure_cooldown", "SQI_SCHEDULER_DEFAULT_WORKER_FAILURE_COOLDOWN",
			"must be between 1m and 24h", cfg.DefaultWorkerFailureCooldown)
	}
	if cfg.WorkerFailureMaxCooldown < cfg.DefaultWorkerFailureCooldown || cfg.WorkerFailureMaxCooldown > maxCool {
		add("scheduler.worker_failure_max_cooldown", "SQI_SCHEDULER_WORKER_FAILURE_MAX_COOLDOWN",
			fmt.Sprintf("must be between scheduler.default_worker_failure_cooldown (%s) and 24h", cfg.DefaultWorkerFailureCooldown),
			cfg.WorkerFailureMaxCooldown)
	}
	q := cfg.WorkerQuarantine
	if q.Jobs < 0 {
		add("scheduler.worker_quarantine.jobs", "SQI_SCHEDULER_WORKER_QUARANTINE_JOBS",
			"must be >= 0 (0 turns worker quarantine off)", q.Jobs)
	}
	if q.Window < minCool || q.Window > maxCool {
		add("scheduler.worker_quarantine.window", "SQI_SCHEDULER_WORKER_QUARANTINE_WINDOW",
			"must be between 1m and 24h", q.Window)
	}
	if !(q.MaxFraction > 0 && q.MaxFraction <= 1) {
		add("scheduler.worker_quarantine.max_fraction", "SQI_SCHEDULER_WORKER_QUARANTINE_MAX_FRACTION",
			"must be greater than 0 and at most 1", q.MaxFraction)
	}
	return errs
}

func validateDiscovery(cfg DiscoveryConfig) []ValidationError {
	if cfg.InstanceName == "" {
		return []ValidationError{{
			Field:   "discovery.instance_name",
			Message: "must not be empty; set SQI_DISCOVERY_INSTANCE_NAME or discovery.instance_name",
		}}
	}
	return nil
}

func validateDiagnostics(cfg DiagnosticsConfig) []ValidationError {
	if cfg.BufferSize < 0 {
		return []ValidationError{{
			Field: "diagnostics.buffer_size",
			Message: fmt.Sprintf(
				"must be >= 0 (0 disables diagnostics), got %d; set SQI_DIAGNOSTICS_BUFFER_SIZE or diagnostics.buffer_size",
				cfg.BufferSize,
			),
		}}
	}
	return nil
}

// validateOpenJD validates the four EXPR expression limits and the wall-clock
// submission deadline.
//
// These bound what a job submission, which may be unauthenticated, may spend
// inside the expression checker, so an out-of-range value fails startup
// rather than being clamped: an operator who typed 10000000 where they meant
// 10000 finds out at boot, not by serving a request that pins a core for
// minutes.
//
// Each message names the bound, the value observed, and both the environment
// variable and the YAML key, as [validateDiagnostics] does.
func validateOpenJD(cfg OpenJDConfig) []ValidationError {
	limits := []struct {
		field   string
		env     string
		yamlKey string
		got     int64
		min     int64
		max     int64
	}{
		{
			field: "openjd.expr_operation_limit", env: "SQI_OPENJD_EXPR_OPERATION_LIMIT",
			yamlKey: "openjd.expr_operation_limit", got: cfg.ExprOperationLimit,
			min: MinOpenJDExprOperationLimit, max: MaxOpenJDExprOperationLimit,
		},
		{
			field: "openjd.expr_memory_limit", env: "SQI_OPENJD_EXPR_MEMORY_LIMIT",
			yamlKey: "openjd.expr_memory_limit", got: cfg.ExprMemoryLimit,
			min: MinOpenJDExprMemoryLimit, max: MaxOpenJDExprMemoryLimit,
		},
		{
			field: "openjd.expr_template_positions", env: "SQI_OPENJD_EXPR_TEMPLATE_POSITIONS",
			yamlKey: "openjd.expr_template_positions", got: cfg.ExprTemplatePositions,
			min: MinOpenJDExprTemplatePositions, max: MaxOpenJDExprTemplatePositions,
		},
		{
			field: "openjd.expr_template_retained_bytes", env: "SQI_OPENJD_EXPR_TEMPLATE_RETAINED_BYTES",
			yamlKey: "openjd.expr_template_retained_bytes", got: cfg.ExprTemplateRetainedBytes,
			min: MinOpenJDExprTemplateRetainedBytes, max: MaxOpenJDExprTemplateRetainedBytes,
		},
	}

	var errs []ValidationError
	for _, l := range limits {
		if l.got < l.min || l.got > l.max {
			errs = append(errs, ValidationError{
				Field: l.field,
				Message: fmt.Sprintf(
					"must be between %d and %d, got %d; set %s or %s",
					l.min, l.max, l.got, l.env, l.yamlKey,
				),
			})
		}
	}

	// The wall-clock backstop is checked separately rather than folded into
	// the table above: it is a time.Duration, and the durations in this
	// package are validated in their own comparisons (see validateScheduler's
	// heartbeat_timeout and unschedulable_grace) so the message can print
	// "5s" rather than a nanosecond count no operator typed.
	//
	// Zero is rejected, as it is for the four limits: here it would mean "give
	// up immediately".
	if d := cfg.ExprSubmissionDeadline; d < MinOpenJDExprSubmissionDeadline ||
		d > MaxOpenJDExprSubmissionDeadline {
		errs = append(errs, ValidationError{
			Field: "openjd.expr_submission_deadline",
			Message: fmt.Sprintf(
				"must be between %s and %s, got %s; set %s or %s",
				MinOpenJDExprSubmissionDeadline, MaxOpenJDExprSubmissionDeadline, d,
				"SQI_OPENJD_EXPR_SUBMISSION_DEADLINE", "openjd.expr_submission_deadline",
			),
		})
	}
	return errs
}

// validateAuth validates the auth config. Its rules apply only when auth is
// enabled: a disabled auth block produces no validation errors (except an
// LDAP or OIDC block enabled without it), since its sub-fields have no effect
// until the gate is on.
//
// Bootstrap.Password is never echoed here: validation errors name the field,
// never the value.
func validateAuth(cfg AuthConfig) []ValidationError {
	var errs []ValidationError
	if !cfg.Enabled {
		if cfg.LDAP.Enabled {
			errs = append(errs, ValidationError{
				Field:   "auth.ldap.enabled",
				Message: "requires auth.enabled=true; LDAP without the auth gate authenticates nobody",
			})
		}
		if cfg.OIDC.Enabled {
			errs = append(errs, ValidationError{
				Field:   "auth.oidc.enabled",
				Message: "requires auth.enabled=true; SSO without the auth gate authenticates nobody",
			})
		}
		return errs
	}
	if cfg.Session.TTL <= 0 {
		errs = append(errs, ValidationError{
			Field:   "auth.session.ttl",
			Message: "must be > 0 when auth is enabled; set SQI_AUTH_SESSION_TTL or auth.session.ttl",
		})
	}
	if cfg.Session.CookieName == "" {
		// An empty name defaults in session.New and newAuthHandler, but
		// middleware.CSRF reads it raw via r.Cookie(""), which always errors:
		// every mutating request would then take the "no session cookie"
		// exempt path and CSRF would be off. Requiring it keeps all three
		// consumers on the same name.
		errs = append(errs, ValidationError{
			Field:   "auth.session.cookie_name",
			Message: "must not be empty when auth is enabled; set SQI_AUTH_SESSION_COOKIE_NAME or auth.session.cookie_name",
		})
	}
	switch cfg.Session.CookieSecure {
	case "auto", "true", "false":
		// valid
	default:
		errs = append(errs, ValidationError{
			Field: "auth.session.cookie_secure",
			Message: fmt.Sprintf(
				`must be "auto", "true", or "false", got %q; set SQI_AUTH_SESSION_COOKIE_SECURE or auth.session.cookie_secure`,
				cfg.Session.CookieSecure,
			),
		})
	}
	errs = append(errs, validateAuthBootstrap(cfg.Bootstrap)...)
	errs = append(errs, validateAuthLDAP(cfg.LDAP)...)
	errs = append(errs, validateAuthOIDC(cfg.OIDC)...)
	return errs
}

// validateAuthBootstrap checks that Bootstrap.Username and Bootstrap.Password
// are either both empty (no bootstrap) or both set. Exactly one set usually
// means a typo'd env var name (e.g. SQI_AUTH_BOOSTRAP_PASSWORD) and risks a
// later bootstrap step creating an admin with an empty password.
func validateAuthBootstrap(cfg BootstrapConfig) []ValidationError {
	var errs []ValidationError
	if cfg.Username != "" && cfg.Password == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.bootstrap.password",
			Message: "must be set when auth.bootstrap.username is set; set SQI_AUTH_BOOTSTRAP_PASSWORD or auth.bootstrap.password",
		})
	}
	if cfg.Password != "" && cfg.Username == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.bootstrap.username",
			Message: "must be set when auth.bootstrap.password is set; set SQI_AUTH_BOOTSTRAP_USERNAME or auth.bootstrap.username",
		})
	}
	return errs
}

// validateAuthLDAP checks the auth.ldap block. It assumes auth.enabled is
// true (validateAuth returns early otherwise). Everything here fails closed:
// a misconfigured directory must abort boot rather than leave a server that
// silently cannot authenticate anyone.
func validateAuthLDAP(cfg LDAPConfig) []ValidationError {
	var errs []ValidationError
	if !cfg.Enabled {
		return errs
	}
	errs = append(errs, validateLDAPTransport(cfg)...)
	errs = append(errs, validateLDAPBindMode(cfg)...)
	errs = append(errs, validateLDAPAttrs(cfg)...)
	errs = append(errs, validateRoleMapping("auth.ldap", cfg.RoleSource, cfg.RoleMap, cfg.DefaultRole)...)
	return errs
}

// validateLDAPAttrs requires the attribute names that both bind modes put on
// the wire verbatim. None has a safe empty meaning: an empty string is sent as
// an attribute name in the search request, which directories reject outright
// or answer in ways nothing here expects.
//
// username_attr and display_name_attr carry defaults, so reaching those errors
// means the operator cleared one. unique_id_attr has no default and must
// always be stated; see its error message.
func validateLDAPAttrs(cfg LDAPConfig) []ValidationError {
	var errs []ValidationError
	if cfg.UsernameAttr == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.username_attr",
			Message: `must not be empty; set SQI_AUTH_LDAP_USERNAME_ATTR or auth.ldap.username_attr (e.g. "sAMAccountName" or "uid")`,
		})
	}
	if cfg.DisplayNameAttr == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.display_name_attr",
			Message: `must not be empty; set SQI_AUTH_LDAP_DISPLAY_NAME_ATTR or auth.ldap.display_name_attr (e.g. "displayName" or "cn")`,
		})
	}
	if cfg.UniqueIDAttr == "" {
		errs = append(errs, ValidationError{
			Field: "auth.ldap.unique_id_attr",
			Message: `must not be empty; set SQI_AUTH_LDAP_UNIQUE_ID_ATTR or auth.ldap.unique_id_attr ` +
				`("objectGUID" on Active Directory, "entryUUID" on OpenLDAP). There is no ` +
				`default: no value is correct on both.`,
		})
	}
	return errs
}

func validateLDAPTransport(cfg LDAPConfig) []ValidationError {
	var errs []ValidationError
	switch cfg.URL {
	case "":
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.url",
			Message: "must be set when auth.ldap.enabled; set SQI_AUTH_LDAP_URL or auth.ldap.url",
		})
	default:
		u, err := url.Parse(cfg.URL)
		if err != nil || (u.Scheme != "ldap" && u.Scheme != "ldaps") {
			errs = append(errs, ValidationError{
				Field:   "auth.ldap.url",
				Message: fmt.Sprintf("must be an ldap:// or ldaps:// URL, got %q", cfg.URL),
			})
		} else if cfg.StartTLS && u.Scheme == "ldaps" {
			errs = append(errs, ValidationError{
				Field:   "auth.ldap.start_tls",
				Message: "cannot be used with an ldaps:// URL, which is already TLS",
			})
		}
	}
	if cfg.Timeout <= 0 {
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.timeout",
			Message: "must be > 0; set SQI_AUTH_LDAP_TIMEOUT or auth.ldap.timeout",
		})
	}
	return errs
}

func validateLDAPBindMode(cfg LDAPConfig) []ValidationError {
	var errs []ValidationError
	searchMode := cfg.BindDN != "" || cfg.BaseDN != ""
	templateMode := cfg.UserDNTemplate != ""
	switch {
	case searchMode && templateMode:
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.user_dn_template",
			Message: "cannot be combined with auth.ldap.bind_dn/base_dn — choose template bind or search-then-bind, not both",
		})
	case !searchMode && !templateMode:
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.base_dn",
			Message: "set auth.ldap.bind_dn+base_dn (search-then-bind) or auth.ldap.user_dn_template (template bind)",
		})
	// Reachable only when templateMode is false: the combined case above has
	// already claimed searchMode && templateMode. Spelled out rather than
	// left to case ordering, so reordering these arms cannot silently change
	// which one a both-modes-set config lands in.
	case searchMode && !templateMode:
		errs = append(errs, validateSearchBind(cfg)...)
	case templateMode:
		if !strings.Contains(cfg.UserDNTemplate, "%s") {
			errs = append(errs, ValidationError{
				Field:   "auth.ldap.user_dn_template",
				Message: `must contain %s, the placeholder for the escaped username (e.g. "uid=%s,ou=people,dc=example,dc=com")`,
			})
		}
		if cfg.NestedGroups {
			errs = append(errs, ValidationError{
				Field:   "auth.ldap.nested_groups",
				Message: "requires search-then-bind; template bind reads the flat memberOf attribute and cannot expand nested groups",
			})
		}
	}
	return errs
}

// validateSearchBind checks the search-then-bind keys. Split out of
// validateLDAPBindMode so that function stays inside the complexity budget
// and each bind mode's rules read as one unit.
func validateSearchBind(cfg LDAPConfig) []ValidationError {
	var errs []ValidationError
	if cfg.BaseDN == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.base_dn",
			Message: "must be set for search-then-bind; set SQI_AUTH_LDAP_BASE_DN or auth.ldap.base_dn",
		})
	}
	// An empty bind_dn selects anonymous search, valid for a world-readable
	// directory. A bind_password with no bind_dn would be ignored without an
	// error or log line, and the service would search anonymously.
	if cfg.BindDN == "" && cfg.BindPassword != "" {
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.bind_dn",
			Message: "must be set when auth.ldap.bind_password is set; set SQI_AUTH_LDAP_BIND_DN or auth.ldap.bind_dn, or clear SQI_AUTH_LDAP_BIND_PASSWORD/auth.ldap.bind_password for anonymous search",
		})
	}
	if cfg.UserFilter == "" || !strings.Contains(cfg.UserFilter, "%s") {
		errs = append(errs, ValidationError{
			Field:   "auth.ldap.user_filter",
			Message: `must contain %s, the placeholder for the escaped username (e.g. "(sAMAccountName=%s)")`,
		})
	}
	return errs
}

// validateRoleMapping checks role_source, role_map, and default_role for one
// auth provider block, named by prefix ("auth.ldap" or "auth.oidc").
//
// The two blocks are parallel in the config file, so an operator configuring
// OIDC uses the same spelling as for LDAP; the rules and wording live here
// once, and only the field prefix differs.
func validateRoleMapping(prefix, roleSource string, roleMap []RoleMappingConfig, defaultRole string) []ValidationError {
	var errs []ValidationError
	switch roleSource {
	case rolemap.SourceDirectory, rolemap.SourceLocal:
		// valid
	default:
		errs = append(errs, ValidationError{
			Field:   prefix + ".role_source",
			Message: fmt.Sprintf("must be %q or %q, got %q", rolemap.SourceDirectory, rolemap.SourceLocal, roleSource),
		})
	}
	for i, m := range roleMap {
		if m.Group == "" {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("%s.role_map[%d].group", prefix, i),
				Message: "must not be empty",
			})
		}
		// A typo'd role must abort boot, not silently fall through to
		// default_role — that would hand everyone the wrong privileges with
		// no error to explain why.
		if !policy.IsRole(m.Role) {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("%s.role_map[%d].role", prefix, i),
				Message: fmt.Sprintf("unknown role %q; must be one of admin, operator, user, read-only", m.Role),
			})
		}
	}
	// Empty is meaningful: reject logins that match no group.
	if defaultRole != "" && !policy.IsRole(defaultRole) {
		errs = append(errs, ValidationError{
			Field:   prefix + ".default_role",
			Message: fmt.Sprintf("unknown role %q; must be one of admin, operator, user, read-only, or empty to reject unmapped logins", defaultRole),
		})
	}
	return errs
}

// validateAuthOIDC checks the auth.oidc block. It assumes auth.enabled is
// true (validateAuth returns early otherwise). Everything here fails closed:
// a misconfigured provider must abort boot rather than leave a server that
// silently cannot authenticate anyone via SSO.
func validateAuthOIDC(cfg OIDCConfig) []ValidationError {
	var errs []ValidationError
	if !cfg.Enabled {
		return errs
	}
	errs = append(errs, validateOIDCEndpoint(cfg)...)
	errs = append(errs, validateOIDCClaims(cfg)...)
	errs = append(errs, validateRoleMapping("auth.oidc", cfg.RoleSource, cfg.RoleMap, cfg.DefaultRole)...)
	errs = append(errs, validateOIDCModes(cfg)...)
	return errs
}

// validateOIDCEndpoint checks the fields needed to talk to the provider.
// None has a safe empty meaning when SSO is enabled.
func validateOIDCEndpoint(cfg OIDCConfig) []ValidationError {
	var errs []ValidationError
	errs = append(errs, requireAbsoluteURL("auth.oidc.issuer", "SQI_AUTH_OIDC_ISSUER", cfg.Issuer)...)
	errs = append(errs, requireSet("auth.oidc.client_id", "SQI_AUTH_OIDC_CLIENT_ID", cfg.ClientID)...)
	errs = append(errs, requireSet("auth.oidc.client_secret", "SQI_AUTH_OIDC_CLIENT_SECRET", cfg.ClientSecret)...)
	errs = append(errs, requireAbsoluteURL("auth.oidc.redirect_url", "SQI_AUTH_OIDC_REDIRECT_URL", cfg.RedirectURL)...)
	return errs
}

// requireSet reports the "you must configure this" error for an empty value,
// naming both the env var and the config key so the operator can use either.
func requireSet(field, envKey, value string) []ValidationError {
	if value != "" {
		return nil
	}
	return []ValidationError{{
		Field:   field,
		Message: fmt.Sprintf("must be set when auth.oidc.enabled; set %s or %s", envKey, field),
	}}
}

// requireAbsoluteURL is requireSet plus a scheme-and-host check: a relative or
// malformed URL here would fail at the first login rather than at boot.
func requireAbsoluteURL(field, envKey, value string) []ValidationError {
	if errs := requireSet(field, envKey, value); errs != nil {
		return errs
	}
	if u, err := url.Parse(value); err != nil || u.Scheme == "" || u.Host == "" {
		return []ValidationError{{
			Field:   field,
			Message: fmt.Sprintf("must be an absolute URL, got %q", value),
		}}
	}
	return nil
}

// validateOIDCClaims checks the scope list and claim-name fields.
// UsernameClaim and DisplayNameClaim carry defaults, so reaching those errors
// means the operator cleared one, as in validateLDAPAttrs.
func validateOIDCClaims(cfg OIDCConfig) []ValidationError {
	var errs []ValidationError
	if len(cfg.Scopes) == 0 {
		errs = append(errs, ValidationError{
			Field:   "auth.oidc.scopes",
			Message: `must not be empty; set SQI_AUTH_OIDC_SCOPES or auth.oidc.scopes and include "openid"`,
		})
	} else if !slices.Contains(cfg.Scopes, "openid") {
		errs = append(errs, ValidationError{
			Field:   "auth.oidc.scopes",
			Message: fmt.Sprintf(`must include "openid", got %v`, cfg.Scopes),
		})
	}
	if cfg.UsernameClaim == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.oidc.username_claim",
			Message: `must not be empty; set SQI_AUTH_OIDC_USERNAME_CLAIM or auth.oidc.username_claim (e.g. "preferred_username")`,
		})
	}
	if cfg.DisplayNameClaim == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.oidc.display_name_claim",
			Message: `must not be empty; set SQI_AUTH_OIDC_DISPLAY_NAME_CLAIM or auth.oidc.display_name_claim (e.g. "name")`,
		})
	}
	if cfg.GroupsClaim == "" {
		errs = append(errs, ValidationError{
			Field:   "auth.oidc.groups_claim",
			Message: `must not be empty; set SQI_AUTH_OIDC_GROUPS_CLAIM or auth.oidc.groups_claim (e.g. "groups")`,
		})
	}
	return errs
}

// validateOIDCModes checks reauth_mode and logout_mode against the mode
// constants defined in internal/auth/oidc, the package that reads them.
func validateOIDCModes(cfg OIDCConfig) []ValidationError {
	var errs []ValidationError
	switch cfg.ReauthMode {
	case oidc.ReauthAfterLogout, oidc.ReauthAlways, oidc.ReauthNever:
		// valid
	default:
		errs = append(errs, ValidationError{
			Field: "auth.oidc.reauth_mode",
			Message: fmt.Sprintf("must be %q, %q, or %q, got %q",
				oidc.ReauthAfterLogout, oidc.ReauthAlways, oidc.ReauthNever, cfg.ReauthMode),
		})
	}
	switch cfg.LogoutMode {
	case oidc.LogoutLocal:
		// valid
	case oidc.LogoutProvider:
		if cfg.PostLogoutRedirectURL == "" {
			errs = append(errs, ValidationError{
				Field: "auth.oidc.post_logout_redirect_url",
				Message: fmt.Sprintf(
					"must be set when auth.oidc.logout_mode is %q; set SQI_AUTH_OIDC_POST_LOGOUT_REDIRECT_URL or auth.oidc.post_logout_redirect_url",
					oidc.LogoutProvider,
				),
			})
		}
	default:
		errs = append(errs, ValidationError{
			Field:   "auth.oidc.logout_mode",
			Message: fmt.Sprintf("must be %q or %q, got %q", oidc.LogoutLocal, oidc.LogoutProvider, cfg.LogoutMode),
		})
	}
	return errs
}

// validateTCPAddr checks that addr is a parseable host:port string.
func validateTCPAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("must be host:port — %w", err)
	}
	if port == "" {
		return errors.New("port is required")
	}
	// An empty host (":port") and the wildcards 0.0.0.0 and :: are accepted
	// as is; any other host that is not an IP literal must resolve.
	if host != "" && host != "0.0.0.0" && host != "::" {
		if net.ParseIP(host) == nil {
			if _, err := net.DefaultResolver.LookupHost(context.Background(), host); err != nil {
				return fmt.Errorf("host %q cannot be resolved: %w", host, err)
			}
		}
	}
	return nil
}

// validateHA checks the ha block. It reads the store and broker settings too,
// because HA is only possible on a shared database and an external broker.
// While ha.enabled is false nothing under ha is checked.
func validateHA(cfg Config) []ValidationError {
	if !cfg.HA.Enabled {
		return nil
	}
	var errs []ValidationError
	if cfg.Store.Driver != StoreDriverPostgres {
		driver := cfg.Store.Driver
		if driver == "" {
			driver = StoreDriverSQLite
		}
		errs = append(errs, ValidationError{
			Field: "ha.enabled",
			Message: fmt.Sprintf(
				"requires store.driver: postgres (got %s); set SQI_STORE_DRIVER or store.driver",
				driver,
			),
		})
	}
	if cfg.NATS.Mode != NATSModeExternal {
		mode := cfg.NATS.Mode
		if mode == "" {
			mode = NATSModeEmbedded
		}
		errs = append(errs, ValidationError{
			Field: "ha.enabled",
			Message: fmt.Sprintf(
				"requires nats.mode: external (got %s); set SQI_NATS_MODE or nats.mode",
				mode,
			),
		})
	}
	if d := cfg.HA.LeaseTTL; d < MinHALeaseTTL || d > MaxHALeaseTTL {
		errs = append(errs, ValidationError{
			Field: "ha.lease_ttl",
			Message: fmt.Sprintf(
				"must be between %s and %s, got %s; set %s or %s",
				MinHALeaseTTL, MaxHALeaseTTL, d,
				"SQI_HA_LEASE_TTL", "ha.lease_ttl",
			),
		})
	}
	return errs
}

// validateCapacity checks the capacity block. Providers are checked in name
// order so the errors come out in a stable order.
func validateCapacity(cfg CapacityConfig) []ValidationError {
	var errs []ValidationError
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		errs = append(errs, validateCapacityProvider(name, cfg.Providers[name])...)
	}
	errs = append(errs, validateWakeOnLAN(cfg.WakeOnLAN)...)
	return errs
}

func validateCapacityProvider(name string, p CapacityProviderConfig) []ValidationError {
	prefix := "capacity.providers." + name
	var errs []ValidationError
	if !ValidCapacityName(name) {
		errs = append(errs, ValidationError{
			Field:   prefix,
			Message: fmt.Sprintf("provider name %q must be 1-63 characters: letters, digits, '.', '_' or '-', starting with a letter or digit", name),
		})
	}
	switch {
	case len(p.Command) == 0:
		errs = append(errs, ValidationError{
			Field:   prefix + ".command",
			Message: "must name the program to run: a list whose first element is its absolute path",
		})
	case !filepath.IsAbs(p.Command[0]):
		errs = append(errs, ValidationError{
			Field:   prefix + ".command[0]",
			Message: fmt.Sprintf("%q must be an absolute path, so no PATH lookup decides which program the server runs", p.Command[0]),
		})
	}
	if p.Timeout < MinCapacityProviderTimeout || p.Timeout > MaxCapacityProviderTimeout {
		errs = append(errs, ValidationError{
			Field: prefix + ".timeout",
			Message: fmt.Sprintf("must be between %s and %s, got %s",
				MinCapacityProviderTimeout, MaxCapacityProviderTimeout, p.Timeout),
		})
	}
	// A key the environment cannot hold would fail every call of the script.
	keys := slices.Sorted(maps.Keys(p.Env))
	for _, k := range keys {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			errs = append(errs, ValidationError{
				Field:   prefix + ".env",
				Message: fmt.Sprintf("variable name %q must be non-empty and contain no '=' or NUL character", k),
			})
		}
	}
	return errs
}

func validateWakeOnLAN(cfg WakeOnLANConfig) []ValidationError {
	var errs []ValidationError
	if cfg.Port < 1 || cfg.Port > 65535 {
		errs = append(errs, ValidationError{
			Field:   "capacity.wake_on_lan.port",
			Message: fmt.Sprintf("must be between 1 and 65535, got %d", cfg.Port),
		})
	}
	for i, target := range cfg.SendTo {
		if err := validateIPPort(target); err != nil {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("capacity.wake_on_lan.send_to[%d]", i),
				Message: fmt.Sprintf("%q %s", target, err),
			})
		}
	}
	return errs
}

// validateIPPort checks that s is "ip:port" with an IPv4 literal host (no name
// resolution; magic packets go out over IPv4 only) and a port of 1-65535.
func validateIPPort(s string) error {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return errors.New("must be an IPv4 literal and port, as ip:port")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return errors.New("must use an IPv4 literal for the host, not a name")
	}
	if !addr.Is4() {
		return errors.New("must use an IPv4 literal for the host: magic packets are sent over IPv4 only")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("must use a port between 1 and 65535")
	}
	return nil
}
