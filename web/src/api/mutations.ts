// SPDX-License-Identifier: AGPL-3.0-or-later

import { hashKey, useMutation, useQueryClient } from '@tanstack/react-query'
import { apiFetch } from './client'
import { invalidateLabelled, queryKeys } from './queries'
import { evictAllExceptAuthMe } from './queryEviction'
import type { JobAction } from '@/lib/jobStatus'
import { RETRY_FIELD_API_KEYS } from '@/lib/retryPolicy'
import type {
  ApiKeyCreated,
  CapacityGroup,
  CapacityGroupKind,
  CapacityGroupTokenCreated,
  MachineProfile,
  ChangePasswordInput,
  ComputeLocation,
  CreateLabelInput,
  Farm,
  Job,
  JobDetail,
  Label,
  LoginRequest,
  LogoutResult,
  Principal,
  UpdateMeInput,
  StorageLocation,
  UsagePool,
  Queue,
  RetryResponse,
  RetryWorkerFailedTasksRequest,
  RetryWorkerFailedTasksResponse,
  RetryJobResponse,
  CancelResponse,
  SubmitJobInput,
  SubmitProductJobInput,
  User,
  Worker,
  WorkerActionResponse,
  Product,
  TemplateFormat,
  UpdateLabelInput,
} from './types'

// ── Raw mutation fetch functions ──────────────────────────────────────────────

/**
 * Log in via `POST /auth/login`. On success the server mints a session and
 * returns it as an HttpOnly `Set-Cookie` — the response body (the logged-in
 * User) is informational only; nothing from it is stored client-side.
 */
export function fetchLogin(body: LoginRequest): Promise<User> {
  return apiFetch<User>('/auth/login', {
    method: 'POST',
    body: JSON.stringify(body),
  })
}

/**
 * Log out via `POST /auth/logout`. Revokes the session server-side and clears
 * the cookie.
 *
 * Returns the server's body: under `auth.oidc.logout_mode: provider` it carries
 * the identity provider's RP-initiated logout URL, which the caller must visit
 * to end the session at the provider.
 */
export function fetchLogout(): Promise<LogoutResult> {
  return apiFetch<LogoutResult>('/auth/logout', { method: 'POST' })
}

/**
 * Submit a raw OpenJD template via `POST /jobs`. The body content type is set
 * from `input.format` (`application/yaml` or `application/json`); `farm_id`,
 * `queue_id`, `priority`, `project`, `note`, and the retry-policy overrides travel as
 * query parameters. `owner` and `submitter` are server-derived from the
 * authenticated principal and only travel as query parameters when the
 * caller holds `jobs.submit_as` (`input.maySubmitAs`) — otherwise the server
 * would 403. `depends_on` (upstream job IDs) and `label` (label names) are
 * sent as repeated query parameters, one per item, and `paused=true` only
 * when `input.paused`.
 */
export function fetchSubmitJob(input: SubmitJobInput): Promise<Job> {
  const contentType = input.format === 'yaml' ? 'application/yaml' : 'application/json'

  const qs = new URLSearchParams({ farm_id: input.farmId, queue_id: input.queueId })
  if (input.maySubmitAs && input.owner !== undefined) qs.set('owner', input.owner)
  if (input.maySubmitAs && input.submitter !== undefined) qs.set('submitter', input.submitter)
  if (input.priority !== undefined) qs.set('priority', String(input.priority))
  if (input.project !== undefined) qs.set('project', input.project)
  if (input.note !== undefined) qs.set('note', input.note)
  if (input.maxAttempts !== undefined) qs.set('max_attempts', String(input.maxAttempts))
  if (input.retryDelaySeconds !== undefined) {
    qs.set('retry_delay_seconds', String(input.retryDelaySeconds))
  }
  if (input.failureLimit !== undefined) qs.set('failure_limit', String(input.failureLimit))
  if (input.dependsOn !== undefined) {
    for (const id of input.dependsOn) qs.append('depends_on', id)
  }
  for (const name of input.labels ?? []) qs.append('label', name)
  if (input.paused === true) qs.set('paused', 'true')

  return apiFetch<Job>(`/jobs?${qs.toString()}`, {
    method: 'POST',
    headers: { 'Content-Type': contentType },
    body: input.template,
  })
}

/** Cancel a job via `POST /jobs/{id}/cancel`. Resolves on the server's 2xx/204. */
export async function fetchCancelJob(id: string): Promise<void> {
  await apiFetch(`/jobs/${encodeURIComponent(id)}/cancel`, { method: 'POST' })
}

/** Retry a job's failed/canceled tasks via `POST /jobs/{id}/retry`. */
export function fetchRetryJob(id: string): Promise<RetryJobResponse> {
  return apiFetch<RetryJobResponse>(`/jobs/${encodeURIComponent(id)}/retry`, {
    method: 'POST',
  })
}

/** Hard-delete a job and all its data via `DELETE /jobs/{id}`. */
export async function fetchDeleteJob(id: string): Promise<void> {
  await apiFetch(`/jobs/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

/** Send a pause or resume via `PATCH /jobs/{id}` with `{ action }`. */
function patchJobAction(id: string, action: 'pause' | 'resume'): Promise<Job> {
  return apiFetch<Job>(`/jobs/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ action }),
  })
}

/** Pause a pending, running or blocked job via `PATCH /jobs/{id}` with `{ action: "pause" }`. */
export function fetchPauseJob(id: string): Promise<Job> {
  return patchJobAction(id, 'pause')
}

/** Resume a paused job via `PATCH /jobs/{id}` with `{ action: "resume" }`. */
export function fetchResumeJob(id: string): Promise<Job> {
  return patchJobAction(id, 'resume')
}

/**
 * Set or clear a job's run-time estimate via `PATCH /jobs/{id}` with
 * `{ estimated_seconds }`; `null` clears it.
 */
export function fetchSetJobEstimate(id: string, seconds: number | null): Promise<Job> {
  return apiFetch<Job>(`/jobs/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ estimated_seconds: seconds }),
  })
}

/**
 * Set or clear a job's note via `PUT /jobs/{id}/note`; `''` clears it. Works
 * in any job status.
 */
export function fetchSetJobNote(id: string, note: string): Promise<Job> {
  return apiFetch<Job>(`/jobs/${encodeURIComponent(id)}/note`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ note }),
  })
}

/**
 * Replace the labels a job carries via `PUT /jobs/{id}/labels`, by name
 * (matched ignoring case); `[]` clears them. Works in any job status.
 */
export function fetchSetJobLabels(id: string, labels: string[]): Promise<Job> {
  return apiFetch<Job>(`/jobs/${encodeURIComponent(id)}/labels`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ labels }),
  })
}

/** Retry a failed or canceled task via `POST /tasks/{id}/retry`. */
export function fetchRetryTask(id: string): Promise<RetryResponse> {
  return apiFetch<RetryResponse>(`/tasks/${encodeURIComponent(id)}/retry`, {
    method: 'POST',
  })
}

/** Cancel a non-terminal task via `POST /tasks/{id}/cancel`. */
export function fetchCancelTask(id: string): Promise<CancelResponse> {
  return apiFetch<CancelResponse>(`/tasks/${encodeURIComponent(id)}/cancel`, {
    method: 'POST',
  })
}

/** Administratively disable a worker via `POST /workers/{id}/disable`. */
export function fetchDisableWorker(id: string): Promise<WorkerActionResponse> {
  return apiFetch<WorkerActionResponse>(`/workers/${encodeURIComponent(id)}/disable`, {
    method: 'POST',
  })
}

/** Re-enable a disabled worker via `POST /workers/{id}/enable`. */
export function fetchEnableWorker(id: string): Promise<WorkerActionResponse> {
  return apiFetch<WorkerActionResponse>(`/workers/${encodeURIComponent(id)}/enable`, {
    method: 'POST',
  })
}

/** Retry (or, with `dry_run`, count) the tasks a worker failed via `POST /workers/{id}/retry-failed-tasks`. */
export function fetchRetryWorkerFailedTasks(
  id: string,
  body: RetryWorkerFailedTasksRequest,
): Promise<RetryWorkerFailedTasksResponse> {
  return apiFetch<RetryWorkerFailedTasksResponse>(
    `/workers/${encodeURIComponent(id)}/retry-failed-tasks`,
    { method: 'POST', body: JSON.stringify(body) },
  )
}

/** Hard-delete a removable worker via `DELETE /workers/{id}`. */
export async function fetchRemoveWorker(id: string): Promise<void> {
  await apiFetch(`/workers/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

// ── Mutation hooks ────────────────────────────────────────────────────────────

/** Submit a new OpenJD job. Invalidates the job list on success. */
export function useSubmitJob() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchSubmitJob,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
    },
  })
}

/**
 * Cancel a job by ID. Invalidates all job queries on success.
 * TanStack Query prefix-matches queryKeys.jobs.all against all job queries
 * (list and detail), so no separate detail invalidation is needed.
 */
export function useCancelJob() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchCancelJob(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
    },
  })
}

/**
 * Retry a job's failed/canceled tasks. Invalidates all job and task queries on
 * success (job status and task counts both change).
 */
export function useRetryJob() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchRetryJob(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all })
    },
  })
}

/**
 * Hard-delete a job and all its data. Invalidates all job queries on success,
 * refetching every one except the deleted job's own, which could only 404.
 */
export function useDeleteJob() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteJob(id),
    onSuccess: (_data, id) => {
      const deleted = queryKeys.jobs.detail(id)
      void queryClient.invalidateQueries({ queryKey: deleted, exact: true, refetchType: 'none' })
      void queryClient.invalidateQueries({
        queryKey: queryKeys.jobs.all,
        predicate: (query) => query.queryHash !== hashKey(deleted),
      })
    },
  })
}

/** Pause a pending, running or blocked job. Invalidates all job queries on success. */
export function usePauseJob() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchPauseJob(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
    },
  })
}

/**
 * Resume a paused job (manual pause or auto-park). Invalidates all job
 * queries on success.
 */
export function useResumeJob() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchResumeJob(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
    },
  })
}

/** Each job action's mutation, keyed by the verb the UI names it with. */
export function useJobActions(): Record<JobAction, (id: string) => Promise<unknown>> {
  const { mutateAsync: Pause } = usePauseJob()
  const { mutateAsync: Resume } = useResumeJob()
  const { mutateAsync: Cancel } = useCancelJob()
  const { mutateAsync: Retry } = useRetryJob()
  const { mutateAsync: Delete } = useDeleteJob()
  return { Pause, Resume, Cancel, Retry, Delete }
}

/** Set or clear a job's estimate. Invalidates all job queries and the queue timing figures on success. */
export function useSetJobEstimate() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, seconds }: { id: string; seconds: number | null }) =>
      fetchSetJobEstimate(id, seconds),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.farms.withQueues(true) })
    },
  })
}

/**
 * Set or clear a job's note. Writes the saved note into the cached job detail
 * so it shows at once, then refetches that detail and the job lists.
 */
export function useSetJobNote() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, note }: { id: string; note: string }) => fetchSetJobNote(id, note),
    onSuccess: (job) => {
      queryClient.setQueryData<JobDetail>(queryKeys.jobs.detail(job.id), (old) =>
        old ? { ...old, note: job.note ?? '' } : old,
      )
      // Refetch the detail too: a fetch that read the job before the save may
      // land after the patch above and bring the old note back.
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.detail(job.id), exact: true })
      void queryClient.invalidateQueries({ queryKey: ['jobs', 'list'] })
    },
  })
}

/**
 * Replace the labels a job carries. Writes the saved labels into the job's
 * detail, so the page shows them without waiting for the refetch, then
 * refetches every job query and the labels, whose job counts moved.
 */
export function useSetJobLabels() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, labels }: { id: string; labels: string[] }) => fetchSetJobLabels(id, labels),
    onSuccess: (job, { id }) => {
      queryClient.setQueryData<JobDetail>(queryKeys.jobs.detail(id), (old) =>
        old ? { ...old, labels: job.labels } : old,
      )
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.labels.all })
    },
  })
}

/** Retry a failed or canceled task. Invalidates all task and job queries. */
export function useRetryTask() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchRetryTask(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
    },
  })
}

/** Cancel a non-terminal task. Invalidates all task and job queries. */
export function useCancelTask() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchCancelTask(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
    },
  })
}

/** Administratively disable a worker. Invalidates all worker queries. */
export function useDisableWorker() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDisableWorker(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.all })
    },
  })
}

/** Re-enable a disabled worker. Invalidates all worker queries. */
export function useEnableWorker() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchEnableWorker(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.all })
    },
  })
}

/**
 * Retry the tasks a worker failed since an instant. A real run invalidates
 * task, job and worker queries; a dry run changes nothing and invalidates nothing.
 */
export function useRetryWorkerFailedTasks(workerId: string) {
  const queryClient = useQueryClient()
  return useMutation<RetryWorkerFailedTasksResponse, Error, RetryWorkerFailedTasksRequest>({
    mutationFn: (req) => fetchRetryWorkerFailedTasks(workerId, req),
    // onSettled, not onSuccess: a 500 can follow jobs that were already retried.
    onSettled: (_data, _error, req) => {
      if (req.dry_run) return
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.all })
    },
  })
}

/** Hard-delete a removable worker. Invalidates all worker queries. */
export function useRemoveWorker() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchRemoveWorker(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.all })
    },
  })
}

// ── Farm input ────────────────────────────────────────────────────────────────

export interface FarmInput {
  name: string
  description: string
  max_concurrent_tasks: number
  /** Farm-level default for the maximum attempts per task; omitted means inherit the server default. */
  max_attempts?: number
  /** Farm-level default for the delay (seconds) before retrying a failed task; omitted means inherit. */
  retry_delay_seconds?: number
  /** Farm-level default for the number of task failures that auto-parks a job; omitted means inherit. */
  failure_limit?: number
  /** Farm-level default for how many failures one worker may cause on a job before it is excluded (0 turns exclusion off); omitted means inherit. */
  worker_failure_limit?: number
  /** Farm-level default for how long, in seconds, an excluded worker stays excluded; omitted means inherit. */
  worker_failure_cooldown_seconds?: number
  /** Farm-level default stall timeout in seconds; 0 turns it off, null inherits the server default. A PUT replaces it, so send what was loaded. */
  stall_timeout_seconds?: number | null
}

export function fetchCreateFarm(input: FarmInput): Promise<Farm> {
  return apiFetch<Farm>('/farms', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateFarm(id: string, input: FarmInput): Promise<Farm> {
  return apiFetch<Farm>(`/farms/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchDeleteFarm(id: string): Promise<void> {
  await apiFetch(`/farms/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export function useCreateFarm() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateFarm,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.farms.all })
    },
  })
}

export function useUpdateFarm() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: FarmInput }) => fetchUpdateFarm(id, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.farms.all })
    },
  })
}

export function useDeleteFarm() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteFarm(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.farms.all })
    },
  })
}

// ── Queue input ───────────────────────────────────────────────────────────────

export interface QueueInput {
  farm_id: string
  name: string
  description: string
  priority: number
  max_concurrent_tasks: number
  paused: boolean
  /** Queue-level override for the maximum attempts per task; omitted means inherit (farm -> server default). */
  max_attempts?: number
  /** Queue-level override for the delay (seconds) before retrying a failed task; omitted means inherit. */
  retry_delay_seconds?: number
  /** Queue-level override for the number of task failures that auto-parks a job; omitted means inherit. */
  failure_limit?: number
  /** Queue-level override for how many failures one worker may cause on a job before it is excluded (0 turns exclusion off); omitted means inherit. */
  worker_failure_limit?: number
  /** Queue-level override for how long, in seconds, an excluded worker stays excluded; omitted means inherit. */
  worker_failure_cooldown_seconds?: number
  /** Queue-level stall timeout in seconds; 0 turns it off, null inherits the farm default. A PUT replaces it, so send what was loaded. */
  stall_timeout_seconds?: number | null
}

export function fetchCreateQueue(input: QueueInput): Promise<Queue> {
  return apiFetch<Queue>('/queues', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateQueue(id: string, input: QueueInput): Promise<Queue> {
  return apiFetch<Queue>(`/queues/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchDeleteQueue(id: string): Promise<void> {
  await apiFetch(`/queues/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export function useCreateQueue() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateQueue,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.queues.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.farms.all })
    },
  })
}

export function useUpdateQueue() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: QueueInput }) => fetchUpdateQueue(id, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.queues.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.farms.all })
    },
  })
}

type RetryOverrides = Pick<
  FarmInput,
  | 'max_attempts'
  | 'retry_delay_seconds'
  | 'failure_limit'
  | 'worker_failure_limit'
  | 'worker_failure_cooldown_seconds'
>

/**
 * The retry and worker-failure overrides of a farm or queue that are set, so
 * an unset one is omitted and stays inherited. A farm or queue PUT replaces
 * every field, so a form must pass each override it read back.
 */
export function retryOverrides(
  v: Partial<Record<keyof RetryOverrides, number | undefined>>,
): RetryOverrides {
  const out: RetryOverrides = {}
  for (const key of Object.values(RETRY_FIELD_API_KEYS)) {
    const value = v[key]
    if (value !== undefined) out[key] = value
  }
  return out
}

/** Pause or resume a queue via `POST /queues/{id}/pause` or `/resume`; only `paused` changes. */
export function fetchSetQueuePaused(id: string, paused: boolean): Promise<Queue> {
  return apiFetch<Queue>(`/queues/${encodeURIComponent(id)}/${paused ? 'pause' : 'resume'}`, {
    method: 'POST',
  })
}

/**
 * Pause or resume a queue. The mutation settles once the queue and farm
 * queries have refetched, so a caller that shows it as busy never shows the
 * queue's old state as current.
 */
export function useSetQueuePaused() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, paused }: { id: string; paused: boolean }) =>
      fetchSetQueuePaused(id, paused),
    onSuccess: () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.queues.all }),
        queryClient.invalidateQueries({ queryKey: queryKeys.farms.all }),
      ]),
  })
}

export function useDeleteQueue() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteQueue(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.queues.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.farms.all })
    },
  })
}

// ── Usage pool input ──────────────────────────────────────────────────────────

export interface UsagePoolInput {
  name: string
  server_hint?: string
  max_concurrent: number
}

export function fetchCreateUsagePool(input: UsagePoolInput): Promise<UsagePool> {
  return apiFetch<UsagePool>('/usage-pools', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateUsagePool(id: string, input: UsagePoolInput): Promise<UsagePool> {
  return apiFetch<UsagePool>(`/usage-pools/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchDeleteUsagePool(id: string): Promise<void> {
  await apiFetch(`/usage-pools/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export function useCreateUsagePool() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateUsagePool,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.usagePools.all })
    },
  })
}

export function useUpdateUsagePool() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: UsagePoolInput }) =>
      fetchUpdateUsagePool(id, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.usagePools.all })
    },
  })
}

export function useDeleteUsagePool() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteUsagePool(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.usagePools.all })
    },
  })
}

// ── Capacity group ────────────────────────────────────────────────────────────

/**
 * The body of `POST` and `PUT /capacity-groups`. The server refuses unknown
 * fields, so response-only fields (`id`, `status`, timestamps) are not part of
 * it. `PUT` replaces every setting, so an edit sends all of them.
 */
export interface CapacityGroupInput {
  /** Required on create; omitted on update (the farm cannot change). */
  farm_id?: string
  name: string
  kind: CapacityGroupKind
  provider: string
  enabled: boolean
  queue_ids: string[]
  min_machines: number
  max_machines: number
  priority: number
  max_step_up: number
  scale_up_cooldown_seconds: number
  idle_timeout_seconds: number
  boot_timeout_seconds: number
  retire_action: 'sleep' | 'shutdown'
  machine_profile: MachineProfile
}

export function fetchCreateCapacityGroup(input: CapacityGroupInput): Promise<CapacityGroup> {
  return apiFetch<CapacityGroup>('/capacity-groups', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateCapacityGroup(
  id: string,
  input: CapacityGroupInput,
): Promise<CapacityGroup> {
  return apiFetch<CapacityGroup>(`/capacity-groups/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchDeleteCapacityGroup(id: string): Promise<void> {
  await apiFetch(`/capacity-groups/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export function fetchAddCapacityGroupMember(id: string, workerId: string): Promise<Worker> {
  return apiFetch<Worker>(
    `/capacity-groups/${encodeURIComponent(id)}/members/${encodeURIComponent(workerId)}`,
    { method: 'PUT' },
  )
}

export async function fetchRemoveCapacityGroupMember(id: string, workerId: string): Promise<void> {
  await apiFetch(
    `/capacity-groups/${encodeURIComponent(id)}/members/${encodeURIComponent(workerId)}`,
    { method: 'DELETE' },
  )
}

/** The optional body of `POST /capacity-groups/{id}/tokens`; `expires_in` is a Go duration. */
export interface CapacityGroupTokenInput {
  name?: string
  expires_in?: string
}

export function fetchCreateCapacityGroupToken(
  id: string,
  input: CapacityGroupTokenInput,
): Promise<CapacityGroupTokenCreated> {
  return apiFetch<CapacityGroupTokenCreated>(`/capacity-groups/${encodeURIComponent(id)}/tokens`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchRevokeCapacityGroupToken(id: string, tokenId: string): Promise<void> {
  await apiFetch(
    `/capacity-groups/${encodeURIComponent(id)}/tokens/${encodeURIComponent(tokenId)}`,
    { method: 'DELETE' },
  )
}

export function useCreateCapacityGroup() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateCapacityGroup,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.capacityGroups.all })
    },
  })
}

export function useUpdateCapacityGroup() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: CapacityGroupInput }) =>
      fetchUpdateCapacityGroup(id, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.capacityGroups.all })
    },
  })
}

export function useDeleteCapacityGroup() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteCapacityGroup(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.capacityGroups.all })
    },
  })
}

export function useAddCapacityGroupMember(groupId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (workerId: string) => fetchAddCapacityGroupMember(groupId, workerId),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.capacityGroups.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.all })
    },
  })
}

export function useRemoveCapacityGroupMember(groupId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (workerId: string) => fetchRemoveCapacityGroupMember(groupId, workerId),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.capacityGroups.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.all })
    },
  })
}

/**
 * Mint a group join token. The result carries the raw token, so the mutation
 * has `gcTime: 0`: react-query drops its result as soon as no component
 * observes it, instead of holding the secret for the default five minutes.
 */
export function useCreateCapacityGroupToken(groupId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (input: CapacityGroupTokenInput) => fetchCreateCapacityGroupToken(groupId, input),
    gcTime: 0,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.capacityGroups.tokens(groupId) })
    },
  })
}

export function useRevokeCapacityGroupToken(groupId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (tokenId: string) => fetchRevokeCapacityGroupToken(groupId, tokenId),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.capacityGroups.tokens(groupId) })
    },
  })
}

// ── Storage location input ────────────────────────────────────────────────────

export interface StorageLocationInput {
  name: string
  description?: string
  roots?: Record<string, string>
}

export function fetchCreateStorageLocation(input: StorageLocationInput): Promise<StorageLocation> {
  return apiFetch<StorageLocation>('/storage-locations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateStorageLocation(
  id: string,
  input: StorageLocationInput,
): Promise<StorageLocation> {
  return apiFetch<StorageLocation>(`/storage-locations/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchDeleteStorageLocation(id: string): Promise<void> {
  await apiFetch(`/storage-locations/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export function useCreateStorageLocation() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateStorageLocation,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.storageLocations.all })
    },
  })
}

export function useUpdateStorageLocation() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: StorageLocationInput }) =>
      fetchUpdateStorageLocation(id, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.storageLocations.all })
    },
  })
}

export function useDeleteStorageLocation() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteStorageLocation(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.storageLocations.all })
    },
  })
}

// ── Compute location input ────────────────────────────────────────────────────

export interface ComputeLocationInput {
  name: string
  description?: string
}

export function fetchCreateComputeLocation(input: ComputeLocationInput): Promise<ComputeLocation> {
  return apiFetch<ComputeLocation>('/compute-locations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateComputeLocation(
  id: string,
  input: ComputeLocationInput,
): Promise<ComputeLocation> {
  return apiFetch<ComputeLocation>(`/compute-locations/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchDeleteComputeLocation(id: string): Promise<void> {
  await apiFetch(`/compute-locations/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

export function useCreateComputeLocation() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateComputeLocation,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.computeLocations.all })
    },
  })
}

export function useUpdateComputeLocation() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: ComputeLocationInput }) =>
      fetchUpdateComputeLocation(id, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.computeLocations.all })
    },
  })
}

export function useDeleteComputeLocation() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteComputeLocation(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.computeLocations.all })
    },
  })
}

// ── Product input ─────────────────────────────────────────────────────────────

export interface ProductInput {
  name: string
  title: string
  description: string
  readme: string
  category: string
  version: string
  template: string
  format: TemplateFormat
}

export function fetchCreateProduct(input: ProductInput): Promise<Product> {
  return apiFetch<Product>('/products', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateProduct(name: string, input: ProductInput): Promise<Product> {
  return apiFetch<Product>(`/products/${encodeURIComponent(name)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchDeleteProduct(name: string): Promise<void> {
  await apiFetch(`/products/${encodeURIComponent(name)}`, { method: 'DELETE' })
}

/** Create a custom product. Invalidates the product list on success. */
export function useCreateProduct() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateProduct,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.products.all })
    },
  })
}

/** Update a custom/installed product by its (original) name. Invalidates products. */
export function useUpdateProduct() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ name, input }: { name: string; input: ProductInput }) =>
      fetchUpdateProduct(name, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.products.all })
    },
  })
}

/** Delete a custom/installed product by name. Invalidates the product list. */
export function useDeleteProduct() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (name: string) => fetchDeleteProduct(name),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.products.all })
    },
  })
}

/**
 * Replace a product's default labels via `PUT /products/{name}/labels`, by
 * name (matched ignoring case); `[]` clears them. Built-in products included.
 */
export function fetchSetProductLabels(name: string, labels: string[]): Promise<Product> {
  return apiFetch<Product>(`/products/${encodeURIComponent(name)}/labels`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ labels }),
  })
}

/**
 * Replace a product's default labels. Writes the saved defaults into the
 * product's detail, then refetches the products and the labels, whose product
 * counts moved.
 */
export function useSetProductLabels() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ name, labels }: { name: string; labels: string[] }) =>
      fetchSetProductLabels(name, labels),
    onSuccess: (product, { name }) => {
      queryClient.setQueryData<Product>(queryKeys.products.detail(name), (old) =>
        old ? { ...old, default_labels: product.default_labels } : old,
      )
      void queryClient.invalidateQueries({ queryKey: queryKeys.products.all })
      void queryClient.invalidateQueries({ queryKey: queryKeys.labels.all })
    },
  })
}

// ── Labels ────────────────────────────────────────────────────────────────────
//
// A label write answers with the label without its usage counts, so the hooks
// refetch the list rather than write the response into it.

/** Create a label via `POST /labels`. */
export function fetchCreateLabel(input: CreateLabelInput): Promise<Label> {
  return apiFetch<Label>('/labels', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

/** Change a label via `PATCH /labels/{id}`; only the fields given are sent. */
export function fetchUpdateLabel(id: string, input: UpdateLabelInput): Promise<Label> {
  return apiFetch<Label>(`/labels/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

/** Delete a label via `DELETE /labels/{id}`; jobs and products carrying it lose it. */
export async function fetchDeleteLabel(id: string): Promise<void> {
  await apiFetch(`/labels/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

/** Create a label. Refetches the labels; no job or product carries it yet. */
export function useCreateLabel() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateLabel,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.labels.all })
    },
  })
}

/** Rename, recolor or redescribe a label. Refetches labels, jobs and products. */
export function useUpdateLabel() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: UpdateLabelInput }) =>
      fetchUpdateLabel(id, input),
    onSuccess: () => invalidateLabelled(queryClient),
  })
}

/** Delete a label. Refetches labels, jobs and products. */
export function useDeleteLabel() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteLabel(id),
    onSuccess: () => invalidateLabelled(queryClient),
  })
}

// ── Product job submission ─────────────────────────────────────────────────────

export function fetchSubmitProductJob(input: SubmitProductJobInput): Promise<Job> {
  const body: Record<string, unknown> = {
    name: input.name,
    farm_id: input.farmId,
    queue_id: input.queueId,
    parameters: input.parameters,
  }
  if (input.maySubmitAs && input.owner !== undefined) body.owner = input.owner
  if (input.priority !== undefined) body.priority = input.priority
  if (input.project !== undefined) body.project = input.project
  if (input.note !== undefined) body.note = input.note
  if (input.maxAttempts !== undefined) body.max_attempts = input.maxAttempts
  if (input.retryDelaySeconds !== undefined) body.retry_delay_seconds = input.retryDelaySeconds
  if (input.failureLimit !== undefined) body.failure_limit = input.failureLimit
  if (input.dependsOn !== undefined) body.depends_on = input.dependsOn
  if (input.labels !== undefined) body.labels = input.labels
  if (input.paused === true) body.paused = true
  return apiFetch<Job>(`/products/${encodeURIComponent(input.productName)}/jobs`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
}

/** Submit a job via a product. Invalidates the job list on success. */
export function useSubmitProductJob() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchSubmitProductJob,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.all })
    },
  })
}

// ── Preset install ─────────────────────────────────────────────────────────────

/**
 * Install a preset by name via `POST /presets/{name}/install`.
 * Returns the newly-created Product. Invalidates both the preset list and the
 * product catalog so both views refresh automatically.
 */
export function useInstallPreset() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (name: string): Promise<Product> =>
      apiFetch(`/presets/${encodeURIComponent(name)}/install`, { method: 'POST' }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: queryKeys.presets.all })
      void qc.invalidateQueries({ queryKey: queryKeys.products.all })
    },
  })
}

// ── Auth ──────────────────────────────────────────────────────────────────────

/** Log in with a username/password. Invalidates `auth.me` on success so the AuthProvider re-resolves. */
export function useLogin() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fetchLogin,
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: queryKeys.auth.me })
    },
  })
}

/**
 * Log out the current session. Drops every cached query except `auth.me`, then
 * invalidates that one so the AuthProvider re-resolves to anon, via the shared
 * {@link evictAllExceptAuthMe} helper.
 *
 * The `QueryCache.onError` handler in `queryClient.ts` runs the same eviction
 * when a session expires (a 401 on any query). Both paths must evict
 * identically: query keys carry no principal, so anything the outgoing user
 * browsed would otherwise stay cached and be visible to whoever logs in next
 * on the same browser.
 *
 * When the server answers with a `redirect_url` (only under
 * `auth.oidc.logout_mode: provider`) the browser is navigated there, so the
 * provider ends its own session too. This must be a real navigation: fetching
 * the URL would run the provider's logout in a hidden request that cannot show
 * its consent screen and whose cookies do not belong to this document.
 * Eviction happens first, so the local cache is clear even if the navigation
 * is slow or the provider is down.
 */
export function useLogout() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: fetchLogout,
    onSuccess: (result) => {
      evictAllExceptAuthMe(qc)
      if (result.redirect_url) {
        window.location.assign(result.redirect_url)
      }
    },
  })
}

// ── User admin ─────────────────────────────────────────────────────────────────

export interface UserCreateInput {
  username: string
  password: string
  display_name?: string
  role?: string
}

export interface UserUpdateInput {
  display_name?: string
  role?: string
  disabled?: boolean
}

export function fetchCreateUser(input: UserCreateInput): Promise<User> {
  return apiFetch<User>('/users', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export function fetchUpdateUser(id: string, input: UserUpdateInput): Promise<User> {
  return apiFetch<User>(`/users/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function fetchSetUserPassword(id: string, password: string): Promise<void> {
  await apiFetch(`/users/${encodeURIComponent(id)}/password`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ password }),
  })
}

export async function fetchDeleteUser(id: string): Promise<void> {
  await apiFetch(`/users/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

/** Create a local user account. Invalidates the user list on success. */
export function useCreateUser() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateUser,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.users.all })
    },
  })
}

/** Update a local user account's display name, role, or disabled flag. Invalidates the user list. */
export function useUpdateUser() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ id, input }: { id: string; input: UserUpdateInput }) =>
      fetchUpdateUser(id, input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.users.all })
    },
  })
}

/** Set a local user account's password. Does not invalidate any query (password is never returned). */
export function useSetUserPassword() {
  return useMutation({
    mutationFn: ({ id, password }: { id: string; password: string }) =>
      fetchSetUserPassword(id, password),
  })
}

/** Delete a local user account. Invalidates the user list on success. */
export function useDeleteUser() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchDeleteUser(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.users.all })
    },
  })
}

// ── API key admin ──────────────────────────────────────────────────────────────

export interface ApiKeyCreateInput {
  name: string
  expires_at?: string
}

export function fetchCreateApiKey(input: ApiKeyCreateInput): Promise<ApiKeyCreated> {
  return apiFetch<ApiKeyCreated>('/api-keys', {
    method: 'POST',
    body: JSON.stringify(input),
  })
}

export async function fetchRevokeApiKey(id: string): Promise<void> {
  await apiFetch(`/api-keys/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

/** Create a personal API key. Invalidates the key list on success. */
export function useCreateApiKey() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchCreateApiKey,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys.self })
    },
  })
}

/** Revoke (delete) a personal API key. Invalidates the key list on success. */
export function useRevokeApiKey() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => fetchRevokeApiKey(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys.self })
    },
  })
}

// ── Self-service account changes ──────────────────────────────────────────────

export async function fetchChangePassword(input: ChangePasswordInput): Promise<void> {
  await apiFetch('/auth/password', {
    method: 'PUT',
    body: JSON.stringify(input),
  })
}

export async function fetchUpdateMe(input: UpdateMeInput): Promise<Principal> {
  return apiFetch<Principal>('/auth/me', {
    method: 'PATCH',
    body: JSON.stringify(input),
  })
}

export async function fetchRevokeUserApiKey(userId: string, keyId: string): Promise<void> {
  await apiFetch(`/users/${encodeURIComponent(userId)}/api-keys/${encodeURIComponent(keyId)}`, {
    method: 'DELETE',
  })
}

/**
 * Change the caller's own password. The server destroys every other session
 * and re-issues this one's cookie, so no re-login is needed here.
 */
export function useChangePassword() {
  return useMutation({ mutationFn: fetchChangePassword })
}

/**
 * Update the caller's own display name. Refreshes the cached principal and
 * the user lists, which render the same display name for an admin viewing
 * their own row.
 */
export function useUpdateMe() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: fetchUpdateMe,
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.auth.me })
      void queryClient.invalidateQueries({ queryKey: queryKeys.users.all })
    },
  })
}

/**
 * Revoke another user's API key. Requires apikeys.admin. Also invalidates the
 * self-service list, since an admin may be revoking one of their own keys
 * through this page.
 */
export function useRevokeUserApiKey(userId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (keyId: string) => fetchRevokeUserApiKey(userId, keyId),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys.forUser(userId) })
      void queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys.self })
    },
  })
}
