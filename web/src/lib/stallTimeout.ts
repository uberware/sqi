// SPDX-License-Identifier: AGPL-3.0-or-later

const MIN_SECONDS = 60
export const MAX_STALL_TIMEOUT_SECONDS = 86400

/** The reason a stall timeout in seconds is not acceptable to the server, or null. */
export function stallTimeoutError(seconds: number | null): string | null {
  if (seconds === null || seconds === 0) return null
  if (seconds >= MIN_SECONDS && seconds <= MAX_STALL_TIMEOUT_SECONDS) return null
  return `Enter 0 to turn it off, or ${MIN_SECONDS / 60} to ${MAX_STALL_TIMEOUT_SECONDS / 60} minutes.`
}
