// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Routes, Route } from 'react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactElement } from 'react'
import { ToastProvider } from '@/components/Toast'
import { WebSocketProvider } from '@/ws/context'
import type { Label, Principal } from '@/api/types'
import ProductSubmit from './ProductSubmit'
import { ApiError } from '@/api/client'

// ── Auth mock ─────────────────────────────────────────────────────────────────
// ProductSubmit reads useAuth() to gate the Owner field behind 'jobs.submit_as'.
// Mock the auth context directly (as JobList.test.tsx/Admin.test.tsx do) and
// default every test to an operator principal so tests that don't care about
// the Owner field still see it.

const OPERATOR_PRINCIPAL: Principal = {
  subject: 'u-operator',
  display_name: 'Operator',
  roles: ['operator'],
  kind: 'user',
  permissions: OPERATOR_PERMISSIONS,
}

vi.mock('@/auth/context', () => ({
  useAuth: vi.fn(() => ({ principal: OPERATOR_PRINCIPAL, status: 'authed', refresh: () => {} })),
}))
import { useAuth } from '@/auth/context'
import { OPERATOR_PERMISSIONS, USER_PERMISSIONS } from '@/test/principals'
import type { Permission } from '@/auth/policy'
import { labelChip } from '@/test/labelChip'

const submitMock = vi.fn().mockResolvedValue({ id: 'job-1' })
const navigateMock = vi.fn()

// Parameter data lives in mutable hoisted state so a test can simulate the
// product being edited (its parsed parameters changing) between renders.
const h = vi.hoisted(() => {
  const sceneParam = (def: string | null) => ({
    name: 'Scene',
    type: 'PATH' as const,
    description: '',
    default: def,
    allowed_values: null,
    min_value: null,
    max_value: null,
    min_length: null,
    max_length: null,
    object_type: 'FILE',
    data_flow: '',
    user_interface: null,
    file_filters: [],
    file_filter_default: null,
  })
  const internalParam = () => ({
    name: 'InternalPath',
    type: 'PATH' as const,
    description: '',
    default: '/internal/default',
    allowed_values: null,
    min_value: null,
    max_value: null,
    min_length: null,
    max_length: null,
    object_type: 'FILE',
    data_flow: '',
    user_interface: {
      control: 'HIDDEN' as const,
      label: '',
      group_label: '',
      decimals: null,
    },
    file_filters: [],
    file_filter_default: null,
  })
  const defaultParams = () => [sceneParam(null), internalParam()]
  const makeJob = (overrides: Partial<Record<string, unknown>> = {}) => ({
    id: 'job-a',
    farm_id: 'f1',
    queue_id: 'q1',
    name: 'Upstream A',
    owner: 'user',
    submitter: 'user',
    priority: 50,
    status: 'running',
    template_format: 'yaml',
    failed_attempts: 0,
    created_at: '2024-01-01T00:00:00Z',
    updated_at: '2024-01-01T00:00:00Z',
    ...overrides,
  })
  return {
    sceneParam,
    internalParam,
    defaultParams,
    makeJob,
    state: {
      defaultLabels: [] as Label[],
      labels: [] as Label[],
      params: defaultParams(),
      jobs: [makeJob()],
      productError: null as unknown,
      paramsError: null as unknown,
      farmsCalls: [] as unknown[],
    },
  }
})

vi.mock('react-router', async (orig) => ({
  ...(await orig<typeof import('react-router')>()),
  useNavigate: () => navigateMock,
}))

vi.mock('@/api/queries', async (orig) => ({
  ...(await orig<typeof import('@/api/queries')>()),
  useProduct: () => ({
    data: {
      name: 'blender',
      title: 'Blender',
      description: '',
      category: 'rendering',
      version: '1.0',
      source: 'builtin' as const,
      template: '',
      format: 'yaml' as const,
      default_labels: h.state.defaultLabels,
    },
    isLoading: false,
    error: h.state.productError,
  }),
  useLabels: () => ({ data: h.state.labels, isLoading: false, isError: false }),
  useProductParameters: () => ({
    data: h.state.paramsError === null ? h.state.params : undefined,
    isLoading: false,
    error: h.state.paramsError,
  }),
  // The real FarmWithQueues shape is { farm, queues }, not { id, name, queues }.
  useFarmsWithQueues: (...args: unknown[]) => {
    h.state.farmsCalls.push(args)
    return {
      data: [
        {
          farm: {
            id: 'f1',
            name: 'Farm',
            max_concurrent_tasks: 10,
            created_at: '2024-01-01T00:00:00Z',
            updated_at: '2024-01-01T00:00:00Z',
          },
          queues: [
            {
              id: 'q1',
              farm_id: 'f1',
              name: 'Queue',
              priority: 50,
              max_concurrent_tasks: 5,
              paused: false,
              created_at: '2024-01-01T00:00:00Z',
              updated_at: '2024-01-01T00:00:00Z',
            },
          ],
        },
      ],
      isLoading: false,
      error: null,
    }
  },
  useListJobs: () => ({
    data: { items: h.state.jobs, total: h.state.jobs.length, limit: 200, offset: 0 },
    isLoading: false,
    error: null,
  }),
}))

vi.mock('@/api/mutations', async (orig) => ({
  ...(await orig<typeof import('@/api/mutations')>()),
  useSubmitProductJob: () => ({ mutateAsync: submitMock, isPending: false }),
}))

// ── Mock WebSocket ────────────────────────────────────────────────────────────

class MockWebSocket {
  static instances: MockWebSocket[] = []
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3

  readyState = MockWebSocket.CONNECTING
  onopen: ((event: Event) => void) | null = null
  onclose: ((event: CloseEvent) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null
  sentMessages: string[] = []
  url: string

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
}

beforeEach(() => {
  MockWebSocket.instances = []
  vi.stubGlobal('WebSocket', MockWebSocket)
  h.state.defaultLabels = []
  h.state.labels = []
  h.state.productError = null
  h.state.paramsError = null
  h.state.farmsCalls = []
  submitMock.mockClear()
  navigateMock.mockClear()
  // Default every test to an operator principal (holds jobs.submit_as) so the
  // Owner field renders; the gating tests below override via renderWithAuth.
  ;(useAuth as unknown as ReturnType<typeof vi.fn>).mockReturnValue({
    principal: OPERATOR_PRINCIPAL,
    status: 'authed',
    refresh: () => {},
  })
  h.state.params = h.defaultParams()
  h.state.jobs = [h.makeJob()]
  // jsdom uses a null origin by default which blocks localStorage access.
  vi.stubGlobal('localStorage', {
    getItem: vi.fn().mockReturnValue(null),
    setItem: vi.fn(),
    removeItem: vi.fn(),
  })
})

function tree(qc: QueryClient, ui: ReactElement = <ProductSubmit />) {
  return (
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <MemoryRouter initialEntries={['/submit/product/blender']}>
          <WebSocketProvider url="ws://test">
            <Routes>
              <Route path="/submit/product/:name" element={ui} />
            </Routes>
          </WebSocketProvider>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>
  )
}

function renderPage() {
  return render(tree(new QueryClient()))
}

/** Renders `ui` with the mocked useAuth() principal holding `permissions`. */
function renderWithAuth(ui: ReactElement, { permissions }: { permissions: Permission[] }) {
  const principal: Principal = {
    subject: 'u-test',
    display_name: 'Test User',
    roles: [],
    kind: 'user',
    permissions,
  }
  ;(useAuth as unknown as ReturnType<typeof vi.fn>).mockReturnValue({
    principal,
    status: 'authed',
    refresh: () => {},
  })
  return render(tree(new QueryClient(), ui))
}

describe('ProductSubmit', () => {
  it('loads the queue targets without the timing figures', async () => {
    renderPage()
    await screen.findByRole('heading', { level: 1, name: 'sUBMIT' })
    expect(h.state.farmsCalls.length).toBeGreaterThan(0)
    for (const args of h.state.farmsCalls)
      expect(JSON.stringify(args)).not.toContain('includeTiming')
  })

  it('titles the page Submit and names the product in the subtitle', async () => {
    renderPage()
    // PageHeader inverts the title's case for the display font.
    expect(await screen.findByRole('heading', { level: 1, name: 'sUBMIT' })).toBeInTheDocument()
    expect(screen.getByText('Blender', { selector: 'header p' })).toBeInTheDocument()
  })

  it('blocks submit when a required field is empty', async () => {
    renderPage()
    fireEvent.click(screen.getByRole('button', { name: /submit/i }))
    expect(await screen.findByText(/required/i)).toBeInTheDocument()
    expect(submitMock).not.toHaveBeenCalled()
  })

  it('submits with name + parameters and navigates to the job', async () => {
    renderPage()
    fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
    fireEvent.click(screen.getByRole('button', { name: /submit/i }))
    await waitFor(() => expect(submitMock).toHaveBeenCalled())
    const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
    expect(arg).toMatchObject({
      productName: 'blender',
      farmId: 'f1',
      queueId: 'q1',
      parameters: { Scene: '/proj/a.blend' },
    })
    expect(arg.name as string).toMatch(/^Blender /)
    await waitFor(() => expect(navigateMock).toHaveBeenCalledWith('/jobs/job-1'))
  })

  it('omits HIDDEN params from the submitted parameters payload', async () => {
    renderPage()
    fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
    fireEvent.click(screen.getByRole('button', { name: /submit/i }))
    await waitFor(() => expect(submitMock).toHaveBeenCalled())
    const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
    const parameters = arg.parameters as Record<string, string>
    expect(parameters['Scene']).toBe('/proj/a.blend')
    expect(parameters['InternalPath']).toBeUndefined()
  })

  it('re-seeds an untouched field when the product parameters change', async () => {
    h.state.params = [h.sceneParam('/old/scene.blend')]
    const qc = new QueryClient()
    const { rerender } = render(tree(qc))
    expect(await screen.findByLabelText(/Scene/)).toHaveValue('/old/scene.blend')

    // Simulate the product being edited: its parameter default changes.
    h.state.params = [h.sceneParam('/new/scene.blend')]
    rerender(tree(qc))
    await waitFor(() => expect(screen.getByLabelText(/Scene/)).toHaveValue('/new/scene.blend'))
  })

  it('preserves a field the user has edited when parameters change', async () => {
    h.state.params = [h.sceneParam('/old/scene.blend')]
    const qc = new QueryClient()
    const { rerender } = render(tree(qc))
    const input = await screen.findByLabelText(/Scene/)
    fireEvent.change(input, { target: { value: '/user/typed.blend' } })

    h.state.params = [h.sceneParam('/new/scene.blend')]
    rerender(tree(qc))
    await waitFor(() => expect(screen.getByLabelText(/Scene/)).toHaveValue('/user/typed.blend'))
  })

  it('submits retry overrides from the Advanced section', async () => {
    renderPage()
    const summary = screen.getByText(/advanced \(job overrides\)/i)
    const details = summary.closest('details') as HTMLDetailsElement
    expect(details).not.toBeNull()
    expect(details.open).toBe(false) // collapsed by default

    fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
    fireEvent.click(summary) // expand (cosmetic in jsdom; inputs are reachable regardless)
    fireEvent.change(screen.getByLabelText(/max attempts/i), { target: { value: '5' } })
    fireEvent.change(screen.getByLabelText(/failure limit/i), { target: { value: '3' } })
    fireEvent.click(screen.getByRole('button', { name: /submit/i }))

    await waitFor(() => expect(submitMock).toHaveBeenCalled())
    const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
    expect(arg).toMatchObject({ maxAttempts: 5, failureLimit: 3 })
    expect(arg).not.toHaveProperty('retryDelaySeconds') // left blank -> omitted
  })

  describe('Dependencies', () => {
    it('includes dependsOn in the submitted payload when an upstream job is selected', async () => {
      const user = userEvent.setup()
      renderPage()
      const summary = screen.getByText(/advanced \(job overrides\)/i)
      fireEvent.click(summary.closest('details') as HTMLDetailsElement)

      fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
      await user.click(screen.getByRole('checkbox', { name: /Upstream A/ }))
      fireEvent.click(screen.getByRole('button', { name: /submit/i }))

      await waitFor(() => expect(submitMock).toHaveBeenCalled())
      const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
      expect(arg).toMatchObject({ dependsOn: ['job-a'] })
    })

    it('submits paused when Submit paused is ticked', async () => {
      const user = userEvent.setup()
      renderPage()
      fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
      await user.click(screen.getByRole('checkbox', { name: /submit paused/i }))
      fireEvent.click(screen.getByRole('button', { name: /submit/i }))

      await waitFor(() => expect(submitMock).toHaveBeenCalled())
      const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
      expect(arg).toMatchObject({ paused: true })
    })

    it('submits the trimmed note', async () => {
      const user = userEvent.setup()
      renderPage()
      fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
      await user.type(screen.getByRole('textbox', { name: 'Note' }), '  v3  ')
      fireEvent.click(screen.getByRole('button', { name: /submit/i }))

      await waitFor(() => expect(submitMock).toHaveBeenCalled())
      const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
      expect(arg).toMatchObject({ note: 'v3' })
    })

    it('omits a blank note', async () => {
      const user = userEvent.setup()
      renderPage()
      fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
      await user.type(screen.getByRole('textbox', { name: 'Note' }), '   ')
      fireEvent.click(screen.getByRole('button', { name: /submit/i }))

      await waitFor(() => expect(submitMock).toHaveBeenCalled())
      const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
      expect(arg).not.toHaveProperty('note')
    })

    it('omits paused when Submit paused is left unticked', async () => {
      renderPage()
      fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
      fireEvent.click(screen.getByRole('button', { name: /submit/i }))

      await waitFor(() => expect(submitMock).toHaveBeenCalled())
      const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
      expect(arg).not.toHaveProperty('paused')
    })

    it('omits dependsOn when no upstream job is selected', async () => {
      renderPage()
      fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
      fireEvent.click(screen.getByRole('button', { name: /submit/i }))

      await waitFor(() => expect(submitMock).toHaveBeenCalled())
      const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
      expect(arg).not.toHaveProperty('dependsOn')
    })
  })
})

describe('owner field permission gating', () => {
  it('hides the Owner input without jobs.submit_as', () => {
    renderWithAuth(<ProductSubmit />, { permissions: USER_PERMISSIONS })
    expect(screen.queryByLabelText('Owner')).not.toBeInTheDocument()
  })

  it('shows the Owner input with jobs.submit_as', () => {
    renderWithAuth(<ProductSubmit />, { permissions: OPERATOR_PERMISSIONS })
    expect(screen.getByLabelText('Owner')).toBeInTheDocument()
  })

  it('omits owner from the submitted payload without jobs.submit_as', async () => {
    renderWithAuth(<ProductSubmit />, { permissions: USER_PERMISSIONS })
    fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
    fireEvent.click(screen.getByRole('button', { name: /submit/i }))

    await waitFor(() => expect(submitMock).toHaveBeenCalled())
    const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
    expect(arg).not.toHaveProperty('owner')
    expect(arg).toMatchObject({ maySubmitAs: false })
  })
})

describe('ProductSubmit load errors', () => {
  function apiError(status: number, detail: string): ApiError {
    return new ApiError({ type: 'about:blank', title: 'Error', status, detail })
  }

  it("shows the server's reason when the product cannot be loaded", () => {
    h.state.productError = apiError(404, 'product not found')
    renderPage()
    expect(screen.getByRole('alert')).toHaveTextContent(/product not found/)
  })

  // The two requests fail for different reasons and send you to different
  // places, so the message must say which one broke.
  it('names the parameters request when that is what failed', () => {
    h.state.paramsError = apiError(422, 'product template is invalid: yaml: line 3: bad indent')
    renderPage()
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent(/parameters/i)
    expect(alert).toHaveTextContent(/product template is invalid: yaml: line 3: bad indent/)
  })

  it('names the product request when that is what failed', () => {
    h.state.productError = apiError(500, 'failed to get product')
    renderPage()
    expect(screen.getByRole('alert')).toHaveTextContent(/product/i)
    expect(screen.getByRole('alert')).toHaveTextContent(/failed to get product/)
  })

  it('falls back to a generic message when the failure carries no detail', () => {
    h.state.productError = new Error('network down')
    renderPage()
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent(/failed to load/i)
    expect(alert).not.toHaveTextContent(/undefined/)
  })
})

describe('ProductSubmit labels', () => {
  const lighting: Label = { id: 'l-1', name: 'lighting', color: 'amber', description: '' }
  const review: Label = { id: 'l-2', name: 'review', color: 'blue', description: '' }
  const urgent: Label = { id: 'l-3', name: 'urgent', color: 'red', description: '' }

  beforeEach(() => {
    h.state.labels = [lighting, review, urgent]
    h.state.defaultLabels = [lighting]
  })

  it("shows the product's default labels as chips that cannot be removed", () => {
    renderPage()
    const picker = screen.getByRole('group', { name: 'Labels' })
    expect(within(picker).getByText(labelChip('Label: lighting'))).toBeInTheDocument()
    expect(within(picker).getByText('(added by default)')).toBeInTheDocument()
    expect(
      within(picker).queryByRole('button', { name: 'Remove label lighting' }),
    ).not.toBeInTheDocument()
    // A default is not offered again.
    const select = within(picker).getByRole('combobox', { name: 'Add a label' })
    expect(within(select).queryByRole('option', { name: 'lighting' })).not.toBeInTheDocument()
  })

  it('sends only the added label names, not the defaults', async () => {
    const user = userEvent.setup()
    renderPage()
    fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
    const picker = screen.getByRole('group', { name: 'Labels' })
    await user.selectOptions(
      within(picker).getByRole('combobox', { name: 'Add a label' }),
      'urgent',
    )
    await user.click(within(picker).getByRole('button', { name: 'Add label' }))
    fireEvent.click(screen.getByRole('button', { name: /submit/i }))

    await waitFor(() => expect(submitMock).toHaveBeenCalled())
    const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
    expect(arg).toMatchObject({ labels: ['urgent'] })
  })

  it('omits labels when none were added', async () => {
    renderPage()
    fireEvent.change(screen.getByLabelText(/Scene/), { target: { value: '/proj/a.blend' } })
    fireEvent.click(screen.getByRole('button', { name: /submit/i }))

    await waitFor(() => expect(submitMock).toHaveBeenCalled())
    const arg = submitMock.mock.calls[0]?.[0] as Record<string, unknown>
    expect(arg).not.toHaveProperty('labels')
  })

  it('offers no labels field when the farm has none and the product adds none', () => {
    h.state.labels = []
    h.state.defaultLabels = []
    renderPage()
    expect(screen.queryByRole('group', { name: 'Labels' })).not.toBeInTheDocument()
  })

  // The labels push arrives on `jobs` only while some view subscribes to it.
  it('subscribes to jobs while mounted, for live label changes', () => {
    renderPage()
    const ws = MockWebSocket.instances[0]
    if (!ws) throw new Error('no socket')
    ws.simulateOpen()
    const subjects = ws.sentMessages
      .map((m) => JSON.parse(m) as { type: string; subject: string })
      .filter((m) => m.type === 'subscribe')
      .map((m) => m.subject)
    expect(subjects).toContain('jobs')
  })
})
