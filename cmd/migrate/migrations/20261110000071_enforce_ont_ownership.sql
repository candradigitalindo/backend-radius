-- migrate:up
-- The application assumes one physical device per serial and one ONT per
-- customer. Refuse ambiguous legacy data instead of deleting or reassigning it.
LOCK TABLE customers, onts IN SHARE ROW EXCLUSIVE MODE;

DO $$
DECLARE
    conflicts bigint;
BEGIN
    SELECT count(*) INTO conflicts FROM (
        SELECT serial_number FROM onts GROUP BY serial_number HAVING count(*) > 1
    ) duplicates;
    IF conflicts > 0 THEN
        RAISE EXCEPTION 'Cannot enforce ACS ownership: % duplicate ONT serial number groups; resolve device ownership before retrying', conflicts;
    END IF;

    SELECT count(*) INTO conflicts FROM (
        SELECT customer_id FROM onts WHERE customer_id IS NOT NULL
        GROUP BY customer_id HAVING count(*) > 1
    ) duplicates;
    IF conflicts > 0 THEN
        RAISE EXCEPTION 'Cannot enforce ACS ownership: % customers have multiple ONTs; resolve bindings before retrying', conflicts;
    END IF;

    SELECT count(*) INTO conflicts FROM onts o
    LEFT JOIN customers c ON c.id = o.customer_id AND c.tenant_id = o.tenant_id
    WHERE o.customer_id IS NOT NULL AND c.id IS NULL;
    IF conflicts > 0 THEN
        RAISE EXCEPTION 'Cannot enforce ACS ownership: % ONTs have a missing or foreign-tenant customer; resolve bindings before retrying', conflicts;
    END IF;
END $$;

ALTER TABLE onts ADD CONSTRAINT onts_serial_number_global_key UNIQUE (serial_number);
CREATE UNIQUE INDEX onts_customer_id_unique ON onts (customer_id) WHERE customer_id IS NOT NULL;
ALTER TABLE customers ADD CONSTRAINT customers_id_tenant_unique UNIQUE (id, tenant_id);
ALTER TABLE onts DROP CONSTRAINT IF EXISTS onts_customer_id_fkey;
ALTER TABLE onts ADD CONSTRAINT onts_customer_tenant_fkey
    FOREIGN KEY (customer_id, tenant_id) REFERENCES customers (id, tenant_id)
    ON DELETE SET NULL (customer_id);
ALTER TABLE onts ADD COLUMN pppoe_sync_required boolean NOT NULL DEFAULT false;
-- Preserve the existing, preflight-checked ownership registry. New manual
-- records must prove ownership through a tenant tag or subscriber identity.
ALTER TABLE onts ADD COLUMN acs_ownership_verified boolean NOT NULL DEFAULT false;
UPDATE onts SET acs_ownership_verified = true;

-- migrate:down
ALTER TABLE onts DROP COLUMN IF EXISTS acs_ownership_verified;
ALTER TABLE onts DROP COLUMN IF EXISTS pppoe_sync_required;
ALTER TABLE onts DROP CONSTRAINT IF EXISTS onts_customer_tenant_fkey;
ALTER TABLE onts ADD CONSTRAINT onts_customer_id_fkey
    FOREIGN KEY (customer_id) REFERENCES customers (id) ON DELETE SET NULL;
ALTER TABLE customers DROP CONSTRAINT IF EXISTS customers_id_tenant_unique;
DROP INDEX IF EXISTS onts_customer_id_unique;
ALTER TABLE onts DROP CONSTRAINT IF EXISTS onts_serial_number_global_key;
