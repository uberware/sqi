// SPDX-License-Identifier: AGPL-3.0-or-later

package protocol

import (
	"encoding/json"
	"testing"
)

// TestLeaseReply_FrozenWireNames pins the lease refusal's wire names byte for
// byte. A worker or server of another protocol version must still read them,
// so they may never change.
func TestLeaseReply_FrozenWireNames(t *testing.T) {
	got, err := json.Marshal(LeaseReply{
		Assignments: []json.RawMessage{},
		Refusal:     &LeaseRefusal{Code: LeaseRefusalNotRegistered, ServerProtocolVersion: "12"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"assignments":[],"refusal":{"code":"not_registered","server_protocol_version":"12"}}`
	if string(got) != want {
		t.Fatalf("LeaseReply = %s, want %s", got, want)
	}
	if LeaseRefusalProtocolMismatch != "protocol_mismatch" {
		t.Fatalf("LeaseRefusalProtocolMismatch = %q, want %q", LeaseRefusalProtocolMismatch, "protocol_mismatch")
	}
	if LeaseRefusalWorkerIDInUse != "worker_id_in_use" {
		t.Fatalf("LeaseRefusalWorkerIDInUse = %q, want %q", LeaseRefusalWorkerIDInUse, "worker_id_in_use")
	}
}

// TestLeaseReply_NoRefusalOmitted pins that a reply without a refusal has the
// shape every earlier server sent.
func TestLeaseReply_NoRefusalOmitted(t *testing.T) {
	got, err := json.Marshal(LeaseReply{Assignments: []json.RawMessage{}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(got) != `{"assignments":[]}` {
		t.Fatalf("LeaseReply = %s, want {\"assignments\":[]}", got)
	}
}

// TestLeaseRequest_WireNames pins the lease request's wire names.
func TestLeaseRequest_WireNames(t *testing.T) {
	got, err := json.Marshal(LeaseRequest{WorkerID: "w", InstanceID: "i", ProtocolVersion: "12"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"worker_id":"w","instance_id":"i","protocol_version":"12"}`
	if string(got) != want {
		t.Fatalf("LeaseRequest = %s, want %s", got, want)
	}
}
