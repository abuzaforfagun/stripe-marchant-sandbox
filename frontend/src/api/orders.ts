import { request } from './http'
import type { Order, OrderView } from './types'

export interface NewOrderItem {
  product_id: string
  quantity: number
}

// Only ids and quantities are sent: the server prices the order.
export function createOrder(customerId: string, items: NewOrderItem[], idempotencyKey: string): Promise<Order> {
  return request<Order>('/orders', { method: 'POST', body: { customer_id: customerId, items }, idempotencyKey })
}

export function getOrder(id: string, signal?: AbortSignal): Promise<OrderView> {
  return request<OrderView>(`/orders/${encodeURIComponent(id)}`, { signal })
}
