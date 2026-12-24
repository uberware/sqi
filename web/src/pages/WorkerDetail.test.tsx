// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, act, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router'
import { useState } from 'react'
import type { ReactNode } from 'react'
import WorkerDetail from './WorkerDetail'
import { WebSocketProvider } from '@/ws/context'
import type { WorkerDetail as WorkerDetailType, Principal } from '@/api/types'

// ── Auth mock ─────────────────────────────────────────────────────────────────
// WorkerDetail reads useAuth() to gate the Disable/Enable toggle behind
// 'workers.manage'. Mock the auth context directly (as JobList.test.tsx
// does) rather than driving a real AuthProvider through /auth/me, since
// fetchMock in this file is dedicated to the worker detail/mutation
// endpoints under test.

vi.mock('@/auth/context', () => ({
  useAuth: vi.fn(),
}))
import { useAuth } from '@/auth/context'
import { OPERATOR_PERMISSIONS, READ_ONLY_PERMISSIONS } from '@/test/principals'
import { WORKER_EXPR_DEFAULTS } from '@/test/workers'
import { formatInteger } from '@/lib/number'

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

// ── Module mocks (hoisted) ────────────────────────────────────────────────────

vi.mock('@/api/diagnostics', () => ({
  useDiagnosticsLogs: () => ({
    data: {
      records: [
        {
          ts: '2026-06-17T12:00:00Z',
          component: 'worker:worker-aabbccdd',
          level: 'INFO',
          msg: 'worker diag line',
        },
      ],
    },
    isLoading: false,
    isError: false,
  }),
}))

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

const BASE_REGISTERED_AT = '2024-01-01T08:00:00Z'

function makeWorker(overrides: Partial<WorkerDetailType> = {}): WorkerDetailType {
  return {
    id: 'worker-aabbccdd',
    farm_id: 'farm-001',
    queue_ids: [],
    hostname: 'render-node-01',
    status: 'online',
    removable: false,
    power_state: 'awake',
    has_wake_address: false,
    interfaces: [],
    gpu: {},
    ...WORKER_EXPR_DEFAULTS,
    registered_at: BASE_REGISTERED_AT,
    updated_at: '2024-01-01T10:00:00Z',
    current_tasks: [],
    excluded_jobs: [],
    ...overrides,
  }
}

function okJson(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

// ── Test wrapper ──────────────────────────────────────────────────────────────

function makeClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
}

function Wrapper({
  children,
  workerId = 'worker-aabbccdd',
}: {
  children: ReactNode
  workerId?: string
}) {
  const [client] = useState(makeClient)
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[`/workers/${workerId}`]}>
        <WebSocketProvider url="ws://test">
          <Routes>
            <Route path="/workers/:id" element={children} />
          </Routes>
        </WebSocketProvider>
      </MemoryRouter>
    </QueryClientProvider>
  )
}

// ── Tests ─────────────────────────────────────────────────────────────────────

describe('WorkerDetail', () => {
  // ── Metadata header ─────────────────────────────────────────────────

  describe('metadata header', () => {
    it('renders the "Worker Details" title with the hostname beneath it', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ hostname: 'gpu-node-07' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      // Generic page title (PageHeader applies its inverted-case styling treatment).
      await waitFor(() => screen.getByText('wORKER dETAILS'))
      expect(screen.getByText('wORKER dETAILS')).toBeInTheDocument()
      // Hostname renders verbatim in the sans-serif name area below the title.
      expect(screen.getByRole('heading', { level: 2, name: 'gpu-node-07' })).toBeInTheDocument()
    })

    it('renders the worker ID in the metadata card', async () => {
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ id: 'abc12345-1111-2222-3333-444444444444' })),
      )

      render(<WorkerDetail />, {
        wrapper: ({ children }) => (
          <Wrapper workerId="abc12345-1111-2222-3333-444444444444">{children}</Wrapper>
        ),
      })

      await waitFor(() => screen.getByText('abc12345-1111-2222-3333-444444444444'))
      expect(screen.getByText('abc12345-1111-2222-3333-444444444444')).toBeInTheDocument()
    })

    it('renders the compute_location in the metadata card when present', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ compute_location: 'us-east-1' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('us-east-1'))
      expect(screen.getByText('Compute Location')).toBeInTheDocument()
      expect(screen.getByText('us-east-1')).toBeInTheDocument()
    })

    it('renders the worker version in the metadata card when present', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ version: 'v0.1.0' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Version'))
      expect(screen.getByText('Version')).toBeInTheDocument()
      expect(screen.getByText('v0.1.0')).toBeInTheDocument()
    })

    it('omits the version row when the worker reports no version', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ version: '' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Farm'))
      expect(screen.queryByText('Version')).not.toBeInTheDocument()
    })

    it('renders the status badge', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ status: 'online' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Online'))
      expect(screen.getAllByLabelText('Status: Online').length).toBeGreaterThan(0)
    })

    it('renders the registered_at timestamp label', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker()))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Registered'))
      expect(screen.getByText('Registered')).toBeInTheDocument()
    })

    it('renders the last_heartbeat_at timestamp label', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ last_heartbeat_at: '2024-01-01T10:30:00Z' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Last Heartbeat'))
      expect(screen.getByText('Last Heartbeat')).toBeInTheDocument()
    })

    it('renders the Uptime label', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker()))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Uptime'))
      expect(screen.getByText('Uptime')).toBeInTheDocument()
    })

    // Uptime is the current process's, so it counts from started_at, which a
    // restart resets, and never from registered_at, which a restart keeps.
    describe('Uptime value', () => {
      async function uptimeShown(worker: WorkerDetailType): Promise<string | null | undefined> {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        vi.setSystemTime(new Date('2024-01-01T10:30:00Z'))
        fetchMock.mockResolvedValue(okJson(worker))
        render(<WorkerDetail />, { wrapper: Wrapper })
        await waitFor(() => screen.getByText('Uptime'))
        return screen.getByText('Uptime').nextElementSibling?.textContent
      }

      it('counts from started_at, not registered_at', async () => {
        expect(await uptimeShown(makeWorker({ started_at: '2024-01-01T10:00:00Z' }))).toBe('30m')
      })

      it('shows — when the process start is not recorded', async () => {
        expect(await uptimeShown(makeWorker())).toBe('—')
      })

      it('shows — for an offline worker', async () => {
        expect(
          await uptimeShown(makeWorker({ status: 'offline', started_at: '2024-01-01T10:00:00Z' })),
        ).toBe('—')
      })
    })

    describe('Queues value', () => {
      /** The URL a fetch call asked for. */
      function urlOf(input: Parameters<typeof fetch>[0]): string {
        return typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
      }

      /** Answers the queue list with the given queues and anything else with the worker. */
      function routeFetch(worker: WorkerDetailType, queues: { id: string; name: string }[]) {
        fetchMock.mockImplementation((input) => {
          if (urlOf(input).includes('/queues')) {
            return Promise.resolve(
              okJson({
                items: queues.map((q) => ({
                  ...q,
                  farm_id: worker.farm_id,
                  priority: 0,
                  max_concurrent_tasks: 0,
                })),
                total: queues.length,
                limit: 1000,
                offset: 0,
              }),
            )
          }
          return Promise.resolve(okJson(worker))
        })
      }

      /** Renders the page, waits for text to appear, and returns the Queues field's text. */
      async function queuesShownOnceVisible(text: string): Promise<string | null | undefined> {
        render(<WorkerDetail />, { wrapper: Wrapper })
        await screen.findByText(text)
        return screen.getByText('Queues').nextElementSibling?.textContent
      }

      const farmQueues = [
        { id: 'q1', name: 'Comp' },
        { id: 'q2', name: 'Render' },
      ]

      it('says Any queue when the worker lists none', async () => {
        routeFetch(makeWorker({ queue_ids: [] }), farmQueues)
        expect(await queuesShownOnceVisible('Any queue')).toBe('Any queue')
      })

      it('names each listed queue', async () => {
        routeFetch(makeWorker({ queue_ids: ['q1', 'q2'] }), farmQueues)
        expect(await queuesShownOnceVisible('Comp, Render')).toBe('Comp, Render')
      })

      it('shows the raw ID of a queue the farm does not have', async () => {
        routeFetch(makeWorker({ queue_ids: ['q1', 'gone'] }), farmQueues)
        expect(await queuesShownOnceVisible('Comp, gone')).toBe('Comp, gone')
      })

      it('shows raw IDs for a worker with no farm', async () => {
        routeFetch(makeWorker({ farm_id: '', queue_ids: ['q1'] }), farmQueues)
        expect(await queuesShownOnceVisible('q1')).toBe('q1')
        expect(fetchMock.mock.calls.some(([input]) => urlOf(input).includes('/queues'))).toBe(false)
      })
    })

    it('renders the ip_address when present', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ ip_address: '10.0.1.42' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('10.0.1.42'))
      expect(screen.getByText('10.0.1.42')).toBeInTheDocument()
    })

    it('shows a loading state while data is fetching', () => {
      fetchMock.mockReturnValue(new Promise(() => undefined))

      render(<WorkerDetail />, { wrapper: Wrapper })

      expect(screen.getAllByText(/Loading/i).length).toBeGreaterThan(0)
    })

    it('shows an error banner when the fetch fails', async () => {
      fetchMock.mockRejectedValue(new Error('Network error'))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('alert'))
      expect(screen.getByRole('alert')).toBeInTheDocument()
    })
  })

  // ── Capabilities ────────────────────────────────────────────────────

  describe('capabilities section', () => {
    it('renders OS in the system capabilities section', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ os: 'Linux', os_version: '5.15' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('OS'))
      expect(screen.getByText('Linux 5.15')).toBeInTheDocument()
    })

    it('renders CPU count in the system section', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ cpu_count: 32 })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('CPU Cores'))
      expect(screen.getByText('32')).toBeInTheDocument()
    })

    it('renders RAM in GB when >= 1024 MB', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ ram_mb: 65536 })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('64.0 GB'))
      expect(screen.getByText('64.0 GB')).toBeInTheDocument()
    })

    it('renders the scratch volume size', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ scratch_gb: 931 })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Scratch disk'))
      expect(screen.getByText('931 GB')).toBeInTheDocument()
    })

    it('renders RAM in MB when < 1024 MB', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ ram_mb: 512 })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('512.0 MB'))
      expect(screen.getByText('512.0 MB')).toBeInTheDocument()
    })

    it('renders GPU model in the system section', async () => {
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ gpu: { model: 'RTX 4090', vram_mb: 24576 } })),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('RTX 4090'))
      expect(screen.getByText('RTX 4090')).toBeInTheDocument()
    })

    it('renders GPU VRAM in GB', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ gpu: { model: 'A6000', vram_mb: 49152 } })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('48.0 GB'))
      expect(screen.getByText('48.0 GB')).toBeInTheDocument()
    })

    it('renders custom tags in a separate Tags section', async () => {
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ tags: { maya: '2024', nuke: '15', project: 'vfx' } })),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Tags'))
      expect(screen.getByText('maya')).toBeInTheDocument()
      expect(screen.getByText('2024')).toBeInTheDocument()
      expect(screen.getByText('nuke')).toBeInTheDocument()
    })

    it('renders the System section when only GPU VRAM is reported', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ gpu: { vram_mb: 8192 } })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('GPU VRAM'))
      expect(screen.getByText('8.0 GB')).toBeInTheDocument()
    })

    it('shows "No system information or tags reported" when worker has no system or tag info', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ gpu: {} })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('No system information or tags reported.'))
      expect(screen.getByText('No system information or tags reported.')).toBeInTheDocument()
    })

    it('does not render Tags section when worker.tags is absent', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ os: 'Linux', gpu: {} })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('OS'))
      expect(screen.queryByText('Tags')).not.toBeInTheDocument()
    })
  })

  describe('Reserved by running tasks', () => {
    const findReserved = () => screen.findByRole('group', { name: 'Reserved by running tasks' })

    it('shows what is reserved against what the worker has', async () => {
      fetchMock.mockResolvedValue(
        okJson(
          makeWorker({
            cpu_count: 16,
            ram_mb: 65536,
            gpu: { count: 2 },
            reserved: { cpu_count: 12, memory_mb: 50688, gpu_count: 1 },
          }),
        ),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      const group = await findReserved()
      expect(within(group).getByText('12 of 16 cores')).toBeInTheDocument()
      expect(within(group).getByText('49.5 GB of 64.0 GB')).toBeInTheDocument()
      expect(within(group).getByText('1 of 2')).toBeInTheDocument()
    })

    it('leaves out a resource the worker neither reports nor has reserved', async () => {
      fetchMock.mockResolvedValue(
        okJson(
          makeWorker({
            cpu_count: 16,
            reserved: { cpu_count: 0, memory_mb: 0, gpu_count: 0 },
          }),
        ),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      const group = await findReserved()
      expect(within(group).getByText('0 of 16 cores')).toBeInTheDocument()
      expect(within(group).queryByText('Memory')).not.toBeInTheDocument()
      expect(within(group).queryByText('GPUs')).not.toBeInTheDocument()
    })

    it('shows a reservation on a resource the worker no longer reports', async () => {
      fetchMock.mockResolvedValue(
        okJson(
          makeWorker({
            cpu_count: 16,
            reserved: { cpu_count: 1, memory_mb: 512, gpu_count: 1 },
          }),
        ),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      const group = await findReserved()
      expect(within(group).getByText('512.0 MB of 0 B')).toBeInTheDocument()
      expect(within(group).getByText('1 of 0')).toBeInTheDocument()
    })

    it('is absent when the server did not report it', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ cpu_count: 16 })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await screen.findByRole('group', { name: 'EXPR limits' })
      expect(screen.queryByText('Reserved by running tasks')).not.toBeInTheDocument()
    })
  })

  describe('EXPR limits and extensions', () => {
    it("shows the worker's EXPR limits", async () => {
      fetchMock.mockResolvedValue(
        okJson(
          makeWorker({
            expr_limits: {
              operation_limit: 1000000,
              memory_limit: 20000000,
              assignment_positions: 10000,
              assignment_retained_bytes: 1234567,
              let_retained_bytes: 10000000,
            },
            expr_limits_reported: true,
          }),
        ),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      const group = await screen.findByRole('group', { name: 'EXPR limits' })
      // In the runtime's locale, as the page formats them (1,000,000 in en-US).
      expect(within(group).getByText(formatInteger(1000000))).toBeInTheDocument()
      expect(within(group).getByText('20 MB')).toBeInTheDocument()
      expect(within(group).getByText(formatInteger(10000))).toBeInTheDocument()
      expect(within(group).getByText(`${formatInteger(1234567)} bytes`)).toBeInTheDocument()
      expect(within(group).getByText('10 MB')).toBeInTheDocument()
      expect(screen.queryByText(/worker defaults/i)).not.toBeInTheDocument()
      expect(screen.queryByText(/not offered EXPR work/i)).not.toBeInTheDocument()
    })

    it('marks assumed defaults', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ expr_limits_reported: false })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      expect(
        await screen.findByText('Worker defaults: this worker reported none'),
      ).toBeInTheDocument()
    })

    it('shows why EXPR work is withheld', async () => {
      const reason =
        "worker EXPR limits are tighter than this server's: it allows 5000 operations per expression evaluation"
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ expr_limits_reported: true, expr_withheld_reason: reason })),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      const group = await screen.findByRole('group', { name: 'EXPR limits' })
      const note = within(group).getByText(/^EXPR work withheld:/)
      expect(note).toHaveTextContent(`EXPR work withheld: ${reason}`)
      expect(note.textContent).not.toMatch(/^Not offered EXPR work/)
    })

    it('lists advertised extensions', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ extensions: ['SQI_LOG_CHECKS'] })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      const group = await screen.findByRole('group', { name: 'Extensions' })
      expect(within(group).getByText('SQI_LOG_CHECKS')).toBeInTheDocument()
    })

    it('says None when the worker advertised no extensions', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ extensions: [] })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      const group = await screen.findByRole('group', { name: 'Extensions' })
      expect(within(group).getByText('None')).toBeInTheDocument()
    })

    it('shows EXPR limits for a worker with no other capabilities', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ gpu: {} })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      expect(await screen.findByText('No system information or tags reported.')).toBeInTheDocument()
      expect(screen.getByRole('group', { name: 'EXPR limits' })).toBeInTheDocument()
    })
  })

  // ── Assigned tasks ──────────────────────────────────────────────────

  describe('active tasks section', () => {
    it('shows "No active tasks" when current_tasks is empty', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker()))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('No active tasks.'))
      expect(screen.getByText('No active tasks.')).toBeInTheDocument()
    })

    it('renders the current task card when current_tasks is present', async () => {
      const worker = makeWorker({
        current_tasks: [
          {
            id: 'task-11111111',
            job_id: 'job-99999999',
            name: 'render-frame-001',
            status: 'running',
            assigned_at: new Date(Date.now() - 90_000).toISOString(),
          },
        ],
      })
      fetchMock.mockResolvedValue(okJson(worker))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('render-frame-001'))
      expect(screen.getByText('render-frame-001')).toBeInTheDocument()
    })

    it("shows a running task's memory, and no row when the worker reports none", async () => {
      const worker = makeWorker({
        current_tasks: [
          {
            id: 'task-1',
            job_id: 'job-1',
            name: 'measured',
            status: 'running',
            memory_bytes: 1536 * 1024 ** 2,
          },
          { id: 'task-2', job_id: 'job-2', name: 'unmeasured', status: 'running' },
        ],
      })
      fetchMock.mockResolvedValue(okJson(worker))

      render(<WorkerDetail />, { wrapper: Wrapper })

      const [measured, unmeasured] = (await screen.findByRole('list', { name: /active tasks/i }))
        .children as unknown as HTMLElement[]
      expect(measured).toHaveTextContent('Memory1.5 GB')
      expect(unmeasured).not.toHaveTextContent('Memory')
    })

    it('renders one card per task when several are active', async () => {
      const worker = makeWorker({
        current_tasks: [
          { id: 'task-1', job_id: 'job-1', name: 'render-frame-001', status: 'running' },
          { id: 'task-2', job_id: 'job-2', name: 'render-frame-002', status: 'assigned' },
          { id: 'task-3', job_id: 'job-3', name: 'render-frame-003', status: 'running' },
        ],
      })
      fetchMock.mockResolvedValue(okJson(worker))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('render-frame-001'))
      expect(screen.getByText('render-frame-001')).toBeInTheDocument()
      expect(screen.getByText('render-frame-002')).toBeInTheDocument()
      expect(screen.getByText('render-frame-003')).toBeInTheDocument()
      expect(screen.getByRole('list', { name: /active tasks/i }).children).toHaveLength(3)
    })

    it('renders a link to the job detail page for the current task', async () => {
      const worker = makeWorker({
        current_tasks: [
          {
            id: 'task-abc',
            job_id: 'job-xyz12345',
            name: 'some-task',
            status: 'running',
          },
        ],
      })
      fetchMock.mockResolvedValue(okJson(worker))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('link', { name: /job-xyz1/ }))
      const link = screen.getByRole('link', { name: /job-xyz1/ })
      expect(link).toHaveAttribute('href', '/jobs/job-xyz12345')
    })

    it('renders a status badge for the current task', async () => {
      const worker = makeWorker({
        current_tasks: [
          {
            id: 'task-aaa',
            job_id: 'job-bbb',
            name: 'active-task',
            status: 'running',
          },
        ],
      })
      fetchMock.mockResolvedValue(okJson(worker))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('active-task'))
      expect(screen.getAllByLabelText('Status: Running').length).toBeGreaterThan(0)
    })

    it('renders the Start Time label for the current task', async () => {
      const worker = makeWorker({
        current_tasks: [
          {
            id: 'task-t1',
            job_id: 'job-j1',
            name: 'task-name',
            status: 'assigned',
            assigned_at: '2024-01-01T09:00:00Z',
          },
        ],
      })
      fetchMock.mockResolvedValue(okJson(worker))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Start Time'))
      expect(screen.getByText('Start Time')).toBeInTheDocument()
    })

    it('renders the Elapsed label for the current task', async () => {
      const worker = makeWorker({
        current_tasks: [
          {
            id: 'task-t2',
            job_id: 'job-j2',
            name: 'another-task',
            status: 'running',
            assigned_at: new Date(Date.now() - 5000).toISOString(),
          },
        ],
      })
      fetchMock.mockResolvedValue(okJson(worker))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Elapsed'))
      expect(screen.getByText('Elapsed')).toBeInTheDocument()
    })
  })

  // ── Enable / Disable toggle ────────────────────────────────────────

  describe('enable/disable toggle', () => {
    it('shows Disable button for online worker', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ status: 'online', hostname: 'online-node' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Disable worker online-node'))
      expect(screen.getByLabelText('Disable worker online-node')).toBeInTheDocument()
    })

    it('shows no action button for offline worker', async () => {
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ status: 'offline', hostname: 'offline-node' })),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Offline'))
      expect(screen.queryByLabelText('Disable worker offline-node')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Enable worker offline-node')).not.toBeInTheDocument()
    })

    it('shows Enable button for disabled worker', async () => {
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ status: 'disabled', hostname: 'disabled-node' })),
      )

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Enable worker disabled-node'))
      expect(screen.getByLabelText('Enable worker disabled-node')).toBeInTheDocument()
    })

    it('Disable button calls the disable mutation', async () => {
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ id: 'w-111', status: 'online', hostname: 'to-disable' })),
      )

      render(<WorkerDetail />, {
        wrapper: ({ children }) => <Wrapper workerId="w-111">{children}</Wrapper>,
      })

      await waitFor(() => screen.getByLabelText('Disable worker to-disable'))

      fetchMock.mockResolvedValueOnce(okJson({ id: 'w-111', status: 'disabled' }))
      fetchMock.mockResolvedValue(okJson(makeWorker({ id: 'w-111', status: 'disabled' })))

      fireEvent.click(screen.getByLabelText('Disable worker to-disable'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(
          calls.some((u) => typeof u === 'string' && u.includes('/workers/w-111/disable')),
        ).toBe(true)
      })
    })

    it('Enable button calls the enable mutation', async () => {
      fetchMock.mockResolvedValue(
        okJson(makeWorker({ id: 'w-222', status: 'disabled', hostname: 'to-enable' })),
      )

      render(<WorkerDetail />, {
        wrapper: ({ children }) => <Wrapper workerId="w-222">{children}</Wrapper>,
      })

      await waitFor(() => screen.getByLabelText('Enable worker to-enable'))

      fetchMock.mockResolvedValueOnce(okJson({ id: 'w-222', status: 'online' }))
      fetchMock.mockResolvedValue(okJson(makeWorker({ id: 'w-222', status: 'online' })))

      fireEvent.click(screen.getByLabelText('Enable worker to-enable'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(
          calls.some((u) => typeof u === 'string' && u.includes('/workers/w-222/enable')),
        ).toBe(true)
      })
    })

    it('Refresh button triggers a re-fetch', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker()))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('button', { name: 'Refresh worker' }))
      const callsBefore = fetchMock.mock.calls.length

      fireEvent.click(screen.getByRole('button', { name: 'Refresh worker' }))

      await waitFor(() => {
        expect(fetchMock.mock.calls.length).toBeGreaterThan(callsBefore)
      })
    })
  })

  // ── WebSocket in-place updates ────────────────────────────────────────────────

  describe('websocket status updates', () => {
    it('updates the status badge when a WsWorkerEvent arrives for this worker', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ id: 'worker-aabbccdd', status: 'online' })))

      render(<WorkerDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Online'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'workers',
          payload: {
            worker_id: 'worker-aabbccdd',
            status: 'disabled',
          },
          seq: 1,
        })
      })

      await waitFor(() =>
        expect(screen.getAllByLabelText('Status: Disabled').length).toBeGreaterThan(0),
      )
    })

    // A worker coming back online may be a new process, whose started_at the
    // event does not carry, so the page refetches rather than showing the
    // previous process's uptime until the next poll.
    it('refetches when the worker comes back online, so Uptime is the new process', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true })
      vi.setSystemTime(new Date('2024-01-01T10:30:00Z'))
      fetchMock
        .mockResolvedValueOnce(
          okJson(makeWorker({ status: 'offline', started_at: '2024-01-01T08:00:00Z' })),
        )
        .mockResolvedValue(okJson(makeWorker({ started_at: '2024-01-01T10:29:00Z' })))

      render(<WorkerDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Offline'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'workers',
          payload: { worker_id: 'worker-aabbccdd', status: 'online' },
          seq: 1,
        })
      })

      await waitFor(() =>
        expect(screen.getByText('Uptime').nextElementSibling?.textContent).toBe('1m'),
      )
    })

    it('ignores WsWorkerEvents for other workers', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ id: 'worker-aabbccdd', status: 'online' })))

      render(<WorkerDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Online'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'workers',
          payload: {
            worker_id: 'some-other-worker',
            status: 'disabled',
          },
          seq: 1,
        })
      })

      // Our worker's badge should remain Online
      expect(screen.getAllByLabelText('Status: Online').length).toBeGreaterThan(0)
      expect(screen.queryByLabelText('Status: Disabled')).not.toBeInTheDocument()
    })
  })

  // ── Live task polling ──────────────────────────────────────────────────────────

  describe('live task polling', () => {
    it('refetches on an interval so a completed task clears from Active Tasks', async () => {
      const busy = makeWorker({
        current_tasks: [
          {
            id: 'task-live',
            job_id: 'job-live',
            name: 'live-render',
            status: 'running',
            assigned_at: new Date(Date.now() - 5000).toISOString(),
          },
        ],
      })
      fetchMock.mockResolvedValue(okJson(busy))

      render(<WorkerDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('live-render'))

      // The task finishes server-side: subsequent fetches report no current
      // task. A fresh Response per call is required — a Response body can only
      // be read once, and the interval may fire more than once.
      fetchMock.mockImplementation(() => Promise.resolve(okJson(makeWorker())))

      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000)
      })

      await waitFor(() => screen.getByText('No active tasks.'))
      expect(screen.queryByText('live-render')).not.toBeInTheDocument()
    })
  })

  // ── Diagnostics panel ─────────────────────────────────────────────────────────

  it('renders a diagnostics panel for the worker', async () => {
    fetchMock.mockResolvedValue(okJson(makeWorker()))
    render(<WorkerDetail />, { wrapper: Wrapper })
    expect(await screen.findByText('worker diag line')).toBeInTheDocument()
  })

  it('labels the diagnostics section with a section heading like the other sections', async () => {
    fetchMock.mockResolvedValue(okJson(makeWorker()))
    render(<WorkerDetail />, { wrapper: Wrapper })
    await screen.findByText('worker diag line')
    // The "Worker diagnostics" label sits outside the log box as a level-2
    // section heading, matching Capabilities and Active Tasks.
    expect(
      screen.getByRole('heading', { level: 2, name: 'Worker diagnostics' }),
    ).toBeInTheDocument()
  })

  // ── Role gating (workers.manage) ──────────────────────────────────────

  describe('role gating (workers.manage)', () => {
    it('hides the Disable control for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValue(okJson(makeWorker({ status: 'online' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('render-node-01'))
      expect(
        screen.queryByRole('button', { name: /disable worker render-node-01/i }),
      ).not.toBeInTheDocument()
    })

    it('hides the Enable control for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValue(okJson(makeWorker({ status: 'disabled' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('render-node-01'))
      expect(
        screen.queryByRole('button', { name: /enable worker render-node-01/i }),
      ).not.toBeInTheDocument()
    })

    it('shows the Disable control for an operator principal', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      fetchMock.mockResolvedValue(okJson(makeWorker({ status: 'online' })))

      render(<WorkerDetail />, { wrapper: Wrapper })

      expect(
        await screen.findByRole('button', { name: /disable worker render-node-01/i }),
      ).toBeInTheDocument()
    })
  })

  describe('retry failed tasks', () => {
    it('shows the button to operators and opens the dialog', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker()))
      render(<WorkerDetail />, { wrapper: Wrapper })
      const btn = await screen.findByRole('button', {
        name: 'Retry tasks failed on render-node-01',
      })
      fireEvent.click(btn)
      expect(screen.getByRole('dialog', { name: 'Retry failed tasks' })).toBeInTheDocument()
    })

    it('hides the button from read-only principals', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValue(okJson(makeWorker()))
      render(<WorkerDetail />, { wrapper: Wrapper })
      await screen.findByRole('heading', { level: 2, name: 'render-node-01' })
      expect(
        screen.queryByRole('button', { name: /Retry tasks failed on/ }),
      ).not.toBeInTheDocument()
    })
  })

  describe('health, disable reason and exclusions', () => {
    it('warns when the worker reports itself unhealthy', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker({ health_reason: 'scratch disk full' })))
      render(<WorkerDetail />, { wrapper: Wrapper })
      const alert = await screen.findByRole('alert')
      expect(alert).toHaveTextContent('Reports itself unhealthy: scratch disk full')
    })

    it('shows no warning for a healthy worker', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker()))
      render(<WorkerDetail />, { wrapper: Wrapper })
      await screen.findByRole('heading', { level: 2, name: 'render-node-01' })
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    })

    it('reads Auto-disabled with the server reason for a quarantined worker', async () => {
      const reason = 'failed tasks of 3 jobs in 30m'
      fetchMock.mockResolvedValue(
        okJson(
          makeWorker({
            status: 'disabled',
            disabled_auto: true,
            disabled_reason: reason,
            disabled_at: '2026-11-28T10:30:00Z',
          }),
        ),
      )
      render(<WorkerDetail />, { wrapper: Wrapper })
      expect((await screen.findAllByLabelText('Status: Auto-disabled')).length).toBeGreaterThan(0)
      expect(screen.getByRole('alert')).toHaveTextContent(`Auto-disabled: ${reason}`)
    })

    it('shows an operator reason as Disabled', async () => {
      fetchMock.mockResolvedValue(
        okJson(
          makeWorker({
            status: 'disabled',
            disabled_auto: false,
            disabled_reason: 'GPU swap',
          }),
        ),
      )
      render(<WorkerDetail />, { wrapper: Wrapper })
      expect((await screen.findAllByLabelText('Status: Disabled')).length).toBeGreaterThan(0)
      expect(screen.getByRole('alert')).toHaveTextContent('Disabled: GPU swap')
    })

    it('lists the jobs that excluded the worker, excluded or probing', async () => {
      fetchMock.mockResolvedValue(
        okJson(
          makeWorker({
            excluded_jobs: [
              {
                job_id: 'job-1',
                job_name: 'Shot 010',
                failures: 3,
                excluded_until: '2099-01-01T11:00:00Z',
                first_excluded_at: '2026-11-28T09:00:00Z',
                first_failed_at: '2026-11-28T08:50:00Z',
              },
              {
                job_id: 'job-2',
                job_name: 'Shot 020',
                failures: 4,
                excluded_until: '2000-01-01T09:30:00Z',
                first_excluded_at: '2026-11-28T08:00:00Z',
                first_failed_at: '2026-11-28T07:50:00Z',
              },
            ],
          }),
        ),
      )
      render(<WorkerDetail />, { wrapper: Wrapper })
      expect(await screen.findByRole('heading', { name: 'Excluded from' })).toBeInTheDocument()
      const first = screen.getByRole('link', { name: 'Shot 010' })
      expect(first).toHaveAttribute('href', '/jobs/job-1')
      expect(first.closest('li')).toHaveTextContent('3 failures')
      expect(first.closest('li')).toHaveTextContent(/excluded until/)
      const second = screen.getByRole('link', { name: 'Shot 020' })
      expect(second.closest('li')).toHaveTextContent('4 failures')
      expect(second.closest('li')).toHaveTextContent('probing')
    })

    it('omits the Excluded from section when no job excludes the worker', async () => {
      fetchMock.mockResolvedValue(okJson(makeWorker()))
      render(<WorkerDetail />, { wrapper: Wrapper })
      await screen.findByRole('heading', { level: 2, name: 'render-node-01' })
      expect(screen.queryByRole('heading', { name: 'Excluded from' })).not.toBeInTheDocument()
    })

    it('chooses Since its failures began in the retry dialog when jobs excluded the worker', async () => {
      const worker = makeWorker({
        excluded_jobs: [
          {
            job_id: 'job-1',
            job_name: 'Shot 010',
            failures: 3,
            excluded_until: '2026-11-28T11:00:00Z',
            first_excluded_at: '2026-11-28T09:00:00Z',
            first_failed_at: '2026-11-28T08:50:00Z',
          },
        ],
      })
      fetchMock.mockImplementation((input) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
        return Promise.resolve(
          okJson(
            url.includes('/retry-failed-tasks')
              ? { tasks: 2, jobs: 1, resumed_jobs: 0, skipped_jobs: [], failed_jobs: [] }
              : worker,
          ),
        )
      })
      render(<WorkerDetail />, { wrapper: Wrapper })
      fireEvent.click(
        await screen.findByRole('button', { name: 'Retry tasks failed on render-node-01' }),
      )
      expect(screen.getByLabelText('Since its failures began')).toBeChecked()
      expect(await screen.findByText('2 tasks in 1 job')).toBeVisible()
    })
  })
})
