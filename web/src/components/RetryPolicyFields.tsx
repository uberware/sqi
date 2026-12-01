// SPDX-License-Identifier: AGPL-3.0-or-later

import type { RetryField } from '@/lib/retryPolicy'

/**
 * The retry-policy override inputs (max attempts, retry delay and failure
 * limit), shared by the farm, queue and job-submission forms. Where the host
 * asks for them (`workerFailure`) it also shows the two worker-failure
 * overrides: how many failures exclude a worker from a job, and for how long.
 * Styling comes from the host
 * page via the className props so each form keeps its own look; label
 * wording and placeholder text are also per-page (`labelVariant`,
 * `placeholder`).
 */

const LABELS = {
  long: {
    maxAttempts: 'Max attempts per task',
    retryDelaySeconds: 'Retry delay (seconds)',
    failureLimit: 'Failure limit (auto-park after N failures)',
    workerFailureLimit: 'Exclude a worker from a job after N failures (0 = off)',
    workerFailureCooldownSeconds: 'Worker exclusion cooldown (seconds)',
  },
  short: {
    maxAttempts: 'Max attempts',
    retryDelaySeconds: 'Retry delay (seconds)',
    failureLimit: 'Failure limit',
    workerFailureLimit: 'Exclude a worker from a job after N failures',
    workerFailureCooldownSeconds: 'Worker exclusion cooldown (seconds)',
  },
} as const

export interface RetryPolicyFieldsProps {
  /** Current text of each override; a missing key reads blank. */
  values: Partial<Record<RetryField, string>>
  onChange: (field: RetryField, value: string) => void
  /** Also show the two worker-failure overrides (farm and queue forms). */
  workerFailure?: boolean | undefined
  /** Placeholder shown on every input, e.g. "Inherit farm default". */
  placeholder: string
  /** 'long' (default) spells labels out in full; 'short' is the compact wording. */
  labelVariant?: 'long' | 'short' | undefined
  /** Class for each field's wrapping div. */
  fieldClassName?: string | undefined
  labelClassName?: string | undefined
  inputClassName?: string | undefined
}

interface FieldSpec {
  id: RetryField
  min: number
  max?: number
}

const RETRY_FIELDS: FieldSpec[] = [
  { id: 'maxAttempts', min: 1 },
  { id: 'retryDelaySeconds', min: 0 },
  // 0 is a meaningful override: "disable the inherited failure limit".
  { id: 'failureLimit', min: 0 },
]

const WORKER_FAILURE_FIELDS: FieldSpec[] = [
  // 0 is a meaningful override: "turn exclusion off".
  { id: 'workerFailureLimit', min: 0 },
  // The server's bounds: one minute to a day.
  { id: 'workerFailureCooldownSeconds', min: 60, max: 86400 },
]

export default function RetryPolicyFields({
  values,
  onChange,
  workerFailure = false,
  placeholder,
  labelVariant = 'long',
  fieldClassName,
  labelClassName,
  inputClassName,
}: RetryPolicyFieldsProps) {
  const labels = LABELS[labelVariant]
  const fields = workerFailure ? [...RETRY_FIELDS, ...WORKER_FAILURE_FIELDS] : RETRY_FIELDS

  return (
    <>
      {fields.map((field) => (
        <div key={field.id} className={fieldClassName}>
          <label htmlFor={field.id} className={labelClassName}>
            {labels[field.id]}
          </label>
          <input
            id={field.id}
            type="number"
            min={field.min}
            max={field.max}
            className={inputClassName}
            value={values[field.id] ?? ''}
            onChange={(e) => onChange(field.id, e.target.value)}
            placeholder={placeholder}
          />
        </div>
      ))}
    </>
  )
}
