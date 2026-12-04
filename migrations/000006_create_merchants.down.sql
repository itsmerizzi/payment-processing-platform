-- Fails if two merchants used the same Idempotency-Key: the global constraint cannot hold them.
ALTER TABLE payments DROP CONSTRAINT payments_merchant_idempotency_key_key;
ALTER TABLE payments ADD CONSTRAINT payments_idempotency_key_key UNIQUE (idempotency_key);
ALTER TABLE payments DROP COLUMN merchant_id;
DROP TABLE api_keys;
DROP TABLE merchants;
