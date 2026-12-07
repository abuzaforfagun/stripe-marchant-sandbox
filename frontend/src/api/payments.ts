import { ApiError, request } from './http'
import type { PayResponse } from './types'

export function payOrder(orderId: string, idempotencyKey: string): Promise<PayResponse> {
  return request<PayResponse>(`/orders/${encodeURIComponent(orderId)}/pay`, { method: 'POST', idempotencyKey })
}

// The API's 409s share a status; the detail text tells them apart (internal/http/idempotency.go
// and payments.go). Keep these in step with the backend.
export type Conflict = 'in_progress' | 'not_payable' | 'superseded' | 'other'

export function classifyConflict(err: ApiError): Conflict {
  const d = err.detail.toLowerCase()
  if (d.includes('still in progress')) return 'in_progress'
  if (d.includes('cannot be paid')) return 'not_payable'
  if (d.includes('was replaced')) return 'superseded'
  return 'other'
}
