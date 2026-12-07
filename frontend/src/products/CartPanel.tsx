import { Link } from 'react-router'
import { MAX_QUANTITY } from '../cart/cart'
import { useCart } from '../cart/context'
import { formatMoney } from '../money'

// A preview only: the checkout page shows the server's prices and total.
export function CartPanel() {
  const { items, setQuantity } = useCart()
  const currencies = new Set(items.map((i) => i.currency))
  const preview = currencies.size === 1 ? items.reduce((sum, i) => sum + i.price_amount * i.quantity, 0) : null

  return (
    <aside className="cart">
      <h2>Cart</h2>
      {items.length === 0 && <p>Empty.</p>}
      <ul>
        {items.map((i) => (
          <li key={i.product_id}>
            <span>{i.name}</span>
            <input
              type="number"
              min={0}
              max={MAX_QUANTITY}
              value={i.quantity}
              aria-label={`Quantity of ${i.name}`}
              onChange={(e) => setQuantity(i.product_id, e.target.valueAsNumber)}
            />
            <button type="button" onClick={() => setQuantity(i.product_id, 0)}>
              Remove
            </button>
          </li>
        ))}
      </ul>
      {preview !== null && <p>Estimated total: {formatMoney(preview, items[0].currency)}</p>}
      {items.length > 0 && <Link to="/checkout">Checkout</Link>}
    </aside>
  )
}
