// SPDX-License-Identifier: AGPL-3.0-or-later

/** `n` followed by `one` when n is 1, else by `many`: "1 job", "3 jobs". */
export function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`
}

/** The message of a thrown Error, or "Unknown error" for anything else. */
export function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : 'Unknown error'
}
