// SPDX-License-Identifier: AGPL-3.0-or-later

import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import ReasonBadge from './ReasonBadge'

describe('ReasonBadge', () => {
  it('shows the label and exposes the reason as hidden text, not an image role', () => {
    render(<ReasonBadge label="Unhealthy" reason="disk full" />)
    expect(screen.getByText('Unhealthy')).toBeInTheDocument()
    const hidden = screen.getByText(': disk full')
    expect(hidden).toHaveClass('visuallyHidden')
    expect(screen.getByText('Unhealthy')).toHaveAttribute('title', 'disk full')
    expect(screen.queryByRole('img')).toBeNull()
  })
})
