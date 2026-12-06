BEGIN;

-- ------------------------------------------------------------------ refunds
-- Refunds and disputes point at a payment with the existing (id, order_id, currency) key from
-- 000005 (uq_payments_id_order_currency), so a refund's order and currency must be its
-- payment's order and currency.
CREATE TABLE refunds (
    id               uuid        NOT NULL DEFAULT gen_random_uuid(),
    order_id         uuid        NOT NULL,
    payment_id       uuid        NOT NULL,
    stripe_refund_id text,
    amount           bigint      NOT NULL,
    currency         char(3)     NOT NULL,
    reason           text,
    status           text        NOT NULL,
    source           text        NOT NULL,
    failure_reason   text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pk_refunds PRIMARY KEY (id),
    CONSTRAINT uq_refunds_stripe_refund_id UNIQUE (stripe_refund_id),
    CONSTRAINT uq_refunds_id_payment UNIQUE (id, payment_id),
    CONSTRAINT fk_refunds_order FOREIGN KEY (order_id) REFERENCES orders (id),
    CONSTRAINT fk_refunds_payment FOREIGN KEY (payment_id, order_id, currency) REFERENCES payments (id, order_id, currency),
    CONSTRAINT ck_refunds_stripe_refund_id_format CHECK (stripe_refund_id ~ '^(re|pyr)_[A-Za-z0-9]+$'),
    CONSTRAINT ck_refunds_amount_positive CHECK (amount > 0),
    CONSTRAINT ck_refunds_currency_iso CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT ck_refunds_reason CHECK (reason IN ('duplicate','fraudulent','requested_by_customer')),
    CONSTRAINT ck_refunds_status CHECK (status IN ('pending','requires_action','succeeded','failed','canceled')),
    CONSTRAINT ck_refunds_source CHECK (source IN ('api','dashboard')),
    CONSTRAINT ck_refunds_dashboard_has_stripe_id CHECK (source = 'api' OR stripe_refund_id IS NOT NULL)
);

CREATE INDEX ix_refunds_payment_id ON refunds (payment_id);
CREATE INDEX ix_refunds_order_id ON refunds (order_id);
CREATE INDEX ix_refunds_stuck ON refunds (created_at) WHERE status = 'pending' AND stripe_refund_id IS NULL;

CREATE TRIGGER trg_refunds_updated_at BEFORE UPDATE ON refunds
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

COMMENT ON TABLE refunds IS 'One refund of a payment, started through our API (source api) or found at Stripe (source dashboard). Status mirrors the Stripe refund. Active refunds (pending, requires_action, succeeded) hold back their amount; their total never exceeds the payment amount (trg_refunds_not_over_payment).';
COMMENT ON COLUMN refunds.id IS 'Our id. For API refunds it feeds the Stripe idempotency key refund:{id} and metadata.refund_id, so a retried create returns the same Stripe refund.';
COMMENT ON COLUMN refunds.stripe_refund_id IS 'Stripe refund id (re_..., or pyr_... for some non-card methods). NULL until Stripe answers; a pending row without it is finished by the sweeper (refunds.RetryStuck), which looks for metadata.refund_id at Stripe before creating again.';
COMMENT ON COLUMN refunds.order_id IS 'The order refunded. Must be the payment''s order (fk_refunds_payment).';
COMMENT ON COLUMN refunds.payment_id IS 'The succeeded payment refunded. Its amount caps the active refunds (trg_refunds_not_over_payment).';
COMMENT ON COLUMN refunds.currency IS 'ISO 4217 code, upper case. Always the payment''s currency (fk_refunds_payment); never from the client.';
COMMENT ON CONSTRAINT fk_refunds_payment ON refunds IS 'A refund''s order and currency are its payment''s order and currency.';
COMMENT ON COLUMN refunds.amount IS 'Refunded amount in minor units of currency. Chosen by the client but capped by the amount left on the payment; currency always comes from the payment.';
COMMENT ON COLUMN refunds.reason IS 'Stripe refund reason: duplicate, fraudulent or requested_by_customer. NULL for a dashboard refund with no reason or a Stripe-internal one.';
COMMENT ON COLUMN refunds.status IS 'Mirrors the Stripe refund status. pending and requires_action follow Stripe anywhere; succeeded can only become failed (the money came back); failed and canceled are final. Enforced in refunds.Apply with conditional updates.';
COMMENT ON COLUMN refunds.source IS 'api: started by POST /orders/{id}/refund. dashboard: made outside our API (Stripe Dashboard or CLI) and recorded from a webhook.';
COMMENT ON COLUMN refunds.failure_reason IS 'Why the refund failed: the Stripe failure_reason or error code. Never a raw Stripe error.';
COMMENT ON CONSTRAINT uq_refunds_stripe_refund_id ON refunds IS 'Invariant: one row per Stripe refund, so a refund is recorded and booked at most once.';
COMMENT ON CONSTRAINT uq_refunds_id_payment ON refunds IS 'Target of fk_ledger_journals_refund, which ties a refund journal to the refund''s payment.';
COMMENT ON CONSTRAINT ck_refunds_dashboard_has_stripe_id ON refunds IS 'A dashboard refund is only ever recorded from Stripe, so it always has its Stripe id.';
COMMENT ON INDEX ix_refunds_stuck IS 'The sweeper''s poll: API refunds whose Stripe answer was lost.';

-- Safety net under the code's own check: the active refunds of a payment never add up to more
-- than the payment. The payment row lock serializes concurrent inserts for one payment.
CREATE FUNCTION refunds_check_not_over_payment() RETURNS trigger AS $$
DECLARE
    paid   bigint;
    active bigint;
BEGIN
    IF NEW.status NOT IN ('pending','requires_action','succeeded') THEN
        RETURN NEW;
    END IF;
    SELECT amount INTO paid FROM payments WHERE id = NEW.payment_id FOR UPDATE;
    SELECT coalesce(sum(amount), 0) INTO active
      FROM refunds
     WHERE payment_id = NEW.payment_id
       AND id <> NEW.id
       AND status IN ('pending','requires_action','succeeded');
    IF active + NEW.amount > paid THEN
        RAISE EXCEPTION 'refunds of payment % would total % but the payment is %', NEW.payment_id, active + NEW.amount, paid
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ck_refunds_not_over_payment';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION refunds_check_not_over_payment() IS 'Trigger function: locks the payment and rejects a refund row that would make the payment''s active refunds exceed its amount. Raises with constraint name ck_refunds_not_over_payment. Because it locks the payment, code that writes refunds must already hold the order lock and then the payment lock (order -> payment -> refund), or it can deadlock with the webhook path. Assumes a payment''s amount never changes (it is fixed at creation).';

CREATE TRIGGER trg_refunds_not_over_payment BEFORE INSERT OR UPDATE ON refunds
    FOR EACH ROW EXECUTE FUNCTION refunds_check_not_over_payment();

COMMENT ON TRIGGER trg_refunds_not_over_payment ON refunds IS 'Invariant: a payment is never refunded more than its amount, even if the code check is skipped.';

-- ----------------------------------------------------------------- disputes
CREATE TABLE disputes (
    id                uuid        NOT NULL DEFAULT gen_random_uuid(),
    stripe_dispute_id text        NOT NULL,
    order_id          uuid        NOT NULL,
    payment_id        uuid        NOT NULL,
    amount            bigint      NOT NULL,
    currency          char(3)     NOT NULL,
    reason            text        NOT NULL,
    status            text        NOT NULL,
    evidence_due_by   timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    closed_at         timestamptz,
    CONSTRAINT pk_disputes PRIMARY KEY (id),
    CONSTRAINT uq_disputes_stripe_dispute_id UNIQUE (stripe_dispute_id),
    CONSTRAINT uq_disputes_id_payment UNIQUE (id, payment_id),
    CONSTRAINT fk_disputes_order FOREIGN KEY (order_id) REFERENCES orders (id),
    CONSTRAINT fk_disputes_payment FOREIGN KEY (payment_id, order_id, currency) REFERENCES payments (id, order_id, currency),
    CONSTRAINT ck_disputes_stripe_dispute_id_format CHECK (stripe_dispute_id ~ '^(du|dp)_[A-Za-z0-9]+$'),
    CONSTRAINT ck_disputes_amount_positive CHECK (amount > 0),
    CONSTRAINT ck_disputes_currency_iso CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT ck_disputes_status CHECK (status IN
        ('warning_needs_response','warning_under_review','warning_closed','needs_response','under_review','won','lost','prevented')),
    CONSTRAINT ck_disputes_closed_at_matches_status CHECK (
        (status IN ('won','lost','warning_closed','prevented')) = (closed_at IS NOT NULL))
);

CREATE INDEX ix_disputes_payment_id ON disputes (payment_id);
CREATE INDEX ix_disputes_order_id ON disputes (order_id);

CREATE TRIGGER trg_disputes_updated_at BEFORE UPDATE ON disputes
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

COMMENT ON TABLE disputes IS 'A dispute (chargeback or inquiry) opened by the customer''s bank on a payment. Mirrors the Stripe dispute; written only by disputes.Sync from webhooks. Shown on GET /orders/{id}; the order''s own status does not change.';
COMMENT ON COLUMN disputes.stripe_dispute_id IS 'Stripe dispute id (du_... or dp_...). Unique: one row per dispute.';
COMMENT ON COLUMN disputes.order_id IS 'The order disputed. Must be the payment''s order (fk_disputes_payment).';
COMMENT ON COLUMN disputes.payment_id IS 'The payment disputed, found by the dispute''s PaymentIntent.';
COMMENT ON COLUMN disputes.currency IS 'ISO 4217 code, upper case. Must be the payment''s currency (fk_disputes_payment).';
COMMENT ON CONSTRAINT fk_disputes_payment ON disputes IS 'A dispute''s order and currency are its payment''s order and currency.';
COMMENT ON COLUMN disputes.amount IS 'Disputed amount in minor units of currency, as Stripe reports it. Money moves only through the dispute''s balance transactions, booked in the ledger.';
COMMENT ON COLUMN disputes.reason IS 'Stripe dispute reason (e.g. fraudulent, product_not_received). Free text: Stripe adds reasons over time.';
COMMENT ON COLUMN disputes.status IS 'Mirrors the Stripe dispute status. won, lost, warning_closed and prevented are final: a dispute never leaves them (enforced in disputes.Sync with conditional updates).';
COMMENT ON COLUMN disputes.evidence_due_by IS 'When evidence must be submitted (Stripe evidence_details.due_by). NULL when Stripe gives none.';
COMMENT ON COLUMN disputes.closed_at IS 'When we first saw the dispute in a final status. Set exactly when the status is final (ck_disputes_closed_at_matches_status).';
COMMENT ON CONSTRAINT uq_disputes_stripe_dispute_id ON disputes IS 'Invariant: a Stripe dispute is recorded once, however many events arrive.';
COMMENT ON CONSTRAINT uq_disputes_id_payment ON disputes IS 'Target of fk_ledger_journals_dispute, which ties a dispute journal to the dispute''s payment.';

-- ---------------------------------------------------------- ledger_journals
-- 07's one-journal-per-(kind, payment) key would stop a second partial refund of a payment.
-- It becomes a partial index for payment_succeeded only; refund journals are unique per refund
-- and dispute journals per Stripe balance transaction.
ALTER TABLE ledger_journals DROP CONSTRAINT uq_ledger_journals_kind_payment;
CREATE UNIQUE INDEX uq_ledger_journals_payment_succeeded ON ledger_journals (payment_id)
    WHERE kind = 'payment_succeeded';
COMMENT ON INDEX uq_ledger_journals_payment_succeeded IS 'Invariant: a payment is booked as succeeded at most once, so a replayed or concurrent success cannot record the money twice.';

ALTER TABLE ledger_journals DROP CONSTRAINT ck_ledger_journals_kind;
ALTER TABLE ledger_journals ADD CONSTRAINT ck_ledger_journals_kind CHECK (kind IN
    ('payment_succeeded','refund_succeeded','refund_reversed','dispute_funds_withdrawn','dispute_funds_reinstated'));

ALTER TABLE ledger_journals
    ADD COLUMN refund_id uuid,
    ADD COLUMN dispute_id uuid,
    ADD COLUMN stripe_balance_transaction_id text;

ALTER TABLE ledger_journals
    ADD CONSTRAINT fk_ledger_journals_refund FOREIGN KEY (refund_id, payment_id) REFERENCES refunds (id, payment_id),
    ADD CONSTRAINT fk_ledger_journals_dispute FOREIGN KEY (dispute_id, payment_id) REFERENCES disputes (id, payment_id),
    ADD CONSTRAINT uq_ledger_journals_stripe_balance_transaction_id UNIQUE (stripe_balance_transaction_id),
    ADD CONSTRAINT ck_ledger_journals_stripe_bt_id_format CHECK (stripe_balance_transaction_id ~ '^txn_[A-Za-z0-9]+$'),
    ADD CONSTRAINT ck_ledger_journals_kind_refs CHECK (
        CASE kind
            WHEN 'payment_succeeded' THEN refund_id IS NULL AND dispute_id IS NULL AND stripe_balance_transaction_id IS NULL
            WHEN 'refund_succeeded' THEN refund_id IS NOT NULL AND dispute_id IS NULL AND stripe_balance_transaction_id IS NULL
            WHEN 'refund_reversed' THEN refund_id IS NOT NULL AND dispute_id IS NULL AND stripe_balance_transaction_id IS NULL
            ELSE refund_id IS NULL AND dispute_id IS NOT NULL AND stripe_balance_transaction_id IS NOT NULL
        END);

CREATE UNIQUE INDEX uq_ledger_journals_kind_refund ON ledger_journals (kind, refund_id) WHERE refund_id IS NOT NULL;
CREATE INDEX ix_ledger_journals_dispute_id ON ledger_journals (dispute_id) WHERE dispute_id IS NOT NULL;

COMMENT ON COLUMN ledger_journals.kind IS 'What happened. payment_succeeded: the order was paid (plans/07). refund_succeeded / refund_reversed: a refund succeeded / failed after succeeding. dispute_funds_withdrawn / dispute_funds_reinstated: a dispute took money / gave it back (plans/08).';
COMMENT ON COLUMN ledger_journals.refund_id IS 'The refund a refund_* journal is about. Must be a refund of the journal''s payment. NULL for other kinds (ck_ledger_journals_kind_refs).';
COMMENT ON COLUMN ledger_journals.dispute_id IS 'The dispute a dispute_* journal is about. Must be a dispute of the journal''s payment. NULL for other kinds.';
COMMENT ON COLUMN ledger_journals.stripe_balance_transaction_id IS 'Stripe balance transaction (txn_...) a dispute_* journal copies its amounts from. Its dedupe key.';
COMMENT ON CONSTRAINT ck_ledger_journals_kind_refs ON ledger_journals IS 'Each kind carries exactly the references it needs, so every journal can be traced to what caused it.';
COMMENT ON CONSTRAINT uq_ledger_journals_stripe_balance_transaction_id ON ledger_journals IS 'Invariant: a dispute balance transaction is booked at most once, whichever event brings it and in whatever order.';
COMMENT ON INDEX uq_ledger_journals_kind_refund IS 'Invariant: a refund is booked as succeeded at most once and reversed at most once.';

-- ----------------------------------------------------------- ledger_entries
ALTER TABLE ledger_entries DROP CONSTRAINT ck_ledger_entries_account;
ALTER TABLE ledger_entries ADD CONSTRAINT ck_ledger_entries_account CHECK (account IN
    ('stripe_receivable','revenue','dispute_losses','stripe_fees'));
COMMENT ON COLUMN ledger_entries.account IS 'stripe_receivable (asset: money Stripe holds for us), revenue (income), dispute_losses (expense: money taken back by a dispute) or stripe_fees (expense: dispute fees).';

COMMIT;
