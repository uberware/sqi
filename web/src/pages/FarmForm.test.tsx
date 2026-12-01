// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Routes, Route } from 'react-router'
import { ToastProvider } from '@/components/Toast'
import FarmForm from './FarmForm'

const fetchMock = vi.fn<typeof fetch>()
beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => vi.restoreAllMocks())

function ok(body: unknown, status = 200): Response {
  return new Response(status === 204 ? null : JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function renderAt(path: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path]}>
        <ToastProvider>
          <Routes>
            <Route path="/farms/new" element={<FarmForm mode="create" />} />
            <Route path="/farms/:id/edit" element={<FarmForm mode="edit" />} />
            <Route path="/farms" element={<div>farm list</div>} />
          </Routes>
        </ToastProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('FarmForm (create)', () => {
  it('submits a POST with the entered values and navigates to /farms', async () => {
    fetchMock.mockResolvedValueOnce(ok({ id: 'farm-1' }))
    renderAt('/farms/new')

    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: 'render' } })
    fireEvent.click(screen.getByRole('button', { name: /create farm/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(init.method).toBe('POST')
    expect(JSON.parse(init.body as string)).toMatchObject({ name: 'render' })
  })

  it('disables submit when name is empty', () => {
    renderAt('/farms/new')
    expect(screen.getByRole('button', { name: /create farm/i })).toBeDisabled()
  })

  it('includes retry-policy overrides in the POST body when entered', async () => {
    fetchMock.mockResolvedValueOnce(ok({ id: 'farm-1' }))
    renderAt('/farms/new')

    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: 'render' } })
    fireEvent.change(screen.getByLabelText(/max attempts per task/i), { target: { value: '5' } })
    fireEvent.change(screen.getByLabelText(/retry delay/i), { target: { value: '30' } })
    fireEvent.change(screen.getByLabelText(/failure limit/i), { target: { value: '10' } })
    fireEvent.click(screen.getByRole('button', { name: /create farm/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(JSON.parse(init.body as string)).toMatchObject({
      max_attempts: 5,
      retry_delay_seconds: 30,
      failure_limit: 10,
    })
  })

  it('omits retry-policy fields from the POST body when left blank', async () => {
    fetchMock.mockResolvedValueOnce(ok({ id: 'farm-1' }))
    renderAt('/farms/new')

    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: 'render' } })
    fireEvent.click(screen.getByRole('button', { name: /create farm/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    const body: Record<string, unknown> = JSON.parse(init.body as string)
    expect(body).not.toHaveProperty('max_attempts')
    expect(body).not.toHaveProperty('retry_delay_seconds')
    expect(body).not.toHaveProperty('failure_limit')
  })
})

describe('FarmForm (edit)', () => {
  it('prefills from GET and PUTs on save', async () => {
    fetchMock.mockResolvedValueOnce(
      ok({
        id: 'farm-1',
        name: 'render',
        description: 'main',
        max_concurrent_tasks: 4,
        created_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:00Z',
      }),
    )
    renderAt('/farms/farm-1/edit')

    const nameInput = await screen.findByDisplayValue('render')
    fireEvent.change(nameInput, { target: { value: 'render2' } })

    fetchMock.mockResolvedValueOnce(ok({ id: 'farm-1' }))
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    const putCall = fetchMock.mock.calls.find(
      (c) => (c[1] as RequestInit | undefined)?.method === 'PUT',
    )
    expect(putCall).toBeDefined()
  })

  it('prefills configured retry-policy overrides from GET', async () => {
    fetchMock.mockResolvedValueOnce(
      ok({
        id: 'farm-1',
        name: 'render',
        description: 'main',
        max_concurrent_tasks: 4,
        max_attempts: 5,
        retry_delay_seconds: 30,
        failure_limit: 10,
        created_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:00Z',
      }),
    )
    renderAt('/farms/farm-1/edit')

    await screen.findByDisplayValue('render')
    expect(screen.getByDisplayValue('5')).toBeInTheDocument()
    expect(screen.getByDisplayValue('30')).toBeInTheDocument()
    expect(screen.getByDisplayValue('10')).toBeInTheDocument()
  })
})

describe('FarmForm worker-failure overrides', () => {
  const farm = {
    id: 'farm-1',
    name: 'render',
    description: 'main',
    max_concurrent_tasks: 4,
    worker_failure_limit: 0,
    worker_failure_cooldown_seconds: 900,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  }

  function putBody(): Record<string, unknown> {
    const put = fetchMock.mock.calls.find(
      (c) => (c[1] as RequestInit | undefined)?.method === 'PUT',
    )
    if (!put) throw new Error('expected a PUT call')
    return JSON.parse((put[1] as RequestInit).body as string) as Record<string, unknown>
  }

  it('keeps them when another field is edited', async () => {
    fetchMock.mockResolvedValueOnce(ok(farm))
    renderAt('/farms/farm-1/edit')

    fireEvent.change(await screen.findByDisplayValue('main'), { target: { value: 'renamed' } })
    expect(screen.getByLabelText(/exclude a worker from a job after/i)).toHaveValue(0)
    expect(screen.getByLabelText(/worker exclusion cooldown/i)).toHaveValue(900)
    fetchMock.mockResolvedValueOnce(ok(farm))
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    expect(putBody()).toMatchObject({
      description: 'renamed',
      worker_failure_limit: 0,
      worker_failure_cooldown_seconds: 900,
    })
  })

  it('sends them when set and omits them when cleared', async () => {
    fetchMock.mockResolvedValueOnce(ok({ ...farm, worker_failure_limit: undefined }))
    renderAt('/farms/farm-1/edit')

    await screen.findByDisplayValue('main')
    fireEvent.change(screen.getByLabelText(/exclude a worker from a job after/i), {
      target: { value: '4' },
    })
    fireEvent.change(screen.getByLabelText(/worker exclusion cooldown/i), {
      target: { value: '' },
    })
    fetchMock.mockResolvedValueOnce(ok(farm))
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    const body = putBody()
    expect(body).toMatchObject({ worker_failure_limit: 4 })
    expect(body).not.toHaveProperty('worker_failure_cooldown_seconds')
  })
})

describe('FarmForm stall timeout', () => {
  const farm = {
    id: 'farm-1',
    name: 'render',
    description: 'main',
    max_concurrent_tasks: 4,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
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
    fetchMock.mockResolvedValue(ok({ id: 'farm-1' }))
    renderAt('/farms/new')
    fireEvent.change(screen.getByLabelText(/^name/i), { target: { value: 'render' } })
    expect(screen.getByLabelText(/stall timeout/i)).toHaveAttribute(
      'placeholder',
      'Inherit server default',
    )
    if (typed !== null) {
      fireEvent.change(screen.getByLabelText(/stall timeout/i), { target: { value: typed } })
    }
    fireEvent.click(screen.getByRole('button', { name: /create farm/i }))
    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    expect(sentBody('POST')).toHaveProperty('stall_timeout_seconds', want)
  })

  it('blocks submit with an error when the value is above a day', () => {
    renderAt('/farms/new')
    fireEvent.change(screen.getByLabelText(/^name/i), { target: { value: 'render' } })
    fireEvent.change(screen.getByLabelText(/stall timeout/i), { target: { value: '2000' } })
    expect(screen.getByRole('alert')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /create farm/i })).toBeDisabled()
  })

  it('shows the stored value in minutes and sends it back unchanged', async () => {
    fetchMock.mockResolvedValueOnce(ok({ ...farm, stall_timeout_seconds: 600 }))
    renderAt('/farms/farm-1/edit')

    fireEvent.change(await screen.findByDisplayValue('main'), { target: { value: 'renamed' } })
    expect(screen.getByLabelText(/stall timeout/i)).toHaveValue(10)
    fetchMock.mockResolvedValueOnce(ok(farm))
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    expect(sentBody('PUT')).toHaveProperty('stall_timeout_seconds', 600)
  })

  it('sends null when an inheriting farm is saved untouched', async () => {
    fetchMock.mockResolvedValueOnce(ok(farm))
    renderAt('/farms/farm-1/edit')

    await screen.findByDisplayValue('main')
    expect(screen.getByLabelText(/stall timeout/i)).toHaveValue(null)
    fetchMock.mockResolvedValueOnce(ok(farm))
    fireEvent.click(screen.getByRole('button', { name: /save/i }))

    await waitFor(() => expect(screen.getByText('farm list')).toBeInTheDocument())
    expect(sentBody('PUT')).toHaveProperty('stall_timeout_seconds', null)
  })
})
