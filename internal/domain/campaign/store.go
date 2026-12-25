// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package campaign is the persistence, handler, and runner surface
// for bulk sends. The runner (runner.go) drains sending campaigns
// into the email queue in throttled batches. Routes live behind
// requireAuth + requireProject in server/routes.go.
package campaign

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database"
	cmodel "github.com/yousysadmin/mailyard/internal/models/campaign"
)

// Store persists campaigns and their per-recipient messages. Project
// scoped: a method taking projID answers nothing for a row another
// project owns.
type Store struct {
	database.Base
}

// NewStore builds the store on db, wiring the shared query helpers
// through database.Base.
func NewStore(db *sql.DB) *Store {
	return &Store{Base: database.NewBase(db)}
}

const campaignSelect = `
SELECT id, project_id, created_by, name, subject, from_email, from_name, reply_to,
       template_id, language, template_data, headers_json, status, list_id, smtp_group_id, send_rate,
       send_at_local_time, ab_test_enabled, ab_variants, unsubscribe_disabled, disable_signing,
       scheduled_at, scheduled_offset, started_at, completed_at, next_batch_at, created_at, updated_at,
       COALESCE((SELECT u.email FROM users u WHERE u.id = NULLIF(campaigns.created_by, '')::uuid), ''),
       COALESCE((SELECT t.name FROM templates t WHERE t.id = campaigns.template_id), ''),
       COALESCE((SELECT l.name FROM subscriber_lists l WHERE l.id = campaigns.list_id), ''),
       COALESCE((SELECT g.slug FROM smtp_server_groups g WHERE g.id = campaigns.smtp_group_id), ''),
       COALESCE((SELECT g.name FROM smtp_server_groups g WHERE g.id = campaigns.smtp_group_id), '')
FROM campaigns`

// Get returns one campaign within projID, or nil when there is no such
// row.
func (s *Store) Get(ctx context.Context, projID, id string) (*cmodel.Campaign, error) {
	row := s.QueryRow(ctx, campaignSelect+` WHERE project_id = ? AND id = ?`, projID, id)
	c, err := scanCampaign(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return c, err
}

// GetAny is the runner-side lookup (already claimed, no proj scope).
func (s *Store) GetAny(ctx context.Context, id string) (*cmodel.Campaign, error) {
	row := s.QueryRow(ctx, campaignSelect+` WHERE id = ?`, id)
	c, err := scanCampaign(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return c, err
}

// Find is List narrowed by f, with the count of what f matches so a
// paged client knows how far the list goes.
func (s *Store) Find(ctx context.Context, projID string, f store.ListFilter) ([]*cmodel.Campaign, int, error) {
	var where strings.Builder
	where.WriteString(` WHERE project_id = ?`)
	args := []any{projID}
	if f.Query != "" {
		where.WriteString(` AND name ILIKE ? ESCAPE '\'`)
		args = append(args, "%"+database.EscapeLike(f.Query)+"%")
	}

	if len(f.Statuses) > 0 {
		where.WriteString(` AND status = ANY(?::text[])`)
		args = append(args, f.Statuses)
	}

	var total int
	if err := s.QueryRow(ctx, `SELECT COUNT(*) FROM campaigns`+where.String(), args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	var sb strings.Builder
	sb.WriteString(campaignSelect)
	sb.WriteString(where.String())
	sb.WriteString(` ORDER BY created_at DESC`)
	if f.Limit > 0 {
		sb.WriteString(` LIMIT ? OFFSET ?`)
		args = append(args, f.Limit, f.Offset)
	}

	rows, err := s.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, 0, err
	}

	defer func() { _ = rows.Close() }()
	out := []*cmodel.Campaign{}
	for rows.Next() {
		c, err := scanCampaign(rows)
		if err != nil {
			return nil, 0, err
		}

		out = append(out, c)
	}

	return out, total, rows.Err()
}

// List returns every campaign in projID.
func (s *Store) List(ctx context.Context, projID string) ([]*cmodel.Campaign, error) {
	rows, err := s.Query(ctx, campaignSelect+` WHERE project_id = ? ORDER BY created_at DESC`, projID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*cmodel.Campaign
	for rows.Next() {
		c, err := scanCampaign(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, c)
	}

	return out, rows.Err()
}

// Put inserts the campaign, or updates the row's CONTENT when its id
// already exists.
//
// The lifecycle columns - status, scheduled_at, started_at,
// completed_at, next_batch_at - are deliberately absent from the
// conflict update. Every change to those goes through a guarded
// statement (Launch, TransitionStatus, SetRunState) that names the
// states it may move FROM, because an unguarded status write here is
// exactly how a concurrent Cancel was silently undone: Get read
// draft, the operator cancelled, and Put wrote the stale status back.
func (s *Store) Put(ctx context.Context, c *cmodel.Campaign) error {
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}

	_, err := s.Exec(ctx, `
        INSERT INTO campaigns (
            id, project_id, created_by, name, subject, from_email, from_name, reply_to,
            template_id, language, template_data, headers_json, status, list_id, smtp_group_id, send_rate,
            send_at_local_time, ab_test_enabled, ab_variants, unsubscribe_disabled, disable_signing,
            scheduled_at, started_at, completed_at, next_batch_at, created_at, updated_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET
            name               = excluded.name,
            subject            = excluded.subject,
            from_email         = excluded.from_email,
            from_name          = excluded.from_name,
            reply_to           = excluded.reply_to,
            template_id        = excluded.template_id,
            language           = excluded.language,
            template_data      = excluded.template_data,
            headers_json       = excluded.headers_json,
            smtp_group_id      = excluded.smtp_group_id,
            list_id            = excluded.list_id,
            send_rate          = excluded.send_rate,
            send_at_local_time = excluded.send_at_local_time,
            ab_test_enabled    = excluded.ab_test_enabled,
            ab_variants        = excluded.ab_variants,
            unsubscribe_disabled = excluded.unsubscribe_disabled,
            disable_signing    = excluded.disable_signing,
            updated_at         = excluded.updated_at
    `,
		c.ID, c.ProjectID, c.CreatedBy, c.Name, c.Subject, c.FromEmail, c.FromName, c.ReplyTo,
		c.TemplateID, c.Language, database.MustJSON(c.TemplateData), database.MustJSON(orEmptyHeaders(c.Headers)),
		c.Status, c.ListID, database.NullStr(c.SMTPGroupID),
		c.SendRate, c.SendAtLocalTime, c.ABTestEnabled, database.MustJSON(c.ABVariants), c.UnsubscribeDisabled,
		c.DisableSigning,
		database.NullTime(c.ScheduledAt), database.NullTime(c.StartedAt),
		database.NullTime(c.CompletedAt), database.NullTime(c.NextBatchAt),
		c.CreatedAt, database.NullTime(c.UpdatedAt),
	)

	return err
}

// Delete removes a draft or cancelled campaign none of whose messages
// was sent or may still be, and reports whether it did. Messages go with
// the campaign, and the unsubscribe link in a delivered one names its
// row. A pending message counts, because a runner may be claiming it.
//
// The campaign is locked in a statement of its own, so the DELETE reads
// the messages as they are once anybody holding the campaign is done: a
// fan-out writing them, or a retry putting a failed one back to queued.
func (s *Store) Delete(ctx context.Context, projID, id string) (bool, error) {
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}

	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		s.Q(`SELECT 1 FROM campaigns WHERE project_id = ? AND id = ? FOR UPDATE`), projID, id); err != nil {
		return false, err
	}

	res, err := tx.ExecContext(ctx, s.Q(`
        DELETE FROM campaigns c
        WHERE c.project_id = ? AND c.id = ? AND c.status IN ('draft', 'cancelled')
          AND NOT EXISTS (
              SELECT 1 FROM campaign_messages m
              WHERE m.campaign_id = c.id AND m.status IN ('pending', 'queued', 'sent')
          )`), projID, id)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}

	return n > 0, tx.Commit()
}

// Launch is Send's one guarded statement: it stamps the launch
// columns and moves the campaign out of draft or scheduled in the
// same UPDATE, so the state it checked is the state it changes.
// False means an operator moved the campaign first - the unguarded
// Put this replaces overwrote a concurrent Cancel with the stale
// status, resurrecting a cancelled campaign.
//
// scheduledOffset is the UTC offset scheduled_at was written with, in
// seconds, which a local-time campaign reads its wall clock from.
func (s *Store) Launch(ctx context.Context, projID, id, status string, scheduledAt *time.Time, scheduledOffset *int,
	startedAt, nextBatchAt *time.Time) (bool, error) {
	var offset any
	if scheduledOffset != nil {
		offset = *scheduledOffset
	}

	res, err := s.Exec(ctx, `
        UPDATE campaigns
        SET status = ?, scheduled_at = ?, scheduled_offset = ?, started_at = ?, next_batch_at = ?, updated_at = ?
        WHERE project_id = ? AND id = ? AND status IN (?, ?)`,
		status, database.NullTime(scheduledAt), offset, database.NullTime(startedAt),
		database.NullTime(nextBatchAt), time.Now().UTC(),
		projID, id, cmodel.StatusDraft, cmodel.StatusScheduled)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// TransitionStatus moves the campaign between lifecycle states only
// when it currently sits in one of the from states. Returns false
// when the guard failed (concurrent transition or invalid state).
func (s *Store) TransitionStatus(ctx context.Context, projID, id, to string, from ...string) (bool, error) {
	if len(from) == 0 {
		return false, errors.New("transition requires at least one from state")
	}

	var b strings.Builder
	b.WriteString(`UPDATE campaigns SET status = ?, updated_at = ? WHERE project_id = ? AND id = ? AND status IN (`)
	args := []any{to, time.Now().UTC(), projID, id}
	for i, f := range from {
		if i > 0 {
			b.WriteString(", ")
		}

		b.WriteString("?")
		args = append(args, f)
	}

	b.WriteString(")")
	res, err := s.Exec(ctx, b.String(), args...)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// SetRunState updates the runner-owned columns, but only while the
// campaign still sits in one of the from states. Reports whether it
// fired.
//
// The guard is the whole point and it is not optional, so from is
// checked like TransitionStatus checks it.
//
// Without it this statement was `WHERE id = ?` and it silently undid
// the operator. Pause and Cancel go through TransitionStatus, which is
// guarded - but the runner writes the status too, at the END of a batch
// it had already started. So pausing while a batch was in flight got
// the pause applied, the batch finished, and this UPDATE put the
// campaign back to sending and it carried on. Cancel went further: the
// remaining rows were skipped, CountPending then answered zero, and
// complete() stamped the CANCELLED campaign as sent and emitted
// campaign.completed.
func (s *Store) SetRunState(ctx context.Context, id string, status string, startedAt, completedAt, nextBatchAt *time.Time, from ...string) (bool, error) {
	if len(from) == 0 {
		return false, errors.New("set run state requires at least one from state")
	}

	var b strings.Builder
	b.WriteString(`
        UPDATE campaigns
        SET status = ?, started_at = COALESCE(?, started_at),
            completed_at = ?, next_batch_at = ?, updated_at = ?
        WHERE id = ? AND status IN (`)
	args := []any{status, database.NullTime(startedAt), database.NullTime(completedAt),
		database.NullTime(nextBatchAt), time.Now().UTC(), id}
	for i, f := range from {
		if i > 0 {
			b.WriteString(", ")
		}

		b.WriteString("?")
		args = append(args, f)
	}

	b.WriteString(")")
	res, err := s.Exec(ctx, b.String(), args...)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// Status reads just the lifecycle state, for the delivery loop to ask
// whether it should still be running.
//
// A column rather than the row: deliverBatch asks once per message, and
// the answer decides whether the next one is sent at all.
//
// Project-scoped even though the caller holds a campaign it has already
// claimed, so no exemption is needed - TestEveryTenantQueryNamesTheProject
// asked for this and scoping it is cheaper than arguing the caller is
// safe. The runner has the project id on the campaign in front of it.
func (s *Store) Status(ctx context.Context, projID, id string) (string, error) {
	var status string
	err := s.QueryRow(ctx,
		`SELECT status FROM campaigns WHERE project_id = ? AND id = ?`, projID, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	return status, err
}

// PromoteScheduled flips due scheduled campaigns to sending so the
// claim loop picks them up. Returns how many were promoted.
//
// A local-time campaign is due once its wall clock has arrived in the
// earliest timezone there is, UTC+14, so the fan-out can park every
// subscriber's message until that wall clock arrives in their own.
func (s *Store) PromoteScheduled(ctx context.Context, now time.Time) (int, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaigns
        SET status = ?, started_at = ?, next_batch_at = ?, updated_at = ?
        WHERE status = ? AND (
            scheduled_at <= ?
            OR (send_at_local_time
                AND scheduled_at + make_interval(secs => COALESCE(scheduled_offset, 0)) - interval '14 hours' <= ?)
        )
    `, cmodel.StatusSending, now, now, now, cmodel.StatusScheduled, now, now)
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()

	return int(n), err
}

// ClaimDue leases one sending campaign whose next batch is due, and
// the lease keeps a crashed batch from blocking the campaign for more
// than leaseFor.
//
// One statement, for the reason claimDueSQL in the email store is one:
// the SELECT-then-guarded-UPDATE it replaces made every node read the
// SAME head campaign and lose to whichever locked it first, answering
// nil for the whole tick even when a second due campaign existed - so
// batch latency grew with the node count. SKIP LOCKED makes a loser
// step over the contested row and take the next due one instead.
// Postgres re-checks a FOR UPDATE row's qualifier after granting the
// lock, so the status and due-time guards hold without a second
// statement.
func (s *Store) ClaimDue(ctx context.Context, now time.Time, leaseFor time.Duration) (*cmodel.Campaign, error) {
	row := s.QueryRow(ctx, `
        UPDATE campaigns SET next_batch_at = ?
        WHERE id = (
            SELECT id FROM campaigns
            WHERE status = ? AND (next_batch_at IS NULL OR next_batch_at <= ?)
            ORDER BY next_batch_at ASC
            LIMIT 1
            FOR UPDATE SKIP LOCKED
        )
        RETURNING id
    `, now.Add(leaseFor), cmodel.StatusSending, now)
	var id string
	if err := row.Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}

		return nil, err
	}

	return s.GetAny(ctx, id)
}

// ----------------------------------------------------------------------------
// Messages
// ----------------------------------------------------------------------------

// fanOutChunk is how many messages one INSERT carries.
const fanOutChunk = 5000

// BulkCreateMessages inserts the fan-out in one transaction, a chunk of
// rows per statement as parallel arrays rather than a round trip per
// row.
func (s *Store) BulkCreateMessages(ctx context.Context, msgs []*cmodel.Message) error {
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer func() {
		// ErrTxDone is the normal path: Commit already ran. Anything
		// else means the rollback itself failed, which can leave locks
		// held and is worth saying out loud.
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			slog.Warn("store: rollback failed", "err", rerr)
		}
	}()
	insert := s.Q(`
        INSERT INTO campaign_messages (id, campaign_id, subscriber_id, status, error_message, variant, deliver_at, created_at)
        SELECT * FROM unnest(?::uuid[], ?::uuid[], ?::uuid[], ?::text[], ?::text[], ?::text[], ?::timestamptz[], ?::timestamptz[])
        ON CONFLICT(campaign_id, subscriber_id) DO NOTHING
    `)
	now := time.Now().UTC()
	for chunk := range slices.Chunk(msgs, fanOutChunk) {
		n := len(chunk)
		id, campaignID, subscriberID := make([]string, n), make([]string, n), make([]string, n)
		status, errMsg, variant := make([]string, n), make([]string, n), make([]string, n)
		deliverAt, createdAt := make([]*time.Time, n), make([]time.Time, n)
		for i, m := range chunk {
			if m.ID == "" {
				m.ID = ids.New()
			}

			if m.CreatedAt.IsZero() {
				m.CreatedAt = now
			}

			id[i], campaignID[i], subscriberID[i] = m.ID, m.CampaignID, m.SubscriberID
			status[i], errMsg[i], variant[i] = m.Status, m.ErrorMessage, m.Variant
			deliverAt[i], createdAt[i] = m.DeliverAt, m.CreatedAt
		}

		if _, err := tx.ExecContext(ctx, insert, id, campaignID, subscriberID,
			status, errMsg, variant, deliverAt, createdAt); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// HasMessages reports whether fan-out already ran for the campaign.
func (s *Store) HasMessages(ctx context.Context, campaignID string) (bool, error) {
	var n int
	err := s.QueryRow(ctx, `SELECT COUNT(*) FROM campaign_messages WHERE campaign_id = ?`, campaignID).Scan(&n)

	return n > 0, err
}

const messageSelect = `
SELECT id, campaign_id, subscriber_id, email_id, recipient, status, error_message, variant,
       deliver_at, sent_at, opened_at, clicked_at, unsubscribed_at, created_at, attempts
FROM campaign_messages`

// PendingDue returns pending messages whose deliver_at (when set) has
// arrived, oldest first.
func (s *Store) PendingDue(ctx context.Context, campaignID string, now time.Time, limit int) ([]*cmodel.Message, error) {
	rows, err := s.Query(ctx, messageSelect+`
        WHERE campaign_id = ? AND status = ?
          AND (deliver_at IS NULL OR deliver_at <= ?)
        ORDER BY created_at ASC
        LIMIT ?
    `, campaignID, cmodel.MsgPending, now, limit)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	return collectMessages(rows)
}

// CountPending counts every pending message including future
// deliver_at rows (completion check).
func (s *Store) CountPending(ctx context.Context, campaignID string) (int, error) {
	var n int
	err := s.QueryRow(ctx, `
        SELECT COUNT(*) FROM campaign_messages WHERE campaign_id = ? AND status = ?
    `, campaignID, cmodel.MsgPending).Scan(&n)

	return n, err
}

// NextDeliverAt returns the earliest future deliver_at among pending
// messages, or nil when none is scheduled.
func (s *Store) NextDeliverAt(ctx context.Context, campaignID string) (*time.Time, error) {
	var t sql.NullTime
	err := s.QueryRow(ctx, `
        SELECT MIN(deliver_at) FROM campaign_messages
        WHERE campaign_id = ? AND status = ? AND deliver_at IS NOT NULL
    `, campaignID, cmodel.MsgPending).Scan(&t)
	if err != nil {
		return nil, err
	}

	if !t.Valid {
		return nil, nil
	}

	return &t.Time, nil
}

// QueueMessage claims a pending message for the email about to be sent
// for it, and keeps the address it goes to. Fenced on pending, so of two
// runners holding the same batch one sends, and a cancel that skipped
// the message meanwhile is not overwritten. Reports whether it did.
func (s *Store) QueueMessage(ctx context.Context, id, emailID, recipient string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaign_messages
        SET status = ?, error_message = '', email_id = ?, recipient = ?, attempts = attempts + 1
        WHERE id = ? AND status = ?
    `, cmodel.MsgQueued, emailID, recipient, id, cmodel.MsgPending)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// SettleMessage records the runner's own outcome for a message.
// emailID is the claim the caller took with QueueMessage, or empty when
// it took none. Written only while that is still true, so a runner that
// lost the message to another one, or to the worker's outcome, changes
// nothing.
//
// NullStr, because email_id is a uuid column and Postgres types the
// parameter as uuid: an empty string answers 22P02 on execute, though
// the statement prepares cleanly. The row then stayed pending and the
// campaign redelivered the same failing message on every batch.
func (s *Store) SettleMessage(ctx context.Context, id, emailID, status, errMsg string) error {
	_, err := s.Exec(ctx, `
        UPDATE campaign_messages SET status = ?, error_message = ?
        WHERE id = ?
          AND ((?::uuid IS NULL AND status = 'pending')
            OR (email_id = ? AND status = 'queued'))
    `, status, errMsg, id, database.NullStr(emailID), database.NullStr(emailID))

	return err
}

// ReleaseMessage gives a claimed message back, for a send that was
// refused and is to be tried again. A campaign cancelled meanwhile has
// already skipped what was pending, so there it is skipped as well. The
// attempt is given back too, since a full quota says nothing against it.
func (s *Store) ReleaseMessage(ctx context.Context, projID, id, emailID string) error {
	_, err := s.Exec(ctx, `
        UPDATE campaign_messages m SET
            status = CASE WHEN EXISTS (
                SELECT 1 FROM campaigns c WHERE c.id = m.campaign_id AND c.project_id = ? AND c.status = 'cancelled'
            ) THEN 'skipped' ELSE 'pending' END,
            email_id = NULL,
            recipient = '',
            attempts = GREATEST(m.attempts - 1, 0)
        WHERE m.id = ? AND m.email_id = ? AND m.status = 'queued'
    `, projID, id, emailID)

	return err
}

// DeferMessage puts a pending message off until a later time, after a
// failure that is not about the message. The one that makes attempts
// reach limit fails it instead, with the reason.
func (s *Store) DeferMessage(ctx context.Context, id string, until time.Time, limit int, reason string) error {
	_, err := s.Exec(ctx, `
        UPDATE campaign_messages SET
            attempts      = attempts + 1,
            status        = CASE WHEN attempts + 1 >= ? THEN 'failed' ELSE 'pending' END,
            error_message = ?,
            deliver_at    = ?
        WHERE id = ? AND status = 'pending'
    `, limit, reason, until, id)

	return err
}

// RecoverUnsent looks for claimed messages whose email was never
// written, which is a runner that died between the two. One claimed
// before stale goes back to pending, one claimed before lost is failed
// instead: its email may equally have been sent and purged since, and
// sending twice is the worse guess. So is one already tried limit times.
// Reports how many went back, and how
// many are younger than stale and so may still be on their way.
//
// The claim time is the email id's own, minted right before the claim.
// since is no later than the campaign's first email and keeps the look
// into the partitioned emails table to the days that can hold one.
func (s *Store) RecoverUnsent(ctx context.Context, projID, campaignID string, since, stale, lost time.Time, limit int) (recovered, waiting int, err error) {
	rows, err := s.Query(ctx, `
        UPDATE campaign_messages m SET
            status        = CASE WHEN m.email_id >= ?::uuid AND m.attempts < ? THEN 'pending' ELSE 'failed' END,
            error_message = CASE WHEN m.email_id >= ?::uuid AND m.attempts < ? THEN ''
                ELSE COALESCE(NULLIF(m.error_message, ''), 'the message was never handed to the mail queue') END,
            email_id      = NULL,
            recipient     = ''
        WHERE m.campaign_id = ? AND m.status = 'queued' AND m.email_id < ?::uuid
          AND NOT EXISTS (
              SELECT 1 FROM emails e
              WHERE e.id = m.email_id AND e.project_id = ? AND e.created_at >= ?
          )
        RETURNING m.status
    `, ids.Floor(lost), limit, ids.Floor(lost), limit, campaignID, ids.Floor(stale), projID, since)
	if err != nil {
		return 0, 0, err
	}

	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			return 0, 0, err
		}

		if status == cmodel.MsgPending {
			recovered++
		}
	}

	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	_ = rows.Close()

	err = s.QueryRow(ctx, `
        SELECT COUNT(*) FROM campaign_messages m
        WHERE m.campaign_id = ? AND m.status = 'queued' AND m.email_id >= ?::uuid
          AND NOT EXISTS (
              SELECT 1 FROM emails e
              WHERE e.id = m.email_id AND e.project_id = ? AND e.created_at >= ?
          )
    `, campaignID, ids.Floor(stale), projID, since).Scan(&waiting)

	return recovered, waiting, err
}

// MarkMessageByEmail syncs the message with its email's terminal
// status (called from the queue worker's finalize hook) and returns the
// campaign it belongs to, empty for a transactional send.
func (s *Store) MarkMessageByEmail(ctx context.Context, emailID, status, errMsg string) (string, error) {
	var sentAt any
	if status == cmodel.MsgSent {
		sentAt = time.Now().UTC()
	}

	var campaignID string
	err := s.QueryRow(ctx, `
        UPDATE campaign_messages SET status = ?, error_message = ?, sent_at = ?
        WHERE email_id = ?
        RETURNING campaign_id
    `, status, errMsg, sentAt, emailID).Scan(&campaignID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	return campaignID, err
}

// ClaimSettled stamps settled_at on a sent campaign none of whose
// messages is still waiting to be delivered, reporting whether this
// call did. Of several callers seeing the last message settle, exactly
// one gets true.
func (s *Store) ClaimSettled(ctx context.Context, projID, campaignID string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaigns c SET settled_at = now()
        WHERE c.project_id = ? AND c.id = ? AND c.status = 'sent' AND c.settled_at IS NULL
          AND NOT EXISTS (
            SELECT 1 FROM campaign_messages m
            WHERE m.campaign_id = c.id AND m.status IN ('pending', 'queued')
          )
    `, projID, campaignID)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// SkipPending marks every remaining pending message skipped
// (campaign cancelled). Returns the count.
func (s *Store) SkipPending(ctx context.Context, campaignID, reason string) (int, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaign_messages SET status = ?, error_message = ?
        WHERE campaign_id = ? AND status = ?
    `, cmodel.MsgSkipped, reason, campaignID, cmodel.MsgPending)
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()

	return int(n), err
}

// ListMessages pages a campaign's messages for the console, oldest
// first, resuming after the cursor. The campaign join enforces the
// project scope.
func (s *Store) ListMessages(ctx context.Context, projID, campaignID string, f store.CampaignMessageFilter) ([]*cmodel.Message, error) {
	limit := f.Limit
	if limit < 1 || limit > 201 {
		limit = 51
	}

	var q strings.Builder
	q.WriteString(`
        SELECT m.id, m.campaign_id, m.subscriber_id, m.email_id, m.status, m.error_message,
               m.variant, m.deliver_at, m.sent_at, m.opened_at, m.clicked_at, m.unsubscribed_at, m.created_at,
               COALESCE(s.email, '')
        FROM campaign_messages m
        JOIN campaigns c ON c.id = m.campaign_id
        -- LEFT: a subscriber deleted after the fan-out leaves the
        -- message row, and losing the whole row from the list would
        -- hide a send that actually happened.
        LEFT JOIN subscribers s ON s.id = m.subscriber_id
        WHERE c.project_id = ? AND m.campaign_id = ?`)
	args := []any{projID, campaignID}
	if f.Status != "" {
		q.WriteString(` AND m.status = ?`)
		args = append(args, f.Status)
	}

	if f.Email != "" {
		q.WriteString(` AND LOWER(s.email) = ?`)
		args = append(args, strings.ToLower(f.Email))
	}

	if !f.Cursor.IsZero() {
		q.WriteString(` AND (m.created_at, m.id) > (?, ?)`)
		args = append(args, f.Cursor.CreatedAt.UTC(), f.Cursor.ID)
	}

	q.WriteString(` ORDER BY m.created_at ASC, m.id ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.Query(ctx, q.String(), args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	return collectMessagesWithEmail(rows)
}

// MessageStats returns per-status counts, optionally split by variant.
func (s *Store) MessageStats(ctx context.Context, campaignID string) (map[string]int, map[string]map[string]int, error) {
	rows, err := s.Query(ctx, `
        SELECT status, variant, COUNT(*) FROM campaign_messages
        WHERE campaign_id = ? GROUP BY status, variant
    `, campaignID)
	if err != nil {
		return nil, nil, err
	}

	defer func() { _ = rows.Close() }()
	totals := map[string]int{}
	byVariant := map[string]map[string]int{}
	for rows.Next() {
		var status, variant string
		var n int
		if err := rows.Scan(&status, &variant, &n); err != nil {
			return nil, nil, err
		}

		totals[status] += n
		if variant != "" {
			if byVariant[variant] == nil {
				byVariant[variant] = map[string]int{}
			}

			byVariant[variant][status] += n
		}
	}

	return totals, byVariant, rows.Err()
}

// orEmptyHeaders keeps the wire and the column at {} rather than null.
func orEmptyHeaders(h map[string]string) map[string]string {
	if h == nil {
		return map[string]string{}
	}

	return h
}

func scanCampaign(r interface{ Scan(...any) error }) (*cmodel.Campaign, error) {
	var c cmodel.Campaign
	var data, headers, variants string
	var scheduledAt, startedAt, completedAt, nextBatchAt, updatedAt sql.NullTime
	var scheduledOffset sql.NullInt32
	if err := r.Scan(&c.ID, &c.ProjectID, &c.CreatedBy, &c.Name, &c.Subject,
		&c.FromEmail, &c.FromName, &c.ReplyTo, &c.TemplateID, &c.Language, &data, &headers, &c.Status,
		&c.ListID, database.Str(&c.SMTPGroupID), &c.SendRate, &c.SendAtLocalTime, &c.ABTestEnabled, &variants,
		&c.UnsubscribeDisabled, &c.DisableSigning, &scheduledAt, &scheduledOffset, &startedAt, &completedAt, &nextBatchAt,
		&c.CreatedAt, &updatedAt,
		&c.CreatedByEmail, &c.TemplateName, &c.ListName, &c.SMTPGroup, &c.SMTPGroupName); err != nil {
		return nil, err
	}

	database.MustUnmarshalJSON(data, &c.TemplateData)
	database.MustUnmarshalJSON(headers, &c.Headers)
	c.Headers = orEmptyHeaders(c.Headers)
	database.MustUnmarshalJSON(variants, &c.ABVariants)
	if scheduledAt.Valid {
		c.ScheduledAt = new(scheduledAt.Time)
	}

	if scheduledOffset.Valid {
		c.ScheduledOffset = new(int(scheduledOffset.Int32))
	}

	if startedAt.Valid {
		c.StartedAt = new(startedAt.Time)
	}

	if completedAt.Valid {
		c.CompletedAt = new(completedAt.Time)
	}

	if nextBatchAt.Valid {
		c.NextBatchAt = new(nextBatchAt.Time)
	}

	if updatedAt.Valid {
		c.UpdatedAt = new(updatedAt.Time)
	}

	return &c, nil
}

func scanMessage(r interface{ Scan(...any) error }) (*cmodel.Message, error) {
	var m cmodel.Message
	var deliverAt, sentAt, openedAt, clickedAt, unsubscribedAt sql.NullTime
	if err := r.Scan(&m.ID, &m.CampaignID, &m.SubscriberID, database.Str(&m.EmailID), &m.Recipient, &m.Status,
		&m.ErrorMessage, &m.Variant, &deliverAt, &sentAt, &openedAt, &clickedAt, &unsubscribedAt, &m.CreatedAt, &m.Attempts); err != nil {
		return nil, err
	}

	if deliverAt.Valid {
		m.DeliverAt = new(deliverAt.Time)
	}

	if sentAt.Valid {
		m.SentAt = new(sentAt.Time)
	}

	if openedAt.Valid {
		m.OpenedAt = new(openedAt.Time)
	}

	if clickedAt.Valid {
		m.ClickedAt = new(clickedAt.Time)
	}

	if unsubscribedAt.Valid {
		m.UnsubscribedAt = new(unsubscribedAt.Time)
	}

	return &m, nil
}

// collectMessagesWithEmail reads the console list shape, which
// carries one extra joined column. Separate from collectMessages
// rather than a flag: the two queries select different things, and a
// scan that guesses which is a scan that will eventually guess wrong.
func collectMessagesWithEmail(rows *sql.Rows) ([]*cmodel.Message, error) {
	var out []*cmodel.Message
	for rows.Next() {
		var m cmodel.Message
		var deliverAt, sentAt, openedAt, clickedAt, unsubscribedAt sql.NullTime
		if err := rows.Scan(&m.ID, &m.CampaignID, &m.SubscriberID, database.Str(&m.EmailID), &m.Status,
			&m.ErrorMessage, &m.Variant, &deliverAt, &sentAt, &openedAt, &clickedAt, &unsubscribedAt,
			&m.CreatedAt, &m.Email); err != nil {
			return nil, err
		}

		if deliverAt.Valid {
			m.DeliverAt = new(deliverAt.Time)
		}

		if sentAt.Valid {
			m.SentAt = new(sentAt.Time)
		}

		if openedAt.Valid {
			m.OpenedAt = new(openedAt.Time)
		}

		if clickedAt.Valid {
			m.ClickedAt = new(clickedAt.Time)
		}

		if unsubscribedAt.Valid {
			m.UnsubscribedAt = new(unsubscribedAt.Time)
		}

		out = append(out, &m)
	}

	return out, rows.Err()
}

func collectMessages(rows *sql.Rows) ([]*cmodel.Message, error) {
	var out []*cmodel.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, m)
	}

	return out, rows.Err()
}

// ----------------------------------------------------------------------------
// Tracking
// ----------------------------------------------------------------------------

// GetMessageAny loads a message without project scope, for the
// signed public tracking surface.
func (s *Store) GetMessageAny(ctx context.Context, id string) (*cmodel.Message, error) {
	row := s.QueryRow(ctx, messageSelect+` WHERE id = ?`, id)
	m, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return m, err
}

// MarkOpened stamps the first open (later opens keep the original
// time).
// MarkOpened stamps the first open, reporting whether a row changed.
//
// The bool matters: the UPDATE matches nothing both when the message
// was already open and when the id names no row at all, and the second
// case means a signed pixel URL points at nothing. Swallowing that
// distinction is what made an open rate stuck at zero impossible to
// diagnose from outside.
func (s *Store) MarkOpened(ctx context.Context, messageID string, t time.Time) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaign_messages SET opened_at = ? WHERE id = ? AND opened_at IS NULL
    `, t, messageID)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}

	return n > 0, nil
}

// MarkClicked stamps the first click. A click implies an open, so the
// open stamp is backfilled too.
func (s *Store) MarkClicked(ctx context.Context, messageID string, t time.Time) error {
	if _, err := s.Exec(ctx, `
        UPDATE campaign_messages SET clicked_at = ? WHERE id = ? AND clicked_at IS NULL
    `, t, messageID); err != nil {
		return err
	}

	// The bool is not interesting here: a click on an already-open
	// message legitimately marks nothing.
	_, err := s.MarkOpened(ctx, messageID, t)

	return err
}

// MarkUnsubscribed stamps the first unsubscribe through the message's
// link and reports whether this call was that first one. A mail client
// may POST the one-click more than once, and the caller writes the
// timeline event only for the first.
func (s *Store) MarkUnsubscribed(ctx context.Context, messageID string, t time.Time) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaign_messages SET unsubscribed_at = ? WHERE id = ? AND unsubscribed_at IS NULL
    `, t, messageID)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}

	return n > 0, nil
}

// UpsertTrackedLink registers a rewritten link once per grouping.
// The grouping is (project, campaign): a campaign shares one row per
// URL across its messages, so click_count is the campaign total, and
// transactional links group per project the same way with an empty
// campaign id.
func (s *Store) UpsertTrackedLink(ctx context.Context, l *cmodel.TrackedLink) error {
	if l.ID == "" {
		l.ID = ids.New()
	}

	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now().UTC()
	}

	_, err := s.Exec(ctx, `
        INSERT INTO tracked_links (id, project_id, campaign_id, original_url, hash, click_count, created_at)
        VALUES (?, ?, ?, ?, ?, 0, ?)
        ON CONFLICT(project_id, campaign_id, hash) DO NOTHING
    `, l.ID, database.NullStr(l.ProjectID), database.NullStr(l.CampaignID),
		l.OriginalURL, l.Hash, l.CreatedAt)

	return err
}

// GetTrackedLink returns one tracked link within projID, or nil when
// there is no such row.
func (s *Store) GetTrackedLink(ctx context.Context, projID, campaignID, hash string) (*cmodel.TrackedLink, error) {
	row := s.QueryRow(ctx, `
        SELECT id, project_id, campaign_id, original_url, hash, click_count, created_at
        FROM tracked_links
        WHERE project_id = ?
          AND campaign_id IS NOT DISTINCT FROM ?::uuid
          AND hash = ?
    `, projID, database.NullStr(campaignID), hash)
	var l cmodel.TrackedLink
	err := row.Scan(&l.ID, database.Str(&l.ProjectID), database.Str(&l.CampaignID),
		&l.OriginalURL, &l.Hash, &l.ClickCount, &l.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return &l, nil
}

// TrackedLinkURLs answers the original destination behind a set of
// link hashes, project wide, keyed by hash. Hashes nothing was
// registered for are simply absent from the map.
//
// Project wide rather than per scope on purpose: the hash bakes its
// scope in (HashLink hashes scope and URL together), so one hash
// cannot name two different destinations within a project - and the
// caller, holding only a rendered body, has no scope to offer.
func (s *Store) TrackedLinkURLs(ctx context.Context, projID string, hashes []string) (map[string]string, error) {
	out := map[string]string{}
	if len(hashes) == 0 {
		return out, nil
	}

	var b strings.Builder
	b.WriteString(`SELECT hash, original_url FROM tracked_links WHERE project_id = ? AND hash IN (`)
	args := []any{projID}
	for i, h := range hashes {
		if i > 0 {
			b.WriteString(", ")
		}

		b.WriteString("?")
		args = append(args, h)
	}

	b.WriteString(")")
	rows, err := s.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var hash, url string
		if err := rows.Scan(&hash, &url); err != nil {
			return nil, err
		}

		out[hash] = url
	}

	return out, rows.Err()
}

// ListTrackedLinks reads one campaign's links.
//
// A transactional link has no campaign, so campaign_id is NULL and
// both halves have to say so: NullStr writing, and IS NOT DISTINCT
// FROM reading, because = NULL is NULL rather than true. Passing ""
// straight through made Postgres refuse the statement outright.
//
// ListTrackedLinks returns every rewritten link with its click tally,
// most clicked first, for the per-campaign analytics readout.
func (s *Store) ListTrackedLinks(ctx context.Context, campaignID string) ([]*cmodel.TrackedLink, error) {
	rows, err := s.Query(ctx, `
        SELECT id, project_id, campaign_id, original_url, hash, click_count, created_at
        FROM tracked_links WHERE campaign_id = ?
        ORDER BY click_count DESC, original_url ASC
    `, campaignID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*cmodel.TrackedLink
	for rows.Next() {
		var l cmodel.TrackedLink
		if err := rows.Scan(&l.ID, database.Str(&l.ProjectID), database.Str(&l.CampaignID), &l.OriginalURL,
			&l.Hash, &l.ClickCount, &l.CreatedAt); err != nil {
			return nil, err
		}

		out = append(out, &l)
	}

	return out, rows.Err()
}

// EventSeries buckets a campaign's raw tracking events per day.
//
// Series length is bounded by the retention sweep on tracking_events,
// not by this query - a purged event leaves the per-message and
// per-link counters intact but drops out of the series.
func (s *Store) EventSeries(ctx context.Context, campaignID, eventType string, from, to *time.Time) ([]cmodel.DayCount, error) {
	query := `
        SELECT to_char(e.created_at, 'YYYY-MM-DD') AS day, COUNT(*)
        FROM tracking_events e
        JOIN campaign_messages m ON m.id = e.campaign_message_id
        WHERE m.campaign_id = ? AND e.event_type = ?`
	args := []any{campaignID, eventType}
	if from != nil {
		query += ` AND e.created_at >= ?`
		args = append(args, from.UTC())
	}

	if to != nil {
		query += ` AND e.created_at < ?`
		args = append(args, to.UTC())
	}

	query += ` GROUP BY day ORDER BY day ASC`
	rows, err := s.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []cmodel.DayCount
	for rows.Next() {
		var d cmodel.DayCount
		if err := rows.Scan(&d.Day, &d.Count); err != nil {
			return nil, err
		}

		out = append(out, d)
	}

	return out, rows.Err()
}

// IncrementLinkClicks adds one to a tracked link's tally.
func (s *Store) IncrementLinkClicks(ctx context.Context, id string) error {
	_, err := s.Exec(ctx, `UPDATE tracked_links SET click_count = click_count + 1 WHERE id = ?`, id)

	return err
}

// InsertTrackingEvent appends one raw hit to the event log.
func (s *Store) InsertTrackingEvent(ctx context.Context, ev *cmodel.TrackingEvent) error {
	if ev.ID == "" {
		ev.ID = ids.New()
	}

	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}

	_, err := s.Exec(ctx, `
        INSERT INTO tracking_events (id, email_id, campaign_message_id, event_type,
                                     tracked_link_id, ip, user_agent, created_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?)
    `, ev.ID, database.NullStr(ev.EmailID), database.NullStr(ev.CampaignMessageID), ev.EventType,
		database.NullStr(ev.TrackedLinkID), ev.IP, ev.UserAgent, ev.CreatedAt)

	return err
}

// ForgetRecipient erases one address from the messages of the project's
// campaigns. The rows stay, they are what the campaign counts. A queued
// message is left alone, like every row in flight.
func (s *Store) ForgetRecipient(ctx context.Context, projID, email string) (int64, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaign_messages m SET recipient = ''
        FROM campaigns c
        WHERE c.id = m.campaign_id AND c.project_id = ? AND m.recipient = ? AND m.status <> 'queued'
    `, projID, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// ForgetAllRecipients is ForgetRecipient for every address.
func (s *Store) ForgetAllRecipients(ctx context.Context, projID string) (int64, error) {
	res, err := s.Exec(ctx, `
        UPDATE campaign_messages m SET recipient = ''
        FROM campaigns c
        WHERE c.id = m.campaign_id AND c.project_id = ? AND m.recipient <> '' AND m.status <> 'queued'
    `, projID)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// EngagementStats returns unique opened and clicked message counts.
func (s *Store) EngagementStats(ctx context.Context, campaignID string) (opened, clicked, unsubscribed int, err error) {
	err = s.QueryRow(ctx, `
        SELECT COUNT(opened_at), COUNT(clicked_at), COUNT(unsubscribed_at)
        FROM campaign_messages WHERE campaign_id = ?
    `, campaignID).Scan(&opened, &clicked, &unsubscribed)

	return opened, clicked, unsubscribed, err
}

// PurgeTrackingEventsOlderThan trims every tracking event, opens,
// clicks and unsubscribes alike. The per-message stamps and per-link
// counters they rolled up into are kept -- those are the numbers the
// campaign reports, and they are already aggregated.
func (s *Store) PurgeTrackingEventsOlderThan(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `DELETE FROM tracking_events WHERE created_at < ?`, before)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// GetMessageByEmail finds the campaign message an email belongs to,
// or (nil, nil) for a transactional send.
//
// Tracking keys on the email id now, so this is how a campaign's own
// per-message opened_at / clicked_at and its aggregate counts keep
// working: the handler marks the email, then asks whether there is
// also a campaign message behind it.
func (s *Store) GetMessageByEmail(ctx context.Context, emailID string) (*cmodel.Message, error) {
	if emailID == "" {
		return nil, nil
	}

	row := s.QueryRow(ctx, messageSelect+` WHERE email_id = ?`, emailID)
	m, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return m, err
}
