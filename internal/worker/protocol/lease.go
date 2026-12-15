// SPDX-License-Identifier: AGPL-3.0-or-later

package protocol

import "encoding/json"

// LeaseRequest is the body a worker sends on work.lease.<worker>.<queue> to
// ask for work. It has no Version/Type envelope and is not version-gated:
// every field is one an older or newer server reads or ignores harmlessly.
type LeaseRequest struct {
	// WorkerID must equal the worker ID in the request's subject.
	WorkerID string `json:"worker_id"`
	// InstanceID is the requesting process's instance ID, the one its
	// registration carries, so the server can hold work back from a restarted
	// process until its registration has landed. Empty from a worker that
	// sends none.
	InstanceID string `json:"instance_id,omitempty"`
	// ProtocolVersion is the worker's [ProtocolVersion], so the server can
	// tell the worker it speaks another one ([LeaseRefusalProtocolMismatch]).
	// Empty from a worker that predates the field.
	ProtocolVersion string `json:"protocol_version,omitempty"`
}

// LeaseReply is the server's answer to a [LeaseRequest]. Assignments holds
// marshaled [AssignMsg] payloads, each decoded and version-checked on its own.
type LeaseReply struct {
	Assignments []json.RawMessage `json:"assignments"`
	// Refusal says why the server leased nothing, when it knows a reason the
	// worker can act on. Set only on a reply with no assignments. A server
	// that predates the field never sends it.
	//
	// Frozen: the names "refusal", "code" and "server_protocol_version", and
	// the code strings below, are never renamed, moved or reused. A worker on
	// another protocol version must still understand them.
	Refusal *LeaseRefusal `json:"refusal,omitempty"`
}

// LeaseRefusal is the reason a lease request was refused. Its wire names are
// frozen (see [LeaseReply.Refusal]).
type LeaseRefusal struct {
	// Code is one of the LeaseRefusal* codes. A worker logs a code it does not
	// know and otherwise treats the reply as empty.
	Code string `json:"code"`
	// ServerProtocolVersion is the server's [ProtocolVersion].
	ServerProtocolVersion string `json:"server_protocol_version"`
}

// The [LeaseRefusal] codes. Frozen (see [LeaseReply.Refusal]).
const (
	// LeaseRefusalNotRegistered: the server holds no registration for this
	// worker process: none for the worker ID, or one from an earlier process
	// that has stopped heartbeating. The worker registers again.
	LeaseRefusalNotRegistered = "not_registered"
	// LeaseRefusalProtocolMismatch: the request's protocol version differs
	// from the server's. The worker logs both versions.
	LeaseRefusalProtocolMismatch = "protocol_mismatch"
	// LeaseRefusalWorkerIDInUse: another live process holds this worker ID's
	// registration and is leased its work. The worker logs an Error asking
	// for a worker.data_dir of its own, and does not register again: that
	// would take the ID from the live process.
	LeaseRefusalWorkerIDInUse = "worker_id_in_use"
)
