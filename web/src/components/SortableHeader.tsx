// SPDX-License-Identifier: AGPL-3.0-or-later

import { ChevronDown, ChevronUp, ChevronUpDown } from '@/components/icons'
import type { SortDirection } from '@/hooks/useListFilters'
import styles from './SortableHeader.module.css'

export interface SortableHeaderProps {
  label: string
  /** The column's current direction, or undefined when it is not the sorted column. */
  direction: SortDirection | undefined
  /** Called on click, Enter or Space; the parent decides the next sort. */
  onSort: () => void
}

/**
 * A sortable column header. The parent `<th>` supplies `aria-sort`, from
 * `ariaSort(direction)` in `@/lib/ariaSort`.
 */
export default function SortableHeader({ label, direction, onSort }: SortableHeaderProps) {
  return (
    <span
      className={styles.sortableHeader}
      onClick={onSort}
      role="button"
      tabIndex={0}
      onKeyDown={(e) => {
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault()
          onSort()
        }
      }}
    >
      {label}
      <span className={styles.sortIcon} aria-hidden="true">
        {direction === 'asc' ? (
          <ChevronUp size={12} />
        ) : direction === 'desc' ? (
          <ChevronDown size={12} />
        ) : (
          <ChevronUpDown size={12} />
        )}
      </span>
    </span>
  )
}
