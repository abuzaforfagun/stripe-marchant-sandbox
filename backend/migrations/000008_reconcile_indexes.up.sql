BEGIN;

-- Partial indexes for the reconciliation job (plans/09). Each one covers only the rows a step
-- scans, so the scan stays cheap however large the tables grow.

CREATE INDEX ix_payments_unfinished_updated_at ON payments (updated_at)
    WHERE status IN ('requires_payment_method','requires_confirmation','requires_action','processing');

CREATE INDEX ix_refunds_stuck_updated_at ON refunds (updated_at)
    WHERE status IN ('pending','requires_action') AND stripe_refund_id IS NOT NULL;

CREATE INDEX ix_orders_unpaid_created_at ON orders (created_at)
    WHERE status IN ('pending','awaiting_payment');

COMMENT ON INDEX ix_payments_unfinished_updated_at IS 'Reconciliation step 1: payments not yet final, oldest change first, to sync from Stripe when their webhook was lost.';
COMMENT ON INDEX ix_refunds_stuck_updated_at IS 'Reconciliation step 1: unfinished refunds that Stripe knows about, oldest change first. Refunds without a Stripe id belong to the refund sweeper.';
COMMENT ON INDEX ix_orders_unpaid_created_at IS 'Reconciliation step 4: unpaid orders, oldest first, to expire after ORDER_EXPIRY.';

COMMIT;
