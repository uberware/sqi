// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, act } from '@testing-library/react'
import type { ReactNode } from 'react'
import FilterToolbar from './FilterToolbar'

const statuses = [
  { label: 'All', value: '' },
  { label: 'Online', value: 'online', count: 3 },
]

describe('FilterToolbar', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => vi.useRealTimers())

  it('renders pills with counts and fires onStatusChange', () => {
    const onStatusChange = vi.fn()
    render(
      <FilterToolbar
        statuses={statuses}
        activeStatus=""
        onStatusChange={onStatusChange}
        search=""
        onSearchChange={vi.fn()}
        searchPlaceholder="Search…"
        searchLabel="Search items"
      />,
    )
    expect(screen.getByText('3')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /online/i }))
    expect(onStatusChange).toHaveBeenCalledWith('online')
  })

  it('debounces search and emits the settled value', () => {
    const onSearchChange = vi.fn()
    render(
      <FilterToolbar
        statuses={statuses}
        activeStatus=""
        onStatusChange={vi.fn()}
        search=""
        onSearchChange={onSearchChange}
        searchPlaceholder="Search…"
        searchLabel="Search items"
      />,
    )
    fireEvent.change(screen.getByLabelText('Search items'), { target: { value: 'foo' } })
    expect(onSearchChange).not.toHaveBeenCalled()
    act(() => vi.advanceTimersByTime(300))
    expect(onSearchChange).toHaveBeenCalledWith('foo')
  })
  it('renders extra filter controls after the search box', () => {
    render(
      <FilterToolbar
        statuses={statuses}
        activeStatus=""
        onStatusChange={vi.fn()}
        search=""
        onSearchChange={vi.fn()}
        searchPlaceholder="Search…"
        searchLabel="Search items"
      >
        <button type="button">Extra filter</button>
      </FilterToolbar>,
    )
    const search = screen.getByLabelText('Search items')
    const extra = screen.getByRole('button', { name: 'Extra filter' })
    expect(search.compareDocumentPosition(extra) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })

  it('renders a second row below the status and search row, inside the same bar', () => {
    const { container } = render(
      <FilterToolbar
        statuses={statuses}
        activeStatus=""
        onStatusChange={vi.fn()}
        search=""
        onSearchChange={vi.fn()}
        searchPlaceholder="Search…"
        searchLabel="Search items"
        below={<button type="button">Second row</button>}
      />,
    )
    const row = screen.getByRole('toolbar', { name: 'Filter by status' }).parentElement
    const second = screen.getByRole('button', { name: 'Second row' })
    expect(row?.contains(screen.getByLabelText('Search items'))).toBe(true)
    expect(row?.contains(second)).toBe(false)
    expect(container.firstElementChild?.contains(second)).toBe(true)
    expect(container.firstElementChild?.contains(row ?? null)).toBe(true)
  })

  it('keeps the search box, its text and focus when a second row appears', () => {
    const toolbar = (below: ReactNode) => (
      <FilterToolbar
        statuses={statuses}
        activeStatus=""
        onStatusChange={vi.fn()}
        search=""
        onSearchChange={vi.fn()}
        searchPlaceholder="Search…"
        searchLabel="Search items"
        below={below}
      />
    )
    const { rerender } = render(toolbar(undefined))
    const search = screen.getByLabelText('Search items')
    search.focus()
    fireEvent.change(search, { target: { value: 'nig' } })

    rerender(toolbar(<button type="button">Second row</button>))

    expect(screen.getByLabelText('Search items')).toBe(search)
    expect(search).toHaveValue('nig')
    expect(search).toHaveFocus()
  })
})
