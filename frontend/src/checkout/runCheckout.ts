import { createOrder, type NewOrderItem } from '../api/orders'
import { ApiError } from '../api/http'
import { classifyConflict, payOrder } from '../api/payments'
import type { Order, PayResponse } from '../api/types'
import { attemptFor, clearAttempt, rotatePayKey, saveAttempt } from './attempt'
import { stripeFor } from './stripe'

export interface CheckoutResult {
  order: Order
  pay: PayResponse
}

// Failures the checkout page shows its own way; anything else is an ApiError.
export class CheckoutError extends Error {
  readonly kind: 'not_payable' | 'already_confirmed' | 'cart_changed'
  readonly orderId: string | null

  constructor(kind: CheckoutError['kind'], orderId: string | null = null) {
    super(
      kind === 'cart_changed'
        ? 'your cart changed; please try again'
        : kind === 'already_confirmed'
          ? 'this order has already been paid or is being paid'
          : 'this order can no longer be paid',
    )
    this.name = 'CheckoutError'
    this.kind = kind
    this.orderId = orderId
  }
}

export interface CheckoutDeps {
  sleep: (ms: number) => Promise<void>
  // The PaymentIntent's status as Stripe.js sees it, or null if it could not be read.
  intentStatus: (publishableKey: string, clientSecret: string) => Promise<string | null>
}

async function intentStatusFromStripe(publishableKey: string, clientSecret: string): Promise<string | null> {
  try {
    const stripe = await stripeFor(publishableKey)
    const res = await stripe?.retrievePaymentIntent(clientSecret)
    return res?.paymentIntent?.status ?? null
  } catch {
    return null
  }
}

const defaultDeps: CheckoutDeps = {
  sleep: (ms) => new Promise((r) => setTimeout(r, ms)),
  intentStatus: intentStatusFromStripe,
}

// A replayed /pay hands back the same PaymentIntent even after it was confirmed (it is still
// live until the webhook lands). Showing a Pay form for it would invite a second purchase.
const CONFIRMED_INTENT = new Set(['processing', 'succeeded', 'requires_capture'])

const IN_PROGRESS_RETRIES = 3
const MAX_RETRY_AFTER_MS = 5000

// Retries one call with the SAME Idempotency-Key: while the key is still in flight on the server
// (409), and once after a Stripe outage (502 with Retry-After). Everything else is thrown.
async function withRetry<T>(call: () => Promise<T>, deps: CheckoutDeps): Promise<T> {
  let inProgress = 0
  let gateway = 0
  for (;;) {
    try {
      return await call()
    } catch (err) {
      if (!(err instanceof ApiError)) throw err
      if (err.status === 409 && classifyConflict(err) === 'in_progress' && inProgress < IN_PROGRESS_RETRIES) {
        inProgress++
        await deps.sleep(1000)
        continue
      }
      if (err.status === 502 && gateway < 1) {
        gateway++
        await deps.sleep(Math.min((err.retryAfterSeconds ?? 1) * 1000, MAX_RETRY_AFTER_MS))
        continue
      }
      throw err
    }
  }
}

// Creates (or replays) the order for this cart and gets the PaymentIntent's client secret.
export async function runCheckout(
  cartKey: string,
  customerId: string,
  items: NewOrderItem[],
  deps: CheckoutDeps = defaultDeps,
): Promise<CheckoutResult> {
  let attempt = attemptFor(cartKey)

  let order: Order
  try {
    order = await withRetry(() => createOrder(customerId, items, attempt.orderKey), deps)
  } catch (err) {
    throw keyReuse(err)
  }
  if (attempt.orderId !== order.id) {
    attempt = { ...attempt, orderId: order.id }
    saveAttempt(attempt)
  }

  let rotated = false
  for (;;) {
    try {
      const pay = await withRetry(() => payOrder(order.id, attempt.payKey), deps)
      const status = await deps.intentStatus(pay.publishable_key, pay.client_secret)
      if (status && CONFIRMED_INTENT.has(status)) throw new CheckoutError('already_confirmed', order.id)
      return { order, pay }
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        const kind = classifyConflict(err)
        if (kind === 'superseded' && !rotated) {
          rotated = true
          attempt = rotatePayKey(attempt)
          continue
        }
        if (kind === 'not_payable') throw new CheckoutError('not_payable', order.id)
      }
      throw keyReuse(err)
    }
  }
}

// 422: the key was used with a different body, so these keys belong to another cart. Start over.
function keyReuse(err: unknown): unknown {
  if (err instanceof ApiError && err.status === 422) {
    clearAttempt()
    return new CheckoutError('cart_changed')
  }
  return err
}
