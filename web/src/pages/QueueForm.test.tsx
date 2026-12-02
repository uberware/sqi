// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Routes, Route } from 'react-router'
import { ToastProvider } from '@/components/Toast'
import QueueForm from './QueueForm'

const fetchMock = vi.fn<typeof fetch>()
beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => vi.restoreAllMocks())

function ok(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

const farms = [
  {
    id: 'farm-1',
    name: 'render',
    max_concurrent_tasks: 0,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  },
]

function renderAt(path: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path]}>
        <ToastProvider>
          <Routes>
            <Route path="/queues/new" element={<QueueForm mode="create" />} />
            <Route path="/queues/:id/edit" element={<QueueForm mode="edit" />} />
            <Route path="/queues" element={<div>queue list</div>} />
          </Routes>
        </ToastProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('QueueForm (create)', () => {
  it('POSTs a queue with the selected farm and entered name', async () => {
    fetchMock.mockResolvedValueOnce(ok(farms)) // GET /farms for the selector
    renderAt('/queues/new')

    await screen.findByRole('option', { name: 'render' })
    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: 'lighting' } })

    fetchMock.mockResolvedValueOnce(ok({ id: 'queue-1' }))
    fireEvent.click(screen.getByRole('button', { name: /create queue/i }))

    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    const postCall = fetchMock.mock.calls.find(
      (c) => (c[1] as RequestInit | undefined)?.method === 'POST',
    )
    if (!postCall) throw new Error('expected a POST call')
    expect(JSON.parse((postCall[1] as RequestInit).body as string)).toMatchObject({
      farm_id: 'farm-1',
      name: 'lighting',
    })
  })

  it('includes retry-policy overrides in the POST body when entered', async () => {
    fetchMock.mockResolvedValueOnce(ok(farms)) // GET /farms for the selector
    renderAt('/queues/new')

    await screen.findByRole('option', { name: 'render' })
    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: 'lighting' } })
    fireEvent.change(screen.getByLabelText(/max attempts per task/i), { target: { value: '5' } })
    fireEvent.change(screen.getByLabelText(/retry delay/i), { target: { value: '30' } })
    fireEvent.change(screen.getByLabelText(/failure limit/i), { target: { value: '10' } })

    fetchMock.mockResolvedValueOnce(ok({ id: 'queue-1' }))
    fireEvent.click(screen.getByRole('button', { name: /create queue/i }))

    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    const postCall = fetchMock.mock.calls.find(
      (c) => (c[1] as RequestInit | undefined)?.method === 'POST',
    )
    if (!postCall) throw new Error('expected a POST call')
    expect(JSON.parse((postCall[1] as RequestInit).body as string)).toMatchObject({
      max_attempts: 5,
      retry_delay_seconds: 30,
      failure_limit: 10,
    })
  })

  it('omits retry-policy fields from the POST body when left blank', async () => {
    fetchMock.mockResolvedValueOnce(ok(farms)) // GET /farms for the selector
    renderAt('/queues/new')

    await screen.findByRole('option', { name: 'render' })
    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: 'lighting' } })

    fetchMock.mockResolvedValueOnce(ok({ id: 'queue-1' }))
    fireEvent.click(screen.getByRole('button', { name: /create queue/i }))

    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    const postCall = fetchMock.mock.calls.find(
      (c) => (c[1] as RequestInit | undefined)?.method === 'POST',
    )
    if (!postCall) throw new Error('expected a POST call')
    const body: Record<string, unknown> = JSON.parse((postCall[1] as RequestInit).body as string)
    expect(body).not.toHaveProperty('max_attempts')
    expect(body).not.toHaveProperty('retry_delay_seconds')
    expect(body).not.toHaveProperty('failure_limit')
  })
})

describe('QueueForm worker-failure overrides', () => {
  const queue = {
    id: 'queue-1',
    farm_id: 'farm-1',
    name: 'lighting',
    description: 'main',
    priority: 50,
    max_concurrent_tasks: 0,
    paused: false,
    worker_failure_limit: 0,
    worker_failure_cooldown_seconds: 900,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  }

  function serve(q: Record<string, unknown>) {
    fetchMock.mockImplementation((input, init) => {
      if (init?.method === 'PUT') return Promise.resolve(ok(q))
      return Promise.resolve(ok(String(input).includes('/queues/') ? q : farms))
    })
  }

  function putBody(): Record<string, unknown> {
    const put = fetchMock.mock.calls.find(
      (c) => (c[1] as RequestInit | undefined)?.method === 'PUT',
    )
    if (!put) throw new Error('expected a PUT call')
    return JSON.parse((put[1] as RequestInit).body as string) as Record<string, unknown>
  }

  it('keeps them when another field is edited', async () => {
    serve(queue)
    renderAt('/queues/queue-1/edit')

    fireEvent.change(await screen.findByDisplayValue('main'), { target: { value: 'renamed' } })
    expect(screen.getByLabelText(/exclude a worker from a job after/i)).toHaveValue(0)
    expect(screen.getByLabelText(/worker exclusion cooldown/i)).toHaveValue(900)
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    expect(putBody()).toMatchObject({
      description: 'renamed',
      worker_failure_limit: 0,
      worker_failure_cooldown_seconds: 900,
    })
  })

  it('sends them when set and omits them when cleared', async () => {
    serve({ ...queue, worker_failure_limit: undefined })
    renderAt('/queues/queue-1/edit')

    await screen.findByDisplayValue('main')
    fireEvent.change(screen.getByLabelText(/exclude a worker from a job after/i), {
      target: { value: '4' },
    })
    fireEvent.change(screen.getByLabelText(/worker exclusion cooldown/i), {
      target: { value: '' },
    })
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    const body = putBody()
    expect(body).toMatchObject({ worker_failure_limit: 4 })
    expect(body).not.toHaveProperty('worker_failure_cooldown_seconds')
  })
})

describe('QueueForm stall timeout', () => {
  const queue = {
    id: 'queue-1',
    farm_id: 'farm-1',
    name: 'lighting',
    description: 'main',
    priority: 50,
    max_concurrent_tasks: 0,
    paused: false,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  }

  function serve(q: Record<string, unknown>) {
    fetchMock.mockImplementation((input, init) => {
      if (init?.method === 'PUT' || init?.method === 'POST') return Promise.resolve(ok(q))
      return Promise.resolve(ok(String(input).includes('/queues/') ? q : farms))
    })
  }

  function sentBody(method: string): Record<string, unknown> {
    const call = fetchMock.mock.calls.find(
      (c) => (c[1] as RequestInit | undefined)?.method === method,
    )
    if (!call) throw new Error(`expected a ${method} call`)
    return JSON.parse((call[1] as RequestInit).body as string) as Record<string, unknown>
  }

  it.each([
    [null, null],
    ['15', 900],
    ['0', 0],
  ] as const)('sends %s minutes as %s', async (typed, want) => {
    serve({ id: 'queue-1' })
    renderAt('/queues/new')
    await screen.findByRole('option', { name: 'render' })
    const input = screen.getByLabelText(/stall timeout/i)
    expect(input).toHaveAttribute('placeholder', 'Inherit farm default')
    fireEvent.change(screen.getByLabelText(/^name/i), { target: { value: 'lighting' } })
    if (typed !== null) fireEvent.change(input, { target: { value: typed } })
    fireEvent.click(screen.getByRole('button', { name: /create queue/i }))
    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    expect(sentBody('POST')).toHaveProperty('stall_timeout_seconds', want)
  })

  it('blocks submit with an error when the value is above a day', async () => {
    serve({ id: 'queue-1' })
    renderAt('/queues/new')
    await screen.findByRole('option', { name: 'render' })
    fireEvent.change(screen.getByLabelText(/^name/i), { target: { value: 'lighting' } })
    fireEvent.change(screen.getByLabelText(/stall timeout/i), { target: { value: '2000' } })
    expect(screen.getByRole('alert')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /create queue/i })).toBeDisabled()
  })

  it('shows 600 seconds as 10 minutes and sends it back unchanged', async () => {
    serve({ ...queue, stall_timeout_seconds: 600 })
    renderAt('/queues/queue-1/edit')

    fireEvent.change(await screen.findByDisplayValue('main'), { target: { value: 'renamed' } })
    expect(screen.getByLabelText(/stall timeout/i)).toHaveValue(10)
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    expect(sentBody('PUT')).toHaveProperty('stall_timeout_seconds', 600)
  })

  it('sends null when an inheriting queue is saved untouched', async () => {
    serve(queue)
    renderAt('/queues/queue-1/edit')

    await screen.findByDisplayValue('main')
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('queue list')).toBeInTheDocument())
    expect(sentBody('PUT')).toHaveProperty('stall_timeout_seconds', null)
  })
})
