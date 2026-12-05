-- Dev seed: 100 products in USD. Run with `make seed` (local database only; never a migration).
-- Repeatable: ids are derived from the product number, so re-running changes nothing.
-- Prices are in minor units (cents), between 99 (0.99) and 49999 (499.99).
INSERT INTO products (id, name, price_amount, currency)
SELECT
    md5('sandbox-product-' || n)::uuid,
    (ARRAY['Classic','Modern','Compact','Deluxe','Eco','Pro','Mini','Ultra','Vintage','Smart'])[(n - 1) % 10 + 1]
        || ' ' ||
    (ARRAY['Notebook','Backpack','Mug','Lamp','Keyboard','Headphones','Bottle','Desk Mat','Speaker','Watch'])[(n - 1) / 10 + 1],
    99 + (n * 7919) % 49901,
    'USD'
FROM generate_series(1, 100) AS n
ON CONFLICT (id) DO NOTHING;
