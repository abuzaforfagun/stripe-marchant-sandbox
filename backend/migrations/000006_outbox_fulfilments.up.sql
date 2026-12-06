BEGIN;

-- ------------------------------------------------------------------ outbox
CREATE TABLE outbox (
    id           uuid        NOT NULL DEFAULT gen_random_uuid(),
    topic        text        NOT NULL,
    order_id     uuid        NOT NULL,
    payload      jsonb       NOT NULL DEFAULT '{}',
    attempts     integer     NOT NULL DEFAULT 0,
    last_error   text,
    available_at timestamptz NOT NULL DEFAULT now(),
    created_at   timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz,
    CONSTRAINT pk_outbox PRIMARY KEY (id),
    CONSTRAINT fk_outbox_order FOREIGN KEY (order_id) REFERENCES orders (id),
    CONSTRAINT uq_outbox_topic_order UNIQUE (topic, order_id),
    CONSTRAINT ck_outbox_topic CHECK (topic IN ('order.paid')),
    CONSTRAINT ck_outbox_attempts_nonneg CHECK (attempts >= 0)
);

CREATE INDEX ix_outbox_pending ON outbox (available_at) WHERE processed_at IS NULL;

COMMENT ON TABLE outbox IS 'Work to do after a transaction commits (transactional outbox). A row is written in the same transaction as the state change it follows, so it exists exactly when that change committed. A background worker handles each row at least once; handlers must be idempotent.';
COMMENT ON COLUMN outbox.order_id IS 'The order the message is about. With topic it forms the dedupe key.';
COMMENT ON COLUMN outbox.topic IS 'What to do. order.paid: fulfil the order (written when the order is marked paid).';
COMMENT ON COLUMN outbox.payload IS 'Extra ids for the handler. Never secrets or personal data.';
COMMENT ON COLUMN outbox.attempts IS 'Failed handling attempts so far. The worker stops retrying at its maximum; such rows wait for a person.';
COMMENT ON COLUMN outbox.last_error IS 'Why the last attempt failed. NULL if none failed.';
COMMENT ON COLUMN outbox.available_at IS 'Not handled before this time. Pushed back after each failure (backoff).';
COMMENT ON COLUMN outbox.processed_at IS 'When the handler succeeded. NULL while pending.';
COMMENT ON CONSTRAINT uq_outbox_topic_order ON outbox IS 'Invariant: an order gets at most one message per topic, so it can only be queued for fulfilment once.';
COMMENT ON INDEX ix_outbox_pending IS 'The worker''s poll: pending rows by when they become available.';

-- ------------------------------------------------------------- fulfilments
CREATE TABLE fulfilments (
    id         uuid        NOT NULL DEFAULT gen_random_uuid(),
    order_id   uuid        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pk_fulfilments PRIMARY KEY (id),
    CONSTRAINT fk_fulfilments_order FOREIGN KEY (order_id) REFERENCES orders (id),
    CONSTRAINT uq_fulfilments_order UNIQUE (order_id)
);

COMMENT ON TABLE fulfilments IS 'An order that has been fulfilled. Inserted in the same transaction as the fulfilment work, so a rerun of the outbox message finds the row and does nothing.';
COMMENT ON COLUMN fulfilments.created_at IS 'When the order was fulfilled (shown as fulfilled_at on the order).';
COMMENT ON CONSTRAINT uq_fulfilments_order ON fulfilments IS 'Invariant: an order is fulfilled at most once, even though outbox messages can run more than once.';

COMMIT;
