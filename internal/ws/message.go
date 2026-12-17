// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ws defines the typed WebSocket message envelope shared by the server
// upgrade handler (internal/api) and the fanout layer.
//
// Every message exchanged over the /api/v1/ws connection — in both directions
// — is encoded as a JSON [Envelope].  Clients send subscription control
// messages; the server sends push notifications and acknowledgements.
//
// # Wire format
//
// All messages are JSON text frames. Binary frames are not used. The top-level
// structure is always an [Envelope]:
//
//	{
//	  "type":    "subscribe",
//	  "subject": "jobs/abc123/tasks",
//	  "payload": { … },
//	  "seq":     42
//	}
//
// # Sequence numbers
//
//   - Server TypePush messages carry a per-subject monotonically increasing
//     sequence number assigned by the Hub. The sequence is
//     global across connections so clients can store the last received Seq
//     and pass it as since_seq when reconnecting to replay missed events.
//   - Client messages carry a seq chosen by the client. The server echoes it in
//     the corresponding [TypeAck] response so the client can correlate replies.
//   - seq is 0 for messages where sequence tracking is not meaningful (e.g.
//     [TypePing] / [TypePong], [TypeAck], [TypeError], [TypeOverflow]).
package ws

import (
	"encoding/json"
	"errors"
)

// MessageType is the discriminator field in [Envelope].
type MessageType string

const (
	// Client-to-server message types.

	// TypeSubscribe requests delivery of server-push messages for Subject.
	// Payload must be a [SubscribePayload].
	TypeSubscribe MessageType = "subscribe"

	// TypeUnsubscribe cancels a previously registered subscription for Subject.
	// No payload required.
	TypeUnsubscribe MessageType = "unsubscribe"

	// TypePing is a client-initiated keep-alive.  The server replies with
	// [TypePong].  No payload; seq is 0.
	TypePing MessageType = "ping"

	// Server-to-client message types.

	// TypePush carries a server-initiated event for the subscribed Subject.
	// Payload shape varies by subject (see subject constants).
	TypePush MessageType = "push"

	// TypeAck confirms receipt of a client message. Payload is an [AckPayload]
	// containing the echoed client seq and an optional error detail.
	TypeAck MessageType = "ack"

	// TypeError reports a protocol-level or subscription error to the client.
	// Payload is an [ErrorPayload].
	TypeError MessageType = "error"

	// TypePong is the server reply to [TypePing].  No payload; seq is 0.
	TypePong MessageType = "pong"

	// TypeOverflow reports that at least one push for Subject was dropped
	// because this connection's send queue was full. It is sent once the
	// queue has drained, after every push queued before it, and covers every
	// push dropped for Subject before it was sent. No payload; seq is 0. A
	// client that needs every event should refetch the subject's state over
	// REST.
	TypeOverflow MessageType = "overflow"
)

// Subject constants for the subscription system.
// These are prefix patterns; callers substitute resource IDs as needed.
const (
	// SubjectJobs streams aggregate job-summary events for all jobs.
	SubjectJobs = "jobs"

	// SubjectJobFmt streams one job's own summary events.
	// Format: "jobs/{job_id}".
	SubjectJobFmt = "jobs/%s"

	// SubjectJobTasksFmt streams task-level events for a specific job.
	// Format: "jobs/{job_id}/tasks".
	SubjectJobTasksFmt = "jobs/%s/tasks"

	// SubjectWorkers streams worker status events.
	SubjectWorkers = "workers"

	// SubjectTaskLogsFmt streams log chunks for a specific task attempt.
	// Format: "tasks/{task_id}/logs".
	SubjectTaskLogsFmt = "tasks/%s/logs"

	// SubjectDiagnostics streams diagnostic (operational) log records from the
	// server and all workers.  Payload is a [DiagnosticsPush]; subscribers
	// filter by component client-side.
	SubjectDiagnostics = "diagnostics"

	// SubjectLabels streams a [LabelsPush] each time a label is created,
	// updated or deleted, or a product's default labels are set.
	SubjectLabels = "labels"
)

// Envelope is the single message type used for all WebSocket communication.
// Every frame sent or received on /api/v1/ws is a JSON-encoded Envelope.
//
// The zero value is not a valid message; Type must always be set.
type Envelope struct {
	// Type is the message discriminator. Required.
	Type MessageType `json:"type"`

	// Subject identifies the resource or stream the message concerns.
	//
	// For client subscribe/unsubscribe: the subscription target
	// (e.g. "jobs/abc123/tasks").
	//
	// For server push: the subject that generated the event.
	//
	// Omitted for ping/pong, ack, and error messages not tied to a subject.
	Subject string `json:"subject,omitempty"`

	// Payload carries message-specific data as a raw JSON value.
	//
	//   TypeSubscribe   → [SubscribePayload]
	//   TypePush        → subject-specific event struct
	//   TypeAck         → [AckPayload]
	//   TypeError       → [ErrorPayload]
	//   TypeUnsubscribe, TypePing, TypePong, TypeOverflow → nil
	Payload json.RawMessage `json:"payload,omitempty"`

	// Seq is the monotonically increasing sequence number.
	//
	//   TypePush (server → client): the subject's next sequence number.
	//   Consecutive pushes on one subject get consecutive values while the
	//   server keeps that subject's buffer; a new buffer (after a restart, an
	//   HA leader change or an idle eviction) starts at the server clock in
	//   Unix microseconds, above the values before it. Clients pass the last
	//   received Seq as since_seq when reconnecting.
	//
	//   TypeAck (server → client): 0; the acknowledged client seq is carried in
	//   [AckPayload.ClientSeq] instead.
	//
	//   Client messages (TypeSubscribe, TypeUnsubscribe): a client-chosen
	//   counter echoed back in the corresponding TypeAck so the client can
	//   correlate responses.
	//
	//   TypePing / TypePong / TypeError / TypeOverflow: always 0.
	Seq uint64 `json:"seq"`

	// ownerScoped marks an envelope whose delivery depends on job ownership.
	// owner is the owning username, or "" when it could not be resolved (which
	// fails closed — see Scope.allows).
	ownerScoped bool
	owner       string
}

// SubscribePayload is the payload of a [TypeSubscribe] client message.
type SubscribePayload struct {
	// SinceSeq instructs the server to replay any buffered push messages with
	// seq strictly greater than SinceSeq before streaming live events.
	// A value of 0 (the default) replays all buffered messages for the subject
	// (the hub never assigns seq 0, so every buffered entry satisfies seq > 0).
	// Pass the last received Seq to resume where it left off; the ack's
	// [AckPayload.ReplayGap] says when the server can no longer replay from
	// there.
	SinceSeq uint64 `json:"since_seq,omitempty"`

	// Live subscribes without replaying anything: only pushes made after the
	// subscription are delivered. It cannot be combined with a non-zero
	// SinceSeq.
	Live bool `json:"live,omitempty"`
}

// errLiveWithSinceSeq refuses a subscribe that asks both to replay nothing
// and to replay from a cursor.
var errLiveWithSinceSeq = errors.New("live cannot be combined with a non-zero since_seq")

// Cursor returns the since_seq to pass to [Hub.Join]: one that replays
// nothing for a live subscribe, otherwise SinceSeq. It fails when Live is set
// with a non-zero SinceSeq.
func (p SubscribePayload) Cursor() (uint64, error) {
	if !p.Live {
		return p.SinceSeq, nil
	}
	if p.SinceSeq != 0 {
		return 0, errLiveWithSinceSeq
	}
	return noReplaySeq, nil
}

// AckPayload is the payload of a [TypeAck] server message.
type AckPayload struct {
	// ClientSeq echoes the seq from the client message being acknowledged.
	ClientSeq uint64 `json:"client_seq"`

	// Error is non-empty when the acknowledged request failed.
	// Clients should treat a non-empty Error as equivalent to [TypeError] for
	// the specific operation.
	Error string `json:"error,omitempty"`

	// ReplayGap, on the ack of a subscribe with a non-zero since_seq, reports
	// that the server cannot replay every event after since_seq: some have
	// left its buffer, some happened while the subject had no subscriber and
	// were not buffered (only tasks/{id}/logs, and jobs with auth on, are
	// buffered then), or since_seq is from before a server restart, an HA
	// leader change or the eviction of the subject's idle buffer. The replay
	// that follows has whatever is still buffered; a client that needs every
	// event should refetch current state over REST. Omitted when false.
	ReplayGap bool `json:"replay_gap,omitempty"`
}

// ErrorPayload is the payload of a [TypeError] server message.
type ErrorPayload struct {
	// Code is a machine-readable error identifier, e.g. "invalid_subject".
	Code string `json:"code"`

	// Message is a human-readable description of the error.
	Message string `json:"message"`
}
