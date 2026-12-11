// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi } from 'vitest'
import { act, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import DiagnosticsPanel from '@/components/DiagnosticsPanel'
import * as api from '@/api/diagnostics'
import type { UseQueryResult } from '@tanstack/react-query'
import type { DiagnosticLogsResponse, DiagRecord } from '@/api/diagnostics'

// Captures the panel's push handler so a test can deliver pushes.
const ws = vi.hoisted(() => ({ handler: null as ((payload: unknown) => void) | null }))

vi.mock('@/ws/context', () => ({
  useWebSocket: (_subject: string, handler: (payload: unknown) => void) => {
    ws.handler = handler
  },
}))

vi.mock('@/api/diagnostics', async (importOriginal) => {
  const orig = await importOriginal<typeof import('@/api/diagnostics')>()
  return { ...orig, useDiagnosticsLogs: vi.fn() }
})

function makeQueryResult(
  overrides: Partial<UseQueryResult<DiagnosticLogsResponse>>,
): UseQueryResult<DiagnosticLogsResponse> {
  return {
    data: undefined,
    isLoading: false,
    isError: false,
    isPending: false,
    isFetching: false,
    isSuccess: false,
    isLoadingError: false,
    isRefetchError: false,
    isPlaceholderData: false,
    isStale: false,
    isRefetching: false,
    isPaused: false,
    status: 'pending',
    fetchStatus: 'idle',
    error: null,
    dataUpdatedAt: 0,
    errorUpdatedAt: 0,
    failureCount: 0,
    failureReason: null,
    errorUpdateCount: 0,
    refetch: vi.fn(),
    promise: Promise.resolve({ records: [] }),
    ...overrides,
  } as unknown as UseQueryResult<DiagnosticLogsResponse>
}

function renderPanel(component: string) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <DiagnosticsPanel component={component} title="Server log" />
    </QueryClientProvider>,
  )
}

describe('DiagnosticsPanel', () => {
  it('renders fetched records with level and message', async () => {
    vi.mocked(api.useDiagnosticsLogs).mockReturnValue(
      makeQueryResult({
        data: {
          records: [
            {
              ts: '2026-06-17T12:00:00Z',
              component: 'server',
              level: 'ERROR',
              msg: 'process not found',
            },
          ],
        },
        isSuccess: true,
        status: 'success',
      }),
    )
    renderPanel('server')
    expect(await screen.findByText('process not found')).toBeInTheDocument()
    expect(screen.getByText('ERROR')).toBeInTheDocument()
  })

  it('queries all components and skips the component filter when component is empty', async () => {
    vi.mocked(api.useDiagnosticsLogs).mockReturnValue(
      makeQueryResult({
        data: {
          records: [
            {
              ts: '2026-06-17T12:00:00Z',
              component: 'worker:w1',
              level: 'ERROR',
              msg: 'all-components hit',
            },
          ],
        },
        isSuccess: true,
        status: 'success',
      }),
    )
    renderPanel('')
    // The record from a non-matching component is still rendered.
    expect(await screen.findByText('all-components hit')).toBeInTheDocument()
    // The REST params omit `component` entirely so the backend returns all.
    const lastCall = vi.mocked(api.useDiagnosticsLogs).mock.calls.at(-1)
    expect(lastCall?.[0]).not.toHaveProperty('component')
  })

  it('renders the log region in fill mode', async () => {
    vi.mocked(api.useDiagnosticsLogs).mockReturnValue(
      makeQueryResult({
        data: {
          records: [
            {
              ts: '2026-06-17T12:00:00Z',
              component: 'server',
              level: 'INFO',
              msg: 'fill mode line',
            },
          ],
        },
        isSuccess: true,
        status: 'success',
      }),
    )
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <DiagnosticsPanel component="server" title="Server log" fill />
      </QueryClientProvider>,
    )
    expect(await screen.findByText('fill mode line')).toBeInTheDocument()
    expect(screen.getByRole('log')).toBeInTheDocument()
  })

  it('renders structured attributes including the error detail', async () => {
    vi.mocked(api.useDiagnosticsLogs).mockReturnValue(
      makeQueryResult({
        data: {
          records: [
            {
              ts: '2026-06-17T12:00:00Z',
              component: 'worker:worker-3',
              level: 'ERROR',
              msg: 'executor: task process error',
              attrs: {
                task_id: '4a7d3b72',
                error: 'fork/exec main: no such file or directory',
              },
            },
          ],
        },
        isSuccess: true,
        status: 'success',
      }),
    )
    renderPanel('worker:worker-3')
    expect(await screen.findByText('executor: task process error')).toBeInTheDocument()
    expect(screen.getByText('fork/exec main: no such file or directory')).toBeInTheDocument()
    expect(screen.getByText('error')).toBeInTheDocument()
    expect(screen.getByText('task_id')).toBeInTheDocument()
  })

  it('shows an empty state when there are no records', async () => {
    vi.mocked(api.useDiagnosticsLogs).mockReturnValue(
      makeQueryResult({
        data: { records: [] },
        isSuccess: true,
        status: 'success',
      }),
    )
    renderPanel('server')
    expect(await screen.findByText(/no diagnostic logs/i)).toBeInTheDocument()
  })

  it('renders its own heading by default', () => {
    vi.mocked(api.useDiagnosticsLogs).mockReturnValue(
      makeQueryResult({ data: { records: [] }, isSuccess: true, status: 'success' }),
    )
    renderPanel('server')
    expect(screen.getByRole('heading', { name: 'Server log' })).toBeInTheDocument()
  })

  it('omits its own heading when showTitle is false but keeps the accessible label', () => {
    vi.mocked(api.useDiagnosticsLogs).mockReturnValue(
      makeQueryResult({ data: { records: [] }, isSuccess: true, status: 'success' }),
    )
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <DiagnosticsPanel component="server" title="Server log" showTitle={false} />
      </QueryClientProvider>,
    )
    expect(screen.queryByRole('heading', { name: 'Server log' })).not.toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'Server log' })).toBeInTheDocument()
  })

  describe('live records after a refetch', () => {
    function rest(...records: DiagnosticLogsResponse['records']) {
      return makeQueryResult({ data: { records }, isSuccess: true, status: 'success' })
    }

    function push(ts: string, msg: string) {
      act(() => {
        ws.handler?.({ component: 'server', level: 'INFO', msg, at: ts })
      })
    }

    const first = {
      ts: '2026-06-17T12:00:00Z',
      component: 'server',
      level: 'INFO',
      msg: 'first',
    } satisfies DiagRecord
    const second = {
      ts: '2026-06-17T12:00:02Z',
      component: 'server',
      level: 'INFO',
      msg: 'second',
    } satisfies DiagRecord

    function messages(): string[] {
      return screen
        .getAllByRole('listitem')
        .map((li) => li.querySelector('[class*="msgText"]')?.textContent ?? '')
    }

    // Each call builds a new element, so a rerender reads the mock again.
    function renderWith(component = 'server') {
      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      const ui = () => (
        <QueryClientProvider client={qc}>
          <DiagnosticsPanel component={component} title="Server log" />
        </QueryClientProvider>
      )
      const view = render(ui())
      return () => view.rerender(ui())
    }

    // After an overflow or a reconnect the provider refetches the records,
    // which then hold the ones that arrived live as well.
    it('shows a live record once when the refetch returns it too', () => {
      vi.mocked(api.useDiagnosticsLogs).mockReturnValue(rest(first))
      const rerender = renderWith()
      push(second.ts, 'second')
      expect(messages()).toEqual(['first', 'second'])

      vi.mocked(api.useDiagnosticsLogs).mockReturnValue(rest(first, second))
      rerender()
      expect(messages()).toEqual(['first', 'second'])
    })

    it('keeps a live record newer than the refetched ones after them', () => {
      vi.mocked(api.useDiagnosticsLogs).mockReturnValue(rest(first))
      const rerender = renderWith()
      push('2026-06-17T12:00:05Z', 'later')

      vi.mocked(api.useDiagnosticsLogs).mockReturnValue(rest(first, second))
      rerender()
      expect(messages()).toEqual(['first', 'second', 'later'])
    })

    // The refetch returns the newest records, so it covers any older live one.
    it('drops a live record older than the newest refetched one', () => {
      vi.mocked(api.useDiagnosticsLogs).mockReturnValue(rest(first))
      const rerender = renderWith()
      push('2026-06-17T12:00:01Z', 'aged out')

      vi.mocked(api.useDiagnosticsLogs).mockReturnValue(rest(first, second))
      rerender()
      expect(messages()).toEqual(['first', 'second'])
    })

    // A resubscribe after a reconnect replays the pushes the server still holds.
    it('ignores a replayed push it already shows', () => {
      vi.mocked(api.useDiagnosticsLogs).mockReturnValue(rest(first))
      renderWith()
      push(second.ts, 'second')
      push(second.ts, 'second')
      expect(messages()).toEqual(['first', 'second'])
    })
  })
})
