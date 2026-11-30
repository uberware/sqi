// SPDX-License-Identifier: AGPL-3.0-or-later

/**
 * Where a job's exclusion of a worker stands: "excluded until 14:30" while it
 * lasts, "probing" once it has ended (the worker may take one task of the job
 * to show it is healthy again).
 */
export function exclusionState(excludedUntil: string, nowMs: number): string {
  const until = new Date(excludedUntil)
  if (until.getTime() <= nowMs) return 'probing'
  const clock = until.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })
  return `excluded until ${clock}`
}
