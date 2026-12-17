// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router'
import { ToastProvider } from '@/components/Toast'
import { WebSocketProvider } from '@/ws/context'
import { LABEL_COLORS, type Label } from '@/api/types'
import LabelList from './LabelList'
import { labelChip } from '@/test/labelChip'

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

  simulateMessage(data: unknown): void {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(data) }))
  }
}

// ── Network boundary ──────────────────────────────────────────────────────────

const urgent: Label = {
  id: 'l-urgent',
  name: 'urgent',
  color: 'red',
  description: 'Due Friday',
  job_count: 3,
  product_count: 2,
}
const beta: Label = {
  id: 'l-beta',
  name: 'Beta',
  color: 'teal',
  description: '',
  job_count: 1,
  product_count: 1,
}

/** The labels GET /labels answers with; a test changes it to model a write. */
let serverLabels: Label[] = []
/** Answers for the next write, by method; absent means 200 with the body echoed. */
let writeResponses: Partial<Record<'POST' | 'PATCH' | 'DELETE', Response>> = {}

interface SentRequest {
  method: string
  path: string
  body: unknown
}
let sent: SentRequest[] = []

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function problem(status: number, detail: string): Response {
  return new Response(JSON.stringify({ type: 'about:blank', title: 'Error', status, detail }), {
    status,
    headers: { 'Content-Type': 'application/problem+json' },
  })
}

const fetchMock = vi.fn<typeof fetch>((input, init) => {
  const url = new URL(String(input), 'http://localhost')
  const method = init?.method ?? 'GET'
  const path = url.pathname.replace(/^\/api\/v1/, '')
  const body = typeof init?.body === 'string' ? (JSON.parse(init.body) as unknown) : undefined
  sent.push({ method, path, body })
  if (method === 'GET' && path === '/labels') return Promise.resolve(json(serverLabels))
  if (method === 'POST' || method === 'PATCH' || method === 'DELETE') {
    const canned = writeResponses[method]
    if (canned) return Promise.resolve(canned)
    if (method === 'DELETE') return Promise.resolve(new Response(null, { status: 204 }))
    return Promise.resolve(json({ id: 'l-new', description: '', ...(body as object) }, 201))
  }
  return Promise.resolve(problem(404, `unexpected ${method} ${path}`))
})

function writes(): SentRequest[] {
  return sent.filter((r) => r.method !== 'GET')
}

beforeEach(() => {
  MockWebSocket.instances = []
  serverLabels = [beta, urgent]
  writeResponses = {}
  sent = []
  fetchMock.mockClear()
  vi.stubGlobal('fetch', fetchMock)
  vi.stubGlobal('WebSocket', MockWebSocket)
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <WebSocketProvider url="ws://test">
          <ToastProvider>
            <LabelList />
          </ToastProvider>
        </WebSocketProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

/** The table row holding the chip of the label named `name`. */
async function row(name: string): Promise<HTMLElement> {
  const chip = await screen.findByText(name, { selector: 'span' })
  const tr = chip.closest('tr')
  if (!tr) throw new Error(`no row for ${name}`)
  return tr
}

// ── Tests ─────────────────────────────────────────────────────────────────────

describe('LabelList', () => {
  it('lists each label with its chip, description and usage counts', async () => {
    renderPage()
    const urgentRow = await row('urgent')
    expect(within(urgentRow).getByText(labelChip('Label: urgent (Due Friday)'))).toBeInTheDocument()
    expect(within(urgentRow).getByRole('cell', { name: 'Due Friday' })).toBeInTheDocument()
    expect(within(urgentRow).getByRole('cell', { name: '3' })).toBeInTheDocument()
    expect(within(urgentRow).getByRole('cell', { name: '2' })).toBeInTheDocument()
    const headers = screen.getAllByRole('columnheader').map((h) => h.textContent)
    expect(headers).toEqual(expect.arrayContaining(['Label', 'Description', 'Jobs', 'Products']))
    expect(screen.getByText('2 labels')).toBeInTheDocument()
  })

  it('keeps the order the server returns, which is by name ignoring case', async () => {
    renderPage()
    await row('urgent')
    const table = screen.getByRole('table', { name: 'Labels' })
    const names = within(table)
      .getAllByText(labelChip(/^Label: /))
      .map((chip) => chip.textContent)
    expect(names).toEqual(['Label: Beta', 'Label: urgent (Due Friday)'])
  })

  it('shows a dash when the server sends no counts', async () => {
    serverLabels = [{ id: 'l1', name: 'plain', color: 'gray', description: '' }]
    renderPage()
    const r = await row('plain')
    expect(within(r).getAllByRole('cell', { name: '—' })).toHaveLength(2)
  })

  it('shows an empty state when there are no labels', async () => {
    serverLabels = []
    renderPage()
    expect(await screen.findByText(/no labels yet/i)).toBeInTheDocument()
  })

  it('shows an error banner when the list fails to load', async () => {
    fetchMock.mockImplementationOnce(() => Promise.resolve(problem(500, 'store down')))
    renderPage()
    const banner = await screen.findByRole('alert')
    expect(banner).toHaveTextContent(/failed to load labels/i)
    expect(banner).toHaveTextContent('store down')
  })

  // A job's labels changing moves the usage counts; other job pushes do not.
  it("refetches the labels when a job's labels change", async () => {
    renderPage()
    await row('urgent')
    const ws = MockWebSocket.instances[0]
    if (!ws) throw new Error('no socket')
    act(() => ws.simulateOpen())
    const subjects = ws.sentMessages
      .map((m) => JSON.parse(m) as { type: string; subject: string })
      .filter((m) => m.type === 'subscribe')
      .map((m) => m.subject)
    expect(subjects).toContain('jobs')
    const gets = () => sent.filter((r) => r.method === 'GET' && r.path === '/labels').length
    const before = gets()
    const job = { job_id: 'j1', status: 'running', updated_at: '' }
    act(() => ws.simulateMessage({ type: 'push', subject: 'jobs', payload: job, seq: 1 }))
    act(() =>
      ws.simulateMessage({
        type: 'push',
        subject: 'jobs',
        payload: { ...job, change: 'note' },
        seq: 2,
      }),
    )
    expect(gets()).toBe(before)
    act(() =>
      ws.simulateMessage({
        type: 'push',
        subject: 'jobs',
        payload: { ...job, change: 'labels' },
        seq: 3,
      }),
    )
    await waitFor(() => expect(gets()).toBeGreaterThan(before))
  })

  describe('color picker', () => {
    async function openCreate() {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))
      return user
    }

    it('offers the 13 palette colors as a radio group, each named by its key', async () => {
      await openCreate()
      const group = screen.getByRole('radiogroup', { name: 'Color' })
      const radios = within(group).getAllByRole('radio')
      expect(radios.map((r) => r.getAttribute('aria-label'))).toEqual([...LABEL_COLORS])
      for (const key of LABEL_COLORS) {
        expect(within(group).getByRole('radio', { name: key })).toBeInTheDocument()
      }
      // Each swatch shows its color as a chip.
      expect(within(group).getAllByText(/^[a-z]+$/)).toHaveLength(13)
      expect(within(group).getByRole('radio', { name: 'gray' })).toBeChecked()
    })

    it('moves the choice with the arrow keys', async () => {
      const user = await openCreate()
      const group = screen.getByRole('radiogroup', { name: 'Color' })
      await user.click(within(group).getByRole('radio', { name: 'teal' }))
      await user.keyboard('{ArrowRight}')
      expect(within(group).getByRole('radio', { name: 'cyan' })).toBeChecked()
      expect(within(group).getByRole('radio', { name: 'cyan' })).toHaveFocus()
      await user.keyboard('{ArrowLeft}{ArrowLeft}')
      expect(within(group).getByRole('radio', { name: 'green' })).toBeChecked()
    })
  })

  describe('create', () => {
    it('posts the name, color and description and shows the new chip', async () => {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))

      const form = screen.getByRole('form', { name: 'New label' })
      await user.type(within(form).getByLabelText('Name'), 'hero-shot')
      await user.click(within(form).getByRole('radio', { name: 'blue' }))
      await user.type(within(form).getByLabelText(/description/i), 'Client favourite')

      const created: Label = {
        id: 'l-new',
        name: 'hero-shot',
        color: 'blue',
        description: 'Client favourite',
        job_count: 0,
        product_count: 0,
      }
      serverLabels = [beta, created, urgent]
      await user.click(within(form).getByRole('button', { name: 'Create label' }))

      await waitFor(() =>
        expect(writes()).toEqual([
          {
            method: 'POST',
            path: '/labels',
            body: { name: 'hero-shot', color: 'blue', description: 'Client favourite' },
          },
        ]),
      )
      const newRow = await row('hero-shot')
      expect(
        within(newRow).getByText(labelChip('Label: hero-shot (Client favourite)')),
      ).toBeInTheDocument()
      expect(screen.queryByRole('form', { name: 'New label' })).not.toBeInTheDocument()
    })

    it('shows the 409 detail when the name is taken, and keeps the form', async () => {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))
      const form = screen.getByRole('form', { name: 'New label' })
      await user.type(within(form).getByLabelText('Name'), 'URGENT')
      writeResponses.POST = problem(409, 'a label named "urgent" already exists')
      await user.click(within(form).getByRole('button', { name: 'Create label' }))

      const banner = await within(form).findByRole('alert')
      expect(banner).toHaveTextContent('a label named "urgent" already exists')
      expect(within(form).getByLabelText('Name')).toHaveValue('URGENT')
    })

    it('shows the 400 detail the server gives', async () => {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))
      const form = screen.getByRole('form', { name: 'New label' })
      await user.type(within(form).getByLabelText('Name'), 'ok')
      writeResponses.POST = problem(400, 'description must not contain control characters')
      await user.click(within(form).getByRole('button', { name: 'Create label' }))
      expect(await within(form).findByRole('alert')).toHaveTextContent(
        'description must not contain control characters',
      )
    })

    it('checks the name format before sending', async () => {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))
      const form = screen.getByRole('form', { name: 'New label' })
      const create = within(form).getByRole('button', { name: 'Create label' })
      expect(create).toBeDisabled()

      const name = within(form).getByLabelText('Name')
      await user.type(name, 'two words')
      expect(name).toHaveAttribute('aria-invalid', 'true')
      expect(name).toHaveAccessibleDescription(/letter or digit/i)
      expect(create).toBeDisabled()

      await user.clear(name)
      await user.type(name, 'v1.2_final-cut')
      expect(name).toHaveAttribute('aria-invalid', 'false')
      expect(create).toBeEnabled()
      expect(writes()).toEqual([])
    })

    it('caps the description at 200 characters', async () => {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))
      const form = screen.getByRole('form', { name: 'New label' })
      expect(within(form).getByLabelText(/description/i)).toHaveAttribute('maxlength', '200')
      expect(within(form).getByLabelText('Name')).toHaveAttribute('maxlength', '32')
    })

    // The server refuses control characters, a line break included.
    it('submits on Enter in the description, which stays one line', async () => {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))
      const form = screen.getByRole('form', { name: 'New label' })
      await user.type(within(form).getByLabelText('Name'), 'wip')
      await user.type(within(form).getByLabelText(/description/i), 'Not final{Enter}')
      await waitFor(() =>
        expect(writes()).toEqual([
          {
            method: 'POST',
            path: '/labels',
            body: { name: 'wip', color: 'gray', description: 'Not final' },
          },
        ]),
      )
    })

    it('closes the form on Cancel without sending anything', async () => {
      const user = userEvent.setup()
      renderPage()
      await row('urgent')
      await user.click(screen.getByRole('button', { name: '+ New label' }))
      const form = screen.getByRole('form', { name: 'New label' })
      await user.click(within(form).getByRole('button', { name: 'Cancel' }))
      expect(screen.queryByRole('form', { name: 'New label' })).not.toBeInTheDocument()
      expect(screen.getByRole('button', { name: '+ New label' })).toHaveFocus()
      expect(writes()).toEqual([])
    })
  })

  describe('edit', () => {
    it('edits a label in its row and sends only what changed', async () => {
      const user = userEvent.setup()
      renderPage()
      await user.click(
        within(await row('urgent')).getByRole('button', { name: 'Edit label urgent' }),
      )

      const form = screen.getByRole('form', { name: 'Edit label urgent' })
      expect(within(form).getByLabelText('Name')).toHaveValue('urgent')
      expect(within(form).getByRole('radio', { name: 'red' })).toBeChecked()
      expect(within(form).getByLabelText(/description/i)).toHaveValue('Due Friday')

      await user.click(within(form).getByRole('radio', { name: 'orange' }))
      const description = within(form).getByLabelText(/description/i)
      await user.clear(description)
      await user.type(description, 'Due Monday')
      serverLabels = [beta, { ...urgent, color: 'orange', description: 'Due Monday' }]
      await user.click(within(form).getByRole('button', { name: 'Save' }))

      await waitFor(() =>
        expect(writes()).toEqual([
          {
            method: 'PATCH',
            path: '/labels/l-urgent',
            body: { color: 'orange', description: 'Due Monday' },
          },
        ]),
      )
      expect(await screen.findByText(labelChip('Label: urgent (Due Monday)'))).toBeInTheDocument()
      expect(screen.queryByRole('form', { name: 'Edit label urgent' })).not.toBeInTheDocument()
    })

    // A labels push can refresh the label under an open form; Save must not
    // send back the values it opened with and undo another admin's change.
    it('sends only the fields edited, not those another admin changed meanwhile', async () => {
      const user = userEvent.setup()
      renderPage()
      await user.click(
        within(await row('urgent')).getByRole('button', { name: 'Edit label urgent' }),
      )
      const form = screen.getByRole('form', { name: 'Edit label urgent' })

      const ws = MockWebSocket.instances[0]
      if (!ws) throw new Error('no socket')
      act(() => ws.simulateOpen())
      const gets = () => sent.filter((r) => r.method === 'GET' && r.path === '/labels').length
      const before = gets()
      serverLabels = [beta, { ...urgent, color: 'blue' }]
      act(() => ws.simulateMessage({ type: 'push', subject: 'labels', payload: {}, seq: 1 }))
      await waitFor(() => expect(gets()).toBeGreaterThan(before))

      const description = within(form).getByLabelText(/description/i)
      await user.clear(description)
      await user.type(description, 'Due Monday')
      await user.click(within(form).getByRole('button', { name: 'Save' }))

      await waitFor(() =>
        expect(writes()).toEqual([
          { method: 'PATCH', path: '/labels/l-urgent', body: { description: 'Due Monday' } },
        ]),
      )
    })

    it('sends nothing when nothing changed', async () => {
      const user = userEvent.setup()
      renderPage()
      await user.click(
        within(await row('urgent')).getByRole('button', { name: 'Edit label urgent' }),
      )
      const form = screen.getByRole('form', { name: 'Edit label urgent' })
      await user.click(within(form).getByRole('button', { name: 'Save' }))
      expect(screen.queryByRole('form', { name: 'Edit label urgent' })).not.toBeInTheDocument()
      expect(writes()).toEqual([])
    })

    it('focuses the name on open, and Escape returns focus to the Edit button', async () => {
      const user = userEvent.setup()
      renderPage()
      const edit = within(await row('urgent')).getByRole('button', { name: 'Edit label urgent' })
      await user.click(edit)
      const form = screen.getByRole('form', { name: 'Edit label urgent' })
      expect(within(form).getByLabelText('Name')).toHaveFocus()
      await user.keyboard('{Escape}')
      expect(screen.queryByRole('form', { name: 'Edit label urgent' })).not.toBeInTheDocument()
      expect(
        within(await row('urgent')).getByRole('button', { name: 'Edit label urgent' }),
      ).toHaveFocus()
      expect(writes()).toEqual([])
    })

    it('shows the 409 detail when a rename collides', async () => {
      const user = userEvent.setup()
      renderPage()
      await user.click(
        within(await row('urgent')).getByRole('button', { name: 'Edit label urgent' }),
      )
      const form = screen.getByRole('form', { name: 'Edit label urgent' })
      const name = within(form).getByLabelText('Name')
      await user.clear(name)
      await user.type(name, 'beta')
      writeResponses.PATCH = problem(409, 'a label named "beta" already exists')
      await user.click(within(form).getByRole('button', { name: 'Save' }))

      expect(await within(form).findByRole('alert')).toHaveTextContent(
        'a label named "beta" already exists',
      )
      expect(writes()).toEqual([
        { method: 'PATCH', path: '/labels/l-urgent', body: { name: 'beta' } },
      ])
    })
  })

  describe('delete', () => {
    it('states both usage counts before deleting, and sends DELETE on confirm', async () => {
      const confirm = vi.spyOn(window, 'confirm').mockReturnValue(true)
      const user = userEvent.setup()
      renderPage()
      serverLabels = [beta]
      await user.click(
        within(await row('urgent')).getByRole('button', { name: 'Delete label urgent' }),
      )

      expect(confirm).toHaveBeenCalledTimes(1)
      expect(confirm.mock.calls[0]?.[0]).toContain('Used by 3 jobs and 2 products')
      await waitFor(() =>
        expect(writes()).toEqual([{ method: 'DELETE', path: '/labels/l-urgent', body: undefined }]),
      )
      await waitFor(() => expect(screen.queryByText('urgent')).not.toBeInTheDocument())
      expect(await screen.findByText(/label "urgent" deleted/i)).toBeInTheDocument()
    })

    it('uses the singular for one job and one product', async () => {
      const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false)
      const user = userEvent.setup()
      renderPage()
      await user.click(within(await row('Beta')).getByRole('button', { name: 'Delete label Beta' }))
      expect(confirm.mock.calls[0]?.[0]).toContain('Used by 1 job and 1 product')
    })

    it('sends nothing when the confirmation is declined', async () => {
      vi.spyOn(window, 'confirm').mockReturnValue(false)
      const user = userEvent.setup()
      renderPage()
      await user.click(
        within(await row('urgent')).getByRole('button', { name: 'Delete label urgent' }),
      )
      expect(writes()).toEqual([])
      expect(screen.getByText('urgent', { selector: 'span' })).toBeInTheDocument()
    })

    it('shows the server error when the delete fails', async () => {
      vi.spyOn(window, 'confirm').mockReturnValue(true)
      writeResponses.DELETE = problem(500, 'store down')
      const user = userEvent.setup()
      renderPage()
      await user.click(
        within(await row('urgent')).getByRole('button', { name: 'Delete label urgent' }),
      )
      const banner = await screen.findByRole('alert')
      expect(banner).toHaveTextContent('store down')
    })
  })
})
