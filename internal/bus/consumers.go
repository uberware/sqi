// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	nats "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ── Pull tuning shared by every server-side consumer ──────────────────────────

// consumePullExpiry is how long each pull request a consume context issues
// stays open on the broker before it is renewed.
const consumePullExpiry = 10 * time.Second

// consumeHeartbeat is the idle heartbeat the broker sends on an open pull.
// The consume context re-pulls once it misses two in a row, so a pull lost
// while the consumer had no leader (a broker restart, a node loss) is
// replaced within about 2×consumeHeartbeat. The library defaults take up to
// 30s, longer than a worker's heartbeat timeout. The check is paused while a
// handler runs, so a slow handler does not trip it.
const consumeHeartbeat = 2 * time.Second

// consume starts consumer with sqi's pull tuning and an error handler that
// logs every interruption under the consumer's name. Consume calls handler
// for one message at a time, in delivery order; the scheduler's ingest
// trackers depend on that for the worker and task-status consumers.
func (c *Client) consume(consumer jetstream.Consumer, name string, handler jetstream.MessageHandler) (jetstream.ConsumeContext, error) {
	return consumer.Consume(
		handler,
		jetstream.PullExpiry(consumePullExpiry),
		jetstream.PullHeartbeat(consumeHeartbeat),
		jetstream.ConsumeErrHandler(c.consumeErrHandler(name)),
	)
}

// consumeErrHandler logs the errors a consume context reports. Without it the
// library swallows them, and a stalled consumer is silent.
func (c *Client) consumeErrHandler(name string) jetstream.ConsumeErrHandlerFunc {
	return func(_ jetstream.ConsumeContext, err error) {
		ctx := context.Background()
		attrs := []any{slog.String("consumer", name), slog.Any("error", err)}
		switch {
		case errors.Is(err, jetstream.ErrConnectionClosed), errors.Is(err, nats.ErrConnectionClosed):
			// Every Close and Drain ends here; it is not a fault.
			c.logger.DebugContext(ctx, "bus: consumer stopped with its connection", attrs...)
		case errors.Is(err, jetstream.ErrNoHeartbeat),
			errors.Is(err, nats.ErrNoResponders),
			errors.Is(err, jetstream.ErrConsumerLeadershipChanged):
			c.markInterrupted()
			c.logger.WarnContext(ctx, "bus: consumer pull interrupted; pulling again", attrs...)
		default:
			c.logger.WarnContext(ctx, "bus: consumer error", attrs...)
		}
	}
}

// Redelivery and retention settings of the server-side consumers and their
// streams. The scheduler reads them to decide how long after an interruption
// its view of the store may lag a stream.
const (
	// WorkerConsumerMaxDeliver and TaskStatusConsumerMaxDeliver are the
	// delivery attempts the worker and task-status consumers allow a message.
	WorkerConsumerMaxDeliver     = 11
	TaskStatusConsumerMaxDeliver = 10

	// WorkerConsumerAckWait and TaskStatusConsumerAckWait are how long the
	// broker waits for an ack before redelivering.
	WorkerConsumerAckWait     = 10 * time.Second
	TaskStatusConsumerAckWait = 30 * time.Second

	// WorkerStreamMaxAge and TaskStreamMaxAge are how long SQI_WORKER and
	// SQI_TASK keep a message.
	WorkerStreamMaxAge = 2 * time.Minute
	TaskStreamMaxAge   = 24 * time.Hour
)

// ── Consumer name helpers ─────────────────────────────────────────────────────

// taskStatusConsumerName is the durable name for the server-side consumer
// that processes task-status transitions.  One server process runs this
// consumer at a time: in a high-availability group only the server holding
// the leader lease runs a scheduler, and a deposed leader's writes are fenced
// and its process exits; outside a group the account guard ([Guard]) refuses
// a second sqi-server on the same broker account, and the embedded broker is
// private to its one server.
const taskStatusConsumerName = "sqi-task-status-srv"

// taskLogsConsumerName is the durable name for the server-side consumer
// that ingests log chunks from the SQI_LOGS stream.
const taskLogsConsumerName = "sqi-task-logs-srv"

// workerConsumerName is the durable name for the server-side consumer
// that processes worker-registration and heartbeat messages.
const workerConsumerName = "sqi-worker-srv"

// ── Task status — server-side consumer ────────────────────────────────────────

// ConsumeTaskStatus creates or updates the server-side durable consumer
// for task-status messages (SQI_TASK stream) and begins delivering them to
// handler.  The returned ConsumeContext is tracked internally and stopped
// automatically during [Client.Drain].
//
// Ack / redelivery policy:
//   - AckWait 30 s — the server has 30 s to persist a status update to the
//     store before NATS redelivers.
//   - MaxDeliver 10 — allows for transient DB errors without dropping updates.
//     The scheduler naks a failed message with a growing delay, so the ten
//     deliveries span minutes of store outage, not milliseconds.
//   - DeliverAllPolicy — on first consumer creation, replay any unprocessed
//     messages from before the last server restart so no state transitions are
//     silently lost.  NATS tracks the consumer sequence for existing durables,
//     so subsequent starts pick up where they left off.
func (c *Client) ConsumeTaskStatus(ctx context.Context, handler jetstream.MessageHandler) (jetstream.ConsumeContext, error) {
	cfg := jetstream.ConsumerConfig{
		Durable:       taskStatusConsumerName,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       TaskStatusConsumerAckWait,
		MaxDeliver:    TaskStatusConsumerMaxDeliver,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		Description:   "Server-side task-status consumer.",
	}

	consumer, err := c.js.CreateOrUpdateConsumer(ctx, StreamTask, cfg)
	if err != nil {
		return nil, fmt.Errorf("bus: ensure task-status consumer: %w", err)
	}

	cc, err := c.consume(consumer, taskStatusConsumerName, handler)
	if err != nil {
		return nil, fmt.Errorf("bus: consume task-status: %w", err)
	}

	c.trackConsumer(cc)
	return cc, nil
}

// ── Task logs — server-side consumer ─────────────────────────────────────────

// ConsumeTaskLogs creates or updates the server-side durable consumer for
// log-chunk messages (SQI_LOGS stream) and begins delivering them to handler.
// The returned ConsumeContext is tracked internally and stopped automatically
// during [Client.Drain].
//
// Ack / redelivery policy:
//   - AckWait 30 s — the server has 30 s to persist a log chunk to the store.
//     The write is a single INSERT.
//   - MaxDeliver 10 — allows for transient DB errors without re-filling the
//     stream indefinitely: with the scheduler's growing nak delay the
//     deliveries span minutes, as the task-status consumer's do, so a chunk
//     survives a store outage as long as its task's status does. After
//     exhaustion the chunk is discarded; the stream is not read back by the
//     API, so the gap stays.
//   - DeliverAllPolicy — redelivers unacked log chunks from before the last
//     server restart. SQI_LOGS uses interest retention, so it keeps a chunk
//     only while a consumer has interest in it: the durable is created with
//     the stream ([ensureStreams]) and again after an embedded broker restart,
//     so chunks published while no server is consuming are kept for it. A
//     chunk already stored is acked without being written again (task_logs is
//     unique on attempt and worker sequence).
func (c *Client) ConsumeTaskLogs(ctx context.Context, handler jetstream.MessageHandler) (jetstream.ConsumeContext, error) {
	consumer, err := c.js.CreateOrUpdateConsumer(ctx, StreamLogs, taskLogsConsumerConfig())
	if err != nil {
		return nil, fmt.Errorf("bus: ensure task-logs consumer: %w", err)
	}

	cc, err := c.consume(consumer, taskLogsConsumerName, handler)
	if err != nil {
		return nil, fmt.Errorf("bus: consume task-logs: %w", err)
	}

	c.trackConsumer(cc)
	return cc, nil
}

// taskLogsConsumerConfig is the server's durable consumer on SQI_LOGS.
func taskLogsConsumerConfig() jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:       taskLogsConsumerName,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxDeliver:    10,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		Description:   "Server-side task log chunk ingestion consumer.",
	}
}

// ensureLogsDurable creates the server's durable consumer on SQI_LOGS, or
// brings it back to its configuration.
func ensureLogsDurable(ctx context.Context, js jetstream.JetStream) error {
	if _, err := js.CreateOrUpdateConsumer(ctx, StreamLogs, taskLogsConsumerConfig()); err != nil {
		return fmt.Errorf("consumer %s/%s: %w", StreamLogs, taskLogsConsumerName, err)
	}
	return nil
}

// ── Worker registration / heartbeat — server-side consumer ────────────────────

// ConsumeWorker creates or updates the server-side durable consumer for
// worker-registration and heartbeat messages (SQI_WORKER stream) and begins
// delivering them to handler.  The returned ConsumeContext is tracked
// internally and stopped automatically during [Client.Drain].
//
// Ack / redelivery policy:
//   - AckWait 10 s — heartbeats are time-sensitive; a 10 s window is well
//     within the scheduler's default 30 s heartbeat timeout, so a redelivery
//     lands before a worker is wrongly marked offline.
//   - MaxDeliver 11. The scheduler naks a failed message with a growing
//     delay (1, 2, 4, 8, 16, 30, 30 s…), so deliveries land at about 0, 1,
//     3, 7, 15, 31, 61, 91 and 121 s. The stream's 2-minute MaxAge removes
//     the message before the ninth, so the last delivery is the eighth at
//     about 91 s: a message outlives about 1.5 minutes of store outage (a
//     PostgreSQL restart, an HA failover). A registration needs that,
//     because a worker registers only at start and after a broker reconnect,
//     and a dropped one leaves its worker idle and unseen until the next
//     reconnect. A deregister or restart registration waiting for the
//     task-status consumer is nak'd 2 s apart for up to seven deliveries and
//     applied on the eighth, at about 14 s; if that apply fails it needs
//     three more deliveries 30 s apart (at about 44, 74 and 104 s) to
//     outlive the same outage, hence eleven. MaxAge still ends every other
//     message at its eighth delivery. A heartbeat that arrives before its
//     worker's registration is retried a second later. The growing delay
//     bounds the pile-up of held-back heartbeats, and a held-back heartbeat
//     is ignored when it lands after a later one was recorded, since
//     heartbeats are ordered by their broker timestamp.
//   - DeliverAllPolicy — replays unprocessed registration/heartbeat messages
//     on startup, ensuring no worker comes online without the server noticing.
func (c *Client) ConsumeWorker(ctx context.Context, handler jetstream.MessageHandler) (jetstream.ConsumeContext, error) {
	cfg := jetstream.ConsumerConfig{
		Durable:       workerConsumerName,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       WorkerConsumerAckWait,
		MaxDeliver:    WorkerConsumerMaxDeliver,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		Description:   "Server-side worker registration and heartbeat consumer.",
	}

	consumer, err := c.js.CreateOrUpdateConsumer(ctx, StreamWorker, cfg)
	if err != nil {
		return nil, fmt.Errorf("bus: ensure worker consumer: %w", err)
	}

	cc, err := c.consume(consumer, workerConsumerName, handler)
	if err != nil {
		return nil, fmt.Errorf("bus: consume worker: %w", err)
	}

	c.trackConsumer(cc)
	return cc, nil
}

// ── Ack floors of the tracked consumers ──────────────────────────────────────

// IngestConsumer names a server consumer whose progress the scheduler
// tracks: [IngestWorker] or [IngestTaskStatus].
type IngestConsumer int

const (
	// IngestWorker is the worker registration and heartbeat consumer
	// ([Client.ConsumeWorker]).
	IngestWorker IngestConsumer = iota
	// IngestTaskStatus is the task-status consumer ([Client.ConsumeTaskStatus]).
	IngestTaskStatus
)

// ConsumerAckFloor returns consumer's ack floor: the stream sequence at or
// below which the broker will deliver it nothing more. A message is at or
// below the floor once it has been acked or removed from the stream. A
// message whose deliveries have run out is passed by the floor only once the
// consumer then has no other message delivered and unacknowledged, which the
// next ack (an ingest marker's, every few seconds) brings about whenever the
// consumer is caught up. A message still to be delivered keeps the floor
// below it. It is one consumer-info request to the broker.
func (c *Client) ConsumerAckFloor(ctx context.Context, consumer IngestConsumer) (uint64, error) {
	stream, name := StreamWorker, workerConsumerName
	if consumer == IngestTaskStatus {
		stream, name = StreamTask, taskStatusConsumerName
	}
	cons, err := c.js.Consumer(ctx, stream, name)
	if err != nil {
		return 0, fmt.Errorf("bus: consumer info %s: %w", name, err)
	}
	return cons.CachedInfo().AckFloor.Stream, nil
}
