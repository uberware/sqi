// SPDX-License-Identifier: AGPL-3.0-or-later

import type { Task, TaskStatus } from '@/api/types'
import type { SortDirection } from '@/hooks/useListFilters'

/** A column of a step's task table that can be sorted. */
export type TaskSortField = 'status' | 'worker' | 'start' | 'duration'

export interface TaskSort {
  field: TaskSortField
  dir: SortDirection
}

/** A status pill on the job page; `''` shows every task. */
export type TaskStatusFilter = '' | 'running' | 'waiting' | 'failed' | 'canceled' | 'succeeded'

export const TASK_STATUS_FILTERS: { label: string; value: TaskStatusFilter }[] = [
  { label: 'All', value: '' },
  { label: 'Running', value: 'running' },
  { label: 'Waiting', value: 'waiting' },
  { label: 'Failed', value: 'failed' },
  { label: 'Canceled', value: 'canceled' },
  { label: 'Succeeded', value: 'succeeded' },
]

const FILTER_OF_STATUS: Record<TaskStatus, Exclude<TaskStatusFilter, ''>> = {
  running: 'running',
  assigned: 'running',
  pending: 'waiting',
  ready: 'waiting',
  failed: 'failed',
  canceled: 'canceled',
  succeeded: 'succeeded',
}

/** Status-sort rank, ascending: work in progress first, finished work last. */
const STATUS_RANK: Record<TaskStatus, number> = {
  running: 0,
  assigned: 1,
  ready: 2,
  pending: 3,
  failed: 4,
  canceled: 5,
  succeeded: 6,
}

const TERMINAL: ReadonlySet<TaskStatus> = new Set(['succeeded', 'failed', 'canceled'])

export function matchesStatusFilter(status: TaskStatus, filter: TaskStatusFilter): boolean {
  return filter === '' || FILTER_OF_STATUS[status] === filter
}

export function countByStatusFilter(tasks: readonly Task[]): Record<TaskStatusFilter, number> {
  const counts: Record<TaskStatusFilter, number> = {
    '': tasks.length,
    running: 0,
    waiting: 0,
    failed: 0,
    canceled: 0,
    succeeded: 0,
  }
  for (const t of tasks) counts[FILTER_OF_STATUS[t.status]]++
  return counts
}

/** The sort after a click on `field`: ascending, then descending, then none. */
export function nextTaskSort(
  current: TaskSort | undefined,
  field: TaskSortField,
): TaskSort | undefined {
  if (current?.field !== field) return { field, dir: 'asc' }
  return current.dir === 'asc' ? { field, dir: 'desc' } : undefined
}

export interface TaskSortContext {
  now: number
  workerName: (id: string) => string
}

/** The value a task sorts by, or undefined when it has none (sorted last). */
function sortKey(
  task: Task,
  field: TaskSortField,
  ctx: TaskSortContext,
): number | string | undefined {
  switch (field) {
    case 'status':
      return STATUS_RANK[task.status]
    case 'worker':
      return task.assigned_worker_id === undefined
        ? undefined
        : ctx.workerName(task.assigned_worker_id)
    case 'start':
      return task.assigned_at === undefined ? undefined : Date.parse(task.assigned_at)
    case 'duration': {
      if (task.assigned_at === undefined) return undefined
      // Same rule as the Duration column: a finished task ends at its last update.
      const end = TERMINAL.has(task.status) ? Date.parse(task.updated_at) : ctx.now
      return end - Date.parse(task.assigned_at)
    }
  }
}

function compareKeys(a: number | string, b: number | string): number {
  if (typeof a === 'number' && typeof b === 'number') return a - b
  return String(a).localeCompare(String(b))
}

/** A sorted copy of `tasks`; with no sort, the input order. Ties keep input order. */
export function sortTasks(
  tasks: readonly Task[],
  sort: TaskSort | undefined,
  ctx: TaskSortContext,
): Task[] {
  const out = [...tasks]
  if (sort === undefined) return out
  const sign = sort.dir === 'asc' ? 1 : -1
  const keys = new Map(out.map((t) => [t, sortKey(t, sort.field, ctx)]))
  return out.sort((x, y) => {
    const a = keys.get(x)
    const b = keys.get(y)
    if (a === undefined || b === undefined) {
      if (a === b) return 0
      return a === undefined ? 1 : -1
    }
    return sign * compareKeys(a, b)
  })
}
