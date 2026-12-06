BEGIN;

-- Fails if any refund or dispute has been booked: the ledger is append-only, so those journals
-- cannot be removed, and 07's constraints cannot hold with them in place.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ledger_journals WHERE kind <> 'payment_succeeded') THEN
        RAISE EXCEPTION 'cannot roll back 000007: refund or dispute journals exist (the ledger is append-only)';
    END IF;
END;
$$;

ALTER TABLE ledger_entries DROP CONSTRAINT ck_ledger_entries_account;
ALTER TABLE ledger_entries ADD CONSTRAINT ck_ledger_entries_account CHECK (account IN ('stripe_receivable','revenue'));
COMMENT ON COLUMN ledger_entries.account IS 'stripe_receivable (asset: money Stripe holds for us) or revenue (income). Feature 08 adds more accounts.';

DROP INDEX ix_ledger_journals_dispute_id;
DROP INDEX uq_ledger_journals_kind_refund;
ALTER TABLE ledger_journals
    DROP CONSTRAINT ck_ledger_journals_kind_refs,
    DROP CONSTRAINT ck_ledger_journals_stripe_bt_id_format,
    DROP CONSTRAINT uq_ledger_journals_stripe_balance_transaction_id,
    DROP CONSTRAINT fk_ledger_journals_dispute,
    DROP CONSTRAINT fk_ledger_journals_refund;
ALTER TABLE ledger_journals
    DROP COLUMN stripe_balance_transaction_id,
    DROP COLUMN dispute_id,
    DROP COLUMN refund_id;

ALTER TABLE ledger_journals DROP CONSTRAINT ck_ledger_journals_kind;
ALTER TABLE ledger_journals ADD CONSTRAINT ck_ledger_journals_kind CHECK (kind IN ('payment_succeeded'));
COMMENT ON COLUMN ledger_journals.kind IS 'What happened. payment_succeeded: written in the same transaction that marks the order paid (plans/07). Refund and dispute kinds arrive in feature 08.';

DROP INDEX uq_ledger_journals_payment_succeeded;
ALTER TABLE ledger_journals ADD CONSTRAINT uq_ledger_journals_kind_payment UNIQUE (kind, payment_id);
COMMENT ON CONSTRAINT uq_ledger_journals_kind_payment ON ledger_journals IS 'Invariant: a payment is booked at most once per kind, so a replayed or concurrent success cannot record the money twice.';

DROP TABLE disputes;
DROP TABLE refunds;
DROP FUNCTION refunds_check_not_over_payment();

COMMIT;
