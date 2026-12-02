// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import StallTimeoutField from './StallTimeoutField'

function renderField(value: number | null = null, inheritLabel = 'Inherit server default') {
  const onChange = vi.fn()
  render(<StallTimeoutField value={value} onChange={onChange} inheritLabel={inheritLabel} />)
  return { onChange, input: screen.getByLabelText(/stall timeout/i) }
}

describe('StallTimeoutField', () => {
  it('shows the inherit label as the placeholder and the help text', () => {
    const { input } = renderField(null, 'Inherit farm default')
    expect(input).toHaveValue(null)
    expect(input).toHaveAttribute('placeholder', 'Inherit farm default')
    expect(input).toHaveAccessibleDescription(
      'Kill a task that uses no CPU and writes no output for this long. 0 turns it off.',
    )
  })

  it('shows a stored value of seconds in minutes', () => {
    const { input } = renderField(600)
    expect(input).toHaveValue(10)
  })

  it.each([
    [100, 1.67],
    [90, 1.5],
  ])('shows a stored %i s to at most two decimal places', (seconds, minutes) => {
    const { input } = renderField(seconds)
    expect(input).toHaveValue(minutes)
    expect(input).toHaveDisplayValue(String(minutes))
  })

  it('reports minutes as seconds, empty as null and 0 as 0', () => {
    const { onChange, input } = renderField(null)
    fireEvent.change(input, { target: { value: '15' } })
    expect(onChange).toHaveBeenLastCalledWith(900)
    fireEvent.change(input, { target: { value: '0' } })
    expect(onChange).toHaveBeenLastCalledWith(0)
    fireEvent.change(input, { target: { value: '' } })
    expect(onChange).toHaveBeenLastCalledWith(null)
  })

  it('shows no error for the bounds and an error above them', () => {
    const { onChange, input } = renderField(null)
    for (const v of ['1', '1440', '0']) {
      fireEvent.change(input, { target: { value: v } })
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    }
    fireEvent.change(input, { target: { value: '2000' } })
    expect(onChange).toHaveBeenLastCalledWith(120000)
    expect(screen.getByRole('alert')).toHaveTextContent(/0 .*1440/)
    expect(input).toBeInvalid()
    expect(input).toHaveAccessibleDescription(/0 .*1440/)
  })

  it('reports a sub-minute value as an error', () => {
    const { input } = renderField(null)
    fireEvent.change(input, { target: { value: '0.5' } })
    expect(screen.getByRole('alert')).toBeInTheDocument()
  })
})
