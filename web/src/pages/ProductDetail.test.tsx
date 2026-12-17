// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Routes, Route, useLocation } from 'react-router'
import { ToastProvider } from '@/components/Toast'
import { WebSocketProvider } from '@/ws/context'
import ProductDetail from './ProductDetail'
import type { Label, Principal, Product } from '@/api/types'

// ── Auth mock ─────────────────────────────────────────────────────────────────
// ProductDetail reads useAuth() to gate mutating controls behind
// 'products.manage'. Mock the auth context directly (as JobList.test.tsx
// does) rather than driving a real AuthProvider through /auth/me, since
// fetchMock in this file is dedicated to the product detail/mutation
// endpoints under test.

vi.mock('@/auth/context', () => ({
  useAuth: vi.fn(),
}))
import { useAuth } from '@/auth/context'
import { OPERATOR_PERMISSIONS, READ_ONLY_PERMISSIONS } from '@/test/principals'
import { labelChip } from '@/test/labelChip'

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

// ── Mock WebSocket ────────────────────────────────────────────────────────────

class MockWebSocket {
  static instances: MockWebSocket[] = []
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3

  readyState = MockWebSocket.CONNECTING
  onopen: ((event: Event) => void) | null = null
  onclose: ((event: CloseEvent) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null
  sentMessages: string[] = []
  url: string

  constructor(url: string) {
    this.url = url
    MockWebSocket.instances.push(this)
  }

  send(data: string): void {
    this.sentMessages.push(data)
  }

  close(): void {
    this.readyState = MockWebSocket.CLOSED
  }

  simulateOpen(): void {
    this.readyState = MockWebSocket.OPEN
    this.onopen?.(new Event('open'))
  }
}

const fetchMock = vi.fn<typeof fetch>()
beforeEach(() => {
  MockWebSocket.instances = []
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
  vi.stubGlobal('WebSocket', MockWebSocket)
  // Default every test to an operator principal so the gated
  // controls render; the read-only gating tests override
  // this via setPrincipal(READONLY_PRINCIPAL).
  setPrincipal(OPERATOR_PRINCIPAL)
})
afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function ok(body: unknown, status = 200): Response {
  return new Response(status === 204 ? null : JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function makeProduct(over: Partial<Product> = {}): Product {
  return {
    name: 'my-render',
    title: 'My Render',
    description: 'desc',
    readme: '',
    category: 'Rendering',
    version: '1.0.0',
    source: 'custom',
    template: 'name: my-template',
    format: 'yaml',
    default_labels: [],
    ...over,
  }
}

function LocationDisplay() {
  const loc = useLocation()
  const state = loc.state as { duplicateFrom?: { title?: string; template?: string } } | null
  return (
    <div>
      <div data-testid="location">{loc.pathname}</div>
      <div data-testid="dup-title">{state?.duplicateFrom?.title ?? ''}</div>
      <div data-testid="dup-template">{state?.duplicateFrom?.template ?? ''}</div>
    </div>
  )
}

function renderDetail(path: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path]}>
        <WebSocketProvider url="ws://test">
          <ToastProvider>
            <Routes>
              <Route path="/products/:name" element={<ProductDetail />} />
              <Route path="/products/:name/edit" element={<LocationDisplay />} />
              <Route path="/products/new" element={<LocationDisplay />} />
              <Route path="/products" element={<LocationDisplay />} />
            </Routes>
          </ToastProvider>
        </WebSocketProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('ProductDetail', () => {
  it('renders metadata and the template', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct()))
    renderDetail('/products/my-render')
    // Block-font header reads "Product Details"; the product name renders plain
    // (sans-serif, not invertCase) as a level-2 heading below it.
    expect(await screen.findByRole('heading', { level: 2, name: 'My Render' })).toBeInTheDocument()
    expect(screen.getByText('name: my-template')).toBeInTheDocument()
  })

  it('links back to the products list', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct()))
    renderDetail('/products/my-render')
    const back = await screen.findByRole('link', { name: /← products/i })
    expect(back).toHaveAttribute('href', '/products')
  })

  it('shows Duplicate (and no Edit/Delete) for a built-in', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ name: 'script', source: 'builtin' })))
    renderDetail('/products/script')
    expect(await screen.findByRole('button', { name: /duplicate to custom/i })).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: /edit/i })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /^delete$/i })).not.toBeInTheDocument()
  })

  it('duplicating a built-in navigates to the create form', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ name: 'script', source: 'builtin' })))
    renderDetail('/products/script')
    await userEvent.click(await screen.findByRole('button', { name: /duplicate to custom/i }))
    expect(screen.getByTestId('location')).toHaveTextContent('/products/new')
    // The built-in's title + template are carried as duplicate router state so the
    // create form pre-fills (name stays blank, so the copy needs a new slug).
    expect(screen.getByTestId('dup-title')).toHaveTextContent('My Render')
    expect(screen.getByTestId('dup-template')).toHaveTextContent('name: my-template')
  })

  it('shows Duplicate to custom on a custom product (alongside Edit and Delete)', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct()))
    renderDetail('/products/my-render')
    await screen.findByText('name: my-template')
    expect(screen.getByRole('button', { name: /duplicate to custom/i })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /edit/i })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /^delete$/i })).toBeInTheDocument()
  })

  it('installed product is read-only but duplicable and shows Uninstall', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true)
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ source: 'installed' })))
    renderDetail('/products/my-render')
    await screen.findByText('name: my-template')

    expect(screen.getByRole('button', { name: /duplicate to custom/i })).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: /edit/i })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /uninstall/i })).toBeInTheDocument()

    fetchMock.mockResolvedValueOnce(ok(null, 204)) // DELETE
    await userEvent.click(screen.getByRole('button', { name: /uninstall/i }))

    await waitFor(() => {
      const del = fetchMock.mock.calls.find(
        (c) => (c[1] as RequestInit | undefined)?.method === 'DELETE',
      )
      expect(del?.[0]).toBe('/api/v1/products/my-render')
    })
  })

  it('shows Edit and Delete for a custom product and deletes after confirm', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true)
    fetchMock.mockResolvedValueOnce(ok(makeProduct()))
    renderDetail('/products/my-render')
    await screen.findByText('name: my-template') // wait for product to load

    expect(screen.getByRole('link', { name: /edit/i })).toBeInTheDocument()
    fetchMock.mockResolvedValueOnce(ok(null, 204)) // DELETE
    await userEvent.click(screen.getByRole('button', { name: /^delete$/i }))

    await waitFor(() => {
      const del = fetchMock.mock.calls.find(
        (c) => (c[1] as RequestInit | undefined)?.method === 'DELETE',
      )
      expect(del?.[0]).toBe('/api/v1/products/my-render')
    })
    await waitFor(() => expect(screen.getByTestId('location')).toHaveTextContent('/products'))
  })

  it('round-trips a name with a slash segment', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ name: 'studio/maya' })))
    renderDetail('/products/studio%2Fmaya')
    await screen.findByText('name: my-template') // wait for product to load
    expect(fetchMock.mock.calls[0]?.[0]).toBe('/api/v1/products/studio%2Fmaya')
  })

  it('renders the readme as markdown', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '# Usage\n\nRun it with **care**.' })))
    renderDetail('/products/my-render')
    expect(await screen.findByText('Usage')).toBeInTheDocument()
    expect(screen.getByText('Usage').tagName).toBe('H3')
    expect(screen.getByText('care').tagName).toBe('STRONG')
  })

  it('renders nothing for an absent readme', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '' })))
    renderDetail('/products/my-render')
    await screen.findByText('My Render')
    expect(screen.queryByRole('heading', { level: 3 })).not.toBeInTheDocument()
  })

  describe('role gating (products.manage)', () => {
    it('hides Duplicate, Edit, and Delete controls for a read-only principal', async () => {
      setPrincipal(READONLY_PRINCIPAL)
      fetchMock.mockResolvedValueOnce(ok(makeProduct()))
      renderDetail('/products/my-render')

      await screen.findByText('name: my-template')
      expect(screen.queryByRole('button', { name: /duplicate to custom/i })).not.toBeInTheDocument()
      expect(screen.queryByRole('link', { name: /edit/i })).not.toBeInTheDocument()
      expect(screen.queryByRole('button', { name: /^delete$/i })).not.toBeInTheDocument()
    })

    it('shows Duplicate, Edit, and Delete controls for an operator principal', async () => {
      setPrincipal(OPERATOR_PRINCIPAL)
      fetchMock.mockResolvedValueOnce(ok(makeProduct()))
      renderDetail('/products/my-render')

      await screen.findByText('name: my-template')
      expect(
        await screen.findByRole('button', { name: /duplicate to custom/i }),
      ).toBeInTheDocument()
      expect(screen.getByRole('link', { name: /edit/i })).toBeInTheDocument()
      expect(screen.getByRole('button', { name: /^delete$/i })).toBeInTheDocument()
    })
  })
})

describe('ProductDetail readme/template tabs', () => {
  it('presents the readme and template as tabs', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '# Usage' })))
    renderDetail('/products/my-render')
    await screen.findByRole('tablist', { name: /product sections/i })
    expect(screen.getByRole('tab', { name: 'Readme' })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: 'OpenJD Template' })).toBeInTheDocument()
  })

  it('opens on the readme tab when the product has one', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '# Usage' })))
    renderDetail('/products/my-render')
    expect(await screen.findByRole('tab', { name: 'Readme' })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    expect(screen.getByText('Usage')).toBeInTheDocument()
    // Only one panel is mounted, so the template must not be on the page.
    expect(screen.queryByText('name: my-template')).not.toBeInTheDocument()
  })

  it('opens on the template tab when the product has no readme', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '' })))
    renderDetail('/products/my-render')
    expect(await screen.findByRole('tab', { name: 'OpenJD Template' })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    expect(screen.getByText('name: my-template')).toBeInTheDocument()
  })

  it('disables the readme tab when the product has no readme', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '' })))
    renderDetail('/products/my-render')
    expect(await screen.findByRole('tab', { name: 'Readme' })).toBeDisabled()
  })

  // The list-row readme button deep-links to ?tab=readme, so the param has to
  // win over the page's own default.
  it('honours ?tab=template over the readme default', async () => {
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '# Usage' })))
    renderDetail('/products/my-render?tab=template')
    expect(await screen.findByRole('tab', { name: 'OpenJD Template' })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    expect(screen.getByText('name: my-template')).toBeInTheDocument()
    expect(screen.queryByText('Usage')).not.toBeInTheDocument()
  })

  it('swaps the panel when another tab is clicked', async () => {
    const user = userEvent.setup()
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '# Usage' })))
    renderDetail('/products/my-render')
    await screen.findByText('Usage')
    await user.click(screen.getByRole('tab', { name: 'OpenJD Template' }))
    expect(screen.getByText('name: my-template')).toBeInTheDocument()
    expect(screen.queryByText('Usage')).not.toBeInTheDocument()
  })

  // The description is page-level context, not tab content — it stays put so a
  // reader sees what the product is regardless of which tab is open.
  it('keeps the description visible on both tabs', async () => {
    const user = userEvent.setup()
    fetchMock.mockResolvedValueOnce(ok(makeProduct({ readme: '# Usage' })))
    renderDetail('/products/my-render')
    expect(await screen.findByText('desc')).toBeInTheDocument()
    await user.click(screen.getByRole('tab', { name: 'OpenJD Template' }))
    expect(screen.getByText('desc')).toBeInTheDocument()
  })
})

describe('ProductDetail default labels', () => {
  const lighting: Label = { id: 'l-1', name: 'lighting', color: 'amber', description: '' }
  const review: Label = { id: 'l-2', name: 'review', color: 'blue', description: '' }
  const urgent: Label = { id: 'l-3', name: 'urgent', color: 'red', description: 'Due Friday' }

  /**
   * Serves `product` and the farm's labels; a PUT to the product's labels
   * answers `putResponse`, or stores the labels sent and answers the product.
   */
  function serve(product: Product, putResponse?: () => Response) {
    const farm = [lighting, review, urgent]
    let current = product
    fetchMock.mockImplementation((input, init) => {
      const url = String(input)
      if (init?.method === 'PUT') {
        if (putResponse) return Promise.resolve(putResponse())
        const body = JSON.parse(String(init.body)) as { labels: string[] }
        current = { ...current, default_labels: farm.filter((l) => body.labels.includes(l.name)) }
        return Promise.resolve(ok(current))
      }
      if (url === '/api/v1/labels') return Promise.resolve(ok(farm))
      return Promise.resolve(ok(current))
    })
  }

  function puts(): [string, unknown][] {
    return fetchMock.mock.calls
      .filter(([, init]) => init?.method === 'PUT')
      .map(([input, init]) => [String(input), JSON.parse(String(init?.body)) as unknown])
  }

  it('shows the default labels read-only without products.manage', async () => {
    setPrincipal(READONLY_PRINCIPAL)
    serve(makeProduct({ default_labels: [urgent] }))
    renderDetail('/products/my-render')

    const field = await screen.findByRole('region', { name: 'Default labels' })
    expect(within(field).getByText(labelChip('Label: urgent (Due Friday)'))).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /default labels/i })).not.toBeInTheDocument()
  })

  it('shows a dash for a product without default labels to a read-only viewer', async () => {
    setPrincipal(READONLY_PRINCIPAL)
    serve(makeProduct())
    renderDetail('/products/my-render')

    const field = await screen.findByRole('region', { name: 'Default labels' })
    expect(field).toHaveTextContent('—')
  })

  it('edits the defaults of a built-in with products.manage, sending the full set', async () => {
    const user = userEvent.setup()
    serve(makeProduct({ name: 'script', source: 'builtin', default_labels: [lighting, urgent] }))
    renderDetail('/products/script')

    await user.click(await screen.findByRole('button', { name: 'Edit default labels' }))
    const picker = screen.getByRole('group', { name: 'Default labels' })
    await user.click(within(picker).getByRole('button', { name: 'Remove label urgent' }))
    const select = await within(picker).findByRole('combobox', { name: 'Add a label' })
    await user.selectOptions(select, 'review')
    await user.click(within(picker).getByRole('button', { name: 'Add label' }))
    await user.click(screen.getByRole('button', { name: 'Save default labels' }))

    await waitFor(() => expect(puts()).toHaveLength(1))
    expect(puts()[0]).toEqual([
      '/api/v1/products/script/labels',
      { labels: ['lighting', 'review'] },
    ])
    const field = await screen.findByRole('region', { name: 'Default labels' })
    expect(within(field).getByText(labelChip('Label: review'))).toBeInTheDocument()
    expect(within(field).queryByText(labelChip(/Label: urgent/))).not.toBeInTheDocument()
  })

  it("shows the server's reason when saving fails", async () => {
    const user = userEvent.setup()
    serve(makeProduct({ default_labels: [lighting] }), () =>
      ok(
        { type: 'about:blank', title: 'Bad Request', status: 400, detail: 'unknown label "x"' },
        400,
      ),
    )
    renderDetail('/products/my-render')

    await user.click(await screen.findByRole('button', { name: 'Edit default labels' }))
    await user.click(screen.getByRole('button', { name: 'Save default labels' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('unknown label "x"')
  })

  // The labels push arrives on `jobs` only while some view subscribes to it.
  it('subscribes to jobs while mounted, for live label changes', async () => {
    serve(makeProduct({ default_labels: [lighting] }))
    renderDetail('/products/my-render')
    await screen.findByRole('region', { name: 'Default labels' })

    const ws = MockWebSocket.instances[0]
    if (!ws) throw new Error('no socket')
    ws.simulateOpen()
    const subjects = ws.sentMessages
      .map((m) => JSON.parse(m) as { type: string; subject: string })
      .filter((m) => m.type === 'subscribe')
      .map((m) => m.subject)
    expect(subjects).toContain('jobs')
  })
})
