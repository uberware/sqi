// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { renderHook, act } from '@testing-library/react'
import { MemoryRouter } from 'react-router'
import type { ReactNode } from 'react'
import { useListFilters } from './useListFilters'

const config = {
  statuses: new Set(['running', 'pending']),
  sortFields: new Set(['name', 'created_at']),
  defaultSortField: 'created_at' as const,
  defaultSortDir: 'desc' as const,
}

function wrapper(initial = '/') {
  return ({ children }: { children: ReactNode }) => (
    <MemoryRouter initialEntries={[initial]}>{children}</MemoryRouter>
  )
}

describe('useListFilters', () => {
  it('parses defaults from an empty URL', () => {
    const { result } = renderHook(() => useListFilters(config), { wrapper: wrapper() })
    expect(result.current.status).toBe('')
    expect(result.current.search).toBe('')
    expect(result.current.sortField).toBe('created_at')
    expect(result.current.sortDir).toBe('desc')
    expect(result.current.page).toBe(1)
    expect(result.current.pageSize).toBe(50)
  })

  it('rejects unknown status and sort values', () => {
    const { result } = renderHook(() => useListFilters(config), {
      wrapper: wrapper('/?status=bogus&sort=bogus&size=999'),
    })
    expect(result.current.status).toBe('')
    expect(result.current.sortField).toBe('created_at')
    expect(result.current.pageSize).toBe(50)
  })

  it('setStatus clears page', () => {
    const { result } = renderHook(() => useListFilters(config), {
      wrapper: wrapper('/?page=4'),
    })
    act(() => result.current.setStatus('running'))
    expect(result.current.status).toBe('running')
    expect(result.current.page).toBe(1)
  })

  it('setSearch clears page; setSortFieldAndDir keeps it', () => {
    const { result } = renderHook(() => useListFilters(config), {
      wrapper: wrapper('/?page=3'),
    })
    act(() => result.current.setSortFieldAndDir('name', 'asc'))
    expect(result.current.page).toBe(3)
    expect(result.current.sortField).toBe('name')
    act(() => result.current.setSearch('foo'))
    expect(result.current.search).toBe('foo')
    expect(result.current.page).toBe(1)
  })

  it('toggleSort starts a new field ascending and flips the current one', () => {
    const { result } = renderHook(() => useListFilters(config), { wrapper: wrapper() })
    // The default sort is created_at descending.
    act(() => result.current.toggleSort('created_at'))
    expect(result.current.sortDir).toBe('asc')
    act(() => result.current.toggleSort('created_at'))
    expect(result.current.sortDir).toBe('desc')
    act(() => result.current.toggleSort('name'))
    expect(result.current.sortField).toBe('name')
    expect(result.current.sortDir).toBe('asc')
  })

  it('setPageSize clears page and persists', () => {
    const { result } = renderHook(() => useListFilters(config), {
      wrapper: wrapper('/?page=2'),
    })
    act(() => result.current.setPageSize(100))
    expect(result.current.pageSize).toBe(100)
    expect(result.current.page).toBe(1)
  })
  it('reads every repeated label param, in order, skipping blanks', () => {
    const { result } = renderHook(() => useListFilters(config), {
      wrapper: wrapper('/?label=urgent&label=&label=lighting'),
    })
    expect(result.current.labels).toEqual(['urgent', 'lighting'])
  })

  it('has no labels when the URL names none', () => {
    const { result } = renderHook(() => useListFilters(config), { wrapper: wrapper() })
    expect(result.current.labels).toEqual([])
  })

  it('setLabels writes one label param per name and clears page', () => {
    const { result } = renderHook(() => useListFilters(config), {
      wrapper: wrapper('/?page=3&label=old&status=running'),
    })
    act(() => result.current.setLabels(['a', 'b']))
    expect(result.current.labels).toEqual(['a', 'b'])
    expect(result.current.page).toBe(1)
    expect(result.current.status).toBe('running')
    act(() => result.current.setLabels([]))
    expect(result.current.labels).toEqual([])
  })

  it.each([
    ['/', 'all'],
    ['/?label_match=all', 'all'],
    ['/?label_match=any', 'any'],
    ['/?label_match=ANY', 'all'],
    ['/?label_match=both', 'all'],
  ] as const)('reads the label match from %s as %s', (url, want) => {
    const { result } = renderHook(() => useListFilters(config), { wrapper: wrapper(url) })
    expect(result.current.labelMatch).toBe(want)
  })

  it('setLabelMatch writes any, drops the param for all, and clears page', () => {
    const { result } = renderHook(() => useListFilters(config), {
      wrapper: wrapper('/?page=3&label=a&label=b'),
    })
    act(() => result.current.setLabelMatch('any'))
    expect(result.current.labelMatch).toBe('any')
    expect(result.current.page).toBe(1)
    expect(result.current.labels).toEqual(['a', 'b'])
    act(() => result.current.setPage(2))
    act(() => result.current.setLabelMatch('all'))
    expect(result.current.labelMatch).toBe('all')
    expect(result.current.page).toBe(1)
  })
})
