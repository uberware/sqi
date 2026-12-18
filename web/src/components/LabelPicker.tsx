// SPDX-License-Identifier: AGPL-3.0-or-later

/**
 * Chooses the labels a job (or a product's defaults) carries, from the farm's
 * labels. The chosen labels show as chips, each with a remove button; `fixed`
 * labels (a product's defaults, which a submission always carries) show as
 * chips with no way to remove them. A native select offers only the labels
 * neither chosen nor fixed, and an Add button commits its choice, so the whole
 * control is keyboard operable with no custom key handling. Choosing in the
 * select never adds on its own: a closed select on Windows and Linux fires
 * `change` on every arrow key, so reading the options would add each one.
 * After an add or a remove, focus returns to the select (a removed chip's
 * button goes with it). Once [MAX_LABELS] are chosen, fixed ones included,
 * Add is disabled and a note says why; the select stays enabled, so focus
 * stays on it and the note is read as its description. Names compare
 * ignoring case, as the server matches them.
 *
 * The `stacked` layout puts the select under the chips. The `inline` layout
 * puts them on one row, the chips at the start and the select and Add button
 * at the end, for a filter bar.
 */

import { useEffect, useId, useRef, useState } from 'react'
import { useLabels } from '@/api/queries'
import { MAX_LABELS, type Label } from '@/api/types'
import { X } from '@/components/icons'
import LabelChip from './LabelChip'
import styles from './LabelPicker.module.css'

export interface LabelPickerProps {
  /** Names of the chosen labels. */
  value: string[]
  /** Called with the new list of names. */
  onChange: (names: string[]) => void
  /** Labels always carried, shown but not removable or offered. */
  fixed?: Label[]
  disabled?: boolean
  /** Id of a visible label naming the picker; without it the group is named "Labels". */
  'aria-labelledby'?: string
  /** `stacked` (the default) or `inline`; see the component comment. */
  layout?: 'stacked' | 'inline'
}

const fold = (name: string) => name.toLowerCase()

export default function LabelPicker({
  value,
  onChange,
  fixed = [],
  disabled = false,
  'aria-labelledby': labelledBy,
  layout = 'stacked',
}: LabelPickerProps) {
  const { data: labels, isLoading, isError } = useLabels()
  const byName = new Map((labels ?? []).map((l) => [fold(l.name), l]))

  const fixedNames = new Set(fixed.map((l) => fold(l.name)))
  const chosen = value.filter((name) => !fixedNames.has(fold(name)))
  const taken = new Set([...fixedNames, ...chosen.map(fold)])
  const available = (labels ?? []).filter((l) => !taken.has(fold(l.name)))
  const full = taken.size >= MAX_LABELS
  const limitId = useId()
  const limitNote = full ? { 'aria-describedby': limitId } : {}

  const addRef = useRef<HTMLSelectElement>(null)
  const refocus = useRef(false)
  useEffect(() => {
    if (!refocus.current) return
    refocus.current = false
    addRef.current?.focus()
  }, [value])

  const remove = (name: string) => {
    refocus.current = true
    onChange(value.filter((v) => fold(v) !== fold(name)))
  }
  // The choice waiting for Add; dropped once it is no longer on offer.
  const [pending, setPending] = useState('')
  const pendingLabel = available.find((l) => fold(l.name) === fold(pending))
  const add = () => {
    if (!pendingLabel || full) return
    refocus.current = true
    setPending('')
    onChange([...value, pendingLabel.name])
  }

  const group = labelledBy ? { 'aria-labelledby': labelledBy } : { 'aria-label': 'Labels' }

  return (
    <div
      role="group"
      {...group}
      className={[styles.picker, layout === 'inline' ? styles.inline : '']
        .filter(Boolean)
        .join(' ')}
    >
      {(fixed.length > 0 || chosen.length > 0) && (
        <ul className={styles.chips}>
          {fixed.map((l) => (
            <li key={`fixed-${l.id}`} className={styles.item}>
              <LabelChip label={l} />
              <span className="visuallyHidden">(added by default)</span>
            </li>
          ))}
          {chosen.map((name) => {
            const known = byName.get(fold(name))
            const shown = known ?? { name, color: 'gray' as const, description: '' }
            return (
              <li key={fold(name)} className={styles.item}>
                <LabelChip label={shown} />
                <button
                  type="button"
                  className={styles.remove}
                  onClick={() => remove(name)}
                  disabled={disabled}
                  aria-label={`Remove label ${shown.name}`}
                  title={`Remove label ${shown.name}`}
                >
                  <X size={12} />
                </button>
              </li>
            )
          })}
        </ul>
      )}
      {isLoading ? (
        <p className={styles.note}>Loading labels…</p>
      ) : isError ? (
        <p className={styles.note}>Labels could not be loaded.</p>
      ) : (labels ?? []).length === 0 ? (
        <p className={styles.note}>No labels have been defined yet.</p>
      ) : (
        <div className={styles.addRow}>
          <select
            ref={addRef}
            className={styles.add}
            aria-label="Add a label"
            value={pendingLabel?.name ?? ''}
            onChange={(e) => setPending(e.target.value)}
            disabled={disabled || available.length === 0}
            {...limitNote}
          >
            <option value="">
              {available.length === 0 ? 'All labels added' : 'Choose a label…'}
            </option>
            {available.map((l) => (
              <option key={l.id} value={l.name} title={l.description || undefined}>
                {l.name}
              </option>
            ))}
          </select>
          <button
            type="button"
            className={styles.addButton}
            onClick={add}
            disabled={disabled || full || !pendingLabel}
            {...limitNote}
          >
            Add label
          </button>
          {full && (
            <p id={limitId} className={styles.note}>
              {`At most ${MAX_LABELS} labels; remove one to add another.`}
            </p>
          )}
        </div>
      )}
    </div>
  )
}
