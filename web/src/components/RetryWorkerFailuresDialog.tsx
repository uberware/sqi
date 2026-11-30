// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'react'
import ErrorBanner from '@/components/ErrorBanner'
import { useRetryWorkerFailedTasks } from '@/api/mutations'
import type { RetryWorkerFailedTasksResponse, WorkerDetail } from '@/api/types'
import styles from './RetryWorkerFailuresDialog.module.css'

type Preset = 'failures' | 'disabled' | 'hour' | 'day' | 'custom'

interface Props {
  worker: Pick<WorkerDetail, 'id' | 'name' | 'hostname'> &
    Partial<Pick<WorkerDetail, 'status' | 'disabled_at' | 'excluded_jobs'>>
  onClose: () => void
}

function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`
}

/** Wait after the last edit of the custom time before counting. */
const CUSTOM_PREVIEW_DELAY_MS = 400

const FIXED_PRESETS: { id: Preset; label: string }[] = [
  { id: 'hour', label: 'Last hour' },
  { id: 'day', label: 'Last 24 hours' },
  { id: 'custom', label: 'Custom' },
]

/** The instants the worker's own state offers as starting points. */
type Anchors = Record<'failures' | 'disabled', string | null>

/** The earliest first_excluded_at among a worker's exclusions, or null when it has none. */
function earliestExclusion(jobs: WorkerDetail['excluded_jobs'] | undefined): string | null {
  let earliest: string | null = null
  for (const j of jobs ?? []) {
    if (earliest === null || Date.parse(j.first_excluded_at) < Date.parse(earliest)) {
      earliest = j.first_excluded_at
    }
  }
  return earliest
}

/**
 * A preview reads "3 tasks in 2 jobs, 1 parked job will resume"; a finished
 * run reads "Retried 3 tasks in 2 jobs, 1 parked job resumed".
 */
function summary(r: RetryWorkerFailedTasksResponse, done: boolean): string {
  const base = `${done ? 'Retried ' : ''}${plural(r.tasks, 'task', 'tasks')} in ${plural(r.jobs, 'job', 'jobs')}`
  if (r.resumed_jobs === 0) return base
  return `${base}, ${plural(r.resumed_jobs, 'parked job', 'parked jobs')} ${done ? 'resumed' : 'will resume'}`
}

/**
 * After a real run, how many jobs hit an error. Such a job may have been
 * partly retried, and a repeat run retries only what is still failed.
 */
function failedLine(r: RetryWorkerFailedTasksResponse): string | null {
  const n = r.failed_jobs.length
  if (n === 0) return null
  return `${plural(n, 'job', 'jobs')} hit an error and may be only partly retried. Run it again to retry what is still failed.`
}

function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : 'Unknown error'
}

/** One line per distinct skip reason, in first-seen order. */
function skippedLines(r: RetryWorkerFailedTasksResponse): string[] {
  const counts = new Map<string, number>()
  for (const s of r.skipped_jobs) counts.set(s.reason, (counts.get(s.reason) ?? 0) + 1)
  return [...counts].map(([reason, n]) => `${plural(n, 'job', 'jobs')} skipped (${reason})`)
}

function sinceFor(preset: Preset, custom: string, anchors: Anchors): string | null {
  if (preset === 'failures' || preset === 'disabled') {
    const at = anchors[preset]
    return at === null ? null : new Date(at).toISOString()
  }
  if (preset === 'custom') {
    if (!custom) return null
    const d = new Date(custom)
    return Number.isNaN(d.getTime()) ? null : d.toISOString()
  }
  const hours = preset === 'hour' ? 1 : 24
  return new Date(Date.now() - hours * 3_600_000).toISOString()
}

/** Modal that previews, then performs, a retry of the tasks a worker failed since an instant. */
export default function RetryWorkerFailuresDialog({ worker, onClose }: Props) {
  const mutation = useRetryWorkerFailedTasks(worker.id)
  const anchors: Anchors = {
    failures: earliestExclusion(worker.excluded_jobs),
    disabled: worker.status === 'disabled' ? (worker.disabled_at ?? null) : null,
  }
  // Where the worker's trouble began is the natural place to retry from, so
  // it is chosen, and counted, as soon as the dialog opens.
  const initial: Preset | null = anchors.failures === null ? null : 'failures'
  const [preset, setPreset] = useState<Preset | null>(initial)
  const [custom, setCustom] = useState('')
  const [since, setSince] = useState<string | null>(null)
  const [preview, setPreview] = useState<RetryWorkerFailedTasksResponse | null>(null)
  const [loading, setLoading] = useState(false)
  const [done, setDone] = useState<RetryWorkerFailedTasksResponse | null>(null)
  const [error, setError] = useState<string | null>(null)
  const seq = useRef(0)
  const pending = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const firstRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    firstRef.current?.focus()
    return () => clearTimeout(pending.current)
  }, [])

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onClose])

  /** Count what a retry would do; delayMs holds the request back while the user is still typing. */
  const runPreview = (p: Preset, c: string, delayMs = 0) => {
    clearTimeout(pending.current)
    const mine = ++seq.current
    const s = sinceFor(p, c, anchors)
    setSince(s)
    setPreview(null)
    setError(null)
    if (s === null) {
      setLoading(false)
      return
    }
    setLoading(true)
    const request = () =>
      mutation.mutateAsync({ since: s, dry_run: true }).then(
        (r) => {
          if (seq.current !== mine) return
          setPreview(r)
          setLoading(false)
        },
        (e: unknown) => {
          if (seq.current !== mine) return
          setError(errorMessage(e))
          setLoading(false)
        },
      )
    if (delayMs > 0) pending.current = setTimeout(request, delayMs)
    else void request()
  }

  const started = useRef(false)
  useEffect(() => {
    if (started.current || initial === null) return
    started.current = true
    runPreview(initial, '')
    // Once, for the preset chosen at open.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const choose = (p: Preset) => {
    setPreset(p)
    runPreview(p, custom)
  }

  const confirm = () => {
    if (since === null) return
    ++seq.current
    setError(null)
    setLoading(true)
    mutation.mutateAsync({ since, dry_run: false }).then(
      (r) => {
        setDone(r)
        setLoading(false)
      },
      (e: unknown) => {
        setError(errorMessage(e))
        setLoading(false)
      },
    )
  }

  const shown = done ?? preview
  const failed = done === null ? null : failedLine(done)
  const resumeOnly = preview !== null && preview.tasks === 0 && preview.resumed_jobs > 0
  const nothing = preview !== null && preview.tasks === 0 && preview.resumed_jobs === 0
  const name = worker.name || worker.hostname
  const presets = [
    ...(anchors.failures === null
      ? []
      : [{ id: 'failures' as const, label: 'Since its failures began' }]),
    ...(anchors.disabled === null ? [] : [{ id: 'disabled' as const, label: 'Since disabled' }]),
    ...FIXED_PRESETS,
  ]

  return (
    <div className={styles.backdrop} role="presentation" onClick={onClose}>
      <div
        className={styles.dialog}
        role="dialog"
        aria-modal="true"
        aria-label="Retry failed tasks"
        onClick={(e) => e.stopPropagation()}
      >
        <h2 className={styles.title}>Retry failed tasks</h2>
        <p>Retry the tasks that failed on {name}.</p>

        {done === null && (
          <fieldset className={styles.fieldset}>
            <legend className={styles.legend}>Failed since</legend>
            {presets.map((p, i) => (
              <label key={p.id} className={styles.option}>
                <input
                  ref={i === 0 ? firstRef : undefined}
                  type="radio"
                  name="retry-since"
                  checked={preset === p.id}
                  onChange={() => choose(p.id)}
                />
                {p.label}
              </label>
            ))}
            {preset === 'custom' && (
              <input
                type="datetime-local"
                aria-label="Failed since"
                value={custom}
                onChange={(e) => {
                  setCustom(e.target.value)
                  runPreview('custom', e.target.value, CUSTOM_PREVIEW_DELAY_MS)
                }}
              />
            )}
          </fieldset>
        )}

        {error !== null && <ErrorBanner>{error}</ErrorBanner>}
        {failed !== null && <ErrorBanner variant="warning">{failed}</ErrorBanner>}

        <div aria-live="polite">
          {loading && done === null && <p className={styles.preview}>Counting…</p>}
          {shown !== null && !loading && (
            <>
              <p className={styles.preview}>{summary(shown, done !== null)}</p>
              <ul className={styles.skipped}>
                {skippedLines(shown).map((l) => (
                  <li key={l}>{l}</li>
                ))}
              </ul>
            </>
          )}
        </div>

        <div className={styles.actions}>
          {done !== null ? (
            <button className={styles.btn} type="button" onClick={onClose}>
              Close
            </button>
          ) : (
            <>
              <button className={styles.btn} type="button" onClick={onClose}>
                Cancel
              </button>
              <button
                className={`${styles.btn} ${styles.primary}`}
                type="button"
                disabled={loading || preview === null || nothing}
                onClick={confirm}
              >
                {resumeOnly
                  ? `Resume ${plural(preview.resumed_jobs, 'parked job', 'parked jobs')}`
                  : `Retry ${plural(preview?.tasks ?? 0, 'task', 'tasks')}`}
              </button>
            </>
          )}
        </div>
      </div>
    </div>
  )
}
