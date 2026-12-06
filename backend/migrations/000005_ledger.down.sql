BEGIN;

DROP TABLE ledger_entries;
DROP TABLE ledger_journals;
DROP FUNCTION ledger_check_journal_balanced();
DROP FUNCTION ledger_reject_change();
ALTER TABLE payments DROP CONSTRAINT uq_payments_id_order_currency;

COMMIT;
