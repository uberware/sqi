// SPDX-License-Identifier: AGPL-3.0-or-later

/**
 * The retry-policy override inputs — max attempts, retry delay, and failure
 * limit — shared by the farm, queue, and job-submission forms, and, where the
 * host passes them, the two worker-failure overrides (how many failures
 * exclude a worker from a job, and for how long). Styling comes from the host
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
  maxAttempts: string
  onMaxAttemptsChange: (value: string) => void
  retryDelaySeconds: string
  onRetryDelaySecondsChange: (value: string) => void
  failureLimit: string
  onFailureLimitChange: (value: string) => void
  /** The worker-failure limit; its input is shown only with its change handler. */
  workerFailureLimit?: string | undefined
  onWorkerFailureLimitChange?: ((value: string) => void) | undefined
  /** The worker exclusion cooldown; its input is shown only with its change handler. */
  workerFailureCooldownSeconds?: string | undefined
  onWorkerFailureCooldownSecondsChange?: ((value: string) => void) | undefined
  /** Placeholder shown on every input, e.g. "Inherit farm default". */
  placeholder: string
  /** 'long' (default) spells labels out in full; 'short' is the compact wording. */
  labelVariant?: 'long' | 'short' | undefined
  /** Class for each field's wrapping div. */
  fieldClassName?: string | undefined
  labelClassName?: string | undefined
  inputClassName?: string | undefined
}

export default function RetryPolicyFields({
  maxAttempts,
  onMaxAttemptsChange,
  retryDelaySeconds,
  onRetryDelaySecondsChange,
  failureLimit,
  onFailureLimitChange,
  workerFailureLimit,
  onWorkerFailureLimitChange,
  workerFailureCooldownSeconds,
  onWorkerFailureCooldownSecondsChange,
  placeholder,
  labelVariant = 'long',
  fieldClassName,
  labelClassName,
  inputClassName,
}: RetryPolicyFieldsProps) {
  const labels = LABELS[labelVariant]
  const fields: {
    id: string
    label: string
    min: number
    max?: number
    value: string
    onChange: (value: string) => void
  }[] = [
    {
      id: 'maxAttempts',
      label: labels.maxAttempts,
      min: 1,
      value: maxAttempts,
      onChange: onMaxAttemptsChange,
    },
    {
      id: 'retryDelaySeconds',
      label: labels.retryDelaySeconds,
      min: 0,
      value: retryDelaySeconds,
      onChange: onRetryDelaySecondsChange,
    },
    {
      id: 'failureLimit',
      label: labels.failureLimit,
      // 0 is a meaningful override: "disable the inherited failure limit".
      min: 0,
      value: failureLimit,
      onChange: onFailureLimitChange,
    },
  ]
  if (onWorkerFailureLimitChange) {
    fields.push({
      id: 'workerFailureLimit',
      label: labels.workerFailureLimit,
      // 0 is a meaningful override: "turn exclusion off".
      min: 0,
      value: workerFailureLimit ?? '',
      onChange: onWorkerFailureLimitChange,
    })
  }
  if (onWorkerFailureCooldownSecondsChange) {
    fields.push({
      id: 'workerFailureCooldownSeconds',
      label: labels.workerFailureCooldownSeconds,
      // The server's bounds: one minute to a day.
      min: 60,
      max: 86400,
      value: workerFailureCooldownSeconds ?? '',
      onChange: onWorkerFailureCooldownSecondsChange,
    })
  }

  return (
    <>
      {fields.map((field) => (
        <div key={field.id} className={fieldClassName}>
          <label htmlFor={field.id} className={labelClassName}>
            {field.label}
          </label>
          <input
            id={field.id}
            type="number"
            min={field.min}
            max={field.max}
            className={inputClassName}
            value={field.value}
            onChange={(e) => field.onChange(e.target.value)}
            placeholder={placeholder}
          />
        </div>
      ))}
    </>
  )
}
