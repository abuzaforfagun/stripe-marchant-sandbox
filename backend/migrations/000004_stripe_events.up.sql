BEGIN;

-- ----------------------------------------------------------- stripe_events
CREATE TABLE stripe_events (
    id           text        NOT NULL,
    type         text        NOT NULL,
    payload      jsonb       NOT NULL,
    status       text        NOT NULL DEFAULT 'received',
    error        text,
    received_at  timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz,
    CONSTRAINT pk_stripe_events PRIMARY KEY (id),
    CONSTRAINT ck_stripe_events_id_format CHECK (id ~ '^evt_[A-Za-z0-9_]+$'),
    CONSTRAINT ck_stripe_events_type_not_blank CHECK (length(btrim(type)) > 0),
    CONSTRAINT ck_stripe_events_status CHECK (status IN ('received','processed','ignored','flagged')),
    CONSTRAINT ck_stripe_events_processed_at_matches_status CHECK ((status = 'received') = (processed_at IS NULL)),
    CONSTRAINT ck_stripe_events_error_only_when_flagged CHECK (error IS NULL OR status = 'flagged')
);

CREATE INDEX ix_stripe_events_flagged ON stripe_events (received_at) WHERE status = 'flagged';

COMMENT ON TABLE stripe_events IS 'Every verified Stripe webhook event, one row per Stripe event id. The primary key is the dedupe guard: a redelivered event conflicts on insert and is not processed again. The row is inserted and processed in one transaction, so a failed handler leaves no row and Stripe''s retry processes it from scratch.';
COMMENT ON COLUMN stripe_events.id IS 'Stripe event id (evt_...).';
COMMENT ON COLUMN stripe_events.type IS 'Stripe event type, e.g. payment_intent.succeeded.';
COMMENT ON COLUMN stripe_events.payload IS 'The verified event body, kept for audit and replay, with data.object.client_secret removed. Never card data.';
COMMENT ON COLUMN stripe_events.status IS 'received while the processing transaction is open; then processed (applied, or a no-op replay), ignored (type or object we do not handle) or flagged (failed a safety check such as an amount mismatch; nothing was changed and a person must review it).';
COMMENT ON COLUMN stripe_events.error IS 'Why the event was flagged. NULL unless status = flagged.';
COMMENT ON COLUMN stripe_events.processed_at IS 'When processing finished. NULL exactly while status = received.';
COMMENT ON INDEX ix_stripe_events_flagged IS 'Finds events waiting for review.';

COMMIT;
