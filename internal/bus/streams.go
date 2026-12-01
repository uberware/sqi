// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"context"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Stream name constants.  Every JetStream stream owned by sqi-server uses the
// "SQI_" prefix so they are clearly identifiable if the embedded NATS instance
// is ever inspected externally.
const (
	// StreamTask captures task-status transitions reported by workers back to
	// the server.  WorkQueuePolicy ensures each update is processed exactly once
	// by the server-side status consumer.
	StreamTask = "SQI_TASK"

	// StreamLogs captures log chunks emitted by running tasks.  The server
	// persists each chunk to task_logs and acks it, which removes it from the
	// stream; REST and WebSocket read task_logs.
	StreamLogs = "SQI_LOGS"

	// StreamWorker captures worker-registration and worker-heartbeat messages.
	// WorkQueuePolicy ensures the server processes each registration and
	// heartbeat ping exactly once.
	StreamWorker = "SQI_WORKER"

	// StreamCancel captures task-cancellation signals published by the server
	// to assigned workers; see [streamDefs] for how they are delivered.
	StreamCancel = "SQI_CANCEL"
)

// streamDefs returns the canonical JetStream stream configurations for
// sqi-server, each with the given replica count. [ensureStreams] applies them
// at startup; tests use them to assert stream shape without booting a real
// broker.
func streamDefs(replicas int) []jetstream.StreamConfig {
	return []jetstream.StreamConfig{
		{
			// SQI_TASK — task.status.<worker>.<job>, sqi.marker.task
			//
			// Workers publish task-state transitions (running, succeeded, failed,
			// canceled) to this stream keyed by job ID.  The server's status
			// consumer reads and persists each update to the store.
			// WorkQueuePolicy removes the message after the server acknowledges.
			//
			// The scheduler also publishes an empty ingest marker on
			// sqi.marker.task; see [Client.PublishIngestMarkers].
			Name:        StreamTask,
			Description: "Task state transitions reported by workers.",
			Subjects:    []string{SubjectTaskStatusPrefix + ".>", SubjectMarkerTask},
			Retention:   jetstream.WorkQueuePolicy,
			Storage:     jetstream.FileStorage,
			MaxAge:      TaskStreamMaxAge,
			Discard:     jetstream.DiscardOld,
			Replicas:    replicas,
		},
		{
			// SQI_LOGS — task.logs.<worker>.<task>
			//
			// Workers publish structured log chunks as tasks run.  The server
			// persists each chunk to task_logs and acks it; REST and WebSocket
			// read task_logs, paging with the chunk's NATS sequence as the
			// cursor.  InterestPolicy removes a chunk once the server's durable
			// consumer has acked it, so the stream holds only the chunks the
			// server has not stored yet.
			//
			// A server that is down or behind leaves chunks here. MaxAge of
			// 96 h bounds how long one waits, and [ensureStreams] caps the
			// stream at three quarters of the account's storage
			// ([logsMaxBytes]) so DiscardOld drops the oldest chunks before
			// the account runs out: an account at its limit refuses every
			// stream's writes, task status and heartbeats included.
			Name:        StreamLogs,
			Description: "Log chunks emitted by running tasks, persisted to task_logs by the server.",
			Subjects:    []string{SubjectTaskLogsPrefix + ".>"},
			Retention:   jetstream.InterestPolicy,
			Storage:     jetstream.FileStorage,
			MaxAge:      96 * time.Hour,
			MaxBytes:    -1,
			Discard:     jetstream.DiscardOld,
			Replicas:    replicas,
		},
		{
			// SQI_WORKER — worker.register.<worker>, worker.heartbeat.<worker>,
			// worker.deregister.<worker>, sqi.marker.worker
			//
			// Workers publish registration payloads on connect and reconnect,
			// heartbeat pings on a configurable interval, and a departure message
			// on graceful shutdown. The server's worker consumer processes each
			// message to update the worker table in the store.
			// WorkQueuePolicy ensures no duplicate processing.
			//
			// MaxAge of 2 min: heartbeats older than that are stale (the
			// scheduler's default heartbeat timeout is 30 s) and are discarded
			// rather than processed out of order. Deregister messages expire
			// as quickly. See [Client.ConsumeWorker] for how long a message
			// outlives a store outage.
			//
			// The scheduler also publishes an empty ingest marker on
			// sqi.marker.worker; see [Client.PublishIngestMarkers].
			Name:        StreamWorker,
			Description: "Worker registration and heartbeat messages.",
			Subjects: []string{
				SubjectWorkerRegisterPrefix + ".>",
				SubjectWorkerHeartbeatPrefix + ".>",
				SubjectWorkerDeregisterPrefix + ".>",
				SubjectMarkerWorker,
			},
			Retention: jetstream.WorkQueuePolicy,
			Storage:   jetstream.FileStorage,
			MaxAge:    WorkerStreamMaxAge,
			Discard:   jetstream.DiscardOld,
			Replicas:  replicas,
		},
		{
			// SQI_CANCEL — task.cancel.<workerID>
			//
			// The scheduler publishes one message per canceled run, addressed
			// to the worker holding it. That worker receives it on the core
			// subscription to task.cancel.<workerID> it opens before asking
			// for work, and interrupts the run; no consumer reads the stream.
			// A worker disconnected when a cancel goes out misses it, and is
			// sent it again on every heartbeat sweep while its heartbeats
			// still list the attempt (internal/scheduler/attemptreconcile.go).
			//
			// MaxAge of 5 min bounds what the stream keeps.
			Name:        StreamCancel,
			Description: "Task-cancellation signals delivered to assigned workers.",
			Subjects:    []string{SubjectTaskCancelPrefix + ".>"},
			Retention:   jetstream.WorkQueuePolicy,
			Storage:     jetstream.FileStorage,
			MaxAge:      5 * time.Minute,
			Discard:     jetstream.DiscardOld,
			Replicas:    replicas,
		},
	}
}

// ensureStreams creates or updates all sqi-server JetStream streams with the
// given replica count, capping SQI_LOGS by the account's storage limit (see
// [logsMaxBytes]), and creates the server's durable consumer on SQI_LOGS so
// the stream keeps chunks from the start: under interest retention a chunk
// published with no consumer is dropped. It is idempotent, and brings an
// existing stream's configuration back to its definition: a SQI_LOGS stream
// an earlier release created with LimitsPolicy is converted to InterestPolicy
// in place, keeping the chunks it holds.
func ensureStreams(ctx context.Context, js jetstream.JetStream, replicas int) error {
	acct, err := js.AccountInfo(ctx)
	if err != nil {
		return fmt.Errorf("account info: %w", err)
	}
	for _, cfg := range streamDefs(replicas) {
		if cfg.Name == StreamLogs {
			cfg.MaxBytes = logsMaxBytes(acct, replicas)
		}
		if _, err := js.CreateOrUpdateStream(ctx, cfg); err != nil {
			return fmt.Errorf("stream %s: %w", cfg.Name, err)
		}
	}
	return ensureLogsDurable(ctx, js)
}

// StreamNames lists sqi's streams by name, in the order they are provisioned.
func StreamNames() []string {
	defs := streamDefs(1)
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		names = append(names, def.Name)
	}
	return names
}

// logsMaxBytes is the MaxBytes of SQI_LOGS: three quarters of the account's
// file storage, leaving the rest to the other streams, or -1 (no cap) when
// the account's storage is unlimited. A limit for the replica count's tier
// (R3) already counts every replica; a flat limit counts each replica's copy
// separately, so the stream gets a replica's share of it. An account limit on
// any one stream's size lowers it further, since the broker refuses a stream
// whose MaxBytes is above that limit.
func logsMaxBytes(acct *jetstream.AccountInfo, replicas int) int64 {
	replicas = max(replicas, 1)
	if tier, ok := acct.Tiers[fmt.Sprintf("R%d", replicas)]; ok {
		return clampToStreamLimit(LogsCapBytes(tier.Limits.MaxStore), tier.Limits.StoreMaxStreamBytes)
	}
	limit := LogsCapBytes(acct.Limits.MaxStore)
	if limit > 0 {
		limit /= int64(replicas)
	}
	return clampToStreamLimit(limit, acct.Limits.StoreMaxStreamBytes)
}

// clampToStreamLimit lowers capBytes (-1 for none) to perStream, an account's
// limit on one stream's size, when that limit is set (above 0).
func clampToStreamLimit(capBytes, perStream int64) int64 {
	if perStream > 0 && (capBytes < 0 || capBytes > perStream) {
		return perStream
	}
	return capBytes
}

// LogsCapBytes is how much of a JetStream storage limit SQI_LOGS may hold:
// three quarters of it, or -1 (no cap) for an unlimited or unreported limit.
func LogsCapBytes(limit int64) int64 {
	if limit <= 0 {
		return -1
	}
	return limit / 4 * 3
}
