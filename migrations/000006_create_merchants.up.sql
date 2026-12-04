CREATE TABLE merchants (
    id             uuid        PRIMARY KEY,
    name           text        NOT NULL CHECK (name <> ''),
    -- Signs this merchant's webhooks. Plain text here; in production it would be
    -- encrypted (KMS) or live in a secrets manager (see ADR 0007).
    webhook_secret text        NOT NULL,
    created_at     timestamptz NOT NULL
);

CREATE TABLE api_keys (
    id          uuid        PRIMARY KEY,
    merchant_id uuid        NOT NULL REFERENCES merchants (id),
    -- Visible part of the key ("ppp_sk_" + 8 characters): identifies it in logs and lookups.
    key_prefix  text        NOT NULL,
    -- SHA-256 (hex) of the whole key; the key itself is never stored.
    key_hash    text        NOT NULL,
    created_at  timestamptz NOT NULL,
    revoked_at  timestamptz,
    CONSTRAINT api_keys_key_hash_key UNIQUE (key_hash)
);
CREATE INDEX api_keys_prefix_idx ON api_keys (key_prefix);
CREATE INDEX api_keys_merchant_idx ON api_keys (merchant_id);

-- Existing payments (dev volumes) are handed to a "legacy" merchant, created only
-- when there is something to hand over. It has no API key: `admin create-key`
-- issues one if the old payments must be readable through the API.
INSERT INTO merchants (id, name, webhook_secret, created_at)
SELECT '00000000-0000-0000-0000-000000000001', 'legacy',
       replace(gen_random_uuid()::text || gen_random_uuid()::text, '-', ''), now()
WHERE EXISTS (SELECT 1 FROM payments);

ALTER TABLE payments ADD COLUMN merchant_id uuid REFERENCES merchants (id);
UPDATE payments SET merchant_id = '00000000-0000-0000-0000-000000000001';
ALTER TABLE payments ALTER COLUMN merchant_id SET NOT NULL;

-- The idempotency key is now scoped by merchant.
ALTER TABLE payments DROP CONSTRAINT payments_idempotency_key_key;
ALTER TABLE payments ADD CONSTRAINT payments_merchant_idempotency_key_key UNIQUE (merchant_id, idempotency_key);
