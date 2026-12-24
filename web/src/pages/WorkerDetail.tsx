// SPDX-License-Identifier: AGPL-3.0-or-later

import { useState, useCallback, useRef, useEffect } from 'react'
import { useParams, Link } from 'react-router'
import { useQueryClient } from '@tanstack/react-query'
import DiagnosticsPanel from '@/components/DiagnosticsPanel'
import PageHeader from '@/components/PageHeader'
import StatusBadge from '@/components/StatusBadge'
import { Check, Copy } from '@/components/icons'
import ErrorBanner from '@/components/ErrorBanner'
import RetryWorkerFailuresDialog from '@/components/RetryWorkerFailuresDialog'
import RefreshControls from '@/components/RefreshControls'
import { useGetWorker, useListAllFarmQueues, queryKeys } from '@/api/queries'
import { useDisableWorker, useEnableWorker } from '@/api/mutations'
import { useAuth } from '@/auth/context'
import { can } from '@/auth/policy'
import { useWebSocket } from '@/ws/context'
import { isWorkerEvent, WORKER_REMOVED_STATUS } from '@/ws/events'
import type { WorkerDetail as WorkerDetailType } from '@/api/types'
import { useLiveNow } from '@/hooks/useLiveNow'
import { formatTimespan, formatUptime } from '@/lib/time'
import { truncateId } from '@/lib/id'
import { exclusionSummary } from '@/lib/exclusion'
import { formatBytes, formatMiB } from '@/lib/bytes'
import { formatInteger } from '@/lib/number'
import styles from './WorkerDetail.module.css'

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

// ── QueueNames ────────────────────────────────────────────────────────────────

/**
 * The worker's queues by name, "Any queue" when it lists none. A queue the
 * farm does not have, or any queue of a worker with no farm, shows as its ID.
 * The farm's queues are fetched only when there is a list to name.
 */
function QueueNames({ farmId, queueIds }: { farmId: string; queueIds: string[] }) {
  const { data } = useListAllFarmQueues(queueIds.length > 0 ? farmId : '')
  if (queueIds.length === 0) return <>Any queue</>
  const names = new Map((data?.items ?? []).map((q) => [q.id, q.name]))
  return <>{queueIds.map((id) => names.get(id) ?? id).join(', ')}</>
}

// ── IdDisplay ─────────────────────────────────────────────────────────────────

function IdDisplay({ id }: { id: string }) {
  const [copied, setCopied] = useState(false)
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(
    () => () => {
      if (timerRef.current) clearTimeout(timerRef.current)
    },
    [],
  )

  const handleCopy = useCallback(
    (e: React.SyntheticEvent) => {
      e.preventDefault()
      void navigator.clipboard
        .writeText(id)
        .then(() => {
          setCopied(true)
          if (timerRef.current) clearTimeout(timerRef.current)
          timerRef.current = setTimeout(() => setCopied(false), 1500)
        })
        .catch(() => {
          // Clipboard write can fail in insecure contexts; silently ignore.
        })
    },
    [id],
  )

  return (
    <span
      className={styles.idDisplay}
      onClick={handleCopy}
      title={`Click to copy: ${id}`}
      role="button"
      tabIndex={0}
      onKeyDown={(e) => {
        if (e.key === 'Enter' || e.key === ' ') handleCopy(e)
      }}
    >
      <span className={styles.idFull}>{id}</span>
      <span className={styles.idCopyHint}>
        {copied ? (
          <>
            <Check size={12} /> Copied
          </>
        ) : (
          <Copy size={12} />
        )}
      </span>
    </span>
  )
}

// ── Capabilities ─────────────────────────────────────────────────────

function CapabilitiesSection({ worker }: { worker: WorkerDetailType }) {
  const hasSystem =
    worker.os ||
    worker.os_version ||
    worker.cpu_count !== undefined ||
    worker.ram_mb !== undefined ||
    worker.scratch_gb !== undefined ||
    worker.gpu?.model ||
    worker.gpu?.vendor ||
    worker.gpu?.count ||
    (worker.gpu?.vram_mb !== undefined && worker.gpu.vram_mb > 0)

  const customTags = worker.tags ? Object.entries(worker.tags) : []

  return (
    <section className={styles.capSection} aria-label="Capabilities">
      <h2 className={styles.sectionTitle}>Capabilities</h2>

      {!hasSystem && customTags.length === 0 && (
        <p className={styles.empty}>No system information or tags reported.</p>
      )}

      {hasSystem && (
        <div className={styles.capGroup}>
          <h3 className={styles.capGroupTitle}>System</h3>
          <dl className={styles.capGrid}>
            {worker.os && (
              <div className={styles.capField}>
                <dt>OS</dt>
                <dd>{worker.os_version ? `${worker.os} ${worker.os_version}` : worker.os}</dd>
              </div>
            )}
            {worker.os_version && !worker.os && (
              <div className={styles.capField}>
                <dt>OS Version</dt>
                <dd>{worker.os_version}</dd>
              </div>
            )}
            {worker.cpu_count !== undefined && (
              <div className={styles.capField}>
                <dt>CPU Cores</dt>
                <dd>{worker.cpu_count}</dd>
              </div>
            )}
            {worker.ram_mb !== undefined && (
              <div className={styles.capField}>
                <dt>RAM</dt>
                <dd>{formatMiB(worker.ram_mb)}</dd>
              </div>
            )}
            {worker.scratch_gb !== undefined && (
              <div className={styles.capField}>
                <dt>Scratch disk</dt>
                <dd>{worker.scratch_gb} GB</dd>
              </div>
            )}
            {worker.gpu?.vendor && (
              <div className={styles.capField}>
                <dt>GPU Vendor</dt>
                <dd>{worker.gpu.vendor}</dd>
              </div>
            )}
            {worker.gpu?.model && (
              <div className={styles.capField}>
                <dt>GPU Model</dt>
                <dd>{worker.gpu.model}</dd>
              </div>
            )}
            {worker.gpu?.vram_mb !== undefined && worker.gpu.vram_mb > 0 && (
              <div className={styles.capField}>
                <dt>GPU VRAM</dt>
                <dd>{formatMiB(worker.gpu.vram_mb)}</dd>
              </div>
            )}
            {worker.gpu?.count !== undefined && worker.gpu.count > 0 && (
              <div className={styles.capField}>
                <dt>GPU Count</dt>
                <dd>{worker.gpu.count}</dd>
              </div>
            )}
          </dl>
        </div>
      )}

      <ReservedGroup worker={worker} />

      {customTags.length > 0 && (
        <div className={styles.capGroup}>
          <h3 className={styles.capGroupTitle}>Tags</h3>
          <dl className={styles.capGrid}>
            {customTags.map(([k, v]) => (
              <div key={k} className={styles.capField}>
                <dt>{k}</dt>
                <dd>{v || <span className={styles.emptyValue}>—</span>}</dd>
              </div>
            ))}
          </dl>
        </div>
      )}

      <ExprLimitsGroup worker={worker} />

      <div className={styles.capGroup} role="group" aria-labelledby="worker-extensions-title">
        <h3 id="worker-extensions-title" className={styles.capGroupTitle}>
          Extensions
        </h3>
        {worker.extensions.length > 0 ? (
          <ul className={styles.extensionList}>
            {worker.extensions.map((ext) => (
              <li key={ext}>{ext}</li>
            ))}
          </ul>
        ) : (
          <p className={styles.extensionsNone}>None</p>
        )}
      </div>
    </section>
  )
}

/**
 * What the worker's tasks hold of its cores, memory and GPUs. A resource it
 * neither reports nor has reserved is left out.
 */
function ReservedGroup({ worker }: { worker: WorkerDetailType }) {
  const { reserved } = worker
  if (!reserved) return null
  const cores = worker.cpu_count ?? 0
  const memory = worker.ram_mb ?? 0
  const gpus = worker.gpu?.count ?? 0
  const rows = [
    {
      label: 'CPU',
      shown: cores > 0 || reserved.cpu_count > 0,
      value: `${reserved.cpu_count} of ${cores} cores`,
    },
    {
      label: 'Memory',
      shown: memory > 0 || reserved.memory_mb > 0,
      value: `${formatMiB(reserved.memory_mb)} of ${formatMiB(memory)}`,
    },
    {
      label: 'GPUs',
      shown: gpus > 0 || reserved.gpu_count > 0,
      value: `${reserved.gpu_count} of ${gpus}`,
    },
  ].filter((row) => row.shown)
  if (rows.length === 0) return null
  return (
    <div className={styles.capGroup} role="group" aria-labelledby="worker-reserved-title">
      <h3 id="worker-reserved-title" className={styles.capGroupTitle}>
        Reserved by running tasks
      </h3>
      <dl className={styles.capGrid}>
        {rows.map((row) => (
          <div key={row.label} className={styles.capField}>
            <dt>{row.label}</dt>
            <dd>{row.value}</dd>
          </div>
        ))}
      </dl>
    </div>
  )
}

/** A byte limit: a whole number of millions as decimal MB, otherwise exact bytes. */
function formatExprBytes(n: number): string {
  if (n >= 1_000_000 && n % 1_000_000 === 0) return `${n / 1_000_000} MB`
  return `${formatInteger(n)} bytes`
}

/**
 * The EXPR limits the scheduler judges the worker by, whether they are the
 * assumed defaults, and the server's reason when it withholds EXPR work.
 */
function ExprLimitsGroup({ worker }: { worker: WorkerDetailType }) {
  const limits = worker.expr_limits
  const fields: Array<[string, string]> = [
    ['Operations', formatInteger(limits.operation_limit)],
    ['Memory', formatExprBytes(limits.memory_limit)],
    ['Positions', formatInteger(limits.assignment_positions)],
    ['Assignment retained', formatExprBytes(limits.assignment_retained_bytes)],
    ['let: retained', formatExprBytes(limits.let_retained_bytes)],
  ]
  return (
    <div className={styles.capGroup} role="group" aria-labelledby="worker-expr-limits-title">
      <h3 id="worker-expr-limits-title" className={styles.capGroupTitle}>
        EXPR limits
      </h3>
      <dl className={styles.capGrid}>
        {fields.map(([label, value]) => (
          <div key={label} className={styles.capField}>
            <dt>{label}</dt>
            <dd>{value}</dd>
          </div>
        ))}
      </dl>
      {!worker.expr_limits_reported && (
        <p className={styles.exprNote}>Worker defaults: this worker reported none</p>
      )}
      {worker.expr_withheld_reason && (
        <p className={styles.exprWithheld}>EXPR work withheld: {worker.expr_withheld_reason}</p>
      )}
    </div>
  )
}

// ── Excluded jobs ────────────────────────────────────────────────────

/** The jobs that have excluded the worker after its repeated failures; nothing when none. */
function ExcludedJobsSection({
  jobs,
  now,
}: {
  jobs: WorkerDetailType['excluded_jobs']
  now: number
}) {
  if (jobs.length === 0) return null
  return (
    <section className={styles.excludedSection} aria-label="Excluded from">
      <h2 className={styles.sectionTitle}>Excluded from</h2>
      <ul className={styles.excludedList}>
        {jobs.map((j) => (
          <li key={j.job_id} className={styles.excludedItem}>
            <Link to={`/jobs/${j.job_id}`}>{j.job_name}</Link>
            <span className={styles.excludedMeta}>
              {exclusionSummary(j.failures, j.excluded_until, now)}
            </span>
          </li>
        ))}
      </ul>
    </section>
  )
}

// ── Assigned Tasks ───────────────────────────────────────────────────

function AssignedTasksSection({ worker, now }: { worker: WorkerDetailType; now: number }) {
  const tasks = worker.current_tasks

  return (
    <section className={styles.tasksSection} aria-label="Assigned tasks">
      <h2 className={styles.sectionTitle}>Active Tasks</h2>

      {tasks.length === 0 ? (
        <p className={styles.empty}>No active tasks.</p>
      ) : (
        <ul className={styles.taskCardList} aria-label="Active tasks">
          {tasks.map((task) => (
            <li key={task.id} className={styles.taskCard}>
              <div className={styles.taskCardRow}>
                <span className={styles.taskCardLabel}>Job</span>
                <Link to={`/jobs/${task.job_id}`} className={styles.taskCardJobLink}>
                  {truncateId(task.job_id)}
                </Link>
              </div>
              <div className={styles.taskCardRow}>
                <span className={styles.taskCardLabel}>Task</span>
                <span className={styles.taskCardValue}>{task.name}</span>
              </div>
              <div className={styles.taskCardRow}>
                <span className={styles.taskCardLabel}>Task ID</span>
                <span className={styles.taskCardMono}>{truncateId(task.id)}</span>
              </div>
              <div className={styles.taskCardRow}>
                <span className={styles.taskCardLabel}>Status</span>
                <StatusBadge status={task.status} />
              </div>
              <div className={styles.taskCardRow}>
                <span className={styles.taskCardLabel}>Start Time</span>
                <span className={styles.taskCardValue}>{formatDateTime(task.assigned_at)}</span>
              </div>
              <div className={styles.taskCardRow}>
                <span className={styles.taskCardLabel}>Elapsed</span>
                <span className={styles.taskCardValue}>
                  {formatTimespan(task.assigned_at, undefined, now)}
                </span>
              </div>
              {task.memory_bytes !== undefined && (
                <div className={styles.taskCardRow}>
                  <span className={styles.taskCardLabel}>Memory</span>
                  <span className={styles.taskCardValue}>{formatBytes(task.memory_bytes)}</span>
                </div>
              )}
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

// ── Toggle button ────────────────────────────────────────────────────

function ToggleButton({
  worker,
  isToggling,
  onDisable,
  onEnable,
  canManage,
}: {
  worker: WorkerDetailType
  isToggling: boolean
  onDisable: () => void
  onEnable: () => void
  canManage: boolean
}) {
  if (!canManage) return null
  if (worker.status === 'online') {
    return (
      <button
        className={`${styles.toggleBtn} ${styles['toggleBtn--disable']}`}
        onClick={onDisable}
        disabled={isToggling}
        type="button"
        aria-label={`Disable worker ${worker.name || worker.hostname}`}
      >
        {isToggling ? '…' : 'Disable'}
      </button>
    )
  }
  if (worker.status === 'disabled') {
    return (
      <button
        className={`${styles.toggleBtn} ${styles['toggleBtn--enable']}`}
        onClick={onEnable}
        disabled={isToggling}
        type="button"
        aria-label={`Enable worker ${worker.name || worker.hostname}`}
      >
        {isToggling ? '…' : 'Enable'}
      </button>
    )
  }
  return null
}

// ── Main component ────────────────────────────────────────────────────────────

export default function WorkerDetail() {
  const { id } = useParams<{ id: string }>()
  const workerId = id ?? ''

  const { principal } = useAuth()
  const canManage = can(principal, 'workers.manage')

  const { data: worker, isLoading, isError, error } = useGetWorker(workerId)

  // ── Enable/disable mutations ────────────────────────────────────
  const queryClient = useQueryClient()
  const disableWorker = useDisableWorker()
  const enableWorker = useEnableWorker()
  const [isToggling, setIsToggling] = useState(false)
  const [retryOpen, setRetryOpen] = useState(false)
  const retryBtnRef = useRef<HTMLButtonElement>(null)

  const handleDisable = useCallback(async () => {
    enableWorker.reset()
    setIsToggling(true)
    try {
      await disableWorker.mutateAsync(workerId)
    } catch {
      // Error shown via disableWorker.isError
    } finally {
      setIsToggling(false)
    }
  }, [disableWorker, enableWorker, workerId])

  const handleEnable = useCallback(async () => {
    disableWorker.reset()
    setIsToggling(true)
    try {
      await enableWorker.mutateAsync(workerId)
    } catch {
      // Error shown via enableWorker.isError
    } finally {
      setIsToggling(false)
    }
  }, [enableWorker, disableWorker, workerId])

  // ── WS in-place status update ─────────────────────────────────────────────
  useWebSocket('workers', (payload) => {
    if (!isWorkerEvent(payload) || payload.worker_id !== workerId) return

    // The worker being viewed was removed (manual remove or retention sweep):
    // drop the cached detail and invalidate so the view reflects its absence.
    if (payload.status === WORKER_REMOVED_STATUS) {
      queryClient.removeQueries({ queryKey: queryKeys.workers.detail(workerId) })
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.all })
      return
    }

    const status = payload.status
    // A worker back from offline may be a new process, whose started_at the
    // event does not carry: refetch so Uptime is not the previous process's.
    const cached = queryClient.getQueryData<WorkerDetailType>(queryKeys.workers.detail(workerId))
    const cameBack = cached?.status === 'offline' && status !== 'offline'
    queryClient.setQueryData<WorkerDetailType>(queryKeys.workers.detail(workerId), (old) => {
      if (!old) return old
      return {
        ...old,
        status,
        ...(payload.name !== undefined ? { name: payload.name } : {}),
        ...(payload.hostname !== undefined ? { hostname: payload.hostname } : {}),
      }
    })
    if (cameBack) {
      void queryClient.invalidateQueries({ queryKey: queryKeys.workers.detail(workerId) })
    }
  })

  // ── Manual refresh ────────────────────────────────────────────────────────
  const handleRefresh = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: queryKeys.workers.detail(workerId) })
  }, [queryClient, workerId])

  // ── Live clock ────────────────────────────────────────────────────────────
  // Tick every second while the worker has any active task so their Elapsed and
  // the Uptime stay alive; otherwise 30s.
  const now = useLiveNow((worker?.current_tasks?.length ?? 0) > 0)

  // ── Loading / error states ────────────────────────────────────────────────

  if (isLoading) {
    return (
      <div className={styles.page}>
        <PageHeader title="Worker Details" subtitle="Loading…" />
        <div className={styles.loadingPlaceholder}>Loading worker details…</div>
      </div>
    )
  }

  if (isError || !worker) {
    return (
      <div className={styles.page}>
        <PageHeader title="Worker Details" />
        <ErrorBanner>
          Failed to load worker:{' '}
          {error instanceof Error ? error.message : 'Worker not found or unavailable.'}
        </ErrorBanner>
      </div>
    )
  }

  return (
    <div className={styles.page}>
      <PageHeader
        title="Worker Details"
        action={
          <RefreshControls onRefresh={handleRefresh} label="Refresh worker">
            <StatusBadge status={worker.status} autoDisabled={worker.disabled_auto === true} />
            {canManage && (
              <button
                ref={retryBtnRef}
                className={styles.toggleBtn}
                onClick={() => setRetryOpen(true)}
                type="button"
                aria-label={`Retry tasks failed on ${worker.name || worker.hostname}`}
              >
                Retry failed tasks
              </button>
            )}
            <ToggleButton
              worker={worker}
              isToggling={isToggling}
              onDisable={() => void handleDisable()}
              onEnable={() => void handleEnable()}
              canManage={canManage}
            />
          </RefreshControls>
        }
      />

      {retryOpen && (
        <RetryWorkerFailuresDialog
          worker={worker}
          onClose={() => {
            setRetryOpen(false)
            retryBtnRef.current?.focus()
          }}
        />
      )}

      <div className={styles.workerNameArea}>
        <h2 className={styles.workerName}>{worker.name || worker.hostname}</h2>
      </div>

      {worker.health_reason && (
        <ErrorBanner variant="warning">
          Reports itself unhealthy: {worker.health_reason}. It is leased no new work until it
          reports healthy again.
        </ErrorBanner>
      )}

      {worker.status === 'disabled' && worker.disabled_reason && (
        <ErrorBanner variant="warning">
          {worker.disabled_auto ? 'Auto-disabled' : 'Disabled'}: {worker.disabled_reason}
        </ErrorBanner>
      )}

      {(disableWorker.isError || enableWorker.isError) && (
        <ErrorBanner>
          Action failed:{' '}
          {(disableWorker.error ?? enableWorker.error) instanceof Error
            ? ((disableWorker.error ?? enableWorker.error) as Error).message
            : 'Unknown error'}
        </ErrorBanner>
      )}

      {/* Metadata header card */}
      <div className={styles.metaCard}>
        <dl className={styles.metaGrid}>
          <div className={styles.metaField}>
            <dt>Worker ID</dt>
            <dd>
              <IdDisplay id={worker.id} />
            </dd>
          </div>
          {/* Only show the hostname separately when it differs from the
              displayed name; otherwise the heading already shows it. */}
          {worker.name && worker.name !== worker.hostname && (
            <div className={styles.metaField}>
              <dt>Hostname</dt>
              <dd className={styles.metaValue}>{worker.hostname}</dd>
            </div>
          )}
          {worker.version && (
            <div className={styles.metaField}>
              <dt>Version</dt>
              <dd className={styles.metaValue}>{worker.version}</dd>
            </div>
          )}
          <div className={styles.metaField}>
            <dt>Farm</dt>
            <dd className={styles.metaValue}>{worker.farm_id}</dd>
          </div>
          {worker.compute_location && (
            <div className={styles.metaField}>
              <dt>Compute Location</dt>
              <dd className={styles.metaValue}>{worker.compute_location}</dd>
            </div>
          )}
          <div className={styles.metaField}>
            <dt>Queues</dt>
            <dd className={styles.metaValue}>
              <QueueNames farmId={worker.farm_id} queueIds={worker.queue_ids} />
            </dd>
          </div>
          {worker.ip_address && (
            <div className={styles.metaField}>
              <dt>IP Address</dt>
              <dd className={styles.metaMono}>{worker.ip_address}</dd>
            </div>
          )}
          <div className={styles.metaField}>
            <dt>Registered</dt>
            <dd className={styles.metaValue}>{formatDateTime(worker.registered_at)}</dd>
          </div>
          <div className={styles.metaField}>
            <dt>Last Heartbeat</dt>
            <dd className={styles.metaValue}>{formatDateTime(worker.last_heartbeat_at)}</dd>
          </div>
          <div className={styles.metaField}>
            <dt>Uptime</dt>
            <dd className={styles.metaValue}>
              {/* The current process's uptime: started_at, which a restart
                  resets. registered_at is the worker's first registration. */}
              {worker.status !== 'offline' && worker.started_at
                ? formatUptime(worker.started_at, now)
                : '—'}
            </dd>
          </div>
        </dl>
      </div>

      <div className={styles.body}>
        {/* Full capability list */}
        <CapabilitiesSection worker={worker} />

        {/* Assigned tasks */}
        <AssignedTasksSection worker={worker} now={now} />

        <ExcludedJobsSection jobs={worker.excluded_jobs} now={now} />

        {/* Worker diagnostic logs — heading sits outside the log box to match
            the Capabilities and Active Tasks sections. */}
        <section className={styles.diagSection} aria-label="Worker diagnostics">
          <h2 className={styles.sectionTitle}>Worker diagnostics</h2>
          <DiagnosticsPanel
            component={`worker:${workerId}`}
            title="Worker diagnostics"
            showTitle={false}
          />
        </section>
      </div>
    </div>
  )
}
