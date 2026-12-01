// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { stallTimeoutError } from './stallTimeout'

describe('stallTimeoutError', () => {
  it.each([null, 0, 60, 90, 86400])('accepts %s', (v) => {
    expect(stallTimeoutError(v)).toBeNull()
  })

  it.each([30, 59, 86401, 120000, -60])('rejects %s', (v) => {
    expect(stallTimeoutError(v)).not.toBeNull()
  })
})
