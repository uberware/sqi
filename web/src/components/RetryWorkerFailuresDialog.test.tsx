// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import RetryWorkerFailuresDialog from './RetryWorkerFailuresDialog'

const fetchMock = vi.fn<typeof fetch>()

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => {
  vi.unstubAllGlobals()
})

function wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  return <QueryClientProvider client={client}>{children}</QueryClientProvider>
}

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': status === 200 ? 'application/json' : 'application/problem+json' },
  })
}

function bodyOf(call: number): { since: string; dry_run: boolean } {
  const init = fetchMock.mock.calls[call]?.[1]
  return JSON.parse(String(init?.body)) as { since: string; dry_run: boolean }
}

const worker = { id: 'w1', name: 'node', hostname: 'h' }

function open(onClose = vi.fn()) {
  render(<RetryWorkerFailuresDialog worker={worker} onClose={onClose} />, { wrapper })
  return onClose
}

describe('RetryWorkerFailuresDialog', () => {
  it('previews the last hour with a dry run', async () => {
    fetchMock.mockResolvedValue(
      json({
        tasks: 3,
        jobs: 2,
        resumed_jobs: 1,
        skipped_jobs: [
          { id: 'a', reason: 'no access' },
          { id: 'b', reason: 'no access' },
          { id: 'c', reason: 'parked: most failures were on other workers' },
        ],
        failed_jobs: [],
      }),
    )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    expect(await screen.findByText('3 tasks in 2 jobs, 1 parked job will resume')).toBeVisible()
    expect(screen.getByText('2 jobs skipped (no access)')).toBeVisible()
    expect(
      screen.getByText('1 job skipped (parked: most failures were on other workers)'),
    ).toBeVisible()
    const b = bodyOf(0)
    expect(b.dry_run).toBe(true)
    expect(Math.abs(Date.parse(b.since) - (Date.now() - 3_600_000))).toBeLessThan(1000)
    expect(screen.getByRole('button', { name: 'Retry 3 tasks' })).toBeEnabled()
  })

  it('uses singular nouns for a count of one', async () => {
    fetchMock.mockResolvedValue(
      json({ tasks: 1, jobs: 1, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
    )
    open()
    fireEvent.click(screen.getByLabelText('Last 24 hours'))
    expect(await screen.findByText('1 task in 1 job')).toBeVisible()
  })

  it('confirms with dry_run false and the same since, then shows real counts', async () => {
    fetchMock
      .mockResolvedValueOnce(
        json({ tasks: 3, jobs: 2, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
      )
      .mockResolvedValueOnce(
        json({ tasks: 2, jobs: 2, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
      )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    fireEvent.click(await screen.findByRole('button', { name: 'Retry 3 tasks' }))
    expect(await screen.findByText('Retried 2 tasks in 2 jobs')).toBeVisible()
    expect(bodyOf(1)).toEqual({ since: bodyOf(0).since, dry_run: false })
    expect(screen.getByRole('button', { name: 'Close' })).toBeVisible()
  })

  it('says how many jobs hit an error after a real run', async () => {
    fetchMock
      .mockResolvedValueOnce(
        json({ tasks: 3, jobs: 3, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
      )
      .mockResolvedValueOnce(
        json({ tasks: 1, jobs: 1, resumed_jobs: 0, skipped_jobs: [], failed_jobs: ['j2', 'j3'] }),
      )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    fireEvent.click(await screen.findByRole('button', { name: 'Retry 3 tasks' }))
    expect(await screen.findByText('Retried 1 task in 1 job')).toBeVisible()
    expect(screen.getByRole('alert')).toHaveTextContent(
      '2 jobs hit an error and may be only partly retried. Run it again to retry what is still failed.',
    )
  })

  it('uses the singular for one job that hit an error', async () => {
    fetchMock
      .mockResolvedValueOnce(
        json({ tasks: 1, jobs: 1, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
      )
      .mockResolvedValueOnce(
        json({ tasks: 0, jobs: 0, resumed_jobs: 0, skipped_jobs: [], failed_jobs: ['j1'] }),
      )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    fireEvent.click(await screen.findByRole('button', { name: 'Retry 1 task' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(
      '1 job hit an error and may be only partly retried. Run it again to retry what is still failed.',
    )
  })

  it('words the result in the past tense when parked jobs resumed', async () => {
    fetchMock
      .mockResolvedValueOnce(
        json({ tasks: 3, jobs: 2, resumed_jobs: 1, skipped_jobs: [], failed_jobs: [] }),
      )
      .mockResolvedValueOnce(
        json({ tasks: 3, jobs: 2, resumed_jobs: 1, skipped_jobs: [], failed_jobs: [] }),
      )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    fireEvent.click(await screen.findByRole('button', { name: 'Retry 3 tasks' }))
    expect(await screen.findByText('Retried 3 tasks in 2 jobs, 1 parked job resumed')).toBeVisible()
  })

  it('words a resume-only run as a resume', async () => {
    fetchMock.mockResolvedValue(
      json({ tasks: 0, jobs: 0, resumed_jobs: 2, skipped_jobs: [], failed_jobs: [] }),
    )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    expect(await screen.findByRole('button', { name: 'Resume 2 parked jobs' })).toBeEnabled()
  })

  it('uses the singular for one parked job to resume', async () => {
    fetchMock.mockResolvedValue(
      json({ tasks: 0, jobs: 0, resumed_jobs: 1, skipped_jobs: [], failed_jobs: [] }),
    )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    expect(await screen.findByRole('button', { name: 'Resume 1 parked job' })).toBeEnabled()
  })

  it('disables confirm when there is nothing to retry', async () => {
    fetchMock.mockResolvedValue(
      json({ tasks: 0, jobs: 0, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
    )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    expect(await screen.findByText('0 tasks in 0 jobs')).toBeVisible()
    expect(screen.getByRole('button', { name: 'Retry 0 tasks' })).toBeDisabled()
  })

  it('shows the problem detail on a 403', async () => {
    fetchMock.mockResolvedValue(
      json({ type: 'about:blank', title: 'Forbidden', status: 403, detail: 'no permission' }, 403),
    )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    expect(await screen.findByRole('alert')).toHaveTextContent('no permission')
  })

  it('converts a custom local time to ISO and waits for a value', async () => {
    fetchMock.mockResolvedValue(
      json({ tasks: 1, jobs: 1, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
    )
    open()
    fireEvent.click(screen.getByLabelText('Custom'))
    expect(fetchMock).not.toHaveBeenCalled()
    fireEvent.change(
      screen.getByLabelText('Failed since', { selector: 'input[type=datetime-local]' }),
      {
        target: { value: '2026-11-01T08:30' },
      },
    )
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    expect(bodyOf(0).since).toBe(new Date('2026-11-01T08:30').toISOString())
  })

  it('counts a custom time once the user stops typing', async () => {
    fetchMock.mockResolvedValue(
      json({ tasks: 1, jobs: 1, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
    )
    open()
    fireEvent.click(screen.getByLabelText('Custom'))
    const input = screen.getByLabelText('Failed since', { selector: 'input[type=datetime-local]' })
    fireEvent.change(input, { target: { value: '2026-11-01T08:00' } })
    fireEvent.change(input, { target: { value: '2026-11-01T08:30' } })
    expect(await screen.findByText('1 task in 1 job')).toBeVisible()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(bodyOf(0).since).toBe(new Date('2026-11-01T08:30').toISOString())
  })

  it('ignores a stale preview that arrives after a newer one', async () => {
    let resolveFirst: (r: Response) => void = () => {}
    fetchMock
      .mockReturnValueOnce(new Promise<Response>((r) => (resolveFirst = r)))
      .mockResolvedValueOnce(
        json({ tasks: 5, jobs: 5, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }),
      )
    open()
    fireEvent.click(screen.getByLabelText('Last hour'))
    fireEvent.click(screen.getByLabelText('Last 24 hours'))
    expect(await screen.findByText('5 tasks in 5 jobs')).toBeVisible()
    resolveFirst(json({ tasks: 9, jobs: 9, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }))
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.getByText('5 tasks in 5 jobs')).toBeVisible()
    expect(screen.queryByText('9 tasks in 9 jobs')).not.toBeInTheDocument()
  })

  it('focuses the first preset and closes on Escape', () => {
    const onClose = open()
    expect(screen.getByLabelText('Last hour')).toHaveFocus()
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(onClose).toHaveBeenCalled()
  })

  it('closes on Cancel', () => {
    const onClose = open()
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(onClose).toHaveBeenCalled()
  })

  describe('presets from the worker state', () => {
    const empty = { tasks: 1, jobs: 1, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }
    const exclusions = [
      {
        job_id: 'j1',
        job_name: 'a',
        failures: 3,
        excluded_until: '2026-11-28T11:00:00Z',
        first_excluded_at: '2026-11-28T09:45:00Z',
      },
      {
        job_id: 'j2',
        job_name: 'b',
        failures: 3,
        excluded_until: '2026-11-28T11:00:00Z',
        first_excluded_at: '2026-11-28T09:15:00Z',
      },
    ]

    it('offers neither extra preset for a worker that is neither disabled nor excluded', () => {
      open()
      expect(screen.queryByLabelText('Since disabled')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Since its failures began')).not.toBeInTheDocument()
      expect(screen.getByLabelText('Last hour')).not.toBeChecked()
    })

    it('offers the earliest exclusion without choosing it, and counts from it once chosen', async () => {
      fetchMock.mockResolvedValue(json(empty))
      render(
        <RetryWorkerFailuresDialog
          worker={{ ...worker, status: 'online', excluded_jobs: exclusions }}
          onClose={vi.fn()}
        />,
        { wrapper },
      )
      // Nothing is chosen, or counted, until the operator picks a starting point.
      for (const label of ['Since its failures began', 'Last hour', 'Last 24 hours', 'Custom']) {
        expect(screen.getByLabelText(label)).not.toBeChecked()
      }
      expect(fetchMock).not.toHaveBeenCalled()
      fireEvent.click(screen.getByLabelText('Since its failures began'))
      expect(await screen.findByText('1 task in 1 job')).toBeVisible()
      expect(bodyOf(0)).toEqual({ since: '2026-11-28T09:15:00.000Z', dry_run: true })
    })

    it('offers Since disabled only for a disabled worker, from disabled_at', async () => {
      fetchMock.mockResolvedValue(json(empty))
      render(
        <RetryWorkerFailuresDialog
          worker={{
            ...worker,
            status: 'disabled',
            disabled_at: '2026-11-28T10:30:00Z',
            excluded_jobs: [],
          }}
          onClose={vi.fn()}
        />,
        { wrapper },
      )
      expect(screen.queryByLabelText('Since its failures began')).not.toBeInTheDocument()
      expect(screen.getByLabelText('Since disabled')).not.toBeChecked()
      fireEvent.click(screen.getByLabelText('Since disabled'))
      expect(await screen.findByText('1 task in 1 job')).toBeVisible()
      expect(bodyOf(0).since).toBe('2026-11-28T10:30:00.000Z')
    })

    it('does not offer Since disabled for an enabled worker that still has a disabled_at', () => {
      render(
        <RetryWorkerFailuresDialog
          worker={{ ...worker, status: 'online', disabled_at: '2026-11-28T10:30:00Z' }}
          onClose={vi.fn()}
        />,
        { wrapper },
      )
      expect(screen.queryByLabelText('Since disabled')).not.toBeInTheDocument()
    })
  })
})
