BEGIN;

-- Target for fk_ledger_journals_payment: a journal's payment must belong to the journal's order
-- and be in the journal's currency.
ALTER TABLE payments ADD CONSTRAINT uq_payments_id_order_currency UNIQUE (id, order_id, currency);
COMMENT ON CONSTRAINT uq_payments_id_order_currency ON payments IS 'Target of fk_ledger_journals_payment, which ties a ledger journal to a payment of the same order and currency.';

-- --------------------------------------------------------- ledger_journals
CREATE TABLE ledger_journals (
    id         uuid        NOT NULL DEFAULT gen_random_uuid(),
    kind       text        NOT NULL,
    order_id   uuid        NOT NULL,
    payment_id uuid        NOT NULL,
    currency   char(3)     NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pk_ledger_journals PRIMARY KEY (id),
    CONSTRAINT uq_ledger_journals_id_currency UNIQUE (id, currency),
    CONSTRAINT uq_ledger_journals_kind_payment UNIQUE (kind, payment_id),
    CONSTRAINT fk_ledger_journals_order FOREIGN KEY (order_id, currency) REFERENCES orders (id, currency),
    CONSTRAINT fk_ledger_journals_payment FOREIGN KEY (payment_id, order_id, currency) REFERENCES payments (id, order_id, currency),
    CONSTRAINT ck_ledger_journals_kind CHECK (kind IN ('payment_succeeded')),
    CONSTRAINT ck_ledger_journals_currency_iso CHECK (currency ~ '^[A-Z]{3}$')
);

CREATE INDEX ix_ledger_journals_order_id ON ledger_journals (order_id);

COMMENT ON TABLE ledger_journals IS 'One business event in the double-entry ledger (e.g. a payment succeeded). Its entries are in ledger_entries and must balance: debits = credits, checked at commit. Append-only: rows are never updated or deleted; mistakes are fixed with a reversing journal.';
COMMENT ON COLUMN ledger_journals.kind IS 'What happened. payment_succeeded: written in the same transaction that marks the order paid (plans/07). Refund and dispute kinds arrive in feature 08.';
COMMENT ON COLUMN ledger_journals.order_id IS 'The order the money is for. Must be the payment''s order (fk_ledger_journals_payment).';
COMMENT ON COLUMN ledger_journals.payment_id IS 'The payment this journal is about. With kind it forms the dedupe key.';
COMMENT ON COLUMN ledger_journals.currency IS 'ISO 4217 code, upper case. Every entry of the journal uses this currency (composite foreign key from ledger_entries).';
COMMENT ON CONSTRAINT uq_ledger_journals_kind_payment ON ledger_journals IS 'Invariant: a payment is booked at most once per kind, so a replayed or concurrent success cannot record the money twice.';
COMMENT ON CONSTRAINT uq_ledger_journals_id_currency ON ledger_journals IS 'Target of fk_ledger_entries_journal, which keeps entry currency equal to journal currency.';

-- ---------------------------------------------------------- ledger_entries
CREATE TABLE ledger_entries (
    id         uuid        NOT NULL DEFAULT gen_random_uuid(),
    journal_id uuid        NOT NULL,
    account    text        NOT NULL,
    direction  text        NOT NULL,
    amount     bigint      NOT NULL,
    currency   char(3)     NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pk_ledger_entries PRIMARY KEY (id),
    CONSTRAINT fk_ledger_entries_journal FOREIGN KEY (journal_id, currency) REFERENCES ledger_journals (id, currency),
    CONSTRAINT ck_ledger_entries_account CHECK (account IN ('stripe_receivable','revenue')),
    CONSTRAINT ck_ledger_entries_direction CHECK (direction IN ('debit','credit')),
    CONSTRAINT ck_ledger_entries_amount_positive CHECK (amount > 0)
);

CREATE INDEX ix_ledger_entries_journal_id ON ledger_entries (journal_id);
CREATE INDEX ix_ledger_entries_account ON ledger_entries (account);

COMMENT ON COLUMN ledger_entries.journal_id IS 'The journal this line belongs to. Entries are inserted in the same transaction as their journal; the code never adds lines to an existing journal (the balance check alone would allow a later balanced pair).';
COMMENT ON TABLE ledger_entries IS 'One debit or credit line of a ledger journal. Append-only. The entries of a journal must balance (sum of debits = sum of credits), checked at commit by trg_ledger_entries_balanced.';
COMMENT ON COLUMN ledger_entries.account IS 'stripe_receivable (asset: money Stripe holds for us) or revenue (income). Feature 08 adds more accounts.';
COMMENT ON COLUMN ledger_entries.direction IS 'debit or credit. Amounts are always positive; the direction gives the sign.';
COMMENT ON COLUMN ledger_entries.amount IS 'Amount in minor units (cents) of currency. Always > 0.';
COMMENT ON COLUMN ledger_entries.currency IS 'Must equal the journal''s currency (composite foreign key).';

-- ------------------------------------------------------------ append-only
CREATE FUNCTION ledger_reject_change() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'ledger tables are append-only: % on % is not allowed', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'insufficient_privilege';
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION ledger_reject_change() IS 'Trigger function that rejects UPDATE, DELETE and TRUNCATE on ledger tables. Corrections are new reversing journals.';

CREATE TRIGGER trg_ledger_journals_append_only BEFORE UPDATE OR DELETE ON ledger_journals
    FOR EACH ROW EXECUTE FUNCTION ledger_reject_change();
CREATE TRIGGER trg_ledger_journals_no_truncate BEFORE TRUNCATE ON ledger_journals
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_reject_change();
CREATE TRIGGER trg_ledger_entries_append_only BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_reject_change();
CREATE TRIGGER trg_ledger_entries_no_truncate BEFORE TRUNCATE ON ledger_entries
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_reject_change();

COMMENT ON TRIGGER trg_ledger_journals_append_only ON ledger_journals IS 'Invariant: journals are never updated or deleted.';
COMMENT ON TRIGGER trg_ledger_journals_no_truncate ON ledger_journals IS 'Invariant: journals are never truncated.';
COMMENT ON TRIGGER trg_ledger_entries_append_only ON ledger_entries IS 'Invariant: entries are never updated or deleted.';
COMMENT ON TRIGGER trg_ledger_entries_no_truncate ON ledger_entries IS 'Invariant: entries are never truncated.';

-- --------------------------------------------------------- balanced journals
CREATE FUNCTION ledger_check_journal_balanced() RETURNS trigger AS $$
DECLARE
    jid     uuid;
    debits  bigint;
    credits bigint;
    lines   integer;
BEGIN
    IF TG_TABLE_NAME = 'ledger_journals' THEN
        jid := NEW.id;
    ELSE
        jid := NEW.journal_id;
    END IF;
    SELECT coalesce(sum(amount) FILTER (WHERE direction = 'debit'), 0),
           coalesce(sum(amount) FILTER (WHERE direction = 'credit'), 0),
           count(*)
      INTO debits, credits, lines
      FROM ledger_entries
     WHERE journal_id = jid;
    IF lines < 2 OR debits <> credits THEN
        RAISE EXCEPTION 'ledger journal % is not balanced: % entries, debits %, credits %', jid, lines, debits, credits
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ck_ledger_journals_balanced';
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION ledger_check_journal_balanced() IS 'Constraint-trigger function: a journal must have at least two entries and its debits must equal its credits. Raises with constraint name ck_ledger_journals_balanced.';

-- Deferred to commit, so a journal and its entries can be inserted in any order in one transaction.
-- If a journal does not balance, the whole transaction fails (the order is not marked paid either).
CREATE CONSTRAINT TRIGGER trg_ledger_journals_balanced AFTER INSERT ON ledger_journals
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_journal_balanced();
CREATE CONSTRAINT TRIGGER trg_ledger_entries_balanced AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_journal_balanced();

COMMENT ON TRIGGER trg_ledger_journals_balanced ON ledger_journals IS 'Invariant: a journal with no or one entry cannot commit.';
COMMENT ON TRIGGER trg_ledger_entries_balanced ON ledger_entries IS 'Invariant: a journal whose debits differ from its credits cannot commit.';

COMMIT;
