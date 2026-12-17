// SPDX-License-Identifier: AGPL-3.0-or-later

import { useCallback } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import PageHeader from '@/components/PageHeader'
import Markdown from '@/components/Markdown'
import Tabs from '@/components/Tabs'
import { useTabParam } from '@/hooks/useTabParam'
import { useToast } from '@/components/Toast'
import LabelsField from '@/components/LabelsField'
import { useProduct } from '@/api/queries'
import { useDeleteProduct, useSetProductLabels } from '@/api/mutations'
import { useLabelsLive } from '@/ws/context'
import { useAuth } from '@/auth/context'
import { can } from '@/auth/policy'
import type { ProductDuplicateState } from './ProductForm'
import styles from './ProductDetail.module.css'

const TAB_IDS = ['readme', 'template'] as const

export default function ProductDetail() {
  const params = useParams<{ name: string }>()
  const name = params.name ?? ''
  const navigate = useNavigate()
  const { showToast } = useToast()
  const { principal } = useAuth()
  const canManage = can(principal, 'products.manage')
  const { data: product, isLoading, isError } = useProduct(name)
  const deleteProduct = useDeleteProduct()
  const setProductLabels = useSetProductLabels()
  // Keep the default labels current when a label is renamed, recolored or deleted.
  useLabelsLive()
  // Default to the readme when there is one, else the template. Computed from
  // the loaded product, so the hook runs unconditionally and re-derives
  // once the fetch resolves.
  const { tab, setTab } = useTabParam(TAB_IDS, product?.readme ? 'readme' : 'template')

  const handleDelete = useCallback(async () => {
    if (!product) return
    if (!window.confirm(`Delete product "${product.name}"? This cannot be undone.`)) return
    try {
      await deleteProduct.mutateAsync(product.name)
      showToast(`Product "${product.name}" deleted`, 'success')
      navigate('/products')
    } catch (e) {
      showToast(e instanceof Error ? e.message : 'Failed to delete product', 'error')
    }
  }, [product, deleteProduct, showToast, navigate])

  const handleDuplicate = useCallback(() => {
    if (!product) return
    const state: ProductDuplicateState = {
      duplicateFrom: {
        name: '',
        title: product.title,
        description: product.description,
        readme: product.readme,
        category: product.category,
        version: product.version,
        template: product.template,
      },
    }
    navigate('/products/new', { state })
  }, [product, navigate])

  if (isLoading || !product) {
    return (
      <div className={styles.page}>
        {isError ? <p>Failed to load product.</p> : <p>Loading…</p>}
      </div>
    )
  }

  const isInstalled = product.source === 'installed'
  const canEdit = canManage && product.source === 'custom'
  const canDelete = canManage && (product.source === 'custom' || isInstalled)

  return (
    <div className={styles.page}>
      <PageHeader
        title="Product Details"
        backTo="/products"
        backLabel="Products"
        action={
          <div className={styles.actions}>
            {canManage && (
              <button type="button" className={styles.actionBtn} onClick={handleDuplicate}>
                Duplicate to custom
              </button>
            )}
            {canEdit && (
              <Link
                to={`/products/${encodeURIComponent(product.name)}/edit`}
                className={styles.actionBtn}
              >
                Edit
              </Link>
            )}
            {canDelete && (
              <button
                type="button"
                className={styles.deleteBtn}
                onClick={() => void handleDelete()}
                disabled={deleteProduct.isPending}
              >
                {isInstalled ? 'Uninstall' : 'Delete'}
              </button>
            )}
          </div>
        }
      />

      <div className={styles.nameArea}>
        <h2 className={styles.productName}>{product.title}</h2>
        {product.description && <p className={styles.productDescription}>{product.description}</p>}
      </div>

      <dl className={styles.meta}>
        <dt>Name</dt>
        <dd>{product.name}</dd>
        <dt>Category</dt>
        <dd>{product.category || '—'}</dd>
        <dt>Version</dt>
        <dd>{product.version || '—'}</dd>
        <dt>Source</dt>
        <dd>
          <span className={styles.badge} data-source={product.source}>
            {product.source}
          </span>
        </dd>
        <dt>Default labels</dt>
        <dd>
          {/* Every product's defaults are editable, built-ins included. */}
          <LabelsField
            title="Default labels"
            labels={product.default_labels}
            editable={canManage}
            emptyText="—"
            onSave={(labels) => setProductLabels.mutateAsync({ name: product.name, labels })}
          />
        </dd>
      </dl>

      <Tabs
        tabs={[
          { id: 'readme', label: 'Readme', disabled: !product.readme },
          { id: 'template', label: 'OpenJD Template' },
        ]}
        active={tab}
        onChange={setTab}
        label="Product sections"
      >
        {tab === 'readme' ? (
          <Markdown source={product.readme} />
        ) : (
          <pre className={styles.template} aria-label="OpenJD template">
            {product.template}
          </pre>
        )}
      </Tabs>
    </div>
  )
}
