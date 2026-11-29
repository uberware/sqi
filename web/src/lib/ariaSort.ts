// SPDX-License-Identifier: AGPL-3.0-or-later

import type { SortDirection } from '@/hooks/useListFilters'

/** The `aria-sort` value of a column header sorted in `direction` (undefined: not sorted). */
export function ariaSort(
  direction: SortDirection | undefined,
): 'ascending' | 'descending' | 'none' {
  if (direction === undefined) return 'none'
  return direction === 'asc' ? 'ascending' : 'descending'
}
