// SPDX-License-Identifier: AGPL-3.0-or-later

import type { CSSProperties } from 'react'
import { LABEL_COLORS, type Label } from '@/api/types'
import styles from './LabelChip.module.css'

interface LabelChipProps {
  label: Pick<Label, 'name' | 'color' | 'description'>
  className?: string | undefined
}

/**
 * A label as a colored pill. The name is always shown, so the color is never
 * the only signal. A screen reader hears visually hidden text around it
 * ("Label: urgent (Due Friday)"): a plain span has no role, so an aria-label
 * on it would not be read. The tooltip is the description, or the name when
 * there is none, so a name cut short by the chip's width can still be read in
 * full. The color comes from the `--color-label-<key>-bg` and `-text` tokens,
 * through the custom properties the chip's one rule reads. A color this client
 * does not know (a newer server's palette) is drawn gray.
 */
export default function LabelChip({ label, className }: LabelChipProps) {
  const { name, color, description } = label
  const key = (LABEL_COLORS as readonly string[]).includes(color) ? color : 'gray'
  // CSSProperties does not list custom properties.
  const style = {
    '--chip-bg': `var(--color-label-${key}-bg)`,
    '--chip-text': `var(--color-label-${key}-text)`,
  } as CSSProperties
  return (
    <span
      className={[styles.chip, className].filter(Boolean).join(' ')}
      style={style}
      title={description || name}
    >
      <span className="visuallyHidden">{'Label: '}</span>
      {name}
      {description && <span className="visuallyHidden">{` (${description})`}</span>}
    </span>
  )
}
