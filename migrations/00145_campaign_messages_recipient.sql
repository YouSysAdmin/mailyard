-- The address a campaign message was sent to.
--
-- An unsubscribe link never expires and names the message, and the
-- message named the recipient by subscriber id alone. A subscriber
-- deleted and added again has a new id, so the old link found nobody
-- and opted nobody out. The email row holds the address too, but
-- retention removes it.
--
-- Filled for what was already sent: from the subscriber while there is
-- one, else from the email while that is kept. Empty is unknown, and
-- the link then says the opt-out could not be recorded.

-- +goose Up
ALTER TABLE campaign_messages ADD COLUMN recipient TEXT NOT NULL DEFAULT '';

UPDATE campaign_messages m
SET recipient = s.email
FROM subscribers s
WHERE s.id = m.subscriber_id AND m.email_id IS NOT NULL;

UPDATE campaign_messages m
SET recipient = lower(e.recipients::jsonb ->> 0)
FROM emails e
WHERE e.id = m.email_id AND m.recipient = ''
  AND e.recipients::jsonb ->> 0 IS NOT NULL;

-- +goose Down
ALTER TABLE campaign_messages DROP COLUMN IF EXISTS recipient;
