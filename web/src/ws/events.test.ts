// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import {
  isFarmAlertEvent,
  isJobEvent,
  isLabelsEvent,
  isStaleEvent,
  isTaskEvent,
  isWorkerEvent,
} from './events'

describe('isStaleEvent', () => {
  const current = { updated_at: '2024-01-01T10:05:00Z' }

  it.each([
    ['older than the held state', '2024-01-01T10:01:00Z', true],
    ['at the same instant', '2024-01-01T10:05:00Z', false],
    ['newer than the held state', '2024-01-01T10:06:00Z', false],
    ['sub-second older', '2024-01-01T10:04:59.999Z', true],
    ['unparseable', 'not-a-time', false],
  ])('event %s (%s) is stale: %s', (_label, eventAt, want) => {
    expect(isStaleEvent({ updated_at: eventAt }, current)).toBe(want)
  })

  it('is never stale when the held timestamp is unparseable', () => {
    expect(isStaleEvent({ updated_at: '2024-01-01T10:01:00Z' }, { updated_at: '' })).toBe(false)
  })
})

describe('farm alert events', () => {
  const alert = { kind: 'farm_alert', farm_id: 'f1', reason: 'r' }
  const worker = { kind: 'status', worker_id: 'w1', status: 'online' }

  it('isFarmAlertEvent accepts a farm alert, including a cleared one', () => {
    expect(isFarmAlertEvent(alert)).toBe(true)
    expect(isFarmAlertEvent({ ...alert, reason: '' })).toBe(true)
  })

  it('isFarmAlertEvent rejects a worker push and malformed payloads', () => {
    expect(isFarmAlertEvent(worker)).toBe(false)
    expect(isFarmAlertEvent({ worker_id: 'w1', status: 'online' })).toBe(false)
    expect(isFarmAlertEvent({ kind: 'farm_alert', farm_id: 'f1' })).toBe(false)
    expect(isFarmAlertEvent(null)).toBe(false)
  })

  it('isWorkerEvent rejects a farm alert and accepts a worker push', () => {
    expect(isWorkerEvent(alert)).toBe(false)
    expect(isWorkerEvent(worker)).toBe(true)
  })
})

describe('labels events', () => {
  const push = { kind: 'labels' }

  it('isLabelsEvent accepts the labels push', () => {
    expect(isLabelsEvent(push)).toBe(true)
  })

  it('isLabelsEvent rejects job, task and malformed payloads', () => {
    const job = { job_id: 'j1', status: 'running', change: 'labels', updated_at: '' }
    expect(isLabelsEvent(job)).toBe(false)
    expect(isLabelsEvent({ job_id: 'j1', task_id: 't1', status: 'running', kind: 'status' })).toBe(
      false,
    )
    expect(isLabelsEvent({ kind: 'farm_alert' })).toBe(false)
    expect(isLabelsEvent(null)).toBe(false)
    expect(isLabelsEvent('labels')).toBe(false)
  })

  it('the job and task guards ignore the labels push, which names no job', () => {
    expect(isJobEvent(push)).toBe(false)
    expect(isTaskEvent(push)).toBe(false)
  })
})
