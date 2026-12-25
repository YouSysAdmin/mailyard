-- Which campaign queued this message, NULL for every other send.
--
-- The link used to run only the other way, from campaign_messages, and
-- deleting a campaign removes those rows. Its failed mail was then
-- indistinguishable from transactional mail, and a retry has to ask for
-- the recipient's consent before it sends the first kind.
--
-- No foreign key: the mark has to outlive the campaign. Only mail that
-- may still go out or be retried is filled in, the rest is never sent
-- again.

-- +goose Up
ALTER TABLE emails ADD COLUMN campaign_id UUID;

UPDATE emails e
SET campaign_id = m.campaign_id
FROM campaign_messages m
WHERE m.email_id = e.id
  AND m.status IN ('queued', 'failed')
  AND e.status IN ('pending', 'queued', 'scheduled', 'processing', 'failed');

-- +goose Down
ALTER TABLE emails DROP COLUMN IF EXISTS campaign_id;
