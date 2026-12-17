// SPDX-License-Identifier: AGPL-3.0-or-later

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
 * full. A color this client does not know (a newer server's palette) is drawn
 * gray.
 */
export default function LabelChip({ label, className }: LabelChipProps) {
  const { name, color, description } = label
  const key = (LABEL_COLORS as readonly string[]).includes(color) ? color : 'gray'
  return (
    <span
      className={[styles.chip, styles[key], className].filter(Boolean).join(' ')}
      title={description || name}
    >
      <span className="visuallyHidden">{'Label: '}</span>
      {name}
      {description && <span className="visuallyHidden">{` (${description})`}</span>}
    </span>
  )
}
