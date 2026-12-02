// SPDX-License-Identifier: AGPL-3.0-or-later

import { useId, useState } from 'react'
import { MAX_STALL_TIMEOUT_SECONDS, stallTimeoutError } from '@/lib/stallTimeout'
import styles from './StallTimeoutField.module.css'

/**
 * The stall-timeout override of a farm or queue. The value is in seconds, as
 * the API holds it; the input is in minutes. Empty means inherit (null) and 0
 * turns stall detection off. Out-of-range input is still reported through
 * onChange, as the seconds it implies, so the host can block submit with
 * `stallTimeoutError` (`@/lib/stallTimeout`). Layout comes from the host
 * through the className props, as with RetryPolicyFields.
 */

const HELP = 'Kill a task that uses no CPU and writes no output for this long. 0 turns it off.'

export interface StallTimeoutFieldProps {
  /** Seconds; null inherits. */
  value: number | null
  onChange: (value: number | null) => void
  /** Placeholder shown while empty, e.g. "Inherit farm default". */
  inheritLabel: string
  fieldClassName?: string | undefined
  labelClassName?: string | undefined
  inputClassName?: string | undefined
  hintClassName?: string | undefined
}

/** Minutes text for seconds, to at most two decimal places (100 s is 1.67). */
function toText(seconds: number | null): string {
  return seconds === null ? '' : String(Number((seconds / 60).toFixed(2)))
}

/** The seconds a minutes text stands for; empty or unparseable text inherits. */
function toSeconds(text: string): number | null {
  const minutes = text.trim() === '' ? NaN : Number(text)
  return Number.isFinite(minutes) ? Math.round(minutes * 60) : null
}

export default function StallTimeoutField({
  value,
  onChange,
  inheritLabel,
  fieldClassName,
  labelClassName,
  inputClassName,
  hintClassName,
}: StallTimeoutFieldProps) {
  const id = useId()
  const hintId = `${id}-hint`
  const errorId = `${id}-error`
  const [text, setText] = useState(() => toText(value))
  const error = stallTimeoutError(toSeconds(text))

  function handleChange(next: string) {
    setText(next)
    onChange(toSeconds(next))
  }

  return (
    <div className={fieldClassName}>
      <label htmlFor={id} className={labelClassName}>
        Stall timeout (minutes)
      </label>
      <input
        id={id}
        type="number"
        min={0}
        max={MAX_STALL_TIMEOUT_SECONDS / 60}
        step="any"
        className={inputClassName}
        value={text}
        onChange={(e) => handleChange(e.target.value)}
        placeholder={inheritLabel}
        aria-invalid={error !== null}
        aria-describedby={error === null ? hintId : `${hintId} ${errorId}`}
      />
      <span id={hintId} className={hintClassName}>
        {HELP}
      </span>
      {error !== null && (
        <span id={errorId} role="alert" className={styles.error}>
          {error}
        </span>
      )}
    </div>
  )
}
