// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router'
import type { ReactNode } from 'react'
import FarmAlertBanner from './FarmAlertBanner'
import { WebSocketProvider } from '@/ws/context'
import type { Farm } from '@/api/types'

class MockWebSocket {
  static readonly OPEN = 1
  readyState = 0
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: (() => void) | null = null
  send(): void {}
  close(): void {}
}

const fetchMock = vi.fn<typeof fetch>()

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
  vi.stubGlobal('WebSocket', MockWebSocket)
})
afterEach(() => {
  vi.unstubAllGlobals()
})

function Wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <WebSocketProvider url="ws://test">{children}</WebSocketProvider>
      </MemoryRouter>
    </QueryClientProvider>
  )
}

function farm(overrides: Partial<Farm> = {}): Farm {
  return {
    id: 'f1',
    name: 'Main',
    max_concurrent_tasks: 10,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

function respond(body: unknown): void {
  fetchMock.mockResolvedValue(
    new Response(JSON.stringify(body), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    }),
  )
}

const REASON = 'farm-wide failures: 4 workers would be disabled (cap 2): a, b, c, d'

describe('FarmAlertBanner', () => {
  it('shows the reason of a farm with a failure alert as an alert', async () => {
    respond([farm({ failure_alert_reason: REASON, failure_alert_at: '2026-11-28T10:00:00Z' })])
    render(<FarmAlertBanner />, { wrapper: Wrapper })
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent(REASON)
  })

  it('names the farm when there are several', async () => {
    respond([
      farm({ id: 'f1', name: 'Main', failure_alert_reason: REASON }),
      farm({ id: 'f2', name: 'Burst' }),
    ])
    render(<FarmAlertBanner />, { wrapper: Wrapper })
    expect(await screen.findByRole('alert')).toHaveTextContent('Main')
  })

  it('renders nothing when no farm has an alert', async () => {
    respond([farm()])
    render(<FarmAlertBanner />, { wrapper: Wrapper })
    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('renders nothing when the farm list is not an array', async () => {
    respond({ items: [], total: 0, limit: 50, offset: 0 })
    render(<FarmAlertBanner />, { wrapper: Wrapper })
    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('picks up an alert raised with no WebSocket event by polling', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      respond([farm()])
      render(<FarmAlertBanner />, { wrapper: Wrapper })
      await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()

      respond([farm({ failure_alert_reason: REASON })])
      await vi.advanceTimersByTimeAsync(30_000)
      expect(await screen.findByRole('alert')).toHaveTextContent(REASON)
    } finally {
      vi.useRealTimers()
    }
  })
})
