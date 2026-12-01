// SPDX-License-Identifier: AGPL-3.0-or-later

import { formatClock } from '@/lib/time'

/**
 * Where a job's exclusion of a worker stands: "excluded until 14:30" while it
 * lasts (with the weekday when that is not today), "probing" once it has ended
 * (the worker may take one task of the job to show it is healthy again).
 */
export function exclusionState(excludedUntil: string, nowMs: number): string {
  const until = new Date(excludedUntil).getTime()
  if (until <= nowMs) return 'probing'
  return `excluded until ${formatClock(until, nowMs)}`
}

/** "2 failures · excluded until 14:30": the exclusion row shown on job and worker detail. */
export function exclusionSummary(failures: number, excludedUntil: string, nowMs: number): string {
  return `${failures} ${failures === 1 ? 'failure' : 'failures'} · ${exclusionState(excludedUntil, nowMs)}`
}
