// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Routes, Route, useLocation } from 'react-router'
import { ToastProvider } from '@/components/Toast'
import PresetDetail from './PresetDetail'
import type { PresetDetail as PresetDetailType, Principal, Product } from '@/api/types'

// ── Auth mock ─────────────────────────────────────────────────────────────────
// PresetDetail reads useAuth() to gate the Install control behind
// 'products.manage'. Mock the auth context directly (as JobList.test.tsx
// does) rather than driving a real AuthProvider through /auth/me, since
// fetchMock in this file is dedicated to the preset detail/install endpoints
// under test.

vi.mock('@/auth/context', () => ({
  useAuth: vi.fn(),
}))
import { useAuth } from '@/auth/context'
import { OPERATOR_PERMISSIONS, READ_ONLY_PERMISSIONS } from '@/test/principals'

const OPERATOR_PRINCIPAL: Principal = {
  subject: 'u-operator',
  display_name: 'Operator',
  roles: ['operator'],
  kind: 'user',
  permissions: OPERATOR_PERMISSIONS,
}
const READONLY_PRINCIPAL: Principal = {
  subject: 'u-readonly',
  display_name: 'Read Only',
  roles: ['read-only'],
  kind: 'user',
  permissions: READ_ONLY_PERMISSIONS,
}

/** Sets the principal returned by the mocked useAuth() for the next render. */
function setPrincipal(principal: Principal) {
  ;(useAuth as unknown as ReturnType<typeof vi.fn>).mockReturnValue({
    principal,
    status: 'authed',
    refresh: () => {},
  })
}

const fetchMock = vi.fn<typeof fetch>()
beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
  // Default every test to an operator principal so the gated
  // controls render; the read-only gating test overrides
  // this via setPrincipal(READONLY_PRINCIPAL).
  setPrincipal(OPERATOR_PRINCIPAL)
})
afterEach(() => vi.restoreAllMocks())

function ok(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function makePreset(over: Partial<PresetDetailType> = {}): PresetDetailType {
  return {
    name: 'nuke-comp',
    title: 'Nuke Composite',
    description: 'Renders a Nuke composite',
    readme: '',
    category: 'Compositing',
    version: '1.0.0',
    status: 'not_installed',
    template: 'name: nuke-template',
    format: 'yaml',
    ...over,
  }
}

function makeProduct(over: Partial<Product> = {}): Product {
  return {
    name: 'nuke-comp',
    title: 'Nuke Composite',
    description: 'Renders a Nuke composite',
    readme: '',
    category: 'Compositing',
    version: '1.0.0',
    source: 'installed',
    template: 'name: nuke-template',
    format: 'yaml',
    default_labels: [],
    ...over,
  }
}

function LocationDisplay() {
  const loc = useLocation()
  return <div data-testid="location">{loc.pathname}</div>
}

function renderDetail(path: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path]}>
        <ToastProvider>
          <Routes>
            <Route path="/presets/:name" element={<PresetDetail />} />
            <Route path="/products/:name" element={<LocationDisplay />} />
          </Routes>
        </ToastProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('PresetDetail', () => {
  it('offers no install or definition for a preset that needs a newer sqi', async () => {
    fetchMock.mockResolvedValueOnce(
      ok(
        makePreset({
          status: 'requires_newer',
          min_sqi_version: '0.8.0',
          template: '',
          format: '',
        }),
      ),
    )
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByText('Needs sqi 0.8.0 or later')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /^(Install|Update|Reinstall)$/ })).toBeNull()
    expect(screen.queryByRole('tab')).toBeNull()
  })

  it('renders metadata and the OpenJD template', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset()))
    renderDetail('/presets/nuke-comp')
    expect(
      await screen.findByRole('heading', { level: 2, name: 'Nuke Composite' }),
    ).toBeInTheDocument()
    expect(screen.getByLabelText('OpenJD template')).toHaveTextContent('name: nuke-template')
  })

  it('renders a back link to the preset library next to the action', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset()))
    renderDetail('/presets/nuke-comp')
    const back = await screen.findByRole('link', { name: /presets/i })
    expect(back).toHaveAttribute('href', '/presets')
  })

  it('shows Install button when status is not_installed', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ status: 'not_installed' })))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('button', { name: 'Install' })).toBeInTheDocument()
  })

  it('shows Update button when status is update_available', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ status: 'update_available' })))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('button', { name: 'Update' })).toBeInTheDocument()
  })

  it('shows Reinstall button when status is installed', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ status: 'installed' })))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('button', { name: 'Reinstall' })).toBeInTheDocument()
  })

  it('clicking Install calls POST /presets/:name/install and navigates to the product', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset()))
    renderDetail('/presets/nuke-comp')
    await screen.findByRole('button', { name: 'Install' })

    fetchMock.mockResolvedValueOnce(ok(makeProduct()))
    await userEvent.click(screen.getByRole('button', { name: 'Install' }))

    await waitFor(() => {
      const installCall = fetchMock.mock.calls.find(
        (c) =>
          typeof c[0] === 'string' &&
          c[0].includes('/presets/nuke-comp/install') &&
          (c[1] as RequestInit | undefined)?.method === 'POST',
      )
      expect(installCall).toBeDefined()
    })
    await waitFor(() =>
      expect(screen.getByTestId('location')).toHaveTextContent('/products/nuke-comp'),
    )
  })

  it('renders the readme as markdown', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '# Usage\n\nRun it with **care**.' })))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByText('Usage')).toBeInTheDocument()
    expect(screen.getByText('Usage').tagName).toBe('H3')
    expect(screen.getByText('care').tagName).toBe('STRONG')
  })

  it('renders nothing for an absent readme', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '' })))
    renderDetail('/presets/nuke-comp')
    await screen.findByText('Nuke Composite')
    expect(screen.queryByRole('heading', { level: 3 })).not.toBeInTheDocument()
  })

  describe('role gating (products.manage)', () => {
    it('hides the Install control for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValueOnce(ok(makePreset({ status: 'not_installed' })))
      renderDetail('/presets/nuke-comp')

      await screen.findByRole('heading', { level: 2, name: 'Nuke Composite' })
      expect(screen.queryByRole('button', { name: 'Install' })).not.toBeInTheDocument()
    })

    it('shows the Install control for an operator principal', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      fetchMock.mockResolvedValueOnce(ok(makePreset({ status: 'not_installed' })))
      renderDetail('/presets/nuke-comp')

      expect(await screen.findByRole('button', { name: 'Install' })).toBeInTheDocument()
    })
  })
})

describe('PresetDetail readme/template tabs', () => {
  it('presents the readme and template as tabs', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '# Usage' })))
    renderDetail('/presets/nuke-comp')
    await screen.findByRole('tablist', { name: /preset sections/i })
    expect(screen.getByRole('tab', { name: 'Readme' })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: 'OpenJD Template' })).toBeInTheDocument()
  })

  it('opens on the readme tab when the preset has one', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '# Usage' })))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('tab', { name: 'Readme' })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    expect(screen.getByText('Usage')).toBeInTheDocument()
    expect(screen.queryByText('name: nuke-template')).not.toBeInTheDocument()
  })

  it('opens on the template tab when the preset has no readme', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '' })))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('tab', { name: 'OpenJD Template' })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    expect(screen.getByText('name: nuke-template')).toBeInTheDocument()
  })

  it('disables the readme tab when the preset has no readme', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '' })))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('tab', { name: 'Readme' })).toBeDisabled()
  })

  it('honours ?tab=template over the readme default', async () => {
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '# Usage' })))
    renderDetail('/presets/nuke-comp?tab=template')
    expect(await screen.findByRole('tab', { name: 'OpenJD Template' })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    expect(screen.queryByText('Usage')).not.toBeInTheDocument()
  })

  it('swaps the panel when another tab is clicked', async () => {
    const user = userEvent.setup()
    fetchMock.mockResolvedValueOnce(ok(makePreset({ readme: '# Usage' })))
    renderDetail('/presets/nuke-comp')
    await screen.findByText('Usage')
    await user.click(screen.getByRole('tab', { name: 'OpenJD Template' }))
    expect(screen.getByText('name: nuke-template')).toBeInTheDocument()
    expect(screen.queryByText('Usage')).not.toBeInTheDocument()
  })
})

describe('PresetDetail error reporting', () => {
  function problem(status: number, detail: string): Response {
    return new Response(
      JSON.stringify({ type: 'about:blank', title: 'Unprocessable Entity', status, detail }),
      { status, headers: { 'Content-Type': 'application/problem+json' } },
    )
  }

  // A stale published library fails validation with a precise, actionable
  // message naming the offending field, which must not be swallowed behind
  // "Failed to load preset".
  it('shows the server’s explanation when the definition fails validation', async () => {
    fetchMock.mockResolvedValueOnce(
      problem(
        422,
        'failed to load preset definition: control "LINE_EDIT" is not valid on a PATH parameter',
      ),
    )
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('alert')).toHaveTextContent(
      /control "LINE_EDIT" is not valid on a PATH parameter/,
    )
  })

  it('still explains itself when the library is not configured', async () => {
    fetchMock.mockResolvedValueOnce(problem(503, 'preset library not configured'))
    renderDetail('/presets/nuke-comp')
    expect(await screen.findByRole('alert')).toHaveTextContent(/preset library not configured/)
  })

  // A transport failure has no problem document, so the generic line is the
  // fallback rather than rendering "undefined".
  it('falls back to a generic message when there is no problem detail', async () => {
    fetchMock.mockRejectedValueOnce(new Error('network down'))
    renderDetail('/presets/nuke-comp')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent(/failed to load preset/i)
    expect(alert).not.toHaveTextContent(/undefined/)
  })
})
