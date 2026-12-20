// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { formatInteger } from '@/lib/number'

describe('formatInteger', () => {
  it('groups digits the way the given locale does', () => {
    expect(formatInteger(1234567, 'en-US')).toBe('1,234,567')
    expect(formatInteger(1234567, 'de-DE')).toBe('1.234.567')
  })

  it("defaults to the runtime's locale, as dates do", () => {
    expect(formatInteger(1234567)).toBe((1234567).toLocaleString())
  })
})
