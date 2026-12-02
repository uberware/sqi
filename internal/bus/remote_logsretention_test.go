// SPDX-License-Identifier: AGPL-3.0-or-later

package bus_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/bus/bustest"
)

// An external farm upgraded from a release whose SQI_LOGS kept every chunk
// for its MaxAge, with the server's durable lost on the way: restarting with
// three replicas converts the stream to interest retention in place, caps it
// at a replica's share of three quarters of the account's flat storage limit,
// keeps the chunk the server has not read, and leaves room for task status
// once the stream is full.
func TestRemote_ConvertsLogsStreamOnAStorageLimitedAccount(t *testing.T) {
	t.Parallel()
	const maxStore = int64(64) << 20
	c := bustest.StartCluster(t, 3, bustest.Options{MaxStore: maxStore})
	logger, _ := bufLogger()
	first := bus.NewRemote(remoteConfig(c, bus.DefaultAccount, 1), logger)
	if err := first.Start(t.Context()); err != nil {
		t.Fatalf("Start with 1 replica: %v", err)
	}
	first.Shutdown()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	js := dataJS(t, c)
	old := streamInfo(t, js, bus.StreamLogs).Config
	old.Retention = jetstream.LimitsPolicy
	old.MaxBytes = -1
	if _, err := js.UpdateStream(ctx, old); err != nil {
		t.Fatalf("restore the earlier configuration: %v", err)
	}
	if err := js.DeleteConsumer(ctx, bus.StreamLogs, "sqi-task-logs-srv"); err != nil {
		t.Fatalf("delete the server's durable: %v", err)
	}
	if _, err := js.Publish(ctx, bus.TaskLogsSubject("w1", "task-1"), []byte("unread")); err != nil {
		t.Fatalf("publish: %v", err)
	}

	startRemote(t, remoteConfig(c, bus.DefaultAccount, 3), logger)

	info := streamInfo(t, js, bus.StreamLogs)
	if info.Config.Retention != jetstream.InterestPolicy {
		t.Errorf("retention = %v, want interest", info.Config.Retention)
	}
	if info.Config.Replicas != 3 {
		t.Errorf("replicas = %d, want 3", info.Config.Replicas)
	}
	capBytes := maxStore / 4 * 3 / 3
	if info.Config.MaxBytes != capBytes {
		t.Errorf("MaxBytes = %d, want %d (3/4 of the flat limit, a third per replica)", info.Config.MaxBytes, capBytes)
	}
	if info.State.Msgs != 1 {
		t.Errorf("SQI_LOGS holds %d messages after the upgrade, want the 1 unread chunk", info.State.Msgs)
	}

	chunk := bytes.Repeat([]byte("x"), 64<<10)
	for i, written := 0, int64(0); written < 2*capBytes; i++ {
		if _, err := js.Publish(ctx, bus.TaskLogsSubject("w1", fmt.Sprintf("task-%d", i%8)), chunk); err != nil {
			t.Fatalf("log chunk %d (%d MiB written): %v", i, written>>20, err)
		}
		written += int64(len(chunk))
	}
	if _, err := js.Publish(ctx, bus.TaskStatusSubject("w1", "job-1"), []byte(`{}`)); err != nil {
		t.Fatalf("task status after the log stream filled: %v", err)
	}
	if got := streamInfo(t, js, bus.StreamLogs).State.Bytes; int64(got) > capBytes {
		t.Errorf("SQI_LOGS holds %d bytes, want at most %d", got, capBytes)
	}
}

// An account with no storage limit, the layout `sqi-server nats external
// init` writes, still gets a cap on SQI_LOGS: only the nodes' own stores
// bound the account, and SQI_LOGS filling one would refuse every stream.
func TestRemote_CapsLogsStreamOnAnUnlimitedAccount(t *testing.T) {
	t.Parallel()
	c := bustest.StartCluster(t, 3, bustest.Options{})
	logger, _ := bufLogger()
	startRemote(t, remoteConfig(c, bus.DefaultAccount, 3), logger)

	info := streamInfo(t, dataJS(t, c), bus.StreamLogs)
	if info.Config.MaxBytes != bus.LogsUnlimitedAccountCapBytes {
		t.Errorf("MaxBytes = %d, want %d", info.Config.MaxBytes, bus.LogsUnlimitedAccountCapBytes)
	}
	if info.Config.Retention != jetstream.InterestPolicy {
		t.Errorf("retention = %v, want interest", info.Config.Retention)
	}
}
