import { Elements } from '@stripe/react-stripe-js'
import { useQuery } from '@tanstack/react-query'
import { useMemo } from 'react'
import { Link, Navigate } from 'react-router'
import { ApiError } from '../api/http'
import { cartKey, orderItems } from '../cart/cart'
import { useCart } from '../cart/context'
import { CUSTOMER_ID } from '../config'
import { formatMoney } from '../money'
import { PaymentForm } from './PaymentForm'
import { CheckoutError, runCheckout } from './runCheckout'
import { stripeFor } from './stripe'

export function CheckoutPage() {
  const { items } = useCart()
  const key = cartKey(items)

  // useQuery shares one in-flight run per cart, so StrictMode's double effects and re-renders
  // never send a second POST. Retries are done inside runCheckout, with the same keys.
  const checkout = useQuery({
    queryKey: ['checkout', key],
    queryFn: () => runCheckout(key, CUSTOMER_ID, orderItems(items)),
    enabled: items.length > 0,
    retry: false,
    staleTime: Infinity,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })

  const publishableKey = checkout.data?.pay.publishable_key
  const stripePromise = useMemo(() => (publishableKey ? stripeFor(publishableKey) : null), [publishableKey])

  if (items.length === 0) {
    return (
      <section>
        <h1>Checkout</h1>
        <p>Your cart is empty.</p>
        <Link to="/">Browse products</Link>
      </section>
    )
  }

  const err = checkout.error
  if (err instanceof CheckoutError && (err.kind === 'not_payable' || err.kind === 'already_confirmed') && err.orderId) {
    return <Navigate to={`/orders/${err.orderId}`} replace />
  }

  const names = new Map(items.map((i) => [i.product_id, i.name]))

  return (
    <section>
      <h1>Checkout</h1>
      {checkout.isPending && <p>Preparing your order…</p>}
      {err && (
        <div role="alert" className="error">
          <p>{errorMessage(err)}</p>
          <button type="button" onClick={() => void checkout.refetch()} disabled={checkout.isFetching}>
            Try again
          </button>
        </div>
      )}
      {checkout.data && stripePromise && (
        <>
          <table>
            <thead>
              <tr>
                <th>Product</th>
                <th>Qty</th>
                <th>Unit price</th>
              </tr>
            </thead>
            <tbody>
              {checkout.data.order.items.map((it) => (
                <tr key={it.product_id}>
                  <td>{names.get(it.product_id) ?? it.product_id}</td>
                  <td>{it.quantity}</td>
                  <td>{formatMoney(it.unit_amount, it.currency)}</td>
                </tr>
              ))}
            </tbody>
          </table>
          <p className="total">
            Total: <strong>{formatMoney(checkout.data.order.total_amount, checkout.data.order.currency)}</strong>
          </p>
          <Elements stripe={stripePromise} options={{ clientSecret: checkout.data.pay.client_secret }}>
            <PaymentForm orderId={checkout.data.order.id} />
          </Elements>
        </>
      )}
    </section>
  )
}

function errorMessage(err: Error): string {
  if (err instanceof CheckoutError) return err.message
  if (err instanceof ApiError) {
    if (err.status === 0) return 'The shop could not be reached. Check your connection and try again.'
    if (err.status === 502) return 'The payment provider could not be reached. Please try again.'
    if (err.status >= 500) return 'Something went wrong on our side. Please try again.'
    return err.detail
  }
  return 'Something went wrong. Please try again.'
}
