// SPDX-License-Identifier: AGPL-3.0-or-later

import { parseOptionalInt } from '@/lib/parse'

/** The retry-policy and worker-failure overrides, keyed by form field, with the API field each maps to. */
export const RETRY_FIELD_API_KEYS = {
  maxAttempts: 'max_attempts',
  retryDelaySeconds: 'retry_delay_seconds',
  failureLimit: 'failure_limit',
  workerFailureLimit: 'worker_failure_limit',
  workerFailureCooldownSeconds: 'worker_failure_cooldown_seconds',
} as const

export type RetryField = keyof typeof RETRY_FIELD_API_KEYS
type RetryApiKey = (typeof RETRY_FIELD_API_KEYS)[RetryField]

/** Form state for the overrides: every field a string, blank meaning "inherit". */
export type RetryFormValues = Record<RetryField, string>

export const EMPTY_RETRY_VALUES: RetryFormValues = {
  maxAttempts: '',
  retryDelaySeconds: '',
  failureLimit: '',
  workerFailureLimit: '',
  workerFailureCooldownSeconds: '',
}

const FIELDS = Object.keys(RETRY_FIELD_API_KEYS) as RetryField[]

/** Form state seeded from a farm or queue: an override that is unset reads blank. */
export function retryFormValues(source: Partial<Record<RetryApiKey, number>>): RetryFormValues {
  const values = { ...EMPTY_RETRY_VALUES }
  for (const field of FIELDS) {
    const n = source[RETRY_FIELD_API_KEYS[field]]
    if (n !== undefined) values[field] = String(n)
  }
  return values
}

/** The form's overrides as API fields; a blank or non-numeric one is undefined (inherited). */
export function parseRetryValues(values: RetryFormValues): Record<RetryApiKey, number | undefined> {
  const out = {} as Record<RetryApiKey, number | undefined>
  for (const field of FIELDS) out[RETRY_FIELD_API_KEYS[field]] = parseOptionalInt(values[field])
  return out
}
