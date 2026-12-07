import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { listProducts } from '../api/products'
import { useCart } from '../cart/context'
import { formatMoney } from '../money'
import { CartPanel } from './CartPanel'

const PAGE_SIZE = 20

export function ProductsPage() {
  const [offset, setOffset] = useState(0)
  const { add } = useCart()
  const products = useQuery({
    queryKey: ['products', offset],
    queryFn: ({ signal }) => listProducts(PAGE_SIZE, offset, signal),
    placeholderData: keepPreviousData,
  })

  return (
    <div className="layout">
      <section>
        <h1>Products</h1>
        {products.isPending && <p>Loading products…</p>}
        {products.error && <p role="alert">Products could not be loaded.</p>}
        {products.data && products.data.length === 0 && <p>No products. Run `make seed`.</p>}
        <ul className="products">
          {products.data?.map((p) => (
            <li key={p.id}>
              <span>{p.name}</span>
              <span>{formatMoney(p.price_amount, p.currency)}</span>
              <button type="button" onClick={() => add(p)}>
                Add
              </button>
            </li>
          ))}
        </ul>
        <div className="pager">
          <button type="button" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - PAGE_SIZE))}>
            Previous
          </button>
          <button
            type="button"
            disabled={!products.data || products.data.length < PAGE_SIZE}
            onClick={() => setOffset(offset + PAGE_SIZE)}
          >
            Next
          </button>
        </div>
      </section>
      <CartPanel />
    </div>
  )
}
