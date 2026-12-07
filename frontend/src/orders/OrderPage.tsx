import { useEffect } from 'react'
import { Link, useParams, useSearchParams } from 'react-router'
import { ApiError } from '../api/http'
import { PAID_ORDER_STATUSES, type OrderView } from '../api/types'
import { useCart } from '../cart/context'
import { clearAttempt, currentAttempt } from '../checkout/attempt'
import { formatMoney } from '../money'
import { useOrderPolling } from './useOrderPolling'

// The return_url target. The backend's order status is the truth; Stripe's redirect_status in the
// URL only picks the first message while the webhook is on its way.
export function OrderPage() {
  const { id = '' } = useParams()
  const [search, setSearch] = useSearchParams()
  const redirectStatus = search.get('redirect_status')
  const { order, error, timedOut, refresh } = useOrderPolling(id)
  const { clear } = useCart()

  // Stripe appends the client secret to the return_url; keep it out of history and referers.
  useEffect(() => {
    if (!search.has('payment_intent_client_secret') && !search.has('payment_intent')) return
    const next = new URLSearchParams(search)
    next.delete('payment_intent_client_secret')
    next.delete('payment_intent')
    setSearch(next, { replace: true })
  }, [search, setSearch])

  const status = order?.status
  useEffect(() => {
    if (!status || currentAttempt()?.orderId !== id) return
    if (PAID_ORDER_STATUSES.has(status)) {
      // The cart that made this order is bought: forget it and its idempotency keys.
      clearAttempt()
      clear()
    } else if (status === 'cancelled' || status === 'expired') {
      // This order can never be paid. Keep the cart, but let the next checkout make a new order.
      clearAttempt()
    }
  }, [status, id, clear])

  if (error instanceof ApiError && error.status === 404) {
    return (
      <section>
        <h1>Order not found</h1>
        <Link to="/">Back to products</Link>
      </section>
    )
  }
  if (!order) {
    return (
      <section>
        <h1>Order</h1>
        {error ? <p role="alert">The order could not be loaded. Retrying…</p> : <p>Loading order…</p>}
      </section>
    )
  }

  return (
    <section>
      <h1>Order</h1>
      <StatusMessage order={order} redirectStatus={redirectStatus} timedOut={timedOut} onRefresh={refresh} />
      <OrderDetails order={order} />
    </section>
  )
}

function StatusMessage(props: {
  order: OrderView
  redirectStatus: string | null
  timedOut: boolean
  onRefresh: () => void
}) {
  const { order, redirectStatus, timedOut, onRefresh } = props
  if (PAID_ORDER_STATUSES.has(order.status)) {
    return <p className="ok">Payment received. Thank you!</p>
  }
  if (order.status === 'cancelled' || order.status === 'expired') {
    return <p className="error">This order was {order.status} and can no longer be paid.</p>
  }
  if (redirectStatus === 'failed') {
    return (
      <p className="error" role="alert">
        Your payment didn't go through. <Link to="/checkout">Try again</Link>
      </p>
    )
  }
  if (timedOut) {
    return (
      <div>
        <p>Your payment is still processing. This can take a while; check again later.</p>
        <button type="button" onClick={onRefresh}>
          Refresh
        </button>{' '}
        <Link to="/checkout">Back to checkout</Link>
      </div>
    )
  }
  return <p aria-live="polite">Confirming your payment…</p>
}

function OrderDetails({ order }: { order: OrderView }) {
  return (
    <dl>
      <dt>Order</dt>
      <dd>
        <code>{order.id}</code>
      </dd>
      <dt>Status</dt>
      <dd data-testid="order-status">{order.status}</dd>
      <dt>Payment</dt>
      <dd>{order.payment_status}</dd>
      <dt>Total</dt>
      <dd>{formatMoney(order.total_amount, order.currency)}</dd>
      {order.fulfilled_at && (
        <>
          <dt>Fulfilled</dt>
          <dd>{new Date(order.fulfilled_at).toLocaleString()}</dd>
        </>
      )}
      {order.refunds.length > 0 && (
        <>
          <dt>Refunds</dt>
          <dd>
            <ul>
              {order.refunds.map((r) => (
                <li key={r.id}>
                  {formatMoney(r.amount, r.currency)} – {r.status}
                </li>
              ))}
            </ul>
            Refunded: {formatMoney(order.refunded_amount, order.currency)}
          </dd>
        </>
      )}
      {order.dispute && (
        <>
          <dt>Dispute</dt>
          <dd>
            {formatMoney(order.dispute.amount, order.dispute.currency)} – {order.dispute.status}
          </dd>
        </>
      )}
    </dl>
  )
}
