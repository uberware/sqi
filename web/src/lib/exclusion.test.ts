// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { formatClock } from './time'
import { exclusionState, exclusionSummary } from './exclusion'

describe('exclusionState', () => {
  const now = new Date(2026, 10, 28, 14, 0, 0)
  const until = new Date(2026, 10, 28, 14, 30, 0)

  it('says until when the exclusion has not ended', () => {
    expect(exclusionState(until.toISOString(), now.getTime())).toBe(
      `excluded until ${formatClock(until.getTime(), now.getTime())}`,
    )
  })

  it('adds the weekday when the exclusion ends on another day', () => {
    const late = new Date(2026, 10, 28, 23, 50, 0)
    const nextDay = new Date(2026, 10, 29, 0, 20, 0) // a Sunday
    expect(exclusionState(nextDay.toISOString(), late.getTime())).toBe(
      `excluded until ${formatClock(nextDay.getTime(), late.getTime())}`,
    )
  })

  it('says probing once the exclusion has ended', () => {
    expect(exclusionState(until.toISOString(), until.getTime())).toBe('probing')
    expect(exclusionState(until.toISOString(), until.getTime() + 3600_000)).toBe('probing')
  })
})

describe('exclusionSummary', () => {
  const now = new Date(2026, 10, 28, 14, 0, 0).getTime()
  const until = new Date(2026, 10, 28, 14, 30, 0).toISOString()
  const clock = formatClock(Date.parse(until), now)

  it('pluralises the failure count', () => {
    expect(exclusionSummary(1, until, now)).toBe(`1 failure · excluded until ${clock}`)
    expect(exclusionSummary(3, until, now)).toBe(`3 failures · excluded until ${clock}`)
  })

  it('reports probing after the exclusion ends', () => {
    expect(exclusionSummary(2, until, now + 3600_000)).toBe('2 failures · probing')
  })
})
