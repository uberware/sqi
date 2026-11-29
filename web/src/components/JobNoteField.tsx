// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useId, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import { ApiError } from '@/api/client'
import { useSetJobNote } from '@/api/mutations'
import { JOB_NOTE_MAX, jobNoteLength } from '@/lib/jobNote'
import styles from './JobNoteField.module.css'

function cx(...names: (string | undefined)[]): string {
  return names.filter((n) => n !== undefined && n !== '').join(' ')
}

interface JobNoteFieldProps {
  jobId: string
  note: string | undefined
  /** Whether the viewer may change the note (`jobs.write`); any job status. */
  editable: boolean
  /** Extra class for the root element, for the parent's layout. */
  className?: string | undefined
}

/**
 * A job's note, with an inline editor when the viewer may change it. Renders
 * nothing for a viewer who cannot edit a job that has no note.
 */
export default function JobNoteField({ jobId, note, editable, className }: JobNoteFieldProps) {
  const [editing, setEditing] = useState(false)
  const [text, setText] = useState('')
  const setNote = useSetJobNote()
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const editRef = useRef<HTMLButtonElement>(null)
  const wasEditing = useRef(false)
  const inputId = useId()
  const countId = useId()

  useEffect(() => {
    if (editing) textareaRef.current?.focus()
    else if (wasEditing.current) editRef.current?.focus()
    wasEditing.current = editing
  }, [editing])

  const hasNote = note !== undefined && note !== ''

  if (!editing) {
    if (!hasNote && !editable) return null
    return (
      <section className={cx(styles.block, className)} aria-label="Note">
        {hasNote && (
          <p className={styles.text} data-testid="job-note-text">
            {note}
          </p>
        )}
        {editable && (
          <button
            ref={editRef}
            type="button"
            className={styles.link}
            onClick={() => {
              setText(note ?? '')
              setNote.reset()
              setEditing(true)
            }}
          >
            {hasNote ? 'Edit note' : 'Add note'}
          </button>
        )}
      </section>
    )
  }

  const length = jobNoteLength(text)
  const tooLong = length > JOB_NOTE_MAX

  function save(e: FormEvent) {
    e.preventDefault()
    if (tooLong) return
    setNote.mutate({ id: jobId, note: text }, { onSuccess: () => setEditing(false) })
  }

  const errorMessage =
    setNote.error instanceof ApiError && setNote.error.detail !== ''
      ? setNote.error.detail
      : 'Could not save the note.'

  return (
    <form className={cx(styles.form, className)} onSubmit={save}>
      <label htmlFor={inputId} className={styles.label}>
        Note
      </label>
      <textarea
        ref={textareaRef}
        id={inputId}
        className={styles.textarea}
        rows={3}
        value={text}
        aria-invalid={tooLong}
        aria-describedby={countId}
        onChange={(e) => setText(e.target.value)}
      />
      <span className={styles.footer}>
        <span id={countId} className={tooLong ? styles.countOver : styles.count}>
          {length} / {JOB_NOTE_MAX}
        </span>
        <span className={styles.actions}>
          <button type="submit" className={styles.link} disabled={tooLong || setNote.isPending}>
            Save
          </button>
          <button type="button" className={styles.link} onClick={() => setEditing(false)}>
            Cancel
          </button>
        </span>
      </span>
      {setNote.isError && (
        <span role="alert" className={styles.error}>
          {errorMessage}
        </span>
      )}
    </form>
  )
}
