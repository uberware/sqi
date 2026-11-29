// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { JOB_NOTE_MAX, jobNoteFirstLine, jobNoteLength, normalizeJobNote } from './jobNote'

describe('normalizeJobNote', () => {
  it('turns CRLF and CR into LF and trims', () => {
    expect(normalizeJobNote('  a\r\nb\rc \n')).toBe('a\nb\nc')
  })

  it('keeps inner blank lines and tabs', () => {
    expect(normalizeJobNote('one\n\n\ttwo')).toBe('one\n\n\ttwo')
  })
})

describe('jobNoteLength', () => {
  it('counts code points, as the server does', () => {
    expect(jobNoteLength('😀'.repeat(1000))).toBe(1000)
    expect('😀'.repeat(1000).length).toBe(2000) // what a UTF-16 count would say
  })

  it('counts the normalized text', () => {
    expect(jobNoteLength(' a\r\nb ')).toBe(3)
  })

  it('allows exactly the server limit', () => {
    expect(JOB_NOTE_MAX).toBe(1000)
  })
})

describe('jobNoteFirstLine', () => {
  it('returns the text before the first line break', () => {
    expect(jobNoteFirstLine('wrong camera\nignore')).toBe('wrong camera')
  })

  it('returns a one-line note whole', () => {
    expect(jobNoteFirstLine('approved')).toBe('approved')
  })
})
