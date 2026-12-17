// SPDX-License-Identifier: AGPL-3.0-or-later

// Every label palette key needs a background and a text token in both the
// light and the dark theme block of tokens.css, and each pair must meet WCAG
// AA's 4.5:1 for normal text: a label chip's name is small text.

import { describe, expect, it } from 'vitest'
import tokens from './tokens.css?raw'
import { LABEL_COLORS } from '@/api/types'

/** The body of the first rule whose selector is exactly `selector`. */
function block(css: string, selector: string): string {
  const start = css.indexOf(`${selector} {`)
  if (start === -1) throw new Error(`tokens.css has no ${selector} block`)
  const end = css.indexOf('\n}', start)
  return css.slice(start, end)
}

function hexToken(body: string, name: string): string | undefined {
  const match = new RegExp(`${name}:\\s*(#[0-9a-fA-F]{6})\\s*;`).exec(body)
  return match?.[1]
}

/** WCAG 2.x relative luminance of a `#rrggbb` color. */
function luminance(hex: string): number {
  const channels = [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255)
  const [r = 0, g = 0, b = 0] = channels.map((c) =>
    c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4,
  )
  return 0.2126 * r + 0.7152 * g + 0.0722 * b
}

function contrast(a: string, b: string): number {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x)
  return ((hi ?? 0) + 0.05) / ((lo ?? 0) + 0.05)
}

const THEMES = [
  ['light', ':root'],
  ['dark', ":root[data-theme='dark']"],
] as const

describe('label color tokens', () => {
  it('computes contrast the WCAG way', () => {
    expect(contrast('#000000', '#ffffff')).toBeCloseTo(21, 5)
    expect(contrast('#777777', '#ffffff')).toBeCloseTo(4.48, 2)
  })

  it('lists the thirteen palette keys in palette order', () => {
    expect(LABEL_COLORS).toEqual([
      'red',
      'orange',
      'amber',
      'yellow',
      'lime',
      'green',
      'teal',
      'cyan',
      'blue',
      'indigo',
      'purple',
      'pink',
      'gray',
    ])
  })

  describe.each(THEMES)('%s theme', (_theme, selector) => {
    const body = block(tokens, selector)

    it.each(LABEL_COLORS)('%s has a bg/text pair of at least 4.5:1', (key) => {
      const bg = hexToken(body, `--color-label-${key}-bg`)
      const text = hexToken(body, `--color-label-${key}-text`)
      expect(bg, `--color-label-${key}-bg`).toBeDefined()
      expect(text, `--color-label-${key}-text`).toBeDefined()
      expect(contrast(bg ?? '#000000', text ?? '#000000')).toBeGreaterThanOrEqual(4.5)
    })
  })

  // The DCC submitter (clients/submitter, qt/dialog.py _LABEL_COLORS) draws
  // the same chips, so the light theme uses its pairs exactly.
  it('light theme matches the submitter dialog pairs', () => {
    const body = block(tokens, ':root')
    const submitter: Record<string, [string, string]> = {
      red: ['#fecaca', '#7f1d1d'],
      orange: ['#fed7aa', '#7c2d12'],
      amber: ['#fde68a', '#78350f'],
      yellow: ['#fef08a', '#713f12'],
      lime: ['#d9f99d', '#365314'],
      green: ['#bbf7d0', '#14532d'],
      teal: ['#99f6e4', '#134e4a'],
      cyan: ['#a5f3fc', '#164e63'],
      blue: ['#bfdbfe', '#1e3a8a'],
      indigo: ['#c7d2fe', '#312e81'],
      purple: ['#e9d5ff', '#581c87'],
      pink: ['#fbcfe8', '#831843'],
      gray: ['#e5e7eb', '#1f2937'],
    }
    for (const key of LABEL_COLORS) {
      expect([
        hexToken(body, `--color-label-${key}-bg`),
        hexToken(body, `--color-label-${key}-text`),
      ]).toEqual(submitter[key])
    }
  })
})
