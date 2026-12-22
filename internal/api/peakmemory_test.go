// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

const peakBytes = int64(3) << 30 // 3 GiB: past 2^31, so an int32 anywhere would show

func getPeakJSON(t *testing.T, r http.Handler, path string, out any) {
	t.Helper()
	rr := serveJSON(t, r, http.MethodGet, path, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", path, rr.Code, rr.Body)
	}
	if err := json.Unmarshal(rr.Body.Bytes(), out); err != nil {
		t.Fatalf("GET %s: decode: %v", path, err)
	}
}

func seedPeak(t *testing.T, st *fake.Store) (store.Job, store.Task) {
	t.Helper()
	job, tk, a := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})
	if ok, err := st.RecordAttemptPeakMemory(t.Context(), a.ID, tk.ID, peakBytes); err != nil || !ok {
		t.Fatalf("RecordAttemptPeakMemory = (%v, %v)", ok, err)
	}
	return job, tk
}

func TestPeakMemory_OnAttemptsTaskAndJob(t *testing.T) {
	st := fake.New()
	job, tk := seedPeak(t, st)
	want := float64(peakBytes)

	var attempts struct {
		Items []map[string]any `json:"items"`
	}
	getPeakJSON(t, newTaskRouter(st), "/api/v1/tasks/"+tk.ID+"/attempts", &attempts)
	if len(attempts.Items) != 1 || attempts.Items[0]["peak_memory_bytes"] != want {
		t.Errorf("attempts = %v, want peak_memory_bytes %v", attempts.Items, want)
	}

	var task map[string]any
	getPeakJSON(t, newTaskRouter(st), "/api/v1/tasks/"+tk.ID, &task)
	if task["peak_memory_bytes"] != want {
		t.Errorf("task peak_memory_bytes = %v, want %v", task["peak_memory_bytes"], want)
	}

	var tasks struct {
		Items []map[string]any `json:"items"`
	}
	getPeakJSON(t, newTaskRouter(st), "/api/v1/jobs/"+job.ID+"/tasks", &tasks)
	if len(tasks.Items) != 1 || tasks.Items[0]["peak_memory_bytes"] != want {
		t.Errorf("job tasks = %v, want peak_memory_bytes %v", tasks.Items, want)
	}

	var j map[string]any
	getPeakJSON(t, newJobRouter(st, &fakeScheduler{}), "/api/v1/jobs/"+job.ID, &j)
	if j["peak_memory_bytes"] != want || j["peak_memory_task_id"] != tk.ID {
		t.Errorf("job peak = (%v, %v), want (%v, %s)", j["peak_memory_bytes"], j["peak_memory_task_id"], want, tk.ID)
	}
}

func TestPeakMemory_AbsentWhenUnmeasured(t *testing.T) {
	st := fake.New()
	job, tk, _ := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})

	var attempts struct {
		Items []map[string]any `json:"items"`
	}
	getPeakJSON(t, newTaskRouter(st), "/api/v1/tasks/"+tk.ID+"/attempts", &attempts)
	var task, j map[string]any
	getPeakJSON(t, newTaskRouter(st), "/api/v1/tasks/"+tk.ID, &task)
	getPeakJSON(t, newJobRouter(st, &fakeScheduler{}), "/api/v1/jobs/"+job.ID, &j)
	for what, m := range map[string]map[string]any{"attempt": attempts.Items[0], "task": task, "job": j} {
		for _, k := range []string{"peak_memory_bytes", "peak_memory_task_id"} {
			if v, ok := m[k]; ok {
				t.Errorf("%s has %s = %v, want it absent", what, k, v)
			}
		}
	}
}
