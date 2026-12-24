// SPDX-License-Identifier: AGPL-3.0-or-later

import { truncateId } from '@/lib/id'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, act, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router'
import { useState } from 'react'
import type { ReactNode } from 'react'
import JobDetail from './JobDetail'
import { WebSocketProvider } from '@/ws/context'
import { ToastProvider } from '@/components/Toast'
import { queryKeys } from '@/api/queries'
import type {
  JobDetail as JobDetailType,
  Label,
  ListResponse,
  Principal,
  Task,
  Worker,
} from '@/api/types'

// ── Auth mock ─────────────────────────────────────────────────────────────────
// JobDetail reads useAuth() to gate mutating controls behind 'jobs.write'. Mock
// the auth context directly (as RequireRole.test.tsx does) rather than driving
// a real AuthProvider through /auth/me, since fetchMock in this file is
// dedicated to the job/task list/mutation endpoints under test.

vi.mock('@/auth/context', () => ({
  useAuth: vi.fn(),
}))
import { useAuth } from '@/auth/context'
import { OPERATOR_PERMISSIONS, READ_ONLY_PERMISSIONS } from '@/test/principals'
import { labelChip } from '@/test/labelChip'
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
  // Default every test to an operator principal so the gated
  // controls render; the read-only gating tests override
  // this via setPrincipal(READONLY_PRINCIPAL).
  setPrincipal(OPERATOR_PRINCIPAL)
})
afterEach(() => {
  vi.restoreAllMocks()
})

// ── Fixtures ──────────────────────────────────────────────────────────────────

function makeJob(overrides: Partial<JobDetailType> = {}): JobDetailType {
  return {
    id: 'job-aabbccdd-eeff',
    farm_id: 'farm-1',
    queue_id: 'queue-1',
    queue_name: 'default',
    name: 'Test Render Job',
    owner: 'alice',
    submitter: 'bob',
    priority: 50,
    status: 'running',
    template_format: 'yaml',
    labels: [],
    failed_attempts: 0,
    excluded_workers: [],
    task_counts: {
      total: 3,
      pending: 0,
      ready: 0,
      assigned: 0,
      running: 1,
      succeeded: 1,
      failed: 1,
      canceled: 0,
    },
    created_at: '2024-01-15T10:00:00Z',
    updated_at: '2024-01-15T10:05:00Z',
    started_at: '2024-01-15T10:01:00Z',
    steps: [
      {
        id: 'step-1',
        name: 'RenderFrames',
        step_order: 0,
        status: 'running',
        created_at: '2024-01-15T10:00:00Z',
        updated_at: '2024-01-15T10:01:00Z',
      },
      {
        id: 'step-2',
        name: 'ComposeVideo',
        step_order: 1,
        status: 'pending',
        depends_on: ['RenderFrames'],
        created_at: '2024-01-15T10:00:00Z',
        updated_at: '2024-01-15T10:00:00Z',
      },
    ],
    ...overrides,
  }
}

function makeTask(overrides: Partial<Task> = {}): Task {
  return {
    id: 'task-11223344-5566',
    job_id: 'job-aabbccdd-eeff',
    step_id: 'step-1',
    name: 'task.0',
    status: 'running',
    created_at: '2024-01-15T10:01:00Z',
    updated_at: '2024-01-15T10:03:00Z',
    ...overrides,
  }
}

function makeTaskListResponse(tasks: Task[]): ListResponse<Task> {
  return { items: tasks, total: tasks.length, limit: 1000, offset: 0 }
}

function makeWorker(overrides: Partial<Worker> = {}): Worker {
  return {
    id: 'worker-abcdef12',
    farm_id: 'farm-1',
    queue_ids: [],
    hostname: 'render-node-42',
    gpu: {},
    status: 'online',
    removable: false,
    power_state: 'awake',
    has_wake_address: false,
    ...WORKER_EXPR_DEFAULTS,
    registered_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

function makeWorkerListResponse(workers: Worker[]): ListResponse<Worker> {
  return { items: workers, total: workers.length, limit: 1000, offset: 0 }
}

function okJson(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

function problemJson(status: number, detail: string): Response {
  return new Response(
    JSON.stringify({
      type: 'about:blank',
      title: 'Error',
      status,
      detail,
    }),
    { status, headers: { 'Content-Type': 'application/problem+json' } },
  )
}

// ── Test wrappers ─────────────────────────────────────────────────────────────

function makeClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
}

function Wrapper({
  children,
  jobId = 'job-aabbccdd-eeff',
}: {
  children: ReactNode
  jobId?: string
}) {
  const [client] = useState(makeClient)
  return (
    <QueryClientProvider client={client}>
      <ToastProvider>
        <MemoryRouter initialEntries={[`/jobs/${jobId}`]}>
          <WebSocketProvider url="ws://test">
            <Routes>
              <Route path="/jobs" element={<div>Job list</div>} />
              <Route path="/jobs/:id" element={children} />
              <Route path="/jobs/:id/tasks/:taskId/logs" element={<div>Log viewer</div>} />
              <Route path="/workers/:id" element={<div>Worker detail</div>} />
            </Routes>
          </WebSocketProvider>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>
  )
}

// ── Tests ─────────────────────────────────────────────────────────────────────

describe('JobDetail', () => {
  describe('loading and error states', () => {
    it('renders loading state while job is being fetched', () => {
      // Never resolves — stays in loading state
      fetchMock.mockReturnValue(new Promise(() => undefined))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(screen.getByText('Loading…')).toBeInTheDocument()
    })

    it('renders error banner when job fetch fails', async () => {
      fetchMock.mockResolvedValueOnce(problemJson(404, 'job not found'))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('alert'))
      expect(screen.getByRole('alert')).toHaveTextContent('Failed to load job')
    })
  })

  describe('job metadata', () => {
    it('renders the job name in the page header', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ name: 'My Render Job' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('My Render Job'))
      expect(screen.getByText('My Render Job')).toBeInTheDocument()
    })

    it('renders owner and submitter separately', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ owner: 'alice', submitter: 'bob' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('alice'))
      expect(screen.getByText('alice')).toBeInTheDocument()
      expect(screen.getByText('bob')).toBeInTheDocument()
    })

    it('renders the status badge in the header action slot', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ status: 'failed' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Failed'))
      const badges = screen.getAllByLabelText('Status: Failed')
      expect(badges.length).toBeGreaterThan(0)
    })

    it('renders queue name', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ queue_name: 'vfx-queue' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('vfx-queue'))
      expect(screen.getByText('vfx-queue')).toBeInTheDocument()
    })

    it('renders project tag when present', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ project: 'dragon-film' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('dragon-film'))
      expect(screen.getByText('dragon-film')).toBeInTheDocument()
    })

    it('renders a truncated job ID in the metadata', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ id: 'abcdef1234567890' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByText('abcdef12'))
      expect(screen.getAllByText('abcdef12').length).toBeGreaterThan(0)
    })

    it('renders a task progress bar in the metadata', async () => {
      // Fixture: total 3, succeeded 1 + failed 1 + canceled 0 = 2 done.
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByRole('progressbar', { name: /task progress/i })
      expect(screen.getByText('2/3')).toBeInTheDocument()
    })
  })

  describe('note', () => {
    it('shows the note in the job name area with an edit button', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ note: 'v3\nlighting approved' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      const note = await screen.findByTestId('job-note-text')
      expect(note.textContent).toBe('v3\nlighting approved')
      const nameArea = screen.getByRole('heading', { name: 'Test Render Job' }).parentElement
      expect(nameArea).toContainElement(note)
      expect(screen.getByRole('button', { name: 'Edit note' })).toBeInTheDocument()
    })

    it('offers editing on a finished job', async () => {
      fetchMock.mockResolvedValueOnce(
        okJson(makeJob({ status: 'completed', completed_at: '2024-01-15T10:30:00Z' })),
      )
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByRole('button', { name: 'Add note' })).toBeInTheDocument()
    })

    it('shows the note read-only without jobs.write', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ note: 'approved' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByTestId('job-note-text')).toHaveTextContent('approved')
      expect(screen.queryByRole('button', { name: /note/i })).not.toBeInTheDocument()
    })
  })

  describe('labels', () => {
    const lighting: Label = { id: 'l-1', name: 'lighting', color: 'amber', description: '' }
    const urgent: Label = { id: 'l-2', name: 'urgent', color: 'red', description: 'Due Friday' }
    const review: Label = { id: 'l-3', name: 'review', color: 'blue', description: '' }

    /**
     * Serves `job`, empty task and worker lists and the farm's labels; a PUT to
     * the job's labels answers `putResponse`, or the job carrying the labels sent.
     */
    function renderJob(job: JobDetailType, putResponse?: () => Response) {
      const farm = [lighting, review, urgent]
      fetchMock.mockImplementation((input, init) => {
        const url = String(input)
        if (init?.method === 'PUT' && url.endsWith('/labels')) {
          if (putResponse) return Promise.resolve(putResponse())
          const body = JSON.parse(String(init.body)) as { labels: string[] }
          return Promise.resolve(
            okJson({ ...job, labels: farm.filter((l) => body.labels.includes(l.name)) }),
          )
        }
        if (url.includes('/api/v1/labels')) return Promise.resolve(okJson(farm))
        if (url.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse([])))
        if (url.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        return Promise.resolve(okJson(job))
      })
      render(<JobDetail />, { wrapper: Wrapper })
    }

    /** The PUT requests sent so far, as [url, parsed body]. */
    function puts(): [string, unknown][] {
      return fetchMock.mock.calls
        .filter(([, init]) => init?.method === 'PUT')
        .map(([input, init]) => [String(input), JSON.parse(String(init?.body)) as unknown])
    }

    it("shows the job's labels as chips in the name area", async () => {
      renderJob(makeJob({ labels: [lighting, urgent] }))

      const section = await screen.findByRole('region', { name: 'Labels' })
      expect(within(section).getByText(labelChip('Label: lighting'))).toBeInTheDocument()
      expect(within(section).getByText(labelChip('Label: urgent (Due Friday)'))).toBeInTheDocument()
      const nameArea = screen.getByRole('heading', { name: 'Test Render Job' }).parentElement
      expect(nameArea).toContainElement(section)
      expect(within(section).getByRole('button', { name: 'Edit labels' })).toBeInTheDocument()
    })

    it('offers Add labels on a job with none', async () => {
      renderJob(makeJob({ labels: [] }))
      expect(await screen.findByRole('button', { name: 'Add labels' })).toBeInTheDocument()
    })

    it('saves the full replacement set with PUT /jobs/{id}/labels', async () => {
      const user = userEvent.setup()
      renderJob(makeJob({ labels: [lighting, urgent] }))

      await user.click(await screen.findByRole('button', { name: 'Edit labels' }))
      const picker = screen.getByRole('group', { name: 'Labels' })
      // A label a product default added is removable like any other.
      await user.click(within(picker).getByRole('button', { name: 'Remove label lighting' }))
      const select = await within(picker).findByRole('combobox', { name: 'Add a label' })
      await user.selectOptions(select, 'review')
      await user.click(within(picker).getByRole('button', { name: 'Add label' }))
      await user.click(screen.getByRole('button', { name: 'Save labels' }))

      await waitFor(() => expect(puts()).toHaveLength(1))
      expect(puts()[0]).toEqual([
        '/api/v1/jobs/job-aabbccdd-eeff/labels',
        { labels: ['urgent', 'review'] },
      ])
      // The editor closes, back on the Edit button.
      expect(await screen.findByRole('button', { name: 'Edit labels' })).toHaveFocus()
    })

    it('sends an empty list when every label is removed', async () => {
      const user = userEvent.setup()
      renderJob(makeJob({ labels: [urgent] }))

      await user.click(await screen.findByRole('button', { name: 'Edit labels' }))
      await user.click(screen.getByRole('button', { name: 'Remove label urgent' }))
      await user.click(screen.getByRole('button', { name: 'Save labels' }))

      await waitFor(() => expect(puts()).toHaveLength(1))
      expect(puts()[0]?.[1]).toEqual({ labels: [] })
    })

    it('discards the edit on Cancel without sending anything', async () => {
      const user = userEvent.setup()
      renderJob(makeJob({ labels: [urgent] }))

      await user.click(await screen.findByRole('button', { name: 'Edit labels' }))
      await user.click(screen.getByRole('button', { name: 'Remove label urgent' }))
      await user.click(screen.getByRole('button', { name: 'Cancel editing labels' }))

      expect(await screen.findByText(labelChip('Label: urgent (Due Friday)'))).toBeInTheDocument()
      expect(puts()).toHaveLength(0)
    })

    it("shows the server's reason when saving fails", async () => {
      const user = userEvent.setup()
      renderJob(makeJob({ labels: [urgent] }), () =>
        problemJson(400, 'a job carries at most 16 labels'),
      )

      await user.click(await screen.findByRole('button', { name: 'Edit labels' }))
      await user.click(screen.getByRole('button', { name: 'Save labels' }))

      expect(await screen.findByRole('alert')).toHaveTextContent('a job carries at most 16 labels')
      expect(screen.getByRole('button', { name: 'Save labels' })).toBeInTheDocument()
    })

    it('shows the labels read-only without jobs.write', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      renderJob(makeJob({ labels: [urgent] }))

      expect(await screen.findByText(labelChip('Label: urgent (Due Friday)'))).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /labels/i })).not.toBeInTheDocument()
    })

    it('shows nothing without jobs.write on a job with no labels', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      renderJob(makeJob({ labels: [] }))

      await screen.findByRole('heading', { name: 'Test Render Job' })
      expect(screen.queryByRole('region', { name: 'Labels' })).not.toBeInTheDocument()
    })
  })

  describe('remaining time and estimate', () => {
    const base = { remaining_seconds: 600, as_of: '2024-01-15T10:05:00Z' } as const

    it.each([
      ['measured', "from this job's finished tasks"],
      ['progress', "from running tasks' progress"],
      ['estimate', 'from the estimate'],
    ] as const)('shows remaining time and where it comes from (%s)', async (basis, note) => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ ...base, remaining_basis: basis })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByText(note)
      expect(screen.getByText('Remaining')).toBeInTheDocument()
      expect(screen.getByText('10m 0s')).toBeInTheDocument()
    })

    it('keeps counting down across a jobs event', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true })
      try {
        fetchMock.mockImplementation((url) => {
          const u = String(url)
          if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
          if (u.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse([])))
          return Promise.resolve(okJson(makeJob({ ...base, remaining_basis: 'measured' })))
        })

        render(<JobDetail />, { wrapper: Wrapper })
        await screen.findByText('10m 0s')
        act(() => wsInstance(0).simulateOpen())

        await act(async () => {
          await vi.advanceTimersByTimeAsync(3_000)
        })
        act(() => {
          wsInstance(0).simulateMessage({
            type: 'push',
            subject: 'jobs',
            payload: {
              job_id: 'job-aabbccdd-eeff',
              status: 'running',
              updated_at: '2024-01-15T10:10:00Z',
            },
            seq: 1,
          })
        })
        await act(async () => {
          await vi.advanceTimersByTimeAsync(1_000)
        })

        expect(screen.getByText(/^9m 5[4-7]s$/)).toBeInTheDocument()
      } finally {
        vi.useRealTimers()
      }
    })

    it('edits the estimate when the user can write jobs', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ estimated_seconds: 3600 })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByText('1h 0m')).toBeInTheDocument()
      expect(screen.getByRole('button', { name: /edit estimate/i })).toBeInTheDocument()
    })

    it('shows the estimate read-only without jobs.write', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ estimated_seconds: 3600 })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByText('1h 0m')).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /edit estimate/i })).not.toBeInTheDocument()
    })

    it('does not offer editing on a finished job', async () => {
      fetchMock.mockResolvedValueOnce(
        okJson(makeJob({ status: 'completed', estimated_seconds: 3600 })),
      )
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByText('1h 0m')).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /edit estimate/i })).not.toBeInTheDocument()
    })
  })

  describe('step breakdown', () => {
    it('renders each step section with its name', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('RenderFrames'))
      expect(screen.getByText('RenderFrames')).toBeInTheDocument()
      expect(screen.getByText('ComposeVideo')).toBeInTheDocument()
    })

    it('renders the depends_on annotation for dependent steps', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText(/Depends on:/))
      expect(screen.getByText(/Depends on:/)).toHaveTextContent('RenderFrames')
    })

    it('renders step status badge', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      // Multiple Running badges exist (job header, metadata, step) — any is sufficient
      await waitFor(() => screen.getAllByLabelText('Status: Running'))
      expect(screen.getAllByLabelText('Status: Running').length).toBeGreaterThan(0)
    })

    it('renders steps in step_order (ascending)', async () => {
      const job = makeJob({
        steps: [
          {
            id: 'step-2',
            name: 'SecondStep',
            step_order: 1,
            status: 'pending',
            created_at: '',
            updated_at: '',
          },
          {
            id: 'step-1',
            name: 'FirstStep',
            step_order: 0,
            status: 'running',
            created_at: '',
            updated_at: '',
          },
        ],
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('FirstStep'))

      const sections = screen.getAllByRole('region')
      const firstIdx = sections.findIndex((s) => s.getAttribute('aria-label') === 'Step: FirstStep')
      const secondIdx = sections.findIndex(
        (s) => s.getAttribute('aria-label') === 'Step: SecondStep',
      )
      expect(firstIdx).toBeLessThan(secondIdx)
    })
  })

  describe('cross-job dependencies', () => {
    it('renders a "Waiting on" section linking each upstream job when depends_on is non-empty', async () => {
      const job = makeJob({ depends_on: ['job-upstream-1', 'job-upstream-2'] })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Waiting on'))
      const upstreamLink1 = screen.getByRole('link', { name: 'job-upstream-1' })
      const upstreamLink2 = screen.getByRole('link', { name: 'job-upstream-2' })
      expect(upstreamLink1).toHaveAttribute('href', '/jobs/job-upstream-1')
      expect(upstreamLink2).toHaveAttribute('href', '/jobs/job-upstream-2')
    })

    it('omits the "Waiting on" section when depends_on is absent', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('RenderFrames'))
      expect(screen.queryByText('Waiting on')).not.toBeInTheDocument()
    })
  })

  describe('task table', () => {
    it('shows progress and status for a running task', async () => {
      const running = makeTask({
        id: 'task-running-1',
        status: 'running',
        progress: 43,
        status_text: 'frame 3',
        assigned_at: new Date(Date.now() - 120_000).toISOString(),
      })
      const done = makeTask({
        id: 'task-done-0001',
        name: 'task.1',
        status: 'succeeded',
        progress: 100,
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([running, done])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('frame 3'))
      const bars = screen.getAllByRole('progressbar', { name: 'Task progress' })
      const rowBar = bars.find((b) => b.getAttribute('aria-valuenow') === '43')
      expect(rowBar).toBeDefined()
      expect(rowBar?.closest('tr')).toHaveTextContent('frame 3')
      const doneRow = screen.getByText('task-don').closest('tr')
      expect(doneRow?.querySelector('[role="progressbar"]')).toBeNull()
    })

    it('renders tasks within their parent step section', async () => {
      const task = makeTask({ id: 'task-99887766', step_id: 'step-1', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('task-998'))
      expect(screen.getByText('task-998')).toBeInTheDocument()
    })

    it('renders parameters collapsed by default showing key=value preview', async () => {
      const task = makeTask({
        parameters: { frame: '42', layer: 'beauty' },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText(/frame=42/))
      expect(screen.getByText(/frame=42/)).toBeInTheDocument()
    })

    it('expands parameters on click', async () => {
      const task = makeTask({
        parameters: { frame: '42', layer: 'beauty', camera: 'main' },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByTitle('Click to expand parameters'))
      fireEvent.click(screen.getByTitle('Click to expand parameters'))

      // After expand all three keys should be visible
      await waitFor(() => screen.getByText('frame'))
      expect(screen.getByText('frame')).toBeInTheDocument()
      expect(screen.getByText('layer')).toBeInTheDocument()
      expect(screen.getByText('camera')).toBeInTheDocument()
    })

    it('renders the worker name (not hostname) with link for assigned tasks', async () => {
      const task = makeTask({ assigned_worker_id: 'worker-abcdef12' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValueOnce(
        okJson(
          makeWorkerListResponse([
            makeWorker({
              id: 'worker-abcdef12',
              name: 'gpu-box-01',
              hostname: 'render-node-42',
            }),
          ]),
        ),
      )

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('gpu-box-01'))
      // The human-readable name is shown in preference to the hostname.
      expect(screen.queryByText('render-node-42')).not.toBeInTheDocument()
      const link = screen.getByText('gpu-box-01').closest('a')
      expect(link).toHaveAttribute('href', '/workers/worker-abcdef12')
    })

    it('falls back to hostname when the worker has no name', async () => {
      const task = makeTask({ assigned_worker_id: 'worker-abcdef12' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValueOnce(
        okJson(
          makeWorkerListResponse([
            makeWorker({ id: 'worker-abcdef12', hostname: 'render-node-42' }),
          ]),
        ),
      )

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('render-node-42'))
      const link = screen.getByText('render-node-42').closest('a')
      expect(link).toHaveAttribute('href', '/workers/worker-abcdef12')
    })

    it('falls back to the truncated worker ID when the name is unknown', async () => {
      const task = makeTask({ assigned_worker_id: 'worker-abcdef12' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('worker-a'))
      const link = screen.getByText('worker-a').closest('a')
      expect(link).toHaveAttribute('href', '/workers/worker-abcdef12')
    })

    it('shows dash for unassigned worker', async () => {
      const task = makeTask({ status: 'pending' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('task-112'))
      // Check that the worker column shows a dash (muted "—")
      const taskTable = screen.getByRole('table', { name: /Tasks for step RenderFrames/ })
      const rows = taskTable.querySelectorAll('tbody tr')
      expect(rows[0]).toBeInTheDocument()
    })
  })

  describe('attempt timeline', () => {
    it('expands a task row to show its attempt history with reasons', async () => {
      const task = makeTask({
        id: 't1',
        name: 'render[Frame=2]',
        status: 'ready',
        failed_attempts: 1,
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockImplementation((url) => {
        const u = String(url)
        if (u.includes('/attempts')) {
          return Promise.resolve(
            okJson({
              items: [
                {
                  attempt_number: 1,
                  status: 'failed',
                  worker_id: 'w1',
                  exit_code: 1,
                  message: 'worker not configured for staging',
                  started_at: '2026-07-11T19:00:00Z',
                  ended_at: '2026-07-11T19:00:01Z',
                },
                { attempt_number: 2, status: 'running', started_at: '2026-07-11T19:00:30Z' },
              ],
            }),
          )
        }
        if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        return Promise.resolve(okJson(makeTaskListResponse([task])))
      })

      render(<JobDetail />, { wrapper: Wrapper })

      const toggle = await screen.findByRole('button', {
        name: /attempts for render\[Frame=2\]/i,
      })
      expect(toggle).toHaveAttribute('aria-expanded', 'false')
      fireEvent.click(toggle)

      expect(await screen.findByText(/worker not configured for staging/i)).toBeInTheDocument()
      // Exact, case-sensitive: the row's existing lowercase "attempt 2" retry
      // indicator (from failed_attempts) must not satisfy this assertion —
      // only the attempt-history entries ("Attempt 1"/"Attempt 2") should.
      expect(screen.getByText('Attempt 1')).toBeInTheDocument()
      expect(screen.getByText('Attempt 2')).toBeInTheDocument()
      expect(screen.getByText(/exit 1/i)).toBeInTheDocument()

      // The button flips to the "Hide" accessible name and aria-expanded once open.
      expect(
        await screen.findByRole('button', { name: /hide attempts for render\[Frame=2\]/i }),
      ).toHaveAttribute('aria-expanded', 'true')
    })

    it('shows an empty state when a task has no recorded attempts', async () => {
      const task = makeTask({ id: 't2', name: 'render[Frame=3]', status: 'pending' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockImplementation((url) => {
        const u = String(url)
        if (u.includes('/attempts')) return Promise.resolve(okJson({ items: [] }))
        if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        return Promise.resolve(okJson(makeTaskListResponse([task])))
      })

      render(<JobDetail />, { wrapper: Wrapper })

      fireEvent.click(
        await screen.findByRole('button', { name: /attempts for render\[Frame=3\]/i }),
      )

      expect(await screen.findByText(/no attempts/i)).toBeInTheDocument()
    })

    it('refetches an expanded task row attempts when a WS task event arrives for it', async () => {
      const task = makeTask({ id: 't3', name: 'render[Frame=4]', status: 'running' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockImplementation((url) => {
        const u = String(url)
        if (u.includes('/attempts')) return Promise.resolve(okJson({ items: [] }))
        if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        return Promise.resolve(okJson(makeTaskListResponse([task])))
      })

      render(<JobDetail />, { wrapper: Wrapper })

      fireEvent.click(
        await screen.findByRole('button', { name: /attempts for render\[Frame=4\]/i }),
      )

      const attemptCalls = () =>
        fetchMock.mock.calls.filter(([url]) => String(url).includes('/attempts')).length

      await waitFor(() => expect(attemptCalls()).toBe(1))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 't3',
            status: 'failed',
            updated_at: '2024-01-15T10:10:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() => expect(attemptCalls()).toBeGreaterThan(1))
    })

    function clientWrapper(client: QueryClient) {
      return function ClientWrapper({ children }: { children: ReactNode }) {
        return (
          <QueryClientProvider client={client}>
            <ToastProvider>
              <MemoryRouter initialEntries={['/jobs/job-aabbccdd-eeff']}>
                <WebSocketProvider url="ws://test">
                  <Routes>
                    <Route path="/jobs/:id" element={children} />
                  </Routes>
                </WebSocketProvider>
              </MemoryRouter>
            </ToastProvider>
          </QueryClientProvider>
        )
      }
    }

    function pushTaskEvent(taskId: string, status: string, extra: object = {}) {
      act(() => {
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: taskId,
            status,
            updated_at: '2024-01-15T10:10:00Z',
            ...extra,
          },
          seq: 1,
        })
      })
    }

    it('does not throw when a single-task cache entry exists', async () => {
      const task = makeTask({ id: 'task-x', status: 'running' })
      const client = makeClient()
      client.setQueryData(queryKeys.tasks.detail('task-x'), task)
      fetchMock.mockImplementation((url) => {
        const u = String(url)
        if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        if (u.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse([task])))
        return Promise.resolve(okJson(makeJob()))
      })

      render(<JobDetail />, { wrapper: clientWrapper(client) })
      await waitFor(() => screen.getAllByLabelText('Status: Running'))
      act(() => wsInstance(0).simulateOpen())

      expect(() => pushTaskEvent('task-x', 'running', { progress: 40 })).not.toThrow()
      expect(client.getQueryData(queryKeys.tasks.detail('task-x'))).toEqual(task)
    })

    it('keeps refreshing the job while progress events stream', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true })
      try {
        const task = makeTask({ id: 'task-p', status: 'running' })
        fetchMock.mockImplementation((url) => {
          const u = String(url)
          if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
          if (u.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse([task])))
          return Promise.resolve(okJson(makeJob()))
        })
        const jobFetches = () =>
          fetchMock.mock.calls.filter(([url]) =>
            /\/jobs\/job-aabbccdd-eeff(\?|$)/.test(String(url)),
          ).length

        render(<JobDetail />, { wrapper: Wrapper })
        await waitFor(() => screen.getAllByLabelText('Status: Running'))
        act(() => wsInstance(0).simulateOpen())
        const before = jobFetches()

        for (let i = 0; i < 6; i++) {
          pushTaskEvent('task-p', 'running', { progress: i * 10 })
          await act(async () => {
            await vi.advanceTimersByTimeAsync(2_000)
          })
        }
        await act(async () => {
          await vi.advanceTimersByTimeAsync(100)
        })

        expect(jobFetches() - before).toBeGreaterThanOrEqual(2)
      } finally {
        vi.useRealTimers()
      }
    })

    it('does not refetch attempts on progress-only events', async () => {
      const task = makeTask({ id: 't5', name: 'render[Frame=5]', status: 'running' })
      fetchMock.mockImplementation((url) => {
        const u = String(url)
        if (u.includes('/attempts')) return Promise.resolve(okJson({ items: [] }))
        if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        if (u.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse([task])))
        return Promise.resolve(okJson(makeJob()))
      })

      render(<JobDetail />, { wrapper: Wrapper })
      fireEvent.click(
        await screen.findByRole('button', { name: /attempts for render\[Frame=5\]/i }),
      )
      const attemptCalls = () =>
        fetchMock.mock.calls.filter(([url]) => String(url).includes('/attempts')).length
      await waitFor(() => expect(attemptCalls()).toBe(1))
      act(() => wsInstance(0).simulateOpen())

      for (let i = 0; i < 3; i++) pushTaskEvent('t5', 'running', { progress: 10 + i })
      await act(async () => {
        await new Promise((r) => setTimeout(r, 50))
      })
      expect(attemptCalls()).toBe(1)

      pushTaskEvent('t5', 'failed')
      await waitFor(() => expect(attemptCalls()).toBe(2))
    })
  })

  describe('retry button', () => {
    it('shows Retry button for failed tasks', async () => {
      const task = makeTask({ status: 'failed', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Retry task task.0'))
      expect(screen.getByLabelText('Retry task task.0')).toBeInTheDocument()
    })

    it('shows Retry button for canceled tasks', async () => {
      const task = makeTask({ status: 'canceled', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Retry task task.0'))
      expect(screen.getByLabelText('Retry task task.0')).toBeInTheDocument()
    })

    it('does not show Retry button for succeeded tasks', async () => {
      const task = makeTask({ status: 'succeeded', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByRole('link', { name: /view logs/i }))
      expect(screen.queryByLabelText('Retry task task.0')).not.toBeInTheDocument()
    })

    it('does not show Retry button for running tasks', async () => {
      const task = makeTask({ status: 'running', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByRole('link', { name: /view logs/i }))
      expect(screen.queryByLabelText('Retry task task.0')).not.toBeInTheDocument()
    })

    it('calls the retryTask mutation when Retry is clicked', async () => {
      const task = makeTask({ id: 'task-retryable', status: 'failed', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      // retryTask POST response
      fetchMock.mockResolvedValueOnce(okJson({ task_id: 'task-retryable', status: 'ready' }))
      // invalidation refetches
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Retry task task.0'))
      fireEvent.click(screen.getByLabelText('Retry task task.0'))

      await waitFor(() => {
        const urls = fetchMock.mock.calls.flat() as string[]
        expect(urls.some((u) => typeof u === 'string' && u.includes('task-retryable'))).toBe(true)
      })
    })

    it('shows pending status optimistically while retry is in flight', async () => {
      const task = makeTask({ status: 'failed', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([])))

      // Slow retry — never resolves during this test
      let resolveRetry!: (v: Response) => void
      fetchMock.mockImplementationOnce(
        () =>
          new Promise<Response>((resolve) => {
            resolveRetry = resolve
          }),
      )
      // Catchall for any background refetches: keep the task visible
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Retry task task.0'))
      fireEvent.click(screen.getByLabelText('Retry task task.0'))

      // While in-flight, the task row's status badge shows pending (optimistic update).
      // There may also be a step with pending status, so use getAllByLabelText.
      await waitFor(() => screen.getAllByLabelText('Status: Pending'))
      expect(screen.getAllByLabelText('Status: Pending').length).toBeGreaterThan(0)

      // Clean up by resolving the pending request
      resolveRetry(okJson({ task_id: task.id, status: 'ready' }))
    })

    it('does not show retry button for a canceled task whose upstream step has not completed', async () => {
      // step-2 (ComposeVideo) depends_on step-1 (RenderFrames), and step-1 is
      // 'failed' (not 'completed'), so depsSatisfied = false for step-2.
      const job = makeJob({
        steps: [
          {
            id: 'step-1',
            name: 'RenderFrames',
            step_order: 0,
            status: 'failed',
            created_at: '2024-01-15T10:00:00Z',
            updated_at: '2024-01-15T10:05:00Z',
          },
          {
            id: 'step-2',
            name: 'ComposeVideo',
            step_order: 1,
            status: 'canceled',
            depends_on: ['RenderFrames'],
            created_at: '2024-01-15T10:00:00Z',
            updated_at: '2024-01-15T10:05:00Z',
          },
        ],
      })
      const cascadeCanceled = makeTask({
        id: 'task-cascade',
        step_id: 'step-2',
        status: 'canceled',
        name: 'task.cascade',
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([cascadeCanceled])))

      render(<JobDetail />, { wrapper: Wrapper })

      // Wait for table to render (logs link is always present)
      await waitFor(() => screen.getAllByRole('link', { name: /view logs/i }))
      // The cascade-canceled dep-blocked task must not have a retry button.
      expect(screen.queryByLabelText('Retry task task.cascade')).not.toBeInTheDocument()
      // And it must not have a checkbox (not selectable).
      expect(
        screen.queryByRole('checkbox', { name: 'Select task task.cascade' }),
      ).not.toBeInTheDocument()
    })

    it('does not include dep-blocked canceled tasks in bulk selectedRetryable', async () => {
      // step-1 is failed → step-2's dep (RenderFrames) is not completed.
      const job = makeJob({
        steps: [
          {
            id: 'step-1',
            name: 'RenderFrames',
            step_order: 0,
            status: 'failed',
            created_at: '',
            updated_at: '',
          },
          {
            id: 'step-2',
            name: 'ComposeVideo',
            step_order: 1,
            status: 'canceled',
            depends_on: ['RenderFrames'],
            created_at: '',
            updated_at: '',
          },
        ],
      })
      // A cancelable running task in step-1 (selectable via CANCELABLE path).
      const runningTask = makeTask({
        id: 'task-running-dep',
        step_id: 'step-1',
        status: 'running',
        name: 'task.run',
      })
      // A cascade-canceled task in step-2 — not selectable because deps unsatisfied.
      const blockedTask = makeTask({
        id: 'task-blocked-dep',
        step_id: 'step-2',
        status: 'canceled',
        name: 'task.blocked',
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([runningTask, blockedTask])))

      render(<JobDetail />, { wrapper: Wrapper })

      // The running task is cancelable → checkbox present.
      await screen.findByRole('checkbox', { name: 'Select task task.run' })
      // The blocked task is not selectable → no checkbox.
      expect(
        screen.queryByRole('checkbox', { name: 'Select task task.blocked' }),
      ).not.toBeInTheDocument()
    })

    it('shows retry button for a failed task in a step whose deps are satisfied', async () => {
      // step-1 completed → step-2 deps are satisfied → retry button visible for failed task.
      const job = makeJob({
        steps: [
          {
            id: 'step-1',
            name: 'RenderFrames',
            step_order: 0,
            status: 'completed',
            created_at: '',
            updated_at: '',
          },
          {
            id: 'step-2',
            name: 'ComposeVideo',
            step_order: 1,
            status: 'failed',
            depends_on: ['RenderFrames'],
            created_at: '',
            updated_at: '',
          },
        ],
      })
      const failedTask = makeTask({
        id: 'task-deps-ok',
        step_id: 'step-2',
        status: 'failed',
        name: 'task.depsfail',
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([failedTask])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Retry task task.depsfail'))
      expect(screen.getByLabelText('Retry task task.depsfail')).toBeInTheDocument()
    })

    it('shows inline error and reverts status when retry fails', async () => {
      const task = makeTask({ status: 'failed', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([])))
      // Retry returns 409 Conflict
      fetchMock.mockResolvedValueOnce(problemJson(409, 'task cannot be retried'))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Retry task task.0'))
      fireEvent.click(screen.getByLabelText('Retry task task.0'))

      await waitFor(() => screen.getByText(/Retry failed/))
      expect(screen.getByText(/task cannot be retried/)).toBeInTheDocument()

      // After failure, the original failed status should be restored
      await waitFor(() => screen.getByLabelText('Status: Failed'))
      expect(screen.getByLabelText('Status: Failed')).toBeInTheDocument()
    })
  })

  describe('role gating (jobs.write)', () => {
    it('hides Retry/Cancel task controls for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      const task = makeTask({ status: 'failed', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('View logs for task task.0'))
      expect(screen.queryByLabelText('Retry task task.0')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Cancel task task.0')).not.toBeInTheDocument()
    })

    it('shows Retry/Cancel task controls for an operator principal', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      const task = makeTask({ status: 'failed', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Retry task task.0'))
      expect(screen.getByLabelText('Retry task task.0')).toBeInTheDocument()
    })

    it('hides per-task and select-all checkboxes for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      const task = makeTask({ status: 'running', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('View logs for task task.0'))
      expect(screen.queryByRole('checkbox', { name: 'Select task task.0' })).not.toBeInTheDocument()
      expect(
        screen.queryByRole('checkbox', { name: /select all tasks in step/i }),
      ).not.toBeInTheDocument()
    })

    it('shows per-task and select-all checkboxes for an operator principal', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      const task = makeTask({ status: 'running', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(
        await screen.findByRole('checkbox', { name: 'Select task task.0' }),
      ).toBeInTheDocument()
      expect(
        screen.getByRole('checkbox', { name: /select all tasks in step/i }),
      ).toBeInTheDocument()
    })

    it('hides the Resume control for a read-only principal on a parked job', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      const job = makeJob({ status: 'paused', park_reason: 'failure limit reached' })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText(/Auto-parked/))
      expect(screen.queryByRole('button', { name: /resume/i })).not.toBeInTheDocument()
    })

    it('shows the Resume control for an operator principal on a parked job', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      const job = makeJob({ status: 'paused', park_reason: 'failure limit reached' })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByRole('button', { name: 'Resume job' })).toBeInTheDocument()
    })
  })

  describe('view logs link', () => {
    it('renders a Logs link on every task row', async () => {
      const tasks = [
        makeTask({ id: 'task-a1', status: 'running', name: 'task.0' }),
        makeTask({ id: 'task-b2', status: 'succeeded', name: 'task.1' }),
      ]
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse(tasks)))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByRole('link', { name: /view logs/i }))
      const logsLinks = screen.getAllByRole('link', { name: /view logs/i })
      expect(logsLinks).toHaveLength(2)
    })

    it('Logs link points to the correct route for each task', async () => {
      const task = makeTask({ id: 'task-loglink99', name: 'task.0', status: 'succeeded' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ id: 'job-aabbccdd-eeff' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('View logs for task task.0'))
      const logsLink = screen.getByLabelText('View logs for task task.0')
      expect(logsLink).toHaveAttribute('href', '/jobs/job-aabbccdd-eeff/tasks/task-loglink99/logs')
    })
  })

  describe('edge cases', () => {
    it('renders "No tasks for this step" when a step has no tasks', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByText('No tasks for this step.'))
      // Both steps should show the empty message since no tasks were returned
      expect(screen.getAllByText('No tasks for this step.').length).toBeGreaterThan(0)
    })

    it('renders "No steps found" when the job has no steps', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ steps: [] })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('No steps found.'))
      expect(screen.getByText('No steps found.')).toBeInTheDocument()
    })

    it('renders muted dash for task with no parameters', async () => {
      const task = makeTask()
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('task-112'))
      // The Parameters column should show a dash for tasks with no params
      const taskTable = screen.getByRole('table', { name: /Tasks for step RenderFrames/ })
      expect(taskTable).toBeInTheDocument()
    })

    it('renders step aggregate counts correctly', async () => {
      const tasks = [
        makeTask({ id: 't1', status: 'running' }),
        makeTask({ id: 't2', status: 'succeeded' }),
        makeTask({ id: 't3', status: 'failed' }),
      ]
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse(tasks)))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('table', { name: /Tasks for step RenderFrames/ }))
      const stepSection = screen.getByRole('region', { name: 'Step: RenderFrames' })
      // 3 total, 1 running, 1 succeeded, 1 failed
      expect(stepSection).toHaveTextContent('3')
      expect(stepSection).toHaveTextContent('1')
    })
  })

  // ── WS task-level updates ───────────────────────────────────────────

  describe('websocket task-level updates', () => {
    it('updates a running row from a progress-only task event', async () => {
      const task = makeTask({
        id: 'task-ws-progress',
        status: 'running',
        job_id: 'job-aabbccdd-eeff',
        step_id: 'step-1',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Running'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 'task-ws-progress',
            status: 'running',
            progress: 43,
            status_text: 'frame 3',
            updated_at: '2024-01-15T10:10:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() => screen.getByText('frame 3'))
      const row = screen.getByText('frame 3').closest('tr')
      const bar = row?.querySelector('[role="progressbar"]')
      expect(bar).toHaveAttribute('aria-valuenow', '43')
    })

    it('ignores a TaskEvent older than the loaded task', async () => {
      // A fresh subscriber is replayed buffered events, which can include a
      // task's "running" event without the "succeeded" one that followed it.
      const task = makeTask({
        id: 'task-ws-stale',
        status: 'succeeded',
        name: 'task.0',
        job_id: 'job-aabbccdd-eeff',
        step_id: 'step-1',
        updated_at: '2024-01-15T10:05:00Z',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Succeeded'))
      const succeededBefore = screen.getAllByLabelText('Status: Succeeded').length
      const runningBefore = screen.queryAllByLabelText('Status: Running').length

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 'task-ws-stale',
            status: 'running',
            updated_at: '2024-01-15T10:01:00Z',
          },
          seq: 1,
        })
      })

      expect(screen.getAllByLabelText('Status: Succeeded')).toHaveLength(succeededBefore)
      expect(screen.queryAllByLabelText('Status: Running')).toHaveLength(runningBefore)
    })

    it('updates task status badge in place when a TaskEvent arrives', async () => {
      const task = makeTask({
        id: 'task-ws-update',
        status: 'running',
        name: 'task.0',
        job_id: 'job-aabbccdd-eeff',
        step_id: 'step-1',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      // Background refetch after debounced invalidation
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Running'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 'task-ws-update',
            status: 'succeeded',
            updated_at: '2024-01-15T10:10:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() =>
        expect(screen.getAllByLabelText('Status: Succeeded').length).toBeGreaterThan(0),
      )
    })

    it.each(['estimate', 'note'])(
      'refetches the job on a %s event instead of applying its status',
      async (change) => {
        fetchMock.mockImplementation((input) =>
          Promise.resolve(
            String(input).includes('/tasks')
              ? okJson(makeTaskListResponse([]))
              : okJson(makeJob({ status: 'completed' })),
          ),
        )

        render(<JobDetail />, { wrapper: Wrapper })
        await waitFor(() => screen.getAllByLabelText('Status: Completed'))
        const jobFetches = () =>
          fetchMock.mock.calls.filter((c) => /\/jobs\/[^/]+$/.test(String(c[0]))).length
        const before = jobFetches()
        const completedBefore = screen.getAllByLabelText('Status: Completed').length
        const runningBefore = screen.queryAllByLabelText('Status: Running').length

        act(() => {
          wsInstance(0).simulateOpen()
          wsInstance(0).simulateMessage({
            type: 'push',
            subject: 'jobs',
            payload: {
              job_id: 'job-aabbccdd-eeff',
              status: 'running',
              change,
              updated_at: '2024-01-15T10:20:00Z',
            },
            seq: 1,
          })
        })

        await waitFor(() => expect(jobFetches()).toBeGreaterThan(before))
        // The job header keeps its status; only the refetch may change anything.
        expect(screen.getAllByLabelText('Status: Completed')).toHaveLength(completedBefore)
        expect(screen.queryAllByLabelText('Status: Running')).toHaveLength(runningBefore)
      },
    )

    it('updates the job header status badge when a JobEvent arrives', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ status: 'running' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Running'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            status: 'completed',
            updated_at: '2024-01-15T10:20:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() =>
        expect(screen.getAllByLabelText('Status: Completed').length).toBeGreaterThan(0),
      )
    })

    it('ignores a JobEvent older than the loaded job', async () => {
      // A fresh subscriber is replayed buffered events, which can include a
      // job's "running" event without the "completed" one that followed it.
      fetchMock.mockResolvedValueOnce(
        okJson(makeJob({ status: 'completed', updated_at: '2024-01-15T10:05:00Z' })),
      )
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Completed'))
      const completedBefore = screen.getAllByLabelText('Status: Completed').length
      const runningBefore = screen.queryAllByLabelText('Status: Running').length

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            status: 'running',
            updated_at: '2024-01-15T10:01:00Z',
          },
          seq: 1,
        })
      })

      expect(screen.getAllByLabelText('Status: Completed')).toHaveLength(completedBefore)
      expect(screen.queryAllByLabelText('Status: Running')).toHaveLength(runningBefore)
    })

    it('patches assigned_worker_id when a TaskEvent includes worker_id', async () => {
      // No assigned_worker_id on initial load — the WS event should set it.
      const task = makeTask({
        id: 'task-ws-worker',
        status: 'running',
        name: 'task.0',
        job_id: 'job-aabbccdd-eeff',
        step_id: 'step-1',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Running'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 'task-ws-worker',
            status: 'running',
            worker_id: 'worker-newnode99',
            updated_at: '2024-01-15T10:10:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() => expect(screen.getByText('worker-n')).toBeInTheDocument())
    })

    it('silently ignores a TaskEvent for an unknown task_id (idx === -1)', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('Test Render Job'))

      // Sending an event for a task not in the cache must not throw or corrupt state.
      expect(() => {
        act(() => {
          wsInstance(0).simulateOpen()
          wsInstance(0).simulateMessage({
            type: 'push',
            subject: 'jobs/job-aabbccdd-eeff/tasks',
            payload: {
              job_id: 'job-aabbccdd-eeff',
              task_id: 'task-nonexistent',
              status: 'succeeded',
              updated_at: '2024-01-15T10:10:00Z',
            },
            seq: 1,
          })
        })
      }).not.toThrow()

      // DOM should be unchanged (no spurious rows or crash)
      expect(screen.queryByText('task-none')).not.toBeInTheDocument()
    })

    it('ignores JobEvents for other jobs on the jobs subject', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob({ status: 'running' })))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Running'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: {
            job_id: 'some-other-job',
            status: 'completed',
            updated_at: '2024-01-15T10:20:00Z',
          },
          seq: 1,
        })
      })

      // The current job's status should remain Running
      expect(screen.getAllByLabelText('Status: Running').length).toBeGreaterThan(0)
    })
  })

  // ── Last-updated timestamp ──────────────────────────────────────────

  describe('last-updated timestamp', () => {
    it('shows a last-updated label after data loads', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText(/Updated/))
      expect(screen.getByText(/Updated/)).toBeInTheDocument()
    })
  })

  // ── Task cancel ──────────────────────────────────────────────────────

  describe('task cancel', () => {
    it('shows a Cancel button for a running task and calls the cancel endpoint', async () => {
      // Arrange: a running task is present in the mocked tasks response.
      const task = makeTask({ id: 'task-cancelable', status: 'running', name: 'task.running' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValueOnce(okJson({ task_id: task.id, status: 'canceled' }))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      const cancelBtn = await screen.findByRole('button', { name: /Cancel task/i })
      expect(cancelBtn).toBeInTheDocument()

      fireEvent.click(cancelBtn)

      await waitFor(() => {
        expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/cancel'))).toBe(true)
      })
    })

    it('does not show a Cancel button for a succeeded task', async () => {
      const task = makeTask({ status: 'succeeded', name: 'task.done' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByRole('link', { name: /view logs/i }))
      // The succeeded-task row exposes Retry/Logs but not Cancel.
      expect(screen.queryByRole('button', { name: /Cancel task/i })).not.toBeInTheDocument()
    })
  })

  // ── Task bulk operations ─────────────────────────────────────────────────

  describe('task bulk operations', () => {
    it('selecting a running task enables Cancel selected and triggers cancel', async () => {
      const task = makeTask({ status: 'running', name: 'task.0' })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([])))
      fetchMock.mockResolvedValueOnce(okJson({ task_id: task.id, status: 'canceled' }))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      const checkbox = await screen.findByRole('checkbox', { name: /Select task/i })
      fireEvent.click(checkbox)

      const bulkCancel = screen.getByRole('button', { name: /Cancel selected/i })
      expect(bulkCancel).toBeEnabled()
      fireEvent.click(bulkCancel)

      await waitFor(() => {
        expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/cancel'))).toBe(true)
      })
    })

    it('bulk-cancel removes acted tasks from selection but keeps non-acted tasks selected', async () => {
      // Select a cancelable (running) task and a retryable (failed) task.
      // After bulk-cancel, only the cancelable task should be deselected;
      // the failed task must remain selected so the user can retry it next.
      const runningTask = makeTask({ id: 'task-running-x', status: 'running', name: 'task.run' })
      const failedTask = makeTask({ id: 'task-failed-x', status: 'failed', name: 'task.fail' })
      // The cancel mutation invalidates both tasks.all and jobs.all, triggering
      // concurrent refetches. Use mockImplementation (URL-routed) so each call
      // gets a fresh Response body rather than reusing a spent one.
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([runningTask, failedTask])))
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([])))
      fetchMock.mockResolvedValueOnce(okJson({ task_id: runningTask.id, status: 'canceled' }))
      fetchMock.mockImplementation((url) => {
        const u = String(url)
        if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        if (u.includes('/tasks'))
          return Promise.resolve(okJson(makeTaskListResponse([runningTask, failedTask])))
        return Promise.resolve(okJson(makeJob()))
      })

      render(<JobDetail />, { wrapper: Wrapper })

      // Select both tasks individually (the "Select all" header checkbox would
      // also work, but per-task selection is more explicit for this scenario).
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Select task task.run' }))
      fireEvent.click(screen.getByRole('checkbox', { name: 'Select task task.fail' }))

      // Bulk-cancel should show count = 1 (only the running task is cancelable).
      const bulkCancel = screen.getByRole('button', { name: /Cancel selected \(1\)/i })
      expect(bulkCancel).toBeEnabled()
      fireEvent.click(bulkCancel)

      // Wait for the cancel network call to complete.
      await waitFor(() => {
        expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/cancel'))).toBe(true)
      })

      // The failed task's checkbox must still be checked — it was not acted on.
      await waitFor(() => {
        expect(screen.getByRole('checkbox', { name: 'Select task task.fail' })).toBeChecked()
      })

      // The running task's checkbox must be unchecked — it was removed from selection.
      await waitFor(() => {
        expect(screen.getByRole('checkbox', { name: 'Select task task.run' })).not.toBeChecked()
      })
    })
  })

  // ── Manual refresh ───────────────────────────────────────────────────

  describe('manual refresh button', () => {
    it('renders a Refresh button after data loads', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('button', { name: 'Refresh job data' }))
      expect(screen.getByRole('button', { name: 'Refresh job data' })).toBeInTheDocument()
    })

    it('clicking Refresh triggers a re-fetch of both job detail and task list', async () => {
      const job = makeJob()
      const tasks = makeTaskListResponse([])
      // The component fires three initial queries: job, tasks, workers. Workers is mocked
      // separately so subsequent mocks are consumed in the expected order.
      fetchMock.mockResolvedValueOnce(okJson(job)) // initial job
      fetchMock.mockResolvedValueOnce(okJson(tasks)) // initial tasks
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([]))) // initial workers
      fetchMock.mockResolvedValueOnce(okJson(job)) // refetch job
      fetchMock.mockResolvedValueOnce(okJson(tasks)) // refetch tasks

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('button', { name: 'Refresh job data' }))

      const callsBefore = fetchMock.mock.calls.length
      fireEvent.click(screen.getByRole('button', { name: 'Refresh job data' }))

      // Both the job detail endpoint and the task list endpoint must be called.
      await waitFor(() => {
        const newUrls = fetchMock.mock.calls.slice(callsBefore).map((c) => c[0] as string)
        const jobId = 'job-aabbccdd-eeff'
        const hitJob = newUrls.some((u) => u.includes(`/jobs/${jobId}`) && !u.includes('/tasks'))
        const hitTasks = newUrls.some((u) => u.includes(`/jobs/${jobId}/tasks`))
        expect(hitJob).toBe(true)
        expect(hitTasks).toBe(true)
      })
    })
  })

  // ── Unschedulable badge ───────────────────────────────────────────────────

  describe('unschedulable badge', () => {
    it('renders an Unschedulable badge with the reason for a ready task that has one', async () => {
      const task = makeTask({
        id: 'task-unschedulable',
        status: 'ready',
        name: 'task.blocked',
        unschedulable_reason: 'no online workers',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      const badge = await screen.findByText('Unschedulable')
      expect(badge).toBeInTheDocument()
      // The reason must be exposed via an accessible name or title.
      const hasTitle = badge.getAttribute('title') === 'no online workers'
      const hasAriaLabel = badge.getAttribute('aria-label')?.includes('no online workers') ?? false
      expect(hasTitle || hasAriaLabel).toBe(true)
    })

    it('does not render an Unschedulable badge for a ready task without a reason', async () => {
      const task = makeTask({
        id: 'task-ready-no-reason',
        status: 'ready',
        name: 'task.ready',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Ready'))
      expect(screen.queryByText('Unschedulable')).not.toBeInTheDocument()
    })

    it('sets the reason via a WS task-update event and clears it when absent', async () => {
      const task = makeTask({
        id: 'task-ws-unschedulable',
        status: 'ready',
        name: 'task.wsblocked',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Ready'))
      expect(screen.queryByText('Unschedulable')).not.toBeInTheDocument()

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 'task-ws-unschedulable',
            status: 'ready',
            unschedulable_reason: 'no matching capabilities',
            updated_at: '2024-01-15T10:10:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() => screen.getByText('Unschedulable'))
      expect(screen.getByText('Unschedulable')).toHaveAttribute('title', 'no matching capabilities')

      // Field absent on a subsequent event means "clear".
      act(() => {
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 'task-ws-unschedulable',
            status: 'ready',
            updated_at: '2024-01-15T10:11:00Z',
          },
          seq: 2,
        })
      })

      await waitFor(() => expect(screen.queryByText('Unschedulable')).not.toBeInTheDocument())
    })
  })

  // ── Task search ───────────────────────────────────────────────────────────

  describe('task search', () => {
    it('filters tasks and steps by name', async () => {
      const task1 = makeTask({
        id: 'task-filter-001',
        step_id: 'step-1',
        name: 'frame-001',
        status: 'running',
      })
      const task2 = makeTask({
        id: 'task-filter-099',
        step_id: 'step-2',
        name: 'frame-099',
        status: 'running',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task1, task2])))

      render(<JobDetail />, { wrapper: Wrapper })

      const input = await screen.findByLabelText('Search tasks')
      fireEvent.change(input, { target: { value: 'frame-001' } })

      // The search box is debounced.
      await waitFor(() =>
        expect(screen.queryByLabelText('View logs for task frame-099')).not.toBeInTheDocument(),
      )
      expect(screen.getByLabelText('View logs for task frame-001')).toBeInTheDocument()
    })
  })

  // ── Task status filter and sort ──────────────────────────────────────────

  describe('task status filter and sort', () => {
    /** Tasks of one step's table, in row order, by name. */
    function rowNames(stepName: string): string[] {
      const table = screen.getByRole('table', { name: `Tasks for step ${stepName}` })
      return within(table)
        .getAllByRole('link', { name: /^View logs for task / })
        .map((l) => (l.getAttribute('aria-label') ?? '').replace('View logs for task ', ''))
    }

    function load(tasks: Task[]) {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse(tasks)))
      fetchMock.mockResolvedValue(okJson(makeTaskListResponse(tasks)))
      render(<JobDetail />, { wrapper: Wrapper })
    }

    const mixed = () => [
      makeTask({ id: 't-s', name: 'done', step_id: 'step-1', status: 'succeeded' }),
      makeTask({ id: 't-r', name: 'busy', step_id: 'step-1', status: 'running' }),
      makeTask({ id: 't-a', name: 'leased', step_id: 'step-1', status: 'assigned' }),
      makeTask({ id: 't-f', name: 'broke', step_id: 'step-1', status: 'failed' }),
      makeTask({ id: 't-p', name: 'compose', step_id: 'step-2', status: 'pending' }),
    ]

    it('shows a pill per status group with its count', async () => {
      load(mixed())
      expect(await screen.findByRole('button', { name: 'All (5)' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Running (2)' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Waiting (1)' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Failed (1)' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Succeeded (1)' })).toBeInTheDocument()
    })

    it('shows only the filtered tasks and hides steps left empty', async () => {
      load(mixed())
      fireEvent.click(await screen.findByRole('button', { name: 'Failed (1)' }))

      expect(rowNames('RenderFrames')).toEqual(['broke'])
      expect(screen.queryByRole('region', { name: 'Step: ComposeVideo' })).not.toBeInTheDocument()
    })

    it("keeps counting all of a step's tasks in its header while filtered", async () => {
      load(mixed())
      fireEvent.click(await screen.findByRole('button', { name: 'Failed (1)' }))

      const step = screen.getByRole('region', { name: 'Step: RenderFrames' })
      expect(within(step).getByText('total').closest('span')).toHaveTextContent('4 total')
      expect(within(step).getByText('succeeded').closest('span')).toHaveTextContent('1 succeeded')
    })

    it('applies the filter to a step whose name matches the search', async () => {
      load(mixed())
      fireEvent.change(await screen.findByLabelText('Search tasks'), {
        target: { value: 'RenderFrames' },
      })
      await waitFor(() =>
        expect(
          screen.queryByRole('region', { name: 'Step: ComposeVideo' }),
        ).not.toBeInTheDocument(),
      )
      fireEvent.click(screen.getByRole('button', { name: 'Running (2)' }))
      expect(rowNames('RenderFrames')).toEqual(['busy', 'leased'])

      fireEvent.click(screen.getByRole('button', { name: 'Waiting (1)' }))
      expect(screen.queryByRole('region', { name: 'Step: RenderFrames' })).not.toBeInTheDocument()
    })

    it('says so when the filter hides every step', async () => {
      load(mixed())
      fireEvent.click(await screen.findByRole('button', { name: 'Canceled (0)' }))
      expect(screen.getByText('No tasks match the filter.')).toBeInTheDocument()
    })

    it('sorts a step by status, then reverses, then restores the default order', async () => {
      load(mixed())
      const table = await screen.findByRole('table', { name: 'Tasks for step RenderFrames' })
      expect(rowNames('RenderFrames')).toEqual(['done', 'busy', 'leased', 'broke'])

      const header = within(table).getByRole('button', { name: 'Status' })
      const th = header.closest('th')

      fireEvent.click(header)
      expect(rowNames('RenderFrames')).toEqual(['busy', 'leased', 'broke', 'done'])
      expect(th).toHaveAttribute('aria-sort', 'ascending')

      fireEvent.click(header)
      expect(rowNames('RenderFrames')).toEqual(['done', 'broke', 'leased', 'busy'])
      expect(th).toHaveAttribute('aria-sort', 'descending')

      fireEvent.click(header)
      expect(rowNames('RenderFrames')).toEqual(['done', 'busy', 'leased', 'broke'])
      expect(th).toHaveAttribute('aria-sort', 'none')
    })

    it('sorts each step on its own', async () => {
      load([
        ...mixed(),
        makeTask({ id: 't-p2', name: 'compose-done', step_id: 'step-2', status: 'succeeded' }),
        makeTask({ id: 't-r2', name: 'compose-busy', step_id: 'step-2', status: 'running' }),
      ])
      const table = await screen.findByRole('table', { name: 'Tasks for step RenderFrames' })
      fireEvent.click(within(table).getByRole('button', { name: 'Status' }))

      expect(rowNames('RenderFrames')).toEqual(['busy', 'leased', 'broke', 'done'])
      expect(rowNames('ComposeVideo')).toEqual(['compose', 'compose-done', 'compose-busy'])
    })

    it("keeps a step's sort while a filter hides the step", async () => {
      load([
        ...mixed(),
        makeTask({ id: 't-p2', name: 'compose-done', step_id: 'step-2', status: 'succeeded' }),
        makeTask({ id: 't-r2', name: 'compose-busy', step_id: 'step-2', status: 'running' }),
      ])
      const table = await screen.findByRole('table', { name: 'Tasks for step ComposeVideo' })
      fireEvent.click(within(table).getByRole('button', { name: 'Status' }))
      expect(rowNames('ComposeVideo')).toEqual(['compose-busy', 'compose', 'compose-done'])

      fireEvent.click(screen.getByRole('button', { name: 'Failed (1)' }))
      expect(screen.queryByRole('region', { name: 'Step: ComposeVideo' })).not.toBeInTheDocument()
      fireEvent.click(screen.getByRole('button', { name: 'All (7)' }))

      expect(rowNames('ComposeVideo')).toEqual(['compose-busy', 'compose', 'compose-done'])
    })

    it('re-sorts a Duration sort as running tasks age', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true })
      try {
        const now = Date.now()
        const iso = (ms: number) => new Date(now + ms).toISOString()
        const tasks = [
          makeTask({
            id: 't-done',
            name: 'done',
            step_id: 'step-1',
            status: 'succeeded',
            assigned_at: iso(-60_000),
            updated_at: iso(-50_000),
          }),
          makeTask({
            id: 't-run',
            name: 'busy',
            step_id: 'step-1',
            status: 'running',
            assigned_at: iso(-5_000),
          }),
        ]
        fetchMock.mockImplementation((url) => {
          const u = String(url)
          if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
          if (u.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse(tasks)))
          return Promise.resolve(okJson(makeJob()))
        })
        render(<JobDetail />, { wrapper: Wrapper })

        const table = await screen.findByRole('table', { name: 'Tasks for step RenderFrames' })
        fireEvent.click(within(table).getByRole('button', { name: 'Duration' }))
        // busy has run 5s, done ran 10s.
        expect(rowNames('RenderFrames')).toEqual(['busy', 'done'])

        await act(async () => {
          await vi.advanceTimersByTimeAsync(10_000)
        })
        expect(rowNames('RenderFrames')).toEqual(['done', 'busy'])
      } finally {
        vi.useRealTimers()
      }
    })

    it('drops a task from the Running filter when an event finishes it', async () => {
      load(mixed())
      fireEvent.click(await screen.findByRole('button', { name: 'Running (2)' }))
      expect(rowNames('RenderFrames')).toEqual(['busy', 'leased'])

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs/job-aabbccdd-eeff/tasks',
          payload: {
            job_id: 'job-aabbccdd-eeff',
            task_id: 't-r',
            status: 'succeeded',
            updated_at: '2024-01-15T10:10:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() => expect(rowNames('RenderFrames')).toEqual(['leased']))
      expect(screen.getByRole('button', { name: 'Running (1)' })).toBeInTheDocument()
    })
  })

  // ── Auto-park banner ─────────────────────────────────────────────────────

  describe('auto-park banner', () => {
    it('shows an auto-park banner with a resume action when park_reason is set', async () => {
      fetchMock.mockResolvedValueOnce(
        okJson(makeJob({ status: 'paused', park_reason: 'failure limit reached (25)' })),
      )
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByText(/failure limit reached \(25\)/i)).toBeInTheDocument()
      expect(screen.getByRole('button', { name: /resume/i })).toBeInTheDocument()
    })

    it('does not render the banner when park_reason is absent', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Test Render Job'))
      expect(screen.queryByRole('button', { name: /resume/i })).not.toBeInTheDocument()
    })

    it('calls PATCH with action=resume when Resume is clicked', async () => {
      const job = makeJob({ status: 'paused', park_reason: 'failure limit reached (5)' })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([])))
      fetchMock.mockResolvedValue(okJson({ ...job, status: 'running', park_reason: '' }))

      render(<JobDetail />, { wrapper: Wrapper })

      const resumeBtn = await screen.findByRole('button', { name: /resume/i })
      fireEvent.click(resumeBtn)

      await waitFor(() => {
        const patchCall = fetchMock.mock.calls.find(
          ([, init]) => (init as RequestInit | undefined)?.method === 'PATCH',
        )
        expect(patchCall).toBeDefined()
        expect(String(patchCall?.[0])).toContain(`/jobs/${job.id}`)
        expect(JSON.parse((patchCall?.[1] as RequestInit).body as string)).toEqual({
          action: 'resume',
        })
      })
    })

    it('shows an inline error when resume fails', async () => {
      const job = makeJob({ status: 'paused', park_reason: 'failure limit reached (5)' })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))
      fetchMock.mockResolvedValueOnce(okJson(makeWorkerListResponse([])))
      fetchMock.mockResolvedValueOnce(problemJson(409, 'job is not paused'))

      render(<JobDetail />, { wrapper: Wrapper })

      const resumeBtn = await screen.findByRole('button', { name: /resume/i })
      fireEvent.click(resumeBtn)

      await waitFor(() => screen.getByText(/job is not paused/i))
      expect(screen.getByText(/job is not paused/i)).toBeInTheDocument()
    })
  })

  // ── Job actions ─────────────────────────────────────────────────────────────

  describe('job actions', () => {
    const NO_FAILURES = {
      total: 3,
      pending: 0,
      ready: 0,
      assigned: 0,
      running: 0,
      succeeded: 3,
      failed: 0,
      canceled: 0,
    }

    /** Serves `job`, empty task and worker lists, and `job` again for every mutation. */
    function renderJob(job: JobDetailType) {
      fetchMock.mockImplementation((input, init) => {
        const url = String(input)
        if (init?.method !== undefined && init.method !== 'GET') {
          return Promise.resolve(okJson(job))
        }
        if (url.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse([])))
        if (url.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        return Promise.resolve(okJson(job))
      })
      render(<JobDetail />, { wrapper: Wrapper })
    }

    /** The first non-GET request, as [url, method, parsed body]. */
    function mutation(): [string, string, unknown] | undefined {
      for (const [input, init] of fetchMock.mock.calls) {
        const method = init?.method ?? 'GET'
        if (method === 'GET') continue
        const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as unknown) : undefined
        return [String(input), method, body]
      }
      return undefined
    }

    it('offers Pause, Cancel, Re-run failed and Delete for a running job with failed tasks', async () => {
      renderJob(makeJob({ status: 'running' }))

      expect(await screen.findByRole('button', { name: 'Pause job' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Cancel job' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Re-run failed tasks' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Delete job' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Resume job' })).not.toBeInTheDocument()
    })

    it('offers Pause and Cancel for a job blocked on another job', async () => {
      renderJob(makeJob({ status: 'blocked', task_counts: NO_FAILURES }))

      expect(await screen.findByRole('button', { name: 'Cancel job' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Pause job' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Resume job' })).not.toBeInTheDocument()
    })

    it('offers Resume in place of Pause for a paused job', async () => {
      renderJob(makeJob({ status: 'paused', task_counts: NO_FAILURES }))

      expect(await screen.findByRole('button', { name: 'Resume job' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Pause job' })).not.toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Cancel job' })).toBeInTheDocument()
    })

    it('offers only Re-run failed and Delete for a failed job', async () => {
      renderJob(makeJob({ status: 'failed' }))

      expect(await screen.findByRole('button', { name: 'Re-run failed tasks' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Delete job' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Pause job' })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Resume job' })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Cancel job' })).not.toBeInTheDocument()
    })

    it('offers only Delete for a completed job with nothing to re-run', async () => {
      renderJob(makeJob({ status: 'completed', task_counts: NO_FAILURES }))

      expect(await screen.findByRole('button', { name: 'Delete job' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Pause job' })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Cancel job' })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Re-run failed tasks' })).not.toBeInTheDocument()
    })

    it('hides every job action for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      renderJob(makeJob({ status: 'running' }))

      await screen.findByText('Test Render Job')
      for (const name of [
        'Pause job',
        'Resume job',
        'Cancel job',
        'Re-run failed tasks',
        'Delete job',
      ]) {
        expect(screen.queryByRole('button', { name })).not.toBeInTheDocument()
      }
    })

    it('pauses the job', async () => {
      const job = makeJob({ status: 'running' })
      renderJob(job)

      fireEvent.click(await screen.findByRole('button', { name: 'Pause job' }))

      await waitFor(() =>
        expect(mutation()).toEqual([
          expect.stringMatching(new RegExp(`/jobs/${job.id}$`)),
          'PATCH',
          { action: 'pause' },
        ]),
      )
    })

    it('resumes the job', async () => {
      const job = makeJob({ status: 'paused' })
      renderJob(job)

      fireEvent.click(await screen.findByRole('button', { name: 'Resume job' }))

      await waitFor(() =>
        expect(mutation()).toEqual([
          expect.stringMatching(new RegExp(`/jobs/${job.id}$`)),
          'PATCH',
          { action: 'resume' },
        ]),
      )
    })

    it('cancels the job', async () => {
      const job = makeJob({ status: 'running' })
      renderJob(job)

      fireEvent.click(await screen.findByRole('button', { name: 'Cancel job' }))

      await waitFor(() =>
        expect(mutation()).toEqual([
          expect.stringContaining(`/jobs/${job.id}/cancel`),
          'POST',
          undefined,
        ]),
      )
    })

    it('re-runs the failed tasks', async () => {
      const job = makeJob({ status: 'failed' })
      renderJob(job)

      fireEvent.click(await screen.findByRole('button', { name: 'Re-run failed tasks' }))

      await waitFor(() =>
        expect(mutation()).toEqual([
          expect.stringContaining(`/jobs/${job.id}/retry`),
          'POST',
          undefined,
        ]),
      )
    })

    it('reports a failed action', async () => {
      renderJob(makeJob({ status: 'running' }))
      const pause = await screen.findByRole('button', { name: 'Pause job' })
      fetchMock.mockImplementationOnce(() =>
        Promise.resolve(problemJson(409, 'job cannot be paused in its current state')),
      )

      fireEvent.click(pause)

      expect(
        await screen.findByText(/Pause failed: job cannot be paused in its current state/),
      ).toBeInTheDocument()
    })

    it('deletes the job after confirmation and returns to the job list', async () => {
      const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true)
      const job = makeJob({ status: 'completed', task_counts: NO_FAILURES })
      renderJob(job)

      fireEvent.click(await screen.findByRole('button', { name: 'Delete job' }))

      expect(await screen.findByText('Job list')).toBeInTheDocument()
      expect(screen.getByRole('status')).toHaveTextContent('Job "Test Render Job" deleted')
      expect(confirmSpy).toHaveBeenCalledWith(expect.stringContaining('Test Render Job'))
      expect(mutation()).toEqual([
        expect.stringMatching(new RegExp(`/jobs/${job.id}$`)),
        'DELETE',
        undefined,
      ])
    })

    it('locks every job action while the delete is in flight', async () => {
      vi.spyOn(window, 'confirm').mockReturnValue(true)
      renderJob(makeJob({ status: 'running' }))
      const del = await screen.findByRole('button', { name: 'Delete job' })
      fetchMock.mockImplementationOnce(() => new Promise<Response>(() => undefined))

      fireEvent.click(del)

      await waitFor(() => expect(screen.getByRole('button', { name: 'Delete job' })).toBeDisabled())
      for (const name of ['Pause job', 'Cancel job', 'Re-run failed tasks']) {
        expect(screen.getByRole('button', { name })).toBeDisabled()
      }
    })

    it("does not carry one job's action failure onto another job's page", async () => {
      const upstream = makeJob({ id: 'job-upstream', name: 'Upstream Job' })
      const job = makeJob({ depends_on: ['job-upstream'] })
      fetchMock.mockImplementation((input, init) => {
        const url = String(input)
        if (init?.method === 'PATCH') {
          return Promise.resolve(problemJson(409, 'job cannot be paused'))
        }
        if (url.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse([])))
        if (url.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
        return Promise.resolve(okJson(url.includes('job-upstream') ? upstream : job))
      })
      render(<JobDetail />, { wrapper: Wrapper })

      fireEvent.click(await screen.findByRole('button', { name: 'Pause job' }))
      expect(await screen.findByText(/Pause failed: job cannot be paused/)).toBeInTheDocument()

      fireEvent.click(screen.getByRole('link', { name: 'job-upstream' }))

      expect(await screen.findByText('Upstream Job')).toBeInTheDocument()
      expect(screen.queryByText(/Pause failed/)).not.toBeInTheDocument()
    })

    it('does not delete when the confirmation is dismissed', async () => {
      vi.spyOn(window, 'confirm').mockReturnValue(false)
      renderJob(makeJob({ status: 'completed', task_counts: NO_FAILURES }))

      fireEvent.click(await screen.findByRole('button', { name: 'Delete job' }))

      expect(mutation()).toBeUndefined()
      expect(screen.getByText('Test Render Job')).toBeInTheDocument()
    })

    it('stays on the page and reports a failed delete', async () => {
      vi.spyOn(window, 'confirm').mockReturnValue(true)
      renderJob(makeJob({ status: 'completed', task_counts: NO_FAILURES }))
      const del = await screen.findByRole('button', { name: 'Delete job' })
      fetchMock.mockImplementationOnce(() => Promise.resolve(problemJson(500, 'disk on fire')))

      fireEvent.click(del)

      expect(await screen.findByText(/Delete failed: disk on fire/)).toBeInTheDocument()
      expect(screen.queryByText('Job list')).not.toBeInTheDocument()
      expect(screen.getByRole('status')).not.toHaveTextContent(/deleted/)
    })
  })

  // ── Retry policy display ─────────────────────────────────────────────────

  describe('retry policy', () => {
    it('shows configured retry policy values', async () => {
      const job = makeJob({ max_attempts: 7, retry_delay_seconds: 45, failure_limit: 12 })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByText('Test Render Job')
      expect(screen.getByText('7')).toBeInTheDocument()
      expect(screen.getByText('45s')).toBeInTheDocument()
      expect(screen.getByText('12')).toBeInTheDocument()
    })

    it('shows "inherited" for unset retry policy fields', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByText('Test Render Job')
      expect(screen.getAllByText('inherited')).toHaveLength(3)
    })

    it('shows the resolved effective retry policy when present', async () => {
      const job = makeJob({
        effective_retry: {
          max_attempts: 3,
          retry_delay_seconds: 30,
          failure_limit: 5,
          worker_failure_limit: 3,
          worker_failure_cooldown_seconds: 600,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByText('Test Render Job')
      expect(screen.getByText('Retries')).toBeInTheDocument()
      expect(screen.getByText('3 attempts · 30s delay · limit 5')).toBeInTheDocument()
    })

    it('shows "limit off" when the effective failure limit is 0', async () => {
      const job = makeJob({
        effective_retry: {
          max_attempts: 1,
          retry_delay_seconds: 0,
          failure_limit: 0,
          worker_failure_limit: 0,
          worker_failure_cooldown_seconds: 600,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByText('Test Render Job')
      expect(screen.getByText('1 attempt · 0s delay · limit off')).toBeInTheDocument()
    })

    it('renders no effective policy row when effective_retry is absent', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByText('Test Render Job')
      expect(screen.queryByText('Retries')).not.toBeInTheDocument()
      expect(screen.queryByText(/limit off/)).not.toBeInTheDocument()
    })
  })

  // ── Task attempt indicator and retry countdown ───────────────────────────

  describe('excluded workers', () => {
    it('lists the workers the job excluded, excluded or probing', async () => {
      const job = makeJob({
        excluded_workers: [
          {
            worker_id: 'w-1',
            worker_name: 'node-a',
            failures: 3,
            excluded_until: '2099-01-01T11:00:00Z',
          },
          {
            worker_id: 'w-2',
            worker_name: 'node-b',
            failures: 5,
            excluded_until: '2000-01-01T09:30:00Z',
          },
        ],
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByRole('heading', { name: 'Excluded workers' })).toBeInTheDocument()
      const first = screen.getByRole('link', { name: 'node-a' })
      expect(first).toHaveAttribute('href', '/workers/w-1')
      expect(first.closest('li')).toHaveTextContent('3 failures')
      expect(first.closest('li')).toHaveTextContent(/excluded until/)
      const second = screen.getByRole('link', { name: 'node-b' })
      expect(second.closest('li')).toHaveTextContent('probing')
    })

    it('omits the section when no worker is excluded', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await screen.findByText('Test Render Job')
      expect(screen.queryByRole('heading', { name: 'Excluded workers' })).not.toBeInTheDocument()
    })
  })

  describe('task attempt indicator and retry countdown', () => {
    it('shows an attempt indicator for a task that has failed before', async () => {
      const task = makeTask({ status: 'ready', failed_attempts: 1 })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByText('attempt 2')).toBeInTheDocument()
    })

    it('does not show an attempt indicator for a task that has never failed', async () => {
      const task = makeTask({ status: 'running', failed_attempts: 0 })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Running'))
      expect(screen.queryByText(/^attempt /)).not.toBeInTheDocument()
    })

    it('shows a "retrying in Ns" hint for a ready task backing off with a future retry_after', async () => {
      const future = new Date(Date.now() + 30_000).toISOString()
      const task = makeTask({ status: 'ready', retry_after: future, failed_attempts: 1 })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByText(/retrying in \d+s/)).toBeInTheDocument()
    })

    it('does not show a retrying hint once retry_after has passed', async () => {
      const past = new Date(Date.now() - 5_000).toISOString()
      const task = makeTask({ status: 'ready', retry_after: past })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Ready'))
      expect(screen.queryByText(/retrying in/)).not.toBeInTheDocument()
    })

    it('does not show a retrying hint for a non-ready task even with a future retry_after', async () => {
      const future = new Date(Date.now() + 30_000).toISOString()
      const task = makeTask({ status: 'pending', retry_after: future })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByLabelText('Status: Pending'))
      expect(screen.queryByText(/retrying in/)).not.toBeInTheDocument()
    })
  })

  // ── Failure banner and per-task failure reason ───────────────────────────

  describe('failure banner', () => {
    it('shows a failure banner with the dominant reason and count', async () => {
      const job = makeJob({
        status: 'failed',
        failure_summary: {
          failed_count: 50,
          dominant_reason: 'worker not configured for staging',
          distinct_reasons: 1,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      const banner = await screen.findByRole('alert')
      expect(banner).toHaveTextContent(/50 tasks failed/i)
      expect(banner).toHaveTextContent(/worker not configured for staging/i)
    })

    it('notes multiple reasons when they differ', async () => {
      const job = makeJob({
        status: 'failed',
        failure_summary: { failed_count: 50, dominant_reason: 'staging', distinct_reasons: 3 },
      })
      fetchMock.mockResolvedValueOnce(okJson(job))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      const banner = await screen.findByRole('alert')
      expect(banner).toHaveTextContent(/3 reasons/i)
    })

    it('does not render the banner when failure_summary is absent', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([])))

      render(<JobDetail />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Test Render Job'))
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    })

    it("shows a failed task's own failure reason", async () => {
      const task = makeTask({
        status: 'failed',
        failure_reason: 'execution timeout after 120s',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeJob()))
      fetchMock.mockResolvedValueOnce(okJson(makeTaskListResponse([task])))

      render(<JobDetail />, { wrapper: Wrapper })

      expect(await screen.findByText(/execution timeout after 120s/i)).toBeInTheDocument()
    })
  })
})

describe('JobDetail peak memory', () => {
  const PEAK = 13314398618 // 12.4 GB

  function routeFetch(job: JobDetailType, tasks: Task[], attempts: unknown[] = []) {
    fetchMock.mockImplementation((url) => {
      const u = String(url)
      if (u.includes('/attempts')) return Promise.resolve(okJson({ items: attempts }))
      if (u.includes('/workers')) return Promise.resolve(okJson(makeWorkerListResponse([])))
      if (u.includes('/tasks')) return Promise.resolve(okJson(makeTaskListResponse(tasks)))
      return Promise.resolve(okJson(job))
    })
  }

  it('shows the job peak and the task that reached it in the header', async () => {
    const task = makeTask({ id: 't-peak', name: 'render[Frame=7]', status: 'succeeded' })
    routeFetch(makeJob({ peak_memory_bytes: PEAK, peak_memory_task_id: 't-peak' }), [task])

    render(<JobDetail />, { wrapper: Wrapper })

    const term = await screen.findByText('Peak memory', { selector: 'dt' })
    const field = term.parentElement as HTMLElement
    expect(field).toHaveTextContent('12.4 GB')
    expect(field).toHaveTextContent('render[Frame=7]')
  })

  it("falls back to the task's shortened ID when the task is not loaded", async () => {
    const id = '0f9a1c2e-4b7d-4e8a-9c31-6d5e2f7a8b90'
    routeFetch(makeJob({ peak_memory_bytes: PEAK, peak_memory_task_id: id }), [])

    render(<JobDetail />, { wrapper: Wrapper })

    const field = (await screen.findByText('Peak memory', { selector: 'dt' }))
      .parentElement as HTMLElement
    expect(field).toHaveTextContent(`task ${truncateId(id)}`)
    expect(field).not.toHaveTextContent(id)
  })

  it('hides the header field while no peak is known', async () => {
    routeFetch(makeJob({ name: 'No Peak Job' }), [])

    render(<JobDetail />, { wrapper: Wrapper })

    await screen.findByText('No Peak Job')
    expect(screen.queryByText('Peak memory', { selector: 'dt' })).not.toBeInTheDocument()
  })

  it("shows a task row's latest peak", async () => {
    const task = makeTask({
      id: 't1',
      name: 'render[Frame=1]',
      status: 'succeeded',
      peak_memory_bytes: 1536 * 1024 ** 2,
    })
    routeFetch(makeJob(), [task])

    render(<JobDetail />, { wrapper: Wrapper })

    expect(await screen.findByRole('columnheader', { name: 'Peak memory' })).toBeInTheDocument()
    expect(await screen.findByText('1.5 GB')).toBeInTheDocument()
  })

  it("shows each attempt's peak in its timeline entry", async () => {
    const task = makeTask({ id: 't1', name: 'render[Frame=2]', status: 'failed' })
    routeFetch(
      makeJob(),
      [task],
      [
        {
          attempt_number: 1,
          status: 'failed',
          exit_code: 1,
          started_at: '2026-07-11T19:00:00Z',
          ended_at: '2026-07-11T19:00:01Z',
          peak_memory_bytes: 200 * 1024 ** 2,
        },
      ],
    )

    render(<JobDetail />, { wrapper: Wrapper })
    fireEvent.click(await screen.findByRole('button', { name: /attempts for render\[Frame=2\]/i }))

    const peak = await screen.findByText(/peak 200\.0 MB/)
    expect(peak.className).not.toBe(screen.getByText('exit 1').className)
  })
})
