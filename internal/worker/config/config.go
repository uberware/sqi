// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config defines the sqi-worker runtime configuration and provides
// layered loading from built-in defaults, a YAML/JSON file, SQI_WORKER_*
// environment variables, and CLI flag overrides, in that override order.
//
// The WorkerConfig struct is the canonical configuration type. Use [Load] to
// obtain a populated, validated instance. Use [Default] to obtain defaults
// alone.
//
// This package is the authoritative definition of worker configuration.
// Fields added here must be mirrored in the example config file at
// config/sqi-worker.example.yaml.
package config

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/uberware/sqi/internal/brokerauth"
	"github.com/uberware/sqi/internal/envvar"
	sqilog "github.com/uberware/sqi/internal/log"
	"github.com/uberware/sqi/internal/worker/capabilities"
	"github.com/uberware/sqi/internal/worker/commands"
	"github.com/uberware/sqi/internal/worker/preempt"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/yamlstrict"
)

// WorkerConfig is the complete runtime configuration for sqi-worker.
// Zero values are not valid; use [Default] or [Load] to obtain a populated
// instance.
type WorkerConfig struct {
	// NATS is the connection configuration for the broker sqi-server uses:
	// the one it embeds, or an operator-run external NATS server.
	NATS NATSConfig `yaml:"nats"`

	// Worker contains identity and runtime behavior settings.
	Worker WorkerSettings `yaml:"worker"`

	// Log controls structured logging output.
	Log LogConfig `yaml:"log"`

	// Metrics controls the local HTTP server used for health probes and
	// Prometheus metrics.
	Metrics MetricsConfig `yaml:"metrics"`

	// Discovery controls mDNS-based server auto-discovery.
	Discovery DiscoveryConfig `yaml:"discovery"`

	// LogStreamer controls the log-chunk publisher that batches task process
	// output and streams it to sqi-server via NATS.
	LogStreamer LogStreamerConfig `yaml:"log_streamer"`

	// Diagnostics controls publishing the worker's own slog output to
	// sqi-server for display in the web UI.
	Diagnostics DiagnosticsConfig `yaml:"diagnostics"`

	// Staging configures local input/output staging for the stage_locally path
	// delivery. Both fields must be set for staging to function.
	Staging StagingConfig `yaml:"staging"`

	// Capabilities configures software capability auto-detection (built-in DCC
	// detectors plus custom detectors and a disable list) and overrides the
	// detected GPU.
	Capabilities capabilities.CapabilitiesConfig `yaml:"capabilities"`

	// Isolation controls running tasks as a queue-configured OS user
	// (protocol.AssignMsg.Isolation). Isolation is opt-in.
	Isolation IsolationConfig `yaml:"isolation"`

	// Expr bounds what one assignment may spend evaluating OpenJD EXPR
	// expressions on this host.
	Expr ExprConfig `yaml:"expr"`

	// Health stops the worker asking for work while a storage path it needs
	// is missing, or after repeated failures that are its own.
	Health HealthConfig `yaml:"health"`
}

// HealthConfig configures the worker's own health checks
// (internal/worker/workerhealth). While a check fails the worker asks for no
// work, hands back an assignment that arrives anyway, and reports the reason
// on its heartbeat. It recovers by itself.
type HealthConfig struct {
	// RequiredPaths are directories that must be reachable for this worker to
	// take work, usually the mounts its jobs read and write. Each is checked
	// with a stat and a directory read every CheckInterval. Empty (the
	// default) checks nothing.
	// Env: SQI_WORKER_HEALTH_REQUIRED_PATHS (comma-separated)
	RequiredPaths []string `yaml:"required_paths"`

	// CheckInterval is how often every required path is checked.
	// Env: SQI_WORKER_HEALTH_CHECK_INTERVAL
	CheckInterval time.Duration `yaml:"check_interval"`

	// CheckTimeout is how long one path check may take before the path counts
	// as failed. A stale NFS or SMB mount hangs rather than failing; the hung
	// check is left behind, and the path stays failed until a later check
	// finishes within the timeout.
	// Env: SQI_WORKER_HEALTH_CHECK_TIMEOUT
	CheckTimeout time.Duration `yaml:"check_timeout"`

	// FaultLimit is how many failures in a row that are the worker's own make
	// it unhealthy for FaultCooldown. Any other outcome resets the count. 0
	// turns the fault count off.
	// Env: SQI_WORKER_HEALTH_FAULT_LIMIT
	FaultLimit int `yaml:"fault_limit"`

	// FaultCooldown is how long the worker stays unhealthy after FaultLimit
	// faults in a row, before it takes work again.
	// Env: SQI_WORKER_HEALTH_FAULT_COOLDOWN
	FaultCooldown time.Duration `yaml:"fault_cooldown"`
}

// Defaults and bounds of the health block.
const (
	DefaultHealthCheckInterval = 30 * time.Second
	MinHealthCheckInterval     = 5 * time.Second
	MaxHealthCheckInterval     = 10 * time.Minute

	DefaultHealthCheckTimeout = 5 * time.Second
	MinHealthCheckTimeout     = time.Second

	DefaultHealthFaultLimit = 3

	DefaultHealthFaultCooldown = 10 * time.Minute
	MinHealthFaultCooldown     = time.Minute
	MaxHealthFaultCooldown     = 24 * time.Hour
)

// ExprConfig is the operator-facing form of internal/worker/fmtres's
// ExprLimits: the five numbers that bound phase-3 (task-execution-time) OpenJD
// expression evaluation on this host.
//
// Each worker reads its own file, so a heterogeneous farm can size these to
// each host's memory. The server has its own, separate set (internal/config's
// openjd.expr_* keys) covering submission-time evaluation. The scheduler
// compares the two and withholds EXPR work from a worker whose limits are
// lower than the server's; see AssignmentPositions.
//
// Three things to know before raising any of them:
//
//  1. None of these bounds wall-clock time. Specification section 1.3.10
//     prices 256 bytes at one operation, so an operation's real cost varies by
//     orders of magnitude. Raising a limit lengthens the worst assignment this
//     host can be asked to resolve, roughly in proportion; no setting makes a
//     slow resolution impossible.
//  2. expr.operation_limit and expr.assignment_positions multiply. The
//     cumulative operation ceiling for one assignment is their product, so
//     raising both raises it twice over.
//  3. The byte dimensions count cumulative allocation, not peak live
//     retention. A session that never holds more than a few MB at once is
//     still charged the sum of every environment it enters, so sizing host RAM
//     against expr.assignment_retained_bytes over-provisions, and sizing that
//     number against an observed RSS under-bounds it.
//
// An out-of-range value is a startup failure, not a clamp (see [Validate]).
type ExprConfig struct {
	// OperationLimit is the specification section 1.3.10 operation budget
	// for one phase-3 expression evaluation.
	// Default: 1000000   Range: 10000-10000000
	// Env: SQI_WORKER_EXPR_OPERATION_LIMIT
	OperationLimit int64 `yaml:"operation_limit"`

	// MemoryLimit is the specification section 1.3.9 live-byte budget for
	// one phase-3 expression evaluation. The per-let-block structural ceiling
	// is 50x this number, which is the figure to size host RAM against.
	// Default: 20000000   Range: 1000000-200000000
	// Env: SQI_WORKER_EXPR_MEMORY_LIMIT
	MemoryLimit int64 `yaml:"memory_limit"`

	// AssignmentPositions is how many expression positions (a command, one
	// args entry, one embedded file, one variable value) one assignment may
	// resolve, summed across the task's own symbol table and every environment
	// the session enters.
	//
	// Must not be lower than the server's openjd.expr_template_positions. An
	// assignment's positions are a subset of its template's, so a lower value
	// here rejects, on this host and once per task, a job the server already
	// accepted, naming a budget the submitter never saw. The scheduler withholds
	// EXPR work from a worker whose value is lower.
	// Default: 10000   Range: 2000-100000
	// Env: SQI_WORKER_EXPR_ASSIGNMENT_POSITIONS
	AssignmentPositions int64 `yaml:"assignment_positions"`

	// AssignmentRetainedBytes is the cumulative size of every let-bound
	// value every phase-3 symbol table one assignment builds retains. See
	// caveat 3 above: this is allocation across the session's entry phase, not
	// simultaneously live memory.
	// Default: 20000000   Range: 2000000-200000000
	// Env: SQI_WORKER_EXPR_ASSIGNMENT_RETAINED_BYTES
	AssignmentRetainedBytes int64 `yaml:"assignment_retained_bytes"`

	// LetRetainedBytes is what one phase-3 symbol table may hold live. It
	// measures the whole table, so a job whose own parameters are large spends
	// budget its let: block never asked for.
	// Default: 10000000   Range: 1000000-100000000
	// Env: SQI_WORKER_EXPR_LET_RETAINED_BYTES
	LetRetainedBytes int64 `yaml:"let_retained_bytes"`
}

// The defaults and the range an operator may configure each expr: key to.
//
// These are copies of internal/worker/fmtres's own constants: this package is
// the operator-facing configuration layer and fmtres is the enforcement leaf,
// and the worker's config package does not import it (the same direction
// internal/config and internal/openjd keep). cmd/sqi-worker is the one place
// that sees both, and its TestExprLimitsBounds_MatchFmtres fails if a number
// here drifts from the one it bounds.
//
// Which of the five is a catastrophe bound (a tight ceiling) and which is a
// policy bound (wide but finite), and why, is recorded on
// fmtres.ExprLimits' own fields.
const (
	DefaultWorkerExprOperationLimit int64 = 1_000_000
	MinWorkerExprOperationLimit     int64 = 10_000
	MaxWorkerExprOperationLimit     int64 = 10_000_000

	DefaultWorkerExprMemoryLimit int64 = 20_000_000
	MinWorkerExprMemoryLimit     int64 = 1_000_000
	MaxWorkerExprMemoryLimit     int64 = 200_000_000

	DefaultWorkerExprAssignmentPositions int64 = 10_000
	MinWorkerExprAssignmentPositions     int64 = 2_000
	MaxWorkerExprAssignmentPositions     int64 = 100_000

	DefaultWorkerExprAssignmentRetainedBytes int64 = 20_000_000
	MinWorkerExprAssignmentRetainedBytes     int64 = 2_000_000
	MaxWorkerExprAssignmentRetainedBytes     int64 = 200_000_000

	DefaultWorkerExprLetRetainedBytes int64 = 10_000_000
	MinWorkerExprLetRetainedBytes     int64 = 1_000_000
	MaxWorkerExprLetRetainedBytes     int64 = 100_000_000
)

// IsolationConfig controls running tasks as a queue-configured OS user.
type IsolationConfig struct {
	// Required makes the worker exit at boot when it cannot assume another
	// identity. Default false: a worker with no isolation capability keeps
	// running ordinary queues.
	// Env: SQI_WORKER_ISOLATION_REQUIRED
	Required bool `yaml:"required"`

	// Provider selects the Windows credential mechanism. "logon_user" (the
	// default) is the only supported value.
	//
	// "s4u" is refused. An S4U logon needs no password, but the token it
	// produces carries no network credentials: any UNC path, mapped drive, or
	// authenticated license server fails as anonymous from inside the task.
	// On a render farm, where scene files and outputs live on a share, that
	// rules it out as a general-purpose provider.
	// Env: SQI_WORKER_ISOLATION_PROVIDER
	Provider string `yaml:"provider"`

	// EnvPassthrough lists daemon environment variable name patterns inherited
	// by isolated tasks, in addition to the minimal base. filepath.Match
	// globs. Render farms depend on inherited licensing variables, so the
	// allowlist is extensible.
	// Env: SQI_WORKER_ISOLATION_ENV_PASSTHROUGH (comma-separated)
	EnvPassthrough []string `yaml:"env_passthrough"`
}

// StagingConfig is the operator-owned configuration for the stage_locally path
// delivery. sqi never copies bytes itself: it invokes SyncCommand per path.
type StagingConfig struct {
	// ScratchDir is the base directory for per-attempt staged copies.
	ScratchDir string `yaml:"scratch_dir"`
	// SyncCommand is the command template invoked per path, with {src}, {dest},
	// and optional {object_type} placeholders, e.g. "rsync -a {src} {dest}".
	SyncCommand string `yaml:"sync_command"`

	// Defaults enables the built-in copy + TEMP scratch when staging is
	// otherwise unconfigured. Default true; set false to make an unconfigured
	// stage_locally job fail hard instead.
	// Env: SQI_STAGING_DEFAULTS
	Defaults bool `yaml:"defaults"`
}

// PreemptionWatchNone is the worker.preemption.watch value that watches
// nothing. The vendor values are [preempt.VendorAWS], [preempt.VendorGCP] and
// [preempt.VendorAzure].
const PreemptionWatchNone = "none"

// Bounds of worker.preemption.poll_interval.
const (
	MinPreemptionPollInterval = time.Second
	MaxPreemptionPollInterval = time.Minute
)

// PreemptionConfig controls the watcher that polls the provider's instance
// metadata service for a notice that this machine is about to be reclaimed.
// When one arrives the worker cancels its running tasks at once, hands them
// back to the server as a reclaim (not a failure) and deregisters as preempted.
type PreemptionConfig struct {
	// Watch selects the provider whose metadata service is polled: "none" (the
	// default, in which case nothing is polled and no network request is made),
	// "aws", "gcp" or "azure".
	// Env: SQI_WORKER_PREEMPTION_WATCH
	Watch string `yaml:"watch"`

	// PollInterval is how often the metadata service is polled, 1s to 60s.
	// Providers give from 30 seconds (Azure) to 2 minutes (AWS) of warning, so
	// the default of 5s leaves almost all of it to hand work back.
	// Env: SQI_WORKER_PREEMPTION_POLL_INTERVAL
	PollInterval time.Duration `yaml:"poll_interval"`

	// Endpoint, when set, replaces the provider's metadata base URL, for a
	// proxy or a test. Empty uses the provider's well-known address.
	// Env: SQI_WORKER_PREEMPTION_ENDPOINT
	Endpoint string `yaml:"endpoint"`
}

// CloudInstanceIDSourceNone is the worker.cloud_instance_id.source value that
// reads nothing. The vendor values are [preempt.VendorAWS], [preempt.VendorGCP]
// and [preempt.VendorAzure].
const CloudInstanceIDSourceNone = "none"

// CloudInstanceIDConfig controls reading the cloud provider's identifier for
// the instance the worker runs on, so the server can find that instance when it
// powers a worker off or scales a group down. The worker reads it once at
// startup and reports it when it registers.
type CloudInstanceIDConfig struct {
	// Source selects the provider whose metadata service is read: "none" (the
	// default, in which case no network request is made), "aws", "gcp" or
	// "azure".
	// Env: SQI_WORKER_CLOUD_INSTANCE_ID_SOURCE
	Source string `yaml:"source"`

	// Endpoint, when set, replaces the provider's metadata base URL, for a
	// proxy or a test. Empty uses the provider's well-known address.
	// Env: SQI_WORKER_CLOUD_INSTANCE_ID_ENDPOINT
	Endpoint string `yaml:"endpoint"`
}

// PowerConfig controls whether the server may suspend or power off this
// machine on a capacity group's behalf. Both are off unless the operator opts
// in, and a worker that is running a task refuses either way.
type PowerConfig struct {
	// AllowRemoteSleep lets sqi-server order this machine to sleep or shut
	// down when it retires the worker from a capacity group. Off (the default)
	// refuses both. Waking a peer needs no opt-in: it only sends UDP
	// broadcasts.
	// Env: SQI_WORKER_POWER_ALLOW_REMOTE_SLEEP
	AllowRemoteSleep bool `yaml:"allow_remote_sleep"`

	// SleepCommand is the program and arguments that suspend the machine,
	// run directly with no shell. Empty uses the platform's own: systemctl
	// suspend on Linux, pmset sleepnow on macOS, and a PowerShell suspend call
	// on Windows. There is no default on any other platform. File only.
	SleepCommand []string `yaml:"sleep_command"`

	// ShutdownCommand is the program and arguments that power the machine off,
	// run directly with no shell. Empty uses the platform's own: systemctl
	// poweroff on Linux, shutdown -h now on macOS and shutdown.exe /s /t 0 on
	// Windows. File only.
	ShutdownCommand []string `yaml:"shutdown_command"`
}

// DiagnosticsConfig controls the diagnostic-log sink that ships the worker's
// own slog output to sqi-server over core NATS (worker.diag.<workerID>), where
// it is surfaced in the web UI.
type DiagnosticsConfig struct {
	// Enabled turns on diagnostic-log publishing. When true (the default) the
	// worker's slog records are mirrored to sqi-server in addition to stderr.
	// Env: SQI_DIAGNOSTICS_ENABLED
	Enabled bool `yaml:"enabled"`
}

// LogStreamerConfig controls the log-chunk publisher that streams task
// process stdout/stderr to sqi-server.
type LogStreamerConfig struct {
	// MaxLinesPerChunk is the maximum number of output lines batched into a
	// single NATS message. A flush is triggered immediately when the buffer
	// reaches this count. Increase for verbose processes; decrease for more
	// granular live log updates.
	// Default: 50
	// Env: SQI_WORKER_LOG_STREAMER_MAX_LINES_PER_CHUNK
	MaxLinesPerChunk int `yaml:"max_lines_per_chunk"`

	// MaxBytesPerChunk is the maximum total byte count of line content in a
	// single NATS message. A flush is triggered when the accumulated bytes
	// reach this limit after adding a line.
	// Default: 16384 (16 KB)
	// Env: SQI_WORKER_LOG_STREAMER_MAX_BYTES_PER_CHUNK
	MaxBytesPerChunk int `yaml:"max_bytes_per_chunk"`

	// FlushInterval is the maximum time a line may sit in the buffer before
	// being flushed by the background goroutine regardless of chunk thresholds.
	// Smaller values make the web UI log viewer feel more live at the cost of
	// more frequent small NATS publishes.
	// Default: 500ms
	// Env: SQI_WORKER_LOG_STREAMER_FLUSH_INTERVAL
	FlushInterval time.Duration `yaml:"flush_interval"`
}

// NATSConfig is the connection configuration for the remote NATS server.
type NATSConfig struct {
	// URL is the NATS server URL, e.g. "nats://localhost:4222".
	// Env: SQI_WORKER_NATS_URL
	URL string `yaml:"url"`

	// TLSEnabled controls TLS on the broker connection. It is a three-valued
	// string rather than a bool, mirroring auth.session.cookie_secure on the
	// server:
	//
	//   - "auto" (default): use TLS when there is a reason to. That means any
	//     of the TLS fields below being set, or the discovered server
	//     advertising a TLS-required broker over mDNS.
	//   - "true":  always use TLS, even with no CA configured (system roots).
	//     For a broker presenting a publicly-trusted certificate, which
	//     nothing else would signal.
	//   - "false": never use TLS, even with a CA configured. For an operator
	//     who knows the broker is plaintext.
	//
	// A bool cannot express "infer" and "force off" apart: both collapse onto
	// the same zero value.
	// Env: SQI_WORKER_NATS_TLS_ENABLED
	TLSEnabled string `yaml:"tls_enabled"`

	// TLSCertFile is the path to the client TLS certificate (PEM).
	// Env: SQI_WORKER_NATS_TLS_CERT_FILE
	TLSCertFile string `yaml:"tls_cert_file"`

	// TLSKeyFile is the path to the client TLS key (PEM).
	// Env: SQI_WORKER_NATS_TLS_KEY_FILE
	TLSKeyFile string `yaml:"tls_key_file"`

	// TLSCAFile is the path to the CA certificate used to verify the NATS
	// server certificate (PEM).
	// Env: SQI_WORKER_NATS_TLS_CA_FILE
	TLSCAFile string `yaml:"tls_ca_file"`

	// InsecureSkipVerify disables TLS certificate verification. For
	// development environments only.
	// Env: SQI_WORKER_NATS_INSECURE_SKIP_VERIFY
	InsecureSkipVerify bool `yaml:"insecure_skip_verify"`

	// MaxReconnectAttempts is the maximum number of reconnection attempts
	// before giving up. -1 means retry indefinitely.
	// Env: SQI_WORKER_NATS_MAX_RECONNECT_ATTEMPTS
	MaxReconnectAttempts int `yaml:"max_reconnect_attempts"`

	// ReconnectWait is the base wait duration between reconnection attempts.
	// Actual wait uses exponential backoff with jitter.
	// Env: SQI_WORKER_NATS_RECONNECT_WAIT
	ReconnectWait time.Duration `yaml:"reconnect_wait"`

	// CredentialFile is the path to this worker's nkey seed file. When empty
	// it defaults to <worker.data_dir>/worker.nk. The file is created by
	// enrollment or by `sqi-worker keygen` and must be mode 0600.
	// Env: SQI_WORKER_NATS_CREDENTIAL_FILE
	CredentialFile string `yaml:"credential_file"`

	// JoinToken is a worker enrollment token. Used exactly once, on first
	// start, to obtain a credential; ignored once CredentialFile exists.
	// Prefer JoinTokenFile: a token in a config file is a secret at rest.
	// Env: SQI_WORKER_NATS_JOIN_TOKEN
	JoinToken string `yaml:"join_token"`

	// JoinTokenFile is a path to a file containing a join token. Takes
	// precedence over JoinToken.
	// Env: SQI_WORKER_NATS_JOIN_TOKEN_FILE
	JoinTokenFile string `yaml:"join_token_file"`

	// ServerURL is the sqi-server HTTP base URL used for enrollment, e.g.
	// "http://sqi-server.example:8080". Enrollment runs over REST, not over
	// NATS: the broker's job is to reject unauthenticated connections, so it
	// cannot also be the channel a worker gets its first credential over.
	// Required whenever a join token is configured. It is not derived from
	// mDNS discovery: a worker relying on mDNS with no explicit server_url
	// fails enrollment with an error naming this field rather than attempting
	// a request with no host.
	// Env: SQI_WORKER_NATS_SERVER_URL
	ServerURL string `yaml:"server_url"`

	// ServerTLSCAFile is the CA that verifies sqi-server's certificate at
	// ServerURL, for enrollment over HTTPS. Empty means the system roots;
	// set means that CA only.
	//
	// Separate from TLSCAFile above, which is the NATS broker CA: the two can
	// differ (a publicly-issued certificate on the API, a private farm CA on
	// the broker).
	// Env: SQI_WORKER_NATS_SERVER_TLS_CA_FILE
	ServerTLSCAFile string `yaml:"server_tls_ca_file"`

	// ServerTLSInsecureSkipVerify disables verification of sqi-server's
	// certificate during enrollment. Development only.
	// Env: SQI_WORKER_NATS_SERVER_TLS_INSECURE_SKIP_VERIFY
	ServerTLSInsecureSkipVerify bool `yaml:"server_tls_insecure_skip_verify"`
}

// TLS modes for [NATSConfig.TLSEnabled]. The zero value ("") is treated as
// TLSAuto so a struct built in a test behaves like a defaulted config.
const (
	TLSAuto = "auto"
	TLSOn   = "true"
	TLSOff  = "false"
)

// normalizeTLSMode maps a configured tls_enabled value onto one of the three
// modes, or returns ok=false if it is not a value we understand.
//
// Every boolean spelling [envvar.ParseBool] accepts is accepted, so
// SQI_WORKER_NATS_TLS_ENABLED=1 works as it does for boolean environment
// variables. They are accepted in YAML too, so the file and the environment
// agree about what a value means.
func normalizeTLSMode(v string) (mode string, ok bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || v == TLSAuto {
		return TLSAuto, true
	}
	on, ok := envvar.ParseBool(v)
	switch {
	case !ok:
		return "", false
	case on:
		return TLSOn, true
	default:
		return TLSOff, true
	}
}

// UseTLS reports whether the broker connection should use TLS.
//
// brokerAdvertisedTLS is what mDNS discovery learned about the server (the
// tls:// scheme of the advertised nats_url); it is false when the URL was
// configured explicitly, since nothing was discovered. It only participates
// in "auto".
func (c NATSConfig) UseTLS(brokerAdvertisedTLS bool) bool {
	mode, _ := normalizeTLSMode(c.TLSEnabled)
	switch mode {
	case TLSOn:
		return true
	case TLSOff:
		return false
	default: // TLSAuto, including the "" zero value
		return brokerAdvertisedTLS ||
			c.TLSCertFile != "" || c.TLSKeyFile != "" ||
			c.TLSCAFile != "" || c.InsecureSkipVerify
	}
}

// WorkerSettings controls the worker's identity and runtime behavior.
type WorkerSettings struct {
	// Name is a human-readable label for this worker shown in the web UI.
	// Defaults to the hostname.
	// Env: SQI_WORKER_NAME
	Name string `yaml:"name"`

	// FarmID is the farm this worker belongs to. When set, the worker only
	// receives tasks belonging to that farm. When empty (the default), the
	// worker is unaffiliated and accepts tasks from any farm, which suits
	// single-farm or development setups.
	// Env: SQI_WORKER_FARM_ID
	FarmID string `yaml:"farm_id"`

	// DataDir is the directory used to persist the worker ID file
	// (worker.id), the worker's stable, server-correlated identity. Session
	// working directories go under it only on a non-root POSIX worker, which
	// cannot isolate (see SessionDir). It is never widened for run-as-user
	// traversal: it stays private (0700).
	// Env: SQI_WORKER_DATA_DIR
	DataDir string `yaml:"data_dir"`

	// SessionDir is the directory under which session working directories
	// (<SessionDir>/<sessionID>/) are created. Separate from DataDir: session
	// scratch is ephemeral and, when isolation is in use, must be traversable
	// by whichever run-as-user identity a session resolves to, while DataDir
	// holds the persistent worker-id and must stay private. Left empty (the
	// default), the effective value is resolved at startup (see
	// cmd/sqi-worker's effectiveSessionRoot):
	//   - running as root: /var/lib/sqi-worker-sessions, a sibling of, never
	//     a descendant of, this package's own data_dir default (see
	//     cmd/sqi-worker's defaultSessionRoot doc for why the two must not
	//     nest). Its ancestors, /var and /var/lib, are 0755 on every common
	//     distribution, so nothing needs to be created or widened for this.
	//   - on Windows: %ProgramData%\sqi\worker\sessions.
	//   - otherwise: <DataDir>/sessions. Run-as-user isolation cannot
	//     function without root regardless of directory permissions, so
	//     nothing needs to be traversable by another identity.
	// Env: SQI_WORKER_SESSION_DIR
	SessionDir string `yaml:"session_dir"`

	// ComputeLocation is the named location (matching a storage location in
	// sqi-server) where this worker's filesystem lives. Used for resolved-mode
	// path mapping.
	// Env: SQI_WORKER_COMPUTE_LOCATION
	ComputeLocation string `yaml:"compute_location"`

	// CapabilityTags is a list of arbitrary capability tags merged with
	// auto-detected capabilities at registration time, e.g. ["maya_2025",
	// "gpu", "highram"]. A bare tag means "true"; "key=value" sets a value.
	// Env: SQI_WORKER_CAPABILITY_TAGS (comma-separated)
	CapabilityTags []string `yaml:"capability_tags"`

	// Commands maps a command name a job runs to the executable to run in
	// its place, with optional leading arguments. The worker starts commands
	// directly (no shell), so an alias never resolves, and some software
	// installs under a versioned name; this is how an operator says where
	// "nuke" really is, or that it needs "--nc". Config file only.
	Commands commands.Table `yaml:"commands"`

	// HeartbeatInterval is how often the worker publishes a heartbeat to the
	// server. Should be shorter than the server's heartbeat sweep interval.
	// Env: SQI_WORKER_HEARTBEAT_INTERVAL
	HeartbeatInterval time.Duration `yaml:"heartbeat_interval"`

	// ShutdownGracePeriod is the maximum time the worker waits for in-flight
	// tasks to finish before force-killing them on shutdown.
	// Env: SQI_WORKER_SHUTDOWN_GRACE_PERIOD
	ShutdownGracePeriod time.Duration `yaml:"shutdown_grace_period"`

	// EnvironmentExitWait is the longest a finished task's status waits for
	// its environments' onExit actions. When it runs out the status is
	// published and the onExit actions run on, their further output not in
	// the task log. 0 waits for as long as they run.
	// Env: SQI_WORKER_ENVIRONMENT_EXIT_WAIT
	EnvironmentExitWait time.Duration `yaml:"environment_exit_wait"`

	// AllowRoot permits the worker to run as the root user on Linux/macOS.
	// Disabled by default because executing render processes as root is a
	// security risk (see docs/worker-configuration.md, "worker.allow_root").
	// Env: SQI_WORKER_ALLOW_ROOT
	AllowRoot bool `yaml:"allow_root"`

	// KeepFailedSessions retains a session's working directory after the
	// session ends in failure (task cancellation, non-zero exit code, or
	// environment setup error). Useful for post-mortem inspection of partial
	// outputs and environment state. Disabled by default to avoid filling the
	// data directory on busy workers.
	// Env: SQI_WORKER_KEEP_FAILED_SESSIONS
	KeepFailedSessions bool `yaml:"keep_failed_sessions"`

	// CapacityGroup names the capacity group this worker asks to join when it
	// registers. Empty (the default) joins none. The server honors it only with
	// broker authentication off, and only for a sized group in the worker's
	// farm; with authentication on, membership comes from the group token the
	// worker enrolled with and this value is ignored.
	// Env: SQI_WORKER_CAPACITY_GROUP
	CapacityGroup string `yaml:"capacity_group"`

	// Preemption configures watching the cloud provider's metadata service for
	// a spot or preemptible reclaim notice. Off by default.
	Preemption PreemptionConfig `yaml:"preemption"`

	// CloudInstanceID configures reading this machine's cloud instance ID from
	// the provider's metadata service. Off by default.
	CloudInstanceID CloudInstanceIDConfig `yaml:"cloud_instance_id"`

	// Power configures whether the server may put this machine to sleep or
	// power it off. Off by default.
	Power PowerConfig `yaml:"power"`

	// QueueIDs restricts this worker to serving the listed queue IDs. An empty
	// list means the worker accepts assignments from all queues (it requests
	// leases on the wildcard queue token). Set this when running a
	// heterogeneous farm where some workers specialise in a subset of queues.
	//
	// Each entry becomes a NATS subject token in the work-lease subject
	// work.lease.<workerID>.<queueID>, so it must satisfy the same constraint
	// as a worker ID (see brokerauth.ValidWorkerIDToken): non-empty, and free
	// of '.', '*', '>' and whitespace. A queue ID that does not is rejected
	// by [Validate] rather than producing a subject the broker never routes.
	// With broker auth on, a queue ID containing a dot yields too many subject
	// tokens for this worker's publish grant and every lease request for it is
	// denied; with broker auth off it fails bus.ParseWorkerSubject on the
	// server side and gets no reply. Either way the worker retries forever
	// with nothing in its logs naming the cause.
	// Env: SQI_WORKER_QUEUE_IDS (comma-separated)
	QueueIDs []string `yaml:"queue_ids"`

	// PullIdleBackoff is accepted but has no effect: the worker's lease request
	// is held by the server and re-issued on return, so there is no polling
	// loop to throttle. A negative value fails validation.
	// Default: 2s
	// Env: SQI_WORKER_PULL_IDLE_BACKOFF
	PullIdleBackoff time.Duration `yaml:"pull_idle_backoff"`

	// PullNackDelay is accepted but has no effect: the server checks
	// eligibility before leasing, so the worker runs what it is given. A
	// negative value fails validation.
	// Default: 5s
	// Env: SQI_WORKER_PULL_NACK_DELAY
	PullNackDelay time.Duration `yaml:"pull_nack_delay"`
}

// LogConfig controls structured logging output.
type LogConfig struct {
	// Level is the minimum log level: debug, info, warn, error.
	// Env: SQI_WORKER_LOG_LEVEL
	Level string `yaml:"level"`

	// Format is the log output format: json or text.
	// Env: SQI_WORKER_LOG_FORMAT
	Format string `yaml:"format"`

	// File, when set, sends log output to this file instead of stderr,
	// rotated by size. Empty keeps stderr. When sqi-worker runs as a Windows
	// service with File empty, logs go to
	// %ProgramData%\sqi\logs\<service-name>.log.
	// Env: SQI_WORKER_LOG_FILE
	File string `yaml:"file"`

	// MaxSizeMB is the size in megabytes at which File is rotated. Must be > 0.
	// Env: SQI_WORKER_LOG_MAX_SIZE_MB
	MaxSizeMB int `yaml:"max_size_mb"`

	// MaxBackups is how many rotated files are kept; 0 keeps none.
	// Env: SQI_WORKER_LOG_MAX_BACKUPS
	MaxBackups int `yaml:"max_backups"`
}

// MetricsConfig controls the local HTTP server for health probes and metrics.
type MetricsConfig struct {
	// Addr is the TCP address the local HTTP server listens on.
	// Env: SQI_WORKER_METRICS_ADDR
	Addr string `yaml:"addr"`

	// EnablePprof exposes Go runtime profiling endpoints at /debug/pprof/.
	// Env: SQI_WORKER_METRICS_ENABLE_PPROF
	EnablePprof bool `yaml:"enable_pprof"`

	// TLS terminates TLS on this listener. Off by default, which is right for
	// the loopback default address; turn it on together with any Addr that is
	// reachable from elsewhere, since this endpoint carries metrics, health and,
	// if EnablePprof is set, full runtime profiles.
	TLS MetricsTLSConfig `yaml:"tls"`
}

// MetricsTLSConfig terminates TLS on the worker's metrics/health listener.
type MetricsTLSConfig struct {
	// Enabled serves HTTPS on metrics.addr. There is no plaintext port when it
	// is on: the listener upgrades in place, as the server's does.
	// Env: SQI_WORKER_METRICS_TLS_ENABLED
	Enabled bool `yaml:"enabled"`

	// CertFile is the PEM certificate served on this listener.
	// Env: SQI_WORKER_METRICS_TLS_CERT_FILE
	CertFile string `yaml:"cert_file"`

	// KeyFile is the PEM private key matching CertFile.
	// Env: SQI_WORKER_METRICS_TLS_KEY_FILE
	KeyFile string `yaml:"key_file"`
}

// DiscoveryConfig controls mDNS-based sqi-server auto-discovery.
type DiscoveryConfig struct {
	// EnableMDNS enables mDNS browsing for "_sqi._tcp" services on the local
	// network. When true and NATS.URL is empty, the worker uses the first
	// discovered server address.
	// Env: SQI_WORKER_DISCOVERY_ENABLE_MDNS
	EnableMDNS bool `yaml:"enable_mdns"`

	// MDNSTimeout is the maximum duration to wait for mDNS discovery results
	// before falling back to an error.
	// Env: SQI_WORKER_DISCOVERY_MDNS_TIMEOUT
	MDNSTimeout time.Duration `yaml:"mdns_timeout"`
}

// FlagOverrides carries values from CLI flags that take highest precedence
// during config loading. Only non-empty or non-zero values override the lower
// layers.
type FlagOverrides struct {
	// LogLevel overrides Log.Level when non-empty.
	LogLevel string
	// LogFormat overrides Log.Format when non-empty.
	LogFormat string
	// DryRun, when true, makes the start command print resolved config and exit.
	DryRun bool
	// NATSInsecureSkipVerify overrides NATS.InsecureSkipVerify when true.
	// Corresponds to --nats-insecure-skip-verify on the start subcommand.
	NATSInsecureSkipVerify bool
}

// Default returns a WorkerConfig populated with built-in defaults.
func Default() WorkerConfig {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "sqi-worker"
	}
	return WorkerConfig{
		NATS: NATSConfig{
			TLSEnabled:           TLSAuto,
			MaxReconnectAttempts: -1,
			ReconnectWait:        2 * time.Second,
		},
		Worker: WorkerSettings{
			Name:                hostname,
			DataDir:             defaultDataDir(),
			HeartbeatInterval:   protocol.DefaultHeartbeatInterval,
			ShutdownGracePeriod: 30 * time.Second,
			EnvironmentExitWait: 10 * time.Minute,
			PullIdleBackoff:     2 * time.Second,
			PullNackDelay:       5 * time.Second,
			Preemption: PreemptionConfig{
				Watch:        PreemptionWatchNone,
				PollInterval: 5 * time.Second,
			},
			CloudInstanceID: CloudInstanceIDConfig{Source: CloudInstanceIDSourceNone},
		},
		Log: LogConfig{
			Level:      "info",
			Format:     "json",
			MaxSizeMB:  100,
			MaxBackups: 5,
		},
		Metrics: MetricsConfig{
			Addr: "127.0.0.1:9091",
		},
		Discovery: DiscoveryConfig{
			EnableMDNS:  true,
			MDNSTimeout: 5 * time.Second,
		},
		LogStreamer: LogStreamerConfig{
			MaxLinesPerChunk: 50,
			MaxBytesPerChunk: 16 * 1024,
			FlushInterval:    500 * time.Millisecond,
		},
		Diagnostics: DiagnosticsConfig{
			Enabled: true,
		},
		Staging: StagingConfig{
			Defaults: true,
		},
		Isolation: IsolationConfig{
			Provider: "logon_user",
		},
		Expr: ExprConfig{
			OperationLimit:          DefaultWorkerExprOperationLimit,
			MemoryLimit:             DefaultWorkerExprMemoryLimit,
			AssignmentPositions:     DefaultWorkerExprAssignmentPositions,
			AssignmentRetainedBytes: DefaultWorkerExprAssignmentRetainedBytes,
			LetRetainedBytes:        DefaultWorkerExprLetRetainedBytes,
		},
		Health: HealthConfig{
			CheckInterval: DefaultHealthCheckInterval,
			CheckTimeout:  DefaultHealthCheckTimeout,
			FaultLimit:    DefaultHealthFaultLimit,
			FaultCooldown: DefaultHealthFaultCooldown,
		},
	}
}

// defaultDataDir returns the platform-appropriate default data directory.
func defaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "/var/lib/sqi-worker"
	}
	return filepath.Join(home, ".sqi", "worker")
}

// DefaultCredentialFile returns the default nkey seed path under dataDir,
// used whenever NATS.CredentialFile is left unset in [Load]'s resolution
// below. Exported so other worker-side entry points that write or look for
// the seed file, such as the "sqi-worker keygen" CLI, derive the same path
// from the data directory.
func DefaultCredentialFile(dataDir string) string {
	return filepath.Join(dataDir, "worker.nk")
}

// Load returns the effective WorkerConfig by merging layers in override order:
// built-in defaults, YAML/JSON file, SQI_WORKER_* env vars, CLI flags.
//
// configFile may be empty, in which case Load searches the default paths.
func Load(configFile string, flags FlagOverrides) (WorkerConfig, error) {
	cfg, _, err := LoadWithSources(configFile, flags)
	return cfg, err
}

// Sources reports, for a subset of settings, whether the config file or
// environment layer explicitly decided the value before [Load]'s own
// default-fill step ran, as opposed to it being left empty for that step to
// fill in. Comparing the resolved value against the computed default (e.g.
// [DefaultCredentialFile]) is not sound: an operator can explicitly
// configure a value that equals what the default-fill would produce, in
// which case value comparison cannot tell "explicitly configured" apart from
// "left unset". Sources answers from the file/env layers themselves.
type Sources struct {
	// CredentialFile is true when nats.credential_file was set by the
	// config file or by SQI_WORKER_NATS_CREDENTIAL_FILE, before [Load]
	// resolves an empty value to DefaultCredentialFile(Worker.DataDir).
	CredentialFile bool
}

// LoadWithSources is [Load], additionally reporting which of a subset of
// settings (see [Sources]) were explicitly decided by the config file or
// environment layer.
func LoadWithSources(configFile string, flags FlagOverrides) (WorkerConfig, Sources, error) {
	cfg := Default()

	// ── Config file layer ─────────────────────────────────────────────────
	path, err := resolveConfigFile(configFile)
	if err != nil {
		return WorkerConfig{}, Sources{}, fmt.Errorf("resolve config file: %w", err)
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return WorkerConfig{}, Sources{}, fmt.Errorf("read config file %s: %w", path, err)
		}
		// A key the worker does not know fails the load naming its dotted path:
		// a misspelled isolation.required dropped silently would leave isolation off.
		if err := yamlstrict.Decode(data, &cfg); err != nil {
			return WorkerConfig{}, Sources{}, fmt.Errorf("parse config file %s: %w", path, err)
		}
	}

	// ── Environment variable layer ─────────────────────────────────────────
	if err := applyEnv(&cfg); err != nil {
		return WorkerConfig{}, Sources{}, err
	}

	// ── CLI flag layer ─────────────────────────────────────────────────────
	if flags.LogLevel != "" {
		cfg.Log.Level = flags.LogLevel
	}
	if flags.LogFormat != "" {
		cfg.Log.Format = flags.LogFormat
	}
	if flags.NATSInsecureSkipVerify {
		cfg.NATS.InsecureSkipVerify = true
	}

	// A watcher or instance-ID read that cannot be built fails here rather than
	// waiting for [Validate]: an unrecognized vendor or an out-of-range interval
	// is reported naming the key, so no caller of Load can run with a misspelled
	// vendor silently off.
	errs := validatePreemption(cfg.Worker.Preemption)
	errs = append(errs, validateCloudInstanceID(cfg.Worker.CloudInstanceID)...)
	errs = append(errs, validatePower(cfg.Worker.Power)...)
	if len(errs) > 0 {
		joined := make([]error, len(errs))
		for i, e := range errs {
			joined[i] = e
		}
		return WorkerConfig{}, Sources{}, errors.Join(joined...)
	}

	var src Sources
	src.CredentialFile = cfg.NATS.CredentialFile != ""

	// CredentialFile defaults relative to Worker.DataDir, which any of the
	// three layers above may have changed, so it is resolved last rather
	// than at struct-literal time in Default.
	if cfg.NATS.CredentialFile == "" {
		cfg.NATS.CredentialFile = DefaultCredentialFile(cfg.Worker.DataDir)
	}

	return cfg, src, nil
}

// DataDirSetInFile reports whether the config file at path sets
// worker.data_dir. An SQI_WORKER_DATA_DIR does not count: `service install`
// asks, and the service it registers never sees the installing shell's
// environment. When the file leaves it unset the value is [Default]'s, under
// the home directory of whoever loads the configuration, unless the
// environment changes it.
//
// It asks yaml.v3 rather than comparing values, so a value equal to the
// default still counts as set, and one supplied through a merge key is found.
// A null counts as unset, as it leaves the default. A file that does not
// parse reports false; [Load] reports why.
func DataDirSetInFile(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("read config file %s: %w", path, err)
	}
	var probe struct {
		Worker struct {
			DataDir *string `yaml:"data_dir"`
		} `yaml:"worker"`
	}
	return yaml.Unmarshal(data, &probe) == nil && probe.Worker.DataDir != nil, nil
}

// resolveConfigFile returns the config file path to use. If explicit is
// non-empty it is used as-is (error if not found). Otherwise the default
// search paths are probed.
func resolveConfigFile(explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", fmt.Errorf("config file not found: %s", explicit)
		}
		return explicit, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	candidates := []string{
		filepath.Join("config", "sqi-worker.yaml"),
		filepath.Join("config", "sqi-worker.json"),
		filepath.Join(home, ".sqi", "sqi-worker.yaml"),
		filepath.Join(home, ".sqi", "sqi-worker.json"),
		"/etc/sqi/sqi-worker.yaml",
		"/etc/sqi/sqi-worker.json",
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", nil // no file found; defaults + env only
}

// applyEnv overlays SQI_WORKER_* environment variables onto cfg. An unset or
// empty variable is a no-op. A number, duration or boolean that does not parse
// is an error naming the variable, never a silent fallback: a malformed
// SQI_WORKER_ISOLATION_REQUIRED would otherwise turn isolation off. Every
// malformed variable is reported together via [errors.Join]. The [envvar]
// setters are the server's, so both binaries accept the same spellings.
func applyEnv(cfg *WorkerConfig) error {
	var errs []error
	collect := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	applyNATSEnv(&cfg.NATS, collect)
	applyWorkerEnv(&cfg.Worker, collect)
	applyLogEnv(&cfg.Log, collect)
	applyMetricsEnv(&cfg.Metrics, collect)
	applyDiscoveryEnv(&cfg.Discovery, collect)
	applyLogStreamerEnv(&cfg.LogStreamer, collect)
	collect(envvar.Bool(&cfg.Diagnostics.Enabled, "SQI_DIAGNOSTICS_ENABLED"))
	collect(envvar.Bool(&cfg.Staging.Defaults, "SQI_STAGING_DEFAULTS"))
	applyCapabilitiesEnv(&cfg.Capabilities, collect)
	applyIsolationEnv(&cfg.Isolation, collect)
	applyExprEnv(&cfg.Expr, collect)
	applyHealthEnv(&cfg.Health, collect)
	return errors.Join(errs...)
}

// applyHealthEnv overlays the SQI_WORKER_HEALTH_* variables onto c. [Validate]
// still judges the range of whatever value results.
func applyHealthEnv(c *HealthConfig, collect func(error)) {
	envvar.StringSlice(&c.RequiredPaths, "SQI_WORKER_HEALTH_REQUIRED_PATHS")
	collect(envvar.Duration(&c.CheckInterval, "SQI_WORKER_HEALTH_CHECK_INTERVAL"))
	collect(envvar.Duration(&c.CheckTimeout, "SQI_WORKER_HEALTH_CHECK_TIMEOUT"))
	collect(envvar.Int(&c.FaultLimit, "SQI_WORKER_HEALTH_FAULT_LIMIT"))
	collect(envvar.Duration(&c.FaultCooldown, "SQI_WORKER_HEALTH_FAULT_COOLDOWN"))
}

// applyExprEnv overlays the SQI_WORKER_EXPR_* variables onto c. [Validate]
// still judges the range of whatever value results.
func applyExprEnv(c *ExprConfig, collect func(error)) {
	collect(envvar.Int64(&c.OperationLimit, "SQI_WORKER_EXPR_OPERATION_LIMIT"))
	collect(envvar.Int64(&c.MemoryLimit, "SQI_WORKER_EXPR_MEMORY_LIMIT"))
	collect(envvar.Int64(&c.AssignmentPositions, "SQI_WORKER_EXPR_ASSIGNMENT_POSITIONS"))
	collect(envvar.Int64(&c.AssignmentRetainedBytes, "SQI_WORKER_EXPR_ASSIGNMENT_RETAINED_BYTES"))
	collect(envvar.Int64(&c.LetRetainedBytes, "SQI_WORKER_EXPR_LET_RETAINED_BYTES"))
}

func applyIsolationEnv(c *IsolationConfig, collect func(error)) {
	collect(envvar.Bool(&c.Required, "SQI_WORKER_ISOLATION_REQUIRED"))
	envvar.String(&c.Provider, "SQI_WORKER_ISOLATION_PROVIDER")
	envvar.StringSlice(&c.EnvPassthrough, "SQI_WORKER_ISOLATION_ENV_PASSTHROUGH")
}

func applyCapabilitiesEnv(c *capabilities.CapabilitiesConfig, collect func(error)) {
	var disable []string
	envvar.StringSlice(&disable, "SQI_WORKER_CAPABILITIES_DISABLE")
	c.Disable = append(c.Disable, disable...)
	collect(envvar.OptionalInt(&c.GPU.Count, "SQI_WORKER_CAPABILITIES_GPU_COUNT"))
	collect(envvar.OptionalInt(&c.GPU.MemoryMb, "SQI_WORKER_CAPABILITIES_GPU_MEMORY_MB"))
	collect(envvar.OptionalInt(&c.ScratchGB, "SQI_WORKER_CAPABILITIES_SCRATCH_GB"))
}

func applyNATSEnv(c *NATSConfig, collect func(error)) {
	envvar.String(&c.URL, "SQI_WORKER_NATS_URL")
	// TLS_ENABLED is three-valued and stays a string here; [Validate]
	// rejects a value that is not a TLS mode.
	envvar.String(&c.TLSEnabled, "SQI_WORKER_NATS_TLS_ENABLED")
	envvar.String(&c.TLSCertFile, "SQI_WORKER_NATS_TLS_CERT_FILE")
	envvar.String(&c.TLSKeyFile, "SQI_WORKER_NATS_TLS_KEY_FILE")
	envvar.String(&c.TLSCAFile, "SQI_WORKER_NATS_TLS_CA_FILE")
	collect(envvar.Bool(&c.InsecureSkipVerify, "SQI_WORKER_NATS_INSECURE_SKIP_VERIFY"))
	envvar.String(&c.ServerTLSCAFile, "SQI_WORKER_NATS_SERVER_TLS_CA_FILE")
	collect(envvar.Bool(&c.ServerTLSInsecureSkipVerify, "SQI_WORKER_NATS_SERVER_TLS_INSECURE_SKIP_VERIFY"))
	collect(envvar.Int(&c.MaxReconnectAttempts, "SQI_WORKER_NATS_MAX_RECONNECT_ATTEMPTS"))
	collect(envvar.Duration(&c.ReconnectWait, "SQI_WORKER_NATS_RECONNECT_WAIT"))
	envvar.String(&c.CredentialFile, "SQI_WORKER_NATS_CREDENTIAL_FILE")
	envvar.String(&c.JoinToken, "SQI_WORKER_NATS_JOIN_TOKEN")
	envvar.String(&c.JoinTokenFile, "SQI_WORKER_NATS_JOIN_TOKEN_FILE")
	envvar.String(&c.ServerURL, "SQI_WORKER_NATS_SERVER_URL")
}

func applyWorkerEnv(c *WorkerSettings, collect func(error)) {
	envvar.String(&c.Name, "SQI_WORKER_NAME")
	envvar.String(&c.FarmID, "SQI_WORKER_FARM_ID")
	envvar.String(&c.DataDir, "SQI_WORKER_DATA_DIR")
	envvar.String(&c.SessionDir, "SQI_WORKER_SESSION_DIR")
	envvar.String(&c.ComputeLocation, "SQI_WORKER_COMPUTE_LOCATION")
	envvar.StringSlice(&c.CapabilityTags, "SQI_WORKER_CAPABILITY_TAGS")
	collect(envvar.Duration(&c.HeartbeatInterval, "SQI_WORKER_HEARTBEAT_INTERVAL"))
	collect(envvar.Duration(&c.ShutdownGracePeriod, "SQI_WORKER_SHUTDOWN_GRACE_PERIOD"))
	collect(envvar.Duration(&c.EnvironmentExitWait, "SQI_WORKER_ENVIRONMENT_EXIT_WAIT"))
	collect(envvar.Bool(&c.AllowRoot, "SQI_WORKER_ALLOW_ROOT"))
	collect(envvar.Bool(&c.KeepFailedSessions, "SQI_WORKER_KEEP_FAILED_SESSIONS"))
	envvar.String(&c.CapacityGroup, "SQI_WORKER_CAPACITY_GROUP")
	envvar.String(&c.Preemption.Watch, "SQI_WORKER_PREEMPTION_WATCH")
	collect(envvar.Duration(&c.Preemption.PollInterval, "SQI_WORKER_PREEMPTION_POLL_INTERVAL"))
	envvar.String(&c.Preemption.Endpoint, "SQI_WORKER_PREEMPTION_ENDPOINT")
	envvar.String(&c.CloudInstanceID.Source, "SQI_WORKER_CLOUD_INSTANCE_ID_SOURCE")
	envvar.String(&c.CloudInstanceID.Endpoint, "SQI_WORKER_CLOUD_INSTANCE_ID_ENDPOINT")
	collect(envvar.Bool(&c.Power.AllowRemoteSleep, "SQI_WORKER_POWER_ALLOW_REMOTE_SLEEP"))
	if v := os.Getenv("SQI_WORKER_QUEUE_IDS"); v != "" {
		// splitCSV, not envvar.StringSlice: a blank queue ID must reach Validate.
		c.QueueIDs = splitCSV(v)
	}
	collect(envvar.Duration(&c.PullIdleBackoff, "SQI_WORKER_PULL_IDLE_BACKOFF"))
	collect(envvar.Duration(&c.PullNackDelay, "SQI_WORKER_PULL_NACK_DELAY"))
}

func applyLogEnv(c *LogConfig, collect func(error)) {
	envvar.String(&c.Level, "SQI_WORKER_LOG_LEVEL")
	envvar.String(&c.Format, "SQI_WORKER_LOG_FORMAT")
	envvar.String(&c.File, "SQI_WORKER_LOG_FILE")
	collect(envvar.Int(&c.MaxSizeMB, "SQI_WORKER_LOG_MAX_SIZE_MB"))
	collect(envvar.Int(&c.MaxBackups, "SQI_WORKER_LOG_MAX_BACKUPS"))
}

func applyMetricsEnv(c *MetricsConfig, collect func(error)) {
	envvar.String(&c.Addr, "SQI_WORKER_METRICS_ADDR")
	collect(envvar.Bool(&c.TLS.Enabled, "SQI_WORKER_METRICS_TLS_ENABLED"))
	envvar.String(&c.TLS.CertFile, "SQI_WORKER_METRICS_TLS_CERT_FILE")
	envvar.String(&c.TLS.KeyFile, "SQI_WORKER_METRICS_TLS_KEY_FILE")
	collect(envvar.Bool(&c.EnablePprof, "SQI_WORKER_METRICS_ENABLE_PPROF"))
}

func applyDiscoveryEnv(c *DiscoveryConfig, collect func(error)) {
	collect(envvar.Bool(&c.EnableMDNS, "SQI_WORKER_DISCOVERY_ENABLE_MDNS"))
	collect(envvar.Duration(&c.MDNSTimeout, "SQI_WORKER_DISCOVERY_MDNS_TIMEOUT"))
}

func applyLogStreamerEnv(c *LogStreamerConfig, collect func(error)) {
	collect(envvar.Int(&c.MaxLinesPerChunk, "SQI_WORKER_LOG_STREAMER_MAX_LINES_PER_CHUNK"))
	collect(envvar.Int(&c.MaxBytesPerChunk, "SQI_WORKER_LOG_STREAMER_MAX_BYTES_PER_CHUNK"))
	collect(envvar.Duration(&c.FlushInterval, "SQI_WORKER_LOG_STREAMER_FLUSH_INTERVAL"))
}

// splitCSV splits a comma-separated list, trimming whitespace around each
// entry and keeping empty entries, unlike [envvar.StringSlice]. It serves
// fields whose entries have their own validity check (queue IDs), so a blank
// entry surfaces as a validation error naming its position instead of being
// discarded.
func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

// ValidationError describes a single configuration problem.
type ValidationError struct {
	Field   string
	Message string
}

func (e ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// Validate returns a list of validation errors for cfg.
// An empty slice means the configuration is valid.
func Validate(cfg WorkerConfig) []ValidationError {
	var errs []ValidationError

	if cfg.NATS.URL == "" && !cfg.Discovery.EnableMDNS {
		errs = append(errs, ValidationError{
			Field:   "nats.url",
			Message: "must be set when discovery.enable_mdns is false",
		})
	}
	if cfg.Worker.DataDir == "" {
		errs = append(errs, ValidationError{
			Field:   "worker.data_dir",
			Message: "must not be empty",
		})
	}
	if cfg.Worker.HeartbeatInterval <= 0 {
		errs = append(errs, ValidationError{
			Field:   "worker.heartbeat_interval",
			Message: "must be a positive duration",
		})
	}
	if cfg.Worker.ShutdownGracePeriod <= 0 {
		errs = append(errs, ValidationError{
			Field:   "worker.shutdown_grace_period",
			Message: "must be a positive duration",
		})
	}
	if cfg.Worker.EnvironmentExitWait < 0 {
		errs = append(errs, ValidationError{
			Field:   "worker.environment_exit_wait",
			Message: "must be 0 (no limit) or a positive duration",
		})
	}

	if cfg.Worker.PullIdleBackoff < 0 {
		errs = append(errs, ValidationError{
			Field:   "worker.pull_idle_backoff",
			Message: "must be a non-negative duration (0 uses the built-in default of 2s)",
		})
	}
	if cfg.Worker.PullNackDelay < 0 {
		errs = append(errs, ValidationError{
			Field:   "worker.pull_nack_delay",
			Message: "must be a non-negative duration (0 uses the built-in default of 5s)",
		})
	}

	switch strings.ToLower(cfg.Log.Level) {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, ValidationError{
			Field:   "log.level",
			Message: fmt.Sprintf("unrecognized level %q; must be debug, info, warn, or error", cfg.Log.Level),
		})
	}

	switch strings.ToLower(cfg.Log.Format) {
	case "json", "text":
	default:
		errs = append(errs, ValidationError{
			Field:   "log.format",
			Message: fmt.Sprintf("unrecognized format %q; must be json or text", cfg.Log.Format),
		})
	}

	errs = append(errs, validateLogFile(cfg.Log)...)
	errs = append(errs, validateLogStreamer(cfg.LogStreamer)...)

	errs = append(errs, validateCapabilities(cfg.Capabilities)...)
	errs = append(errs, validateIsolation(cfg)...)
	errs = append(errs, validatePreemption(cfg.Worker.Preemption)...)
	errs = append(errs, validateCloudInstanceID(cfg.Worker.CloudInstanceID)...)
	errs = append(errs, validatePower(cfg.Worker.Power)...)
	errs = append(errs, validateExpr(cfg.Expr)...)
	errs = append(errs, validateHealth(cfg.Health)...)
	errs = append(errs, validateQueueIDs(cfg.Worker.QueueIDs)...)
	errs = append(errs, validateCommands(cfg.Worker.Commands)...)
	errs = append(errs, validateNATSTLSMode(cfg.NATS)...)
	errs = append(errs, validateMetricsTLS(cfg.Metrics)...)

	return errs
}

func validateCapabilities(c capabilities.CapabilitiesConfig) []ValidationError {
	var errs []ValidationError
	for i, d := range c.Detect {
		if err := d.Validate(); err != nil {
			errs = append(errs, ValidationError{Field: fmt.Sprintf("capabilities.detect[%d]", i), Message: err.Error()})
		}
	}
	for _, f := range []struct {
		field string
		value *int
	}{
		{"capabilities.gpu.count", c.GPU.Count},
		{"capabilities.gpu.memory_mb", c.GPU.MemoryMb},
		{"capabilities.scratch_gb", c.ScratchGB},
	} {
		if f.value != nil && *f.value < 0 {
			errs = append(errs, ValidationError{Field: f.field, Message: "must not be negative"})
		}
	}
	return errs
}

// validatePreemption validates worker.preemption: the vendor is one of the
// known ones, and the poll interval is in range whenever a watcher will run.
func validatePreemption(p PreemptionConfig) []ValidationError {
	var errs []ValidationError
	switch p.Watch {
	case PreemptionWatchNone, preempt.VendorAWS, preempt.VendorGCP, preempt.VendorAzure:
	default:
		errs = append(errs, ValidationError{
			Field:   "worker.preemption.watch",
			Message: fmt.Sprintf("unrecognized value %q; must be none, aws, gcp, or azure", p.Watch),
		})
	}
	if p.PollInterval < MinPreemptionPollInterval || p.PollInterval > MaxPreemptionPollInterval {
		errs = append(errs, ValidationError{
			Field: "worker.preemption.poll_interval",
			Message: fmt.Sprintf("%s is out of range; must be between %s and %s",
				p.PollInterval, MinPreemptionPollInterval, MaxPreemptionPollInterval),
		})
	}
	return errs
}

// validateCloudInstanceID validates worker.cloud_instance_id: the source is one
// of the known vendors or none.
func validateCloudInstanceID(c CloudInstanceIDConfig) []ValidationError {
	switch c.Source {
	case CloudInstanceIDSourceNone, preempt.VendorAWS, preempt.VendorGCP, preempt.VendorAzure:
		return nil
	}
	return []ValidationError{{
		Field:   "worker.cloud_instance_id.source",
		Message: fmt.Sprintf("unrecognized value %q; must be none, aws, gcp, or azure", c.Source),
	}}
}

// validatePower validates worker.power: a command given must name a program.
// An empty list is valid and means the platform default.
func validatePower(p PowerConfig) []ValidationError {
	var errs []ValidationError
	for _, c := range []struct {
		field string
		argv  []string
	}{
		{"worker.power.sleep_command", p.SleepCommand},
		{"worker.power.shutdown_command", p.ShutdownCommand},
	} {
		if len(c.argv) > 0 && strings.TrimSpace(c.argv[0]) == "" {
			errs = append(errs, ValidationError{
				Field:   c.field,
				Message: "the first element must name the program to run; leave the list empty for the platform default",
			})
		}
	}
	return errs
}

// validateHealth validates the health block: each duration in its range, the
// timeout no longer than the interval, a non-negative fault limit, and no
// blank or relative required path.
func validateHealth(h HealthConfig) []ValidationError {
	var errs []ValidationError
	outOfRange := func(field string, v, lo, hi time.Duration, hiName string) {
		if v >= lo && v <= hi {
			return
		}
		errs = append(errs, ValidationError{
			Field:   field,
			Message: fmt.Sprintf("%s is out of range; must be between %s and %s", v, lo, hiName),
		})
	}
	outOfRange("health.check_interval", h.CheckInterval, MinHealthCheckInterval, MaxHealthCheckInterval, MaxHealthCheckInterval.String())
	outOfRange("health.check_timeout", h.CheckTimeout, MinHealthCheckTimeout, h.CheckInterval,
		fmt.Sprintf("health.check_interval (%s)", h.CheckInterval))
	if h.FaultLimit < 0 {
		errs = append(errs, ValidationError{
			Field:   "health.fault_limit",
			Message: fmt.Sprintf("%d is negative; must be 0 (off) or more", h.FaultLimit),
		})
	}
	outOfRange("health.fault_cooldown", h.FaultCooldown, MinHealthFaultCooldown, MaxHealthFaultCooldown, MaxHealthFaultCooldown.String())
	for i, p := range h.RequiredPaths {
		field := fmt.Sprintf("health.required_paths[%d]", i)
		switch {
		case strings.TrimSpace(p) == "":
			errs = append(errs, ValidationError{Field: field, Message: "must not be blank"})
		case !isRootedPath(p):
			errs = append(errs, ValidationError{
				Field:   field,
				Message: fmt.Sprintf("%q is relative; must be an absolute path, since a relative one is checked against the worker's working directory", p),
			})
		}
	}
	return errs
}

// isRootedPath reports whether p is absolute, or on Windows starts at the root
// of the current drive (\mnt\x or /mnt/x), as opposed to being relative to the
// working directory.
func isRootedPath(p string) bool {
	return filepath.IsAbs(p) || os.IsPathSeparator(p[0])
}

// validateCommands rejects a worker.commands entry that could never resolve,
// at load rather than when the first job names the command.
func validateCommands(t commands.Table) []ValidationError {
	var errs []ValidationError
	for _, p := range t.Validate() {
		errs = append(errs, ValidationError{Field: "worker.commands." + p.Key, Message: p.Message})
	}
	return errs
}

// validateMetricsTLS refuses a metrics TLS block that cannot serve, at load
// rather than when the first scrape arrives.
func validateMetricsTLS(cfg MetricsConfig) []ValidationError {
	if !cfg.TLS.Enabled {
		return nil
	}
	var errs []ValidationError
	if cfg.TLS.CertFile == "" {
		errs = append(errs, ValidationError{
			Field:   "metrics.tls.cert_file",
			Message: "must be set when metrics.tls.enabled is true",
		})
	}
	if cfg.TLS.KeyFile == "" {
		errs = append(errs, ValidationError{
			Field:   "metrics.tls.key_file",
			Message: "must be set when metrics.tls.enabled is true",
		})
	}
	if len(errs) > 0 {
		return errs
	}
	if _, err := tls.LoadX509KeyPair(cfg.TLS.CertFile, cfg.TLS.KeyFile); err != nil {
		return []ValidationError{{
			Field:   "metrics.tls.cert_file",
			Message: fmt.Sprintf("cannot load certificate/key pair (%s, %s): %s", cfg.TLS.CertFile, cfg.TLS.KeyFile, err),
		}}
	}
	return nil
}

// validateNATSTLSMode rejects a nats.tls_enabled value that is not one of the
// three modes or one of their accepted synonyms. An unrecognized value would
// otherwise fall into the "auto" default and mean something the operator did
// not write. ("yes" and "1" are recognized; see normalizeTLSMode.)
func validateNATSTLSMode(cfg NATSConfig) []ValidationError {
	if _, ok := normalizeTLSMode(cfg.TLSEnabled); ok {
		return nil
	}
	return []ValidationError{
		{
			Field: "nats.tls_enabled",
			Message: fmt.Sprintf(
				"must be %q, %q or %q, got %q; %q infers TLS from the other tls_* settings and from mDNS discovery",
				TLSAuto, TLSOn, TLSOff, cfg.TLSEnabled, TLSAuto,
			),
		},
	}
}

// validateExpr rejects an out-of-range expr: value at startup rather than
// clamping it. A clamp would leave an operator who typed 100 believing they
// had tightened the host when they had not.
//
// The message names the bound, the observed value, the env var and the YAML
// key, so the operator need not search the config layers for the source.
func validateExpr(cfg ExprConfig) []ValidationError {
	limits := []struct {
		key      string
		env      string
		min, max int64
		value    int64
	}{
		{
			key: "expr.operation_limit", env: "SQI_WORKER_EXPR_OPERATION_LIMIT",
			value: cfg.OperationLimit,
			min:   MinWorkerExprOperationLimit, max: MaxWorkerExprOperationLimit,
		},
		{
			key: "expr.memory_limit", env: "SQI_WORKER_EXPR_MEMORY_LIMIT",
			value: cfg.MemoryLimit,
			min:   MinWorkerExprMemoryLimit, max: MaxWorkerExprMemoryLimit,
		},
		{
			key: "expr.assignment_positions", env: "SQI_WORKER_EXPR_ASSIGNMENT_POSITIONS",
			value: cfg.AssignmentPositions,
			min:   MinWorkerExprAssignmentPositions, max: MaxWorkerExprAssignmentPositions,
		},
		{
			key: "expr.assignment_retained_bytes", env: "SQI_WORKER_EXPR_ASSIGNMENT_RETAINED_BYTES",
			value: cfg.AssignmentRetainedBytes,
			min:   MinWorkerExprAssignmentRetainedBytes, max: MaxWorkerExprAssignmentRetainedBytes,
		},
		{
			key: "expr.let_retained_bytes", env: "SQI_WORKER_EXPR_LET_RETAINED_BYTES",
			value: cfg.LetRetainedBytes,
			min:   MinWorkerExprLetRetainedBytes, max: MaxWorkerExprLetRetainedBytes,
		},
	}

	var errs []ValidationError
	for _, l := range limits {
		if l.value < l.min || l.value > l.max {
			errs = append(errs, ValidationError{
				Field: l.key,
				Message: fmt.Sprintf(
					"must be between %d and %d, got %d; set %s or %s",
					l.min, l.max, l.value, l.env, l.key,
				),
			})
		}
	}
	return errs
}

// validateIsolation validates the Isolation section: the isolation.required /
// worker.allow_root contradiction, and the env_passthrough glob syntax.
func validateIsolation(cfg WorkerConfig) []ValidationError {
	var errs []ValidationError

	// isolation.required demands that the worker can assume another OS
	// identity. On POSIX the only mechanism is setuid/setgid, which requires
	// the worker to run as root (see isolation.unixProvider.Capable).
	// worker.allow_root=false makes the worker refuse to start as root
	// (executor.CheckRootUser). Both together are a contradiction that would
	// otherwise surface as a root-user startup refusal that never mentions
	// isolation, so it is reported explicitly. Windows is exempt: it resolves
	// credentials through the logon_user provider, which does not need the
	// worker process itself to run as a privileged account.
	if cfg.Isolation.Required && !cfg.Worker.AllowRoot && runtime.GOOS != "windows" {
		errs = append(errs, ValidationError{
			Field: "isolation.required",
			Message: "requires the worker to run as root (the POSIX isolation provider can only assume another identity from root), " +
				"but worker.allow_root is false, which refuses to start the worker as root at all; " +
				"set worker.allow_root: true or isolation.required: false",
		})
	}

	for i, pat := range cfg.Isolation.EnvPassthrough {
		if _, err := filepath.Match(pat, ""); err != nil {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("isolation.env_passthrough[%d]", i),
				Message: fmt.Sprintf("invalid glob %q: %v", pat, err),
			})
		}
	}

	return errs
}

// validateQueueIDs rejects any worker.queue_ids entry that cannot be used as
// a single NATS subject token, at load time rather than at first lease
// request. A queue ID becomes a token in the work-lease subject
// work.lease.<workerID>.<queueID> (internal/bus/subjects.go); an entry
// containing '.' splits it into extra tokens the server-side parser and this
// worker's own broker-auth publish grant both reject. The worker's lease
// requests are then refused or go unanswered, and nothing in its logs says
// why.
//
// brokerauth.ValidWorkerIDToken implements exactly this predicate for worker
// IDs, which share the same constraint.
//
// A queue listed twice is also rejected, at its later index: the list is the
// set of queues the worker serves, and a repeat is a configuration mistake.
func validateQueueIDs(queueIDs []string) []ValidationError {
	var errs []ValidationError
	first := make(map[string]int, len(queueIDs))
	for i, q := range queueIDs {
		if j, seen := first[q]; seen {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("worker.queue_ids[%d]", i),
				Message: fmt.Sprintf("%q is a duplicate of worker.queue_ids[%d]", q, j),
			})
			continue
		}
		first[q] = i
		if !brokerauth.ValidWorkerIDToken(q) {
			errs = append(errs, ValidationError{
				Field: fmt.Sprintf("worker.queue_ids[%d]", i),
				Message: fmt.Sprintf(
					"%q is not a valid NATS subject token: it must be non-empty and must not contain '.', whitespace, '*' or '>'",
					q,
				),
			})
		}
	}
	return errs
}

// validateLogFile checks log.file and its rotation limits. An explicitly
// configured file's directory must already exist (the Windows service-mode
// default is created by internal/winsvc instead).
func validateLogFile(c LogConfig) []ValidationError {
	var errs []ValidationError
	if c.MaxSizeMB <= 0 {
		errs = append(errs, ValidationError{
			Field:   "log.max_size_mb",
			Message: fmt.Sprintf("must be greater than 0, got %d", c.MaxSizeMB),
		})
	}
	if c.MaxBackups < 0 {
		errs = append(errs, ValidationError{
			Field:   "log.max_backups",
			Message: fmt.Sprintf("must not be negative, got %d", c.MaxBackups),
		})
	}
	if msg := sqilog.FileProblem(c.File, "sqi-worker.log"); msg != "" {
		errs = append(errs, ValidationError{Field: "log.file", Message: msg})
	}
	return errs
}

// validateLogStreamer validates the LogStreamerConfig fields.
// Zero values are self-corrected by logstreamer.Config.applyDefaults, so only
// explicitly negative values (almost certainly typos) are rejected here.
func validateLogStreamer(c LogStreamerConfig) []ValidationError {
	var errs []ValidationError
	if c.MaxLinesPerChunk < 0 {
		errs = append(errs, ValidationError{
			Field:   "log_streamer.max_lines_per_chunk",
			Message: "must not be negative (use 0 to accept the built-in default of 50)",
		})
	}
	if c.MaxBytesPerChunk < 0 {
		errs = append(errs, ValidationError{
			Field:   "log_streamer.max_bytes_per_chunk",
			Message: "must not be negative (use 0 to accept the built-in default of 16384)",
		})
	}
	if c.FlushInterval < 0 {
		errs = append(errs, ValidationError{
			Field:   "log_streamer.flush_interval",
			Message: "must not be negative (use 0 to accept the built-in default of 500ms)",
		})
	}
	return errs
}
