-- How often the runner has tried to hand this message to the mail
-- queue. A failure that is not about the message, a database that did
-- not answer, is tried again, and this is what ends the trying.

-- +goose Up
ALTER TABLE campaign_messages ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE campaign_messages DROP COLUMN IF EXISTS attempts;
