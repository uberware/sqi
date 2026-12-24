// SPDX-License-Identifier: AGPL-3.0-or-later

import { useState, useCallback, useMemo, useRef, useEffect } from 'react'
import type { ReactNode } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import { useQueryClient } from '@tanstack/react-query'
import PageHeader from '@/components/PageHeader'
import FilterToolbar from '@/components/FilterToolbar'
import SortableHeader from '@/components/SortableHeader'
import IconButton from '@/components/IconButton'
import StatusBadge from '@/components/StatusBadge'
import UnschedulableBadge from '@/components/UnschedulableBadge'
import TaskProgressBar from '@/components/TaskProgressBar'
import { Document, Rotate, X, ChevronDown, Pause, Play, Trash } from '@/components/icons'
import ErrorBanner from '@/components/ErrorBanner'
import { useToast } from '@/components/Toast'
import BulkBar from '@/components/BulkBar'
import CopyableId from '@/components/CopyableId'
import RefreshControls from '@/components/RefreshControls'
import { useGetJob, useListTasks, useListWorkers, useTaskAttempts, queryKeys } from '@/api/queries'
import { useRetryTask, useCancelTask, useJobActions, useSetJobLabels } from '@/api/mutations'
import { useActionRunner } from '@/hooks/useActionRunner'
import type { ActionRunner } from '@/hooks/useActionRunner'
import { useAuth } from '@/auth/context'
import { can } from '@/auth/policy'
import { useWebSocket } from '@/ws/context'
import { useLiveNow } from '@/hooks/useLiveNow'
import RemainingTime from '@/components/RemainingTime'
import EstimateField from '@/components/EstimateField'
import JobNoteField from '@/components/JobNoteField'
import LabelsField from '@/components/LabelsField'
import {
  canCancelJob,
  canPauseJob,
  canResumeJob,
  canRetryJob,
  RETRYABLE_TASK_STATUSES,
  TERMINAL_JOB_STATUSES,
  taskEndTime,
} from '@/lib/jobStatus'
import type { JobAction } from '@/lib/jobStatus'
import TaskRunProgress from '@/components/TaskRunProgress'
import { formatTimespan, formatDuration } from '@/lib/time'
import { truncateId } from '@/lib/id'
import { formatBytes } from '@/lib/bytes'
import { exclusionSummary } from '@/lib/exclusion'
import { matchesSearch } from '@/utils/filterBySearch'
import {
  TASK_STATUS_FILTERS,
  countByStatusFilter,
  matchesStatusFilter,
  nextTaskSort,
  sortTasks,
} from '@/lib/taskSort'
import type { TaskSort, TaskSortField, TaskStatusFilter } from '@/lib/taskSort'
import { isJobEvent, isStaleEvent, isTaskEvent, JOB_REMOVED_STATUS } from '@/ws/events'
import { patchTaskFromEvent, isProgressOnly } from '@/ws/taskPatch'
import type {
  JobDetail as JobDetailType,
  EffectiveRetryPolicy,
  FailureSummary,
  RemainingBasis,
  Step,
  StepStatus,
  Task,
  TaskAttempt,
  TaskStatus,
  ListResponse,
} from '@/api/types'
import styles from './JobDetail.module.css'

// ── Constants ─────────────────────────────────────────────────────────────────

/** Task statuses that can be canceled (all non-terminal). */
const CANCELABLE: ReadonlySet<TaskStatus> = new Set(['pending', 'ready', 'assigned', 'running'])

// ── Helpers ───────────────────────────────────────────────────────────────────

function formatDateTime(iso: string | undefined): string {
  if (!iso) return '—'
  return new Date(iso).toLocaleString(undefined, {
    month: 'short',
    day: 'numeric',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  })
}

/** Returns true when all of the step's declared dependencies have status "completed". */
function stepDepsSatisfied(step: Step, statusByName: Map<string, StepStatus>): boolean {
  return (step.depends_on ?? []).every((name) => statusByName.get(name) === 'completed')
}

/** Formats an inherited-or-configured retry-policy field for display. */
function policyField(value: number | undefined, unit = ''): string {
  return value === undefined ? 'inherited' : `${value}${unit}`
}

/**
 * Compact one-line summary of the resolved retry policy, e.g.
 * "3 attempts · 30s delay · limit off" (a failure_limit of 0 means the
 * auto-park failure limit is off).
 */
function effectiveRetryText(policy: EffectiveRetryPolicy): string {
  const attempts = `${policy.max_attempts} ${policy.max_attempts === 1 ? 'attempt' : 'attempts'}`
  const delay = `${policy.retry_delay_seconds}s delay`
  const limit = policy.failure_limit === 0 ? 'limit off' : `limit ${policy.failure_limit}`
  return `${attempts} · ${delay} · ${limit}`
}

/**
 * "attempt N" label for a task that has failed at least once,
 * where N is the attempt currently in play (failed_attempts + 1).
 * Undefined when the task has never failed.
 */
function attemptLabel(task: Task): string | undefined {
  const failed = task.failed_attempts
  if (failed === undefined || failed <= 0) return undefined
  return `attempt ${failed + 1}`
}

/**
 * "retrying in Ns" hint for a ready task still backing off after a failed
 * attempt. Undefined once retry_after has passed or is unset.
 */
function retryingHint(task: Task, now: number): string | undefined {
  if (task.status !== 'ready' || task.retry_after === undefined) return undefined
  const retryAt = new Date(task.retry_after).getTime()
  if (retryAt <= now) return undefined
  return `retrying in ${formatDuration(retryAt - now)}`
}

/**
 * Job-level failure banner text built from the job's `failure_summary`
 * (present once at least one task has failed), e.g. "3 tasks failed —
 * execution timeout after 120s (2 reasons)".
 */
function failureBannerText(summary: FailureSummary): string {
  const { failed_count, dominant_reason, distinct_reasons } = summary
  const noun = failed_count === 1 ? 'task' : 'tasks'
  const reason = dominant_reason ?? 'see task details'
  const suffix = distinct_reasons > 1 ? ` (${distinct_reasons} reasons)` : ''
  return `${failed_count} ${noun} failed — ${reason}${suffix}`
}

// ── IdCell ────────────────────────────────────────────────────────────────────

// ── ParametersCell ────────────────────────────────────────────────────────────

function ParametersCell({ params }: { params: Record<string, string> | undefined }) {
  const [expanded, setExpanded] = useState(false)

  if (!params || Object.keys(params).length === 0) {
    return <span className={styles.muted}>—</span>
  }

  const entries = Object.entries(params)

  if (!expanded) {
    const preview = entries
      .slice(0, 2)
      .map(([k, v]) => `${k}=${v}`)
      .join(', ')
    const more = entries.length > 2 ? ` +${entries.length - 2}` : ''
    return (
      <button
        className={styles.paramsToggle}
        onClick={() => setExpanded(true)}
        type="button"
        title="Click to expand parameters"
      >
        {preview}
        {more}
      </button>
    )
  }

  return (
    <div className={styles.paramsExpanded}>
      {entries.map(([k, v]) => (
        <div key={k} className={styles.paramRow}>
          <span className={styles.paramKey}>{k}</span>
          <span className={styles.paramValue}>{v}</span>
        </div>
      ))}
      <button className={styles.paramsToggle} onClick={() => setExpanded(false)} type="button">
        Collapse
      </button>
    </div>
  )
}

// ── MetadataCard ──────────────────────────────────────────────────────────────

const REMAINING_NOTE: Record<RemainingBasis, string | undefined> = {
  finished: undefined,
  measured: "from this job's finished tasks",
  progress: "from running tasks' progress",
  estimate: 'from the estimate',
}

function MetadataCard({
  job,
  peakTaskName,
  canWrite,
  anchorMs,
  now,
}: {
  job: JobDetailType
  /** Name of the task that reached the job's peak memory, when it is loaded. */
  peakTaskName: string | undefined
  canWrite: boolean
  anchorMs: number
  now: number
}) {
  const note = job.remaining_basis === undefined ? undefined : REMAINING_NOTE[job.remaining_basis]
  const finished = TERMINAL_JOB_STATUSES.has(job.status)
  return (
    <div className={styles.metaCard}>
      <dl className={styles.metaGrid}>
        <div className={styles.metaField}>
          <dt>Job ID</dt>
          <dd>
            <CopyableId id={job.id} />
          </dd>
        </div>
        <div className={styles.metaField}>
          <dt>Progress</dt>
          <dd>
            <TaskProgressBar counts={job.task_counts} progressPercent={job.progress_percent} />
          </dd>
        </div>
        <div className={styles.metaField}>
          <dt>Status</dt>
          <dd>
            <StatusBadge status={job.status} />
          </dd>
        </div>
        <div className={styles.metaField}>
          <dt>Priority</dt>
          <dd>{job.priority}</dd>
        </div>
        <div className={styles.metaField}>
          <dt>Estimate</dt>
          <dd>
            <EstimateField
              jobId={job.id}
              seconds={job.estimated_seconds}
              editable={canWrite && !finished}
            />
          </dd>
        </div>
        <div className={styles.metaField}>
          <dt>Remaining</dt>
          <dd>
            <RemainingTime
              seconds={job.remaining_seconds}
              running={job.task_counts.running}
              anchorMs={anchorMs}
              now={now}
            />
            {note !== undefined && <span className={styles.metaNote}> {note}</span>}
          </dd>
        </div>
        {job.peak_memory_bytes !== undefined && (
          <div className={styles.metaField}>
            <dt>Peak memory</dt>
            <dd>
              {formatBytes(job.peak_memory_bytes)}
              {job.peak_memory_task_id !== undefined && (
                <span className={styles.metaNote}>
                  {' '}
                  · task {peakTaskName ?? truncateId(job.peak_memory_task_id)}
                </span>
              )}
            </dd>
          </div>
        )}
        <div className={styles.metaField}>
          <dt>Queue</dt>
          <dd>
            <Link to="/queues">{job.queue_name ?? job.queue_id}</Link>
          </dd>
        </div>
        <div className={styles.metaField}>
          <dt>Owner</dt>
          <dd>{job.owner}</dd>
        </div>
        <div className={styles.metaField}>
          <dt>Submitter</dt>
          <dd>{job.submitter}</dd>
        </div>
        {job.project !== undefined && (
          <div className={styles.metaField}>
            <dt>Project</dt>
            <dd>{job.project}</dd>
          </div>
        )}
        <div className={styles.metaField}>
          <dt>Submitted</dt>
          <dd>{formatDateTime(job.created_at)}</dd>
        </div>
        <div className={styles.metaField}>
          <dt>Started</dt>
          <dd>{formatDateTime(job.started_at)}</dd>
        </div>
        <div className={styles.metaField}>
          <dt>Ended</dt>
          <dd>{formatDateTime(job.completed_at)}</dd>
        </div>
        <div className={styles.metaField}>
          <dt>Max attempts</dt>
          <dd>{policyField(job.max_attempts)}</dd>
        </div>
        <div className={styles.metaField}>
          <dt>Retry delay</dt>
          <dd>{policyField(job.retry_delay_seconds, 's')}</dd>
        </div>
        <div className={styles.metaField}>
          <dt>Failure limit</dt>
          <dd>{policyField(job.failure_limit)}</dd>
        </div>
        {job.effective_retry !== undefined && (
          <div className={styles.metaField}>
            <dt>Retries</dt>
            <dd>{effectiveRetryText(job.effective_retry)}</dd>
          </div>
        )}
      </dl>
    </div>
  )
}

// ── AttemptTimeline ───────────────────────────────────────────────────────────

interface AttemptTimelineProps {
  taskId: string
  workerNamesById: ReadonlyMap<string, string>
  now: number
}

function AttemptEntry({
  attempt,
  workerNamesById,
  now,
}: {
  attempt: TaskAttempt
  workerNamesById: ReadonlyMap<string, string>
  now: number
}) {
  return (
    <li className={styles.attemptItem}>
      <div className={styles.attemptHeader}>
        <span className={styles.attemptNumber}>Attempt {attempt.attempt_number}</span>
        <StatusBadge status={attempt.status} />
        {attempt.worker_id !== undefined && (
          <Link
            to={`/workers/${attempt.worker_id}`}
            className={styles.workerLink}
            title={attempt.worker_id}
          >
            {workerNamesById.get(attempt.worker_id) ?? truncateId(attempt.worker_id)}
          </Link>
        )}
        {attempt.exit_code !== undefined && (
          <span className={styles.attemptExit}>exit {attempt.exit_code}</span>
        )}
        {attempt.peak_memory_bytes !== undefined && (
          <span className={styles.attemptPeak}>peak {formatBytes(attempt.peak_memory_bytes)}</span>
        )}
        <span className={styles.attemptSpan}>
          {formatDateTime(attempt.started_at)} → {formatDateTime(attempt.ended_at)} ·{' '}
          {formatTimespan(attempt.started_at, attempt.ended_at, now)}
        </span>
      </div>
      {attempt.message !== undefined && attempt.message !== '' && (
        <p className={styles.attemptMessage}>{attempt.message}</p>
      )}
    </li>
  )
}

/** Attempt-history timeline rendered inside a task row's expanded detail row. */
function AttemptTimeline({ taskId, workerNamesById, now }: AttemptTimelineProps) {
  const { data, isLoading, isError } = useTaskAttempts(taskId)
  const attempts = data?.items ?? []

  if (isLoading) {
    return <p className={styles.attemptsMuted}>Loading attempts…</p>
  }
  if (isError) {
    return <p className={styles.attemptsMuted}>Failed to load attempts.</p>
  }
  if (attempts.length === 0) {
    return <p className={styles.attemptsMuted}>No attempts recorded yet.</p>
  }

  return (
    <ol className={styles.attemptList}>
      {attempts.map((attempt) => (
        <AttemptEntry
          key={attempt.attempt_number}
          attempt={attempt}
          workerNamesById={workerNamesById}
          now={now}
        />
      ))}
    </ol>
  )
}

// ── TaskRow ───────────────────────────────────────────────────────────────────

interface TaskRowProps {
  task: Task
  jobId: string
  isRetrying: boolean
  retryError: string | undefined
  onRetry: (taskId: string) => void
  isCanceling: boolean
  cancelError: string | undefined
  onCancel: (taskId: string) => void
  workerNamesById: ReadonlyMap<string, string>
  now: number
  isSelected: boolean
  onToggleSelect: (id: string) => void
  /** True when this task's enclosing step has all its dependencies completed. */
  depsSatisfied: boolean
  /** True when the current principal may cancel/retry tasks (`jobs.write`). */
  canWrite: boolean
}

function TaskRow({
  task,
  jobId,
  isRetrying,
  retryError,
  onRetry,
  isCanceling,
  cancelError,
  onCancel,
  workerNamesById,
  now,
  isSelected,
  onToggleSelect,
  depsSatisfied,
  canWrite,
}: TaskRowProps) {
  // While a retry is in-flight, show pending to signal the task is queued.
  const displayStatus: TaskStatus = isRetrying ? 'pending' : task.status
  const canRetry = RETRYABLE_TASK_STATUSES.has(task.status) && !isRetrying && depsSatisfied
  const canCancel = CANCELABLE.has(task.status) && !isCanceling
  const endTime = taskEndTime(task)
  const attemptText = attemptLabel(task)
  const retryingText = retryingHint(task, now)

  const [attemptsExpanded, setAttemptsExpanded] = useState(false)
  const detailRowId = `task-${task.id}-attempts`

  return (
    <>
      <tr
        className={
          [isRetrying ? styles.retryingRow : '', isCanceling ? styles.cancelingRow : '']
            .filter(Boolean)
            .join(' ') || undefined
        }
      >
        <td className={styles.expandCell}>
          <button
            type="button"
            className={styles.expandToggle}
            aria-expanded={attemptsExpanded}
            aria-controls={detailRowId}
            aria-label={
              attemptsExpanded ? `Hide attempts for ${task.name}` : `Show attempts for ${task.name}`
            }
            onClick={() => setAttemptsExpanded((prev) => !prev)}
          >
            <ChevronDown className={attemptsExpanded ? styles.expandIconOpen : styles.expandIcon} />
          </button>
        </td>
        <td className={styles.checkCell}>
          {canWrite &&
            (CANCELABLE.has(task.status) ||
              (RETRYABLE_TASK_STATUSES.has(task.status) && depsSatisfied)) && (
              <input
                type="checkbox"
                aria-label={`Select task ${task.name}`}
                checked={isSelected}
                onChange={() => onToggleSelect(task.id)}
              />
            )}
        </td>
        <td>
          <CopyableId id={task.id} />
        </td>
        <td>
          <ParametersCell params={task.parameters} />
        </td>
        <td>
          <StatusBadge status={displayStatus} />
          {attemptText !== undefined && (
            <span className={styles.attemptLabel ?? ''}>{attemptText}</span>
          )}
          {retryingText !== undefined && (
            <span className={styles.retryingHint ?? ''}>{retryingText}</span>
          )}
          {task.unschedulable_reason !== undefined && (
            <UnschedulableBadge
              reason={task.unschedulable_reason}
              className={styles.unschedulableBadge ?? ''}
            />
          )}
          {task.failure_reason !== undefined && task.failure_reason !== '' && (
            <span className={styles.failureReason ?? ''} title={task.failure_reason}>
              {task.failure_reason}
            </span>
          )}
          {task.status === 'running' && (
            <TaskRunProgress
              progress={task.progress}
              statusText={task.status_text}
              startedAt={task.assigned_at}
              now={now}
            />
          )}
        </td>
        <td>
          {task.assigned_worker_id !== undefined ? (
            <Link
              to={`/workers/${task.assigned_worker_id}`}
              className={styles.workerLink}
              title={task.assigned_worker_id}
            >
              {workerNamesById.get(task.assigned_worker_id) ?? truncateId(task.assigned_worker_id)}
            </Link>
          ) : (
            <span className={styles.muted}>—</span>
          )}
        </td>
        <td>{formatDateTime(task.assigned_at)}</td>
        <td>{formatTimespan(task.assigned_at, endTime, now)}</td>
        <td>
          {task.peak_memory_bytes !== undefined ? (
            formatBytes(task.peak_memory_bytes)
          ) : (
            <span className={styles.muted}>—</span>
          )}
        </td>
        <td>
          <div className={styles.actionCell}>
            <Link
              to={`/jobs/${jobId}/tasks/${task.id}/logs`}
              className={styles.logsLink}
              title="Logs"
              aria-label={`View logs for task ${task.name}`}
            >
              <Document />
            </Link>
            {canWrite && (canRetry || isRetrying) && (
              <IconButton
                icon={<Rotate />}
                className={styles.retryBtn}
                onClick={() => onRetry(task.id)}
                busy={isRetrying}
                title="Retry"
                label={`Retry task ${task.name}`}
              />
            )}
            {canWrite && (canCancel || isCanceling) && (
              <IconButton
                icon={<X />}
                className={styles.cancelBtn}
                onClick={() => onCancel(task.id)}
                busy={isCanceling}
                title="Cancel"
                label={`Cancel task ${task.name}`}
              />
            )}
          </div>
        </td>
      </tr>
      {attemptsExpanded && (
        <tr id={detailRowId} className={styles.attemptsRow}>
          <td colSpan={10}>
            <AttemptTimeline taskId={task.id} workerNamesById={workerNamesById} now={now} />
          </td>
        </tr>
      )}
      {(retryError !== undefined || cancelError !== undefined) && (
        <tr className={styles.inlineError}>
          <td colSpan={10}>
            {retryError !== undefined && <>Retry failed: {retryError}</>}
            {retryError !== undefined && cancelError !== undefined && ' '}
            {cancelError !== undefined && <>Cancel failed: {cancelError}</>}
          </td>
        </tr>
      )}
    </>
  )
}

// ── StepSection ───────────────────────────────────────────────────────────────

function stepCountsFromTasks(tasks: Task[]) {
  let running = 0
  let succeeded = 0
  let failed = 0
  for (const t of tasks) {
    if (t.status === 'running') running++
    else if (t.status === 'succeeded') succeeded++
    else if (t.status === 'failed') failed++
  }
  return { total: tasks.length, running, succeeded, failed }
}

interface StepSectionProps {
  step: Step
  /** The step's tasks left by the search and status filter, in the API's order. */
  tasks: Task[]
  /** Every task of the step, for the header counts. */
  allTasks: Task[]
  /** The step's chosen sort; undefined keeps the API's order. */
  sort: TaskSort | undefined
  onSort: (field: TaskSortField) => void
  jobId: string
  retryingIds: ReadonlySet<string>
  retryErrors: ReadonlyMap<string, string>
  onRetry: (taskId: string) => void
  cancelingIds: ReadonlySet<string>
  cancelErrors: ReadonlyMap<string, string>
  onCancel: (taskId: string) => void
  workerNamesById: ReadonlyMap<string, string>
  now: number
  selectedTaskIds: ReadonlySet<string>
  onToggleSelect: (id: string) => void
  onToggleStep: () => void
  /** True when all of this step's declared dependencies have status "completed". */
  depsSatisfied: boolean
  /** True when the current principal may cancel/retry tasks (`jobs.write`). */
  canWrite: boolean
}

function StepSection({
  step,
  tasks,
  allTasks,
  sort,
  onSort,
  jobId,
  retryingIds,
  retryErrors,
  onRetry,
  cancelingIds,
  cancelErrors,
  onCancel,
  workerNamesById,
  now,
  selectedTaskIds,
  onToggleSelect,
  onToggleStep,
  depsSatisfied,
  canWrite,
}: StepSectionProps) {
  const counts = stepCountsFromTasks(allTasks)
  // Only a Duration sort changes with the clock; the others are stable between ticks.
  const sortNow = sort?.field === 'duration' ? now : 0
  const rows = useMemo(
    () =>
      sortTasks(tasks, sort, {
        now: sortNow,
        // Sort by the label the Worker column shows.
        workerName: (id) => workerNamesById.get(id) ?? truncateId(id),
      }),
    [tasks, sort, sortNow, workerNamesById],
  )
  const sortableTh = (field: TaskSortField, label: string) => (
    <SortableHeader
      label={label}
      direction={sort?.field === field ? sort.dir : undefined}
      onSort={() => onSort(field)}
    />
  )
  const deps = step.depends_on ?? []
  const selectableInStep = tasks.filter(
    (t) => CANCELABLE.has(t.status) || (RETRYABLE_TASK_STATUSES.has(t.status) && depsSatisfied),
  )

  return (
    <section className={styles.stepSection} aria-label={`Step: ${step.name}`}>
      <div className={styles.stepHeader}>
        <div className={styles.stepTitleRow}>
          <h2 className={styles.stepName}>{step.name}</h2>
          <StatusBadge status={step.status} />
        </div>
        {deps.length > 0 && <p className={styles.stepDependsOn}>Depends on: {deps.join(', ')}</p>}
        <div className={styles.stepCounts}>
          <span>
            <span className={styles.countValue}>{counts.total}</span> total
          </span>
          <span>
            <span className={styles.countValue}>{counts.running}</span> running
          </span>
          <span>
            <span className={styles.countValue}>{counts.succeeded}</span> succeeded
          </span>
          {counts.failed > 0 && (
            <span className={styles.countFailed}>
              <span className={styles.countValue}>{counts.failed}</span> failed
            </span>
          )}
        </div>
      </div>

      {tasks.length > 0 ? (
        <div className={styles.tableWrap}>
          <table className={styles.taskTable} aria-label={`Tasks for step ${step.name}`}>
            <thead>
              <tr>
                <th aria-label="Expand attempts" className={styles.expandCell} />
                <th className={styles.checkCell}>
                  {canWrite && (
                    <input
                      type="checkbox"
                      aria-label={`Select all tasks in step ${step.name}`}
                      checked={
                        selectableInStep.length > 0 &&
                        selectableInStep.every((t) => selectedTaskIds.has(t.id))
                      }
                      disabled={selectableInStep.length === 0}
                      onChange={onToggleStep}
                    />
                  )}
                </th>
                <th>Task ID</th>
                <th>Parameters</th>
                {sortableTh('status', 'Status')}
                {sortableTh('worker', 'Worker')}
                {sortableTh('start', 'Start time')}
                {sortableTh('duration', 'Duration')}
                <th>Peak memory</th>
                <th aria-label="Actions" />
              </tr>
            </thead>
            <tbody>
              {rows.map((task) => (
                <TaskRow
                  key={task.id}
                  task={task}
                  jobId={jobId}
                  isRetrying={retryingIds.has(task.id)}
                  retryError={retryErrors.get(task.id)}
                  onRetry={onRetry}
                  isCanceling={cancelingIds.has(task.id)}
                  cancelError={cancelErrors.get(task.id)}
                  onCancel={onCancel}
                  workerNamesById={workerNamesById}
                  now={now}
                  isSelected={selectedTaskIds.has(task.id)}
                  onToggleSelect={onToggleSelect}
                  depsSatisfied={depsSatisfied}
                  canWrite={canWrite}
                />
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <p className={styles.emptyTasks}>No tasks for this step.</p>
      )}
    </section>
  )
}

// ── Job actions ───────────────────────────────────────────────────────────────

interface JobActionButton {
  verb: JobAction
  show: boolean
  label: string
  text: string
  icon: ReactNode
  className: string | undefined
}

/**
 * The job's Pause/Resume, Cancel, Re-run failed and Delete buttons, each
 * offered only in the states `lib/jobStatus` says the server accepts it in.
 */
function JobActions({ job, action }: { job: JobDetailType; action: ActionRunner<JobAction> }) {
  const jobActions = useJobActions()
  const navigate = useNavigate()
  const { showToast } = useToast()

  // Nothing else may run against a job that is being deleted.
  const deleting = action.isBusy('Delete', job.id)

  const run = (verb: JobAction) => {
    if (verb !== 'Delete') {
      void action.run(verb, [job.id], jobActions[verb])
      return
    }
    if (!window.confirm(`Delete job "${job.name}" and all its data? This cannot be undone.`)) return
    // The job is gone once the delete lands, so return to the list and say
    // so there; a failed delete stays here and reports itself like any other
    // action.
    void action.run('Delete', [job.id], async (id) => {
      await jobActions.Delete(id)
      showToast(`Job "${job.name}" deleted`, 'success')
      // Replace: Back must not return to the deleted job.
      void navigate('/jobs', { replace: true })
    })
  }

  const buttons: JobActionButton[] = [
    {
      verb: 'Pause',
      show: canPauseJob(job),
      label: 'Pause job',
      text: 'Pause',
      icon: <Pause />,
      className: styles.jobPauseBtn,
    },
    {
      verb: 'Resume',
      show: canResumeJob(job),
      label: 'Resume job',
      text: 'Resume',
      icon: <Play />,
      className: styles.jobResumeBtn,
    },
    {
      verb: 'Cancel',
      show: canCancelJob(job),
      label: 'Cancel job',
      text: 'Cancel',
      icon: <X />,
      className: styles.jobCancelBtn,
    },
    {
      verb: 'Retry',
      show: canRetryJob(job),
      label: 'Re-run failed tasks',
      text: 'Re-run failed',
      icon: <Rotate />,
      className: styles.jobRetryBtn,
    },
    {
      verb: 'Delete',
      show: true,
      label: 'Delete job',
      text: 'Delete',
      icon: <Trash />,
      className: styles.jobDeleteBtn,
    },
  ]

  return (
    <div className={styles.jobActions} role="group" aria-label="Job actions">
      {buttons
        .filter((b) => b.show)
        .map(({ verb, label, text, icon, className }) => (
          <IconButton
            key={verb}
            icon={icon}
            label={label}
            className={className}
            busy={action.isBusy(verb, job.id)}
            disabled={deleting}
            onClick={() => run(verb)}
          >
            {text}
          </IconButton>
        ))}
    </div>
  )
}

// ── Main component ────────────────────────────────────────────────────────────

/**
 * The job page, remounted per job: moving from one job to another (an upstream
 * link) starts with no action failures, task selections or search carried over.
 */
export default function JobDetailPage() {
  const { id } = useParams<{ id: string }>()
  return <JobDetail key={id} jobId={id ?? ''} />
}

function JobDetail({ jobId }: { jobId: string }) {
  const { principal } = useAuth()
  const canWrite = can(principal, 'jobs.write')

  const { data: job, isLoading, isError, error, dataUpdatedAt: jobUpdatedAt } = useGetJob(jobId)
  const {
    data: tasksPage,
    isLoading: tasksLoading,
    dataUpdatedAt: tasksUpdatedAt,
  } = useListTasks(jobId, { limit: 1000 })

  // Worker display names for the task list (tasks only carry assigned_worker_id).
  // Prefer the human-readable name, falling back to hostname — matching the
  // worker list/detail pages.
  const { data: workersPage } = useListWorkers({ limit: 1000 })
  const workerNamesById = useMemo(() => {
    const map = new Map<string, string>()
    for (const worker of workersPage?.items ?? []) {
      map.set(worker.id, worker.name || worker.hostname)
    }
    return map
  }, [workersPage])

  const queryClient = useQueryClient()
  const retryTask = useRetryTask()
  const setJobLabels = useSetJobLabels()
  const [retryingIds, setRetryingIds] = useState<Set<string>>(new Set())
  const [retryErrors, setRetryErrors] = useState<Map<string, string>>(new Map())
  const cancelTask = useCancelTask()
  const [cancelingIds, setCancelingIds] = useState<Set<string>>(new Set())
  const [cancelErrors, setCancelErrors] = useState<Map<string, string>>(new Map())
  const jobAction = useActionRunner<JobAction>('jobs')

  const [selectedTaskIds, setSelectedTaskIds] = useState<Set<string>>(new Set())
  const [taskSearch, setTaskSearch] = useState('')
  const [statusFilter, setStatusFilter] = useState<TaskStatusFilter>('')
  // Kept here so a step's sort survives a filter unmounting its StepSection.
  const [stepSorts, setStepSorts] = useState<ReadonlyMap<string, TaskSort>>(new Map())
  const sortStep = (stepId: string, field: TaskSortField) => {
    setStepSorts((prev) => {
      const next = new Map(prev)
      const sort = nextTaskSort(prev.get(stepId), field)
      if (sort === undefined) next.delete(stepId)
      else next.set(stepId, sort)
      return next
    })
  }

  const toggleTask = useCallback((id: string) => {
    setSelectedTaskIds((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }, [])

  // Group tasks by step_id so each StepSection can access its tasks directly.
  const tasksByStepId = useMemo(() => {
    const map = new Map<string, Task[]>()
    for (const task of tasksPage?.items ?? []) {
      const arr = map.get(task.step_id) ?? []
      arr.push(task)
      map.set(task.step_id, arr)
    }
    return map
  }, [tasksPage])

  // Steps sorted by step_order (the server returns them in that order too).
  const sortedSteps = useMemo(
    () => [...(job?.steps ?? [])].sort((a, b) => a.step_order - b.step_order),
    [job?.steps],
  )

  const statusOptions = useMemo(() => {
    const counts = countByStatusFilter(tasksPage?.items ?? [])
    return TASK_STATUS_FILTERS.map((f) => ({ ...f, count: counts[f.value] }))
  }, [tasksPage])

  // The steps left by the search and status filter, each with the tasks it shows.
  const filtering = taskSearch.trim() !== '' || statusFilter !== ''
  const visibleSteps = useMemo(
    () =>
      sortedSteps.flatMap((step) => {
        const stepTasks = tasksByStepId.get(step.id) ?? []
        const searched = matchesSearch(step.name, taskSearch)
          ? stepTasks
          : stepTasks.filter((t) => matchesSearch(t.name, taskSearch))
        const visible =
          statusFilter === ''
            ? searched
            : searched.filter((t) => matchesStatusFilter(t.status, statusFilter))
        if (filtering && visible.length === 0) return []
        return [{ step, stepTasks, visible }]
      }),
    [sortedSteps, tasksByStepId, taskSearch, statusFilter, filtering],
  )

  // Map of step name → step status, used to evaluate cross-step dependency satisfaction.
  const stepStatusByName = useMemo(() => {
    const map = new Map<string, StepStatus>()
    for (const step of job?.steps ?? []) {
      map.set(step.name, step.status)
    }
    return map
  }, [job?.steps])

  // Per-step: whether all declared dependencies are completed (mirrors backend allDepsCompleted).
  const depsSatisfiedByStepId = useMemo(() => {
    const map = new Map<string, boolean>()
    for (const step of sortedSteps) {
      map.set(step.id, stepDepsSatisfied(step, stepStatusByName))
    }
    return map
  }, [sortedSteps, stepStatusByName])

  // Per-task: inherit the enclosing step's dependency-satisfied flag.
  const depsSatisfiedByTaskId = useMemo(() => {
    const map = new Map<string, boolean>()
    for (const [stepId, tasks] of tasksByStepId) {
      const sat = depsSatisfiedByStepId.get(stepId) ?? true
      for (const t of tasks) {
        map.set(t.id, sat)
      }
    }
    return map
  }, [tasksByStepId, depsSatisfiedByStepId])

  // ── WS-driven task-level updates ─────────────────────────────────

  // Debounce job-detail invalidation so rapid task bursts only trigger one
  // background re-fetch (which refreshes step statuses, job aggregate status, etc.)
  const invalidateTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(
    () => () => {
      if (invalidateTimerRef.current) clearTimeout(invalidateTimerRef.current)
    },
    [],
  )

  const scheduleDetailInvalidate = useCallback(() => {
    // Never reset a pending timer: a steady event stream would starve it.
    if (invalidateTimerRef.current) return
    invalidateTimerRef.current = setTimeout(() => {
      invalidateTimerRef.current = null
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.detail(jobId) })
      // Use a 3-element prefix — queryKeys.tasks.list(jobId) appends an
      // undefined 4th element that partialDeepEqual treats as a mismatch
      // against the active key's { limit: 1000 } params object.
      void queryClient.invalidateQueries({ queryKey: ['tasks', 'list', jobId] })
    }, 5_000)
  }, [queryClient, jobId])

  // Subscribe to per-job task updates.
  useWebSocket(`jobs/${jobId}/tasks`, (payload) => {
    if (!isTaskEvent(payload)) return

    // Patch the task in the cached task lists immediately. Restricted to the
    // per-job list keys: ['tasks'] alone also matches single-task entries
    // (queryKeys.tasks.detail), which hold a bare Task with no `items`.
    let prevTask: Task | undefined
    queryClient.setQueriesData<ListResponse<Task>>(
      { queryKey: ['tasks', 'list', jobId] },
      (old) => {
        if (!old) return old
        const idx = old.items.findIndex((t) => t.id === payload.task_id)
        if (idx === -1) return old
        const prev = old.items[idx]
        if (!prev || isStaleEvent(payload, prev)) return old
        prevTask ??= prev
        const newItems = [...old.items]
        newItems[idx] = patchTaskFromEvent(prev, payload)
        return { ...old, items: newItems }
      },
    )

    // Refetch this task's attempt history when its status changes (e.g. a new
    // attempt lands after a retry). Progress-only events skip it: they arrive
    // every few seconds and the attempt list does not change. No-op if the row
    // is collapsed — the query is inactive.
    if (!isProgressOnly(prevTask, payload)) {
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.attempts(payload.task_id) })
    }

    // Schedule a background sync to refresh step statuses and job aggregate status.
    scheduleDetailInvalidate()
  })

  // Also subscribe to the "jobs" subject to capture job-level status changes
  // (e.g. the job transitioning from running → completed).
  useWebSocket('jobs', (payload) => {
    if (!isJobEvent(payload) || payload.job_id !== jobId) return
    // 'removed' means the job was hard-deleted; skip the optimistic patch and
    // let the query invalidation (triggered by the delete mutation) handle it.
    if (payload.status === JOB_REMOVED_STATUS) return
    if (payload.change !== undefined) {
      // The estimate or note changed, not the status, and the event's status
      // may be stale, so refetch instead.
      void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.detail(jobId) })
      return
    }

    const { status, updated_at } = payload
    queryClient.setQueriesData<JobDetailType>(
      { queryKey: queryKeys.jobs.detail(jobId), exact: true },
      (old) => {
        if (!old || isStaleEvent(payload, old)) return old
        return { ...old, status, updated_at }
      },
    )
  })

  // ── Live clock ──────────────────────────────────────────────────
  // Tick every second while the job is active so task durations and the
  // "Updated X ago" label stay alive; otherwise 30s.
  const jobActive = job?.status === 'running' || job?.status === 'pending'
  const now = useLiveNow(jobActive)

  const lastUpdated = Math.max(jobUpdatedAt, tasksUpdatedAt)

  // ── Manual refresh ───────────────────────────────────────────────

  const handleRefresh = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: queryKeys.jobs.detail(jobId) })
    void queryClient.invalidateQueries({ queryKey: ['tasks', 'list', jobId] })
  }, [queryClient, jobId])

  // ── Retry ─────────────────────────────────────────────────────────────────

  const handleRetry = useCallback(
    async (taskId: string) => {
      setRetryingIds((prev) => new Set(prev).add(taskId))
      setRetryErrors((prev) => {
        const n = new Map(prev)
        n.delete(taskId)
        return n
      })

      try {
        await retryTask.mutateAsync(taskId)
      } catch (err) {
        setRetryErrors((prev) =>
          new Map(prev).set(taskId, err instanceof Error ? err.message : 'Retry failed'),
        )
      } finally {
        setRetryingIds((prev) => {
          const n = new Set(prev)
          n.delete(taskId)
          return n
        })
        setSelectedTaskIds((prev) => {
          const n = new Set(prev)
          n.delete(taskId)
          return n
        })
      }
    },
    [retryTask],
  )

  // ── Cancel ────────────────────────────────────────────────────────────────

  const handleCancel = useCallback(
    async (taskId: string) => {
      setCancelingIds((prev) => new Set(prev).add(taskId))
      setCancelErrors((prev) => {
        const n = new Map(prev)
        n.delete(taskId)
        return n
      })

      try {
        await cancelTask.mutateAsync(taskId)
      } catch (err) {
        setCancelErrors((prev) =>
          new Map(prev).set(taskId, err instanceof Error ? err.message : 'Cancel failed'),
        )
      } finally {
        setCancelingIds((prev) => {
          const n = new Set(prev)
          n.delete(taskId)
          return n
        })
        setSelectedTaskIds((prev) => {
          const n = new Set(prev)
          n.delete(taskId)
          return n
        })
      }
    },
    [cancelTask],
  )

  // ── Bulk selection ────────────────────────────────────────────────────────

  const selectedTasks = useMemo(
    () => (tasksPage?.items ?? []).filter((t) => selectedTaskIds.has(t.id)),
    [tasksPage, selectedTaskIds],
  )
  const selectedCancelable = useMemo(
    () => selectedTasks.filter((t) => CANCELABLE.has(t.status)),
    [selectedTasks],
  )
  const selectedRetryable = useMemo(
    () =>
      selectedTasks.filter(
        (t) => RETRYABLE_TASK_STATUSES.has(t.status) && (depsSatisfiedByTaskId.get(t.id) ?? true),
      ),
    [selectedTasks, depsSatisfiedByTaskId],
  )

  // Count of selected tasks that are still actionable (excludes ghost selections
  // for tasks that have since transitioned to a non-selectable terminal state,
  // and dep-blocked retryable tasks that can't meaningfully run in isolation).
  const activeSelectedCount = useMemo(
    () =>
      selectedTasks.filter(
        (t) =>
          CANCELABLE.has(t.status) ||
          (RETRYABLE_TASK_STATUSES.has(t.status) && (depsSatisfiedByTaskId.get(t.id) ?? true)),
      ).length,
    [selectedTasks, depsSatisfiedByTaskId],
  )

  const handleBulkCancel = useCallback(async () => {
    for (const t of selectedCancelable) {
      await handleCancel(t.id)
    }
  }, [selectedCancelable, handleCancel])

  const handleBulkRetry = useCallback(async () => {
    for (const t of selectedRetryable) {
      await handleRetry(t.id)
    }
  }, [selectedRetryable, handleRetry])

  if (isLoading) {
    return (
      <div className={styles.page}>
        <PageHeader title="Job Details" subtitle="Loading…" />
        <p className={styles.loadingPlaceholder}>Loading job details…</p>
      </div>
    )
  }

  if (isError || job === undefined) {
    return (
      <div className={styles.page}>
        <PageHeader title="Job Details" />
        <ErrorBanner>
          Failed to load job: {error instanceof Error ? error.message : 'Unknown error'}
        </ErrorBanner>
      </div>
    )
  }

  return (
    <div className={styles.page}>
      <PageHeader
        title="Job Details"
        action={
          <RefreshControls
            onRefresh={handleRefresh}
            label="Refresh job data"
            updatedAt={lastUpdated}
            now={now}
          >
            <StatusBadge status={job.status} />
          </RefreshControls>
        }
      />

      {job.failure_summary !== undefined && (
        <ErrorBanner>
          <span>{failureBannerText(job.failure_summary)}</span>
        </ErrorBanner>
      )}

      {job.park_reason !== undefined && job.park_reason !== '' && (
        <ErrorBanner variant="warning">
          <span>Auto-parked — {job.park_reason}</span>
        </ErrorBanner>
      )}

      {[...jobAction.errors].map(([verb, message]) => (
        <ErrorBanner key={verb}>{message}</ErrorBanner>
      ))}

      <div className={styles.jobNameArea}>
        <h2 className={styles.jobName}>{job.name}</h2>
        {canWrite && <JobActions job={job} action={jobAction} />}
        <LabelsField
          labels={job.labels}
          editable={canWrite}
          onSave={(labels) => setJobLabels.mutateAsync({ id: job.id, labels })}
          className={styles.jobLabels}
        />
        <JobNoteField
          jobId={job.id}
          note={job.note}
          editable={canWrite}
          className={styles.jobNote}
        />
      </div>

      <MetadataCard
        job={job}
        peakTaskName={tasksPage?.items.find((t) => t.id === job.peak_memory_task_id)?.name}
        canWrite={canWrite}
        anchorMs={job.received_at ?? jobUpdatedAt}
        now={now}
      />

      {job.excluded_workers.length > 0 && (
        <div className={styles.dependsOnSection}>
          <h2 className={styles.sectionTitle}>Excluded workers</h2>
          <ul className={styles.excludedList}>
            {job.excluded_workers.map((w) => (
              <li key={w.worker_id}>
                <Link to={`/workers/${w.worker_id}`} className={styles.dependsOnLink}>
                  {w.worker_name || w.worker_id}
                </Link>
                <span className={styles.excludedMeta}>
                  {exclusionSummary(w.failures, w.excluded_until, now)}
                </span>
              </li>
            ))}
          </ul>
        </div>
      )}

      {job.depends_on !== undefined && job.depends_on.length > 0 && (
        <div className={styles.dependsOnSection}>
          <h2 className={styles.sectionTitle}>Waiting on</h2>
          <ul className={styles.dependsOnList}>
            {job.depends_on.map((upstreamId) => (
              <li key={upstreamId}>
                <Link to={`/jobs/${upstreamId}`} className={styles.dependsOnLink}>
                  {upstreamId}
                </Link>
              </li>
            ))}
          </ul>
        </div>
      )}

      <div className={styles.stepsContainer}>
        <div className={styles.stepsHeader}>
          <h2 className={styles.sectionTitle}>Steps</h2>
          <FilterToolbar
            variant="inline"
            statuses={statusOptions}
            activeStatus={statusFilter}
            onStatusChange={(v) => setStatusFilter(v as TaskStatusFilter)}
            search={taskSearch}
            onSearchChange={setTaskSearch}
            searchPlaceholder="Search tasks by name…"
            searchLabel="Search tasks"
          />
        </div>
        {tasksLoading && <p className={styles.muted}>Loading tasks…</p>}
        {visibleSteps.map(({ step, stepTasks, visible: visibleTasks }) => {
          const depsSatisfied = depsSatisfiedByStepId.get(step.id) ?? true
          // select-all is scoped to the tasks visible under the active search filter
          const selectable = visibleTasks.filter(
            (t) =>
              CANCELABLE.has(t.status) || (RETRYABLE_TASK_STATUSES.has(t.status) && depsSatisfied),
          )
          const allSelected =
            selectable.length > 0 && selectable.every((t) => selectedTaskIds.has(t.id))
          return (
            <StepSection
              key={step.id}
              step={step}
              tasks={visibleTasks}
              allTasks={stepTasks}
              sort={stepSorts.get(step.id)}
              onSort={(field) => sortStep(step.id, field)}
              jobId={jobId}
              retryingIds={retryingIds}
              retryErrors={retryErrors}
              onRetry={(taskId) => void handleRetry(taskId)}
              cancelingIds={cancelingIds}
              cancelErrors={cancelErrors}
              onCancel={(taskId) => void handleCancel(taskId)}
              workerNamesById={workerNamesById}
              now={now}
              selectedTaskIds={selectedTaskIds}
              onToggleSelect={toggleTask}
              onToggleStep={() => {
                setSelectedTaskIds((prev) => {
                  const next = new Set(prev)
                  if (allSelected) {
                    selectable.forEach((t) => next.delete(t.id))
                  } else {
                    selectable.forEach((t) => next.add(t.id))
                  }
                  return next
                })
              }}
              depsSatisfied={depsSatisfied}
              canWrite={canWrite}
            />
          )
        })}
        {sortedSteps.length === 0 && !tasksLoading && (
          <p className={styles.muted}>No steps found.</p>
        )}
        {sortedSteps.length > 0 && visibleSteps.length === 0 && !tasksLoading && (
          <p className={styles.muted}>No tasks match the filter.</p>
        )}
      </div>

      {canWrite && activeSelectedCount > 0 && (
        <BulkBar count={activeSelectedCount} onClear={() => setSelectedTaskIds(new Set())}>
          <button
            className={styles.bulkCancelBtn}
            onClick={() => void handleBulkCancel()}
            disabled={selectedCancelable.length === 0 || cancelTask.isPending}
            type="button"
            aria-label={`Cancel selected (${selectedCancelable.length})`}
          >
            <X />
            Cancel {selectedCancelable.length}
          </button>
          <button
            className={styles.bulkRetryBtn}
            onClick={() => void handleBulkRetry()}
            disabled={selectedRetryable.length === 0 || retryTask.isPending}
            type="button"
            aria-label={`Retry selected (${selectedRetryable.length})`}
          >
            <Rotate />
            Retry {selectedRetryable.length}
          </button>
        </BulkBar>
      )}
    </div>
  )
}
