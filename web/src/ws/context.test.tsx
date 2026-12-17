// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, renderHook, act } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { useState, type ReactNode } from 'react'
import { queryKeys } from '@/api/queries'
import {
  OVERFLOW_REFRESH_DELAY_MS,
  WebSocketProvider,
  useLabelsLive,
  useMissedPushes,
  useWebSocket,
  useConnectionState,
} from './context'

// ── Mock WebSocket ────────────────────────────────────────────────────────────

class MockWebSocket {
  static instances: MockWebSocket[] = []
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3

  readyState = MockWebSocket.CONNECTING
  url: string
  sentMessages: string[] = []

  onopen: ((event: Event) => void) | null = null
  onclose: ((event: CloseEvent) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null

  constructor(url: string) {
    this.url = url
    MockWebSocket.instances.push(this)
  }

  send(data: string): void {
    this.sentMessages.push(data)
  }

  close(): void {
    this.readyState = MockWebSocket.CLOSED
  }

  simulateOpen(): void {
    this.readyState = MockWebSocket.OPEN
    this.onopen?.(new Event('open'))
  }

  simulateClose(): void {
    this.readyState = MockWebSocket.CLOSED
    this.onclose?.(new CloseEvent('close'))
  }

  simulateMessage(data: unknown): void {
    const raw = typeof data === 'string' ? data : JSON.stringify(data)
    this.onmessage?.(new MessageEvent('message', { data: raw }))
  }
}

function instance(i: number): MockWebSocket {
  const ws = MockWebSocket.instances[i]
  if (!ws) throw new Error(`No MockWebSocket at index ${i}`)
  return ws
}

beforeEach(() => {
  MockWebSocket.instances = []
  vi.stubGlobal('WebSocket', MockWebSocket)
  vi.useFakeTimers()
})

afterEach(() => {
  vi.restoreAllMocks()
  vi.useRealTimers()
})

// ── Test wrappers ─────────────────────────────────────────────────────────────

function makeWrapper(url = 'ws://test') {
  return function Wrapper({ children }: { children: ReactNode }) {
    const [queryClient] = useState(() => new QueryClient())
    return (
      <QueryClientProvider client={queryClient}>
        <WebSocketProvider url={url}>{children}</WebSocketProvider>
      </QueryClientProvider>
    )
  }
}

// ── useConnectionState ────────────────────────────────────────────────────────

describe('useConnectionState', () => {
  it('returns connecting while the socket is being established', () => {
    const { result } = renderHook(() => useConnectionState(), { wrapper: makeWrapper() })
    expect(result.current).toBe('connecting')
  })

  it('returns connected once the socket opens', () => {
    const { result } = renderHook(() => useConnectionState(), { wrapper: makeWrapper() })
    act(() => {
      instance(0).simulateOpen()
    })
    expect(result.current).toBe('connected')
  })

  it('returns reconnecting after the socket closes', () => {
    const { result } = renderHook(() => useConnectionState(), { wrapper: makeWrapper() })
    act(() => {
      instance(0).simulateOpen()
      instance(0).simulateClose()
    })
    expect(result.current).toBe('reconnecting')
  })

  it('throws when used outside WebSocketProvider', () => {
    expect(() => renderHook(() => useConnectionState())).toThrow(
      'WebSocket hooks must be used inside WebSocketProvider',
    )
  })
})

// ── useWebSocket ──────────────────────────────────────────────────────────────

describe('useWebSocket', () => {
  it('subscribes the handler and calls it when a push arrives', async () => {
    const handler = vi.fn()
    renderHook(() => useWebSocket('jobs', handler), { wrapper: makeWrapper() })

    act(() => {
      instance(0).simulateOpen()
      instance(0).simulateMessage({ type: 'push', subject: 'jobs', payload: { id: 'j1' }, seq: 1 })
    })

    expect(handler).toHaveBeenCalledWith({ id: 'j1' }, expect.objectContaining({ subject: 'jobs' }))
  })

  it('unsubscribes when the component unmounts', () => {
    const handler = vi.fn()
    const { unmount } = renderHook(() => useWebSocket('jobs', handler), {
      wrapper: makeWrapper(),
    })

    act(() => {
      instance(0).simulateOpen()
    })

    unmount()

    act(() => {
      instance(0).simulateMessage({ type: 'push', subject: 'jobs', payload: {}, seq: 2 })
    })

    expect(handler).not.toHaveBeenCalled()
  })

  it('uses the latest handler reference without resubscribing', () => {
    let count = 0
    const { rerender } = renderHook(() => useWebSocket('jobs', () => count++), {
      wrapper: makeWrapper(),
    })

    act(() => {
      instance(0).simulateOpen()
    })

    rerender()

    act(() => {
      instance(0).simulateMessage({ type: 'push', subject: 'jobs', payload: {}, seq: 1 })
    })

    // Only one subscribe message should have been sent (no resubscribe on rerender)
    const subs = instance(0).sentMessages.filter(
      (m) => (JSON.parse(m) as { type: string }).type === 'subscribe',
    )
    expect(subs).toHaveLength(1)
    expect(count).toBe(1)
  })

  it('throws when used outside WebSocketProvider', () => {
    expect(() => renderHook(() => useWebSocket('jobs', vi.fn()))).toThrow(
      'WebSocket hooks must be used inside WebSocketProvider',
    )
  })
})

// ── Reconnect refresh ─────────────────────────────────────────────────────────

describe('reconnect refresh', () => {
  function setup() {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    function Wrapper({ children }: { children: ReactNode }) {
      return (
        <QueryClientProvider client={queryClient}>
          <WebSocketProvider url="ws://test">{children}</WebSocketProvider>
        </QueryClientProvider>
      )
    }
    renderHook(() => useConnectionState(), { wrapper: Wrapper })
    return invalidate
  }

  // After a failover the browser reconnects to a different server whose event
  // stream it has never seen, so pushes it missed are never replayed.
  it('invalidates live queries when the socket reconnects', () => {
    const invalidate = setup()
    act(() => {
      instance(0).simulateOpen()
    })
    expect(invalidate).not.toHaveBeenCalled()

    act(() => {
      instance(0).simulateClose()
    })
    act(() => {
      vi.advanceTimersByTime(1_000)
    })
    expect(invalidate).not.toHaveBeenCalled()

    act(() => {
      instance(1).simulateOpen()
    })
    expect(invalidate).toHaveBeenCalledTimes(1)
  })

  it('does not invalidate on the initial connection', () => {
    const invalidate = setup()
    act(() => {
      instance(0).simulateOpen()
    })
    expect(invalidate).not.toHaveBeenCalled()
  })

  it('invalidates once per reconnect, not once per attempt', () => {
    const invalidate = setup()
    act(() => {
      instance(0).simulateOpen()
      instance(0).simulateClose()
    })
    act(() => {
      vi.advanceTimersByTime(1_000)
      instance(1).simulateClose()
    })
    act(() => {
      vi.advanceTimersByTime(2_000)
    })
    act(() => {
      instance(2).simulateOpen()
    })
    expect(invalidate).toHaveBeenCalledTimes(1)
  })
})

describe('overflow refresh', () => {
  function setup() {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    function Wrapper({ children }: { children: ReactNode }) {
      return (
        <QueryClientProvider client={queryClient}>
          <WebSocketProvider url="ws://test">{children}</WebSocketProvider>
        </QueryClientProvider>
      )
    }
    renderHook(() => useConnectionState(), { wrapper: Wrapper })
    act(() => {
      instance(0).simulateOpen()
    })
    return invalidate
  }

  // The server dropped pushes for the subject: refetch what is on screen.
  it('invalidates live queries after an overflow', () => {
    const invalidate = setup()
    act(() => {
      instance(0).simulateMessage({ type: 'overflow', subject: 'workers', seq: 0 })
    })
    act(() => {
      vi.advanceTimersByTime(OVERFLOW_REFRESH_DELAY_MS)
    })
    expect(invalidate).toHaveBeenCalledTimes(1)
  })

  it('invalidates once for a burst of overflows', () => {
    const invalidate = setup()
    act(() => {
      instance(0).simulateMessage({ type: 'overflow', subject: 'workers', seq: 0 })
      instance(0).simulateMessage({ type: 'overflow', subject: 'jobs', seq: 0 })
      instance(0).simulateMessage({ type: 'overflow', subject: 'jobs/j1', seq: 0 })
    })
    expect(invalidate).not.toHaveBeenCalled()
    act(() => {
      vi.advanceTimersByTime(OVERFLOW_REFRESH_DELAY_MS)
    })
    expect(invalidate).toHaveBeenCalledTimes(1)

    act(() => {
      instance(0).simulateMessage({ type: 'overflow', subject: 'workers', seq: 0 })
      vi.advanceTimersByTime(OVERFLOW_REFRESH_DELAY_MS)
    })
    expect(invalidate).toHaveBeenCalledTimes(2)
  })
})

describe('labels push', () => {
  /** Mounts the provider with two `jobs` subscribers, connected, and spies on invalidation. */
  function setup() {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    function Wrapper({ children }: { children: ReactNode }) {
      return (
        <QueryClientProvider client={queryClient}>
          <WebSocketProvider url="ws://test">{children}</WebSocketProvider>
        </QueryClientProvider>
      )
    }
    const handler = vi.fn()
    renderHook(
      () => {
        useWebSocket('jobs', handler)
        useWebSocket('jobs', handler)
        useWebSocket('workers', handler)
      },
      { wrapper: Wrapper },
    )
    act(() => {
      instance(0).simulateOpen()
    })
    const push = (subject: string, payload: unknown) => {
      act(() => {
        instance(0).simulateMessage({ type: 'push', subject, payload, seq: 1 })
      })
    }
    return { invalidate, handler, push }
  }

  const keys = (invalidate: ReturnType<typeof setup>['invalidate']) =>
    invalidate.mock.calls.map((c) => c[0]?.queryKey)

  // The push names no job: re-read the labels and whatever shows them, once,
  // however many views subscribe to `jobs`.
  it('refetches labels, jobs and products once for a labels push on jobs', () => {
    const { invalidate, handler, push } = setup()
    push('jobs', { kind: 'labels' })
    expect(keys(invalidate)).toEqual([
      queryKeys.labels.all,
      queryKeys.jobs.all,
      queryKeys.products.all,
    ])
    // The views' own handlers still receive it, and their guards ignore it.
    expect(handler).toHaveBeenCalledTimes(2)
  })

  it("refetches the label counts when a job's labels change", () => {
    const { invalidate, push } = setup()
    push('jobs', { job_id: 'j1', status: 'running', change: 'labels', updated_at: '' })
    expect(keys(invalidate)).toEqual([queryKeys.labels.all])
  })

  it('ignores other job pushes and pushes on other subjects', () => {
    const { invalidate, push } = setup()
    push('jobs', { job_id: 'j1', status: 'running', updated_at: '' })
    push('jobs', { job_id: 'j1', status: 'running', change: 'note', updated_at: '' })
    push('workers', { kind: 'labels' })
    expect(invalidate).not.toHaveBeenCalled()
  })
})

describe('useMissedPushes', () => {
  function setup(subject = 'tasks/t1/logs') {
    const onMissed = vi.fn()
    renderHook(() => useMissedPushes(subject, onMissed), { wrapper: makeWrapper() })
    act(() => {
      instance(0).simulateOpen()
    })
    return onMissed
  }

  it('calls back on an overflow of its subject only', () => {
    const onMissed = setup()
    act(() => {
      instance(0).simulateMessage({ type: 'overflow', subject: 'jobs', seq: 0 })
    })
    expect(onMissed).not.toHaveBeenCalled()

    act(() => {
      instance(0).simulateMessage({ type: 'overflow', subject: 'tasks/t1/logs', seq: 0 })
    })
    expect(onMissed).toHaveBeenCalledTimes(1)
  })

  it('calls back once the socket reconnects after a drop, not on the first connect', () => {
    const onMissed = setup()
    expect(onMissed).not.toHaveBeenCalled()

    act(() => {
      instance(0).simulateClose()
    })
    act(() => {
      vi.advanceTimersByTime(1_000)
    })
    expect(onMissed).not.toHaveBeenCalled()
    act(() => {
      instance(1).simulateOpen()
    })
    expect(onMissed).toHaveBeenCalledTimes(1)
  })
})

describe('useLabelsLive', () => {
  function sent(kind: string): string[] {
    return instance(0)
      .sentMessages.map((m) => JSON.parse(m) as { type: string; subject: string })
      .filter((m) => m.type === kind)
      .map((m) => m.subject)
  }

  function Live() {
    useLabelsLive()
    return null
  }

  // The labels push arrives on `jobs` only while something subscribes to it.
  it('subscribes to jobs while mounted, so labels pushes reach the provider', () => {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    const tree = (mounted: boolean) => (
      <QueryClientProvider client={queryClient}>
        <WebSocketProvider url="ws://test">{mounted && <Live />}</WebSocketProvider>
      </QueryClientProvider>
    )
    const { rerender } = render(tree(true))
    act(() => {
      instance(0).simulateOpen()
    })
    expect(sent('subscribe')).toEqual(['jobs'])

    act(() => {
      instance(0).simulateMessage({
        type: 'push',
        subject: 'jobs',
        payload: { kind: 'labels' },
        seq: 1,
      })
    })
    expect(invalidate.mock.calls.map((c) => c[0]?.queryKey)).toContainEqual(queryKeys.labels.all)

    rerender(tree(false))
    expect(sent('unsubscribe')).toEqual(['jobs'])
  })
})
