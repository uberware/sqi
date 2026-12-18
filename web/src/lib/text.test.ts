// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest'
import { errorMessage, plural } from './text'

describe('plural', () => {
  it('uses the singular for exactly one', () => {
    expect(plural(1, 'job', 'jobs')).toBe('1 job')
  })

  it('uses the plural for zero and many', () => {
    expect(plural(0, 'job', 'jobs')).toBe('0 jobs')
    expect(plural(3, 'parked job', 'parked jobs')).toBe('3 parked jobs')
  })
})

describe('errorMessage', () => {
  it("returns an Error's message", () => {
    expect(errorMessage(new Error('boom'))).toBe('boom')
  })

  it('falls back for anything else', () => {
    expect(errorMessage('boom')).toBe('Unknown error')
    expect(errorMessage(undefined)).toBe('Unknown error')
  })
})
