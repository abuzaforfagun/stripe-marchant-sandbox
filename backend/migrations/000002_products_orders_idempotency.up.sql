BEGIN;

-- ---------------------------------------------------------------- products
CREATE TABLE products (
    id           uuid        NOT NULL DEFAULT gen_random_uuid(),
    name         text        NOT NULL,
    price_amount bigint      NOT NULL,
    currency     char(3)     NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pk_products PRIMARY KEY (id),
    CONSTRAINT uq_products_id_currency UNIQUE (id, currency),
    CONSTRAINT ck_products_name_not_blank CHECK (length(btrim(name)) > 0),
    CONSTRAINT ck_products_price_positive CHECK (price_amount > 0),
    CONSTRAINT ck_products_currency_iso CHECK (currency ~ '^[A-Z]{3}$')
);

COMMENT ON TABLE products IS 'Catalogue of things that can be bought. Current price only; orders snapshot it in order_items.';
COMMENT ON COLUMN products.price_amount IS 'Unit price in minor units (cents) of currency. Always > 0; never a float.';
COMMENT ON COLUMN products.currency IS 'ISO 4217 code, upper case (e.g. USD).';
COMMENT ON CONSTRAINT uq_products_id_currency ON products IS 'Redundant with the PK; lets order_items reference (id, currency) so an item cannot carry a different currency than its product.';

-- ------------------------------------------------------------------ orders
CREATE TABLE orders (
    id           uuid        NOT NULL DEFAULT gen_random_uuid(),
    customer_id  text        NOT NULL,
    status       text        NOT NULL DEFAULT 'pending',
    total_amount bigint      NOT NULL,
    currency     char(3)     NOT NULL,
    version      integer     NOT NULL DEFAULT 1,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    paid_at      timestamptz,
    CONSTRAINT pk_orders PRIMARY KEY (id),
    CONSTRAINT uq_orders_id_currency UNIQUE (id, currency),
    CONSTRAINT ck_orders_status CHECK (status IN
        ('pending','awaiting_payment','paid','partially_refunded','refunded','cancelled','expired')),
    CONSTRAINT ck_orders_total_nonneg CHECK (total_amount >= 0),
    CONSTRAINT ck_orders_currency_iso CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT ck_orders_version_positive CHECK (version >= 1),
    CONSTRAINT ck_orders_paid_at_matches_status CHECK (
        (status IN ('paid','partially_refunded','refunded')) = (paid_at IS NOT NULL))
);

CREATE INDEX ix_orders_customer_id ON orders (customer_id, created_at DESC);

CREATE TRIGGER trg_orders_updated_at BEFORE UPDATE ON orders
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

COMMENT ON TABLE orders IS 'A customer order. State machine: pending -> awaiting_payment -> paid -> (partially_refunded|refunded); pending|awaiting_payment -> cancelled|expired. Transitions are enforced in code with conditional UPDATEs.';
COMMENT ON COLUMN orders.customer_id IS 'Opaque customer reference; a static value stands in for auth.';
COMMENT ON COLUMN orders.total_amount IS 'Order total in minor units (cents) of currency. Snapshot taken at creation from our DB prices, never from the client.';
COMMENT ON COLUMN orders.version IS 'Optimistic-lock counter; increment on every state change.';
COMMENT ON COLUMN orders.paid_at IS 'Set exactly when the order reaches a paid-or-later status (ck_orders_paid_at_matches_status).';
COMMENT ON INDEX ix_orders_customer_id IS 'Lists a customer''s orders newest first.';

-- ------------------------------------------------------------- order_items
CREATE TABLE order_items (
    id          uuid    NOT NULL DEFAULT gen_random_uuid(),
    order_id    uuid    NOT NULL,
    product_id  uuid    NOT NULL,
    quantity    integer NOT NULL,
    unit_amount bigint  NOT NULL,
    currency    char(3) NOT NULL,
    CONSTRAINT pk_order_items PRIMARY KEY (id),
    CONSTRAINT fk_order_items_order FOREIGN KEY (order_id, currency)
        REFERENCES orders (id, currency) ON DELETE CASCADE,
    CONSTRAINT fk_order_items_product FOREIGN KEY (product_id, currency)
        REFERENCES products (id, currency),
    CONSTRAINT uq_order_items_order_product UNIQUE (order_id, product_id),
    CONSTRAINT ck_order_items_quantity_positive CHECK (quantity > 0),
    CONSTRAINT ck_order_items_unit_amount_positive CHECK (unit_amount > 0)
);

COMMENT ON TABLE order_items IS 'Line items of an order with a price snapshot, so later product price changes never alter an existing order.';
COMMENT ON COLUMN order_items.quantity IS 'Number of units, always > 0.';
COMMENT ON COLUMN order_items.unit_amount IS 'Price per unit in minor units (cents) copied from products.price_amount at order time.';
COMMENT ON COLUMN order_items.currency IS 'Must equal both the order''s and the product''s currency (composite foreign keys), so an order is single-currency.';
COMMENT ON CONSTRAINT uq_order_items_order_product ON order_items IS 'One line per product per order; add quantity instead of duplicating lines.';

-- ------------------------------------------------------- idempotency_keys
CREATE TABLE idempotency_keys (
    scope         text        NOT NULL,
    key           text        NOT NULL,
    request_hash  text        NOT NULL,
    response_code integer,
    response_body jsonb,
    locked_at     timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pk_idempotency_keys PRIMARY KEY (scope, key),
    CONSTRAINT ck_idempotency_key_not_blank CHECK (length(key) > 0),
    CONSTRAINT ck_idempotency_response_code_http CHECK (response_code IS NULL OR response_code BETWEEN 100 AND 599),
    CONSTRAINT ck_idempotency_response_complete CHECK ((response_code IS NULL) = (response_body IS NULL))
);

COMMENT ON TABLE idempotency_keys IS 'Client Idempotency-Key records for our own POST endpoints. The (scope, key) primary key makes a duplicate key impossible; a replay returns the saved response.';
COMMENT ON COLUMN idempotency_keys.scope IS 'Namespace for the key, e.g. the endpoint plus customer, so the same key on different endpoints does not collide.';
COMMENT ON COLUMN idempotency_keys.request_hash IS 'Hash of the request body; the same key with a different hash is rejected as a misuse.';
COMMENT ON COLUMN idempotency_keys.response_code IS 'HTTP status of the saved response; NULL while the first request is still in flight.';
COMMENT ON COLUMN idempotency_keys.response_body IS 'Saved response, replayed verbatim; NULL exactly when response_code is NULL.';
COMMENT ON COLUMN idempotency_keys.locked_at IS 'When an in-flight request claimed the key; lets stale locks be detected.';

COMMIT;
