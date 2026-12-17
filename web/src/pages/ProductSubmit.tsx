// SPDX-License-Identifier: AGPL-3.0-or-later
import { useEffect, useId, useRef, useState } from 'react'
import { useNavigate, useParams } from 'react-router'
import PageHeader from '@/components/PageHeader'
import ProductParamField from '@/components/ProductParamField'
import RetryPolicyFields from '@/components/RetryPolicyFields'
import { EMPTY_RETRY_VALUES } from '@/lib/retryPolicy'
import type { RetryFormValues } from '@/lib/retryPolicy'
import DependsOnField from '@/components/DependsOnField'
import SubmitPausedField from '@/components/SubmitPausedField'
import LabelPicker from '@/components/LabelPicker'
import { useToast } from '@/components/Toast'
import { useLabels, useProduct, useProductParameters, useFarmsWithQueues } from '@/api/queries'
import { useSubmitProductJob } from '@/api/mutations'
import { ApiError } from '@/api/client'
import {
  initialValue,
  defaultJobName,
  paramGroup,
  productLabel,
  selectWidget,
} from '@/lib/productForm'
import { parseOptionalInt } from '@/lib/parse'
import { normalizeJobNote } from '@/lib/jobNote'
import { validateAll } from '@/lib/productValidation'
import { useAuth } from '@/auth/context'
import { can } from '@/auth/policy'
import type { ProductParameter } from '@/api/types'
import { useLabelsLive } from '@/ws/context'
import styles from './ProductSubmit.module.css'

const QUEUE_STORAGE_KEY = 'sqi:submit:last-queue-id'

/** Message for a failed load: the server's explanation when it sent one,
 * otherwise the caller's generic line. A transport failure carries no problem
 * document, so it must not render as "undefined". */
function loadFailureMessage(generic: string, err: unknown): string {
  return err instanceof ApiError && err.detail ? `${generic} ${err.detail}` : generic
}

export default function ProductSubmit() {
  const { name = '' } = useParams()
  const navigate = useNavigate()
  const { showToast } = useToast()
  const { principal } = useAuth()
  const maySubmitAs = can(principal, 'jobs.submit_as')
  const product = useProduct(name)
  const params = useProductParameters(name)
  const farms = useFarmsWithQueues()
  const submit = useSubmitProductJob()
  const farmLabels = useLabels()
  // Keep the labels current when one is renamed, recolored or deleted.
  useLabelsLive()
  const labelsId = useId()

  const [values, setValues] = useState<Record<string, string>>({})
  const [errors, setErrors] = useState<Record<string, string>>({})
  const [jobName, setJobName] = useState('')
  const [queueId, setQueueId] = useState(() => localStorage.getItem(QUEUE_STORAGE_KEY) ?? '')
  const [formError, setFormError] = useState('')
  const [owner, setOwner] = useState('')
  const [priority, setPriority] = useState('')
  const [project, setProject] = useState('')
  const [note, setNote] = useState('')
  const [retry, setRetry] = useState<RetryFormValues>(EMPTY_RETRY_VALUES)
  const [dependsOn, setDependsOn] = useState<string[]>([])
  const [paused, setPaused] = useState(false)
  // Labels added on top of the product's defaults, which the server adds itself.
  const [labels, setLabels] = useState<string[]>([])

  // Seed parameter defaults when data arrives, and re-seed fields the user has
  // not edited whenever the product's parameter payload changes (e.g. after
  // the product definition is edited). TanStack Query's structural sharing keeps
  // params.data referentially stable unless the content changed, so this
  // re-seeds only on a definition change, not on every background refetch, and
  // never clobbers a value the user has touched.
  const touchedFields = useRef<Set<string>>(new Set())
  const seededParams = useRef<ProductParameter[] | null>(null)
  useEffect(() => {
    const paramList = params.data
    if (!paramList || seededParams.current === paramList) return
    seededParams.current = paramList
    setValues((prev) => {
      const next = { ...prev }
      for (const p of paramList) {
        if (!touchedFields.current.has(p.name)) next[p.name] = initialValue(p)
      }
      return next
    })
  }, [params.data])

  const jobNameSeeded = useRef(false)
  useEffect(() => {
    const productData = product.data
    if (!jobNameSeeded.current && productData) {
      jobNameSeeded.current = true
      setJobName(defaultJobName(productLabel(productData)))
    }
  }, [product.data])

  if (product.isLoading || params.isLoading) return <p>Loading…</p>

  const productData = product.data
  const paramList = params.data

  if (product.error || !productData) {
    return (
      <p role="alert" className={styles.formError}>
        {loadFailureMessage('Failed to load this product.', product.error)}
      </p>
    )
  }
  if (params.error || !paramList) {
    return (
      <p role="alert" className={styles.formError}>
        {loadFailureMessage("Failed to load this product's parameters.", params.error)}
      </p>
    )
  }

  // Fall back to the first available queue when none is stored (mirrors Submit.tsx).
  const farmList = farms.data ?? []
  const allQueues = farmList.flatMap((f) => f.queues)
  const effectiveQueueId = allQueues.some((q) => q.id === queueId)
    ? queueId
    : (allQueues[0]?.id ?? '')
  const farmForQueue = farmList.find((f) => f.queues.some((q) => q.id === effectiveQueueId))

  // The labels field shows when there is something to show or choose.
  const defaultLabels = productData.default_labels
  const showLabels =
    defaultLabels.length > 0 || (farmLabels.data?.length ?? 0) > 0 || farmLabels.isError

  // Group parameters by userInterface group_label, preserving declaration order.
  const groups: { heading: string; items: ProductParameter[] }[] = []
  for (const p of paramList) {
    const heading = paramGroup(p)
    const existing = groups.find((x) => x.heading === heading)
    if (existing) {
      existing.items.push(p)
    } else {
      groups.push({ heading, items: [p] })
    }
  }

  function setValue(pname: string, v: string) {
    touchedFields.current.add(pname)
    setValues((prev) => ({ ...prev, [pname]: v }))
  }

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault()
    setFormError('')
    // TypeScript guard — paramList is narrowed at render time but closures re-widen it.
    if (!paramList) return
    const errs = validateAll(paramList, values)
    setErrors(errs)
    if (Object.keys(errs).length > 0) return
    // Guard: no queues configured (effectiveQueueId = ''); safe early return.
    if (!farmForQueue) return

    const priorityNum = parseOptionalInt(priority)
    const maxAttemptsNum = parseOptionalInt(retry.maxAttempts)
    const retryDelaySecondsNum = parseOptionalInt(retry.retryDelaySeconds)
    const failureLimitNum = parseOptionalInt(retry.failureLimit)
    const normalizedNote = normalizeJobNote(note)

    try {
      const job = await submit.mutateAsync({
        productName: name,
        name: jobName,
        farmId: farmForQueue.farm.id,
        queueId: effectiveQueueId,
        parameters: Object.fromEntries(
          paramList
            .filter((p) => selectWidget(p) !== 'hidden')
            .map((p) => [p.name, values[p.name] ?? '']),
        ),
        maySubmitAs,
        ...(maySubmitAs && owner.trim() !== '' ? { owner: owner.trim() } : {}),
        ...(priorityNum !== undefined ? { priority: priorityNum } : {}),
        ...(project.trim() !== '' ? { project: project.trim() } : {}),
        ...(normalizedNote !== '' ? { note: normalizedNote } : {}),
        ...(maxAttemptsNum !== undefined ? { maxAttempts: maxAttemptsNum } : {}),
        ...(retryDelaySecondsNum !== undefined ? { retryDelaySeconds: retryDelaySecondsNum } : {}),
        ...(failureLimitNum !== undefined ? { failureLimit: failureLimitNum } : {}),
        ...(dependsOn.length > 0 ? { dependsOn } : {}),
        ...(labels.length > 0 ? { labels } : {}),
        ...(paused ? { paused } : {}),
      })
      localStorage.setItem(QUEUE_STORAGE_KEY, effectiveQueueId)
      showToast('Job submitted', 'success')
      navigate(`/jobs/${job.id}`)
    } catch (err) {
      setFormError(err instanceof ApiError ? err.message : 'Submission failed')
    }
  }

  return (
    <form className={styles.page} onSubmit={(e) => void handleSubmit(e)}>
      <PageHeader title="Submit" subtitle={productLabel(productData)} />

      <div className={styles.content}>
        <div className={styles.row}>
          <label htmlFor="jobName">Job name</label>
          <input id="jobName" value={jobName} onChange={(e) => setJobName(e.target.value)} />
        </div>

        <div className={styles.row}>
          <label htmlFor="note">Note</label>
          <textarea
            id="note"
            rows={3}
            value={note}
            onChange={(e) => setNote(e.target.value)}
            placeholder="Optional, e.g. v3, lighting approved"
          />
        </div>

        {showLabels && (
          <div className={styles.labelsRow}>
            <span id={labelsId} className={styles.labelsHeading}>
              Labels
            </span>
            <LabelPicker
              value={labels}
              onChange={setLabels}
              fixed={defaultLabels}
              aria-labelledby={labelsId}
            />
          </div>
        )}

        <div className={styles.row}>
          <label htmlFor="queue">Queue</label>
          <select id="queue" value={effectiveQueueId} onChange={(e) => setQueueId(e.target.value)}>
            {farms.isLoading && <option value="">Loading queues…</option>}
            {!farms.isLoading && allQueues.length === 0 && (
              <option value="">No queues available</option>
            )}
            {farmList.map((f) => (
              <optgroup key={f.farm.id} label={f.farm.name}>
                {f.queues.map((q) => (
                  <option key={q.id} value={q.id}>
                    {q.name}
                  </option>
                ))}
              </optgroup>
            ))}
          </select>
        </div>

        {groups
          .filter((g) => g.items.some((p) => selectWidget(p) !== 'hidden'))
          .map((g) => (
            <section className={styles.group} key={g.heading || '_default'}>
              {g.heading && <h2 className={styles.groupHeading}>{g.heading}</h2>}
              {g.items.map((p) => {
                const fieldError = errors[p.name]
                return (
                  <ProductParamField
                    key={p.name}
                    param={p}
                    value={values[p.name] ?? ''}
                    onChange={(v) => setValue(p.name, v)}
                    {...(fieldError !== undefined ? { error: fieldError } : {})}
                  />
                )
              })}
            </section>
          ))}

        {formError && (
          <p className={styles.formError} role="alert">
            {formError}
          </p>
        )}

        <details className={styles.advanced}>
          <summary className={styles.advancedSummary}>Advanced (job overrides)</summary>
          <p className={styles.advancedNote}>
            Optional; leave blank to inherit the queue → farm → server default.
          </p>
          <div className={styles.advancedGroup}>
            {maySubmitAs && (
              <div className={styles.row}>
                <label htmlFor="owner">Owner</label>
                <input id="owner" value={owner} onChange={(e) => setOwner(e.target.value)} />
              </div>
            )}
            <div className={styles.row}>
              <label htmlFor="priority">Priority</label>
              <input
                id="priority"
                type="number"
                min={0}
                max={100}
                placeholder="Queue default"
                value={priority}
                onChange={(e) => setPriority(e.target.value)}
              />
            </div>
            <div className={styles.row}>
              <label htmlFor="project">Project</label>
              <input id="project" value={project} onChange={(e) => setProject(e.target.value)} />
            </div>
            <RetryPolicyFields
              values={retry}
              onChange={(field, value) => setRetry((r) => ({ ...r, [field]: value }))}
              placeholder="Inherit"
              labelVariant="short"
              fieldClassName={styles.row}
            />
            <DependsOnField
              farmId={farmForQueue?.farm.id}
              value={dependsOn}
              onChange={setDependsOn}
              fieldClassName={styles.row}
              noteClassName={styles.advancedNote}
            />
          </div>
        </details>

        <SubmitPausedField
          checked={paused}
          onChange={setPaused}
          fieldClassName={styles.pausedRow}
          noteClassName={styles.advancedNote}
        />

        <button type="submit" className={styles.submitBtn} disabled={submit.isPending}>
          Submit job
        </button>
      </div>
    </form>
  )
}
