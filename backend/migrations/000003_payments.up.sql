BEGIN;

-- ---------------------------------------------------------------- payments
CREATE TABLE payments (
    id                       uuid        NOT NULL DEFAULT gen_random_uuid(),
    order_id                 uuid        NOT NULL,
    attempt                  integer     NOT NULL,
    stripe_payment_intent_id text        NOT NULL,
    status                   text        NOT NULL,
    amount                   bigint      NOT NULL,
    currency                 char(3)     NOT NULL,
    last_error               text,
    created_at               timestamptz NOT NULL DEFAULT now(),
    updated_at               timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pk_payments PRIMARY KEY (id),
    CONSTRAINT fk_payments_order FOREIGN KEY (order_id, currency) REFERENCES orders (id, currency),
    CONSTRAINT uq_payments_stripe_payment_intent_id UNIQUE (stripe_payment_intent_id),
    CONSTRAINT uq_payments_order_attempt UNIQUE (order_id, attempt),
    CONSTRAINT ck_payments_status CHECK (status IN
        ('requires_payment_method','requires_confirmation','requires_action','processing','succeeded','canceled')),
    CONSTRAINT ck_payments_amount_positive CHECK (amount > 0),
    CONSTRAINT ck_payments_currency_iso CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT ck_payments_attempt_positive CHECK (attempt >= 1),
    CONSTRAINT ck_payments_stripe_pi_id_format CHECK (stripe_payment_intent_id ~ '^pi_[A-Za-z0-9]+$')
);

-- At most one live payment per order: the database-level guard against a second PaymentIntent.
CREATE UNIQUE INDEX uq_payments_one_live_per_order ON payments (order_id)
    WHERE status IN ('requires_payment_method','requires_confirmation','requires_action','processing','succeeded');

CREATE TRIGGER trg_payments_updated_at BEFORE UPDATE ON payments
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

COMMENT ON TABLE payments IS 'One row per Stripe PaymentIntent created for an order. Status mirrors the PaymentIntent; webhooks (feature 06) are the source of truth for changes. Stores Stripe IDs only, never card data or client secrets.';
COMMENT ON COLUMN payments.attempt IS 'Per-order attempt number (1, 2, ...). Feeds the deterministic Stripe idempotency key pi-create:{order_id}:{attempt}, so a retried create returns the same PaymentIntent.';
COMMENT ON COLUMN payments.stripe_payment_intent_id IS 'Stripe PaymentIntent id (pi_...). Unique: one row per PaymentIntent.';
COMMENT ON COLUMN payments.status IS 'Mirrors the PaymentIntent status exactly. A declined attempt leaves the PaymentIntent in requires_payment_method, still live and payable with the same client secret; only canceled (final at Stripe) ends a payment and allows a new attempt. There is deliberately no failed status: marking a still-payable PaymentIntent dead would let a second one be created.';
COMMENT ON COLUMN payments.amount IS 'Amount in minor units (cents) of currency, copied from orders.total_amount when the PaymentIntent was created. Never from the client. Equality with the order total is checked in code, not by a constraint.';
COMMENT ON COLUMN payments.currency IS 'ISO 4217 code, upper case. Must equal the order''s currency (composite foreign key). Sent to Stripe in lower case.';
COMMENT ON COLUMN payments.last_error IS 'Last failure message reported by Stripe, for display and support. NULL when none.';
COMMENT ON CONSTRAINT uq_payments_order_attempt ON payments IS 'One row per attempt, so an idempotency key maps to exactly one payment.';
COMMENT ON INDEX uq_payments_one_live_per_order IS 'Invariant: an order has at most one live (not canceled) PaymentIntent.';

COMMIT;
