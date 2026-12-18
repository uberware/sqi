// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, act, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router'
import { useState } from 'react'
import type { ReactNode } from 'react'
import JobList from './JobList'
import { WebSocketProvider } from '@/ws/context'
import type { Job, Label, ListResponse, Principal, TaskCounts } from '@/api/types'

// ── Auth mock ─────────────────────────────────────────────────────────────────
// JobList reads useAuth() to gate mutating controls behind 'jobs.write'. Mock
// the auth context directly (as RequireRole.test.tsx does) rather than driving
// a real AuthProvider through /auth/me, since fetchMock in this file is
// dedicated to the jobs list/mutation endpoints under test.

vi.mock('@/auth/context', () => ({
  useAuth: vi.fn(),
}))
import { useAuth } from '@/auth/context'
import { OPERATOR_PERMISSIONS, READ_ONLY_PERMISSIONS } from '@/test/principals'
import { labelChip } from '@/test/labelChip'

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

// The farm's labels, served for GET /labels apart from fetchMock, so the tests
// that queue job-list and mutation responses in order never see that request.
let farmLabels: Label[] = []
const labelsFetches: string[] = []
const routedFetch: typeof fetch = (input, init) => {
  const url = String(input)
  if (new URL(url, 'http://localhost').pathname === '/api/v1/labels') {
    labelsFetches.push(url)
    return Promise.resolve(okJson(farmLabels))
  }
  return fetchMock(input, init)
}

beforeEach(() => {
  MockWebSocket.instances = []
  fetchMock.mockReset()
  farmLabels = []
  labelsFetches.length = 0
  vi.stubGlobal('fetch', routedFetch)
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

function makeJob(overrides: Partial<Job> = {}): Job {
  return {
    id: 'job-aabbccdd',
    farm_id: 'farm-1',
    queue_id: 'queue-1',
    queue_name: 'default',
    name: 'Test Job',
    owner: 'alice',
    submitter: 'alice',
    priority: 50,
    status: 'running',
    template_format: 'yaml',
    labels: [],
    failed_attempts: 0,
    task_counts: {
      total: 10,
      pending: 2,
      ready: 1,
      assigned: 0,
      running: 3,
      succeeded: 3,
      failed: 1,
      canceled: 0,
    },
    created_at: '2024-01-01T10:00:00Z',
    updated_at: '2024-01-01T10:05:00Z',
    started_at: '2024-01-01T10:01:00Z',
    ...overrides,
  }
}

function makeListResponse(jobs: Job[], total?: number): ListResponse<Job> {
  return { items: jobs, total: total ?? jobs.length, limit: 50, offset: 0 }
}

function makeLabel(name: string, overrides: Partial<Label> = {}): Label {
  return { id: `l-${name}`, name, color: 'blue', description: '', ...overrides }
}

/** The job-list requests made so far, as parsed URLs. */
function jobListRequests(): URL[] {
  return fetchMock.mock.calls
    .map(([input]) => new URL(String(input), 'http://localhost'))
    .filter((u) => u.pathname === '/api/v1/jobs')
}

function okJson(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

// ── Test wrappers ─────────────────────────────────────────────────────────────

function makeClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
}

/** Standard wrapper — includes WebSocketProvider (using mock WS) for all tests. */
function Wrapper({ children, route = '/jobs' }: { children: ReactNode; route?: string }) {
  const [client] = useState(makeClient)
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[route]}>
        <WebSocketProvider url="ws://test">{children}</WebSocketProvider>
      </MemoryRouter>
    </QueryClientProvider>
  )
}

// ── Tests ─────────────────────────────────────────────────────────────────────

describe('JobList', () => {
  describe('rendering a list of jobs', () => {
    it('renders job name in the table', async () => {
      const job = makeJob({ name: 'My Render Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('My Render Job'))
      expect(screen.getByText('My Render Job')).toBeInTheDocument()
    })

    it("shows the note's first line under the name, with the full note on hover", async () => {
      const job = makeJob({
        name: 'Shot 10',
        note: 'wrong camera' + String.fromCharCode(10) + 'ignore',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      const note = await screen.findByText('wrong camera')
      expect(note).toHaveAttribute('title', 'wrong camera' + String.fromCharCode(10) + 'ignore')
      expect(note.className).toMatch(/jobNote/)
      expect(screen.queryByText(/ignore/)).not.toBeInTheDocument()
      const nameCell = screen.getByRole('link', { name: 'Shot 10' }).closest('td')
      expect(nameCell).toContainElement(note)
    })

    it('adds no column and no note line for a job without a note', async () => {
      const job = makeJob({ name: 'Plain' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await screen.findByText('Plain')
      expect(screen.getAllByRole('columnheader')).toHaveLength(13)
      const nameCell = screen.getByRole('link', { name: 'Plain' }).closest('td')
      expect(nameCell?.textContent).toBe('Plain')
    })

    it('says the search covers notes', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))
      render(<JobList />, { wrapper: Wrapper })
      expect(
        await screen.findByPlaceholderText('Search by name, ID, owner, or note…'),
      ).toBeInTheDocument()
    })

    it('renders a truncated job ID', async () => {
      const job = makeJob({ id: 'abcdef1234567890' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('abcdef12'))
      expect(screen.getByText('abcdef12')).toBeInTheDocument()
    })

    it('renders the status badge', async () => {
      const job = makeJob({ status: 'running' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getAllByText('Running'))
      // At least one badge should exist (there may also be a filter pill)
      const badges = screen.getAllByLabelText('Status: Running')
      expect(badges.length).toBeGreaterThan(0)
    })

    it('passes progress_percent to the bar', async () => {
      const job = makeJob({
        progress_percent: 75,
        task_counts: {
          total: 2,
          pending: 0,
          ready: 0,
          assigned: 0,
          running: 1,
          succeeded: 1,
          failed: 0,
          canceled: 0,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      const bar = await screen.findByRole('progressbar', { name: /task progress/i })
      expect(bar).toHaveAttribute('aria-valuenow', '75')
    })

    it('renders task progress fraction', async () => {
      const job = makeJob({
        task_counts: {
          total: 10,
          pending: 0,
          ready: 0,
          assigned: 0,
          running: 3,
          succeeded: 4,
          failed: 1,
          canceled: 1,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      // 4 succeeded + 1 failed + 1 canceled = 6 done / 10 total
      await waitFor(() => screen.getByText('6/10'))
      expect(screen.getByText('6/10')).toBeInTheDocument()
    })

    it('shows empty state when no jobs are returned', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('No jobs found.'))
      expect(screen.getByText('No jobs found.')).toBeInTheDocument()
    })

    it('renders multiple jobs', async () => {
      const jobs = [
        makeJob({ id: 'id-1', name: 'Job One' }),
        makeJob({ id: 'id-2', name: 'Job Two' }),
      ]
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse(jobs)))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Job One'))
      expect(screen.getByText('Job Two')).toBeInTheDocument()
    })
  })

  describe('remaining time', () => {
    function remainingCells(): (string | null)[] {
      const headers = screen.getAllByRole('columnheader')
      const col = headers.findIndex((h) => h.textContent === 'Remaining')
      expect(col).toBeGreaterThan(-1)
      return screen
        .getAllByRole('row')
        .slice(1)
        .map((r) => r.querySelectorAll('td')[col]?.textContent ?? null)
    }

    it('shows remaining time', async () => {
      const running = makeJob({
        id: 'job-run',
        name: 'Running Job',
        task_counts: {
          total: 4,
          pending: 3,
          ready: 0,
          assigned: 0,
          running: 1,
          succeeded: 0,
          failed: 0,
          canceled: 0,
        },
        remaining_seconds: 600,
        remaining_basis: 'measured',
        as_of: '2024-01-01T10:05:00Z',
      })
      const unknown = makeJob({
        id: 'job-unk',
        name: 'Unknown Job',
        remaining_seconds: null,
        as_of: '2024-01-01T10:05:00Z',
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([running, unknown])))

      render(<JobList />, { wrapper: Wrapper })

      await screen.findByText('Running Job')
      expect(remainingCells()).toEqual(['10m 0s', '—'])
    })

    it('asks the server for the remaining-time figures', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([makeJob({ name: 'Any Job' })])))

      render(<JobList />, { wrapper: Wrapper })

      await screen.findByText('Any Job')
      const url = String(fetchMock.mock.calls[0]?.[0])
      expect(new URL(url, 'http://localhost').searchParams.get('include')).toBe('timing')
    })

    it('keeps counting down across a jobs event', async () => {
      const running = makeJob({
        id: 'job-run',
        name: 'Running Job',
        status: 'running',
        task_counts: {
          total: 4,
          pending: 3,
          ready: 0,
          assigned: 0,
          running: 1,
          succeeded: 0,
          failed: 0,
          canceled: 0,
        },
        remaining_seconds: 600,
        remaining_basis: 'measured',
        as_of: '2024-01-01T10:05:00Z',
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([running])))

      render(<JobList />, { wrapper: Wrapper })
      await screen.findByText('Running Job')
      act(() => wsInstance(0).simulateOpen())

      await act(async () => {
        await vi.advanceTimersByTimeAsync(3_000)
      })
      act(() => {
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: { job_id: 'job-run', status: 'running', updated_at: '2024-01-01T10:10:00Z' },
          seq: 1,
        })
      })
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1_000)
      })

      // Four seconds have passed since the figure arrived; the event must not reset that.
      expect(remainingCells()[0]).toMatch(/^9m 5[4-7]s$/)
    })

    it('does not re-price elapsed time when another task starts running', async () => {
      const running = makeJob({
        id: 'job-run',
        name: 'Running Job',
        status: 'running',
        task_counts: {
          total: 4,
          pending: 0,
          ready: 3,
          assigned: 0,
          running: 1,
          succeeded: 0,
          failed: 0,
          canceled: 0,
        },
        remaining_seconds: 600,
        remaining_basis: 'measured',
        as_of: '2024-01-01T10:05:00Z',
      })
      fetchMock.mockResolvedValue(okJson(makeListResponse([running])))

      render(<JobList />, { wrapper: Wrapper })
      await screen.findByText('Running Job')
      act(() => wsInstance(0).simulateOpen())
      await act(async () => {
        await vi.advanceTimersByTimeAsync(60_000)
      })
      expect(remainingCells()[0]).toMatch(/^9m [01]s$/)

      // A second task starts: its rate applies from now on, not to the minute
      // already counted at one task per second.
      const taskEvent = (status: string, seq: number) => ({
        type: 'push',
        subject: 'jobs',
        payload: {
          job_id: 'job-run',
          task_id: 'task-2',
          status,
          updated_at: '2024-01-01T10:06:00Z',
        },
        seq,
      })
      act(() => {
        wsInstance(0).simulateMessage(taskEvent('ready', 1))
        wsInstance(0).simulateMessage(taskEvent('running', 2))
      })
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1_000)
      })

      expect(remainingCells()[0]).toMatch(/^8m 5[7-9]s$/)
    })
  })

  describe('labels', () => {
    /** The cell of the row for `jobName` in the column headed `header`. */
    function cell(jobName: string, header: string): HTMLElement {
      const headers = screen.getAllByRole('columnheader')
      const col = headers.findIndex((h) => h.textContent === header)
      expect(col).toBeGreaterThan(-1)
      const row = screen.getByRole('link', { name: jobName }).closest('tr')
      const td = row?.querySelectorAll('td')[col]
      if (!td) throw new Error(`no ${header} cell for ${jobName}`)
      return td
    }

    it('shows a Labels column right after Name, with a chip per label', async () => {
      const job = makeJob({
        name: 'Shot 20',
        labels: [makeLabel('lighting', { color: 'amber' }), makeLabel('urgent', { color: 'red' })],
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await screen.findByText('Shot 20')
      const headers = screen.getAllByRole('columnheader').map((h) => h.textContent)
      expect(headers.indexOf('Labels')).toBe(headers.findIndex((h) => h?.includes('Name')) + 1)
      const labels = cell('Shot 20', 'Labels')
      expect(within(labels).getByText(labelChip('Label: lighting'))).toHaveTextContent('lighting')
      expect(within(labels).getByText(labelChip('Label: urgent'))).toHaveTextContent('urgent')
    })

    it('shows the first three labels and counts the rest, naming them', async () => {
      const job = makeJob({
        name: 'Busy',
        labels: ['a1', 'b2', 'c3', 'd4', 'e5'].map((n) => makeLabel(n)),
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await screen.findByText('Busy')
      const labels = cell('Busy', 'Labels')
      expect(within(labels).getAllByText(labelChip(/^Label: /))).toHaveLength(3)
      expect(within(labels).queryByText(labelChip('Label: d4'))).not.toBeInTheDocument()
      const more = within(labels).getByText('+2')
      expect(more).toHaveAttribute('title', 'd4, e5')
      expect(labels).toHaveTextContent('2 more labels: d4, e5')
    })

    it('leaves the Labels cell empty for a job without labels', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([makeJob({ name: 'Bare' })])))

      render(<JobList />, { wrapper: Wrapper })

      await screen.findByText('Bare')
      expect(cell('Bare', 'Labels').textContent).toBe('')
    })

    it('filters by every chosen label, sending one label param each', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      farmLabels = [makeLabel('alpha'), makeLabel('beta'), makeLabel('gamma')]
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      const filter = await screen.findByRole('group', { name: /has all of/i })
      const select = within(filter).getByRole('combobox', { name: 'Add a label' })
      await user.selectOptions(select, 'alpha')
      await user.click(within(filter).getByRole('button', { name: 'Add label' }))
      await user.selectOptions(select, 'beta')
      await user.click(within(filter).getByRole('button', { name: 'Add label' }))

      await waitFor(() =>
        expect(jobListRequests().some((u) => u.searchParams.getAll('label').length === 2)).toBe(
          true,
        ),
      )
      const last = jobListRequests().at(-1)
      expect(last?.searchParams.getAll('label')).toEqual(['alpha', 'beta'])
      expect(last?.search).toContain('label=alpha&label=beta')
    })

    it('puts the label filter on its own row, below the status and search row', async () => {
      farmLabels = [makeLabel('alpha')]
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      const filter = await screen.findByRole('group', { name: /has all of/i })
      const statusAndSearchRow = screen.getByRole('toolbar', {
        name: 'Filter by status',
      }).parentElement
      if (!statusAndSearchRow) throw new Error('status toolbar has no parent')
      const search = screen.getByRole('searchbox', { name: 'Search jobs' })
      expect(statusAndSearchRow.contains(search)).toBe(true)
      expect(statusAndSearchRow.contains(filter)).toBe(false)
      expect(
        statusAndSearchRow.compareDocumentPosition(filter) & Node.DOCUMENT_POSITION_FOLLOWING,
      ).toBeTruthy()
    })

    it('restores the label filter from the URL on load', async () => {
      farmLabels = [makeLabel('alpha'), makeLabel('beta')]
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, {
        wrapper: ({ children }) => (
          <Wrapper route="/jobs?label=alpha&label=beta">{children}</Wrapper>
        ),
      })

      await waitFor(() => expect(jobListRequests().length).toBeGreaterThan(0))
      expect(jobListRequests()[0]?.searchParams.getAll('label')).toEqual(['alpha', 'beta'])
      const filter = await screen.findByRole('group', { name: /has all of/i })
      expect(within(filter).getByText(labelChip('Label: alpha'))).toBeInTheDocument()
      expect(within(filter).getByText(labelChip('Label: beta'))).toBeInTheDocument()
    })

    it('drops a label from the filter when its chip is removed', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      farmLabels = [makeLabel('alpha'), makeLabel('beta')]
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, {
        wrapper: ({ children }) => (
          <Wrapper route="/jobs?label=alpha&label=beta">{children}</Wrapper>
        ),
      })

      await user.click(await screen.findByRole('button', { name: 'Remove label alpha' }))
      await waitFor(() =>
        expect(jobListRequests().at(-1)?.searchParams.getAll('label')).toEqual(['beta']),
      )
    })

    it('sends no label_match while the filter matches every label', async () => {
      farmLabels = [makeLabel('alpha')]
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, {
        wrapper: ({ children }) => <Wrapper route="/jobs?label=alpha">{children}</Wrapper>,
      })

      await waitFor(() => expect(jobListRequests().length).toBeGreaterThan(0))
      expect(jobListRequests()[0]?.searchParams.has('label_match')).toBe(false)
      expect(screen.getByRole('combobox', { name: 'Labels: has' })).toHaveValue('all')
    })

    it('matches any chosen label once the match is set to any', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      farmLabels = [makeLabel('alpha'), makeLabel('beta')]
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, {
        wrapper: ({ children }) => (
          <Wrapper route="/jobs?label=alpha&label=beta">{children}</Wrapper>
        ),
      })

      const match = await screen.findByRole('combobox', { name: 'Labels: has' })
      expect(
        within(match)
          .getAllByRole('option')
          .map((o) => o.textContent),
      ).toEqual(['all', 'any'])
      await user.selectOptions(match, 'any')

      await waitFor(() =>
        expect(jobListRequests().at(-1)?.searchParams.get('label_match')).toBe('any'),
      )
      expect(jobListRequests().at(-1)?.searchParams.getAll('label')).toEqual(['alpha', 'beta'])
      expect(screen.getByRole('group', { name: /has any of/i })).toBeInTheDocument()
    })

    it('restores the any match from the URL on load', async () => {
      farmLabels = [makeLabel('alpha')]
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, {
        wrapper: ({ children }) => (
          <Wrapper route="/jobs?label=alpha&label_match=any">{children}</Wrapper>
        ),
      })

      await waitFor(() => expect(jobListRequests().length).toBeGreaterThan(0))
      expect(jobListRequests()[0]?.searchParams.get('label_match')).toBe('any')
      expect(await screen.findByRole('combobox', { name: 'Labels: has' })).toHaveValue('any')
    })

    it('offers no label filter while the farm has no labels', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await screen.findByText('No jobs found.')
      await waitFor(() => expect(labelsFetches.length).toBeGreaterThan(0))
      expect(screen.queryByRole('group', { name: /has all of/i })).not.toBeInTheDocument()
    })
  })

  describe('status filter', () => {
    it('renders all status filter pills', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('All'))
      expect(screen.getByText('Running')).toBeInTheDocument()
      expect(screen.getByText('Pending')).toBeInTheDocument()
      expect(screen.getByText('Paused')).toBeInTheDocument()
      expect(screen.getByText('Completed')).toBeInTheDocument()
      expect(screen.getByText('Failed')).toBeInTheDocument()
      expect(screen.getByText('Canceled')).toBeInTheDocument()
    })

    it('clicking a status filter updates the URL and re-queries', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Failed'))
      fireEvent.click(screen.getByText('Failed'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(calls.some((u) => typeof u === 'string' && u.includes('status=failed'))).toBe(true)
      })
    })

    it('All pill removes status filter', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, {
        wrapper: ({ children }) => <Wrapper route="/jobs?status=failed">{children}</Wrapper>,
      })

      await waitFor(() => screen.getByText('All'))
      fireEvent.click(screen.getByText('All'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        const withoutStatus = calls.filter(
          (u) => typeof u === 'string' && !(u as string).includes('status='),
        )
        expect(withoutStatus.length).toBeGreaterThan(0)
      })
    })
  })

  describe('search input', () => {
    it('renders the search input', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('searchbox'))
      expect(screen.getByRole('searchbox')).toBeInTheDocument()
    })

    it('debounces search input: input value updates immediately, fetch waits 300ms', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('searchbox'))

      const input = screen.getByRole('searchbox')
      await user.type(input, 'hi')

      // Input value updates immediately (uncontrolled-style via useState)
      expect(input).toHaveValue('hi')

      // Before debounce fires, the fetch should not include the search term
      const callsBeforeDebounce = fetchMock.mock.calls
        .flat()
        .filter((u) => typeof u === 'string' && (u as string).includes('search=hi'))
      expect(callsBeforeDebounce).toHaveLength(0)

      // Advance past 300ms debounce window
      act(() => vi.advanceTimersByTime(350))

      // After debounce fires, the query should eventually include search=hi
      await waitFor(
        () => {
          const calls = fetchMock.mock.calls.flat() as string[]
          expect(
            calls.some((u) => typeof u === 'string' && (u as string).includes('search=hi')),
          ).toBe(true)
        },
        { timeout: 3000 },
      )
    })
  })

  describe('per-row cancel', () => {
    it('shows Cancel button for running jobs', async () => {
      const job = makeJob({ status: 'running', name: 'Running Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Cancel job Running Job'))
      expect(screen.getByLabelText('Cancel job Running Job')).toBeInTheDocument()
    })

    it('shows Cancel for a job blocked on another job', async () => {
      const job = makeJob({ status: 'blocked', name: 'Blocked Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      expect(await screen.findByLabelText('Cancel job Blocked Job')).toBeInTheDocument()
    })

    it('does not show Cancel for terminal jobs', async () => {
      const job = makeJob({ status: 'completed', name: 'Done Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Done Job'))
      expect(screen.queryByLabelText('Cancel job Done Job')).not.toBeInTheDocument()
    })

    it('calls cancelJob mutation when Cancel is clicked', async () => {
      const job = makeJob({ status: 'running', name: 'Running Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))
      // Cancel DELETE returns 204
      fetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }))
      // Invalidation re-fetch
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Cancel job Running Job'))
      fireEvent.click(screen.getByLabelText('Cancel job Running Job'))

      await waitFor(() => {
        const calls = fetchMock.mock.calls.flat() as string[]
        expect(calls.some((u) => typeof u === 'string' && u.includes(`/jobs/${job.id}`))).toBe(true)
      })
    })
  })

  describe('role gating (jobs.write)', () => {
    it('hides Cancel/Retry/Delete controls for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      const job = makeJob({
        status: 'failed',
        name: 'Gated Job',
        task_counts: {
          total: 3,
          pending: 0,
          ready: 0,
          assigned: 0,
          running: 0,
          succeeded: 1,
          failed: 2,
          canceled: 0,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Gated Job'))
      expect(screen.queryByLabelText('Cancel job Gated Job')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Retry job Gated Job')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('Delete job Gated Job')).not.toBeInTheDocument()
    })

    it('shows Cancel/Retry/Delete controls for an operator principal', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      const job = makeJob({
        status: 'failed',
        name: 'Writable Job',
        task_counts: {
          total: 3,
          pending: 0,
          ready: 0,
          assigned: 0,
          running: 0,
          succeeded: 1,
          failed: 2,
          canceled: 0,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Writable Job'))
      expect(screen.getByLabelText('Retry job Writable Job')).toBeInTheDocument()
      expect(screen.getByLabelText('Delete job Writable Job')).toBeInTheDocument()
    })
  })

  describe('bulk cancel', () => {
    it('shows selection checkboxes', async () => {
      const job = makeJob({ status: 'running' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Test Job'))
      const checkboxes = screen.getAllByRole('checkbox')
      expect(checkboxes.length).toBeGreaterThan(0)
    })

    it('selecting a row shows the bulk action bar', async () => {
      const job = makeJob({ status: 'running', name: 'A Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByLabelText('Select job A Job'))
      fireEvent.click(screen.getByLabelText('Select job A Job'))

      expect(screen.getByText('1 selected')).toBeInTheDocument()
    })

    it('bulk cancel button is disabled when no cancelable rows selected', async () => {
      // A completed job with only succeeded tasks is neither cancelable nor retryable,
      // so selectableJobs is empty and the select-all checkbox is disabled.
      const job = makeJob({
        status: 'completed',
        name: 'Done',
        task_counts: {
          total: 3,
          pending: 0,
          ready: 0,
          assigned: 0,
          running: 0,
          succeeded: 3,
          failed: 0,
          canceled: 0,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Done'))
      // No selectable jobs → select-all checkbox must be disabled
      const selectAll = screen.getByLabelText('Select all jobs')
      expect(selectAll).toBeDisabled()
    })

    it('select-all checkbox selects all cancelable rows', async () => {
      const jobs = [
        makeJob({ id: 'j1', name: 'Job 1', status: 'running' }),
        makeJob({ id: 'j2', name: 'Job 2', status: 'pending' }),
      ]
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse(jobs)))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Job 1'))
      fireEvent.click(screen.getByLabelText('Select all jobs'))

      expect(screen.getByText('2 selected')).toBeInTheDocument()
    })

    it('bulk cancel calls mutation for each selected cancelable job', async () => {
      const jobs = [
        makeJob({ id: 'j1', name: 'Job 1', status: 'running' }),
        makeJob({ id: 'j2', name: 'Job 2', status: 'pending' }),
      ]
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse(jobs)))
      fetchMock.mockResolvedValue(new Response(null, { status: 204 }))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText('Job 1'))
      fireEvent.click(screen.getByLabelText('Select all jobs'))
      expect(screen.getByText('2 selected')).toBeInTheDocument()

      fireEvent.click(screen.getByRole('button', { name: /Cancel selected/i }))

      await waitFor(() => {
        const urls = fetchMock.mock.calls
          .flat()
          .filter((u) => typeof u === 'string' && (u as string).includes('/jobs/'))
        expect(urls.length).toBeGreaterThanOrEqual(2)
      })
    })
  })

  // ── WS job-list updates ─────────────────────────────────────────────

  describe('websocket job-list updates', () => {
    it('updates the status badge when a JobEvent arrives for a visible job', async () => {
      const job = makeJob({ id: 'job-ws-1', status: 'running', name: 'WS Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))
      // Allow background refetches
      fetchMock.mockResolvedValue(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Running'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: {
            job_id: 'job-ws-1',
            status: 'completed',
            updated_at: '2024-01-01T10:10:00Z',
          },
          seq: 1,
        })
      })

      await waitFor(() =>
        expect(screen.getAllByLabelText('Status: Completed').length).toBeGreaterThan(0),
      )
    })

    it('ignores a JobEvent older than the row it would patch', async () => {
      // A fresh subscriber is replayed buffered events, which can include a
      // job's "running" event without the "completed" one that followed it.
      const done = makeJob({
        id: 'job-stale',
        status: 'completed',
        name: 'Done Job',
        updated_at: '2024-01-01T10:05:00Z',
      })
      fetchMock.mockImplementation(() => Promise.resolve(okJson(makeListResponse([done]))))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getAllByLabelText('Status: Completed'))

      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: { job_id: 'job-stale', status: 'running', updated_at: '2024-01-01T10:01:00Z' },
          seq: 1,
        })
      })

      expect(screen.getAllByLabelText('Status: Completed').length).toBeGreaterThan(0)
      expect(screen.queryByLabelText('Status: Running')).not.toBeInTheDocument()
    })

    it.each(['estimate', 'note'])(
      'refetches on a %s event instead of applying its status',
      async (change) => {
        const done = makeJob({ id: 'job-est', status: 'completed', name: 'Est Job' })
        fetchMock.mockImplementation(() => Promise.resolve(okJson(makeListResponse([done]))))

        render(<JobList />, { wrapper: Wrapper })
        await waitFor(() => screen.getAllByLabelText('Status: Completed'))
        act(() => wsInstance(0).simulateOpen())
        const before = fetchMock.mock.calls.length

        act(() => {
          wsInstance(0).simulateMessage({
            type: 'push',
            subject: 'jobs',
            payload: {
              job_id: 'job-est',
              status: 'running',
              change,
              updated_at: '2024-01-01T10:10:00Z',
            },
            seq: 1,
          })
        })

        await waitFor(() => expect(fetchMock.mock.calls.length).toBeGreaterThan(before))
        expect(screen.getAllByLabelText('Status: Completed').length).toBeGreaterThan(0)
        expect(screen.queryByLabelText('Status: Running')).not.toBeInTheDocument()
      },
    )

    it('keeps refreshing the list while progress events stream', async () => {
      const job = makeJob({ id: 'job-stream', status: 'running', name: 'Stream Job' })
      fetchMock.mockImplementation(() => Promise.resolve(okJson(makeListResponse([job]))))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('Stream Job'))
      act(() => wsInstance(0).simulateOpen())
      const before = fetchMock.mock.calls.length

      for (let i = 0; i < 6; i++) {
        act(() => {
          wsInstance(0).simulateMessage({
            type: 'push',
            subject: 'jobs',
            payload: {
              job_id: 'job-stream',
              task_id: 'task-stream',
              status: 'running',
              progress: i * 10,
              updated_at: '2024-01-01T10:10:00Z',
            },
            seq: i + 1,
          })
        })
        await act(async () => {
          await vi.advanceTimersByTimeAsync(2_000)
        })
      }
      await act(async () => {
        await vi.advanceTimersByTimeAsync(100)
      })

      expect(fetchMock.mock.calls.length - before).toBeGreaterThanOrEqual(2)
    })

    it('ignores JobEvents for jobs not in the current list', async () => {
      const job = makeJob({ id: 'job-visible', status: 'running', name: 'Visible Job' })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))
      fetchMock.mockResolvedValue(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('Visible Job'))

      // Event is for a different job — should not cause errors or state changes
      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: {
            job_id: 'job-not-in-list',
            status: 'completed',
            updated_at: '2024-01-01T10:10:00Z',
          },
          seq: 1,
        })
      })

      // Visible job's badge should remain Running
      expect(screen.getAllByLabelText('Status: Running').length).toBeGreaterThan(0)
    })

    it('updates task progress when a TaskEvent with a known previous status arrives', async () => {
      const job = makeJob({
        id: 'job-progress',
        status: 'running',
        task_counts: {
          total: 5,
          pending: 0,
          ready: 0,
          assigned: 0,
          running: 2,
          succeeded: 3,
          failed: 0,
          canceled: 0,
        },
      })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))
      fetchMock.mockResolvedValue(okJson(makeListResponse([job])))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('3/5'))

      act(() => {
        wsInstance(0).simulateOpen()
        // First event: seed the task status (running)
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: {
            job_id: 'job-progress',
            task_id: 'task-1',
            status: 'running',
            updated_at: '2024-01-01T10:05:00Z',
          },
          seq: 1,
        })
        // Second event: task transitions running → succeeded
        wsInstance(0).simulateMessage({
          type: 'push',
          subject: 'jobs',
          payload: {
            job_id: 'job-progress',
            task_id: 'task-1',
            status: 'succeeded',
            updated_at: '2024-01-01T10:06:00Z',
          },
          seq: 2,
        })
      })

      // After the delta: succeeded goes from 3→4, running goes from 2→1, done = 4/5
      await waitFor(() => expect(screen.getByText('4/5')).toBeInTheDocument())
    })
  })

  // ── Last-updated timestamp ──────────────────────────────────────────

  describe('last-updated timestamp', () => {
    it('shows a last-updated label after data loads', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByText(/Updated/))
      expect(screen.getByText(/Updated/)).toBeInTheDocument()
    })
  })

  // ── Manual refresh ───────────────────────────────────────────────────

  describe('manual refresh button', () => {
    it('renders a Refresh button', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('button', { name: 'Refresh jobs' }))
      expect(screen.getByRole('button', { name: 'Refresh jobs' })).toBeInTheDocument()
    })

    it('clicking Refresh triggers a re-fetch of the jobs list', async () => {
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('button', { name: 'Refresh jobs' }))

      const callsBefore = fetchMock.mock.calls.length
      fireEvent.click(screen.getByRole('button', { name: 'Refresh jobs' }))

      await waitFor(() => {
        expect(fetchMock.mock.calls.length).toBeGreaterThan(callsBefore)
      })
    })
  })

  // ── Per-row and bulk delete ───────────────────────────────────────────

  describe('per-row and bulk delete', () => {
    /**
     * Render the job list seeded with a single completed job (id "job-1",
     * name "job-1") and wait for the name link to appear.  Using status
     * "completed" avoids rendering a Cancel button so /^cancel$/i queries are
     * unambiguous.  We wait for `getByRole('link', { name: 'job-1' })` rather
     * than `getByText('job-1')` because RTL's getByText matches the IdCell
     * span's direct text node too (it only checks direct child text nodes, not
     * the concatenated textContent of the whole subtree).
     */
    async function renderJobList(overrides: Partial<Job> = {}) {
      const job = makeJob({ id: 'job-1', name: 'job-1', status: 'completed', ...overrides })
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([job])))
      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('link', { name: 'job-1' }))
    }

    /** Fire a WS push event on the given subject via the first MockWebSocket. */
    function emitWsEvent(subject: string, payload: unknown) {
      act(() => {
        wsInstance(0).simulateOpen()
        wsInstance(0).simulateMessage({ type: 'push', subject, payload, seq: 1 })
      })
    }

    it('deletes a job after confirmation', async () => {
      await renderJobList()
      // Mock the DELETE response and the subsequent invalidation re-fetch.
      fetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }))
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      fireEvent.click(screen.getByRole('button', { name: /delete job job-1/i }))
      expect(screen.getByRole('dialog', { name: /confirm delete/i })).toBeInTheDocument()

      fireEvent.click(screen.getByRole('button', { name: /^delete$/i }))

      await waitFor(() => {
        expect(fetchMock).toHaveBeenCalledWith(
          expect.stringContaining('/jobs/job-1'),
          expect.objectContaining({ method: 'DELETE' }),
        )
      })
    })

    it('cancel in the confirm dialog aborts the delete', async () => {
      await renderJobList()

      fireEvent.click(screen.getByRole('button', { name: /delete job job-1/i }))
      expect(screen.getByRole('dialog', { name: /confirm delete/i })).toBeInTheDocument()

      fireEvent.click(screen.getByRole('button', { name: /^cancel$/i }))
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()

      expect(fetchMock).not.toHaveBeenCalledWith(
        expect.stringContaining('/jobs/job-1'),
        expect.objectContaining({ method: 'DELETE' }),
      )
    })

    it('drops a row on a job removed WS event', async () => {
      await renderJobList()
      // Use the name link (role="link") to be unambiguous — the IdCell also has
      // a direct text node 'job-1' which confuses queryByText.
      expect(screen.getByRole('link', { name: 'job-1' })).toBeInTheDocument()

      emitWsEvent('jobs', {
        job_id: 'job-1',
        status: 'removed',
        updated_at: new Date().toISOString(),
      })

      await waitFor(() =>
        expect(screen.queryByRole('link', { name: 'job-1' })).not.toBeInTheDocument(),
      )
    })

    it('bulk delete selected confirms and deletes the job', async () => {
      await renderJobList()
      fetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }))
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))

      fireEvent.click(screen.getByLabelText('Select job job-1'))
      expect(screen.getByText('1 selected')).toBeInTheDocument()

      fireEvent.click(screen.getByRole('button', { name: /delete selected/i }))
      expect(screen.getByRole('dialog', { name: /confirm delete/i })).toBeInTheDocument()

      fireEvent.click(screen.getByRole('button', { name: /^delete$/i }))

      await waitFor(() => {
        expect(fetchMock).toHaveBeenCalledWith(
          expect.stringContaining('/jobs/job-1'),
          expect.objectContaining({ method: 'DELETE' }),
        )
      })
    })
  })

  // ── Bulk retry ────────────────────────────────────────────────────────────────

  describe('bulk retry', () => {
    function counts(overrides: Partial<TaskCounts> = {}): TaskCounts {
      return {
        total: 0,
        pending: 0,
        ready: 0,
        assigned: 0,
        running: 0,
        succeeded: 0,
        failed: 0,
        canceled: 0,
        ...overrides,
      }
    }

    function renderJobList(jobs: Job[]) {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse(jobs)))
      render(<JobList />, { wrapper: Wrapper })
    }

    it('bulk-retries selected retryable jobs', async () => {
      const user = userEvent.setup()
      renderJobList([
        makeJob({ id: 'jf', name: 'F', status: 'failed', task_counts: counts({ failed: 1 }) }),
        makeJob({ id: 'jc', name: 'C', status: 'canceled', task_counts: counts({ canceled: 1 }) }),
      ])
      fetchMock.mockResolvedValue(okJson({ job_id: 'x', retried: 1 }))

      await waitFor(() => screen.getByRole('checkbox', { name: /Select job F/i }))

      await user.click(screen.getByRole('checkbox', { name: /Select job F/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select job C/i }))

      await user.click(screen.getByRole('button', { name: /Retry selected \(2\)/i }))

      await waitFor(() => {
        expect(fetchMock).toHaveBeenCalledWith(
          expect.stringContaining('/jobs/jf/retry'),
          expect.objectContaining({ method: 'POST' }),
        )
      })
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining('/jobs/jc/retry'),
        expect.objectContaining({ method: 'POST' }),
      )
    })

    it('select-all includes retryable (terminal) jobs', async () => {
      const user = userEvent.setup()
      renderJobList([
        makeJob({ id: 'jf', name: 'F', status: 'failed', task_counts: counts({ failed: 1 }) }),
      ])

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))
      expect(screen.getByRole('checkbox', { name: /Select job F/i })).toBeChecked()
    })
  })

  // ── Bulk pause and resume ─────────────────────────────────────────────────────

  describe('bulk pause and resume', () => {
    function renderJobList(jobs: Job[]) {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse(jobs)))
      render(<JobList />, { wrapper: Wrapper })
    }

    /** PATCH bodies sent to /jobs/{id}, keyed by job id. */
    function patchedActions(): Record<string, unknown> {
      const out: Record<string, unknown> = {}
      for (const [url, init] of fetchMock.mock.calls) {
        if (typeof url !== 'string' || init?.method !== 'PATCH') continue
        const id = url.split('/jobs/')[1] ?? ''
        out[id] = (JSON.parse(init.body as string) as { action: unknown }).action
      }
      return out
    }

    const MIXED = [
      makeJob({ id: 'jr', name: 'Running', status: 'running' }),
      makeJob({ id: 'jp', name: 'Pending', status: 'pending' }),
      makeJob({ id: 'jz', name: 'Paused', status: 'paused' }),
    ]

    it('counts only the selected jobs each action applies to', async () => {
      const user = userEvent.setup()
      renderJobList(MIXED)

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))

      expect(screen.getByRole('button', { name: 'Pause selected (2)' })).toBeEnabled()
      expect(screen.getByRole('button', { name: 'Resume selected (1)' })).toBeEnabled()
    })

    it('pauses only the selected pending and running jobs', async () => {
      const user = userEvent.setup()
      renderJobList(MIXED)
      fetchMock.mockResolvedValue(okJson(makeJob({ status: 'paused' })))

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('button', { name: 'Pause selected (2)' }))

      await waitFor(() => {
        expect(patchedActions()).toEqual({ jr: 'pause', jp: 'pause' })
      })
    })

    it('resumes only the selected paused jobs', async () => {
      const user = userEvent.setup()
      renderJobList(MIXED)
      fetchMock.mockResolvedValue(okJson(makeJob({ status: 'pending' })))

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('button', { name: 'Resume selected (1)' }))

      await waitFor(() => {
        expect(patchedActions()).toEqual({ jz: 'resume' })
      })
    })

    it('disables Pause when no selected job can be paused, and Resume likewise', async () => {
      const user = userEvent.setup()
      renderJobList(MIXED)

      await waitFor(() => screen.getByRole('checkbox', { name: /Select job Paused/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select job Paused/i }))
      expect(screen.getByRole('button', { name: 'Pause selected (0)' })).toBeDisabled()
      expect(screen.getByRole('button', { name: 'Resume selected (1)' })).toBeEnabled()

      await user.click(screen.getByRole('checkbox', { name: /Select job Paused/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select job Running/i }))
      expect(screen.getByRole('button', { name: 'Pause selected (1)' })).toBeEnabled()
      expect(screen.getByRole('button', { name: 'Resume selected (0)' })).toBeDisabled()
    })

    it('offers Pause for a blocked job', async () => {
      const user = userEvent.setup()
      renderJobList([makeJob({ id: 'jb', name: 'Blocked', status: 'blocked' })])

      await waitFor(() => screen.getByRole('checkbox', { name: /Select job Blocked/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select job Blocked/i }))
      expect(screen.getByRole('button', { name: 'Pause selected (1)' })).toBeEnabled()
    })

    it('keeps going past a failed pause and reports it', async () => {
      const user = userEvent.setup()
      renderJobList(MIXED)
      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({ status: 409, title: 'job cannot be paused in its current state' }),
          { status: 409, headers: { 'Content-Type': 'application/problem+json' } },
        ),
      )
      fetchMock.mockResolvedValue(okJson(makeJob({ status: 'paused' })))

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('button', { name: 'Pause selected (2)' }))

      await waitFor(() => {
        expect(patchedActions()).toEqual({ jr: 'pause', jp: 'pause' })
      })
      expect(await screen.findByText(/Pause failed for 1 of 2 jobs/i)).toBeInTheDocument()
    })
  })

  // ── Bulk action failures ──────────────────────────────────────────────────────

  describe('bulk action failures', () => {
    function problem(status: number, detail: string): Response {
      return new Response(JSON.stringify({ type: 'about:blank', title: 'Error', status, detail }), {
        status,
        headers: { 'Content-Type': 'application/problem+json' },
      })
    }

    /**
     * Serve the job list for every GET and answer each mutation from `answer`,
     * so invalidation refetches never consume a mutation's response.
     */
    function serve(jobs: Job[], answer: (url: string, method: string) => Response) {
      fetchMock.mockImplementation((input, init) => {
        const url = typeof input === 'string' ? input : input.toString()
        const method = init?.method ?? 'GET'
        if (method === 'GET') return Promise.resolve(okJson(makeListResponse(jobs)))
        return Promise.resolve(answer(url, method))
      })
      render(<JobList />, { wrapper: Wrapper })
    }

    const RETRYABLE: TaskCounts = {
      total: 1,
      pending: 0,
      ready: 0,
      assigned: 0,
      running: 0,
      succeeded: 0,
      failed: 1,
      canceled: 0,
    }

    it('reports a cancel that fails before a later one succeeds', async () => {
      const user = userEvent.setup()
      serve(
        [
          makeJob({ id: 'j1', name: 'Job 1', status: 'running' }),
          makeJob({ id: 'j2', name: 'Job 2', status: 'running' }),
        ],
        (url) =>
          url.includes('/jobs/j1/')
            ? problem(409, 'job already completed')
            : new Response(null, { status: 204 }),
      )

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('button', { name: 'Cancel selected (2)' }))

      expect(
        await screen.findByText('Cancel failed for 1 of 2 jobs: job already completed'),
      ).toBeInTheDocument()
    })

    it('reports a retry that fails before a later one succeeds', async () => {
      const user = userEvent.setup()
      serve(
        [
          makeJob({ id: 'j1', name: 'Job 1', status: 'failed', task_counts: RETRYABLE }),
          makeJob({ id: 'j2', name: 'Job 2', status: 'failed', task_counts: RETRYABLE }),
        ],
        (url) =>
          url.includes('/jobs/j1/') ? problem(500, 'boom') : okJson({ job_id: 'j2', retried: 1 }),
      )

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('button', { name: 'Retry selected (2)' }))

      expect(await screen.findByText('Retry failed for 1 of 2 jobs: boom')).toBeInTheDocument()
    })

    it('reports a delete that fails before a later one succeeds', async () => {
      const user = userEvent.setup()
      serve(
        [
          makeJob({ id: 'j1', name: 'Job 1', status: 'failed', task_counts: RETRYABLE }),
          makeJob({ id: 'j2', name: 'Job 2', status: 'failed', task_counts: RETRYABLE }),
        ],
        (url) =>
          url.endsWith('/jobs/j1')
            ? problem(500, 'disk full')
            : new Response(null, { status: 204 }),
      )

      await waitFor(() => screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('checkbox', { name: /Select all/i }))
      await user.click(screen.getByRole('button', { name: 'Delete selected (2)' }))
      await user.click(screen.getByRole('button', { name: /^delete$/i }))

      expect(
        await screen.findByText('Delete failed for 1 of 2 jobs: disk full'),
      ).toBeInTheDocument()
    })

    it('reports a single-row failure without a count', async () => {
      const user = userEvent.setup()
      serve([makeJob({ id: 'j1', name: 'Job 1', status: 'running' })], () =>
        problem(409, 'job already completed'),
      )

      await user.click(await screen.findByRole('button', { name: 'Cancel job Job 1' }))

      expect(await screen.findByText('Cancel failed: job already completed')).toBeInTheDocument()
    })

    it("keeps one action's failure when a different action later succeeds", async () => {
      const user = userEvent.setup()
      serve(
        [
          makeJob({ id: 'j1', name: 'Job 1', status: 'running' }),
          makeJob({ id: 'j2', name: 'Job 2', status: 'failed', task_counts: RETRYABLE }),
        ],
        (url) =>
          url.includes('/cancel') ? problem(409, 'nope') : okJson({ job_id: 'j2', retried: 1 }),
      )

      await user.click(await screen.findByRole('button', { name: 'Cancel job Job 1' }))
      expect(await screen.findByText('Cancel failed: nope')).toBeInTheDocument()

      await user.click(screen.getByRole('button', { name: 'Retry job Job 2' }))
      await waitFor(() => {
        expect(fetchMock).toHaveBeenCalledWith(
          expect.stringContaining('/jobs/j2/retry'),
          expect.objectContaining({ method: 'POST' }),
        )
      })
      expect(screen.getByText('Cancel failed: nope')).toBeInTheDocument()
    })

    it("clears an action's failure when that action next succeeds", async () => {
      const user = userEvent.setup()
      let calls = 0
      serve([makeJob({ id: 'j1', name: 'Job 1', status: 'running' })], () =>
        ++calls === 1 ? problem(500, 'flaky') : okJson(makeJob({ id: 'j1', status: 'paused' })),
      )

      await user.click(await screen.findByRole('checkbox', { name: /Select job Job 1/i }))
      await user.click(screen.getByRole('button', { name: 'Pause selected (1)' }))
      expect(await screen.findByText('Pause failed: flaky')).toBeInTheDocument()

      await user.click(screen.getByRole('checkbox', { name: /Select job Job 1/i }))
      await user.click(screen.getByRole('button', { name: 'Pause selected (1)' }))
      await waitFor(() => expect(screen.queryByText(/Pause failed/)).not.toBeInTheDocument())
    })
  })

  // ── Pagination ────────────────────────────────────────────────────────────────

  describe('pagination', () => {
    it('renders pagination when results exceed one page', async () => {
      const jobs = Array.from({ length: 50 }, (_, i) =>
        makeJob({ id: `job-pg${i}`, name: `Job ${i}` }),
      )
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse(jobs, 120)))
      render(<JobList />, { wrapper: Wrapper })
      expect(await screen.findByLabelText('Pagination')).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Page 2' })).toBeInTheDocument()
    })

    it('does not render pagination when total is 0', async () => {
      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([])))
      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByText('No jobs found.'))
      expect(screen.queryByLabelText('Pagination')).not.toBeInTheDocument()
    })
  })

  // ── Search label ──────────────────────────────────────────────────────────────

  describe('search label', () => {
    it('typing in the search box and waiting 300ms issues a request with search param', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      fetchMock.mockResolvedValue(okJson(makeListResponse([])))

      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByLabelText('Search jobs'))

      await user.type(screen.getByLabelText('Search jobs'), 'foo')
      act(() => vi.advanceTimersByTime(350))

      await waitFor(
        () => {
          const calls = fetchMock.mock.calls.flat() as string[]
          expect(
            calls.some((u) => typeof u === 'string' && (u as string).includes('search=foo')),
          ).toBe(true)
        },
        { timeout: 3000 },
      )
    })
  })

  // ── Per-row pause and resume ──────────────────────────────────────────────────

  describe('per-row pause and resume', () => {
    /** The PATCH request sent to /jobs/{id}, or undefined when none was sent. */
    function patchFor(id: string): { action: unknown } | undefined {
      for (const [url, init] of fetchMock.mock.calls) {
        if (typeof url === 'string' && url.endsWith(`/jobs/${id}`) && init?.method === 'PATCH') {
          return JSON.parse(init.body as string) as { action: unknown }
        }
      }
      return undefined
    }

    it('offers Pause for pending and running jobs and Resume for paused ones', async () => {
      fetchMock.mockResolvedValueOnce(
        okJson(
          makeListResponse([
            makeJob({ id: 'jr', name: 'Running', status: 'running' }),
            makeJob({ id: 'jp', name: 'Pending', status: 'pending' }),
            makeJob({ id: 'jz', name: 'Paused', status: 'paused' }),
          ]),
        ),
      )
      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('link', { name: 'Running' }))
      expect(screen.getByRole('button', { name: 'Pause job Running' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Pause job Pending' })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: 'Resume job Paused' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Resume job Running' })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Pause job Paused' })).not.toBeInTheDocument()
    })

    it.each(['completed', 'failed', 'canceled'] as const)(
      'offers neither Pause nor Resume for a %s job',
      async (status) => {
        fetchMock.mockResolvedValueOnce(
          okJson(makeListResponse([makeJob({ name: 'Idle', status })])),
        )
        render(<JobList />, { wrapper: Wrapper })

        await waitFor(() => screen.getByRole('link', { name: 'Idle' }))
        expect(screen.queryByRole('button', { name: 'Pause job Idle' })).not.toBeInTheDocument()
        expect(screen.queryByRole('button', { name: 'Resume job Idle' })).not.toBeInTheDocument()
      },
    )

    it('offers Pause but not Resume for a blocked job', async () => {
      fetchMock.mockResolvedValueOnce(
        okJson(makeListResponse([makeJob({ name: 'Waiting', status: 'blocked' })])),
      )
      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('link', { name: 'Waiting' }))
      expect(screen.getByRole('button', { name: 'Pause job Waiting' })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Resume job Waiting' })).not.toBeInTheDocument()
    })

    it('pauses the job when Pause is clicked', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      fetchMock.mockResolvedValueOnce(
        okJson(makeListResponse([makeJob({ id: 'jr', name: 'Running', status: 'running' })])),
      )
      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('button', { name: 'Pause job Running' }))
      fetchMock.mockResolvedValue(okJson(makeJob({ id: 'jr', status: 'paused' })))

      await user.click(screen.getByRole('button', { name: 'Pause job Running' }))

      await waitFor(() => expect(patchFor('jr')).toEqual({ action: 'pause' }))
    })

    it('resumes the job when Resume is clicked', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      fetchMock.mockResolvedValueOnce(
        okJson(makeListResponse([makeJob({ id: 'jz', name: 'Paused', status: 'paused' })])),
      )
      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('button', { name: 'Resume job Paused' }))
      fetchMock.mockResolvedValue(okJson(makeJob({ id: 'jz', status: 'pending' })))

      await user.click(screen.getByRole('button', { name: 'Resume job Paused' }))

      await waitFor(() => expect(patchFor('jz')).toEqual({ action: 'resume' }))
    })

    it('reports a failed pause', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })
      fetchMock.mockResolvedValueOnce(
        okJson(makeListResponse([makeJob({ id: 'jr', name: 'Running', status: 'running' })])),
      )
      render(<JobList />, { wrapper: Wrapper })
      await waitFor(() => screen.getByRole('button', { name: 'Pause job Running' }))
      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({ status: 409, title: 'job cannot be paused in its current state' }),
          { status: 409, headers: { 'Content-Type': 'application/problem+json' } },
        ),
      )

      await user.click(screen.getByRole('button', { name: 'Pause job Running' }))

      expect(await screen.findByText(/Pause failed/i)).toBeInTheDocument()
    })

    it('hides Pause and Resume for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValueOnce(
        okJson(
          makeListResponse([
            makeJob({ id: 'jr', name: 'Running', status: 'running' }),
            makeJob({ id: 'jz', name: 'Paused', status: 'paused' }),
          ]),
        ),
      )
      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('link', { name: 'Running' }))
      expect(screen.queryByRole('button', { name: 'Pause job Running' })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: 'Resume job Paused' })).not.toBeInTheDocument()
    })
  })

  // ── Per-row retry ─────────────────────────────────────────────────────────────

  describe('per-row retry', () => {
    /** Build a full TaskCounts with defaults of 0 for unspecified fields. */
    function taskCounts(overrides: Partial<TaskCounts> = {}): TaskCounts {
      return {
        total: 0,
        pending: 0,
        ready: 0,
        assigned: 0,
        running: 0,
        succeeded: 0,
        failed: 0,
        canceled: 0,
        ...overrides,
      }
    }

    it('shows a retry button only for jobs with failed/canceled tasks and calls retry', async () => {
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) })

      const failedJob = makeJob({
        id: 'j-failed',
        name: 'Failed Job',
        status: 'failed',
        task_counts: taskCounts({ total: 2, failed: 2 }),
      })
      const doneJob = makeJob({
        id: 'j-ok',
        name: 'Done Job',
        status: 'completed',
        task_counts: taskCounts({ total: 3, succeeded: 3 }),
      })

      fetchMock.mockResolvedValueOnce(okJson(makeListResponse([failedJob, doneJob])))
      render(<JobList />, { wrapper: Wrapper })

      await waitFor(() => screen.getByRole('link', { name: 'Failed Job' }))

      expect(screen.getByRole('button', { name: /Retry job Failed Job/i })).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /Retry job Done Job/i })).not.toBeInTheDocument()

      // Mock retry POST response and subsequent invalidation re-fetch
      fetchMock.mockResolvedValueOnce(okJson({ job_id: 'j-failed', retried: 2 }))
      fetchMock.mockResolvedValue(okJson(makeListResponse([failedJob, doneJob])))

      await user.click(screen.getByRole('button', { name: /Retry job Failed Job/i }))

      await waitFor(() => {
        expect(fetchMock).toHaveBeenCalledWith(
          expect.stringContaining('/jobs/j-failed/retry'),
          expect.objectContaining({ method: 'POST' }),
        )
      })
    })
  })
})
