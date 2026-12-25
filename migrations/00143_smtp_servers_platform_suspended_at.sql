-- When a platform administrator suspended a project's relay node, kept
-- apart from status, which is the project's own decision about it. They
-- shared one column, so the project's approve undid the operator's stop.
--
-- On the server row and not on relay_nodes, so approving is one UPDATE
-- that reads and writes the same row and a suspension landing at the
-- same moment is not lost. The pool needs no such column: the platform
-- owns the status there.
--
-- Suspensions already in force carry over. The project's own status
-- stays disabled under them.

-- +goose Up
ALTER TABLE smtp_servers ADD COLUMN platform_suspended_at TIMESTAMPTZ;

UPDATE smtp_servers
SET platform_suspended_at = now(), validation_error = ''
WHERE status = 'disabled'
  AND validation_error = 'suspended by an administrator'
  AND id IN (SELECT server_id FROM relay_nodes WHERE project_id IS NOT NULL);

-- +goose Down
UPDATE smtp_servers
SET status = 'disabled', validation_error = 'suspended by an administrator'
WHERE platform_suspended_at IS NOT NULL;

ALTER TABLE smtp_servers DROP COLUMN IF EXISTS platform_suspended_at;
