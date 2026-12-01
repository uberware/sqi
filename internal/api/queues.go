// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Queue REST handlers.
//
// Route summary:
//
//	POST   /api/v1/queues      — create a queue
//	GET    /api/v1/queues      — list queues with pagination + filters
//	GET    /api/v1/queues/{id} — get queue by ID
//	PUT    /api/v1/queues/{id} — replace mutable fields
//	DELETE /api/v1/queues/{id} — delete queue
//	POST   /api/v1/queues/{id}/pause  — stop leasing the queue's work
//	POST   /api/v1/queues/{id}/resume — lease the queue's work again

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/auth/policy"
	"github.com/uberware/sqi/internal/eta"
	"github.com/uberware/sqi/internal/store"
)

// queueHandler handles all queue-related REST endpoints.
type queueHandler struct {
	store  store.Store
	waker  queueWaker
	logger *slog.Logger
}

// queueWaker is the subset of [scheduler.Scheduler] the queue handler uses.
type queueWaker interface {
	// WakeQueue wakes the lease requests parked on queueID, so a resumed queue
	// is leased its work without waiting out their hold.
	WakeQueue(queueID string)
}

// newQueueHandler returns a queueHandler wired to the given store. waker may be
// nil, when no scheduler is wired.
func newQueueHandler(st store.Store, waker queueWaker, logger *slog.Logger) *queueHandler {
	return &queueHandler{store: st, waker: waker, logger: logger}
}

// ── Wire-format types ─────────────────────────────────────────────────────────

// queueResponse is the JSON representation of a queue.
type queueResponse struct {
	ID                 string    `json:"id"`
	FarmID             string    `json:"farm_id"`
	Name               string    `json:"name"`
	Description        string    `json:"description,omitempty"`
	Priority           int       `json:"priority"`
	MaxConcurrentTasks int       `json:"max_concurrent_tasks"`
	Paused             bool      `json:"paused"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	// MaxAttempts, RetryDelaySeconds, and FailureLimit are the configured
	// queue-level retry-policy overrides. Nil means inherit (farm -> server
	// default).
	MaxAttempts                  *int `json:"max_attempts,omitempty"`
	RetryDelaySeconds            *int `json:"retry_delay_seconds,omitempty"`
	FailureLimit                 *int `json:"failure_limit,omitempty"`
	WorkerFailureLimit           *int `json:"worker_failure_limit,omitempty"`
	WorkerFailureCooldownSeconds *int `json:"worker_failure_cooldown_seconds,omitempty"`
	// StallTimeoutSeconds is how long, in seconds, a running task may use no
	// CPU time and write no output before it counts as stalled. Nil means
	// inherit; 0 means off.
	StallTimeoutSeconds *int `json:"stall_timeout_seconds,omitempty"`
	// RunAsUser and RunAsGroup are the OS identity tasks in this queue execute
	// as. Nil RunAsUser means no isolation: tasks run as the worker's own
	// user. Setting either requires the isolation.manage permission.
	RunAsUser  *string `json:"run_as_user,omitempty"`
	RunAsGroup *string `json:"run_as_group,omitempty"`
}

// queueTimingResponse is a queue's remaining work, as on [eta.Queue]. It is
// embedded by pointer in [queueItemResponse]: nil, so all five keys are absent,
// when the timing read failed.
type queueTimingResponse struct {
	UnfinishedJobs       int       `json:"unfinished_jobs"`
	WorkRemainingSeconds int64     `json:"work_remaining_seconds"`
	JobsWithoutEstimate  int       `json:"jobs_without_estimate"`
	RunningTasks         int       `json:"running_tasks"`
	AsOf                 time.Time `json:"as_of"`
}

// queueItemResponse is a queue as listed or fetched: the queue plus its
// remaining work. Create and update return a bare [queueResponse].
type queueItemResponse struct {
	queueResponse
	*queueTimingResponse
}

// includeTiming is the `include` token that adds the remaining-work fields to
// a queue or job-list read.
const includeTiming = "timing"

// parseInclude reads the `include` query parameter (comma-separated,
// repeatable) and reports whether timing was asked for. Empty tokens are
// ignored; an unknown token is returned as a problem message.
func parseInclude(r *http.Request) (timing bool, problem string) {
	for _, v := range r.URL.Query()["include"] {
		for tok := range strings.SplitSeq(v, ",") {
			switch tok = strings.TrimSpace(tok); tok {
			case "":
			case includeTiming:
				timing = true
			default:
				return false, fmt.Sprintf("invalid include %q: allowed values are %q", tok, includeTiming)
			}
		}
	}
	return timing, ""
}

// queueTimings reports the remaining work of each given queue from one read of
// every non-terminal job in them. A queue with no such job gets zeros. A
// failure is logged and returns nil, so no queue carries timing.
func (h *queueHandler) queueTimings(ctx context.Context, queueIDs []string) map[string]*queueTimingResponse {
	if len(queueIDs) == 0 {
		return nil
	}
	jobs, err := h.store.QueueJobTimings(ctx, queueIDs)
	if err != nil {
		h.logger.WarnContext(ctx, "queues: timing read failed", slog.Any("error", err))
		return nil
	}
	now := time.Now().UTC()
	totals := eta.Queues(jobs, now)
	out := make(map[string]*queueTimingResponse, len(queueIDs))
	for _, id := range queueIDs {
		q := totals[id]
		out[id] = &queueTimingResponse{
			UnfinishedJobs:       q.UnfinishedJobs,
			WorkRemainingSeconds: q.WorkRemainingSeconds,
			JobsWithoutEstimate:  q.JobsWithoutEstimate,
			RunningTasks:         q.RunningTasks,
			AsOf:                 now,
		}
	}
	return out
}

// createQueueRequest is the body accepted by POST /api/v1/queues.
type createQueueRequest struct {
	FarmID             string `json:"farm_id"`
	Name               string `json:"name"`
	Description        string `json:"description"`
	Priority           int    `json:"priority"`
	MaxConcurrentTasks int    `json:"max_concurrent_tasks"`
	Paused             bool   `json:"paused"`
	// MaxAttempts, RetryDelaySeconds, and FailureLimit set the queue's retry
	// policy overrides. Nil means inherit.
	MaxAttempts                  *int `json:"max_attempts,omitempty"`
	RetryDelaySeconds            *int `json:"retry_delay_seconds,omitempty"`
	FailureLimit                 *int `json:"failure_limit,omitempty"`
	WorkerFailureLimit           *int `json:"worker_failure_limit,omitempty"`
	WorkerFailureCooldownSeconds *int `json:"worker_failure_cooldown_seconds,omitempty"`
	// StallTimeoutSeconds is how long, in seconds, a running task may use no
	// CPU time and write no output before it counts as stalled. Nil means
	// inherit; 0 means off.
	StallTimeoutSeconds *int `json:"stall_timeout_seconds,omitempty"`
	// RunAsUser and RunAsGroup set the queue's OS identity. Setting either
	// requires the isolation.manage permission (admin only) — see
	// requireIsolationManage.
	RunAsUser  *string `json:"run_as_user,omitempty"`
	RunAsGroup *string `json:"run_as_group,omitempty"`
}

// updateQueueRequest is the body accepted by PUT /api/v1/queues/{id}.
type updateQueueRequest struct {
	FarmID             string `json:"farm_id"`
	Name               string `json:"name"`
	Description        string `json:"description"`
	Priority           int    `json:"priority"`
	MaxConcurrentTasks int    `json:"max_concurrent_tasks"`
	Paused             bool   `json:"paused"`
	// MaxAttempts, RetryDelaySeconds, and FailureLimit set the queue's retry
	// policy overrides. Nil means inherit.
	MaxAttempts                  *int `json:"max_attempts,omitempty"`
	RetryDelaySeconds            *int `json:"retry_delay_seconds,omitempty"`
	FailureLimit                 *int `json:"failure_limit,omitempty"`
	WorkerFailureLimit           *int `json:"worker_failure_limit,omitempty"`
	WorkerFailureCooldownSeconds *int `json:"worker_failure_cooldown_seconds,omitempty"`
	// StallTimeoutSeconds is how long, in seconds, a running task may use no
	// CPU time and write no output before it counts as stalled. Nil means
	// inherit; 0 means off.
	StallTimeoutSeconds *int `json:"stall_timeout_seconds,omitempty"`
	// RunAsUser and RunAsGroup set the queue's OS identity. Setting either
	// requires the isolation.manage permission (admin only); see
	// requireIsolationManage. A key omitted from the body preserves the stored
	// value; null clears it. The gate applies on update as well as create: an
	// update-only hole would let an operator add isolation to an existing queue
	// after the fact, defeating the create-side check.
	RunAsUser  *string `json:"run_as_user,omitempty"`
	RunAsGroup *string `json:"run_as_group,omitempty"`
}

// overridesProblem checks the retry-policy, worker-failure and stall-timeout
// overrides, returning the problem detail for a 400 response or "" when valid.
func (q createQueueRequest) overridesProblem() string {
	return queueOverridesProblem(q.MaxAttempts, q.RetryDelaySeconds, q.FailureLimit,
		q.WorkerFailureLimit, q.WorkerFailureCooldownSeconds, q.StallTimeoutSeconds)
}

// overridesProblem is [createQueueRequest.overridesProblem] for an update.
func (q updateQueueRequest) overridesProblem() string {
	return queueOverridesProblem(q.MaxAttempts, q.RetryDelaySeconds, q.FailureLimit,
		q.WorkerFailureLimit, q.WorkerFailureCooldownSeconds, q.StallTimeoutSeconds)
}

func queueOverridesProblem(maxAttempts, retryDelay, failureLimit, workerFailureLimit, workerFailureCooldown, stallTimeout *int) string {
	if problem := validateRetryOverrides(maxAttempts, retryDelay, failureLimit, workerFailureLimit, workerFailureCooldown); problem != "" {
		return problem
	}
	return validateStallTimeout(stallTimeout)
}

// queueListResponse is the paginated result returned by GET /api/v1/queues.
type queueListResponse struct {
	Items  []queueItemResponse `json:"items"`
	Total  int                 `json:"total"`
	Limit  int                 `json:"limit"`
	Offset int                 `json:"offset"`
}

// requireIsolationManage enforces the field-level gate on a queue's OS
// identity: setting or clearing run_as_user or run_as_group needs
// policy.IsolationManage (admin only), separate from ordinary queue management
// (policy.InfraManage, held by the operator role via the route-level gate in
// router.go). userSet/groupSet report whether the JSON body contained the
// run_as_user / run_as_group key (by any value, including null); a *string
// cannot distinguish an omitted key from null (see decodeQueueBody). A request
// that touches neither key is unaffected: this gate must not turn an
// ordinary queue write by an operator into a 403. Returns true if the request may
// proceed; on false it has already written the 403 response.
func requireIsolationManage(w http.ResponseWriter, r *http.Request, userSet, groupSet bool) bool {
	if !userSet && !groupSet {
		return true
	}
	p, _ := auth.FromContext(r.Context())
	if !policy.Can(p, policy.IsolationManage) {
		writeProblem(w, r, http.StatusForbidden,
			"changing run_as_user or run_as_group requires the isolation.manage permission")
		return false
	}
	return true
}

// validateRunAsIdentity rejects a run_as_group set without a run_as_user:
// the scheduler only gates isolation on RunAsUser (internal/scheduler/
// assign.go), so a group with no user selects no OS identity and is ignored.
// It is meaningful only when both values are the ones about to be written, so
// updateQueue calls it only when both keys were present in the request body
// (see decodeQueueBody). When either is omitted and preserved, the resolved
// value is unknown here and store.ErrRunAsGroupWithoutUser, checked against
// the resolved values inside UpdateQueue, covers that case. Returns the
// problem detail for a 400, or "" when valid.
func validateRunAsIdentity(runAsUser, runAsGroup *string) string {
	if !store.RunAsComboValid(runAsUser, runAsGroup) {
		return "run_as_group requires run_as_user to also be set"
	}
	return ""
}

// decodeQueueBody reads r.Body once and decodes it into req (the typed request
// struct) and into a map of raw top-level keys, so a handler can tell a field
// present with an explicit null from an omitted one; a *string field is nil in
// both cases. The body is unmarshaled twice because r.Body cannot be re-read.
func decodeQueueBody[T any](r *http.Request, req *T) (map[string]json.RawMessage, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20)) // 4 MiB cap, as in jobs.go
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// ── POST /api/v1/queues ───────────────────────────────────────────────────────

func (h *queueHandler) createQueue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req createQueueRequest
	raw, err := decodeQueueBody(r, &req)
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}

	_, userSet := raw["run_as_user"]
	_, groupSet := raw["run_as_group"]
	if !requireIsolationManage(w, r, userSet, groupSet) {
		return
	}

	if req.FarmID == "" {
		writeProblem(w, r, http.StatusBadRequest, "farm_id is required")
		return
	}
	if req.Name == "" {
		writeProblem(w, r, http.StatusBadRequest, "name is required")
		return
	}
	if problem := req.overridesProblem(); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}
	if problem := validateRunAsIdentity(req.RunAsUser, req.RunAsGroup); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	// Validate farm exists.
	if _, err := h.store.GetFarm(ctx, req.FarmID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusBadRequest, "farm not found")
			return
		}
		h.logger.ErrorContext(ctx, "queues: farm lookup failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to validate farm")
		return
	}

	now := time.Now().UTC()
	queue := store.Queue{
		ID:                 uuid.NewString(),
		FarmID:             req.FarmID,
		Name:               req.Name,
		Description:        req.Description,
		Priority:           req.Priority,
		MaxConcurrentTasks: req.MaxConcurrentTasks,
		Paused:             req.Paused,
		CreatedAt:          now,
		UpdatedAt:          now,
		MaxAttempts:        req.MaxAttempts,
		RetryDelaySeconds:  req.RetryDelaySeconds,
		FailureLimit:       req.FailureLimit,

		WorkerFailureLimit:           req.WorkerFailureLimit,
		WorkerFailureCooldownSeconds: req.WorkerFailureCooldownSeconds,
		StallTimeoutSeconds:          req.StallTimeoutSeconds,
		RunAsUser:                    req.RunAsUser,
		RunAsGroup:                   req.RunAsGroup,
	}

	created, err := h.store.CreateQueue(ctx, queue)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeProblem(w, r, http.StatusConflict, "a queue with that name already exists in this farm")
			return
		}
		if errors.Is(err, store.ErrRunAsGroupWithoutUser) {
			writeProblem(w, r, http.StatusBadRequest, "run_as_group requires run_as_user to also be set")
			return
		}
		h.logger.ErrorContext(ctx, "queues: create failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to create queue")
		return
	}

	writeJSON(w, http.StatusCreated, toQueueResponse(created))
}

// ── GET /api/v1/queues ────────────────────────────────────────────────────────

// listQueues returns a paginated, filtered list of queues.
//
// Query parameters:
//   - farm_id   — filter by farm
//   - paused    — "true" or "false" to filter by paused state
//   - sort_by   — name | priority | created_at (default: name)
//   - sort_dir  — asc | desc (default: asc)
//   - limit     — page size, 1–1000 (default: 50)
//   - offset    — zero-based item offset (default: 0)
func (h *queueHandler) listQueues(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	withTiming, problem := parseInclude(r)
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	pg := store.Pagination{
		Limit:  parseIntQuery(q.Get("limit"), store.DefaultLimit),
		Offset: parseIntQuery(q.Get("offset"), 0),
	}
	pg.Validate() //nolint:errcheck // Validate only clamps; never errors

	var pausedFilter *bool
	if v := q.Get("paused"); v == "true" {
		t := true
		pausedFilter = &t
	} else if v == "false" {
		f := false
		pausedFilter = &f
	}

	opts := store.ListQueuesOptions{
		FarmID:     q.Get("farm_id"),
		Paused:     pausedFilter,
		SortBy:     toQueueSortField(q.Get("sort_by")),
		SortDir:    toSortDir(q.Get("sort_dir")),
		Pagination: pg,
	}

	page, err := h.store.ListQueues(ctx, opts)
	if err != nil {
		h.logger.ErrorContext(ctx, "queues: list failed", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to list queues")
		return
	}

	resp := queueListResponse{
		Items:  make([]queueItemResponse, len(page.Items)),
		Total:  page.Total,
		Limit:  page.Limit,
		Offset: page.Offset,
	}
	ids := make([]string, len(page.Items))
	for i, qu := range page.Items {
		ids[i] = qu.ID
	}
	var timings map[string]*queueTimingResponse
	if withTiming {
		timings = h.queueTimings(ctx, ids)
	}
	for i, qu := range page.Items {
		resp.Items[i] = queueItemResponse{queueResponse: toQueueResponse(qu), queueTimingResponse: timings[qu.ID]}
	}

	writeJSON(w, http.StatusOK, resp)
}

// ── GET /api/v1/queues/{id} ───────────────────────────────────────────────────

func (h *queueHandler) getQueue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	withTiming, problem := parseInclude(r)
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	queue, err := h.store.GetQueue(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "queue not found")
			return
		}
		h.logger.ErrorContext(ctx, "queues: get failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve queue")
		return
	}

	item := queueItemResponse{queueResponse: toQueueResponse(queue)}
	if withTiming {
		item.queueTimingResponse = h.queueTimings(ctx, []string{id})[id]
	}
	writeJSON(w, http.StatusOK, item)
}

// ── PUT /api/v1/queues/{id} ───────────────────────────────────────────────────

func (h *queueHandler) updateQueue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	var req updateQueueRequest
	raw, err := decodeQueueBody(r, &req)
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "invalid JSON body")
		return
	}

	_, userSet := raw["run_as_user"]
	_, groupSet := raw["run_as_group"]
	if !requireIsolationManage(w, r, userSet, groupSet) {
		return
	}

	if req.FarmID == "" {
		writeProblem(w, r, http.StatusBadRequest, "farm_id is required")
		return
	}
	if req.Name == "" {
		writeProblem(w, r, http.StatusBadRequest, "name is required")
		return
	}
	if problem := req.overridesProblem(); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}
	// Checked here only when both keys were present: an omitted key preserves
	// the stored value (see decodeQueueBody), which is unknown at the handler.
	// store.UpdateQueue checks the resolved combination after
	// PreserveRunAsUser/PreserveRunAsGroup substitution and returns
	// store.ErrRunAsGroupWithoutUser.
	if userSet && groupSet {
		if problem := validateRunAsIdentity(req.RunAsUser, req.RunAsGroup); problem != "" {
			writeProblem(w, r, http.StatusBadRequest, problem)
			return
		}
	}

	// Validate farm exists.
	if _, err := h.store.GetFarm(ctx, req.FarmID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusBadRequest, "farm not found")
			return
		}
		h.logger.ErrorContext(ctx, "queues: farm lookup failed on update", slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to validate farm")
		return
	}

	// PUT replaces every field here except run_as_user and run_as_group: an
	// omitted key preserves the stored value (see updateQueueRequest.RunAsUser).
	// That is expressed via PreserveRunAsUser/PreserveRunAsGroup and resolved
	// inside the single UpdateQueue statement (see
	// store.Queue.PreserveRunAsUser), not by reading the queue first, because a
	// read-then-write gap would let an operator's PUT omitting isolation
	// overwrite a concurrent admin PUT that sets the identity.
	queue := store.Queue{
		ID:                 id,
		FarmID:             req.FarmID,
		Name:               req.Name,
		Description:        req.Description,
		Priority:           req.Priority,
		MaxConcurrentTasks: req.MaxConcurrentTasks,
		Paused:             req.Paused,
		MaxAttempts:        req.MaxAttempts,
		RetryDelaySeconds:  req.RetryDelaySeconds,
		FailureLimit:       req.FailureLimit,

		WorkerFailureLimit:           req.WorkerFailureLimit,
		WorkerFailureCooldownSeconds: req.WorkerFailureCooldownSeconds,
		StallTimeoutSeconds:          req.StallTimeoutSeconds,
		RunAsUser:                    req.RunAsUser,
		RunAsGroup:                   req.RunAsGroup,
		PreserveRunAsUser:            !userSet,
		PreserveRunAsGroup:           !groupSet,
	}

	updated, err := h.store.UpdateQueue(ctx, queue)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "queue not found")
			return
		}
		if errors.Is(err, store.ErrConflict) {
			writeProblem(w, r, http.StatusConflict, "a queue with that name already exists in this farm")
			return
		}
		if errors.Is(err, store.ErrRunAsGroupWithoutUser) {
			writeProblem(w, r, http.StatusBadRequest, "run_as_group requires run_as_user to also be set")
			return
		}
		h.logger.ErrorContext(ctx, "queues: update failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to update queue")
		return
	}

	writeJSON(w, http.StatusOK, toQueueResponse(updated))
}

// ── POST /api/v1/queues/{id}/pause, /resume ───────────────────────────────────

// pauseQueue stops the scheduler leasing the queue's work. Pausing a paused
// queue is accepted. Only the flag changes, so a pause never overwrites a
// concurrent edit of the queue's other settings.
func (h *queueHandler) pauseQueue(w http.ResponseWriter, r *http.Request) {
	h.setQueuePaused(w, r, true)
}

// resumeQueue lets the scheduler lease the queue's work again and wakes the
// lease requests parked on it. Resuming a queue that is not paused is accepted.
func (h *queueHandler) resumeQueue(w http.ResponseWriter, r *http.Request) {
	h.setQueuePaused(w, r, false)
}

// setQueuePaused is the shared implementation of pause and resume.
func (h *queueHandler) setQueuePaused(w http.ResponseWriter, r *http.Request, paused bool) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	updated, err := h.store.SetQueuePaused(ctx, id, paused)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "queue not found")
			return
		}
		h.logger.ErrorContext(ctx, "queues: paused update failed",
			slog.String("id", id), slog.Bool("paused", paused), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to update queue")
		return
	}

	if !paused && h.waker != nil {
		h.waker.WakeQueue(id)
	}
	writeJSON(w, http.StatusOK, toQueueResponse(updated))
}

// ── DELETE /api/v1/queues/{id} ────────────────────────────────────────────────

func (h *queueHandler) deleteQueue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	if err := h.store.DeleteQueue(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "queue not found")
			return
		}
		h.logger.ErrorContext(ctx, "queues: delete failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to delete queue")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// ── Conversion helpers ────────────────────────────────────────────────────────

func toQueueResponse(qu store.Queue) queueResponse {
	return queueResponse{
		ID:                 qu.ID,
		FarmID:             qu.FarmID,
		Name:               qu.Name,
		Description:        qu.Description,
		Priority:           qu.Priority,
		MaxConcurrentTasks: qu.MaxConcurrentTasks,
		Paused:             qu.Paused,
		CreatedAt:          qu.CreatedAt,
		UpdatedAt:          qu.UpdatedAt,
		MaxAttempts:        qu.MaxAttempts,
		RetryDelaySeconds:  qu.RetryDelaySeconds,
		FailureLimit:       qu.FailureLimit,

		WorkerFailureLimit:           qu.WorkerFailureLimit,
		WorkerFailureCooldownSeconds: qu.WorkerFailureCooldownSeconds,
		StallTimeoutSeconds:          qu.StallTimeoutSeconds,
		RunAsUser:                    qu.RunAsUser,
		RunAsGroup:                   qu.RunAsGroup,
	}
}

// ── Sort helpers ──────────────────────────────────────────────────────────────

func toQueueSortField(s string) store.QueueSortField {
	switch s {
	case "priority":
		return store.QueueSortByPriority
	case "created_at":
		return store.QueueSortByCreatedAt
	default:
		return store.QueueSortByName
	}
}
