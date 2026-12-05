BEGIN;

-- Shared trigger function: keeps updated_at current on any table that attaches it.
CREATE FUNCTION set_updated_at() RETURNS trigger AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION set_updated_at() IS 'Trigger function that sets updated_at = now() on every UPDATE.';

COMMIT;
