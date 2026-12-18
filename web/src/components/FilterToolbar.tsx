// SPDX-License-Identifier: AGPL-3.0-or-later

import type { ReactNode } from 'react'
import DebouncedSearchInput from './DebouncedSearchInput'
import styles from './FilterToolbar.module.css'

export interface StatusFilterOption {
  label: string
  value: string
  count?: number
}

export interface FilterToolbarProps {
  statuses: StatusFilterOption[]
  activeStatus: string
  onStatusChange: (value: string) => void
  search: string
  onSearchChange: (value: string) => void
  searchPlaceholder: string
  searchLabel: string
  /** `bar` (default): a full-width page bar. `inline`: no bar chrome, for use inside a section. */
  variant?: 'bar' | 'inline'
  /** Further filter controls, after the search box. */
  children?: ReactNode
  /** A second row of controls under the status and search row, in the same bar. */
  below?: ReactNode
}

export default function FilterToolbar({
  statuses,
  activeStatus,
  onStatusChange,
  search,
  onSearchChange,
  searchPlaceholder,
  searchLabel,
  variant = 'bar',
  children,
  below,
}: FilterToolbarProps) {
  const bar = variant === 'bar' ? styles.bar : ''
  const row = (
    <div className={styles.toolbar}>
      <div className={styles.filterBar} role="toolbar" aria-label="Filter by status">
        {statuses.map(({ label, value, count }) => (
          <button
            key={value}
            className={[
              styles.filterPill,
              activeStatus === value ? styles['filterPill--active'] : '',
            ]
              .filter(Boolean)
              .join(' ')}
            onClick={() => onStatusChange(value)}
            aria-pressed={activeStatus === value}
            aria-label={count !== undefined ? `${label} (${count})` : undefined}
            type="button"
          >
            {label}
            {count !== undefined && (
              <span className={styles.filterCount} aria-hidden="true">
                {count}
              </span>
            )}
          </button>
        ))}
      </div>
      <DebouncedSearchInput
        value={search}
        onChange={onSearchChange}
        placeholder={searchPlaceholder}
        aria-label={searchLabel}
      />
      {children}
    </div>
  )
  // One shape whether or not there is a second row, so its arrival does not
  // remount the search box and drop what is typed in it.
  return (
    <div className={[styles.rows, bar].filter(Boolean).join(' ')}>
      {row}
      {below}
    </div>
  )
}
