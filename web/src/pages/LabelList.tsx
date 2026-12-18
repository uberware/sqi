// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useId, useRef, useState } from 'react'
import type { FormEvent, KeyboardEvent } from 'react'
import PageHeader from '@/components/PageHeader'
import ErrorBanner from '@/components/ErrorBanner'
import IconButton from '@/components/IconButton'
import LabelChip from '@/components/LabelChip'
import { Pencil, Trash } from '@/components/icons'
import { useToast } from '@/components/Toast'
import { useQueryClient } from '@tanstack/react-query'
import { queryKeys, useLabels } from '@/api/queries'
import { useCreateLabel, useDeleteLabel, useUpdateLabel } from '@/api/mutations'
import { LABEL_COLORS } from '@/api/types'
import type { Label, LabelColor, UpdateLabelInput } from '@/api/types'
import { errorMessage, plural } from '@/lib/text'
import { useWebSocket } from '@/ws/context'
import { isJobEvent } from '@/ws/events'
import styles from './LabelList.module.css'

// The server's rules, mirrored for quick feedback; the server stays authoritative.
const NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$/
const NAME_MAX = 32
const DESCRIPTION_MAX = 200
const NAME_HINT =
  '1–32 letters, digits, dots, underscores or hyphens, starting with a letter or digit.'

const NEW_LABEL: LabelValues = { name: '', color: 'gray', description: '' }

interface LabelValues {
  name: string
  color: LabelColor
  description: string
}

/** The delete confirmation, naming what carries the label when the counts are known. */
function deletePrompt(label: Label): string {
  const { job_count: jobs, product_count: products } = label
  const usage =
    jobs !== undefined && products !== undefined
      ? ` Used by ${plural(jobs, 'job', 'jobs')} and ${plural(products, 'product', 'products')}, which will lose it.`
      : ''
  return `Delete label "${label.name}"?${usage} This cannot be undone.`
}

/**
 * The fields the user edited: those that differ from what the form opened
 * with, not from the label now. A labels push can refresh the label while the
 * form is open, and diffing against that would send back the opened values
 * and undo another admin's change. Empty when nothing was edited.
 */
function changes(opened: LabelValues, values: LabelValues): UpdateLabelInput {
  const input: UpdateLabelInput = {}
  if (values.name !== opened.name) input.name = values.name
  if (values.color !== opened.color) input.color = values.color
  if (values.description !== opened.description) input.description = values.description
  return input
}

interface ColorPickerProps {
  value: LabelColor
  onChange: (color: LabelColor) => void
}

/**
 * The palette as native radios, so the arrow keys move the choice. Each radio
 * is named by its color key and shows that color's chip.
 */
function ColorPicker({ value, onChange }: ColorPickerProps) {
  const group = useId()
  const legend = `${group}-legend`
  return (
    <fieldset className={styles.colors} role="radiogroup" aria-labelledby={legend}>
      <legend id={legend} className={styles.label}>
        Color
      </legend>
      <div className={styles.swatches}>
        {LABEL_COLORS.map((color) => (
          <label key={color} className={styles.swatch}>
            <input
              type="radio"
              className={styles.radio}
              name={group}
              value={color}
              checked={value === color}
              onChange={() => onChange(color)}
              aria-label={color}
            />
            <span className={styles.swatchChip} aria-hidden="true">
              <LabelChip label={{ name: color, color, description: '' }} />
            </span>
          </label>
        ))}
      </div>
    </fieldset>
  )
}

interface LabelFormProps {
  /** The form's accessible name. */
  title: string
  initial: LabelValues
  submitText: string
  /**
   * Sends the values, given with those the form opened with (a later `initial`
   * is ignored); a rejection's message is shown in the form.
   */
  onSubmit: (values: LabelValues, opened: LabelValues) => Promise<void>
  onCancel: () => void
}

/** Name, color and description of a new or an existing label. Escape cancels. */
function LabelForm({ title, initial, submitText, onSubmit, onCancel }: LabelFormProps) {
  const id = useId()
  const [opened] = useState(initial)
  const [values, setValues] = useState(initial)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const nameRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    nameRef.current?.focus()
  }, [])

  const nameInvalid = values.name !== '' && !NAME_PATTERN.test(values.name)
  const canSubmit = NAME_PATTERN.test(values.name) && !busy

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    if (!canSubmit) return
    setBusy(true)
    setError(null)
    try {
      await onSubmit(values, opened)
    } catch (err) {
      setError(errorMessage(err))
      setBusy(false)
    }
  }

  function handleKeyDown(e: KeyboardEvent) {
    if (e.key === 'Escape') onCancel()
  }

  return (
    <form
      className={styles.form}
      aria-label={title}
      onSubmit={(e) => void handleSubmit(e)}
      onKeyDown={handleKeyDown}
      noValidate
    >
      {error !== null && <ErrorBanner>{error}</ErrorBanner>}
      <div className={styles.field}>
        <label htmlFor={`${id}-name`} className={styles.label}>
          Name
        </label>
        <input
          id={`${id}-name`}
          ref={nameRef}
          className={styles.input}
          value={values.name}
          maxLength={NAME_MAX}
          onChange={(e) => setValues((v) => ({ ...v, name: e.target.value }))}
          required
          aria-required="true"
          aria-invalid={nameInvalid}
          aria-describedby={`${id}-name-hint`}
        />
        <span id={`${id}-name-hint`} className={nameInvalid ? styles.hintError : styles.hint}>
          {NAME_HINT}
        </span>
      </div>

      <ColorPicker value={values.color} onChange={(color) => setValues((v) => ({ ...v, color }))} />

      <div className={styles.field}>
        <label htmlFor={`${id}-description`} className={styles.label}>
          Description (optional)
        </label>
        {/* One line: the server refuses control characters, so Enter submits. */}
        <input
          id={`${id}-description`}
          className={styles.input}
          value={values.description}
          maxLength={DESCRIPTION_MAX}
          onChange={(e) => setValues((v) => ({ ...v, description: e.target.value }))}
        />
      </div>

      <div className={styles.footer}>
        <button type="submit" className={styles.submitBtn} disabled={!canSubmit}>
          {submitText}
        </button>
        <button type="button" className={styles.cancelBtn} onClick={onCancel}>
          Cancel
        </button>
      </div>
    </form>
  )
}

/** Where focus goes once a form closes: the New button, or a row's Edit button. */
type FocusTarget = { kind: 'new' } | { kind: 'edit'; id: string }

export default function LabelList() {
  const { data: labels, isLoading, isError, error } = useLabels()
  const createLabel = useCreateLabel()
  const updateLabel = useUpdateLabel()
  const deleteLabel = useDeleteLabel()
  const { showToast } = useToast()
  const queryClient = useQueryClient()
  // A job's labels changing moves the usage counts.
  useWebSocket('jobs', (payload) => {
    if (isJobEvent(payload) && payload.change === 'labels') {
      void queryClient.invalidateQueries({ queryKey: queryKeys.labels.all })
    }
  })

  const [creating, setCreating] = useState(false)
  const [editingId, setEditingId] = useState<string | null>(null)
  const [deletingId, setDeletingId] = useState<string | null>(null)
  const [deleteError, setDeleteError] = useState<string | null>(null)

  const newBtnRef = useRef<HTMLButtonElement>(null)
  const editBtnRefs = useRef(new Map<string, HTMLButtonElement>())
  const focusAfterClose = useRef<FocusTarget | null>(null)

  // Return focus to the control that opened a form once the form has gone.
  useEffect(() => {
    const target = focusAfterClose.current
    if (target === null) return
    focusAfterClose.current = null
    const el = target.kind === 'new' ? newBtnRef.current : editBtnRefs.current.get(target.id)
    el?.focus()
  })

  // Rows keep the server's order: by name, ignoring case.
  const rows = labels ?? []

  function closeCreate() {
    focusAfterClose.current = { kind: 'new' }
    setCreating(false)
  }

  function closeEdit(id: string) {
    focusAfterClose.current = { kind: 'edit', id }
    setEditingId(null)
  }

  async function handleCreate(values: LabelValues) {
    await createLabel.mutateAsync({
      name: values.name,
      color: values.color,
      ...(values.description !== '' ? { description: values.description } : {}),
    })
    showToast(`Label "${values.name}" created`, 'success')
    closeCreate()
  }

  async function handleUpdate(label: Label, values: LabelValues, opened: LabelValues) {
    const input = changes(opened, values)
    if (Object.keys(input).length > 0) {
      await updateLabel.mutateAsync({ id: label.id, input })
      showToast(`Label "${values.name}" saved`, 'success')
    }
    closeEdit(label.id)
  }

  async function handleDelete(label: Label) {
    if (!window.confirm(deletePrompt(label))) return
    setDeletingId(label.id)
    setDeleteError(null)
    try {
      await deleteLabel.mutateAsync(label.id)
      if (editingId === label.id) setEditingId(null)
      showToast(`Label "${label.name}" deleted`, 'success')
    } catch (e) {
      setDeleteError(`Failed to delete label "${label.name}": ${errorMessage(e)}`)
    } finally {
      setDeletingId(null)
    }
  }

  return (
    <div className={styles.page}>
      <PageHeader
        title="Labels"
        backTo="/admin"
        subtitle={isLoading ? 'Loading…' : plural(rows.length, 'label', 'labels')}
        action={
          <button
            ref={newBtnRef}
            type="button"
            className={styles.newBtn}
            aria-expanded={creating}
            onClick={() => (creating ? closeCreate() : setCreating(true))}
          >
            + New label
          </button>
        }
      />

      {isError && <ErrorBanner>Failed to load labels: {errorMessage(error)}</ErrorBanner>}
      {deleteError !== null && <ErrorBanner>{deleteError}</ErrorBanner>}

      {creating && (
        <div className={styles.createPanel}>
          <LabelForm
            title="New label"
            initial={NEW_LABEL}
            submitText="Create label"
            onSubmit={handleCreate}
            onCancel={closeCreate}
          />
        </div>
      )}

      <div className={styles.tableWrap}>
        <table className={styles.table} aria-label="Labels">
          <thead>
            <tr>
              <th>Label</th>
              <th>Description</th>
              <th className={styles.count}>Jobs</th>
              <th className={styles.count}>Products</th>
              <th aria-label="Actions" />
            </tr>
          </thead>
          <tbody>
            {isLoading && (
              <tr className={styles.emptyRow}>
                <td colSpan={5}>Loading…</td>
              </tr>
            )}
            {!isLoading && !isError && rows.length === 0 && (
              <tr className={styles.emptyRow}>
                <td colSpan={5}>No labels yet. Create one to mark jobs and products.</td>
              </tr>
            )}
            {rows.map((label) =>
              editingId === label.id ? (
                <tr key={label.id} className={styles.editRow}>
                  <td colSpan={5}>
                    <LabelForm
                      title={`Edit label ${label.name}`}
                      initial={{
                        name: label.name,
                        color: label.color,
                        description: label.description,
                      }}
                      submitText="Save"
                      onSubmit={(values, opened) => handleUpdate(label, values, opened)}
                      onCancel={() => closeEdit(label.id)}
                    />
                  </td>
                </tr>
              ) : (
                <tr key={label.id}>
                  <td>
                    <LabelChip label={label} />
                  </td>
                  <td className={styles.description}>{label.description}</td>
                  <td className={styles.count}>{label.job_count ?? '—'}</td>
                  <td className={styles.count}>{label.product_count ?? '—'}</td>
                  <td className={styles.actionsCell}>
                    <button
                      ref={(el) => {
                        if (el) editBtnRefs.current.set(label.id, el)
                        else editBtnRefs.current.delete(label.id)
                      }}
                      type="button"
                      className={styles.rowAction}
                      onClick={() => setEditingId(label.id)}
                      title="Edit"
                      aria-label={`Edit label ${label.name}`}
                    >
                      <Pencil />
                    </button>
                    <IconButton
                      icon={<Trash />}
                      className={styles.deleteBtn}
                      busy={deletingId === label.id}
                      onClick={() => void handleDelete(label)}
                      title="Delete"
                      label={`Delete label ${label.name}`}
                    />
                  </td>
                </tr>
              ),
            )}
          </tbody>
        </table>
      </div>
    </div>
  )
}
