// SPDX-License-Identifier: AGPL-3.0-or-later

import styles from './ReasonBadge.module.css'

interface ReasonBadgeProps {
  /** The pill's text, e.g. "Unschedulable". */
  label: string
  /** Human-readable reason, shown as the tooltip and in the accessible name. */
  reason: string
  className?: string
}

/**
 * Small warning pill that carries a reason: "Unschedulable" next to a task's
 * status, "Unhealthy" next to a worker's name. The accessible name is
 * "<label>: <reason>".
 */
export default function ReasonBadge({ label, reason, className }: ReasonBadgeProps) {
  return (
    <span
      className={[styles.badge, className].filter(Boolean).join(' ')}
      role="img"
      title={reason}
      aria-label={`${label}: ${reason}`}
    >
      {label}
    </span>
  )
}
