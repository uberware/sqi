// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import LabelChip from './LabelChip'
import styles from './LabelChip.module.css'
import { LABEL_COLORS } from '@/api/types'
import { labelChip } from '@/test/labelChip'

describe('LabelChip', () => {
  it('shows the name, with hidden text for assistive technology', () => {
    render(<LabelChip label={{ name: 'urgent', color: 'red', description: '' }} />)
    const chip = screen.getByText(labelChip('Label: urgent'))
    expect(screen.getByText('urgent')).toBe(chip)
    expect(within(chip).getByText('Label:')).toHaveClass('visuallyHidden')
    // A role-less span's aria-label is not read, so the chip carries none.
    expect(chip).not.toHaveAttribute('aria-label')
  })

  it('shows the full name as the tooltip when there is no description', () => {
    render(<LabelChip label={{ name: 'a-long-label-name', color: 'red', description: '' }} />)
    expect(screen.getByText(labelChip('Label: a-long-label-name'))).toHaveAttribute(
      'title',
      'a-long-label-name',
    )
  })

  it('puts the description in the tooltip and the hidden text', () => {
    render(
      <LabelChip label={{ name: 'client-review', color: 'blue', description: 'Due Friday' }} />,
    )
    const chip = screen.getByText(labelChip('Label: client-review (Due Friday)'))
    expect(chip).toHaveAttribute('title', 'Due Friday')
    expect(within(chip).getByText('(Due Friday)')).toHaveClass('visuallyHidden')
  })

  /** The palette key whose tokens the chip's custom properties name. */
  function colorOf(chip: HTMLElement): { bg: string; text: string } {
    return {
      bg: chip.style.getPropertyValue('--chip-bg'),
      text: chip.style.getPropertyValue('--chip-text'),
    }
  }

  it.each(LABEL_COLORS)("draws a %s label with that color's tokens", (color) => {
    render(<LabelChip label={{ name: 'x', color, description: '' }} />)
    const chip = screen.getByText(labelChip('Label: x'))
    expect(chip).toHaveClass(styles.chip ?? 'chip')
    expect(colorOf(chip)).toEqual({
      bg: `var(--color-label-${color}-bg)`,
      text: `var(--color-label-${color}-text)`,
    })
  })

  it('falls back to gray for a color it does not know', () => {
    // A newer server could add a palette key this client predates.
    const label = { name: 'x', color: 'mauve', description: '' } as unknown as Parameters<
      typeof LabelChip
    >[0]['label']
    render(<LabelChip label={label} />)
    expect(colorOf(screen.getByText(labelChip('Label: x')))).toEqual({
      bg: 'var(--color-label-gray-bg)',
      text: 'var(--color-label-gray-text)',
    })
  })
})
