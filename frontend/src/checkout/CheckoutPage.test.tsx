import { screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { http, HttpResponse } from 'msw'
import { useEffect } from 'react'
import { Route, Routes } from 'react-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { saveCart } from '../cart/cart'
import { formatMoney } from '../money'
import { api, cartItem, ORDER_ID, orderView, problem, PRODUCT_A } from '../test/fixtures'
import { renderApp } from '../test/render'
import { server } from '../test/server'
import { CheckoutPage } from './CheckoutPage'

const stripeMock = vi.hoisted(() => ({ confirmPayment: vi.fn(), intentStatus: { value: 'requires_payment_method' } }))

vi.mock('@stripe/stripe-js', () => ({
  loadStripe: vi.fn(() =>
    Promise.resolve({
      retrievePaymentIntent: async () => ({ paymentIntent: { status: stripeMock.intentStatus.value } }),
    }),
  ),
}))
vi.mock('@stripe/react-stripe-js', () => ({
  Elements: ({ children }: { children: React.ReactNode }) => children,
  PaymentElement: ({ onReady }: { onReady?: () => void }) => {
    useEffect(() => onReady?.(), [onReady])
    return <div data-testid="payment-element" />
  },
  useStripe: () => stripeMock,
  useElements: () => ({}),
}))

const pay = { client_secret: 'pi_123_secret_abc', publishable_key: 'pk_test_123' }

function renderCheckout() {
  return renderApp(
    <Routes>
      <Route path="/checkout" element={<CheckoutPage />} />
      <Route path="/orders/:id" element={<p>order page {ORDER_ID}</p>} />
    </Routes>,
    '/checkout',
  )
}

// Serves a happy /orders + /pay and counts the POSTs.
function serveCheckout() {
  const calls = { orders: 0, pay: 0 }
  server.use(
    http.post(api('/orders'), () => {
      calls.orders++
      // The server's price wins over the cart's 10.00 preview.
      return HttpResponse.json(
        orderView({ status: 'pending', total_amount: 1250, items: [{ product_id: PRODUCT_A, quantity: 1, unit_amount: 1250, currency: 'usd' }] }),
        { status: 201 },
      )
    }),
    http.post(api(`/orders/${ORDER_ID}/pay`), () => {
      calls.pay++
      return HttpResponse.json(pay)
    }),
  )
  return calls
}

describe('CheckoutPage', () => {
  beforeEach(() => {
    stripeMock.confirmPayment.mockReset()
    stripeMock.intentStatus.value = 'requires_payment_method'
    saveCart([cartItem({ price_amount: 1000 })])
  })

  it('creates one order and one payment under StrictMode and shows the server total', async () => {
    const calls = serveCheckout()
    renderCheckout()

    const total = await screen.findByText(/Total:/)
    expect(total).toHaveTextContent(formatMoney(1250, 'usd'))
    expect(screen.queryByText(formatMoney(1000, 'usd'))).not.toBeInTheDocument()
    expect(calls).toEqual({ orders: 1, pay: 1 })
  })

  it('confirms once on a double-click and keeps Pay disabled while in flight', async () => {
    serveCheckout()
    let finish: (v: { error?: { message: string } }) => void = () => {}
    stripeMock.confirmPayment.mockImplementation(() => new Promise((r) => (finish = r)))
    renderCheckout()

    const button = await screen.findByRole('button', { name: 'Pay' })
    await waitFor(() => expect(button).toBeEnabled())
    await userEvent.dblClick(button)

    expect(stripeMock.confirmPayment).toHaveBeenCalledTimes(1)
    expect(screen.getByRole('button', { name: 'Paying…' })).toBeDisabled()
    expect(stripeMock.confirmPayment.mock.calls[0][0]).toMatchObject({
      redirect: 'if_required',
      confirmParams: { return_url: `${window.location.origin}/orders/${ORDER_ID}` },
    })

    finish({})
    expect(await screen.findByText(`order page ${ORDER_ID}`)).toBeInTheDocument()
  })

  it("shows Stripe's decline message and lets the user pay again on the same order", async () => {
    const calls = serveCheckout()
    stripeMock.confirmPayment
      .mockResolvedValueOnce({ error: { type: 'card_error', message: 'Your card was declined.' } })
      .mockResolvedValueOnce({})
    renderCheckout()

    const button = await screen.findByRole('button', { name: 'Pay' })
    await waitFor(() => expect(button).toBeEnabled())
    await userEvent.click(button)
    expect(await screen.findByRole('alert')).toHaveTextContent('Your card was declined.')

    await userEvent.click(screen.getByRole('button', { name: 'Pay' }))
    expect(await screen.findByText(`order page ${ORDER_ID}`)).toBeInTheDocument()
    expect(calls).toEqual({ orders: 1, pay: 1 })
  })

  it('goes to the order page when the order can no longer be paid', async () => {
    server.use(
      http.post(api('/orders'), () => HttpResponse.json(orderView({ status: 'pending' }), { status: 201 })),
      http.post(api(`/orders/${ORDER_ID}/pay`), () => problem(409, 'order cannot be paid in its current state')),
    )
    renderCheckout()
    expect(await screen.findByText(`order page ${ORDER_ID}`)).toBeInTheDocument()
  })

  it('goes to the order page instead of a Pay form when the payment is already processing', async () => {
    serveCheckout()
    stripeMock.intentStatus.value = 'processing'
    renderCheckout()
    expect(await screen.findByText(`order page ${ORDER_ID}`)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Pay' })).not.toBeInTheDocument()
  })

  it('shows an error with a retry that reuses the same keys', async () => {
    const keys: string[] = []
    let fail = true
    server.use(
      http.post(api('/orders'), ({ request }) => {
        keys.push(request.headers.get('Idempotency-Key') ?? '')
        return fail ? problem(500, '') : HttpResponse.json(orderView({ status: 'pending' }), { status: 201 })
      }),
      http.post(api(`/orders/${ORDER_ID}/pay`), () => HttpResponse.json(pay)),
    )
    renderCheckout()

    expect(await screen.findByRole('alert')).toHaveTextContent('Something went wrong on our side')
    fail = false
    await userEvent.click(screen.getByRole('button', { name: 'Try again' }))
    expect(await screen.findByRole('button', { name: 'Pay' })).toBeInTheDocument()
    expect(keys).toHaveLength(2)
    expect(keys[1]).toBe(keys[0])
  })
})
