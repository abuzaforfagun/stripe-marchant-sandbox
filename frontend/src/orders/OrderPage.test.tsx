import { screen, waitFor } from '@testing-library/react'
import { http, HttpResponse } from 'msw'
import { Route, Routes, useLocation } from 'react-router'
import { describe, expect, it } from 'vitest'
import type { OrderStatus } from '../api/types'
import { loadCart, saveCart } from '../cart/cart'
import { currentAttempt, saveAttempt } from '../checkout/attempt'
import { api, cartItem, ORDER_ID, orderView } from '../test/fixtures'
import { renderApp } from '../test/render'
import { server } from '../test/server'
import { OrderPage } from './OrderPage'

function ShowSearch() {
  return <output data-testid="search">{useLocation().search}</output>
}

function renderOrder(route = `/orders/${ORDER_ID}`) {
  return renderApp(
    <Routes>
      <Route
        path="/orders/:id"
        element={
          <>
            <OrderPage />
            <ShowSearch />
          </>
        }
      />
    </Routes>,
    route,
  )
}

function serveStatus(status: OrderStatus) {
  server.use(http.get(api(`/orders/${ORDER_ID}`), () => HttpResponse.json(orderView({ status }))))
}

function startAttempt() {
  saveCart([cartItem()])
  saveAttempt({ cartKey: 'k', orderKey: 'o', payKey: 'p', orderId: ORDER_ID })
}

describe('OrderPage', () => {
  it('clears the cart and the keys once its order is paid', async () => {
    startAttempt()
    serveStatus('paid')
    renderOrder()
    expect(await screen.findByText('Payment received. Thank you!')).toBeInTheDocument()
    await waitFor(() => expect(currentAttempt()).toBeNull())
    expect(loadCart()).toEqual([])
  })

  it.each<OrderStatus>(['expired', 'cancelled'])('keeps the cart but frees the keys of a %s order', async (status) => {
    startAttempt()
    serveStatus(status)
    renderOrder()
    expect(await screen.findByText(/can no longer be paid/)).toBeInTheDocument()
    await waitFor(() => expect(currentAttempt()).toBeNull())
    expect(loadCart()).toHaveLength(1)
  })

  it('keeps cart and keys while the payment is still unconfirmed', async () => {
    startAttempt()
    serveStatus('awaiting_payment')
    renderOrder()
    expect(await screen.findByText('Confirming your payment…')).toBeInTheDocument()
    expect(currentAttempt()?.orderId).toBe(ORDER_ID)
    expect(loadCart()).toHaveLength(1)
  })

  it('removes the client secret from the URL after a redirect and shows a failed redirect', async () => {
    serveStatus('awaiting_payment')
    renderOrder(`/orders/${ORDER_ID}?payment_intent=pi_1&payment_intent_client_secret=pi_1_secret_x&redirect_status=failed`)
    expect(await screen.findByText(/didn't go through/)).toBeInTheDocument()
    await waitFor(() => expect(screen.getByTestId('search')).toHaveTextContent('?redirect_status=failed'))
  })
})
