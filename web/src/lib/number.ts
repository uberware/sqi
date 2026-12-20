// SPDX-License-Identifier: AGPL-3.0-or-later

/**
 * A whole number with the locale's digit grouping (1,234,567 in en-US).
 * `locale` defaults to the runtime's, as the dates on each page do.
 */
export function formatInteger(n: number, locale?: string): string {
  return n.toLocaleString(locale, { maximumFractionDigits: 0 })
}
