// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package email

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database"
	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
)

// Filter aliases the interface's filter type for local brevity.
type Filter = store.EmailFilter

// Store persists the email log, which doubles as the delivery queue.
// Project scoped: a method taking projID answers nothing for a row
// another project owns.
type Store struct {
	database.Base
}

// NewStore takes optional read replicas, used by the log listing and the status counts (database.replica_reads.email_log).
// The quota count before a send and every queue method stay on the
// primary.
//
// Whether they arrive at all is the operator's call - see
// env.ReplicaReadsConfig.
func NewStore(db *sql.DB, replicas ...*sql.DB) *Store {
	return &Store{Base: database.NewBase(db, replicas...)}
}

// emailColumns is split out of emailSelect because the claim below
// returns the same shape from a RETURNING clause, and scanEmail reads
// them positionally - two hand-maintained lists would drift.
const emailColumns = `id, project_id, created_by, api_key_id, credential_id, smtp_server_id, smtp_group_id, sender, recipients,
       subject, template_name, html_body, text_body, attachments_json, headers_json,
       list_unsubscribe_url, list_unsubscribe_mailto, list_unsubscribe_post, unsubscribe_list_id,
       status, error_message, attempts, max_attempts, next_attempt_at, claimed_at,
       created_at, scheduled_at, sent_at,
       tracked, opened_at, clicked_at, open_count, click_count, delivered_via, signing,
       tags, metadata, system, campaign_id`

const emailSelect = `
SELECT ` + emailColumns + `
FROM emails`

// idWindow is how far either side of an id's own timestamp the row it
// names can have been created.
//
// The id is minted by ids.New() and the row is written moments later, so
// in practice the gap is microseconds. An hour is not a guess at that
// gap - it is a bound wide enough that no realistic delay can escape it
// while still naming at most two of a WEEK-long partition. Nothing here
// depends on it being tight: missing the window costs a second query,
// never a wrong answer.
const idWindow = time.Hour

// ----------------------------------------------------------------------------
// Statements
// ----------------------------------------------------------------------------

// claimDueSQL grabs a batch of due rows in a single statement. The inner
// select locks the candidates, the outer update marks them processing,
// and RETURNING gives the rows back.
//
// SKIP LOCKED is what makes several workers safe together: once a node
// has locked a row the others simply do not see it, so nobody fights
// over the same batch.
//
// We deliberately do not repeat the status filter on the outer UPDATE.
// Postgres re-checks the qualifier of a FOR UPDATE row after it takes
// the lock, so anything claimed in the meantime drops out by itself.
//
// The two statuses are written as literals instead of parameters, and
// that matters more than it looks. idx_emails_queue is a partial index,
// and Postgres will only use one if it can prove the query predicate
// implies the index predicate. It cannot prove that about
// `status = ANY(ARRAY[$1,$2])`. Because pgx prepares its statements,
// Postgres is free to switch to a generic plan after the fifth run, and
// from then on every poll scans every partition.
//
// They are typed out rather than built from the status constants.
// TestTheClaimNamesTheStatusesItMeans catches a rename, and the query
// evaluator behind the schema and tenancy guards looks constants up by
// package name, which our aliased import would hide from it.
const claimDueSQL = `
UPDATE emails
SET status = ?, claimed_at = ?, attempts = attempts + 1
WHERE id IN (
    SELECT id FROM emails
    WHERE status IN ('queued', 'scheduled')
      AND next_attempt_at <= ?
    ORDER BY next_attempt_at ASC
    LIMIT ?
    FOR UPDATE SKIP LOCKED
)
RETURNING ` + emailColumns

// claimDueCappedSQL is claimDueSQL holding each project to a share of
// the pool. busy counts what a project already has in processing, a
// row with a live pull relay assignment excepted since it holds no
// delivery goroutine. fair ranks each project's due rows and keeps the
// ones that fit beside that count, which is what bounds a single batch
// too: the processing count is read before this statement claims
// anything. The ranking lives in its own CTE because Postgres refuses
// FOR UPDATE beside a window function, and the locking select stays a
// plain walk of idx_emails_queue. Statuses are literal for the reason
// on claimDueSQL.
const claimDueCappedSQL = `
WITH busy AS MATERIALIZED (
    SELECT b.project_id, count(*) AS n FROM emails b
    WHERE b.status = 'processing'
      AND NOT EXISTS (
          SELECT 1 FROM relay_assignments ra
          WHERE ra.email_id = b.id AND ra.expires_at > ?
      )
    GROUP BY b.project_id
),
fair AS MATERIALIZED (
    SELECT d.id FROM (
        SELECT q.id, q.project_id,
               row_number() OVER (PARTITION BY q.project_id ORDER BY q.next_attempt_at, q.id) AS rn
        FROM emails q
        WHERE q.status IN ('queued', 'scheduled')
          AND q.next_attempt_at <= ?
    ) d
    LEFT JOIN busy ON busy.project_id = d.project_id
    WHERE d.rn + COALESCE(busy.n, 0) <= ?
)
UPDATE emails
SET status = ?, claimed_at = ?, attempts = attempts + 1
WHERE id IN (
    SELECT e.id FROM emails e
    WHERE e.status IN ('queued', 'scheduled')
      AND e.next_attempt_at <= ?
      AND e.id IN (SELECT fair.id FROM fair)
    ORDER BY e.next_attempt_at ASC
    LIMIT ?
    FOR UPDATE OF e SKIP LOCKED
)
RETURNING ` + emailColumns

// recoverStuckSQL returns rows abandoned in processing to the queue.
//
// The status it looks for is LITERAL, for the reason spelled out at
// length on claimDueSQL: it is the other query with no date predicate
// over a table partitioned by date, so it too depends on being able to
// use the PARTIAL idx_emails_queue, and a parameter is not something
// Postgres can prove anything about under a generic plan. `processing`
// is in that index's predicate precisely to serve this sweep.
//
// Typed out and covered by TestTheClaimNamesTheStatusesItMeans, for the
// reason on claimDueSQL above.
//
// A row handed to a PULL relay node is processing for the life of its
// assignment, which is longer than a claim - the node is delivering
// it, and taking it back while the node still holds it delivers it
// twice. So a live assignment excludes the row here, and the
// assignment sweep (relaynode) is what returns it when the node stops
// saying it has it.
const recoverStuckSQL = `
UPDATE emails
SET status = ?, claimed_at = NULL, next_attempt_at = ?
WHERE status = 'processing' AND claimed_at < ?
  AND NOT EXISTS (
      SELECT 1 FROM relay_assignments ra
      WHERE ra.email_id = emails.id AND ra.expires_at > ?
  )`

// addressMatchClause is the predicate that decides whether a stored
// message involves one address.
//
// Four branches, because these columns hold a mailbox rather than a bare
// address: withRegisteredName stores `"Acme" <no-reply@acme.com>` where
// a project registered a name, and a recipient is whatever the caller
// sent, so `Bob Smith <bob@x.test>` is an ordinary value. Matching only
// the bare forms makes erasure answer 200 with deleted:0 while the
// subject's mail and its attachment blobs stay.
//
// The angle brackets and quotes are load-bearing: they keep bob@x.test
// from matching notbob@x.test as a substring. EscapeLike stops the
// address carrying wildcards into the pattern. This statement deletes,
// so both matter.
//
// One clause shared by two statements, since the key-collecting query
// and the DELETE must select the same rows - a wider key set drops a
// blob a live row still names, a narrower one leaks the object.
//
// A package constant, so both statements stay compile-time constants and
// TestNoDynamicSQL can compute them. Returning it from a helper would
// make both unverifiable.
const addressMatchClause = `(LOWER(sender) = ?
                 OR LOWER(sender) LIKE ? ESCAPE '\'
                 OR LOWER(recipients) LIKE ? ESCAPE '\'
                 OR LOWER(recipients) LIKE ? ESCAPE '\')`

// pruneByID answers the partition window an id implies, for a lookup
// that would otherwise visit every one.
//
// `emails` is range partitioned by created_at, so `WHERE id = ?` on its
// own makes Postgres seek in every live partition. That is not a scan,
// but it is not free either - at 2M rows across 104 partitions a lookup
// by id costs around 488us against 15us when the window is named, and
// the cost grows with every partition added. The tracking pixel pays it
// on every open.
//
// A v7 id carries the millisecond it was minted, which is what makes
// this possible. It is only roughly created_at, though: the id is minted
// before the insert, and a caller setting created_at itself, an import
// or a fixture, can push the two arbitrarily far apart. So we keep the
// window generous and every caller falls back to the unpruned query when
// it finds nothing. The fast path is only a hint - correctness comes
// from the fallback.
func pruneByID(id string) (from, to time.Time, ok bool) {
	minted, ok := ids.MintedAt(id)
	if !ok {
		return time.Time{}, time.Time{}, false
	}

	return minted.Add(-idWindow), minted.Add(idWindow), true
}

// Get returns one email within projID, or nil when there is no such
// row.
func (s *Store) Get(ctx context.Context, projID, id string) (*emailmodel.Email, error) {
	if from, to, ok := pruneByID(id); ok {
		e, err := scanEmail(s.QueryRow(ctx,
			emailSelect+` WHERE project_id = ? AND id = ? AND NOT system AND created_at >= ? AND created_at < ?`,
			projID, id, from, to))
		if err == nil {
			return e, nil
		}

		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	// Either the id carries no timestamp, or the row is outside the
	// window. Ask the whole table rather than answer "no such message"
	// on the strength of an approximation.
	row := s.QueryRow(ctx, emailSelect+` WHERE project_id = ? AND id = ? AND NOT system`, projID, id)
	e, err := scanEmail(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return e, err
}

// GetAny loads an email without a project scope. Reserved for the
// signed public tracking surface (the token IS the authorization).
//
// The hottest caller of the pruning above: this runs on every open and
// every click, unauthenticated, and the URL that reaches it never
// expires.
func (s *Store) GetAny(ctx context.Context, id string) (*emailmodel.Email, error) {
	if from, to, ok := pruneByID(id); ok {
		e, err := scanEmail(s.QueryRow(ctx,
			emailSelect+` WHERE id = ? AND created_at >= ? AND created_at < ?`, id, from, to))
		if err == nil {
			return e, nil
		}

		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	row := s.QueryRow(ctx, emailSelect+` WHERE id = ?`, id)
	e, err := scanEmail(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return e, err
}

// GetTrackingState is GetAny narrowed to what the tracking handlers
// read, with the same id-window pruning. A message stored inline
// carries its attachments in the row, and every open would otherwise
// read them.
func (s *Store) GetTrackingState(ctx context.Context, id string) (*emailmodel.TrackingState, error) {
	scan := func(r *sql.Row) (*emailmodel.TrackingState, error) {
		var st emailmodel.TrackingState
		if err := r.Scan(&st.ProjectID, &st.CreatedAt, &st.OpenCount, &st.ClickCount); err != nil {
			return nil, err
		}

		return &st, nil
	}

	if from, to, ok := pruneByID(id); ok {
		st, err := scan(s.QueryRow(ctx, `
            SELECT project_id, created_at, open_count, click_count FROM emails
            WHERE id = ? AND created_at >= ? AND created_at < ?`, id, from, to))
		if err == nil {
			return st, nil
		}

		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	st, err := scan(s.QueryRow(ctx, `
        SELECT project_id, created_at, open_count, click_count FROM emails
        WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return st, err
}

// listLimit is the store's own clamp, one more than the API ceiling
// because the handler asks for limit+1 to learn whether a next page
// exists.
func listLimit(n int) int {
	if n < 1 || n > 201 {
		return 51
	}

	return n
}

// List returns the project's emails, newest first.
//
// Search matches a RECIPIENT address or the SUBJECT, in two clauses
// because the columns are asked different questions. recipients is a
// JSON array and the needle is quoted (%"a@b.com"%) so a partial
// address cannot match. subject is prose, so a plain substring. Both
// without regard to case: an address is written however the caller
// wrote it, and a log search that misses Bob@x.test for bob@x.test
// reads as "that message was never sent".
//
// Not the body: the largest column on the largest table, and a
// question nobody asks of a delivery log.
//
// The term goes through EscapeLike, or a bare % matches everything and
// reads as a broken filter.
func (s *Store) List(ctx context.Context, projID string, f Filter) ([]*emailmodel.Email, error) {
	query := emailSelect + ` WHERE project_id = ? AND NOT system`
	args := []any{projID}
	if len(f.Statuses) > 0 {
		query += ` AND status = ANY(?::text[])`
		args = append(args, f.Statuses)
	}

	// The cursor is `(created_at, id)`, and the row-value comparison is
	// what makes it one condition rather than two that can disagree.
	// Without the id, a tie in created_at straddling a page boundary
	// SKIPS every row sharing that timestamp - they show on neither page,
	// so the log is missing a message that was sent.
	if !f.Cursor.IsZero() {
		query += ` AND (created_at, id) < (?, ?)`
		args = append(args, f.Cursor.CreatedAt.UTC(), f.Cursor.ID)
	}

	// The window bounds created_at, which is also what the table is
	// partitioned on, so each of these prunes partitions as well as
	// rows.
	if f.From != nil {
		query += ` AND created_at >= ?`
		args = append(args, f.From.UTC())
	}

	if f.To != nil {
		query += ` AND created_at < ?`
		args = append(args, f.To.UTC())
	}

	if f.After != nil {
		query += ` AND created_at > ?`
		args = append(args, f.After.UTC())
	}

	// The address filters. A substring of the stored text by default,
	// which the trigram indexes serve. Exact is one whole address, and
	// these columns hold MAILBOXES rather than bare addresses -
	// withRegisteredName stores `"Acme" <no-reply@acme.com>`, and a
	// recipient is whatever the caller wrote - so the address is
	// accepted bare or in angle brackets, the shapes addressMatchClause
	// settled on. The brackets keep bob@x.test from matching
	// notbob@x.test. The recipient array is unpacked so each element is
	// judged whole rather than the JSON text searched.
	switch {
	case f.Exact && f.Sender != "":
		query += ` AND (LOWER(sender) = ? OR LOWER(sender) LIKE ? ESCAPE '\')`
		addr := strings.ToLower(strings.TrimSpace(f.Sender))
		args = append(args, addr, "%<"+database.EscapeLike(addr)+">%")
	case f.Sender != "":
		query += ` AND sender ILIKE ? ESCAPE '\'`
		args = append(args, "%"+database.EscapeLike(strings.TrimSpace(f.Sender))+"%")
	}

	switch {
	case f.Exact && f.Recipient != "":
		query += ` AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(recipients::jsonb) r WHERE lower(r) = ? OR lower(r) LIKE ? ESCAPE '\')`
		addr := strings.ToLower(strings.TrimSpace(f.Recipient))
		args = append(args, addr, "%<"+database.EscapeLike(addr)+">%")
	case f.Recipient != "":
		query += ` AND recipients ILIKE ? ESCAPE '\'`
		args = append(args, "%"+database.EscapeLike(strings.TrimSpace(f.Recipient))+"%")
	}

	if f.Template != "" {
		query += ` AND LOWER(template_name) = ?`
		args = append(args, strings.ToLower(f.Template))
	}

	// Containment rather than the jsonb ? operator, which the
	// placeholder rewriter would turn into a parameter. @> over the
	// lowered tags is what the expression index serves, and what makes
	// the match case-insensitive.
	if f.Tag != "" {
		query += ` AND lower(tags)::jsonb @> ?::jsonb`
		args = append(args, database.MustJSON([]string{strings.ToLower(f.Tag)}))
	}

	if f.APIKeyID != "" {
		query += ` AND api_key_id = ?`
		args = append(args, f.APIKeyID)
	}

	// The server that carried the message, not the one a caller pinned:
	// after a failover walk or a group send the two differ.
	if f.SMTPServerID != "" {
		query += ` AND delivered_via = ?`
		args = append(args, f.SMTPServerID)
	}

	if term := strings.TrimSpace(f.Search); term != "" {
		query += ` AND (recipients ILIKE ? ESCAPE '\' OR subject ILIKE ? ESCAPE '\')`
		escaped := database.EscapeLike(term)
		args = append(args, `%"`+escaped+`"%`, "%"+escaped+"%")
	}

	// id in the ORDER BY as well, or the cursor orders by something the
	// query does not - and the tie it exists to break is decided by
	// whatever the plan happens to return.
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, listLimit(f.Limit))

	rows, err := s.ReadQuery(ctx, query, args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*emailmodel.Email
	for rows.Next() {
		e, err := scanEmail(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, e)
	}

	return out, rows.Err()
}

// putColumns is the INSERT list shared by both inserts below. One
// list, so a column added to the tenant insert cannot be left out of
// the system one.
const putColumns = `
            id, project_id, created_by, api_key_id, credential_id, smtp_server_id, smtp_group_id, sender, recipients,
            subject, template_name, html_body, text_body, attachments_json, headers_json,
            list_unsubscribe_url, list_unsubscribe_mailto, list_unsubscribe_post, unsubscribe_list_id,
            status, error_message, attempts, max_attempts, next_attempt_at, claimed_at,
            created_at, scheduled_at, sent_at, tracked, signing, tags, metadata, system,
            campaign_id`

const putValues = `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// putSQL inserts the row and counts the send into email_volume, IN
// THE SAME STATEMENT. Not a second Exec: two statements without a
// transaction lose the count if the process dies between them, and
// the count is what a plan limit reads. A data-modifying CTE makes
// the pair atomic for free.
const putSQL = `
        WITH mail AS (
        INSERT INTO emails (` + putColumns + `
        ) VALUES ` + putValues + `
        RETURNING project_id, created_at
        )
        INSERT INTO email_volume (project_id, minute, accepted)
        SELECT project_id, date_trunc('minute', created_at), 1 FROM mail
        ON CONFLICT (project_id, minute) DO UPDATE
            SET accepted = email_volume.accepted + 1
    `

// putSystemSQL inserts a platform row without the volume count: the
// message is not the project's and must not spend its quota.
const putSystemSQL = `
        INSERT INTO emails (` + putColumns + `
        ) VALUES ` + putValues

// Put inserts the email row (no upsert - rows are created once by
// the service, then mutated through the queue methods). A system row
// is platform mail and is not counted in email_volume.
func (s *Store) Put(ctx context.Context, e *emailmodel.Email) error {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}

	query := putSQL
	if e.System {
		query = putSystemSQL
	}

	_, err := s.Exec(ctx, query, putArgs(e)...)

	return err
}

// putArgs is the argument list for putValues, in putColumns order.
func putArgs(e *emailmodel.Email) []any {
	return []any{
		e.ID, e.ProjectID, e.CreatedBy, database.NullStr(e.APIKeyID),
		database.NullStr(e.CredentialID), database.NullStr(e.SMTPServerID), database.NullStr(e.SMTPGroupID), e.Sender,
		database.MustJSON(e.Recipients), e.Subject, e.TemplateName, e.HTMLBody, e.TextBody,
		database.MustJSON(e.Attachments), database.MustJSON(e.Headers),
		e.ListUnsubscribeURL, e.ListUnsubscribeMailto, e.ListUnsubscribePost,
		database.NullStr(e.UnsubscribeListID),
		e.Status, e.ErrorMessage, e.Attempts, e.MaxAttempts,
		database.NullTime(e.NextAttemptAt), database.NullTime(e.ClaimedAt),
		e.CreatedAt, database.NullTime(e.ScheduledAt), database.NullTime(e.SentAt),
		e.Tracked, e.Signing, database.MustJSON(emptyTags(e.Tags)), database.MustJSON(emptyMetadata(e.Metadata)),
		e.System, database.NullStr(e.CampaignID),
	}
}

// Windows PutWithin can refuse in.
const (
	refusedHour = "hour"
	refusedDay  = "day"
)

// PutWithin inserts the row only while the project's volume windows
// have room, counting and inserting under one transaction-scoped lock
// keyed on the project.
//
// The lock is per project, and only a bounded plan's sends take it, so
// an unlimited project and every other project pay nothing. Under READ
// COMMITTED each statement after the lock sees every send committed by
// the previous holder, so N sends racing at limit-1 admit exactly one.
func (s *Store) PutWithin(ctx context.Context, e *emailmodel.Email, hourly, daily int) (string, error) {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}

	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}

	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		s.Q(`SELECT pg_advisory_xact_lock(hashtext('email_volume'), hashtext(?::text))`), e.ProjectID); err != nil {
		return "", err
	}

	for _, w := range []struct {
		limit  int
		since  time.Duration
		window string
	}{
		{hourly, time.Hour, refusedHour},
		{daily, 24 * time.Hour, refusedDay},
	} {
		if w.limit <= 0 {
			continue
		}

		var n int
		if err := tx.QueryRowContext(ctx, s.Q(`
            SELECT COALESCE(SUM(accepted), 0) FROM email_volume
            WHERE project_id = ? AND minute >= date_trunc('minute', ?::timestamptz)`),
			e.ProjectID, e.CreatedAt.Add(-w.since)).Scan(&n); err != nil {
			return "", err
		}

		if n >= w.limit {
			return w.window, nil
		}
	}

	if _, err := tx.ExecContext(ctx, s.Q(putSQL), putArgs(e)...); err != nil {
		return "", err
	}

	return "", tx.Commit()
}

// emptyTags and emptyMetadata keep a nil slice or map from being
// stored as the JSON null, which the column default and the tag
// index both read as a shape they do not expect.
func emptyTags(in []string) []string {
	if in == nil {
		return []string{}
	}

	return in
}

func emptyMetadata(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}

	return in
}

// Reset returns a failed row to the queue for a manual retry:
// attempts start over, the row is due immediately and goes to
// recipients, which the caller has already filtered.
func (s *Store) Reset(ctx context.Context, projID, id string, recipients []string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE emails
        SET status = ?, error_message = '', attempts = 0, next_attempt_at = ?, claimed_at = NULL,
            recipients = ?
        WHERE project_id = ? AND id = ? AND status = ?
    `, emailmodel.StatusQueued, time.Now().UTC(), database.MustJSON(recipients), projID, id, emailmodel.StatusFailed)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// ResetCampaign is Reset for campaign mail, moving the campaign message
// back to queued in the same statement. Left at failed, the message
// would let its campaign be deleted while the mail is on its way out
// with an unsubscribe link naming it. The campaign row is held against a
// delete for the same reason. No message, no reset.
func (s *Store) ResetCampaign(ctx context.Context, projID, id string, recipients []string) (bool, error) {
	res, err := s.Exec(ctx, `
        WITH cam AS (
            SELECT c.id FROM campaigns c
            JOIN campaign_messages m ON m.campaign_id = c.id
            WHERE c.project_id = ? AND m.email_id = ?
            FOR KEY SHARE OF c
        ),
        msg AS (
            UPDATE campaign_messages SET status = 'queued', error_message = ''
            WHERE email_id = ? AND status IN ('failed', 'queued')
              AND campaign_id IN (SELECT id FROM cam)
              AND EXISTS (SELECT 1 FROM emails e WHERE e.project_id = ? AND e.id = ? AND e.status = 'failed')
            RETURNING email_id
        )
        UPDATE emails
        SET status = 'queued', error_message = '', attempts = 0, next_attempt_at = ?, claimed_at = NULL,
            recipients = ?
        WHERE project_id = ? AND id = ? AND status = 'failed'
          AND id IN (SELECT email_id FROM msg)
    `, projID, id, id, projID, id, time.Now().UTC(), database.MustJSON(recipients), projID, id)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// Cancel moves a row that no worker has claimed to cancelled. The
// status list is the complement of what the claim takes, written as
// the same literals, so a row is either claimed or cancelled and
// never both: the claim re-checks its qualifier after locking, and so
// does this UPDATE.
func (s *Store) Cancel(ctx context.Context, projID, id string, createdAt time.Time) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE emails
        SET status = ?, next_attempt_at = NULL, claimed_at = NULL
        WHERE project_id = ? AND id = ? AND created_at = ?
          AND status IN ('pending', 'queued', 'scheduled')
    `, emailmodel.StatusCancelled, projID, id, createdAt)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// CountByStatus powers the dashboard-style summary.
func (s *Store) CountByStatus(ctx context.Context, projID string, from, to *time.Time) (map[string]int, error) {
	query := `SELECT status, COUNT(*) FROM emails WHERE project_id = ? AND NOT system`
	args := []any{projID}
	if from != nil {
		query += ` AND created_at >= ?`
		args = append(args, from.UTC())
	}

	if to != nil {
		query += ` AND created_at < ?`
		args = append(args, to.UTC())
	}

	query += ` GROUP BY status`
	rows, err := s.ReadQuery(ctx, query, args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}

		out[status] = n
	}

	return out, rows.Err()
}

// ----------------------------------------------------------------------------
// Queue source
// ----------------------------------------------------------------------------
// Not project-scoped: the worker drains every tenant.

// ClaimDue takes up to limit due messages for this node in one
// statement, leaving them locked to it. perProject caps how many rows
// one project may hold in processing across the installation, 0 means
// no cap. Never on a read replica.
func (s *Store) ClaimDue(ctx context.Context, now time.Time, limit, perProject int) ([]*emailmodel.Email, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if perProject > 0 {
		rows, err = s.Query(ctx, claimDueCappedSQL,
			now, now, perProject, emailmodel.StatusProcessing, now, now, limit)
	} else {
		rows, err = s.Query(ctx, claimDueSQL,
			emailmodel.StatusProcessing, now, now, limit)
	}

	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	var claimed []*emailmodel.Email
	for rows.Next() {
		e, err := scanEmail(rows)
		if err != nil {
			return nil, err
		}

		claimed = append(claimed, e)
	}

	// Rows are already claimed at this point, so a scan or iteration
	// error must not be swallowed: returning them as unclaimed would
	// leave the batch stranded in processing until RecoverStuck.
	return claimed, rows.Err()
}

// Requeue returns a transiently-failed row to the queue.
//
// created_at is in the predicate because the table is partitioned by
// it: without it Postgres has to visit every live partition to find
// one row. The worker holds the row it claimed, so it costs nothing
// to say which week the row is in.
//
// claimedAt is the fence: the recovery sweep may take a row back
// mid-attempt, so the outcome is written only while the row is still
// processing under the claim that produced it, and the caller learns
// whether it was.
func (s *Store) Requeue(ctx context.Context, id string, createdAt time.Time, claimedAt *time.Time, next time.Time, errMsg string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE emails
        SET status = ?, next_attempt_at = ?, error_message = ?, claimed_at = NULL
        WHERE id = ? AND created_at = ? AND status = ? AND claimed_at = ?
    `, emailmodel.StatusQueued, next, errMsg, id, createdAt, emailmodel.StatusProcessing, database.NullTime(claimedAt))
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// RequeueHanded returns a row that was handed to a relay node and
// never reported on, fenced on the hand-off: a claim newer than
// handedAt is another node's and is left alone.
func (s *Store) RequeueHanded(ctx context.Context, id string, createdAt, handedAt time.Time, next time.Time, errMsg string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE emails
        SET status = ?, next_attempt_at = ?, error_message = ?, claimed_at = NULL
        WHERE id = ? AND created_at = ? AND status = ? AND claimed_at <= ?
    `, emailmodel.StatusQueued, next, errMsg, id, createdAt, emailmodel.StatusProcessing, handedAt)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// Finalize writes the terminal state. See Requeue for why created_at
// and claimedAt are in the predicate.
//
// A system row loses its body here, in the statement that settles its
// status: platform mail carries reset and invitation links, and once
// the message is sent or given up on nothing reads them back.
//
// delivered_via is written with COALESCE-style care: an empty value
// leaves whatever is there rather than clearing it. A message that
// succeeded and was then finalized again - a retry path, a recovery
// sweep - must not lose the record of which server carried it.
func (s *Store) Finalize(ctx context.Context, id string, createdAt time.Time, claimedAt *time.Time, status, errMsg, deliveredVia string, sentAt *time.Time) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE emails
        SET status = ?, error_message = ?, sent_at = ?,
            delivered_via = CASE WHEN ? = '' THEN delivered_via ELSE ? END,
            html_body = CASE WHEN system THEN '' ELSE html_body END,
            text_body = CASE WHEN system THEN '' ELSE text_body END,
            claimed_at = NULL, next_attempt_at = NULL
        WHERE id = ? AND created_at = ? AND status = ? AND claimed_at = ?
    `, status, errMsg, database.NullTime(sentAt), deliveredVia, deliveredVia, id, createdAt,
		emailmodel.StatusProcessing, database.NullTime(claimedAt))
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// RecoverStuck returns messages abandoned mid-flight - a node that
// died holding a claim - to the queue.
func (s *Store) RecoverStuck(ctx context.Context, olderThan time.Time) (int, error) {
	now := time.Now().UTC()
	res, err := s.Exec(ctx, recoverStuckSQL,
		emailmodel.StatusQueued, now, olderThan, now)
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()

	return int(n), err
}

func scanEmail(r interface{ Scan(...any) error }) (*emailmodel.Email, error) {
	var e emailmodel.Email
	var recipients, attachments, headers, tags, metadata string
	var nextAt, claimedAt, scheduledAt, sentAt sql.NullTime
	var openedAt, clickedAt sql.NullTime
	if err := r.Scan(&e.ID, &e.ProjectID, &e.CreatedBy, database.Str(&e.APIKeyID),
		database.Str(&e.CredentialID), database.Str(&e.SMTPServerID), database.Str(&e.SMTPGroupID),
		&e.Sender, &recipients, &e.Subject, &e.TemplateName, &e.HTMLBody, &e.TextBody,
		&attachments, &headers,
		&e.ListUnsubscribeURL, &e.ListUnsubscribeMailto, &e.ListUnsubscribePost,
		database.Str(&e.UnsubscribeListID),
		&e.Status, &e.ErrorMessage, &e.Attempts, &e.MaxAttempts,
		&nextAt, &claimedAt, &e.CreatedAt, &scheduledAt, &sentAt,
		&e.Tracked, &openedAt, &clickedAt, &e.OpenCount, &e.ClickCount,
		&e.DeliveredVia, &e.Signing, &tags, &metadata, &e.System, database.Str(&e.CampaignID)); err != nil {
		return nil, err
	}

	database.MustUnmarshalJSON(recipients, &e.Recipients)
	database.MustUnmarshalJSON(attachments, &e.Attachments)
	database.MustUnmarshalJSON(headers, &e.Headers)
	database.MustUnmarshalJSON(tags, &e.Tags)
	database.MustUnmarshalJSON(metadata, &e.Metadata)
	if len(e.Tags) == 0 {
		e.Tags = nil
	}

	if len(e.Metadata) == 0 {
		e.Metadata = nil
	}

	if nextAt.Valid {
		e.NextAttemptAt = new(nextAt.Time)
	}

	if claimedAt.Valid {
		e.ClaimedAt = new(claimedAt.Time)
	}

	if openedAt.Valid {
		e.OpenedAt = new(openedAt.Time)
	}

	if clickedAt.Valid {
		e.ClickedAt = new(clickedAt.Time)
	}

	if scheduledAt.Valid {
		e.ScheduledAt = new(scheduledAt.Time)
	}

	if sentAt.Valid {
		e.SentAt = new(sentAt.Time)
	}

	return &e, nil
}

// AcceptedSince sums the per-minute counter over a window.
//
// What the plan limits read: a range over at most 1440 tiny rows,
// where COUNT(*) over the emails table grows with the project's own
// volume.
//
// Truncated to the minute, so the answer can include up to a minute
// more than an exact "since" would - see the migration for why the
// buckets are minutes.
func (s *Store) AcceptedSince(ctx context.Context, projID string, since time.Time) (int, error) {
	var n int
	err := s.QueryRow(ctx, `
        SELECT COALESCE(SUM(accepted), 0) FROM email_volume
        WHERE project_id = ? AND minute >= date_trunc('minute', ?::timestamptz)`,
		projID, since.UTC()).Scan(&n)

	return n, err
}

// KeyReservationTTL is how long a key stays reserved without a message.
// A send takes seconds, so a reservation this old belongs to a request
// that stopped before it could complete or release the key, and the
// next request carrying the key takes it over.
const KeyReservationTTL = 5 * time.Minute

// ReserveKey claims key for the request about to send. The insert
// carries nothing produced yet, so a duplicate arriving while the first
// request runs sees a pending holder and is told to wait rather than
// handed a message that does not exist yet. A reservation older than
// KeyReservationTTL that never produced anything is taken over. sandbox
// separates a capture's key from a real send's.
func (s *Store) ReserveKey(ctx context.Context, projID, key string, sandbox bool) (emailmodel.KeyHolder, bool, error) {
	// Twice at most: a row released between the insert and the read
	// means the earlier request failed, and the key is free again.
	for range 2 {
		now := time.Now().UTC()
		res, err := s.Exec(ctx, `
            INSERT INTO email_idempotency (project_id, key, sandbox, email_id, created_at)
            VALUES (?, ?, ?, NULL, ?)
            ON CONFLICT (project_id, key, sandbox) DO UPDATE SET created_at = excluded.created_at
            WHERE email_idempotency.email_id IS NULL
              AND email_idempotency.sandbox_email_id IS NULL
              AND email_idempotency.created_at < ?`,
			projID, key, sandbox, now, now.Add(-KeyReservationTTL))
		if err != nil {
			return emailmodel.KeyHolder{}, false, err
		}

		if n, err := res.RowsAffected(); err != nil {
			return emailmodel.KeyHolder{}, false, err
		} else if n > 0 {
			return emailmodel.KeyHolder{}, true, nil
		}

		var held emailmodel.KeyHolder
		err = s.QueryRow(ctx, `
            SELECT email_id, sandbox_email_id FROM email_idempotency
            WHERE project_id = ? AND key = ? AND sandbox = ?`,
			projID, key, sandbox).Scan(database.Str(&held.EmailID), database.Str(&held.SandboxEmailID))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}

		return held, false, err
	}

	return emailmodel.KeyHolder{}, false, nil
}

// CompleteKey records the message a reserved key produced.
func (s *Store) CompleteKey(ctx context.Context, projID, key, emailID string) error {
	_, err := s.Exec(ctx, `UPDATE email_idempotency SET email_id = ? WHERE project_id = ? AND key = ? AND NOT sandbox`,
		emailID, projID, key)

	return err
}

// CompleteSandboxKey records the sandbox capture a reserved key produced.
func (s *Store) CompleteSandboxKey(ctx context.Context, projID, key, sandboxEmailID string) error {
	_, err := s.Exec(ctx, `UPDATE email_idempotency SET sandbox_email_id = ? WHERE project_id = ? AND key = ? AND sandbox`,
		sandboxEmailID, projID, key)

	return err
}

// ReleaseKey gives a key back after the send it was reserved for
// failed, so the retry that follows is not told it is a duplicate.
func (s *Store) ReleaseKey(ctx context.Context, projID, key string, sandbox bool) error {
	_, err := s.Exec(ctx, `
        DELETE FROM email_idempotency
        WHERE project_id = ? AND key = ? AND sandbox = ? AND email_id IS NULL AND sandbox_email_id IS NULL`,
		projID, key, sandbox)

	return err
}

// PruneKeysBefore drops keys older than the retry window.
func (s *Store) PruneKeysBefore(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `DELETE FROM email_idempotency WHERE created_at < ?`, before.UTC())
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// PruneVolumeBefore drops counter rows the windows can no longer read.
//
// The longest window is 24 hours, so anything older than two days is
// dead weight - and this table gets a row per project per active minute,
// which is 1440 a day for a project that never sleeps.
func (s *Store) PruneVolumeBefore(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `DELETE FROM email_volume WHERE minute < ?`, before.UTC())
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// CountAllByStatus counts email rows by status across every
// project, for the metrics scrape gauge.
func (s *Store) CountAllByStatus(ctx context.Context) (map[string]int, error) {
	rows, err := s.ReadQuery(ctx, `SELECT status, COUNT(*) FROM emails GROUP BY status`)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}

		out[st] = n
	}

	return out, rows.Err()
}

// ----------------------------------------------------------------------------
// Retention
// ----------------------------------------------------------------------------
//
// The retention sweep runs unscoped: it is a platform maintenance
// job, not a tenant operation. Every statement is a delete or update
// by age, so two nodes running it at once converge rather than
// conflict.

// StorageKeysOlderThan collects the blob keys referenced by emails
// created before the cutoff, so the caller can drop the objects
// before the rows that point at them. Rows with inline attachments
// contribute nothing.
func (s *Store) StorageKeysOlderThan(ctx context.Context, before time.Time) ([]string, error) {
	// The in-flight exemption has to match ClearAttachmentsOlderThan
	// and PurgeOlderThan exactly. Collecting a wider set than the
	// statement that clears the rows means deleting blobs still
	// referenced by a live row - a message scheduled past the
	// attachment window would keep its storage_key while its object
	// is dropped, and the send fails on a file that is not there.
	rows, err := s.Query(ctx, `
        SELECT attachments_json FROM emails
        WHERE created_at < ? AND status NOT IN (?, ?, ?)
          AND attachments_json <> '[]' AND attachments_json <> ''`,
		before, emailmodel.StatusQueued, emailmodel.StatusScheduled, emailmodel.StatusProcessing)
	if err != nil {
		return nil, err
	}

	return storageKeys(rows)
}

// storageKeys reads offloaded blob keys out of a cursor over
// attachments_json. Shared by the four key queries because the loop is
// the same and the WHERE clauses are not - and because a fifth copy is
// how one of them ends up scanning a column the others do not.
func storageKeys(rows *sql.Rows) ([]string, error) {
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}

		var atts []emailmodel.Attachment
		database.MustUnmarshalJSON(raw, &atts)
		for _, a := range atts {
			if ownsKey(a.StorageKey) {
				keys = append(keys, a.StorageKey)
			}
		}
	}

	return keys, rows.Err()
}

// ownsKey reports whether a message's storage key is the message's own
// object. A template attachment key may sit on a row written when
// messages shared the template's object, and purging that message must
// not take the template's file.
func ownsKey(key string) bool {
	return key != "" && !strings.HasPrefix(key, templateKeyPrefix)
}

// templateKeyPrefix starts every template attachment object key.
const templateKeyPrefix = "templates/"

// ReferencesTemplateAttachment reports whether any message of the
// project created before the bound still references the template
// attachment, whatever its status - a sent message's download reads it
// too. The bound prunes partitions: a reference is written when the
// message is accepted, never later.
func (s *Store) ReferencesTemplateAttachment(ctx context.Context, projID, attachmentID string, createdBefore time.Time) (bool, error) {
	needle := `%"template_attachment_id":"` + database.EscapeLike(attachmentID) + `"%`
	var found bool
	err := s.QueryRow(ctx, `
        SELECT EXISTS (
            SELECT 1 FROM emails
            WHERE project_id = ? AND created_at < ? AND attachments_json LIKE ?
        )`, projID, createdBefore, needle).Scan(&found)

	return found, err
}

// StorageKeysForProject collects every offloaded blob key the project
// owns, in-flight rows included.
//
// For project DELETION, where the email rows go by cascade rather than
// by a statement of ours - so there is no in-flight exemption to
// mirror. Nothing is left behind to send.
func (s *Store) StorageKeysForProject(ctx context.Context, projID string) ([]string, error) {
	rows, err := s.Query(ctx, `
        SELECT attachments_json FROM emails
        WHERE project_id = ?
          AND attachments_json <> '[]' AND attachments_json <> ''`, projID)
	if err != nil {
		return nil, err
	}

	return storageKeys(rows)
}

// StorageKeysForProjectOlderThan collects the keys PurgeProjectOlderThan
// is about to make unreachable.
//
// The WHERE clause mirrors that statement exactly, for the reason
// StorageKeysOlderThan gives: a wider set here drops an object a live
// row still points at.
func (s *Store) StorageKeysForProjectOlderThan(ctx context.Context, projID string, before time.Time) ([]string, error) {
	rows, err := s.Query(ctx, `
        SELECT attachments_json FROM emails
        WHERE project_id = ? AND created_at < ? AND status NOT IN (?, ?, ?) AND NOT system
          AND attachments_json <> '[]' AND attachments_json <> ''`,
		projID, before, emailmodel.StatusQueued, emailmodel.StatusScheduled, emailmodel.StatusProcessing)
	if err != nil {
		return nil, err
	}

	return storageKeys(rows)
}

// StorageKeysForAddress collects the keys PurgeForAddress is about to
// make unreachable. Same match, same exemption, same reason - both use
// addressMatchClause so they cannot drift.
func (s *Store) StorageKeysForAddress(ctx context.Context, projID, email string) ([]string, error) {
	rows, err := s.Query(ctx, `
        SELECT attachments_json FROM emails
        WHERE project_id = ? AND status NOT IN (?, ?, ?) AND NOT system
          AND `+addressMatchClause+`
          AND attachments_json <> '[]' AND attachments_json <> ''`,
		addressNeedles(projID, email)...)
	if err != nil {
		return nil, err
	}

	return storageKeys(rows)
}

// PurgeOlderThan deletes email rows created before the cutoff.
// Rows still in flight (queued, scheduled, processing) are left
// alone however old they are - deleting one would strand work the
// queue is about to claim.
func (s *Store) PurgeOlderThan(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `
        DELETE FROM emails
        WHERE created_at < ? AND status NOT IN (?, ?, ?)`,
		before, emailmodel.StatusQueued, emailmodel.StatusScheduled, emailmodel.StatusProcessing)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// ClearBodiesOlderThan blanks rendered content while keeping the
// delivery record. Same in-flight exemption as PurgeOlderThan: the
// worker still needs the body to send.
func (s *Store) ClearBodiesOlderThan(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `
        UPDATE emails SET html_body = '', text_body = ''
        WHERE created_at < ? AND status NOT IN (?, ?, ?)
          AND (html_body <> '' OR text_body <> '')`,
		before, emailmodel.StatusQueued, emailmodel.StatusScheduled, emailmodel.StatusProcessing)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// ClearAttachmentsOlderThan drops attachment metadata and inline
// bytes. Callers delete the blob objects first (see
// StorageKeysOlderThan) - once this runs the keys are unrecoverable.
func (s *Store) ClearAttachmentsOlderThan(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `
        UPDATE emails SET attachments_json = '[]'
        WHERE created_at < ? AND status NOT IN (?, ?, ?)
          AND attachments_json <> '[]' AND attachments_json <> ''`,
		before, emailmodel.StatusQueued, emailmodel.StatusScheduled, emailmodel.StatusProcessing)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// PurgeProjectOlderThan erases delivery records for one project,
// for the erasure surface. Same in-flight exemption as the retention
// sweep: a queued or processing row is work the queue still owns. A
// system row is not the project's, so only retention removes it.
func (s *Store) PurgeProjectOlderThan(ctx context.Context, projID string, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `
        DELETE FROM emails
        WHERE project_id = ? AND created_at < ? AND status NOT IN (?, ?, ?) AND NOT system`,
		projID, before, emailmodel.StatusQueued, emailmodel.StatusScheduled, emailmodel.StatusProcessing)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// addressNeedles is every argument the two address statements take, in
// order: the project, the three exempt statuses, then the four forms
// addressMatchClause matches. Lowercased HERE, because the clause
// compares LOWER(column): a caller that does not fold gets a DELETE
// that matches nothing and reports deleted: 0 - the quiet failure the
// erasure path exists to not have.
func addressNeedles(projID, email string) []any {
	email = strings.ToLower(email)
	esc := database.EscapeLike(email)

	return []any{
		projID, emailmodel.StatusQueued, emailmodel.StatusScheduled, emailmodel.StatusProcessing,
		email, `%<` + esc + `>%`, `%"` + esc + `"%`, `%<` + esc + `>%`,
	}
}

// PurgeForAddress erases records where the address is the sender or
// appears among the recipients. See addressMatchClause for what
// "involves" means and why it is not just an equality.
func (s *Store) PurgeForAddress(ctx context.Context, projID, email string) (int64, error) {
	res, err := s.Exec(ctx, `
        DELETE FROM emails
        WHERE project_id = ? AND status NOT IN (?, ?, ?) AND NOT system
          AND `+addressMatchClause, addressNeedles(projID, email)...)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// ----------------------------------------------------------------------------
// Tracking
// ----------------------------------------------------------------------------

// MarkOpened records an open and reports whether it was the first.
//
// Unique opens are the number people quote. Total opens count a reader
// who reopened the message weeks later. One statement returns both by
// looking at whether opened_at was already set.
//
// The count is returned because the caller needs it to decide whether to
// record another event row. The tracking pixel is unauthenticated and
// its URL sits in the recipient's mailbox forever, so it can be replayed
// without limit - the counter costs nothing to increment repeatedly, the
// events table does. See trackedEventsPerEmail.
//
// createdAt is in the predicate for the same reason Requeue and Finalize
// take it. The table is range partitioned by that column, so without it
// Postgres opens an Update node on every live partition - roughly 792us
// per update against 75us at a hundred partitions, on the hottest
// unauthenticated path we have. The tracking handler has already read
// the row, so this is that row's created_at rather than a guess.
func (s *Store) MarkOpened(ctx context.Context, id string, createdAt, at time.Time) (bool, int64, error) {
	var (
		first bool
		count int64
	)
	err := s.QueryRow(ctx, `
        UPDATE emails
        SET opened_at  = COALESCE(opened_at, ?),
            open_count = open_count + 1
        WHERE id = ? AND created_at = ?
        RETURNING opened_at = ?, open_count
    `, at, id, createdAt, at).Scan(&first, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}

	return first, count, err
}

// MarkClicked records a click against the email. A click implies the
// message was opened - some clients fetch no images at all, so the
// pixel may never have fired - which is why opened_at is filled here
// too rather than left empty on a message somebody demonstrably read.
// The click count comes back for the same reason MarkOpened's does: the
// caller uses it to stop recording event rows for a URL being replayed.
// createdAt is in the predicate for the partition reason too.
func (s *Store) MarkClicked(ctx context.Context, id string, createdAt, at time.Time) (int64, error) {
	var count int64
	err := s.QueryRow(ctx, `
        UPDATE emails
        SET clicked_at  = COALESCE(clicked_at, ?),
            opened_at   = COALESCE(opened_at, ?),
            click_count = click_count + 1
        WHERE id = ? AND created_at = ?
        RETURNING click_count
    `, at, at, id, createdAt).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}

	return count, err
}
