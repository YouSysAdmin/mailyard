-- Whether the address of an account was ever proven to belong to the
-- person who holds its password.
--
-- email_verified answers "may this account sign in". Public signup on
-- an install that cannot mail a confirmation link sets it without any
-- confirmation, so it is no proof, and a sign-in through an identity
-- provider must not adopt an account on the strength of it.
--
-- FALSE by default: a creation path that forgets the column leaves the
-- account unproven, which refuses a link and nothing else.
--
-- The backfill marks only what cannot have been squatted at signup.
-- Signup always stored a password and never made an administrator, so
-- a row with no password was created by an administrator or by an
-- identity provider, and so was a row of account type 2. An existing
-- administrator already holds more than a link could give them. Every
-- other row stays unproven, because an account an administrator
-- created with a password looks exactly like a self-registered one,
-- and the audit events that could tell them apart are pruned by
-- retention. Those people sign in as before, and an identity already
-- linked keeps working. Only a new link by address is refused, until
-- the address is confirmed or an administrator reclaims the account.

-- +goose Up
ALTER TABLE users ADD COLUMN email_proven BOOLEAN NOT NULL DEFAULT FALSE;

UPDATE users SET email_proven = TRUE
WHERE email_verified AND (password_hash IS NULL OR account_type = 2 OR admin);

-- +goose Down
ALTER TABLE users DROP COLUMN IF EXISTS email_proven;
