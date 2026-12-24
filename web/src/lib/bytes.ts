// SPDX-License-Identifier: AGPL-3.0-or-later

const UNITS = ['B', 'KB', 'MB', 'GB', 'TB'] as const

/**
 * formatBytes shows a byte count in 1024 steps, the base worker RAM is shown
 * in: whole bytes under a kilobyte, one decimal from KB up ("12.4 GB").
 */
export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  let value = bytes
  let unit = 0
  // Compare the rounded value, so 1023.96 MB reads "1.0 GB", not "1024.0 MB".
  while (unit < UNITS.length - 1 && Number(value.toFixed(1)) >= 1024) {
    value /= 1024
    unit++
  }
  return `${value.toFixed(1)} ${UNITS[unit]}`
}

/** formatMiB shows a worker's memory figure, which it reports in MB of 1024 KB. */
export function formatMiB(mb: number): string {
  return formatBytes(mb * 1024 ** 2)
}
