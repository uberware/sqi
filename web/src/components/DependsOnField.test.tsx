// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { useState } from 'react'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import DependsOnField from './DependsOnField'
import type { Job } from '@/api/types'

const h = vi.hoisted(() => ({ jobs: [] as Job[] }))

const useListJobsMock = vi.fn()

vi.mock('@/api/queries', async (orig) => ({
  ...(await orig<typeof import('@/api/queries')>()),
  useListJobs: (...args: unknown[]) => {
    useListJobsMock(...args)
    return {
      data: { items: h.jobs, total: h.jobs.length, limit: 200, offset: 0 },
      isLoading: false,
      error: null,
    }
  },
}))

function makeJob(overrides: Partial<Job> = {}): Job {
  return {
    id: 'job-a',
    farm_id: 'farm-1',
    queue_id: 'queue-1',
    name: 'Upstream A',
    owner: 'user',
    submitter: 'user',
    priority: 50,
    status: 'running',
    template_format: 'yaml',
    labels: [],
    failed_attempts: 0,
    created_at: '2024-01-01T00:00:00Z',
    updated_at: '2024-01-01T00:00:00Z',
    ...overrides,
  }
}

describe('DependsOnField', () => {
  beforeEach(() => {
    useListJobsMock.mockClear()
  })

  it('does not enable the candidate query until a farm is selected', () => {
    h.jobs = []
    render(<DependsOnField farmId={undefined} value={[]} onChange={vi.fn()} />)

    expect(useListJobsMock).toHaveBeenCalledWith(expect.objectContaining({ limit: 200 }), {
      enabled: false,
    })
  })

  it('enables the candidate query once a farm is selected', () => {
    h.jobs = []
    render(<DependsOnField farmId="farm-1" value={[]} onChange={vi.fn()} />)

    expect(useListJobsMock).toHaveBeenCalledWith(
      expect.objectContaining({ farm_id: 'farm-1', limit: 200 }),
      { enabled: true },
    )
  })

  it('does not ask for remaining-time figures it does not show', () => {
    h.jobs = []
    render(<DependsOnField farmId="farm-1" value={[]} onChange={vi.fn()} />)

    const params: unknown = useListJobsMock.mock.calls[0]?.[0]
    expect(params).not.toHaveProperty('include_timing')
  })

  it('lists non-terminal jobs as candidates and excludes terminal ones', () => {
    h.jobs = [
      makeJob({ id: 'job-a', name: 'Upstream A', status: 'running' }),
      makeJob({ id: 'job-b', name: 'Upstream B', status: 'completed' }),
    ]
    render(<DependsOnField farmId="farm-1" value={[]} onChange={vi.fn()} />)

    expect(screen.getByRole('checkbox', { name: /Upstream A/ })).toBeInTheDocument()
    expect(screen.queryByRole('checkbox', { name: /Upstream B/ })).not.toBeInTheDocument()
  })

  it('filters candidates by ANDed, case-insensitive substring terms', async () => {
    h.jobs = [
      makeJob({ id: 'job-a', name: 'fool-grabbing-rebar' }),
      makeJob({ id: 'job-b', name: 'barfoo' }),
      makeJob({ id: 'job-c', name: 'unrelated-thing' }),
    ]
    const user = userEvent.setup()
    render(<DependsOnField farmId="farm-1" value={[]} onChange={vi.fn()} />)

    // No filter: all three show.
    expect(screen.getAllByRole('checkbox')).toHaveLength(3)

    // "foo bar" — each word is an independent substring term, order-independent.
    await user.type(screen.getByLabelText(/filter jobs/i), 'foo bar')

    expect(screen.getByRole('checkbox', { name: /fool-grabbing-rebar/ })).toBeInTheDocument()
    expect(screen.getByRole('checkbox', { name: /barfoo/ })).toBeInTheDocument()
    expect(screen.queryByRole('checkbox', { name: /unrelated-thing/ })).not.toBeInTheDocument()
  })

  it('shows a hint when the filter matches nothing, without dropping the selection', async () => {
    h.jobs = [makeJob({ id: 'job-a', name: 'Upstream A' })]
    const user = userEvent.setup()
    const onChange = vi.fn()
    render(<DependsOnField farmId="farm-1" value={['job-a']} onChange={onChange} />)

    await user.type(screen.getByLabelText(/filter jobs/i), 'zzz-nomatch')

    expect(screen.queryAllByRole('checkbox')).toHaveLength(0)
    expect(screen.getByText(/no jobs match the filter/i)).toBeInTheDocument()
    // Filtering only hides rows — the selection itself is untouched.
    expect(onChange).not.toHaveBeenCalled()
  })

  it('reflects the current selection as checked and toggles on click', async () => {
    h.jobs = [
      makeJob({ id: 'job-a', name: 'Upstream A' }),
      makeJob({ id: 'job-b', name: 'Upstream B' }),
    ]
    const onChange = vi.fn()
    // A controlled checklist reflects each change back into `value` so the next
    // toggle accumulates — mirror that with a tiny stateful wrapper, same as a
    // real host form would (Submit.tsx / ProductSubmit.tsx).
    function Wrapper() {
      const [value, setValue] = useState<string[]>([])
      return (
        <DependsOnField
          farmId="farm-1"
          value={value}
          onChange={(ids) => {
            setValue(ids)
            onChange(ids)
          }}
        />
      )
    }
    const user = userEvent.setup()
    render(<Wrapper />)

    const a = screen.getByRole('checkbox', { name: /Upstream A/ })
    const b = screen.getByRole('checkbox', { name: /Upstream B/ })
    expect(a).not.toBeChecked()

    await user.click(a)
    expect(onChange).toHaveBeenLastCalledWith(['job-a'])
    expect(a).toBeChecked()

    await user.click(b)
    expect(onChange).toHaveBeenLastCalledWith(['job-a', 'job-b'])

    // Toggling an already-checked box removes it.
    await user.click(a)
    expect(onChange).toHaveBeenLastCalledWith(['job-b'])
  })

  it('shows a disabled placeholder when no farm is selected', () => {
    h.jobs = []
    render(<DependsOnField farmId={undefined} value={[]} onChange={vi.fn()} />)
    const group = screen.getByRole('group', { name: /depends on jobs/i })
    expect(group).toHaveAttribute('aria-disabled', 'true')
    expect(screen.getByText(/select a farm and queue first/i)).toBeInTheDocument()
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument()
  })

  it('shows a hint when a farm has no eligible candidates', () => {
    h.jobs = []
    render(<DependsOnField farmId="farm-1" value={[]} onChange={vi.fn()} />)
    const group = screen.getByRole('group', { name: /depends on jobs/i })
    expect(group).toHaveAttribute('aria-disabled', 'true')
    expect(screen.getByText(/no eligible upstream jobs/i)).toBeInTheDocument()
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument()
  })

  it('clears the selection when the farm changes', () => {
    h.jobs = [makeJob({ id: 'job-a', name: 'Upstream A' })]
    const onChange = vi.fn()
    const { rerender } = render(
      <DependsOnField farmId="farm-1" value={['job-a']} onChange={onChange} />,
    )
    expect(onChange).not.toHaveBeenCalled()

    rerender(<DependsOnField farmId="farm-2" value={['job-a']} onChange={onChange} />)
    expect(onChange).toHaveBeenCalledWith([])
  })

  it('does not clear the selection on re-render when the farm is unchanged', () => {
    h.jobs = [makeJob({ id: 'job-a', name: 'Upstream A' })]
    const onChange = vi.fn()
    const { rerender } = render(
      <DependsOnField farmId="farm-1" value={['job-a']} onChange={onChange} />,
    )
    rerender(<DependsOnField farmId="farm-1" value={['job-a']} onChange={onChange} />)
    expect(onChange).not.toHaveBeenCalled()
  })
})
