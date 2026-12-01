// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

func TestLogsMaxBytes(t *testing.T) {
	const gib = int64(1) << 30
	flat := func(maxStore int64) *jetstream.AccountInfo {
		return &jetstream.AccountInfo{Tier: jetstream.Tier{Limits: jetstream.AccountLimits{MaxStore: maxStore}}}
	}
	tiered := func(tier string, maxStore int64) *jetstream.AccountInfo {
		return &jetstream.AccountInfo{Tiers: map[string]jetstream.Tier{
			tier: {Limits: jetstream.AccountLimits{MaxStore: maxStore}},
		}}
	}
	perStream := func(info *jetstream.AccountInfo, tier string, maxStreamBytes int64) *jetstream.AccountInfo {
		if tier == "" {
			info.Limits.StoreMaxStreamBytes = maxStreamBytes
			return info
		}
		t := info.Tiers[tier]
		t.Limits.StoreMaxStreamBytes = maxStreamBytes
		info.Tiers[tier] = t
		return info
	}
	tests := []struct {
		name     string
		info     *jetstream.AccountInfo
		replicas int
		want     int64
	}{
		{"unlimited account", flat(-1), 1, -1},
		{"no storage limit reported", flat(0), 1, -1},
		{"flat limit, one replica", flat(gib), 1, gib / 4 * 3},
		{"flat limit counts every replica", flat(gib), 3, gib / 4 * 3 / 3},
		{"tier limit already scales by replicas", tiered("R3", gib), 3, gib / 4 * 3},
		{"other tier falls back to the flat limit", tiered("R1", gib), 3, -1},
		{"unlimited tier", tiered("R3", -1), 3, -1},
		{"per-stream limit below the share", perStream(flat(gib), "", 100<<20), 1, 100 << 20},
		{"per-stream limit above the share", perStream(flat(gib), "", gib), 1, gib / 4 * 3},
		{"per-stream limit on an unlimited account", perStream(flat(-1), "", 100<<20), 1, 100 << 20},
		{"tier per-stream limit", perStream(tiered("R3", gib), "R3", 100<<20), 3, 100 << 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := logsMaxBytes(tt.info, tt.replicas); got != tt.want {
				t.Errorf("logsMaxBytes = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestLogsCapBytes(t *testing.T) {
	for _, tc := range []struct{ store, want int64 }{
		{1 << 30, 3 << 28},
		{100 << 20, 75 << 20},
		{0, -1},
		{-1, -1},
	} {
		if got := LogsCapBytes(tc.store); got != tc.want {
			t.Errorf("LogsCapBytes(%d) = %d, want %d", tc.store, got, tc.want)
		}
	}
}

// A broker whose log chunks go unacknowledged must still store task status:
// SQI_LOGS evicts its oldest chunks before the account's storage runs out.
func TestEmbedded_FullLogsStreamLeavesRoomForStatus(t *testing.T) {
	const maxStoreMB = 8
	b := startEmbedded(t, EmbeddedConfig{MaxStoreMB: maxStoreMB})
	c := newClient(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// A consumer that never acks keeps interest in every chunk, as a server
	// that has fallen behind or is down does.
	if _, err := c.js.CreateOrUpdateConsumer(ctx, StreamLogs, jetstream.ConsumerConfig{
		Durable: "held", AckPolicy: jetstream.AckExplicitPolicy,
	}); err != nil {
		t.Fatalf("create consumer: %v", err)
	}

	chunk := bytes.Repeat([]byte("x"), 64<<10)
	written := 0
	for i := 0; written < 2*maxStoreMB<<20; i++ {
		if _, err := c.js.Publish(ctx, TaskLogsSubject("w1", fmt.Sprintf("task-%d", i%8)), chunk); err != nil {
			t.Fatalf("log chunk %d (%d MiB written): %v", i, written>>20, err)
		}
		written += len(chunk)
	}

	if _, err := c.js.Publish(ctx, TaskStatusSubject("w1", "job-1"), []byte(`{}`)); err != nil {
		t.Fatalf("task status after the log stream filled: %v", err)
	}

	s, err := c.js.Stream(ctx, StreamLogs)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if limit := int64(maxStoreMB) << 20 / 4 * 3; int64(info.State.Bytes) > limit {
		t.Errorf("SQI_LOGS holds %d bytes, want at most %d (3/4 of the store)", info.State.Bytes, limit)
	}
}

// Once the server's durable has acknowledged a chunk, the stream lets it go.
func TestEmbedded_AckedLogChunksLeaveTheStream(t *testing.T) {
	b := startEmbedded(t, EmbeddedConfig{MaxStoreMB: 64})
	c := newClient(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cons, err := c.js.Consumer(ctx, StreamLogs, taskLogsConsumerName)
	if err != nil {
		t.Fatalf("the server's durable: %v", err)
	}
	const n = 20
	for i := range n {
		if _, err := c.js.Publish(ctx, TaskLogsSubject("w1", "task-1"), []byte(fmt.Sprintf("line %d", i))); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	batch, err := cons.Fetch(n, jetstream.FetchMaxWait(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for msg := range batch.Messages() {
		if err := msg.DoubleAck(ctx); err != nil {
			t.Fatalf("ack: %v", err)
		}
		got++
	}
	if got != n {
		t.Fatalf("fetched %d chunks, want %d", got, n)
	}

	s, err := c.js.Stream(ctx, StreamLogs)
	if err != nil {
		t.Fatal(err)
	}
	eventuallyNil(t, 5*time.Second, "SQI_LOGS empty after acks", func() error {
		info, err := s.Info(ctx)
		if err != nil {
			return err
		}
		if info.State.Msgs != 0 {
			return fmt.Errorf("SQI_LOGS holds %d messages", info.State.Msgs)
		}
		return nil
	})
}

// A stream provisioned by an earlier release keeps acked chunks for MaxAge;
// provisioning converts it in place, keeping the chunks it holds.
func TestEnsureStreams_ConvertsRetainedLogsStream(t *testing.T) {
	b := startEmbedded(t, EmbeddedConfig{MaxStoreMB: 64})
	c := newClient(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	old := jetstream.StreamConfig{}
	for _, def := range streamDefs(1) {
		if def.Name == StreamLogs {
			old = def
		}
	}
	old.Retention = jetstream.LimitsPolicy
	old.MaxBytes = -1
	if _, err := c.js.UpdateStream(ctx, old); err != nil {
		t.Fatalf("restore the earlier configuration: %v", err)
	}
	if _, err := c.js.CreateOrUpdateConsumer(ctx, StreamLogs, jetstream.ConsumerConfig{
		Durable: taskLogsConsumerName, AckPolicy: jetstream.AckExplicitPolicy,
	}); err != nil {
		t.Fatalf("create consumer: %v", err)
	}
	if _, err := c.js.Publish(ctx, TaskLogsSubject("w1", "task-1"), []byte("unread")); err != nil {
		t.Fatal(err)
	}

	if err := ensureStreams(ctx, c.js, 1); err != nil {
		t.Fatalf("ensureStreams: %v", err)
	}

	s, err := c.js.Stream(ctx, StreamLogs)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.Retention != jetstream.InterestPolicy {
		t.Errorf("retention = %v, want interest", info.Config.Retention)
	}
	if want := int64(64) << 20 / 4 * 3; info.Config.MaxBytes != want {
		t.Errorf("MaxBytes = %d, want %d", info.Config.MaxBytes, want)
	}
	if info.State.Msgs != 1 {
		t.Errorf("SQI_LOGS holds %d messages after conversion, want the 1 unread chunk", info.State.Msgs)
	}
}

// SQI_LOGS has the server's durable consumer from the moment it is
// provisioned, so a chunk published before the server starts consuming (or
// while it is down) is kept for it rather than dropped for want of interest.
func TestEmbedded_LogsStreamKeepsChunksBeforeTheServerConsumes(t *testing.T) {
	b := startEmbedded(t, EmbeddedConfig{MaxStoreMB: 64})
	c := newClient(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := c.js.Consumer(ctx, StreamLogs, taskLogsConsumerName); err != nil {
		t.Fatalf("durable %s after provisioning: %v", taskLogsConsumerName, err)
	}
	if _, err := c.js.Publish(ctx, TaskLogsSubject("w1", "task-1"), []byte("early")); err != nil {
		t.Fatal(err)
	}
	s, err := c.js.Stream(ctx, StreamLogs)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Errorf("SQI_LOGS holds %d messages, want the 1 chunk published before the server consumed", info.State.Msgs)
	}
}
