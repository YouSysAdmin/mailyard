-- A capture and a real send may carry the same Idempotency-Key, and
-- each has a row of its own. With one row for both, a key used up by a
-- sandbox capture answered the real send that carried it, and the
-- message was never queued.

-- +goose Up
ALTER TABLE email_idempotency ADD COLUMN sandbox BOOLEAN NOT NULL DEFAULT FALSE;

UPDATE email_idempotency SET sandbox = TRUE WHERE sandbox_email_id IS NOT NULL;

ALTER TABLE email_idempotency DROP CONSTRAINT email_idempotency_pkey;
ALTER TABLE email_idempotency ADD PRIMARY KEY (project_id, key, sandbox);

-- +goose Down
DELETE FROM email_idempotency WHERE sandbox;
ALTER TABLE email_idempotency DROP CONSTRAINT email_idempotency_pkey;
ALTER TABLE email_idempotency ADD PRIMARY KEY (project_id, key);
ALTER TABLE email_idempotency DROP COLUMN sandbox;
