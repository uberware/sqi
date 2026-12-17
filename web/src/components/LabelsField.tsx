// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useId, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import { ApiError } from '@/api/client'
import type { Label } from '@/api/types'
import LabelChip from './LabelChip'
import LabelPicker from './LabelPicker'
import styles from './LabelsField.module.css'

interface LabelsFieldProps {
  /** The labels shown, in the order given. */
  labels: Label[]
  /** Whether the viewer may change them. */
  editable: boolean
  /** Sends the full replacement set of names; rejects with the reason it failed. */
  onSave: (names: string[]) => Promise<unknown>
  /** Names the region, the editor and its buttons ("Edit labels"). */
  title?: string
  /** Shown in place of the chips when there are none and the viewer cannot edit. */
  emptyText?: string
  /** Extra class for the root element, for the parent's layout. */
  className?: string | undefined
}

/**
 * A set of labels as chips, with an inline editor (a {@link LabelPicker} and
 * Save) when the viewer may change them; the same pattern as `JobNoteField`.
 * Renders nothing for a viewer who cannot edit an empty set, unless
 * `emptyText` is given. Every chosen label is removable, and Save sends the
 * whole set.
 */
export default function LabelsField({
  labels,
  editable,
  onSave,
  title = 'Labels',
  emptyText,
  className,
}: LabelsFieldProps) {
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState<string[]>([])
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState<unknown>(null)
  const editorRef = useRef<HTMLDivElement>(null)
  const saveRef = useRef<HTMLButtonElement>(null)
  const editRef = useRef<HTMLButtonElement>(null)
  const wasEditing = useRef(false)
  const titleId = useId()
  const noun = title.toLowerCase()

  // Focus the picker on opening, and the Edit button on closing. On opening
  // the picker's select takes focus, not a remove button, where a stray Enter
  // would drop a label; with no enabled select (labels loading, or every one
  // on), its first enabled button does, or else Save.
  useEffect(() => {
    if (editing) {
      const editor = editorRef.current
      const first =
        editor?.querySelector<HTMLElement>('select:enabled') ??
        editor?.querySelector<HTMLElement>('button:enabled')
      ;(first ?? saveRef.current)?.focus()
    } else if (wasEditing.current) {
      editRef.current?.focus()
    }
    wasEditing.current = editing
  }, [editing])

  const rootClass = (base: string | undefined) => [base, className].filter(Boolean).join(' ')

  if (!editing) {
    const none = labels.length === 0
    if (none && !editable && emptyText === undefined) return null
    return (
      <section className={rootClass(styles.block)} aria-label={title}>
        {none ? (
          !editable && <span className={styles.empty}>{emptyText}</span>
        ) : (
          <ul className={styles.chips}>
            {labels.map((l) => (
              <li key={l.id} className={styles.item}>
                <LabelChip label={l} />
              </li>
            ))}
          </ul>
        )}
        {editable && (
          <button
            ref={editRef}
            type="button"
            className={styles.link}
            onClick={() => {
              setDraft(labels.map((l) => l.name))
              setError(null)
              setEditing(true)
            }}
          >
            {none ? `Add ${noun}` : `Edit ${noun}`}
          </button>
        )}
      </section>
    )
  }

  async function save(e: FormEvent) {
    e.preventDefault()
    setSaving(true)
    setError(null)
    try {
      await onSave(draft)
      setEditing(false)
    } catch (err) {
      setError(err)
    } finally {
      setSaving(false)
    }
  }

  const errorMessage =
    error instanceof ApiError && error.detail !== '' ? error.detail : `Could not save the ${noun}.`

  return (
    <form className={rootClass(styles.form)} onSubmit={(e) => void save(e)}>
      <span id={titleId} className={styles.label}>
        {title}
      </span>
      <div ref={editorRef}>
        <LabelPicker
          value={draft}
          onChange={setDraft}
          disabled={saving}
          aria-labelledby={titleId}
        />
      </div>
      <span className={styles.actions}>
        <button
          ref={saveRef}
          type="submit"
          className={styles.link}
          disabled={saving}
          aria-label={`Save ${noun}`}
        >
          Save
        </button>
        <button
          type="button"
          className={styles.link}
          onClick={() => setEditing(false)}
          aria-label={`Cancel editing ${noun}`}
        >
          Cancel
        </button>
      </span>
      {error !== null && (
        <span role="alert" className={styles.error}>
          {errorMessage}
        </span>
      )}
    </form>
  )
}
