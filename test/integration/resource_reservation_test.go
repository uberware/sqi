// SPDX-License-Identifier: AGPL-3.0-or-later

package integration

// resource_reservation_test.go — checks, through a real server and a template
// submitted over the API, that tasks which do not fit a worker together run one
// after the other. The worker is a mock so its memory and GPUs are the same on
// every machine.

import (
	"net/http"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// reservedWire is a worker detail's "reserved" object.
type reservedWire struct {
	CPUCount int `json:"cpu_count"`
	MemoryMB int `json:"memory_mb"`
	GPUCount int `json:"gpu_count"`
}

// TestResourceReservation_TasksThatDoNotFitWait submits two tasks that each
// need most of one resource of a worker with cores to spare. The first is
// leased alone, the second only once the first has finished. Each task declares
// one core: with none it would take every core, and the second would wait
// whatever its memory and GPUs.
func TestResourceReservation_TasksThatDoNotFitWait(t *testing.T) {
	for _, tc := range []struct {
		name, amount, minimum string
		want                  reservedWire
	}{
		{"memory", "amount.worker.memory", "5000", reservedWire{CPUCount: 1, MemoryMB: 5000}},
		{"gpus", "amount.worker.gpu", "2", reservedWire{CPUCount: 1, GPUCount: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := startServer(t)
			farmID, queueID := seedFarmAndQueue(t, ts)
			w := newMockWorker(t, "nats://"+ts.NATSAddr, "reserving-worker", farmID, queueID)
			w.registerWith(func(m *protocol.RegisterMsg) {
				m.CPUCount, m.RAMMb, m.GPUInfo = 8, 8192, protocol.GPUInfo{Count: 3}
			})
			w.startHeartbeat(5 * time.Second)
			waitForOnlineWorkers(t, ts, farmID, 1)

			jobID := submitJobCustomYAML(t, ts, farmID, queueID, `specificationVersion: "jobtemplate-2023-09"
name: Resource Reservation Integration Test
steps:
  - name: Run
    parameterSpace:
      taskParameterDefinitions:
        - { name: N, type: INT, range: "1-2" }
    hostRequirements:
      amounts:
        - { name: amount.worker.vcpu, min: 1 }
        - { name: `+tc.amount+`, min: `+tc.minimum+` }
    script:
      actions:
        onRun: { command: render }
`)

			first := w.pullAssignments(20 * time.Second)
			if len(first) != 1 {
				t.Fatalf("first lease = %d tasks, want 1: both together need more than the worker has", len(first))
			}
			w.publishStatus(first[0], "running", nil)

			second := make(chan []protocol.AssignMsg, 1)
			go func() { second <- w.pullAssignments(60 * time.Second) }()
			select {
			case got := <-second:
				t.Fatalf("leased %d more tasks while the first held its reservation", len(got))
			case <-time.After(2 * time.Second):
			}
			var detail struct {
				Reserved reservedWire `json:"reserved"`
			}
			mustDoJSON(t, http.MethodGet, apiURL(ts, "/api/v1/workers/"+w.id), nil, "", http.StatusOK, &detail)
			if detail.Reserved != tc.want {
				t.Errorf("reserved = %+v, want %+v", detail.Reserved, tc.want)
			}

			exit := 0
			w.publishStatus(first[0], "succeeded", &exit)
			var got []protocol.AssignMsg
			select {
			case got = <-second:
			case <-time.After(60 * time.Second):
				t.Fatal("no second lease within 60s of the first task finishing")
			}
			if len(got) != 1 || got[0].TaskID == first[0].TaskID {
				t.Fatalf("second lease = %+v, want the other task alone", got)
			}
			w.publishStatus(got[0], "running", nil)
			w.publishStatus(got[0], "succeeded", &exit)
			if s := pollJobStatus(t, ts, jobID, []string{"completed", "failed", "canceled"}, 30*time.Second); s != "completed" {
				t.Errorf("job = %q, want completed", s)
			}
		})
	}
}
