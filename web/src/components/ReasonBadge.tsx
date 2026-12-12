// SPDX-License-Identifier: AGPL-3.0-or-later

import styles from './ReasonBadge.module.css'

interface ReasonBadgeProps {
  /** The pill's text, e.g. "Unschedulable". */
  label: string
  /** Human-readable reason, shown as the tooltip and as visually hidden text. */
  reason: string
  className?: string
}

/**
 * Small warning pill that carries a reason: "Unschedulable" next to a task's
 * status, "Unhealthy" next to a worker's name. The reason follows the label as visually
 * hidden text.
 */
export default function ReasonBadge({ label, reason, className }: ReasonBadgeProps) {
  return (
    <span className={[styles.badge, className].filter(Boolean).join(' ')} title={reason}>
      {label}
      <span className="visuallyHidden">: {reason}</span>
    </span>
  )
}
