// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach } from 'vitest'
import {
  fetchRetryJob,
  fetchSubmitJob,
  fetchCreateProduct,
  fetchUpdateProduct,
  fetchDeleteProduct,
  fetchSubmitProductJob,
  fetchSetJobNote,
  fetchCreateLabel,
  fetchUpdateLabel,
  fetchDeleteLabel,
  fetchSetJobLabels,
  fetchSetProductLabels,
  retryOverrides,
} from './mutations'
import type { ProductInput } from './mutations'
import { apiFetch } from './client'

vi.mock('./client', () => ({ apiFetch: vi.fn() }))

describe('fetchSubmitJob', () => {
  beforeEach(() => vi.mocked(apiFetch).mockReset())

  it('appends repeated depends_on params', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({
      farmId: 'f',
      queueId: 'q',
      template: '{}',
      format: 'json',
      dependsOn: ['a', 'b'],
    })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(url).toContain('depends_on=a')
    expect(url).toContain('depends_on=b')
  })

  it('omits depends_on when undefined', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({ farmId: 'f', queueId: 'q', template: '{}', format: 'json' })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(url).not.toContain('depends_on')
  })

  it('sends paused=true when paused', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({
      farmId: 'f',
      queueId: 'q',
      template: '{}',
      format: 'json',
      paused: true,
    })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(url).toContain('paused=true')
  })

  it.each([false, undefined])('omits paused when it is %s', async (paused) => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({
      farmId: 'f',
      queueId: 'q',
      template: '{}',
      format: 'json',
      ...(paused !== undefined ? { paused } : {}),
    })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(url).not.toContain('paused')
  })

  it('sends note as a query parameter', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({
      farmId: 'f',
      queueId: 'q',
      template: '{}',
      format: 'json',
      note: 'v3 lighting',
    })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(new URLSearchParams(url.split('?')[1]).get('note')).toBe('v3 lighting')
  })

  it('omits note when undefined', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({ farmId: 'f', queueId: 'q', template: '{}', format: 'json' })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(url).not.toContain('note')
  })
})

describe('fetchSetJobNote', () => {
  beforeEach(() => vi.mocked(apiFetch).mockReset())

  it('PUTs the note to the job note path', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'a/b', note: 'ok' })
    await fetchSetJobNote('a/b', 'ok')
    expect(apiFetch).toHaveBeenCalledWith('/jobs/a%2Fb/note', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ note: 'ok' }),
    })
  })
})

describe('fetchRetryJob', () => {
  beforeEach(() => vi.mocked(apiFetch).mockReset())

  it('POSTs to /jobs/{id}/retry and returns the summary', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ job_id: 'j1', retried: 3 })
    const res = await fetchRetryJob('j1')
    expect(apiFetch).toHaveBeenCalledWith('/jobs/j1/retry', { method: 'POST' })
    expect(res).toEqual({ job_id: 'j1', retried: 3 })
  })

  it('URL-encodes the id', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ job_id: 'a/b', retried: 0 })
    await fetchRetryJob('a/b')
    expect(apiFetch).toHaveBeenCalledWith('/jobs/a%2Fb/retry', { method: 'POST' })
  })
})

describe('product mutations', () => {
  beforeEach(() => vi.mocked(apiFetch).mockReset())

  const input: ProductInput = {
    name: 'my-render',
    title: 'My Render',
    description: '',
    readme: '',
    category: '',
    version: '',
    template: 'name: x',
    format: 'yaml',
  }

  it('fetchCreateProduct POSTs JSON to /products', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ name: 'my-render' })
    await fetchCreateProduct(input)
    expect(apiFetch).toHaveBeenCalledWith('/products', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(input),
    })
  })

  it('fetchUpdateProduct PUTs to the URL-encoded name', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ name: 'studio/maya' })
    await fetchUpdateProduct('studio/maya', input)
    expect(apiFetch).toHaveBeenCalledWith('/products/studio%2Fmaya', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(input),
    })
  })

  it('fetchDeleteProduct DELETEs the URL-encoded name', async () => {
    vi.mocked(apiFetch).mockResolvedValue(undefined)
    await fetchDeleteProduct('studio/maya')
    expect(apiFetch).toHaveBeenCalledWith('/products/studio%2Fmaya', { method: 'DELETE' })
  })
})

describe('fetchSubmitProductJob', () => {
  beforeEach(() => vi.mocked(apiFetch).mockReset())

  const productBody = () =>
    JSON.parse((vi.mocked(apiFetch).mock.calls[0]?.[1] as RequestInit).body as string) as Record<
      string,
      unknown
    >

  it('sends paused: true when paused', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitProductJob({
      productName: 'blender',
      name: 'Shot010',
      farmId: 'f1',
      queueId: 'q1',
      parameters: {},
      paused: true,
    })
    expect(productBody()).toMatchObject({ paused: true })
  })

  it('sends note in the body', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitProductJob({
      productName: 'blender',
      name: 'Shot010',
      farmId: 'f1',
      queueId: 'q1',
      parameters: {},
      note: 'v3',
    })
    expect(productBody()).toMatchObject({ note: 'v3' })
  })

  it('omits note when undefined', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitProductJob({
      productName: 'blender',
      name: 'Shot010',
      farmId: 'f1',
      queueId: 'q1',
      parameters: {},
    })
    expect(productBody()).not.toHaveProperty('note')
  })

  it('omits paused when not paused', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitProductJob({
      productName: 'blender',
      name: 'Shot010',
      farmId: 'f1',
      queueId: 'q1',
      parameters: {},
      paused: false,
    })
    expect(productBody()).not.toHaveProperty('paused')
  })

  it('posts name + params to the product jobs path', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1', name: 'Shot010' })
    await fetchSubmitProductJob({
      productName: 'blender',
      name: 'Shot010',
      farmId: 'f1',
      queueId: 'q1',
      parameters: { Scene: '/a.blend' },
    })
    expect(apiFetch).toHaveBeenCalledWith(
      '/products/blender/jobs',
      expect.objectContaining({ method: 'POST' }),
    )
    const body = JSON.parse((vi.mocked(apiFetch).mock.calls[0]?.[1] as RequestInit).body as string)
    expect(body).toMatchObject({
      name: 'Shot010',
      farm_id: 'f1',
      queue_id: 'q1',
      parameters: { Scene: '/a.blend' },
    })
  })

  it('includes depends_on in the JSON body when set', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1', name: 'Shot010' })
    await fetchSubmitProductJob({
      productName: 'blender',
      name: 'Shot010',
      farmId: 'f1',
      queueId: 'q1',
      parameters: {},
      dependsOn: ['job-a', 'job-b'],
    })
    const body = JSON.parse((vi.mocked(apiFetch).mock.calls[0]?.[1] as RequestInit).body as string)
    expect(body).toMatchObject({ depends_on: ['job-a', 'job-b'] })
  })

  it('omits depends_on from the JSON body when undefined', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1', name: 'Shot010' })
    await fetchSubmitProductJob({
      productName: 'blender',
      name: 'Shot010',
      farmId: 'f1',
      queueId: 'q1',
      parameters: {},
    })
    const body = JSON.parse((vi.mocked(apiFetch).mock.calls[0]?.[1] as RequestInit).body as string)
    expect(body).not.toHaveProperty('depends_on')
  })
})

describe('retryOverrides', () => {
  it('keeps the set overrides, omits unset ones and drops unknown keys', () => {
    const input = { max_attempts: 3, failure_limit: undefined, worker_failure_limit: 0, bogus: 9 }
    const out = retryOverrides(input)
    expect(out).toEqual({ max_attempts: 3, worker_failure_limit: 0 })
    expect(out).not.toHaveProperty('bogus')
  })
})

describe('label mutations', () => {
  beforeEach(() => vi.mocked(apiFetch).mockReset())

  it('fetchCreateLabel POSTs the label to /labels', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'l1' })
    await fetchCreateLabel({ name: 'urgent', color: 'red', description: 'Now' })
    expect(apiFetch).toHaveBeenCalledWith('/labels', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: 'urgent', color: 'red', description: 'Now' }),
    })
  })

  it('fetchUpdateLabel PATCHes only the fields given', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'a/b' })
    await fetchUpdateLabel('a/b', { color: 'teal' })
    expect(apiFetch).toHaveBeenCalledWith('/labels/a%2Fb', {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ color: 'teal' }),
    })
  })

  it('fetchDeleteLabel DELETEs /labels/{id}', async () => {
    vi.mocked(apiFetch).mockResolvedValue(undefined)
    await fetchDeleteLabel('a/b')
    expect(apiFetch).toHaveBeenCalledWith('/labels/a%2Fb', { method: 'DELETE' })
  })

  it('fetchSetJobLabels PUTs the names to the job labels path', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'j/1' })
    await fetchSetJobLabels('j/1', ['a', 'b'])
    expect(apiFetch).toHaveBeenCalledWith('/jobs/j%2F1/labels', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ labels: ['a', 'b'] }),
    })
  })

  it('fetchSetProductLabels PUTs the names to the product labels path', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ name: 'my product' })
    await fetchSetProductLabels('my product', [])
    expect(apiFetch).toHaveBeenCalledWith('/products/my%20product/labels', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ labels: [] }),
    })
  })

  it('fetchSubmitJob sends each label as its own label parameter', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({
      farmId: 'f',
      queueId: 'q',
      template: '{}',
      format: 'json',
      labels: ['a', 'b'],
    })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(new URLSearchParams(url.split('?')[1]).getAll('label')).toEqual(['a', 'b'])
  })

  it('fetchSubmitJob sends no label parameter when none are given', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    await fetchSubmitJob({ farmId: 'f', queueId: 'q', template: '{}', format: 'json' })
    const url = vi.mocked(apiFetch).mock.calls[0]?.[0] as string
    expect(url).not.toContain('label=')
  })

  it('fetchSubmitProductJob sends labels in the body only when given', async () => {
    vi.mocked(apiFetch).mockResolvedValue({ id: 'job-1' })
    const input = { productName: 'p', name: 'n', farmId: 'f', queueId: 'q', parameters: {} }
    await fetchSubmitProductJob({ ...input, labels: ['a'] })
    await fetchSubmitProductJob(input)
    const bodies = vi
      .mocked(apiFetch)
      .mock.calls.map((c) => JSON.parse((c[1] as RequestInit).body as string) as object)
    expect(bodies[0]).toMatchObject({ labels: ['a'] })
    expect(bodies[1]).not.toHaveProperty('labels')
  })
})
