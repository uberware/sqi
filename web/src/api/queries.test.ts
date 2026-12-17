// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import {
  queryKeys,
  fetchListJobs,
  fetchGetJob,
  fetchListTasks,
  fetchGetTask,
  fetchTaskAttempts,
  fetchListWorkers,
  fetchGetWorker,
  fetchListFarms,
  fetchGetFarm,
  fetchListQueues,
  fetchFarmsWithQueues,
  fetchListUsagePools,
  fetchGetUsagePool,
  fetchListStorageLocations,
  fetchGetStorageLocation,
  fetchProducts,
  fetchProduct,
  fetchProductParameters,
  fetchPresets,
  fetchPreset,
  fetchListLabels,
  fetchGetLabel,
} from './queries'

// ── Helpers ───────────────────────────────────────────────────────────────────

const fetchMock = vi.fn<typeof fetch>()

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})

afterEach(() => {
  vi.restoreAllMocks()
})

function makeOkResponse(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

function listResponse<T>(items: T[] = []) {
  return makeOkResponse({ items, total: items.length, limit: 50, offset: 0 })
}

function calledUrl(): string {
  return (fetchMock.mock.calls[0] as [string, ...unknown[]])[0]
}

// ── queryKeys ─────────────────────────────────────────────────────────────────

describe('queryKeys', () => {
  it('jobs.all equals ["jobs"]', () => {
    expect(queryKeys.jobs.all).toEqual(['jobs'])
  })

  it('jobs.list includes params in key', () => {
    const params = { status: 'running', owner: 'alice' }
    expect(queryKeys.jobs.list(params)).toEqual(['jobs', 'list', params])
  })

  it('jobs.detail includes id in key', () => {
    expect(queryKeys.jobs.detail('job-1')).toEqual(['jobs', 'detail', 'job-1'])
  })

  it('tasks.all equals ["tasks"]', () => {
    expect(queryKeys.tasks.all).toEqual(['tasks'])
  })

  it('tasks.list includes jobId and optional params', () => {
    expect(queryKeys.tasks.list('job-1')).toEqual(['tasks', 'list', 'job-1', undefined])
    const p = { status: 'failed' }
    expect(queryKeys.tasks.list('job-1', p)).toEqual(['tasks', 'list', 'job-1', p])
  })

  it('tasks.detail includes id in key', () => {
    expect(queryKeys.tasks.detail('task-1')).toEqual(['tasks', 'detail', 'task-1'])
  })

  it('tasks.attempts includes id in key', () => {
    expect(queryKeys.tasks.attempts('task-1')).toEqual(['tasks', 'attempts', 'task-1'])
  })

  it('workers.all equals ["workers"]', () => {
    expect(queryKeys.workers.all).toEqual(['workers'])
  })

  it('workers.list includes optional params', () => {
    expect(queryKeys.workers.list()).toEqual(['workers', 'list', undefined])
    const p = { status: 'online' }
    expect(queryKeys.workers.list(p)).toEqual(['workers', 'list', p])
  })

  it('workers.detail includes id in key', () => {
    expect(queryKeys.workers.detail('w-1')).toEqual(['workers', 'detail', 'w-1'])
  })

  it('farms.all equals ["farms"]', () => {
    expect(queryKeys.farms.all).toEqual(['farms'])
  })

  it('farms.detail includes id in key', () => {
    expect(queryKeys.farms.detail('farm-1')).toEqual(['farms', 'detail', 'farm-1'])
  })

  it('queues.all equals ["queues"]', () => {
    expect(queryKeys.queues.all).toEqual(['queues'])
  })

  it('queues.list includes farmId', () => {
    expect(queryKeys.queues.list('farm-1')).toEqual(['queues', 'list', 'farm-1'])
  })
})

// ── fetchListJobs ─────────────────────────────────────────────────────────────

describe('fetchListJobs', () => {
  it('calls /api/v1/jobs with no query string when params are empty', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({})
    expect(calledUrl()).toBe('/api/v1/jobs')
  })

  it('includes defined scalar params in the query string', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({ status: 'running', owner: 'alice', limit: 10, offset: 20 })
    const url = calledUrl()
    expect(url).toContain('status=running')
    expect(url).toContain('owner=alice')
    expect(url).toContain('limit=10')
    expect(url).toContain('offset=20')
  })

  it('omits undefined params from the query string', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({ status: 'running' })
    const url = calledUrl()
    expect(url).not.toContain('owner=')
    expect(url).not.toContain('limit=')
    expect(url).not.toContain('offset=')
  })

  it('adds include=timing only when asked', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({ limit: 10, include_timing: true })
    expect(calledUrl()).toBe('/api/v1/jobs?limit=10&include=timing')
  })

  it('omits include for include_timing: false', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({ limit: 10, include_timing: false })
    expect(calledUrl()).toBe('/api/v1/jobs?limit=10')
  })

  it('caches the timing variant under its own key', () => {
    expect(queryKeys.jobs.list({ include_timing: true })).not.toEqual(queryKeys.jobs.list({}))
  })

  it('includes sort_by and sort_dir when set', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({ sort_by: 'priority', sort_dir: 'desc' })
    const url = calledUrl()
    expect(url).toContain('sort_by=priority')
    expect(url).toContain('sort_dir=desc')
  })
})

// ── fetchGetJob ───────────────────────────────────────────────────────────────

describe('fetchGetJob', () => {
  it('calls /api/v1/jobs/:id', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'job-1' }))
    await fetchGetJob('job-1')
    expect(calledUrl()).toBe('/api/v1/jobs/job-1')
  })

  it('URL-encodes the job id', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'a/b' }))
    await fetchGetJob('a/b')
    expect(calledUrl()).toBe('/api/v1/jobs/a%2Fb')
  })
})

// ── fetchListTasks ────────────────────────────────────────────────────────────

describe('fetchListTasks', () => {
  it('calls /api/v1/jobs/:jobId/tasks without params', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListTasks('job-1')
    expect(calledUrl()).toBe('/api/v1/jobs/job-1/tasks')
  })

  it('includes params when provided', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListTasks('job-1', {
      status: 'running',
      limit: 5,
      sort_by: 'status',
      sort_dir: 'asc',
    })
    const url = calledUrl()
    expect(url).toContain('status=running')
    expect(url).toContain('limit=5')
    expect(url).toContain('sort_by=status')
    expect(url).toContain('sort_dir=asc')
  })
})

// ── fetchGetTask ──────────────────────────────────────────────────────────────

describe('fetchGetTask', () => {
  it('calls /api/v1/tasks/:id', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'task-1' }))
    await fetchGetTask('task-1')
    expect(calledUrl()).toBe('/api/v1/tasks/task-1')
  })
})

// ── fetchTaskAttempts ─────────────────────────────────────────────────────────

describe('fetchTaskAttempts', () => {
  it('calls /api/v1/tasks/:id/attempts', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchTaskAttempts('task-1')
    expect(calledUrl()).toBe('/api/v1/tasks/task-1/attempts')
  })
})

// ── fetchListWorkers ──────────────────────────────────────────────────────────

describe('fetchListWorkers', () => {
  it('calls /api/v1/workers without params', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListWorkers()
    expect(calledUrl()).toBe('/api/v1/workers')
  })

  it('includes filter params when provided', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListWorkers({
      status: 'online',
      farm_id: 'farm-1',
      queue_id: 'q-1',
      compute_location: 'dc1',
    })
    const url = calledUrl()
    expect(url).toContain('status=online')
    expect(url).toContain('farm_id=farm-1')
    expect(url).toContain('queue_id=q-1')
    expect(url).toContain('compute_location=dc1')
  })

  it('includes sort params when provided', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListWorkers({ sort_by: 'hostname', sort_dir: 'asc' })
    const url = calledUrl()
    expect(url).toContain('sort_by=hostname')
    expect(url).toContain('sort_dir=asc')
  })
})

// ── fetchGetWorker ────────────────────────────────────────────────────────────

describe('fetchGetWorker', () => {
  it('calls /api/v1/workers/:id', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'worker-1' }))
    await fetchGetWorker('worker-1')
    expect(calledUrl()).toBe('/api/v1/workers/worker-1')
  })
})

// ── fetchListFarms ────────────────────────────────────────────────────────────

describe('fetchListFarms', () => {
  it('calls /api/v1/farms', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse([]))
    await fetchListFarms()
    expect(calledUrl()).toBe('/api/v1/farms')
  })
})

// ── fetchGetFarm ──────────────────────────────────────────────────────────────

describe('fetchGetFarm', () => {
  it('calls /api/v1/farms/:id', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'farm-1' }))
    await fetchGetFarm('farm-1')
    expect(calledUrl()).toBe('/api/v1/farms/farm-1')
  })
})

// ── fetchListQueues ───────────────────────────────────────────────────────────

describe('fetchListQueues', () => {
  it('calls /api/v1/queues?farm_id=:farmId', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListQueues('farm-abc')
    expect(calledUrl()).toBe('/api/v1/queues?farm_id=farm-abc')
  })
})

describe('fetchListQueues timing', () => {
  it('adds include=timing only when asked', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListQueues('farm-abc', 1000, { includeTiming: true })
    expect(calledUrl()).toBe('/api/v1/queues?farm_id=farm-abc&limit=1000&include=timing')
  })

  it('omits include for includeTiming: false', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListQueues('farm-abc', 1000, { includeTiming: false })
    expect(calledUrl()).toBe('/api/v1/queues?farm_id=farm-abc&limit=1000')
  })
})

describe('fetchFarmsWithQueues', () => {
  const farm = { id: 'farm-abc', name: 'f' }
  const queueUrls = () =>
    fetchMock.mock.calls.map((c) => String(c[0])).filter((u) => u.includes('/queues'))

  it('requests no timing by default', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse([farm]))
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchFarmsWithQueues()
    expect(queueUrls()).toEqual(['/api/v1/queues?farm_id=farm-abc&limit=1000'])
  })

  it('requests include=timing when asked', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse([farm]))
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchFarmsWithQueues({ includeTiming: true })
    expect(queueUrls()).toEqual(['/api/v1/queues?farm_id=farm-abc&limit=1000&include=timing'])
  })

  it('caches the timing variant under its own key', () => {
    expect(queryKeys.farms.withQueues(true)).not.toEqual(queryKeys.farms.withQueues(false))
  })
})

// ── fetchListUsagePools ───────────────────────────────────────────────────────

describe('fetchListUsagePools', () => {
  it('calls /api/v1/usage-pools', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse([]))
    await fetchListUsagePools()
    expect(calledUrl()).toBe('/api/v1/usage-pools')
  })
})

// ── fetchGetUsagePool ─────────────────────────────────────────────────────────

describe('fetchGetUsagePool', () => {
  it('calls /api/v1/usage-pools/:id', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'pool-1' }))
    await fetchGetUsagePool('pool-1')
    expect(calledUrl()).toBe('/api/v1/usage-pools/pool-1')
  })
})

// ── fetchListStorageLocations ─────────────────────────────────────────────────

describe('fetchListStorageLocations', () => {
  it('GETs /storage-locations and returns the bare array', async () => {
    const body = [
      {
        id: 'loc-1',
        name: 'nas_shows',
        type: 'filesystem',
        roots: { default: '/mnt/nas/shows' },
        created_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:00Z',
      },
    ]
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    )
    const result = await fetchListStorageLocations()
    expect(result).toHaveLength(1)
    expect(result[0]?.name).toBe('nas_shows')
  })
})

// ── fetchGetStorageLocation ───────────────────────────────────────────────────

describe('fetchGetStorageLocation', () => {
  it('calls /api/v1/storage-locations/:id', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'loc-1' }))
    await fetchGetStorageLocation('loc-1')
    expect(calledUrl()).toBe('/api/v1/storage-locations/loc-1')
  })
})

describe('queryKeys.storageLocations', () => {
  it('exposes stable all + detail keys', () => {
    expect(queryKeys.storageLocations.all).toEqual(['storage-locations'])
    expect(queryKeys.storageLocations.detail('loc-1')).toEqual([
      'storage-locations',
      'detail',
      'loc-1',
    ])
  })
})

// ── fetchProducts ─────────────────────────────────────────────────────────────

describe('fetchProducts', () => {
  it('GETs /products and returns the bare array', async () => {
    const body = [
      {
        name: 'script',
        title: 'Run a Shell Command',
        description: 'Execute an arbitrary shell script.',
        category: 'general',
        version: '1.0.0',
        source: 'builtin',
        template: 'x',
        format: 'yaml',
      },
    ]
    fetchMock.mockResolvedValueOnce(makeOkResponse(body))
    const result = await fetchProducts()
    expect(result).toHaveLength(1)
    expect(result[0]?.name).toBe('script')
  })
})

// ── fetchProduct ──────────────────────────────────────────────────────────────

describe('fetchProduct', () => {
  it('calls /api/v1/products/:name', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ name: 'script' }))
    await fetchProduct('script')
    expect(calledUrl()).toBe('/api/v1/products/script')
  })

  it('URL-encodes the product name', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ name: 'my product' }))
    await fetchProduct('my product')
    expect(calledUrl()).toBe('/api/v1/products/my%20product')
  })
})

// ── queryKeys.products ────────────────────────────────────────────────────────

describe('queryKeys.products', () => {
  it('exposes stable all + detail keys', () => {
    expect(queryKeys.products.all).toEqual(['products'])
    expect(queryKeys.products.detail('script')).toEqual(['products', 'detail', 'script'])
  })
})

// ── fetchProductParameters ────────────────────────────────────────────────────

describe('fetchProductParameters', () => {
  it('requests the parameters path', async () => {
    fetchMock.mockResolvedValueOnce(
      makeOkResponse([{ name: 'Quality', type: 'STRING', default: 'final', user_interface: null }]),
    )
    const params = await fetchProductParameters('blender')
    expect(calledUrl()).toBe('/api/v1/products/blender/parameters')
    expect(params[0]?.name).toBe('Quality')
  })
})

// ── fetchPresets ──────────────────────────────────────────────────────────────

describe('fetchPresets', () => {
  it('GETs /api/v1/presets and returns the bare array', async () => {
    const body = [
      {
        name: 'blender-render',
        title: 'Blender Render',
        description: 'Render with Blender',
        category: 'rendering',
        version: '1.0.0',
        status: 'not_installed',
      },
    ]
    fetchMock.mockResolvedValueOnce(makeOkResponse(body))
    const result = await fetchPresets()
    expect(result).toHaveLength(1)
    expect(result[0]?.name).toBe('blender-render')
  })

  it('calls /api/v1/presets without query string by default', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse([]))
    await fetchPresets()
    expect(calledUrl()).toBe('/api/v1/presets')
  })

  it('adds ?refresh=true when refresh is true', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse([]))
    await fetchPresets(true)
    expect(calledUrl()).toBe('/api/v1/presets?refresh=true')
  })
})

// ── fetchPreset ───────────────────────────────────────────────────────────────

describe('fetchPreset', () => {
  it('calls /api/v1/presets/:name', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ name: 'blender-render' }))
    await fetchPreset('blender-render')
    expect(calledUrl()).toBe('/api/v1/presets/blender-render')
  })

  it('URL-encodes the preset name', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ name: 'my preset' }))
    await fetchPreset('my preset')
    expect(calledUrl()).toBe('/api/v1/presets/my%20preset')
  })
})

// ── queryKeys.presets ─────────────────────────────────────────────────────────

describe('queryKeys.presets', () => {
  it('exposes stable all + detail keys', () => {
    expect(queryKeys.presets.all).toEqual(['presets'])
    expect(queryKeys.presets.detail('blender-render')).toEqual(['presets', 'blender-render'])
  })
})

// ── Labels ────────────────────────────────────────────────────────────────────

describe('labels', () => {
  it('queryKeys.labels shares one prefix for the list and each label', () => {
    expect(queryKeys.labels.all).toEqual(['labels'])
    expect(queryKeys.labels.detail('l-1')).toEqual(['labels', 'detail', 'l-1'])
  })

  it('fetchListLabels calls /api/v1/labels', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse([]))
    await expect(fetchListLabels()).resolves.toEqual([])
    expect(calledUrl()).toBe('/api/v1/labels')
  })

  it('fetchGetLabel calls /api/v1/labels/:id, URL-encoded', async () => {
    fetchMock.mockResolvedValueOnce(makeOkResponse({ id: 'a b' }))
    await fetchGetLabel('a b')
    expect(calledUrl()).toBe('/api/v1/labels/a%20b')
  })

  it('fetchListJobs sends each label as its own label parameter', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({ labels: ['a', 'b'], status: 'running' })
    const qs = new URLSearchParams(calledUrl().split('?')[1])
    expect(qs.getAll('label')).toEqual(['a', 'b'])
    expect(qs.get('status')).toBe('running')
    expect(calledUrl()).toContain('label=a&label=b')
  })

  it('fetchListJobs sends no label parameter for an empty list', async () => {
    fetchMock.mockResolvedValueOnce(listResponse([]))
    await fetchListJobs({ labels: [] })
    expect(calledUrl()).toBe('/api/v1/jobs')
  })
})
