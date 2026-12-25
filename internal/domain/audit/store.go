// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package audit persists and serves the audit trails.
package audit

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database"
	amodel "github.com/yousysadmin/mailyard/internal/models/audit"
)

// Store persists the operational and security trails. Project scoped:
// a method taking projID answers nothing for a row another project
// owns.
type Store struct {
	database.Base
}

// NewStore takes optional read replicas, used by the project and security trails
// (database.replica_reads.audit_log). Already eventually consistent -
// audit writes go through an async queue.
//
// Whether they arrive at all is the operator's call - see env.ReplicaReadsConfig.
func NewStore(db *sql.DB, replicas ...*sql.DB) *Store {
	return &Store{Base: database.NewBase(db, replicas...)}
}

const eventSelect = `
SELECT id, category, type, project_id,
       COALESCE((SELECT p.name FROM projects p WHERE p.id = audit_events.project_id), ''),
       actor_id, actor_email,
       client_ip, user_agent, method, path, status, detail, created_at
FROM audit_events`

// Put inserts the audit event, or updates the row when its id already
// exists.
func (s *Store) Put(ctx context.Context, e *amodel.Event) error {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}

	_, err := s.Exec(ctx, `
        INSERT INTO audit_events (
            id, category, type, project_id, actor_id, actor_email,
            client_ip, user_agent, method, path, status, detail, created_at
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    `, e.ID, e.Category, e.Type, database.NullStr(e.ProjectID), database.NullStr(e.ActorID), e.ActorEmail,
		e.ClientIP, e.UserAgent, e.Method, e.Path, e.Status, e.Detail, e.CreatedAt)

	return err
}

// ListProject returns operational events for one project, newest
// first. Scoped by projID like every other tenant read.
func (s *Store) ListProject(ctx context.Context, projID string, f store.AuditFilter) ([]*amodel.Event, error) {
	var sb strings.Builder
	sb.WriteString(eventSelect)
	sb.WriteString(` WHERE category = ? AND project_id = ?`)
	args := narrow(&sb, []any{amodel.CategoryProject, projID}, f, true)
	rows, err := s.ReadQuery(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}

	return scanEvents(rows)
}

// narrow appends f's conditions and the page to sb and their values
// to args. withActor is false on one account's own trail, where
// naming an actor would either repeat the scope or escape it.
func narrow(sb *strings.Builder, args []any, f store.AuditFilter, withActor bool) []any {
	// Types are stored lower-case, so lowering the value keeps the
	// filter case-insensitive and still on the type index.
	if f.Type != "" {
		sb.WriteString(` AND type = ?`)
		args = append(args, strings.ToLower(f.Type))
	}

	// An actor is named by id or by address. The id column is a uuid,
	// which an address would fail against rather than miss, so the
	// shape of the value picks the column.
	if withActor && f.Actor != "" {
		if ids.Valid(f.Actor) {
			sb.WriteString(` AND actor_id = ?`)
			args = append(args, f.Actor)
		} else {
			sb.WriteString(` AND LOWER(actor_email) = ?`)
			args = append(args, strings.ToLower(f.Actor))
		}
	}

	if f.From != nil {
		sb.WriteString(` AND created_at >= ?`)
		args = append(args, f.From.UTC())
	}

	if f.To != nil {
		sb.WriteString(` AND created_at < ?`)
		args = append(args, f.To.UTC())
	}

	sb.WriteString(` ORDER BY created_at DESC LIMIT ? OFFSET ?`)

	return append(args, f.Limit, f.Offset)
}

// GetProject returns one project event by id. Scoped on the
// project AND the category, so a security event's id resolves to
// nothing here even for an admin of some project.
func (s *Store) GetProject(ctx context.Context, projID, id string) (*amodel.Event, error) {
	rows, err := s.Query(ctx, eventSelect+`
        WHERE category = ? AND project_id = ? AND id = ?`,
		amodel.CategoryProject, projID, id)
	if err != nil {
		return nil, err
	}

	events, err := scanEvents(rows)
	if err != nil || len(events) == 0 {
		return nil, err
	}

	return events[0], nil
}

// ExportProject is ListProject over a time window and without paging,
// for an operator taking the trail out of here. The flag reports that
// the rows ended at exportBytes rather than at the window or the limit.
//
// Newest first, like the list and for the same reason - if the cap in
// the handler cuts the result, the half kept is the half somebody is
// looking at. The upper bound is EXCLUSIVE so a caller can ask for one
// day as [day, next day) without expressing the last microsecond of it.
func (s *Store) ExportProject(ctx context.Context, projID string, from, to time.Time, limit int) ([]*amodel.Event, bool, error) {
	rows, err := s.ReadQuery(ctx, eventSelect+`
        WHERE category = ? AND project_id = ?
          AND created_at >= ? AND created_at < ?
        ORDER BY created_at DESC LIMIT ?`,
		amodel.CategoryProject, projID, from, to, limit)
	if err != nil {
		return nil, false, err
	}

	return scanEventsWithin(rows, exportBytes)
}

// ExportForActor is the same window over one account's security events.
func (s *Store) ExportForActor(ctx context.Context, actorID string, from, to time.Time, limit int) ([]*amodel.Event, bool, error) {
	rows, err := s.ReadQuery(ctx, eventSelect+`
        WHERE category = ? AND actor_id = ?
          AND created_at >= ? AND created_at < ?
        ORDER BY created_at DESC LIMIT ?`,
		amodel.CategorySecurity, actorID, from, to, limit)
	if err != nil {
		return nil, false, err
	}

	return scanEventsWithin(rows, exportBytes)
}

// ExportSecurity is the same window over every account, for a platform
// admin. Unscoped by design, like ListSecurity beside it.
func (s *Store) ExportSecurity(ctx context.Context, from, to time.Time, limit int) ([]*amodel.Event, bool, error) {
	rows, err := s.ReadQuery(ctx, eventSelect+`
        WHERE category = ?
          AND created_at >= ? AND created_at < ?
        ORDER BY created_at DESC LIMIT ?`,
		amodel.CategorySecurity, from, to, limit)
	if err != nil {
		return nil, false, err
	}

	return scanEventsWithin(rows, exportBytes)
}

// ListForActor returns security events for one user, newest first.
func (s *Store) ListForActor(ctx context.Context, actorID string, f store.AuditFilter) ([]*amodel.Event, error) {
	var sb strings.Builder
	sb.WriteString(eventSelect)
	sb.WriteString(` WHERE category = ? AND actor_id = ?`)
	args := narrow(&sb, []any{amodel.CategorySecurity, actorID}, f, false)
	rows, err := s.ReadQuery(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}

	return scanEvents(rows)
}

// ListSecurity returns every security event, for platform admins
// investigating sign-in activity across accounts.
func (s *Store) ListSecurity(ctx context.Context, f store.AuditFilter) ([]*amodel.Event, error) {
	var sb strings.Builder
	sb.WriteString(eventSelect)
	sb.WriteString(` WHERE category = ?`)
	args := narrow(&sb, []any{amodel.CategorySecurity}, f, true)
	rows, err := s.ReadQuery(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}

	return scanEvents(rows)
}

// PurgeOlderThan trims the trail. Platform maintenance, unscoped.
func (s *Store) PurgeOlderThan(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.Exec(ctx, `DELETE FROM audit_events WHERE created_at < ?`, before)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// exportBytes is how much recorded text one export carries. A row limit
// alone does not bound the memory: the user agent and the detail are
// written by whoever made the request.
const exportBytes = 16 << 20

func scanEvents(rows *sql.Rows) ([]*amodel.Event, error) {
	events, _, err := scanEventsWithin(rows, math.MaxInt)

	return events, err
}

// scanEventsWithin reads events until their text passes limit bytes, and
// reports whether it stopped there.
func scanEventsWithin(rows *sql.Rows, limit int) ([]*amodel.Event, bool, error) {
	defer func() { _ = rows.Close() }()
	size := 0
	var out []*amodel.Event
	for rows.Next() {
		var e amodel.Event
		if err := rows.Scan(&e.ID, &e.Category, &e.Type, database.Str(&e.ProjectID), &e.ProjectName,
			database.Str(&e.ActorID), &e.ActorEmail, &e.ClientIP, &e.UserAgent, &e.Method, &e.Path,
			&e.Status, &e.Detail, &e.CreatedAt); err != nil {
			return nil, false, err
		}

		size += len(e.Type) + len(e.ProjectName) + len(e.ActorEmail) + len(e.UserAgent) + len(e.Path) + len(e.Detail)
		if size > limit {
			return out, true, nil
		}

		out = append(out, &e)
	}

	return out, false, rows.Err()
}
