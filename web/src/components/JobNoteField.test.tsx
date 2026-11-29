// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import JobNoteField from './JobNoteField'

const fetchMock = vi.fn<typeof fetch>()

function okJob(note?: string): Response {
  return new Response(JSON.stringify({ id: 'j1', ...(note !== undefined ? { note } : {}) }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

beforeEach(() => {
  fetchMock.mockReset()
  fetchMock.mockImplementation(() => Promise.resolve(okJob('saved')))
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => {
  vi.unstubAllGlobals()
})

function Wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { mutations: { retry: false } } })
  return <QueryClientProvider client={client}>{children}</QueryClientProvider>
}

function lastCall(): { url: string; init: RequestInit | undefined } {
  const call = fetchMock.mock.calls.at(-1)
  return { url: String(call?.[0]), init: call?.[1] }
}

describe('JobNoteField', () => {
  it('shows the note with its line breaks and an Edit note button', () => {
    render(<JobNoteField jobId="j1" note={'v3\nlighting approved'} editable />, {
      wrapper: Wrapper,
    })
    const body = screen.getByTestId('job-note-text')
    expect(body.textContent).toBe('v3\nlighting approved')
    expect(screen.getByRole('button', { name: 'Edit note' })).toBeInTheDocument()
  })

  it('offers Add note when the job has none', () => {
    render(<JobNoteField jobId="j1" note={undefined} editable />, { wrapper: Wrapper })
    expect(screen.getByRole('button', { name: 'Add note' })).toBeInTheDocument()
    expect(screen.queryByTestId('job-note-text')).not.toBeInTheDocument()
  })

  it('is read-only without editable', () => {
    render(<JobNoteField jobId="j1" note="approved" editable={false} />, { wrapper: Wrapper })
    expect(screen.getByText('approved')).toBeInTheDocument()
    expect(screen.queryByRole('button')).not.toBeInTheDocument()
  })

  it('renders nothing when read-only and there is no note', () => {
    const { container } = render(<JobNoteField jobId="j1" note={undefined} editable={false} />, {
      wrapper: Wrapper,
    })
    expect(container).toBeEmptyDOMElement()
  })

  it('saves the typed note and closes the editor', async () => {
    const user = userEvent.setup()
    render(<JobNoteField jobId="j1" note="old" editable />, { wrapper: Wrapper })
    await user.click(screen.getByRole('button', { name: 'Edit note' }))
    const box = screen.getByRole('textbox', { name: 'Note' })
    expect(box).toHaveValue('old')
    await user.clear(box)
    await user.type(box, 'approved')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    const { url, init } = lastCall()
    expect(url).toContain('/jobs/j1/note')
    expect(init?.method).toBe('PUT')
    expect(JSON.parse(String(init?.body))).toEqual({ note: 'approved' })
    await waitFor(() =>
      expect(screen.queryByRole('textbox', { name: 'Note' })).not.toBeInTheDocument(),
    )
  })

  it('sends an empty note to clear it', async () => {
    const user = userEvent.setup()
    render(<JobNoteField jobId="j1" note="old" editable />, { wrapper: Wrapper })
    await user.click(screen.getByRole('button', { name: 'Edit note' }))
    await user.clear(screen.getByRole('textbox', { name: 'Note' }))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(JSON.parse(String(lastCall().init?.body))).toEqual({ note: '' })
  })

  it('cancels without a request and restores the note', async () => {
    const user = userEvent.setup()
    render(<JobNoteField jobId="j1" note="old" editable />, { wrapper: Wrapper })
    await user.click(screen.getByRole('button', { name: 'Edit note' }))
    await user.type(screen.getByRole('textbox', { name: 'Note' }), ' and more')
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(fetchMock).not.toHaveBeenCalled()
    expect(screen.getByTestId('job-note-text').textContent).toBe('old')
  })

  it('counts code points against the limit and disables Save above it', async () => {
    const user = userEvent.setup()
    render(<JobNoteField jobId="j1" note={undefined} editable />, { wrapper: Wrapper })
    await user.click(screen.getByRole('button', { name: 'Add note' }))
    const box = screen.getByRole('textbox', { name: 'Note' })

    fireEvent.change(box, { target: { value: '😀'.repeat(1000) } })
    expect(screen.getByText('1000 / 1000')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()

    fireEvent.change(box, { target: { value: '😀'.repeat(1001) } })
    expect(screen.getByText('1001 / 1000')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  })

  it("shows the server's message and keeps the editor open on a 400", async () => {
    fetchMock.mockImplementation(() =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            type: 'about:blank',
            title: 'Bad Request',
            status: 400,
            detail: 'note must not contain control characters other than newline and tab',
          }),
          { status: 400, headers: { 'Content-Type': 'application/problem+json' } },
        ),
      ),
    )
    const user = userEvent.setup()
    render(<JobNoteField jobId="j1" note={undefined} editable />, { wrapper: Wrapper })
    await user.click(screen.getByRole('button', { name: 'Add note' }))
    await user.type(screen.getByRole('textbox', { name: 'Note' }), 'x')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    expect(await screen.findByRole('alert')).toHaveTextContent(
      'note must not contain control characters other than newline and tab',
    )
    expect(screen.getByRole('textbox', { name: 'Note' })).toBeInTheDocument()
  })
})
