BEGIN;

DROP INDEX ix_orders_unpaid_created_at;
DROP INDEX ix_refunds_stuck_updated_at;
DROP INDEX ix_payments_unfinished_updated_at;

COMMIT;
