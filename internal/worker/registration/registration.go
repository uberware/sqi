// SPDX-License-Identifier: AGPL-3.0-or-later

// Package registration manages worker registration with sqi-server over NATS.
//
// # Lifecycle
//
// A [Registrar] is created once at worker startup, after the NATS connection
// is established. Its [Registrar.Register] method publishes a [protocol.RegisterMsg]
// to its own worker.register.<worker> JetStream subject. On graceful shutdown,
// [Registrar.Deregister] publishes a [protocol.DeregisterMsg] to
// worker.deregister.<worker> so the server marks the worker offline immediately.
//
// # Re-registration
//
// [Registrar.SetupReconnectHook] installs a NATS reconnect callback that
// re-publishes the registration message whenever the connection is restored
// after a drop, so the server keeps a current, online record for the worker
// without a process restart.
//
// # Acknowledgment
//
// Registration is published with a JetStream ack, so [Registrar.Register]
// returns only once the SQI_WORKER stream has durably stored the message. A
// plain core-NATS publish would be silently discarded when no stream is behind
// the subject, which would strand the worker permanently: the server learns of
// a worker only via worker.register.<worker> and NAKs the heartbeats of workers
// it has no record of.
//
// A "no stream yet" window occurs when a worker is started alongside its
// server (as in a compose stack): it connects as soon as the NATS listener
// opens, a few milliseconds before the server finishes provisioning its
// streams. Register therefore retries while the stream is absent, up to
// [RetryBudget] or the caller's context deadline, whichever is sooner.
//
// The server processes worker.register.<worker> via a JetStream push consumer
// and does not send a reply of its own; the stream ack is the acknowledgment.
// The protocol has no application-level accept or reject.
//
// # In-memory capability map
//
// The Registrar stores the merged [capabilities.Capabilities] for the lifetime
// of the process and returns a copy from [Registrar.Capabilities], so a
// caller can read it without re-detecting hardware. No production code calls
// it.
package registration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	nats "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/redact"
	"github.com/uberware/sqi/internal/version"
	"github.com/uberware/sqi/internal/worker/capabilities"
	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// Retry pacing for the registration publish. The wait between attempts starts
// at retryInitial and doubles up to retryMax; RetryBudget caps the total time
// Register spends waiting for the SQI_WORKER stream to appear.
//
// RetryBudget is long relative to the window it covers (a server provisions
// its streams milliseconds after opening its NATS listener). It is meant to
// outlast a slow or restarting server: a worker that cannot register is
// useless, so it waits rather than exits.
const (
	RetryBudget  = 30 * time.Second
	retryInitial = 100 * time.Millisecond
	retryMax     = 2 * time.Second
)

// Registrar publishes worker registration and deregistration messages and
// stores the worker's capability map in memory for the process lifetime.
type Registrar struct {
	nc *nats.Conn

	// js publishes registration with a stream ack. Deregister stays on the
	// core-NATS path: it is best-effort and runs during shutdown, where
	// blocking on an ack would delay exit for a message the heartbeat-timeout
	// sweep makes redundant anyway.
	js jetstream.JetStream

	workerID string
	cfg      workerconfig.WorkerSettings

	// instanceID is sent in every RegisterMsg. It is generated once in New and
	// lasts for the Registrar's lifetime, the worker process.
	instanceID string

	// exprLimits are the EXPR evaluation caps this worker enforces, advertised
	// in every RegisterMsg so the server can refuse to send it work it cannot
	// run (see [protocol.ExprLimits]). Normalized at construction so a zero
	// value advertises the defaults it enforces rather than "unadvertised".
	exprLimits fmtres.ExprLimits

	caps   capabilities.Capabilities
	logger *slog.Logger

	// host, when set by [WithHost], replaces the host's own name and address
	// in every RegisterMsg.
	host *hostInfo

	// interfaces are the network interfaces every RegisterMsg reports, read once
	// in New unless [WithInterfaces] supplies them. cloudInstanceID is the cloud
	// instance ID from [WithCloudInstanceID], empty off a cloud.
	interfaces      []protocol.NetInterface
	interfacesSet   bool
	cloudInstanceID string

	// lastRegisteredAt records the Unix nanosecond timestamp of the most
	// recent successful Register call. Stored atomically so the heartbeat
	// watchdog can read it without a mutex.
	lastRegisteredAt atomic.Int64

	// yielding is set while the server says another live process holds this
	// worker ID ([Registrar.SetYielding]).
	yielding atomic.Bool
}

// hostInfo is the hostname and IP address a registration reports.
type hostInfo struct{ name, ip string }

// Option configures a [Registrar].
type Option func(*Registrar)

// WithHost reports hostname and ip in every registration instead of the
// host's own (os.Hostname and the outbound interface's address). The load
// harness's simulated workers, thousands to one host, each report their own.
func WithHost(hostname, ip string) Option {
	return func(r *Registrar) { r.host = &hostInfo{name: hostname, ip: ip} }
}

// WithInterfaces reports ifaces in every registration instead of the host's own
// interfaces. The load harness passes a synthetic interface per simulated
// worker, so thousands of them do not each report the generator host's network
// cards.
func WithInterfaces(ifaces []protocol.NetInterface) Option {
	return func(r *Registrar) { r.interfaces, r.interfacesSet = ifaces, true }
}

// WithCloudInstanceID reports id as the cloud instance this worker runs on.
func WithCloudInstanceID(id string) Option {
	return func(r *Registrar) { r.cloudInstanceID = id }
}

// New creates a Registrar over an established NATS connection. caps should
// already have manual tags merged in (via
// [capabilities.Capabilities.MergeManualTags]) before being passed here.
//
// exprLimits must be the same value the worker's session manager enforces
// with, not a second mapping of the same configuration: what this worker
// advertises is what the server assumes it enforces, and a transposition
// between the two would make the server's dispatch gate compare against a
// number no evaluation uses. cmd/sqi-worker passes
// exprLimitsFromConfig(cfg.Expr) to both.
//
// It returns an error only if a JetStream context cannot be derived from nc.
func New(
	nc *nats.Conn,
	workerID string,
	cfg workerconfig.WorkerSettings,
	exprLimits fmtres.ExprLimits,
	caps capabilities.Capabilities,
	logger *slog.Logger,
	opts ...Option,
) (*Registrar, error) {
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, fmt.Errorf("registration: jetstream context: %w", err)
	}
	r := &Registrar{
		nc:         nc,
		js:         js,
		workerID:   workerID,
		instanceID: uuid.NewString(),
		cfg:        cfg,
		exprLimits: exprLimits.Normalized(),
		caps:       caps,
		logger:     logger,
	}
	for _, o := range opts {
		o(r)
	}
	if !r.interfacesSet {
		r.interfaces = hostInterfaces()
	}
	return r, nil
}

// Register publishes a RegisterMsg to worker.register.<worker> and returns once
// the stream has acked it. It is safe to call multiple times (at boot and on
// NATS reconnect).
//
// It blocks while the SQI_WORKER stream does not exist yet, returning an error
// once [RetryBudget] or ctx expires (see package-level documentation).
func (r *Registrar) Register(ctx context.Context) error {
	if r.yielding.Load() {
		r.logger.DebugContext(ctx, "registration: another worker process holds this worker ID; not registering",
			slog.String("worker_id", r.workerID))
		return nil
	}
	hostname, ip := r.hostAddr()

	msg := protocol.RegisterMsg{
		Version:         protocol.ProtocolVersion,
		Type:            protocol.TypeRegister,
		WorkerID:        r.workerID,
		InstanceID:      r.instanceID,
		FarmID:          r.cfg.FarmID,
		CapacityGroup:   r.cfg.CapacityGroup,
		QueueIDs:        r.cfg.QueueIDs,
		Name:            r.cfg.Name,
		Hostname:        hostname,
		IPAddress:       ip,
		ComputeLocation: r.cfg.ComputeLocation,
		OS:              r.caps.OS,
		Arch:            r.caps.Arch,
		OSVersion:       r.caps.OSVersion,
		WorkerVersion:   version.Version,
		CPUCount:        r.caps.CPUCount,
		RAMMb:           r.caps.RAMMb,
		GPUInfo: protocol.GPUInfo{
			Vendor: r.caps.GPU.Vendor,
			Model:  r.caps.GPU.Model,
			VRAMMb: r.caps.GPU.VRAMMb,
			Count:  r.caps.GPU.Count,
		},
		ScratchGB: r.caps.ScratchGB,
		Tags:      r.caps.Tags,
		ExprLimits: protocol.ExprLimits{
			OperationLimit:          r.exprLimits.OperationLimit,
			MemoryLimit:             r.exprLimits.MemoryLimit,
			AssignmentPositions:     r.exprLimits.AssignmentPositions,
			AssignmentRetainedBytes: r.exprLimits.AssignmentRetainedBytes,
			LetRetainedBytes:        r.exprLimits.LetRetainedBytes,
		},
		// The extensions this binary enforces itself, so the scheduler will lease
		// it a job that declares one.
		Extensions:      protocol.WorkerEnforcedExtensions(),
		Interfaces:      r.interfaces,
		CloudInstanceID: r.cloudInstanceID,
	}

	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("registration: marshal RegisterMsg: %w", err)
	}

	if err := r.publishRegister(ctx, data); err != nil {
		return err
	}

	// Record successful registration time so the heartbeat watchdog can
	// determine whether it needs to re-register after a reconnect (i.e.,
	// whether the reconnect callback already handled it).
	r.lastRegisteredAt.Store(time.Now().UnixNano())

	r.logger.InfoContext(
		ctx, "registration: worker registered",
		slog.String("worker_id", r.workerID),
		slog.String("farm_id", r.cfg.FarmID),
		slog.Any("queue_ids", r.cfg.QueueIDs),
		slog.String("name", r.cfg.Name),
		slog.String("hostname", hostname),
		slog.String("compute_location", r.cfg.ComputeLocation),
		slog.String("os", r.caps.OS),
		slog.Int("cpu_count", r.caps.CPUCount),
		slog.Int("ram_mb", r.caps.RAMMb),
		slog.Int("tag_count", len(r.caps.Tags)),
	)
	return nil
}

// hostAddr returns the hostname and IP address to register: the ones given
// to [WithHost], or the host's own.
func (r *Registrar) hostAddr() (hostname, ip string) {
	if r.host != nil {
		return r.host.name, r.host.ip
	}
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "" // best-effort; server accepts empty hostname
	}
	return hostname, outboundIP()
}

// publishRegister publishes data to this worker's worker.register subject and
// waits for the stream to ack it, retrying while the SQI_WORKER stream does not
// exist yet.
//
// Only a missing stream is retried. Every other failure (a closed connection,
// say) is returned immediately, since waiting does not resolve it.
func (r *Registrar) publishRegister(ctx context.Context, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, RetryBudget)
	defer cancel()

	subj := bus.WorkerRegisterSubject(r.workerID)
	backoff := retryInitial
	for attempt := 1; ; attempt++ {
		_, err := r.js.Publish(ctx, subj, data)
		if err == nil {
			return nil
		}
		if !errors.Is(err, jetstream.ErrNoStreamResponse) {
			return fmt.Errorf("registration: publish to %s: %w", subj, err)
		}

		r.logger.DebugContext(
			ctx, "registration: no stream for worker.register yet — retrying",
			slog.String("worker_id", r.workerID),
			slog.Int("attempt", attempt),
			slog.Duration("retry_in", backoff),
		)

		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"registration: publish to %s: no stream after %d attempts (is the server provisioning JetStream?): %w",
				subj, attempt, ctx.Err(),
			)
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, retryMax)
	}
}

// Deregister publishes a DeregisterMsg to worker.deregister.<worker> on
// graceful shutdown so the server marks this worker offline immediately rather
// than waiting for the heartbeat timeout sweep.
//
// kind says whether the worker may come back: "" for a restart, after which
// it returns with the same identity, [protocol.DeregisterRetired] when a
// capacity group retires the machine, or [protocol.DeregisterPreempted] when
// its machine is being reclaimed.
//
// Deregister is best-effort: failures are logged as warnings since the server
// will detect the absence via heartbeat timeout regardless. It flushes the
// connection before it returns, waiting up to DeregisterFlushTimeout, so the
// message is not lost when the caller then stops the process or suspends the
// machine.
func (r *Registrar) Deregister(reason string, kind protocol.DeregisterKind) {
	ctx := context.Background()

	msg := protocol.DeregisterMsg{
		Version:    protocol.ProtocolVersion,
		Type:       protocol.TypeDeregister,
		WorkerID:   r.workerID,
		InstanceID: r.instanceID,
		Reason:     reason,
		Kind:       kind,
	}

	data, err := json.Marshal(msg)
	if err != nil {
		r.logger.WarnContext(ctx, "registration: marshal DeregisterMsg failed",
			slog.Any("error", err))
		return
	}

	if err := r.nc.Publish(bus.WorkerDeregisterSubject(r.workerID), data); err != nil {
		r.logger.WarnContext(ctx, "registration: deregister publish failed — server will detect absence via heartbeat timeout",
			slog.String("worker_id", r.workerID),
			slog.Any("error", err))
		return
	}
	// A publish is buffered. The caller is usually about to stop the process
	// or suspend the machine, which would lose a message still in the buffer,
	// so wait for the NATS server to have it.
	if err := r.nc.FlushTimeout(DeregisterFlushTimeout); err != nil {
		r.logger.WarnContext(ctx, "registration: deregister may not have reached the server — it will detect absence via heartbeat timeout",
			slog.String("worker_id", r.workerID),
			slog.Any("error", err))
	}

	attrs := []any{slog.String("worker_id", r.workerID), slog.String("reason", reason)}
	if kind != "" {
		attrs = append(attrs, slog.String("kind", string(kind)))
	}
	r.logger.InfoContext(ctx, "registration: worker deregistered", attrs...)
}

// DeregisterFlushTimeout bounds how long [Registrar.Deregister] waits for the
// NATS server to receive the message.
const DeregisterFlushTimeout = 2 * time.Second

// SetupReconnectHook installs a NATS reconnect handler that re-publishes the
// registration message whenever the connection is restored. It replaces any
// previously set ReconnectHandler on the connection, so callers must install
// this after any other reconnect hooks they require.
//
// Re-registration failures are logged but do not cause a fatal error; the
// server's heartbeat sweep will time out the stale worker record regardless
// and the next successful heartbeat will re-establish liveness.
func (r *Registrar) SetupReconnectHook(_ context.Context) {
	r.nc.SetReconnectHandler(func(conn *nats.Conn) {
		// Use context.Background() rather than the caller's context: the
		// reconnect callback fires asynchronously, possibly after the caller's
		// ctx is canceled during shutdown, and must not depend on the
		// signal-notification context's lifetime.
		ctx := context.Background()
		r.logger.InfoContext(
			ctx, "natsclient: reconnected — re-registering worker",
			slog.String("url", redact.URL(conn.ConnectedUrl())),
			slog.String("server_id", conn.ConnectedServerId()),
			slog.String("worker_id", r.workerID),
		)
		if err := r.Register(ctx); err != nil {
			r.logger.ErrorContext(
				ctx, "registration: re-registration after reconnect failed",
				slog.String("worker_id", r.workerID),
				slog.Any("error", err),
			)
		}
	})
}

// SetYielding makes Register publish nothing while yield is true. The lease
// loop sets it when the server says another live process holds this worker
// ID's registration: registering again, as every reconnect does, would take
// the ID back and hand that process's running tasks back to the queue, and
// the two would trade it on every reconnect. The loop clears it when the
// server says it holds no registration for this worker, or leases it work.
func (r *Registrar) SetYielding(yield bool) { r.yielding.Store(yield) }

// LastRegisteredAt returns the time of the most recent successful Register
// call, or the zero time if Register has never succeeded in this process
// lifetime. Safe for concurrent use; the heartbeat watchdog uses this to
// determine whether it needs to re-register after a reconnect.
func (r *Registrar) LastRegisteredAt() time.Time {
	ns := r.lastRegisteredAt.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// InstanceID returns the identifier this process sends in every registration.
func (r *Registrar) InstanceID() string { return r.instanceID }

// Capabilities returns the merged capability set stored at construction time.
// The returned value is a copy; mutations do not affect the Registrar's state.
func (r *Registrar) Capabilities() capabilities.Capabilities {
	return r.caps
}

// outboundIP returns the preferred outbound IP address of the host as a string.
// It performs a UDP "connect" (no packets are sent) to determine which local
// interface would be used to reach an external address.
// Returns an empty string if the address cannot be determined.
func outboundIP() string {
	// Use DialContext with a background context to satisfy the noctx linter.
	// No packets are sent: this is a kernel route-table lookup that returns the
	// local IP the OS would use to reach an external host.
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "udp", "8.8.8.8:53")
	if err != nil {
		return ""
	}
	defer conn.Close()
	localAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	return localAddr.IP.String()
}
