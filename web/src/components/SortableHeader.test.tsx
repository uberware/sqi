// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import SortableHeader from './SortableHeader'
import { ariaSort } from '@/lib/ariaSort'

describe('SortableHeader', () => {
  it('calls onSort on click, Enter and Space', () => {
    const onSort = vi.fn()
    render(<SortableHeader label="Status" direction={undefined} onSort={onSort} />)
    const button = screen.getByRole('button', { name: 'Status' })
    fireEvent.click(button)
    fireEvent.keyDown(button, { key: 'Enter' })
    fireEvent.keyDown(button, { key: ' ' })
    fireEvent.keyDown(button, { key: 'a' })
    expect(onSort).toHaveBeenCalledTimes(3)
  })
})

describe('ariaSort', () => {
  it('maps a direction to its aria-sort value', () => {
    expect(ariaSort(undefined)).toBe('none')
    expect(ariaSort('asc')).toBe('ascending')
    expect(ariaSort('desc')).toBe('descending')
  })
})
