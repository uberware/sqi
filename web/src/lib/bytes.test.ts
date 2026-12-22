// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { formatBytes } from '@/lib/bytes'

describe('formatBytes', () => {
  it('shows bytes under a kilobyte whole', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(512)).toBe('512 B')
  })

  it('steps by 1024 with one decimal from KB up', () => {
    expect(formatBytes(1536)).toBe('1.5 KB')
    expect(formatBytes(200 * 1024 ** 2)).toBe('200.0 MB')
    expect(formatBytes(13314398618)).toBe('12.4 GB')
    expect(formatBytes(3 * 1024 ** 4)).toBe('3.0 TB')
  })

  it('moves to the next unit when rounding would show 1024', () => {
    expect(formatBytes(1024 ** 3 - 1)).toBe('1.0 GB')
  })

  it('stays in TB past the last unit', () => {
    expect(formatBytes(2048 * 1024 ** 4)).toBe('2048.0 TB')
  })
})
