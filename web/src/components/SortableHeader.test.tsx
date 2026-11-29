// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import SortableHeader from './SortableHeader'
import type { SortDirection } from '@/hooks/useListFilters'

function renderHeader(direction: SortDirection | undefined, onSort = vi.fn()) {
  render(
    <table>
      <thead>
        <tr>
          <SortableHeader label="Status" direction={direction} onSort={onSort} />
        </tr>
      </thead>
    </table>,
  )
  return screen.getByRole('columnheader')
}

describe('SortableHeader', () => {
  it('calls onSort on click, Enter and Space', () => {
    const onSort = vi.fn()
    renderHeader(undefined, onSort)
    const button = screen.getByRole('button', { name: 'Status' })
    fireEvent.click(button)
    fireEvent.keyDown(button, { key: 'Enter' })
    fireEvent.keyDown(button, { key: ' ' })
    fireEvent.keyDown(button, { key: 'a' })
    expect(onSort).toHaveBeenCalledTimes(3)
  })

  it.each([
    [undefined, 'none'],
    ['asc', 'ascending'],
    ['desc', 'descending'],
  ] as const)('sets aria-sort for direction %s', (direction, expected) => {
    expect(renderHeader(direction)).toHaveAttribute('aria-sort', expected)
  })
})
