// SPDX-License-Identifier: AGPL-3.0-or-later

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useState, type ReactNode } from 'react'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import LabelPicker from './LabelPicker'
import type { Label } from '@/api/types'
import { labelChip } from '@/test/labelChip'

const fetchMock = vi.fn<typeof fetch>()

function label(name: string, overrides: Partial<Label> = {}): Label {
  return { id: `id-${name}`, name, color: 'blue', description: '', ...overrides }
}

const FARM_LABELS: Label[] = [
  label('client', { color: 'green' }),
  label('render', { color: 'purple', description: 'Final frames' }),
  label('review'),
  label('Urgent', { color: 'red' }),
]

function serve(labels: Label[] | 'error') {
  fetchMock.mockImplementation((input) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
    if (url.endsWith('/api/v1/labels')) {
      if (labels === 'error') {
        return Promise.resolve(
          new Response(JSON.stringify({ title: 'boom', status: 500 }), { status: 500 }),
        )
      }
      return Promise.resolve(
        new Response(JSON.stringify(labels), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
      )
    }
    return Promise.reject(new Error(`unexpected request ${url}`))
  })
}

function wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return <QueryClientProvider client={client}>{children}</QueryClientProvider>
}

/** A picker that owns its value, so add and remove can be followed through. */
function Controlled({
  initial = [],
  fixed,
  onChange,
}: {
  initial?: string[]
  fixed?: Label[]
  onChange?: (names: string[]) => void
}) {
  const [value, setValue] = useState(initial)
  return (
    <LabelPicker
      value={value}
      onChange={(names) => {
        onChange?.(names)
        setValue(names)
      }}
      {...(fixed ? { fixed } : {})}
    />
  )
}

async function addSelect(): Promise<HTMLSelectElement> {
  return (await screen.findByRole('combobox', { name: 'Add a label' })) as HTMLSelectElement
}

function optionNames(select: HTMLSelectElement): string[] {
  return within(select)
    .getAllByRole('option')
    .filter((o) => (o as HTMLOptionElement).value !== '')
    .map((o) => o.textContent ?? '')
}

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('LabelPicker', () => {
  it('offers only labels that are neither chosen nor fixed, ignoring case', async () => {
    serve(FARM_LABELS)
    render(<LabelPicker value={['URGENT']} onChange={vi.fn()} fixed={[label('Render')]} />, {
      wrapper,
    })
    const select = await addSelect()
    await waitFor(() => expect(optionNames(select)).toEqual(['client', 'review']))
  })

  it('does not add a label just because the select changed', async () => {
    // On Windows and Linux Chrome, arrowing through a closed select fires
    // change on every key; reading the options must not add them (WCAG F37).
    serve(FARM_LABELS)
    const onChange = vi.fn()
    const user = userEvent.setup()
    render(<Controlled initial={['client']} onChange={onChange} />, { wrapper })
    const select = await addSelect()
    await waitFor(() => expect(optionNames(select)).toContain('Urgent'))

    await user.selectOptions(select, 'review')
    fireEvent.change(select, { target: { value: 'Urgent' } })

    expect(onChange).not.toHaveBeenCalled()
    expect(screen.queryByText(labelChip('Label: Urgent'))).not.toBeInTheDocument()
    expect(select.value).toBe('Urgent')
  })

  it('disables Add while nothing is chosen', async () => {
    serve(FARM_LABELS)
    render(<Controlled />, { wrapper })
    const select = await addSelect()
    await waitFor(() => expect(optionNames(select)).toContain('Urgent'))
    expect(screen.getByRole('button', { name: 'Add label' })).toBeDisabled()
  })

  it('adds the chosen label under its own name when Add is pressed', async () => {
    serve(FARM_LABELS)
    const onChange = vi.fn()
    const user = userEvent.setup()
    render(<Controlled initial={['client']} onChange={onChange} />, { wrapper })
    const select = await addSelect()
    await waitFor(() => expect(optionNames(select)).toContain('Urgent'))

    await user.selectOptions(select, 'Urgent')
    const add = screen.getByRole('button', { name: 'Add label' })
    expect(add).toBeEnabled()
    await user.click(add)

    expect(onChange).toHaveBeenCalledOnce()
    expect(onChange).toHaveBeenLastCalledWith(['client', 'Urgent'])
    expect(screen.getByText(labelChip('Label: Urgent'))).toBeInTheDocument()
    expect(optionNames(select)).not.toContain('Urgent')
    expect(select.value).toBe('')
    expect(select).toHaveFocus()
    expect(add).toBeDisabled()
  })

  it('adds from the keyboard: Tab to Add and press Enter', async () => {
    serve(FARM_LABELS)
    const onChange = vi.fn()
    const user = userEvent.setup()
    render(<Controlled onChange={onChange} />, { wrapper })
    const select = await addSelect()
    await waitFor(() => expect(optionNames(select)).toContain('review'))

    await user.tab()
    expect(select).toHaveFocus()
    await user.selectOptions(select, 'review')
    await user.tab()
    expect(screen.getByRole('button', { name: 'Add label' })).toHaveFocus()
    await user.keyboard('{Enter}')

    expect(onChange).toHaveBeenCalledOnce()
    expect(onChange).toHaveBeenLastCalledWith(['review'])
    expect(select).toHaveFocus()
    expect(select.value).toBe('')
  })

  it('removes a chosen label from the keyboard', async () => {
    serve(FARM_LABELS)
    const onChange = vi.fn()
    const user = userEvent.setup()
    render(<Controlled initial={['review', 'urgent']} onChange={onChange} />, { wrapper })
    await addSelect()

    // Tab order: each remove button, then the add control.
    await user.tab()
    expect(screen.getByRole('button', { name: 'Remove label review' })).toHaveFocus()
    await user.tab()
    const removeUrgent = screen.getByRole('button', { name: 'Remove label Urgent' })
    expect(removeUrgent).toHaveFocus()
    await user.keyboard('{Enter}')

    expect(onChange).toHaveBeenLastCalledWith(['review'])
    expect(screen.queryByText(labelChip('Label: Urgent'))).not.toBeInTheDocument()
    // The button went with the chip, so focus moves to the add control.
    const select = await addSelect()
    expect(select).toHaveFocus()
    expect(optionNames(select)).toContain('Urgent')
  })

  it('shows fixed labels without a way to remove them', async () => {
    serve(FARM_LABELS)
    render(
      <LabelPicker
        value={['client']}
        onChange={vi.fn()}
        fixed={[label('render', { color: 'purple', description: 'Final frames' })]}
      />,
      { wrapper },
    )
    await addSelect()
    expect(screen.getByText(labelChip('Label: render (Final frames)'))).toBeInTheDocument()
    expect(screen.getByText(/added by default/i)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /Remove label render/i })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Remove label client' })).toBeInTheDocument()
  })

  it('shows a chosen name once when it is also fixed', async () => {
    serve(FARM_LABELS)
    render(<LabelPicker value={['RENDER']} onChange={vi.fn()} fixed={[label('render')]} />, {
      wrapper,
    })
    await addSelect()
    expect(screen.getAllByText(labelChip(/^Label: render/i))).toHaveLength(1)
    expect(screen.queryByRole('button', { name: /Remove label/i })).not.toBeInTheDocument()
  })

  it('keeps a chosen name the farm no longer has, so it can be removed', async () => {
    serve(FARM_LABELS)
    const onChange = vi.fn()
    const user = userEvent.setup()
    render(<LabelPicker value={['gone']} onChange={onChange} />, { wrapper })
    await addSelect()
    await user.click(screen.getByRole('button', { name: 'Remove label gone' }))
    expect(onChange).toHaveBeenCalledWith([])
  })

  it('says so when the farm has no labels', async () => {
    serve([])
    render(<LabelPicker value={[]} onChange={vi.fn()} />, { wrapper })
    expect(await screen.findByText('No labels have been defined yet.')).toBeInTheDocument()
    expect(screen.queryByRole('combobox')).not.toBeInTheDocument()
  })

  it('says so when every label is already on', async () => {
    serve([label('client')])
    render(<LabelPicker value={['client']} onChange={vi.fn()} />, { wrapper })
    const select = await addSelect()
    expect(select).toBeDisabled()
    expect(within(select).getByRole('option', { name: 'All labels added' })).toBeInTheDocument()
  })

  it('says so when the labels cannot be read', async () => {
    serve('error')
    render(<LabelPicker value={['client']} onChange={vi.fn()} />, { wrapper })
    expect(await screen.findByText('Labels could not be loaded.')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Remove label client' })).toBeInTheDocument()
  })

  it('disables every control when disabled', async () => {
    serve(FARM_LABELS)
    render(<LabelPicker value={['client']} onChange={vi.fn()} disabled />, { wrapper })
    expect(await addSelect()).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Add label' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Remove label client' })).toBeDisabled()
  })

  it('stops adding at 16 labels, counting fixed ones, and says why', async () => {
    const many = Array.from({ length: 20 }, (_, i) => label(`l${String(i).padStart(2, '0')}`))
    serve(many)
    const user = userEvent.setup()
    render(
      <Controlled
        initial={many.slice(2, 15).map((l) => l.name)}
        fixed={[many[0], many[1]].filter((l): l is Label => l !== undefined)}
      />,
      { wrapper },
    )
    const select = await addSelect()
    await waitFor(() => expect(optionNames(select)).toContain('l15'))
    // 2 fixed + 13 chosen = 15: one more fits.
    expect(screen.queryByText(/at most 16 labels/i)).not.toBeInTheDocument()
    await user.selectOptions(select, 'l15')
    await user.click(screen.getByRole('button', { name: 'Add label' }))

    const reason = screen.getByText('At most 16 labels; remove one to add another.')
    expect(select).toHaveFocus()
    expect(select).toBeEnabled()
    expect(select).toHaveAccessibleDescription(reason.textContent ?? '')
    await user.selectOptions(select, 'l16')
    const add = screen.getByRole('button', { name: 'Add label' })
    expect(add).toBeDisabled()
    expect(add).toHaveAccessibleDescription(reason.textContent ?? '')
  })

  it('counts a chosen name that is also fixed once toward the limit', async () => {
    const many = Array.from({ length: 20 }, (_, i) => label(`l${String(i).padStart(2, '0')}`))
    serve(many)
    const user = userEvent.setup()
    // 15 distinct names; l00 is both chosen and fixed.
    render(
      <Controlled
        initial={many.slice(0, 15).map((l) => l.name)}
        fixed={[many[0]].filter((l): l is Label => l !== undefined)}
      />,
      { wrapper },
    )
    const select = await addSelect()
    await waitFor(() => expect(optionNames(select)).toContain('l15'))
    await user.selectOptions(select, 'l15')
    expect(screen.getByRole('button', { name: 'Add label' })).toBeEnabled()
    expect(screen.queryByText(/at most 16 labels/i)).not.toBeInTheDocument()
  })

  it('names its group, or takes its name from a visible label', async () => {
    serve(FARM_LABELS)
    const { unmount } = render(<LabelPicker value={[]} onChange={vi.fn()} />, { wrapper })
    expect(screen.getByRole('group', { name: 'Labels' })).toBeInTheDocument()
    unmount()

    render(
      <>
        <span id="lbl">Job labels</span>
        <LabelPicker value={[]} onChange={vi.fn()} aria-labelledby="lbl" />
      </>,
      { wrapper },
    )
    expect(screen.getByRole('group', { name: 'Job labels' })).toBeInTheDocument()
  })
})
