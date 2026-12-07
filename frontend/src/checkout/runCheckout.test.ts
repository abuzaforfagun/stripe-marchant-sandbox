import { http, HttpResponse } from 'msw'
import { describe, expect, it } from 'vitest'
import type { Order } from '../api/types'
import { api, ORDER_ID, orderView, problem, PRODUCT_A } from '../test/fixtures'
import { server } from '../test/server'
import { currentAttempt } from './attempt'
import { CheckoutError, runCheckout } from './runCheckout'

const items = [{ product_id: PRODUCT_A, quantity: 1 }]
const noSleep = { sleep: async () => {}, intentStatus: async () => 'requires_payment_method' }
const order: Order = orderView({ status: 'pending' })
const pay = { client_secret: 'pi_123_secret_abc', publishable_key: 'pk_test_123' }

// Records the Idempotency-Key of every POST, by path.
function recordKeys() {
  const keys = { orders: [] as string[], pay: [] as string[] }
  return {
    keys,
    orders: (res: () => Response) =>
      http.post(api('/orders'), ({ request }) => {
        keys.orders.push(request.headers.get('Idempotency-Key') ?? '')
        return res()
      }),
    pay: (res: () => Response) =>
      http.post(api(`/orders/${ORDER_ID}/pay`), ({ request }) => {
        keys.pay.push(request.headers.get('Idempotency-Key') ?? '')
        return res()
      }),
  }
}

describe('runCheckout', () => {
  it('sends only ids and quantities, and returns the server order and client secret', async () => {
    let body: unknown
    server.use(
      http.post(api('/orders'), async ({ request }) => {
        body = await request.json()
        return HttpResponse.json(order, { status: 201 })
      }),
      http.post(api(`/orders/${ORDER_ID}/pay`), () => HttpResponse.json(pay)),
    )
    const res = await runCheckout('cart-1', 'demo-customer', items, noSleep)
    expect(body).toEqual({ customer_id: 'demo-customer', items })
    expect(res).toEqual({ order, pay })
    expect(currentAttempt()?.orderId).toBe(ORDER_ID)
  })

  it('reuses both keys for the same cart and makes new ones when the cart changes', async () => {
    const r = recordKeys()
    server.use(
      r.orders(() => HttpResponse.json(order, { status: 201 })),
      r.pay(() => HttpResponse.json(pay)),
    )
    await runCheckout('cart-1', 'demo-customer', items, noSleep)
    await runCheckout('cart-1', 'demo-customer', items, noSleep)
    await runCheckout('cart-2', 'demo-customer', items, noSleep)

    expect(r.keys.orders[0]).toMatch(/^[0-9a-f-]{36}$/)
    expect(r.keys.orders[1]).toBe(r.keys.orders[0])
    expect(r.keys.pay[1]).toBe(r.keys.pay[0])
    expect(r.keys.orders[0]).not.toBe(r.keys.pay[0])
    expect(r.keys.orders[2]).not.toBe(r.keys.orders[0])
    expect(r.keys.pay[2]).not.toBe(r.keys.pay[0])
  })

  it('retries with the same key while the server says the key is still in progress', async () => {
    const r = recordKeys()
    let calls = 0
    server.use(
      r.orders(() => HttpResponse.json(order, { status: 201 })),
      r.pay(() =>
        ++calls < 3 ? problem(409, 'a request with this Idempotency-Key is still in progress; retry shortly') : HttpResponse.json(pay),
      ),
    )
    await runCheckout('cart-1', 'demo-customer', items, noSleep)
    expect(r.keys.pay).toHaveLength(3)
    expect(new Set(r.keys.pay).size).toBe(1)
  })

  it('retries a 502 once with the same key, then gives up', async () => {
    const r = recordKeys()
    server.use(
      r.orders(() => HttpResponse.json(order, { status: 201 })),
      r.pay(() => problem(502, 'the payment provider could not be reached', { 'Retry-After': '1' })),
    )
    await expect(runCheckout('cart-1', 'demo-customer', items, noSleep)).rejects.toMatchObject({ status: 502 })
    expect(r.keys.pay).toHaveLength(2)
    expect(r.keys.pay[1]).toBe(r.keys.pay[0])
  })

  it('gets a new /pay key once when the PaymentIntent was replaced', async () => {
    const r = recordKeys()
    let calls = 0
    server.use(
      r.orders(() => HttpResponse.json(order, { status: 201 })),
      r.pay(() =>
        ++calls === 1 ? problem(409, 'this payment was replaced; call /pay again with a new Idempotency-Key') : HttpResponse.json(pay),
      ),
    )
    await runCheckout('cart-1', 'demo-customer', items, noSleep)
    expect(r.keys.pay).toHaveLength(2)
    expect(r.keys.pay[1]).not.toBe(r.keys.pay[0])
    expect(currentAttempt()?.payKey).toBe(r.keys.pay[1])
  })

  it('reports an order that can no longer be paid with its id', async () => {
    server.use(
      http.post(api('/orders'), () => HttpResponse.json(order, { status: 201 })),
      http.post(api(`/orders/${ORDER_ID}/pay`), () => problem(409, 'order cannot be paid in its current state')),
    )
    const err = await runCheckout('cart-1', 'demo-customer', items, noSleep).catch((e: unknown) => e)
    expect(err).toBeInstanceOf(CheckoutError)
    expect(err).toMatchObject({ kind: 'not_payable', orderId: ORDER_ID })
  })

  it.each(['processing', 'succeeded'])('sends a %s PaymentIntent to the order page instead of a Pay form', async (status) => {
    server.use(
      http.post(api('/orders'), () => HttpResponse.json(order, { status: 201 })),
      http.post(api(`/orders/${ORDER_ID}/pay`), () => HttpResponse.json(pay)),
    )
    const deps = { ...noSleep, intentStatus: async () => status }
    const err = await runCheckout('cart-1', 'demo-customer', items, deps).catch((e: unknown) => e)
    expect(err).toMatchObject({ kind: 'already_confirmed', orderId: ORDER_ID })
  })

  it('drops the keys when the server says a key was used with a different request', async () => {
    server.use(http.post(api('/orders'), () => problem(422, 'Idempotency-Key was already used with a different request')))
    const err = await runCheckout('cart-1', 'demo-customer', items, noSleep).catch((e: unknown) => e)
    expect(err).toMatchObject({ kind: 'cart_changed' })
    expect(currentAttempt()).toBeNull()
  })
})
