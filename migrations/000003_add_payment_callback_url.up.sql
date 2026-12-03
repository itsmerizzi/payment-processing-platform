-- NULL when the client did not ask for a webhook.
ALTER TABLE payments ADD COLUMN callback_url text;
