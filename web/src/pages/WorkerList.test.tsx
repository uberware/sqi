// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, act } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router'
import { useState } from 'react'
import type { ReactNode } from 'react'
import WorkerList from './WorkerList'
import { WORKER_LIST_REFETCH_MS } from '@/api/queries'
import { WebSocketProvider } from '@/ws/context'
import type { Worker, ListResponse, Principal } from '@/api/types'

// ── Auth mock ─────────────────────────────────────────────────────────────────
// WorkerList reads useAuth() to gate mutating controls behind
// 'workers.manage'. Mock the auth context directly (as JobList.test.tsx
// does) rather than driving a real AuthProvider through /auth/me, since
// fetchMock in this file is dedicated to the worker list/mutation endpoints
// under test.

vi.mock('@/auth/context', () => ({
  useAuth: vi.fn(),
}))
import { useAuth } from '@/auth/context'
import { OPERATOR_PERMISSIONS, READ_ONLY_PERMISSIONS } from '@/test/principals'
import { WORKER_EXPR_DEFAULTS } from '@/test/workers'

const OPERATOR_PRINCIPAL: Principal = {
  subject: 'u-operator',
  display_name: 'Operator',
  roles: ['operator'],
  kind: 'user',
  permissions: OPERATOR_PERMISSIONS,
}
const READONLY_PRINCIPAL: Principal = {
  subject: 'u-readonly',
  display_name: 'Read Only',
  roles: ['read-only'],
  kind: 'user',
  permissions: READ_ONLY_PERMISSIONS,
}

/** Sets the principal returned by the mocked useAuth() for the next render. */
function setPrincipal(principal: Principal) {
  ;(useAuth as unknown as ReturnType<typeof vi.fn>).mockReturnValue({
    principal,
    status: 'authed',
    refresh: () => {},
  })
}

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

  simulateMessage(data: unknown): void {
    const raw = typeof data === 'string' ? data : JSON.stringify(data)
    this.onmessage?.(new MessageEvent('message', { data: raw }))
  }
}

function wsInstance(i: number): MockWebSocket {
  const ws = MockWebSocket.instances[i]
  if (!ws) throw new Error(`No MockWebSocket at index ${i}`)
  return ws
}

// ── Mocks ─────────────────────────────────────────────────────────────────────

const fetchMock = vi.fn<typeof fetch>()

beforeEach(() => {
  MockWebSocket.instances = []
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
  vi.stubGlobal('WebSocket', MockWebSocket)
  vi.useFakeTimers({ shouldAdvanceTime: true })
  // Default every test to an operator principal so the gated
  // controls render; the read-only gating tests override
  // this via setPrincipal(READONLY_PRINCIPAL).
  setPrincipal(OPERATOR_PRINCIPAL)
})

afterEach(() => {
  vi.restoreAllMocks()
  vi.useRealTimers()
})

// ── Fixtures ──────────────────────────────────────────────────────────────────

function makeWorker(overrides: Partial<Worker> = {}): Worker {
  return {
    id: 'worker-aabbccdd',
    farm_id: 'farm-1',
    queue_ids: [],
    hostname: 'render-node-01',
    status: 'online',
    removable: false,
    power_state: 'awake',
    has_wake_address: false,
    ...WORKER_EXPR_DEFAULTS,
    gpu: {},
    registered_at: '2024-01-01T08:00:00Z',
    updated_at: '2024-01-01T10:00:00Z',
    ...overrides,
  }
}

function makeListResponse<T>(items: T[], total?: number): ListResponse<T> {
  return { items, total: total ?? items.length, limit: 50, offset: 0 }
}

// A canned response is handed to every fetch a test makes (the list, the
// counts, the farm alerts), so its body must be readable more than once.
function okJson(body: unknown): Response {
  const res = new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
  res.json = () => Promise.resolve(JSON.parse(JSON.stringify(body)) as unknown)
  return res
}

// ── Test wrappers ─────────────────────────────────────────────────────────────

function makeClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
}

function Wrapper({ children, route = '/workers' }: { children: ReactNode; route?: string }) {
  const [client] = useState(makeClient)
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[route]}>
        <WebSocketProvider url="ws://test">{children}</WebSocketProvider>
      </MemoryRouter>
    </QueryClientProvider>
  )
}

// The worker list makes 4 fetch calls on mount:
// 1. main list (with active status filter)
// 2. online count  (status=online, limit=1)
// 3. offline count (status=offline, limit=1)
// 4. disabled count (status=disabled, limit=1)
function mockCountCalls(online: number, offline: number, disabled: number, extra = 0): void {
  // count queries can arrive in any order; mock them all as permissive resolvers
  fetchMock.mockImplementation((input) => {
    const url = typeof input === 'string' ? input : (input as Request).url
    if (url.includes('status=online')) {
      return Promise.resolve(okJson(makeListResponse([], online)))
    }
    if (url.includes('status=offline')) {
      return Promise.resolve(okJson(makeListResponse([], offline)))
    }
    if (url.includes('status=disabled')) {
      return Promise.resolve(okJson(makeListResponse([], disabled)))
    }
    // default: main list or fallback
    if (extra > 0) {
      return Promise.resolve(okJson(makeListResponse([], extra)))
    }
    return Promise.resolve(okJson(makeListResponse([])))
  })
}

// ── Tests ─────────────────────────────────────────────────────────────────────

describe('WorkerList', () => {
  describe('rendering a list of workers', () => {
    it('renders worker hostname in the table', async () => {
      const worker = makeWorker({ hostname: 'render-node-99' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('render-node-99'))
      expect(screen.getByText('render-node-99')).toBeInTheDocument()
    })

    it('prefers the worker name over the hostname when set', async () => {
      const worker = makeWorker({ name: 'worker-2', hostname: 'render-node-99' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('worker-2'))
      expect(screen.getByText('worker-2')).toBeInTheDocument()
      expect(screen.queryByText('render-node-99')).not.toBeInTheDocument()
    })

    it('falls back to the hostname when name is empty', async () => {
      const worker = makeWorker({ name: '', hostname: 'render-node-99' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('render-node-99'))
      expect(screen.getByText('render-node-99')).toBeInTheDocument()
    })

    it('renders a truncated worker ID', async () => {
      const worker = makeWorker({ id: 'abcdef1234567890' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('abcdef12'))
      expect(screen.getByText('abcdef12')).toBeInTheDocument()
    })

    it('renders the status badge for an online worker', async () => {
      const worker = makeWorker({ status: 'online' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Online'))
      expect(screen.getAllByLabelText('Status: Online').length).toBeGreaterThan(0)
    })

    it('renders multiple workers', async () => {
      const workers = [
        makeWorker({ id: 'w-1', hostname: 'node-alpha' }),
        makeWorker({ id: 'w-2', hostname: 'node-beta' }),
      ]
      fetchMock.mockResolvedValue(okJson(makeListResponse(workers)))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('node-alpha'))
      expect(screen.getByText('node-beta')).toBeInTheDocument()
    })

    it('shows empty state when no workers are returned', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('No workers found.'))
      expect(screen.getByText('No workers found.')).toBeInTheDocument()
    })

    it('renders OS column when os is present', async () => {
      const worker = makeWorker({ os: 'Linux', os_version: '5.15' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Linux 5.15'))
      expect(screen.getByText('Linux 5.15')).toBeInTheDocument()
    })

    it('renders compute_location column when present', async () => {
      const worker = makeWorker({ compute_location: 'us-west-2' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('us-west-2'))
      expect(screen.getByText('us-west-2')).toBeInTheDocument()
    })

    it('links worker name to detail page', async () => {
      const worker = makeWorker({ id: 'wid-123', hostname: 'my-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('link', { name: 'my-node' }))
      expect(screen.getByRole('link', { name: 'my-node' })).toHaveAttribute(
        'href',
        '/workers/wid-123',
      )
    })
  })

  // ── Status filter counts ────────────────────────────────────────────

  describe('status filter', () => {
    it('renders all four filter pills', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('All'))
      expect(screen.getByText('Online')).toBeInTheDocument()
      expect(screen.getByText('Offline')).toBeInTheDocument()
      expect(screen.getByText('Disabled')).toBeInTheDocument()
    })

    it('shows per-status counts in filter pills', async () => {
      mockCountCalls(5, 2, 1)

      render(<WorkerList />, { wrapper: Wrapper })

      // Wait for counts to load
      await waitFor(() => {
        const ariaLabels = screen.getAllByRole('button').map((b) => b.textContent ?? '')
        // pills contain the label and the count
        expect(ariaLabels.some((t) => t.includes('5'))).toBe(true)
      })
    })

    it('clicking a status filter requests the correct status from the API', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Offline'))
      fireEvent.click(screen.getByText('Offline'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        // The main list query should now include status=offline
        // (count queries also request status=offline but with limit=1)
        expect(calls.some((u) => typeof u === 'string' && u.includes('status=offline'))).toBe(true)
      })
    })

    it('All pill is active by default', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('All'))
      const allBtn = screen.getByRole('button', { name: /^All/ })
      expect(allBtn).toHaveAttribute('aria-pressed', 'true')
    })

    it('clicking a filter pill marks it as active', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Online'))
      fireEvent.click(screen.getByRole('button', { name: /^Online/ }))

      expect(screen.getByRole('button', { name: /^Online/ })).toHaveAttribute(
        'aria-pressed',
        'true',
      )
    })
  })

  // ── Enable/disable per-row buttons ───────────────────────────────────

  describe('per-row enable/disable', () => {
    it('shows Disable button for online workers', async () => {
      const worker = makeWorker({ status: 'online', hostname: 'online-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Disable worker online-node'))
      expect(screen.getByLabelText('Disable worker online-node')).toBeInTheDocument()
    })

    it('shows Enable button for disabled workers', async () => {
      const worker = makeWorker({ status: 'disabled', hostname: 'disabled-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Enable worker disabled-node'))
      expect(screen.getByLabelText('Enable worker disabled-node')).toBeInTheDocument()
    })

    it('shows no action button for offline workers', async () => {
      const worker = makeWorker({ status: 'offline', hostname: 'offline-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('offline-node'))
      expect(screen.queryByLabelText('Disable worker offline-node')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Enable worker offline-node')).not.toBeInTheDocument()
    })

    it('Disable button calls the disable mutation', async () => {
      const worker = makeWorker({ id: 'w-abc', status: 'online', hostname: 'node-to-disable' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Disable worker node-to-disable'))

      // Provide a response for the disable call
      fetchMock.mockResolvedValueOnce(okJson({ id: 'w-abc', status: 'disabled' }))
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      fireEvent.click(screen.getByLabelText('Disable worker node-to-disable'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(
          calls.some((u) => typeof u === 'string' && u.includes('/workers/w-abc/disable')),
        ).toBe(true)
      })
    })

    it('Enable button calls the enable mutation', async () => {
      const worker = makeWorker({ id: 'w-def', status: 'disabled', hostname: 'node-to-enable' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Enable worker node-to-enable'))

      fetchMock.mockResolvedValueOnce(okJson({ id: 'w-def', status: 'online' }))
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      fireEvent.click(screen.getByLabelText('Enable worker node-to-enable'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(
          calls.some((u) => typeof u === 'string' && u.includes('/workers/w-def/enable')),
        ).toBe(true)
      })
    })
  })

  // ── Per-row Remove button ─────────────────────────────────────────────

  describe('per-row remove', () => {
    it('shows Remove for a removable (offline) worker', async () => {
      const worker = makeWorker({ status: 'offline', removable: true, hostname: 'offline-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Remove worker offline-node'))
      expect(screen.getByLabelText('Remove worker offline-node')).toBeInTheDocument()
    })

    it('shows both Enable and Remove for a dead disabled worker', async () => {
      const worker = makeWorker({ status: 'disabled', removable: true, hostname: 'dead-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Remove worker dead-node'))
      expect(screen.getByLabelText('Enable worker dead-node')).toBeInTheDocument()
      expect(screen.getByLabelText('Remove worker dead-node')).toBeInTheDocument()
    })

    it('does not show Remove for an online (non-removable) worker', async () => {
      const worker = makeWorker({ status: 'online', removable: false, hostname: 'online-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('online-node'))
      expect(screen.queryByLabelText('Remove worker online-node')).not.toBeInTheDocument()
    })

    it('Remove button calls DELETE /workers/{id}', async () => {
      const worker = makeWorker({
        id: 'w-rm',
        status: 'offline',
        removable: true,
        hostname: 'rm-node',
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByLabelText('Remove worker rm-node'))

      fetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }))
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      fireEvent.click(screen.getByLabelText('Remove worker rm-node'))

      await waitFor(() => {
        const deleteCall = fetchMock.mock.calls.find(([url, init]) => {
          const u = typeof url === 'string' ? url : (url as Request).url
          return (
            u.includes('/workers/w-rm') && (init as RequestInit | undefined)?.method === 'DELETE'
          )
        })
        expect(deleteCall).toBeTruthy()
      })
    })
  })

  // ── Multi-select bulk actions ─────────────────────────────────────────

  describe('bulk actions', () => {
    function methodOf(call: readonly unknown[]): string | undefined {
      return (call[1] as RequestInit | undefined)?.method
    }

    it('Remove selected deletes only the removable workers in the selection', async () => {
      const online = makeWorker({ id: 'w-on', status: 'online', removable: false, hostname: 'on' })
      const offline = makeWorker({
        id: 'w-off',
        status: 'offline',
        removable: true,
        hostname: 'off',
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([online, offline])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByLabelText('Select all workers'))

      fireEvent.click(screen.getByLabelText('Select all workers'))

      // The Remove-selected button reflects only the 1 removable worker.
      const removeBtn = await screen.findByRole('button', { name: /Remove selected \(1\)/ })

      fetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }))
      fetchMock.mockResolvedValue(okJson(makeListResponse([online])))

      fireEvent.click(removeBtn)

      await waitFor(() => {
        const deletes = fetchMock.mock.calls.filter((c) => {
          const u = typeof c[0] === 'string' ? c[0] : (c[0] as Request).url
          return methodOf(c) === 'DELETE' && u.includes('/workers/')
        })
        // Exactly one DELETE, targeting the offline (removable) worker only.
        expect(deletes).toHaveLength(1)
        const u = typeof deletes[0]?.[0] === 'string' ? (deletes[0][0] as string) : ''
        expect(u).toContain('/workers/w-off')
      })
    })

    it('Disable selected disables only the online workers in the selection', async () => {
      const online = makeWorker({ id: 'w-on', status: 'online', removable: false, hostname: 'on' })
      const offline = makeWorker({
        id: 'w-off',
        status: 'offline',
        removable: true,
        hostname: 'off',
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([online, offline])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByLabelText('Select all workers'))

      fireEvent.click(screen.getByLabelText('Select all workers'))

      const disableBtn = await screen.findByRole('button', { name: /Disable selected \(1\)/ })

      fetchMock.mockResolvedValueOnce(okJson({ id: 'w-on', status: 'disabled' }))
      fetchMock.mockResolvedValue(okJson(makeListResponse([offline])))

      fireEvent.click(disableBtn)

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(
          calls.some((u) => typeof u === 'string' && u.includes('/workers/w-on/disable')),
        ).toBe(true)
        // The offline worker is never disabled.
        expect(
          calls.some((u) => typeof u === 'string' && u.includes('/workers/w-off/disable')),
        ).toBe(false)
      })
    })
  })

  // ── Action failures ───────────────────────────────────────────────────

  describe('action failures', () => {
    function problem(status: number, detail: string): Response {
      return new Response(JSON.stringify({ type: 'about:blank', title: 'Error', status, detail }), {
        status,
        headers: { 'Content-Type': 'application/problem+json' },
      })
    }

    /**
     * Serve the worker list for every GET and answer each mutation from
     * `answer`, so invalidation refetches never consume a mutation's response.
     */
    function serve(workers: Worker[], answer: (url: string) => Response) {
      fetchMock.mockImplementation((input, init) => {
        const url = typeof input === 'string' ? input : (input as Request).url
        if ((init?.method ?? 'GET') === 'GET') {
          return Promise.resolve(okJson(makeListResponse(workers)))
        }
        return Promise.resolve(answer(url))
      })
      render(<WorkerList />, { wrapper: Wrapper })
    }

    const ONLINE = [
      makeWorker({ id: 'w1', status: 'online', hostname: 'node-1' }),
      makeWorker({ id: 'w2', status: 'online', hostname: 'node-2' }),
    ]
    const REMOVABLE = [
      makeWorker({ id: 'w1', status: 'offline', removable: true, hostname: 'node-1' }),
      makeWorker({ id: 'w2', status: 'offline', removable: true, hostname: 'node-2' }),
    ]

    it('reports a remove that fails before a later one succeeds', async () => {
      serve(REMOVABLE, (url) =>
        url.endsWith('/workers/w1')
          ? problem(409, 'worker is online')
          : new Response(null, { status: 204 }),
      )

      fireEvent.click(await screen.findByLabelText('Select all workers'))
      fireEvent.click(await screen.findByRole('button', { name: 'Remove selected (2)' }))

      expect(
        await screen.findByText('Remove failed for 1 of 2 workers: worker is online'),
      ).toBeInTheDocument()
    })

    it('reports a disable that fails before a later one succeeds', async () => {
      serve(ONLINE, (url) =>
        url.includes('/workers/w1/')
          ? problem(500, 'boom')
          : okJson({ id: 'w2', status: 'disabled' }),
      )

      fireEvent.click(await screen.findByLabelText('Select all workers'))
      fireEvent.click(await screen.findByRole('button', { name: 'Disable selected (2)' }))

      expect(await screen.findByText('Disable failed for 1 of 2 workers: boom')).toBeInTheDocument()
    })

    it('reports a single-row failure without a count', async () => {
      serve(ONLINE, () => problem(500, 'boom'))

      fireEvent.click(await screen.findByLabelText('Disable worker node-1'))

      expect(await screen.findByText('Disable failed: boom')).toBeInTheDocument()
    })

    it('leaves a row selected after its own Disable button is used', async () => {
      serve(ONLINE, () => okJson({ id: 'w1', status: 'disabled' }))

      fireEvent.click(await screen.findByLabelText('Select worker node-1'))
      fireEvent.click(screen.getByLabelText('Disable worker node-1'))

      await waitFor(() => {
        expect(fetchMock).toHaveBeenCalledWith(
          expect.stringContaining('/workers/w1/disable'),
          expect.anything(),
        )
      })
      expect(screen.getByLabelText('Select worker node-1')).toBeChecked()
    })
  })

  // ── +N more capability tag overflow ──────────────────────────────────

  describe('capability tag overflow', () => {
    it('renders up to 3 capability tags inline without overflow badge', async () => {
      // OS is its own column and a GPU with no model adds no tag, so the tags are cpu and ram
      const worker = makeWorker({
        hostname: 'tag-node',
        os: 'Linux',
        cpu_count: 8,
        ram_mb: 16384,
        gpu: {},
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('tag-node'))
      // Capability tags: "8 CPU", "16.0 GB RAM" — no overflow badge
      expect(screen.getByText('8 CPU')).toBeInTheDocument()
      expect(screen.getByText('16.0 GB RAM')).toBeInTheDocument()
      expect(screen.queryByTestId('tag-overflow')).not.toBeInTheDocument()
    })

    it('shows +N more badge when there are more than 3 tags', async () => {
      const worker = makeWorker({
        hostname: 'many-tags-node',
        os: 'Linux',
        cpu_count: 16,
        ram_mb: 32768,
        gpu: { model: 'RTX 4090', vram_mb: 24576 },
        tags: { maya: '2024', nuke: '15' },
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByTestId('tag-overflow'))
      const overflowBadge = screen.getByTestId('tag-overflow')
      expect(overflowBadge).toBeInTheDocument()
      // Badge text starts with "+" followed by a number
      expect(overflowBadge.textContent).toMatch(/^\+\d+/)
    })

    it('collapses auto-detected versioned presence tags to the base name', async () => {
      const worker = makeWorker({
        hostname: 'dcc-node',
        os: 'Linux',
        cpu_count: 8,
        ram_mb: 16384,
        tags: {
          nuke: 'true',
          nuke_17_1: 'true',
          maya: 'true',
          maya_2025: 'true',
          // A hand-written tag in the hyphenated form also collapses.
          houdini: 'true',
          'houdini-20.5': 'true',
        },
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      // Base names show (inline or in the overflow tooltip)...
      await waitFor(() => screen.getByText('nuke'))
      expect(screen.getByText('maya')).toBeInTheDocument()
      expect(screen.getByText('houdini')).toBeInTheDocument()
      // ...and the raw "=true" / versioned forms are gone.
      expect(screen.queryByText('nuke=true')).not.toBeInTheDocument()
      expect(screen.queryByText('nuke_17_1=true')).not.toBeInTheDocument()
      expect(screen.queryByText('maya_2025=true')).not.toBeInTheDocument()
      expect(screen.queryByText('houdini-20.5=true')).not.toBeInTheDocument()
      expect(screen.queryByText(/17|2025|20\.5/)).not.toBeInTheDocument()
    })

    it('keeps a license-class tag visible instead of collapsing it', async () => {
      const worker = makeWorker({
        hostname: 'nc-node',
        os: 'Windows',
        cpu_count: 8,
        ram_mb: 16384,
        tags: { nuke: 'true', nuke_license: 'noncommercial' },
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('nuke'))
      expect(screen.getByText('nuke_license=noncommercial')).toBeInTheDocument()
    })

    it('shows a cleared tag with its empty value instead of as present', async () => {
      const worker = makeWorker({
        hostname: 'cleared-node',
        os: 'Linux',
        cpu_count: 8,
        ram_mb: 16384,
        tags: { maya: '' },
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('maya='))
      expect(screen.queryByText('maya')).not.toBeInTheDocument()
    })

    it('keeps value-bearing (non-presence) tags verbatim', async () => {
      const worker = makeWorker({
        hostname: 'proj-node',
        os: 'Linux',
        cpu_count: 8,
        ram_mb: 16384,
        tags: { project: 'vfx' },
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('project=vfx'))
      expect(screen.getByText('project=vfx')).toBeInTheDocument()
    })

    it('+N more badge aria-label lists the overflow tags', async () => {
      const worker = makeWorker({
        hostname: 'overflow-node',
        os: 'Windows',
        cpu_count: 32,
        ram_mb: 65536,
        gpu: { model: 'A6000' },
        tags: { katana: '7', houdini: '20' },
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByTestId('tag-overflow'))
      const badge = screen.getByTestId('tag-overflow')
      // aria-label should contain the names of the extra tags
      const ariaLabel = badge.getAttribute('aria-label') ?? ''
      expect(ariaLabel).toContain('more tags')
      // The overflow items (those after the first 3) should be in the label
      expect(ariaLabel.length).toBeGreaterThan(10)
    })

    it('shows exactly 3 inline tags and the rest as overflow', async () => {
      // capability tags: cpu, ram, gpu-model, custom tag → 4 total → 3 inline + 1 overflow
      const worker = makeWorker({
        hostname: 'five-tags-node',
        os: 'macOS',
        cpu_count: 12,
        ram_mb: 49152,
        gpu: { model: 'M2 Pro' },
        tags: { project: 'vfx' },
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByTestId('tag-overflow'))
      const badge = screen.getByTestId('tag-overflow')
      expect(badge.textContent).toMatch(/^\+1/)
    })

    it('shows no overflow badge when worker has no capabilities', async () => {
      const worker = makeWorker({
        hostname: 'bare-node',
        gpu: {},
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('bare-node'))
      expect(screen.queryByTestId('tag-overflow')).not.toBeInTheDocument()
    })
  })

  // ── WebSocket worker updates ────────────────────────────────────────

  describe('websocket worker updates', () => {
    it('updates the status badge when a WsWorkerEvent arrives for a visible worker', async () => {
      const worker = makeWorker({ id: 'ws-worker-1', status: 'online', hostname: 'ws-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Online'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'workers',
          payload: {
            worker_id: 'ws-worker-1',
            status: 'offline',
          },
          seq: 1,
        })
      })

      await waitFor(() =>
        expect(screen.getAllByLabelText('Status: Offline').length).toBeGreaterThan(0),
      )
    })

    it('ignores WsWorkerEvents for workers not in the current list', async () => {
      const worker = makeWorker({ id: 'visible-worker', status: 'online', hostname: 'vis-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('vis-node'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'workers',
          payload: {
            worker_id: 'not-in-list',
            status: 'disabled',
          },
          seq: 1,
        })
      })

      // Visible worker badge should remain Online
      expect(screen.getAllByLabelText('Status: Online').length).toBeGreaterThan(0)
    })

    it('drops a worker row when a removed event arrives', async () => {
      const a = makeWorker({ id: 'w-keep', status: 'online', hostname: 'keep-node' })
      const b = makeWorker({
        id: 'w-gone',
        status: 'offline',
        removable: true,
        hostname: 'gone-node',
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([a, b])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('gone-node'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'workers',
          payload: { worker_id: 'w-gone', status: 'removed' },
          seq: 1,
        })
      })

      await waitFor(() => expect(screen.queryByText('gone-node')).not.toBeInTheDocument())
      expect(screen.getByText('keep-node')).toBeInTheDocument()
    })

    it('refetches the list when an event arrives for a worker not yet shown', async () => {
      const existing = makeWorker({ id: 'w-old', status: 'online', hostname: 'old-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([existing])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('old-node'))

      // A new worker (re)registers: its event isn't in the list yet, so the list
      // must refetch rather than wait for the poll.
      const fresh = makeWorker({ id: 'w-new', status: 'online', hostname: 'new-node' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([existing, fresh])))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'workers',
          payload: { worker_id: 'w-new', status: 'online', hostname: 'new-node' },
          seq: 1,
        })
      })

      await waitFor(() => expect(screen.getByText('new-node')).toBeInTheDocument())
    })
  })

  // ── Manual refresh ────────────────────────────────────────────────────────────

  describe('manual refresh', () => {
    it('renders a Refresh button', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('button', { name: 'Refresh workers' }))
      expect(screen.getByRole('button', { name: 'Refresh workers' })).toBeInTheDocument()
    })

    it('clicking Refresh triggers a re-fetch', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('button', { name: 'Refresh workers' }))

      const callsBefore = fetchMock.mock.calls.length
      fireEvent.click(screen.getByRole('button', { name: 'Refresh workers' }))

      await waitFor(() => {
        expect(fetchMock.mock.calls.length).toBeGreaterThan(callsBefore)
      })
    })
  })

  // ── Background polling ──────────────────────────────────────────────────────
  // Heartbeat freshness depends on polling: the `workers` WS subject only carries
  // online/offline transitions, so an idle online worker emits no events. Without
  // a refetch interval the list (and its "Last Heartbeat" column) goes stale.

  describe('background polling', () => {
    it('refetches the worker list on an interval while no events arrive', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([makeWorker()])))

      render(<WorkerList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('render-node-01'))

      // Count only main-list fetches (limit=50); the count queries use limit=1.
      const mainListCalls = () =>
        (fetchMock.mock.calls.flat() as string[]).filter(
          (u) => typeof u === 'string' && u.includes('/workers?') && !u.includes('limit=1'),
        ).length

      const before = mainListCalls()
      await act(async () => {
        await vi.advanceTimersByTimeAsync(WORKER_LIST_REFETCH_MS + 100)
      })

      await waitFor(() => expect(mainListCalls()).toBeGreaterThan(before))
    })
  })

  // ── Search + URL-backed status ──────────────────────────────────────────────

  describe('search and URL-backed status', () => {
    it('sends search param after debounce', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Search workers'))
      fireEvent.change(screen.getByLabelText('Search workers'), { target: { value: 'render01' } })
      act(() => vi.advanceTimersByTime(300))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(calls.some((u) => typeof u === 'string' && u.includes('search=render01'))).toBe(true)
      })
    })

    it('status filter pill updates the URL (status appears in API calls)', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Offline'))
      fireEvent.click(screen.getByRole('button', { name: /^Offline/ }))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        // The main list query should now include status=offline (without limit=1)
        expect(
          calls.some(
            (u) => typeof u === 'string' && u.includes('status=offline') && !u.includes('limit=1'),
          ),
        ).toBe(true)
      })
    })
  })

  // ── Role gating (workers.manage) ──────────────────────────────────────

  describe('role gating (workers.manage)', () => {
    it('hides Disable/Enable/Remove controls for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      const workers = [
        makeWorker({ id: 'w-on', status: 'online', hostname: 'on-node' }),
        makeWorker({ id: 'w-off', status: 'disabled', removable: true, hostname: 'off-node' }),
      ]
      fetchMock.mockResolvedValue(okJson(makeListResponse(workers)))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('on-node'))
      expect(screen.queryByLabelText('Disable worker on-node')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Enable worker off-node')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Remove worker off-node')).not.toBeInTheDocument()
    })

    it('shows Disable/Enable/Remove controls for an operator principal', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      const workers = [
        makeWorker({ id: 'w-on', status: 'online', hostname: 'on-node' }),
        makeWorker({ id: 'w-off', status: 'disabled', removable: true, hostname: 'off-node' }),
      ]
      fetchMock.mockResolvedValue(okJson(makeListResponse(workers)))

      render(<WorkerList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('on-node'))
      expect(await screen.findByLabelText('Disable worker on-node')).toBeInTheDocument()
      expect(screen.getByLabelText('Enable worker off-node')).toBeInTheDocument()
      expect(screen.getByLabelText('Remove worker off-node')).toBeInTheDocument()
    })
  })

  describe('health, auto-disable and the farm failure alert', () => {
    it('marks a worker that reports itself unhealthy', async () => {
      const worker = makeWorker({ health_reason: 'scratch disk full' })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))
      render(<WorkerList />, { wrapper: Wrapper })
      const marker = await screen.findByText(': scratch disk full')
      expect(marker).toBeInTheDocument()
    })

    it('does not mark a healthy worker', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([makeWorker()])))
      render(<WorkerList />, { wrapper: Wrapper })
      await screen.findByText('render-node-01')
      expect(screen.queryByText('Unhealthy')).not.toBeInTheDocument()
    })

    it('reads Auto-disabled for a quarantined worker', async () => {
      const worker = makeWorker({ status: 'disabled', disabled_auto: true })
      fetchMock.mockResolvedValue(okJson(makeListResponse([worker])))
      render(<WorkerList />, { wrapper: Wrapper })
      expect(await screen.findAllByLabelText('Status: Auto-disabled')).not.toHaveLength(0)
    })

    it('shows the farm failure alert and drops it when no farm has one', async () => {
      const reason = 'farm-wide failures: 4 workers would be disabled (cap 2): a, b, c, d'
      fetchMock.mockImplementation((input) => {
        const url = typeof input === 'string' ? input : (input as Request).url
        if (url.includes('/farms')) {
          return Promise.resolve(
            okJson([
              {
                id: 'farm-1',
                name: 'Main',
                max_concurrent_tasks: 10,
                created_at: '2026-01-01T00:00:00Z',
                updated_at: '2026-01-01T00:00:00Z',
                failure_alert_reason: reason,
              },
            ]),
          )
        }
        return Promise.resolve(okJson(makeListResponse([makeWorker()])))
      })
      render(<WorkerList />, { wrapper: Wrapper })
      expect(await screen.findByRole('alert')).toHaveTextContent(reason)
    })

    it('shows no alert when no farm has one', async () => {
      fetchMock.mockImplementation((input) => {
        const url = typeof input === 'string' ? input : (input as Request).url
        if (url.includes('/farms')) return Promise.resolve(okJson([]))
        return Promise.resolve(okJson(makeListResponse([makeWorker()])))
      })
      render(<WorkerList />, { wrapper: Wrapper })
      await screen.findByText('render-node-01')
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    })
  })
})
