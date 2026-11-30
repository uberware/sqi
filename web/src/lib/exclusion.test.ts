// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { exclusionState } from './exclusion'

describe('exclusionState', () => {
  const until = '2026-11-28T14:30:00Z'
  const clock = new Date(until).toLocaleTimeString(undefined, {
    hour: '2-digit',
    minute: '2-digit',
  })

  it('says until when the exclusion has not ended', () => {
    expect(exclusionState(until, Date.parse('2026-11-28T14:00:00Z'))).toBe(
      `excluded until ${clock}`,
    )
  })

  it('says probing once the exclusion has ended', () => {
    expect(exclusionState(until, Date.parse('2026-11-28T14:30:00Z'))).toBe('probing')
    expect(exclusionState(until, Date.parse('2026-11-28T16:00:00Z'))).toBe('probing')
  })
})
