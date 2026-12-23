// SPDX-License-Identifier: AGPL-3.0-or-later

import ReasonBadge from './ReasonBadge'

interface UnschedulableBadgeProps {
  /** Human-readable reason the task cannot currently be scheduled. */
  reason: string
  className?: string
}

/**
 * Small warning pill shown next to a task's {@link StatusBadge} while the task
 * is blocked from scheduling (e.g. no online workers with matching
 * capabilities, or no room on one that could run it). Separate from
 * `StatusBadge`, which is a closed union keyed by lifecycle status:
 * "unschedulable" is a transient condition, not a status value.
 */
export default function UnschedulableBadge({ reason, className }: UnschedulableBadgeProps) {
  return (
    <ReasonBadge
      label="Unschedulable"
      reason={reason}
      {...(className !== undefined ? { className } : {})}
    />
  )
}
