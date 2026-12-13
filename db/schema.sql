BEGIN;

CREATE TABLE IF NOT EXISTS inventory_items (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    inventory_number text NOT NULL UNIQUE CHECK (btrim(inventory_number) <> ''),
    name text NOT NULL CHECK (btrim(name) <> ''),
    condition_description text NOT NULL,
    usable boolean NOT NULL DEFAULT true
);

CREATE TABLE IF NOT EXISTS inventory_loans (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    item_id bigint NOT NULL REFERENCES inventory_items (id),
    recipient_id bigint NOT NULL REFERENCES inventory_accounts (id),
    issued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    due_at timestamptz NOT NULL,
    issued_condition text NOT NULL,
    returned_at timestamptz,
    returned_condition text,
    returned_usable boolean,
    CONSTRAINT inventory_loans_due_after_issue CHECK (due_at > issued_at),
    CONSTRAINT inventory_loans_complete_return CHECK (
        (returned_at IS NULL AND returned_condition IS NULL AND returned_usable IS NULL)
        OR
        (returned_at IS NOT NULL AND returned_at >= issued_at
            AND returned_condition IS NOT NULL AND returned_usable IS NOT NULL)
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS inventory_loans_one_active
    ON inventory_loans (item_id) WHERE returned_at IS NULL;

CREATE INDEX IF NOT EXISTS inventory_loans_recipient_history
    ON inventory_loans (recipient_id, id);

COMMIT;
