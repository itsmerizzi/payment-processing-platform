CREATE TABLE outbox (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    aggregate_id uuid        NOT NULL,
    event_type   text        NOT NULL,
    payload      jsonb       NOT NULL,
    created_at   timestamptz NOT NULL,
    -- NULL until the event has been sent to the queue.
    published_at timestamptz
);

-- Partial index: the publisher only scans pending events, so it stays small.
CREATE INDEX outbox_pending_idx ON outbox (created_at) WHERE published_at IS NULL;
