import type { CartItem } from '../cart/cart'
import type { OrderView } from '../api/types'
import { API_URL } from '../config'

export const api = (path: string) => API_URL + path

export const ORDER_ID = '11111111-1111-4111-8111-111111111111'
export const PRODUCT_A = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'
export const PRODUCT_B = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'

export function orderView(overrides: Partial<OrderView> = {}): OrderView {
  return {
    id: ORDER_ID,
    customer_id: 'demo-customer',
    status: 'awaiting_payment',
    payment_status: 'unpaid',
    total_amount: 2500,
    currency: 'usd',
    created_at: '2026-12-07T10:00:00Z',
    paid_at: null,
    fulfilled_at: null,
    items: [{ product_id: PRODUCT_A, quantity: 1, unit_amount: 2500, currency: 'usd' }],
    refunded_amount: 0,
    refunds: [],
    dispute: null,
    ...overrides,
  }
}

export function cartItem(overrides: Partial<CartItem> = {}): CartItem {
  return { product_id: PRODUCT_A, name: 'Mug', price_amount: 1000, currency: 'usd', quantity: 1, ...overrides }
}

export function problem(status: number, detail: string, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify({ type: 'about:blank', title: 'error', status, detail }), {
    status,
    headers: { 'Content-Type': 'application/problem+json', ...headers },
  })
}
