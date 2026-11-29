// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import type { Task, TaskStatus } from '@/api/types'
import {
  TASK_STATUS_FILTERS,
  countByStatusFilter,
  matchesStatusFilter,
  nextTaskSort,
  sortTasks,
} from './taskSort'

function task(overrides: Partial<Task> = {}): Task {
  return {
    id: 't',
    job_id: 'j',
    step_id: 's',
    name: 'task',
    status: 'pending',
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

const NOW = Date.parse('2026-01-01T01:00:00Z')
const ctx = { now: NOW, workerName: (id: string) => id }
const ids = (tasks: readonly Task[]) => tasks.map((t) => t.id)

describe('sortTasks', () => {
  const ALL: TaskStatus[] = [
    'succeeded',
    'pending',
    'running',
    'failed',
    'assigned',
    'canceled',
    'ready',
  ]
  const byStatus = ALL.map((status) => task({ id: status, status }))

  it('puts running first when sorting by status ascending', () => {
    expect(ids(sortTasks(byStatus, { field: 'status', dir: 'asc' }, ctx))).toEqual([
      'running',
      'assigned',
      'ready',
      'pending',
      'failed',
      'canceled',
      'succeeded',
    ])
  })

  it('reverses the status order when descending', () => {
    expect(ids(sortTasks(byStatus, { field: 'status', dir: 'desc' }, ctx))).toEqual([
      'succeeded',
      'canceled',
      'failed',
      'pending',
      'ready',
      'assigned',
      'running',
    ])
  })

  it('keeps ties in input order in both directions', () => {
    const tasks = [task({ id: 'a', status: 'running' }), task({ id: 'b', status: 'running' })]
    expect(ids(sortTasks(tasks, { field: 'status', dir: 'asc' }, ctx))).toEqual(['a', 'b'])
    expect(ids(sortTasks(tasks, { field: 'status', dir: 'desc' }, ctx))).toEqual(['a', 'b'])
  })

  it('sorts tasks with no start time last in both directions', () => {
    const tasks = [
      task({ id: 'none' }),
      task({ id: 'late', assigned_at: '2026-01-01T00:30:00Z' }),
      task({ id: 'early', assigned_at: '2026-01-01T00:10:00Z' }),
    ]
    expect(ids(sortTasks(tasks, { field: 'start', dir: 'asc' }, ctx))).toEqual([
      'early',
      'late',
      'none',
    ])
    expect(ids(sortTasks(tasks, { field: 'start', dir: 'desc' }, ctx))).toEqual([
      'late',
      'early',
      'none',
    ])
  })

  it('sorts by worker name and puts unassigned tasks last in both directions', () => {
    const names = new Map([
      ['w1', 'zulu'],
      ['w2', 'alpha'],
    ])
    const named = { now: NOW, workerName: (id: string) => names.get(id) ?? id }
    const tasks = [
      task({ id: 'none' }),
      task({ id: 'z', assigned_worker_id: 'w1' }),
      task({ id: 'a', assigned_worker_id: 'w2' }),
    ]
    expect(ids(sortTasks(tasks, { field: 'worker', dir: 'asc' }, named))).toEqual([
      'a',
      'z',
      'none',
    ])
    expect(ids(sortTasks(tasks, { field: 'worker', dir: 'desc' }, named))).toEqual([
      'z',
      'a',
      'none',
    ])
  })

  it('measures a running task up to now and a finished one up to its last update', () => {
    const tasks = [
      task({
        id: 'running',
        status: 'running',
        assigned_at: new Date(NOW - 100_000).toISOString(),
        updated_at: new Date(NOW - 99_000).toISOString(),
      }),
      task({
        id: 'done',
        status: 'succeeded',
        assigned_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:10Z',
      }),
      task({ id: 'unstarted' }),
    ]
    expect(ids(sortTasks(tasks, { field: 'duration', dir: 'asc' }, ctx))).toEqual([
      'done',
      'running',
      'unstarted',
    ])
  })

  it('sorts a negative duration (clock skew) last, as the column shows no value', () => {
    const tasks = [
      task({ id: 'ahead', status: 'running', assigned_at: new Date(NOW + 5_000).toISOString() }),
      task({ id: 'started', status: 'running', assigned_at: new Date(NOW - 5_000).toISOString() }),
    ]
    expect(ids(sortTasks(tasks, { field: 'duration', dir: 'asc' }, ctx))).toEqual([
      'started',
      'ahead',
    ])
  })

  it('returns the input unchanged when no sort is chosen', () => {
    const tasks = [task({ id: 'b', status: 'succeeded' }), task({ id: 'a', status: 'running' })]
    expect(sortTasks(tasks, undefined, ctx)).toBe(tasks)
  })
})

describe('nextTaskSort', () => {
  it('cycles ascending, descending, then back to the default order', () => {
    expect(nextTaskSort(undefined, 'status')).toEqual({ field: 'status', dir: 'asc' })
    expect(nextTaskSort({ field: 'status', dir: 'asc' }, 'status')).toEqual({
      field: 'status',
      dir: 'desc',
    })
    expect(nextTaskSort({ field: 'status', dir: 'desc' }, 'status')).toBeUndefined()
  })

  it('starts ascending when switching to another column', () => {
    expect(nextTaskSort({ field: 'status', dir: 'desc' }, 'start')).toEqual({
      field: 'start',
      dir: 'asc',
    })
  })
})

describe('status filters', () => {
  it('lists the pills in order', () => {
    expect(TASK_STATUS_FILTERS).toEqual([
      { label: 'All', value: '' },
      { label: 'Running', value: 'running' },
      { label: 'Waiting', value: 'waiting' },
      { label: 'Failed', value: 'failed' },
      { label: 'Canceled', value: 'canceled' },
      { label: 'Succeeded', value: 'succeeded' },
    ])
  })

  it('groups assigned with running and pending with ready', () => {
    expect(matchesStatusFilter('assigned', 'running')).toBe(true)
    expect(matchesStatusFilter('ready', 'waiting')).toBe(true)
    expect(matchesStatusFilter('pending', 'waiting')).toBe(true)
    expect(matchesStatusFilter('running', 'waiting')).toBe(false)
    expect(matchesStatusFilter('succeeded', 'failed')).toBe(false)
  })

  it('matches every status under All', () => {
    const all: TaskStatus[] = [
      'pending',
      'ready',
      'assigned',
      'running',
      'succeeded',
      'failed',
      'canceled',
    ]
    for (const s of all) expect(matchesStatusFilter(s, '')).toBe(true)
  })

  it('counts tasks per pill', () => {
    const tasks = (
      ['pending', 'ready', 'assigned', 'running', 'succeeded', 'failed', 'canceled'] as const
    ).map((status) => task({ status }))
    expect(countByStatusFilter(tasks)).toEqual({
      '': 7,
      running: 2,
      waiting: 2,
      failed: 1,
      canceled: 1,
      succeeded: 1,
    })
  })
})
