# 08 - Refunds and Disputes

## Refunds
`POST /orders/{id}/refund` body `{amount?, reason}` (full if omitted), requires `Idempotency-Key`.
1. Tx: lock the payment row `FOR UPDATE`; compute `refunded_so_far`; reject if `amount + refunded_so_far > payment.amount`.
2. Insert `refunds` row `pending` with our own id; create Stripe refund with key `refund:{refund_row_id}`.
3. Webhook `charge.refunded` / `refund.updated` confirms: refund `succeeded`, ledger reversal, order `partially_refunded|refunded`.
4. Failure (`refund.failed`) -> refund `failed`, amount becomes refundable again.

## Disputes
Handle `charge.dispute.created|closed`: record in a `disputes` table, ledger entries, flag the order. Learn how to submit evidence in the Dashboard; automation is optional.

## Done when
Two simultaneous refunds that together exceed the payment amount: one is rejected.
