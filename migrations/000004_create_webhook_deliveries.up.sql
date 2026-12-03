-- The table is both the delivery queue and the delivery history.
CREATE TABLE webhook_deliveries (
    -- Event id (UUID v7), sent as Webhook-Id on every attempt so the receiver can deduplicate.
    id              uuid        PRIMARY KEY,
    payment_id      uuid        NOT NULL REFERENCES payments (id),
    event_type      text        NOT NULL,
    -- text, not jsonb: the signature covers these exact bytes.
    payload         text        NOT NULL,
    url             text        NOT NULL,
    status          text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'failed')),
    attempts        integer     NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    last_status     integer,
    last_error      text,
    created_at      timestamptz NOT NULL,
    delivered_at    timestamptz,
    -- One event per payment and type: reprocessing cannot create a duplicate.
    CONSTRAINT webhook_deliveries_payment_type_key UNIQUE (payment_id, event_type)
);

-- The dispatcher only scans pending rows, so the index stays small.
CREATE INDEX webhook_deliveries_due_idx ON webhook_deliveries (next_attempt_at) WHERE status = 'pending';
