// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { Label } from '@/api/types'
import LabelsField from './LabelsField'

const urgent: Label = { id: 'l-1', name: 'urgent', color: 'red', description: '' }
const review: Label = { id: 'l-2', name: 'review', color: 'blue', description: '' }

const labelsState = vi.hoisted(() => ({ isLoading: false }))

vi.mock('@/api/queries', async (orig) => ({
  ...(await orig<typeof import('@/api/queries')>()),
  useLabels: () => ({
    data: labelsState.isLoading ? undefined : [review, urgent],
    isLoading: labelsState.isLoading,
    isError: false,
  }),
}))

describe('LabelsField', () => {
  it('renders nothing for a viewer who cannot edit an empty set', () => {
    const { container } = render(<LabelsField labels={[]} editable={false} onSave={vi.fn()} />)
    expect(container).toBeEmptyDOMElement()
  })

  it('shows emptyText for an empty set the viewer cannot edit', () => {
    render(<LabelsField labels={[]} editable={false} emptyText="—" onSave={vi.fn()} />)
    expect(screen.getByRole('region', { name: 'Labels' })).toHaveTextContent('—')
  })

  it('names its buttons after the title', () => {
    render(<LabelsField labels={[urgent]} editable title="Default labels" onSave={vi.fn()} />)
    expect(screen.getByRole('button', { name: 'Edit default labels' })).toBeInTheDocument()
  })

  it('focuses the picker on opening and the Edit button on closing', async () => {
    const user = userEvent.setup()
    render(<LabelsField labels={[urgent]} editable onSave={vi.fn()} />)

    await user.click(screen.getByRole('button', { name: 'Edit labels' }))
    // The select, not a remove button, so a stray Enter removes nothing.
    expect(screen.getByRole('combobox', { name: 'Add a label' })).toHaveFocus()
    await user.click(screen.getByRole('button', { name: 'Cancel editing labels' }))
    expect(screen.getByRole('button', { name: 'Edit labels' })).toHaveFocus()
  })

  it('focuses the first remove button on opening when there is no select to take focus', async () => {
    const user = userEvent.setup()
    // Every farm label is on, so the select is disabled.
    render(<LabelsField labels={[review, urgent]} editable onSave={vi.fn()} />)
    await user.click(screen.getByRole('button', { name: 'Edit labels' }))
    expect(screen.getByRole('combobox', { name: 'Add a label' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Remove label review' })).toHaveFocus()
  })

  it('focuses the first remove button on opening while the labels load', async () => {
    labelsState.isLoading = true
    try {
      const user = userEvent.setup()
      render(<LabelsField labels={[urgent]} editable onSave={vi.fn()} />)
      await user.click(screen.getByRole('button', { name: 'Edit labels' }))
      expect(screen.getByRole('button', { name: 'Remove label urgent' })).toHaveFocus()
    } finally {
      labelsState.isLoading = false
    }
  })

  it('focuses Save on opening while the labels load and nothing else can take focus', async () => {
    labelsState.isLoading = true
    try {
      const user = userEvent.setup()
      render(<LabelsField labels={[]} editable onSave={vi.fn()} />)
      await user.click(screen.getByRole('button', { name: 'Add labels' }))
      expect(screen.getByRole('button', { name: 'Save labels' })).toHaveFocus()
    } finally {
      labelsState.isLoading = false
    }
  })

  it('disables Save while saving and closes once it succeeds', async () => {
    const user = userEvent.setup()
    let finish = () => {}
    const onSave = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          finish = resolve
        }),
    )
    render(<LabelsField labels={[urgent]} editable onSave={onSave} />)

    await user.click(screen.getByRole('button', { name: 'Edit labels' }))
    await user.click(screen.getByRole('button', { name: 'Save labels' }))
    expect(onSave).toHaveBeenCalledWith(['urgent'])
    expect(screen.getByRole('button', { name: 'Save labels' })).toBeDisabled()
    finish()
    expect(await screen.findByRole('button', { name: 'Edit labels' })).toBeInTheDocument()
  })

  it('falls back to a generic message when the failure carries no reason', async () => {
    const user = userEvent.setup()
    const onSave = vi.fn(() => Promise.reject(new Error('network')))
    render(<LabelsField labels={[urgent]} editable onSave={onSave} />)

    await user.click(screen.getByRole('button', { name: 'Edit labels' }))
    await user.click(screen.getByRole('button', { name: 'Save labels' }))
    await waitFor(() =>
      expect(screen.getByRole('alert')).toHaveTextContent('Could not save the labels.'),
    )
  })
})
