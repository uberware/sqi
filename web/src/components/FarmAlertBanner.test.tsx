// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router'
import type { ReactNode } from 'react'
import { act } from '@testing-library/react'
import FarmAlertBanner from './FarmAlertBanner'
import { WebSocketProvider } from '@/ws/context'
import type { MessageHandler } from '@/ws/types'

const wsHandlers = vi.hoisted(() => ({ workers: [] as MessageHandler[] }))

vi.mock('@/ws/context', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/ws/context')>()
  return {
    ...actual,
    useWebSocket: (subject: string, handler: MessageHandler) => {
      if (subject === 'workers') wsHandlers.workers.push(handler)
      actual.useWebSocket(subject, handler)
    },
  }
})
import type { Farm } from '@/api/types'

class MockWebSocket {
  static readonly OPEN = 1
  static instances: MockWebSocket[] = []
  readyState = 0
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null
  constructor() {
    MockWebSocket.instances.push(this)
  }
  send(): void {}
  close(): void {}
  simulateOpen(): void {
    this.readyState = MockWebSocket.OPEN
    this.onopen?.()
  }
  simulateMessage(data: unknown): void {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(data) }))
  }
}

const fetchMock = vi.fn<typeof fetch>()

beforeEach(() => {
  wsHandlers.workers.length = 0
  MockWebSocket.instances = []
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

  it('picks up an alert raised with no WebSocket event by the slow poll', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      respond([farm()])
      render(<FarmAlertBanner />, { wrapper: Wrapper })
      await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()

      respond([farm({ failure_alert_reason: REASON })])
      await vi.advanceTimersByTimeAsync(300_000)
      expect(await screen.findByRole('alert')).toHaveTextContent(REASON)
    } finally {
      vi.useRealTimers()
    }
  })

  it('refetches the farms when a farm alert push arrives', async () => {
    respond([farm()])
    render(<FarmAlertBanner />, { wrapper: Wrapper })
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()

    respond([farm({ failure_alert_reason: REASON })])
    const handler = wsHandlers.workers.at(-1)
    expect(handler).toBeDefined()
    const payload = { kind: 'farm_alert', farm_id: 'f1', reason: REASON }
    act(() => {
      handler?.(payload, { type: 'push', subject: 'workers', seq: 1, payload })
    })
    expect(await screen.findByRole('alert')).toHaveTextContent(REASON)
  })

  it('does not refetch the farms on a worker status push', async () => {
    respond([farm()])
    render(<FarmAlertBanner />, { wrapper: Wrapper })
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))

    const handler = wsHandlers.workers.at(-1)
    expect(handler).toBeDefined()
    const payload = { kind: 'status', worker_id: 'w1', status: 'online' }
    act(() => {
      handler?.(payload, { type: 'push', subject: 'workers', seq: 1, payload })
    })
    await new Promise((resolve) => setTimeout(resolve, 200))
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  // A farm alert push the server dropped is followed by an overflow.
  it('picks up an alert after an overflow of the workers subject', async () => {
    respond([farm()])
    render(<FarmAlertBanner />, { wrapper: Wrapper })
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()

    respond([farm({ failure_alert_reason: REASON })])
    const ws = MockWebSocket.instances.at(-1)
    expect(ws).toBeDefined()
    act(() => {
      ws?.simulateOpen()
      ws?.simulateMessage({ type: 'overflow', subject: 'workers', seq: 0 })
    })
    expect(await screen.findByRole('alert')).toHaveTextContent(REASON)
  })
})
