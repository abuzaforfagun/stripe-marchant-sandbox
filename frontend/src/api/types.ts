// Response shapes of the Go API. Amounts are integer minor units.

export interface Product {
  id: string
  name: string
  price_amount: number
  currency: string
}

export interface OrderItem {
  product_id: string
  quantity: number
  unit_amount: number
  currency: string
}

export type OrderStatus =
  | 'pending'
  | 'awaiting_payment'
  | 'paid'
  | 'partially_refunded'
  | 'refunded'
  | 'cancelled'
  | 'expired'

export interface Order {
  id: string
  customer_id: string
  status: OrderStatus
  payment_status: 'unpaid' | 'paid'
  total_amount: number
  currency: string
  created_at: string
  paid_at: string | null
  fulfilled_at: string | null
  items: OrderItem[]
}

export interface Refund {
  id: string
  status: string
  amount: number
  currency: string
  reason: string | null
  source: string
  failure_reason: string | null
  created_at: string
}

export interface Dispute {
  status: string
  amount: number
  currency: string
  reason: string
  evidence_due_by: string | null
}

export interface OrderView extends Order {
  refunded_amount: number
  refunds: Refund[]
  dispute: Dispute | null
}

export interface PayResponse {
  client_secret: string
  publishable_key: string
}

// Order statuses after which nothing changes for the buyer, so polling stops.
export const FINAL_ORDER_STATUSES: ReadonlySet<OrderStatus> = new Set([
  'paid',
  'partially_refunded',
  'refunded',
  'cancelled',
  'expired',
])

export const PAID_ORDER_STATUSES: ReadonlySet<OrderStatus> = new Set(['paid', 'partially_refunded', 'refunded'])
