// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Worker REST handlers.
//
// Route summary:
//
//	GET /api/v1/workers — list workers with pagination + filters
//	GET /api/v1/workers/{id} — worker detail with capability and current-task
//	POST /api/v1/workers/{id}/disable — administratively pause a worker
//	POST /api/v1/workers/{id}/enable — re-enable a disabled worker
//	POST /api/v1/workers/{id}/retry-failed-tasks — retry the tasks a worker failed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// workerHandler handles all worker-related REST endpoints.
type workerHandler struct {
	store store.Store
	// notifier pushes a removed event when a worker is deleted so other
	// connected clients drop it live. May be nil (no push).
	notifier ws.Notifier
	// revoker revokes a deleted worker's broker credential, through the same
	// store-write-then-broker-disconnect path DELETE
	// /api/v1/workers/{id}/credential uses. internal/api depends only on
	// this interface, never on internal/bus or internal/server: the same
	// seam workerEnrollHandler uses for the same reason.
	revoker WorkerRevoker
	// waker wakes an enabled worker's parked lease requests. May be nil (no
	// scheduler wired): the worker is then leased work when its parked request
	// times out instead.
	waker workerWaker
	// memory is what each worker last reported its tasks hold. Nil when no
	// scheduler is wired; current tasks then carry no memory_bytes.
	memory taskMemoryReader
	// retrier retries the tasks a worker failed. Nil when no scheduler is
	// wired; the retry endpoint then answers 503.
	retrier workerRetrier
	// exprLimits is this server's openjd.expr_* configuration, normalized:
	// what a worker's advertised EXPR limits are judged against.
	exprLimits openjd.ExprLimits
	logger     *slog.Logger
}

// workerRetrier is the subset of [scheduler.Scheduler] the retry endpoint uses.
type workerRetrier interface {
	RetryWorkerFailures(ctx context.Context, workerID string, opts scheduler.WorkerRetryOptions) (scheduler.WorkerRetryResult, error)
}

// workerWaker is the subset of [scheduler.Scheduler] the worker handler uses:
// a disabled worker's lease requests are parked, and enabling it wakes them so
// it is leased work at once.
type workerWaker interface {
	WakeWorker(workerID string)
}

// newWorkerHandler returns a workerHandler wired to the given store. notifier
// and waker may be nil in tests that do not exercise WebSocket push or the
// scheduler. exprLimits is the server's openjd.expr_* configuration; the zero
// value means openjd's defaults.
func newWorkerHandler(
	st store.Store, notifier ws.Notifier, revoker WorkerRevoker, waker workerWaker, retrier workerRetrier,
	exprLimits openjd.ExprLimits, logger *slog.Logger,
) *workerHandler {
	return &workerHandler{
		store:      st,
		notifier:   notifier,
		revoker:    revoker,
		waker:      waker,
		retrier:    retrier,
		exprLimits: exprLimits.Normalized(),
		logger:     logger,
	}
}

// workerNotRemovableMsg is the 409 detail for a worker that is not removable,
// whether the pre-check or the guarded delete found it so.
const workerNotRemovableMsg = "worker is not removable: only an offline worker can be removed, " +
	"and only while it has no task assigned or running"

// ── Wire-format types ─────────────────────────────────────────────────────────

// gpuInfoResponse is the JSON representation of [store.GPUInfo].
type gpuInfoResponse struct {
	Vendor string `json:"vendor,omitempty"`
	Model  string `json:"model,omitempty"`
	VRAMMb int    `json:"vram_mb,omitempty"`
	Count  int    `json:"count,omitempty"`
}

// currentTaskResponse carries the minimal fields callers need to identify a
// task a worker is currently executing. One entry appears in
// workerDetailResponse.CurrentTasks for every task in [store.TaskStatusAssigned]
// or [store.TaskStatusRunning] state on the worker.
type currentTaskResponse struct {
	ID         string     `json:"id"`
	JobID      string     `json:"job_id"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	AssignedAt *time.Time `json:"assigned_at,omitempty"`
	// MemoryBytes is the memory the task holds now, as of the worker's last
	// heartbeat; omitted when the worker reported none.
	MemoryBytes *int64 `json:"memory_bytes,omitempty"`
}

// taskMemoryReader is the scheduler's record of running tasks' memory.
type taskMemoryReader interface {
	TaskMemory(workerID, taskID string) (bytes int64, ok bool)
}

// workerResponse is the JSON representation of a worker returned by the list
// endpoint.
type workerResponse struct {
	ID     string `json:"id"`
	FarmID string `json:"farm_id"`
	// QueueIDs are the queues the worker serves; [] means every queue in its
	// farm. Always present.
	QueueIDs        []string          `json:"queue_ids"`
	Name            string            `json:"name,omitempty"`
	Hostname        string            `json:"hostname"`
	IPAddress       string            `json:"ip_address,omitempty"`
	ComputeLocation string            `json:"compute_location,omitempty"`
	OS              string            `json:"os,omitempty"`
	OSVersion       string            `json:"os_version,omitempty"`
	Arch            string            `json:"arch,omitempty"`
	Version         string            `json:"version,omitempty"`
	CPUCount        int               `json:"cpu_count,omitempty"`
	RAMMb           int               `json:"ram_mb,omitempty"`
	ScratchGB       int               `json:"scratch_gb,omitempty"`
	GPU             gpuInfoResponse   `json:"gpu"`
	Tags            map[string]string `json:"tags,omitempty"`
	Status          string            `json:"status"`
	Removable       bool              `json:"removable"`
	// HealthReason is what the worker reports as wrong with itself, omitted
	// while it reports itself healthy. DisabledReason, DisabledAuto and
	// DisabledAt describe a disable: why, whether the server did it
	// (quarantine) rather than an operator, and when.
	HealthReason   string     `json:"health_reason,omitempty"`
	DisabledReason string     `json:"disabled_reason,omitempty"`
	DisabledAuto   bool       `json:"disabled_auto"`
	DisabledAt     *time.Time `json:"disabled_at,omitempty"`
	// PowerState is always present: awake for every worker no capacity
	// group has moved. The power and machine fields below follow the same
	// visibility as the rest of the response, as IPAddress does.
	PowerState      string     `json:"power_state"`
	PowerStateAt    *time.Time `json:"power_state_at,omitempty"`
	PowerReason     string     `json:"power_reason,omitempty"`
	CloudInstanceID string     `json:"cloud_instance_id,omitempty"`
	// HasWakeAddress is [store.Worker.HasWakeAddress]: whether a wake-on-LAN
	// packet can be addressed to the worker. The interfaces themselves are in
	// the detail only, so a list stays small.
	HasWakeAddress  bool       `json:"has_wake_address"`
	LastHeartbeatAt *time.Time `json:"last_heartbeat_at,omitempty"`
	// RegisteredAt is the worker's first registration; StartedAt is when its
	// current process started, left out when not recorded
	// ([store.Worker.StartedAt]).
	RegisteredAt time.Time  `json:"registered_at"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
	// ExprLimits are the EXPR limits the scheduler judges the worker by: what
	// it advertised, with the worker defaults for any it did not
	// ([openjd.WorkerExprCapsOrDefaults]). ExprLimitsReported is whether it
	// advertised any.
	ExprLimits         workerExprLimitsResponse `json:"expr_limits"`
	ExprLimitsReported bool                     `json:"expr_limits_reported"`
	// ExprWithheldReason is [openjd.WorkerExprShortfall] against this server's
	// limits: the reason the scheduler offers the worker no EXPR work, the
	// same text the unschedulable sweep writes on a task. Left out when the
	// worker can take EXPR work.
	ExprWithheldReason string `json:"expr_withheld_reason,omitempty"`
	// Extensions are the worker-enforced OpenJD extensions it advertised
	// ([store.Worker.Extensions]); a job declaring one it lacks is not offered
	// to it. Never null.
	Extensions []string `json:"extensions"`
}

// workerExprLimitsResponse is [store.WorkerExprLimits] on the wire, every
// field always present.
type workerExprLimitsResponse struct {
	OperationLimit          int64 `json:"operation_limit"`
	MemoryLimit             int64 `json:"memory_limit"`
	AssignmentPositions     int64 `json:"assignment_positions"`
	AssignmentRetainedBytes int64 `json:"assignment_retained_bytes"`
	LetRetainedBytes        int64 `json:"let_retained_bytes"`
}

// netInterfaceResponse is one network interface a worker reported: what a
// wake-on-LAN packet is addressed with. Addrs is an array, never null.
type netInterfaceResponse struct {
	Name  string   `json:"name"`
	MAC   string   `json:"mac"`
	Addrs []string `json:"addrs"`
}

// workerDetailResponse extends [workerResponse] with the active-task detail
// returned by GET /api/v1/workers/{id}. CurrentTasks is always present (an empty
// array when the worker has no active tasks).
type workerDetailResponse struct {
	workerResponse

	// Interfaces are the network interfaces the worker reported at
	// registration, never null.
	Interfaces   []netInterfaceResponse `json:"interfaces"`
	CurrentTasks []currentTaskResponse  `json:"current_tasks"`
	// ExcludedJobs are the jobs that have excluded this worker after its
	// repeated failures, always present. An entry whose ExcludedUntil has
	// passed is probing: the worker may take one task of the job to show it
	// is healthy again.
	ExcludedJobs []excludedJobResponse `json:"excluded_jobs"`
	// Reserved is what the worker's assigned and running tasks hold, whoever
	// owns their jobs; absent when it could not be read.
	Reserved *workerReservedResponse `json:"reserved,omitempty"`
}

// workerReservedResponse is what a worker's tasks hold of its cpu_count, ram_mb
// and GPU count, as the scheduler counts it: a task declaring no cores takes the
// whole machine, and one stating no memory or GPUs takes none.
type workerReservedResponse struct {
	CPUCount int `json:"cpu_count"`
	MemoryMB int `json:"memory_mb"`
	GPUCount int `json:"gpu_count"`
}

// excludedJobResponse is one job's exclusion of a worker. FirstFailedAt is
// when the worker's current run of failures at the job began, before the
// exclusion it earned.
type excludedJobResponse struct {
	JobID           string    `json:"job_id"`
	JobName         string    `json:"job_name"`
	Failures        int       `json:"failures"`
	ExcludedUntil   time.Time `json:"excluded_until"`
	FirstExcludedAt time.Time `json:"first_excluded_at"`
	FirstFailedAt   time.Time `json:"first_failed_at"`
}

// toWorkerDetailResponse converts wk into the detail wire type, with no
// current tasks yet. srv is as for [toWorkerResponse].
func toWorkerDetailResponse(wk store.Worker, srv openjd.ExprLimits) workerDetailResponse {
	return workerDetailResponse{
		workerResponse: toWorkerResponse(wk, srv),
		Interfaces:     toNetInterfaceResponses(wk.Interfaces),
		CurrentTasks:   []currentTaskResponse{},
		ExcludedJobs:   []excludedJobResponse{},
	}
}

// workerListResponse is the paginated result returned by GET /api/v1/workers.
type workerListResponse struct {
	Items  []workerResponse `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

// workerActionResponse is returned by the disable/enable endpoints.
type workerActionResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// ── GET /api/v1/workers ───────────────────────────────────────────────────────

// listWorkers returns a paginated, filtered list of workers.
//
// Query parameters:
//   - farm_id          — filter by farm
//   - queue_id         — only workers whose queue list contains this queue
//   - compute_location — filter by compute location
//   - status           — filter by worker status (online | offline | disabled)
//   - sort_by          — hostname | status | registered_at | last_heartbeat_at (default: hostname)
//   - sort_dir         — asc | desc (default: asc)
//   - limit            — page size, 1–1000 (default: 50)
//   - offset           — zero-based item offset (default: 0)
func (h *workerHandler) listWorkers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	pg := store.Pagination{
		Limit:  parseIntQuery(q.Get("limit"), store.DefaultLimit),
		Offset: parseIntQuery(q.Get("offset"), 0),
	}
	pg.Validate() //nolint:errcheck // Validate only clamps; never errors

	opts := store.ListWorkersOptions{
		FarmID:          q.Get("farm_id"),
		QueueID:         q.Get("queue_id"),
		ComputeLocation: q.Get("compute_location"),
		Status:          store.WorkerStatus(q.Get("status")),
		Search:          q.Get("search"),
		SortBy:          toWorkerSortField(q.Get("sort_by")),
		SortDir:         toSortDir(q.Get("sort_dir")),
		Pagination:      pg,
	}

	page, err := h.store.ListWorkers(ctx, opts)
	if err != nil {
		h.logger.ErrorContext(ctx, "workers: list failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to list workers")
		return
	}

	resp := workerListResponse{
		Items:  make([]workerResponse, len(page.Items)),
		Total:  page.Total,
		Limit:  page.Limit,
		Offset: page.Offset,
	}
	for i, wk := range page.Items {
		resp.Items[i] = toWorkerResponse(wk, h.exprLimits)
	}

	writeJSON(w, http.StatusOK, resp)
}

// ── GET /api/v1/workers/{id} ──────────────────────────────────────────────────

// getWorker returns a single worker by ID with its capabilities and the task
// it is currently executing (if any).
func (h *workerHandler) getWorker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	wk, err := h.store.GetWorker(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "worker not found")
			return
		}
		h.logger.ErrorContext(ctx, "workers: get failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve worker")
		return
	}

	resp := toWorkerDetailResponse(wk, h.exprLimits)

	// Attach active-task detail: every task in the assigned or running state that
	// points to this worker. A worker can execute several tasks at once (bounded
	// by its core count), so we return all of them ordered oldest-first.
	// ListTasks is reused here to avoid adding a Store method for a path that
	// only fires on the detail view.
	taskPage, err := h.store.ListTasks(ctx, store.ListTasksOptions{
		WorkerID: id,
		Statuses: []store.TaskStatus{
			store.TaskStatusAssigned,
			store.TaskStatusRunning,
		},
		SortBy:     store.TaskSortByCreatedAt,
		SortDir:    store.SortAsc,
		Pagination: store.Pagination{Limit: store.MaxLimit, Offset: 0},
	})
	if err != nil {
		h.logger.ErrorContext(ctx, "workers: list active tasks failed",
			slog.String("worker_id", id), slog.Any("error", err))
		// Non-fatal: return the worker without active tasks rather than 500.
	} else {
		resp.CurrentTasks = h.visibleCurrentTasks(ctx, taskPage.Items)
	}

	resp.ExcludedJobs = h.excludedJobs(ctx, id)

	if c, err := h.store.GetWorkerCommitment(ctx, id); err != nil {
		h.logger.ErrorContext(ctx, "workers: read commitment failed",
			slog.String("worker_id", id), slog.Any("error", err))
		// Non-fatal, as the active tasks above.
	} else {
		held := c.Held(wk.CPUCount)
		resp.Reserved = &workerReservedResponse{CPUCount: held.Cores, MemoryMB: held.MemoryMB, GPUCount: held.GPUs}
	}

	writeJSON(w, http.StatusOK, resp)
}

// visibleCurrentTasks converts tasks to currentTaskResponse, dropping any
// task whose parent job the caller does not own when the caller is
// owner-scoped (lacks jobs.read.all). A worker runs few concurrent tasks at
// once, so the per-job owner lookups here (deduped by job id) are cheap; an
// unscoped caller (including the auth-off anonymous superuser) pays no extra
// lookups at all and sees every task.
func (h *workerHandler) visibleCurrentTasks(ctx context.Context, tasks []store.Task) []currentTaskResponse {
	owner, scoped := scopeFilter(ctx)

	out := make([]currentTaskResponse, 0, len(tasks))
	jobOwners := make(map[string]string, len(tasks))
	for _, t := range tasks {
		if scoped {
			jobOwner, ok := jobOwners[t.JobID]
			if !ok {
				job, err := h.store.GetJob(ctx, t.JobID)
				if err != nil {
					// Job vanished or failed to load: fail closed and omit
					// the task rather than risk leaking another owner's data.
					h.logger.WarnContext(ctx, "workers: current-task owner lookup failed",
						slog.String("job_id", t.JobID), slog.Any("error", err))
					jobOwners[t.JobID] = ""
					continue
				}
				jobOwner = job.Owner
				jobOwners[t.JobID] = jobOwner
			}
			if !ownerMatches(jobOwner, owner) {
				continue
			}
		}
		cur := currentTaskResponse{
			ID:         t.ID,
			JobID:      t.JobID,
			Name:       t.Name,
			Status:     string(t.Status),
			AssignedAt: t.AssignedAt,
		}
		if h.memory != nil {
			if n, ok := h.memory.TaskMemory(t.AssignedWorkerID, t.ID); ok {
				cur.MemoryBytes = &n
			}
		}
		out = append(out, cur)
	}
	return out
}

// ── POST /api/v1/workers/{id}/disable ────────────────────────────────────────

// maxDisableReasonLen bounds the reason an operator gives for a disable, in
// bytes.
const maxDisableReasonLen = store.MaxReasonBytes

// maxDisableBodyBytes bounds the disable request body read: a reason at the
// bound written entirely as six-byte \u escapes, the longest a byte of it can
// take, plus room for the object and its whitespace.
const maxDisableBodyBytes = 6*maxDisableReasonLen + 1024

// decodeDisableReason reads the optional {"reason": string} body of a disable.
// An empty body is no reason. problem is a 400 detail, or "".
func decodeDisableReason(r *http.Request) (reason, problem string) {
	var req struct {
		Reason string `json:"reason"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxDisableBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return "", ""
		}
		return "", "invalid JSON body"
	}
	if len(req.Reason) > maxDisableReasonLen {
		return "", "reason is too long"
	}
	return req.Reason, ""
}

// disableWorker administratively pauses a worker so it receives no new task
// assignments. The body may carry {"reason": string}, shown with the worker. A
// worker that is already disabled is accepted idempotently. The
// response carries the worker's effective status, disabled.
func (h *workerHandler) disableWorker(w http.ResponseWriter, r *http.Request) {
	h.setWorkerDisabled(w, r, true)
}

// ── POST /api/v1/workers/{id}/enable ─────────────────────────────────────────

// enableWorker re-enables a disabled worker. A worker that is not disabled is
// accepted idempotently. The response carries the worker's effective status,
// which is its liveness: online, or offline for a machine that has gone away,
// which stays offline until it registers again.
func (h *workerHandler) enableWorker(w http.ResponseWriter, r *http.Request) {
	h.setWorkerDisabled(w, r, false)
}

// setWorkerDisabled is the shared implementation for disable and enable: it
// sets or clears the worker's disabled flag, never its liveness, and returns
// the effective status the write left. An enable also wakes the worker's
// parked lease requests, so it is leased work without waiting out their hold.
func (h *workerHandler) setWorkerDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	var reason string
	if disabled {
		var problem string
		if reason, problem = decodeDisableReason(r); problem != "" {
			writeProblem(w, r, http.StatusBadRequest, problem)
			return
		}
	}

	wk, err := h.store.SetWorkerDisabled(ctx, id, disabled, reason)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "worker not found")
			return
		}
		h.logger.ErrorContext(ctx, "workers: status update failed",
			slog.String("id", id),
			slog.Bool("disabled", disabled),
			slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to update worker status")
		return
	}
	if !disabled && h.waker != nil {
		h.waker.WakeWorker(id)
	}

	writeJSON(w, http.StatusOK, workerActionResponse{
		ID:     id,
		Status: string(wk.EffectiveStatus()),
	})
}

// ── DELETE /api/v1/workers/{id} ──────────────────────────────────────────────

// removeWorker hard-deletes a worker record. Only removable workers are
// accepted: offline workers, disabled or not ([store.Worker.Removable]), and
// only while the worker has no task assigned or running. Online
// workers, disabled or not, and any worker that still holds a task, return 409
// Conflict. A disabled worker that is still online is a paused machine, and
// removing it would only let it re-register, so it is refused. Offline workers
// already had their in-flight tasks reclaimed when they went offline, so no
// reclaim is needed here.
//
// Revokes the worker's broker credential, if it has one, through the
// injected [WorkerRevoker] (the same path DELETE
// /api/v1/workers/{id}/credential uses) before deleting the worker row.
// Without this, decommissioning a machine from the farm would leave it able
// to connect to the broker, lease work and execute job code: WorkersManage
// (which this route requires) does not imply WorkersEnroll, so an operator
// who can delete a worker is not otherwise able to revoke what it can still
// do.
//
// Revoke-then-delete, not the reverse: removability was already decided
// above via GetWorker + Removable, so in the common case the delete cannot be
// refused. The pre-check cannot see tasks, though: an offline worker that
// still holds a task (one leased to it after the offline transition reclaimed
// the rest) passes it, has its credential revoked, and only then is refused by
// the guarded delete's in-flight check, so revoking first can waste a
// revocation on a delete that is then rejected. A revoke failure means
// nothing happened: the worker row is intact and the 500 is retryable.
// Deleting first would let a failure of the revoke's own store write (as
// distinct from a broker.Revoke failure, a documented, recoverable degraded
// mode) leave the worker row gone, the credential never revoked, and nothing
// left to reap it: the caller who holds WorkersManage without WorkersEnroll
// has no other way to revoke it, and would be told 204 while the machine kept
// live broker access. A delete failure after a successful revoke leaves
// access cut and the row present, which is the safe direction, and a retried
// removeWorker re-invokes RevokeWorker, which is a no-op the second time via
// ErrNotFound.
//
// The delete is [store.WorkerStore.DeleteWorkerIfRemovable], which applies
// the same removability rule inside its own write, so a worker that came
// back between the GetWorker above and the delete is never removed on a
// stale read. A worker that comes back between the revoke and the guarded
// delete keeps its row and gets a 409, with its credential already revoked:
// the safe direction, accepted rather than closed.
func (h *workerHandler) removeWorker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	wk, err := h.store.GetWorker(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "worker not found")
			return
		}
		h.logger.ErrorContext(ctx, "workers: get for remove failed",
			slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve worker")
		return
	}

	if !wk.Removable() {
		writeProblem(w, r, http.StatusConflict, workerNotRemovableMsg)
		return
	}

	// store.ErrNotFound covers both "never enrolled" (the normal shape with
	// broker auth off) and "already revoked", neither of which is an error
	// here. Any other error means the credential is not known to be
	// revoked; see the doc comment above for why this must block the
	// delete rather than only being logged.
	if err := h.revoker.RevokeWorker(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		h.logger.ErrorContext(ctx, "workers: revoke credential before delete failed",
			slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to remove worker")
		return
	}

	if err := h.store.DeleteWorkerIfRemovable(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "worker not found")
			return
		}
		if errors.Is(err, store.ErrConflict) {
			// The worker became non-removable after the pre-check above, or
			// still has a task assigned or running, which only the guarded
			// delete checks.
			writeProblem(w, r, http.StatusConflict, workerNotRemovableMsg)
			return
		}
		h.logger.ErrorContext(ctx, "workers: delete failed",
			slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to remove worker")
		return
	}

	if h.notifier != nil {
		h.notifier.NotifyWorker(ws.WorkerEvent{
			WorkerID: wk.ID,
			Name:     wk.Name,
			Hostname: wk.Hostname,
			FarmID:   wk.FarmID,
			Status:   ws.WorkerStatusRemoved,
		})
	}

	w.WriteHeader(http.StatusNoContent)
}

// ── Conversion helpers ────────────────────────────────────────────────────────

// toWorkerResponse converts a [store.Worker] into the API wire type. Status is
// the worker's effective status ([store.Worker.EffectiveStatus]), so a
// disabled worker reads "disabled" whatever its liveness, and Removable is the
// server-authoritative [store.Worker.Removable]. PowerState is
// [store.Worker.EffectivePowerState]. srv is this server's openjd.expr_*
// limits, already normalized, which the worker's EXPR limits are judged
// against.
func toWorkerResponse(wk store.Worker, srv openjd.ExprLimits) workerResponse {
	queues := wk.QueueIDs
	if queues == nil {
		queues = []string{}
	}
	extensions := wk.Extensions
	if extensions == nil {
		extensions = []string{}
	}
	limits := openjd.WorkerExprCapsOrDefaults(wk.ExprLimits)
	return workerResponse{
		ID:              wk.ID,
		FarmID:          wk.FarmID,
		QueueIDs:        queues,
		Name:            wk.Name,
		Hostname:        wk.Hostname,
		IPAddress:       wk.IPAddress,
		ComputeLocation: wk.ComputeLocation,
		OS:              wk.OS,
		OSVersion:       wk.OSVersion,
		Arch:            wk.Arch,
		Version:         wk.Version,
		CPUCount:        wk.CPUCount,
		RAMMb:           wk.RAMMb,
		ScratchGB:       wk.ScratchGB,
		GPU: gpuInfoResponse{
			Vendor: wk.GPUInfo.Vendor,
			Model:  wk.GPUInfo.Model,
			VRAMMb: wk.GPUInfo.VRAMMb,
			Count:  wk.GPUInfo.Count,
		},
		Tags:            wk.Tags,
		Status:          string(wk.EffectiveStatus()),
		Removable:       wk.Removable(),
		HealthReason:    wk.HealthReason,
		DisabledReason:  wk.DisabledReason,
		DisabledAuto:    wk.DisabledAuto,
		DisabledAt:      wk.DisabledAt,
		PowerState:      string(wk.EffectivePowerState()),
		PowerStateAt:    wk.PowerStateAt,
		PowerReason:     wk.PowerReason,
		CloudInstanceID: wk.CloudInstanceID,
		HasWakeAddress:  wk.HasWakeAddress(),
		LastHeartbeatAt: wk.LastHeartbeatAt,
		RegisteredAt:    wk.RegisteredAt,
		StartedAt:       wk.StartedAt,
		UpdatedAt:       wk.UpdatedAt,
		ExprLimits: workerExprLimitsResponse{
			OperationLimit:          limits.OperationLimit,
			MemoryLimit:             limits.MemoryLimit,
			AssignmentPositions:     limits.AssignmentPositions,
			AssignmentRetainedBytes: limits.AssignmentRetainedBytes,
			LetRetainedBytes:        limits.LetRetainedBytes,
		},
		ExprLimitsReported: wk.ExprLimits.Advertised(),
		ExprWithheldReason: openjd.WorkerExprShortfall(wk.ExprLimits, srv),
		Extensions:         extensions,
	}
}

// toNetInterfaceResponses converts a worker's interfaces, an empty addrs
// list as [] rather than null.
func toNetInterfaceResponses(ifs []store.NetInterface) []netInterfaceResponse {
	out := make([]netInterfaceResponse, len(ifs))
	for i, nic := range ifs {
		addrs := nic.Addrs
		if addrs == nil {
			addrs = []string{}
		}
		out[i] = netInterfaceResponse{Name: nic.Name, MAC: nic.MAC, Addrs: addrs}
	}
	return out
}

// ── Sort helpers ──────────────────────────────────────────────────────────────

// toWorkerSortField maps a query-parameter string to a [store.WorkerSortField].
// Unknown values fall back to WorkerSortByHostname.
func toWorkerSortField(s string) store.WorkerSortField {
	switch s {
	case "status":
		return store.WorkerSortByStatus
	case "registered_at":
		return store.WorkerSortByRegisteredAt
	case "last_heartbeat_at":
		return store.WorkerSortByLastHeartbeatAt
	default:
		return store.WorkerSortByHostname
	}
}

// ── POST /api/v1/workers/{id}/retry-failed-tasks ─────────────────────────────

const workerRetryBodyLimit = 4 << 10

// workerRetryRequest is the body of POST /api/v1/workers/{id}/retry-failed-tasks.
type workerRetryRequest struct {
	Since  string `json:"since"`
	DryRun bool   `json:"dry_run"`
}

// skippedJobResponse names a job the retry left alone and why.
type skippedJobResponse struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// workerRetryResponse is the result of a retry, or of a dry run.
type workerRetryResponse struct {
	Tasks       int                  `json:"tasks"`
	Jobs        int                  `json:"jobs"`
	ResumedJobs int                  `json:"resumed_jobs"`
	SkippedJobs []skippedJobResponse `json:"skipped_jobs"`
	// FailedJobs are the jobs whose retry or resume hit an error. Tasks such a
	// job's retry had already revived are counted in Tasks; a repeat call
	// retries the tasks still failed. Revived tasks left waiting by the error
	// are released at the next server start.
	FailedJobs []string `json:"failed_jobs"`
}

// decodeWorkerRetryRequest reads and validates the body. problem is a 400
// detail, or "".
func decodeWorkerRetryRequest(r *http.Request) (since time.Time, dryRun bool, problem string) {
	var req workerRetryRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, workerRetryBodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return time.Time{}, false, "invalid JSON body"
	}
	since, err := time.Parse(time.RFC3339, req.Since)
	if err != nil || since.IsZero() {
		return time.Time{}, false, "since is required (RFC 3339)"
	}
	if since.After(time.Now()) {
		return time.Time{}, false, "since must not be in the future"
	}
	return since, req.DryRun, ""
}

// retryFailedTasks retries every task the worker failed since the given time
// and resumes the jobs that failures on this worker parked. Jobs the caller
// cannot access are skipped, never failed. A job whose retry errors is listed
// in failed_jobs of a 200; only a failure before any job is touched is a 500.
func (h *workerHandler) retryFailedTasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if h.retrier == nil {
		writeSchedulerUnavailable(w, r)
		return
	}
	since, dryRun, problem := decodeWorkerRetryRequest(r)
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}
	id := chi.URLParam(r, "id")

	caller := "anonymous"
	if p, ok := auth.FromContext(ctx); ok && p.Username != "" {
		caller = p.Username
	}
	opts := scheduler.WorkerRetryOptions{Since: since, DryRun: dryRun, Caller: caller, Allow: jobWriteFilter(ctx)}

	// A real run finishes even if the client leaves: stopping partway would
	// leave some jobs retried and the caller unable to tell which.
	runCtx := ctx
	if !dryRun {
		runCtx = context.WithoutCancel(ctx)
	}
	res, err := h.retrier.RetryWorkerFailures(runCtx, id, opts)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "worker not found")
			return
		}
		h.logger.ErrorContext(ctx, "workers: retry of failed tasks failed",
			slog.String("id", id),
			slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retry the worker's tasks")
		return
	}

	out := workerRetryResponse{
		Tasks: res.Tasks, Jobs: res.Jobs, ResumedJobs: res.ResumedJobs,
		SkippedJobs: make([]skippedJobResponse, 0, len(res.Skipped)),
		FailedJobs:  append(make([]string, 0, len(res.FailedJobs)), res.FailedJobs...),
	}
	for _, sk := range res.Skipped {
		out.SkippedJobs = append(out.SkippedJobs, skippedJobResponse{ID: sk.ID, Reason: sk.Reason})
	}
	writeJSON(w, http.StatusOK, out)
}
