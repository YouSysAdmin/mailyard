// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package subscriberlist is the persistence and handler surface for
// campaign audiences: static member lists, dynamic filter-rule
// segments, and per-list unsubscribes. Routes live behind requireAuth
// + requireProject, plus subscribe endpoints on the machine API.
package subscriberlist

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/database"
	submodel "github.com/yousysadmin/mailyard/internal/models/subscriber"
	slmodel "github.com/yousysadmin/mailyard/internal/models/subscriberlist"
)

// Store persists campaign audiences. Project scoped: a method taking
// projID answers nothing for a row another project owns.
type Store struct {
	database.Base
}

// NewStore builds the store on db, wiring the shared query helpers
// through database.Base.
func NewStore(db *sql.DB) *Store {
	return &Store{Base: database.NewBase(db)}
}

const listSelect = `
SELECT id, project_id, name, description, type, filter_rules, created_at, updated_at
FROM subscriber_lists`

// Get returns one subscriber list within projID, or nil when there is
// no such row.
func (s *Store) Get(ctx context.Context, projID, id string) (*slmodel.List, error) {
	row := s.QueryRow(ctx, listSelect+` WHERE project_id = ? AND id = ?`, projID, id)
	l, err := scanList(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return l, err
}

// List returns every subscriber list in projID.
func (s *Store) List(ctx context.Context, projID string) ([]*slmodel.List, error) {
	rows, err := s.Query(ctx, listSelect+` WHERE project_id = ? ORDER BY name ASC`, projID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*slmodel.List
	for rows.Next() {
		l, err := scanList(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, l)
	}

	return out, rows.Err()
}

// ListIDs returns the ids of projID's lists in the order of List, at most
// limit of them.
func (s *Store) ListIDs(ctx context.Context, projID string, limit int) ([]string, error) {
	return s.QueryIDs(ctx, `SELECT id FROM subscriber_lists WHERE project_id = ? ORDER BY name ASC, id ASC LIMIT ?`, projID, limit)
}

// Find returns the lists of projID by name, a window of them when limit
// is positive, with the count of all of them.
func (s *Store) Find(ctx context.Context, projID string, limit, offset int) ([]*slmodel.List, int, error) {
	var total int
	if err := s.QueryRow(ctx, `SELECT COUNT(*) FROM subscriber_lists WHERE project_id = ?`, projID).Scan(&total); err != nil {
		return nil, 0, err
	}

	q := listSelect + ` WHERE project_id = ? ORDER BY name ASC, id ASC`
	args := []any{projID}
	if limit > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, limit, max(offset, 0))
	}

	rows, err := s.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}

	defer func() { _ = rows.Close() }()
	out := []*slmodel.List{}
	for rows.Next() {
		l, err := scanList(rows)
		if err != nil {
			return nil, 0, err
		}

		out = append(out, l)
	}

	return out, total, rows.Err()
}

// Put inserts the subscriber list, or updates the row when its id
// already exists.
func (s *Store) Put(ctx context.Context, l *slmodel.List) error {
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now().UTC()
	}

	_, err := s.Exec(ctx, `
        INSERT INTO subscriber_lists (id, project_id, name, description, type, filter_rules, created_at, updated_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET
            name         = excluded.name,
            description  = excluded.description,
            type         = excluded.type,
            filter_rules = excluded.filter_rules,
            updated_at   = excluded.updated_at
    `, l.ID, l.ProjectID, l.Name, l.Description, l.Type,
		database.MustJSON(l.FilterRules), l.CreatedAt, database.NullTime(l.UpdatedAt))

	return err
}

// Delete removes one subscriber list from projID.
func (s *Store) Delete(ctx context.Context, projID, id string) error {
	_, err := s.Exec(ctx, `DELETE FROM subscriber_lists WHERE project_id = ? AND id = ?`, projID, id)

	return err
}

// AddMember attaches a subscriber to a static list. The list join
// keeps the write project-scoped.
func (s *Store) AddMember(ctx context.Context, projID, listID, subscriberID string) error {
	res, err := s.Exec(ctx, `
        INSERT INTO subscriber_list_members (id, list_id, subscriber_id, created_at)
        SELECT ?, l.id, sub.id, ?
        FROM subscriber_lists l
        JOIN subscribers sub ON sub.project_id = l.project_id
        WHERE l.project_id = ? AND l.id = ? AND sub.id = ?
        ON CONFLICT(list_id, subscriber_id) DO NOTHING
    `, ids.New(), time.Now().UTC(), projID, listID, subscriberID)
	if err != nil {
		return err
	}

	if n, _ := res.RowsAffected(); n == 0 {
		// Either already a member (fine) or the pair failed the
		// project check. Distinguish so cross-tenant writes 404.
		var count int
		err := s.QueryRow(ctx, `
            SELECT COUNT(*) FROM subscriber_list_members m
            JOIN subscriber_lists l ON l.id = m.list_id
            WHERE l.project_id = ? AND m.list_id = ? AND m.subscriber_id = ?
        `, projID, listID, subscriberID).Scan(&count)
		if err != nil {
			return err
		}

		if count == 0 {
			return sql.ErrNoRows
		}
	}

	return nil
}

// RemoveMember drops a subscriber from a static list. Not an opt-out -
// see Unsubscribe, which records that the person asked.
func (s *Store) RemoveMember(ctx context.Context, projID, listID, subscriberID string) (bool, error) {
	res, err := s.Exec(ctx, `
        DELETE FROM subscriber_list_members
        WHERE list_id = ? AND subscriber_id = ?
          AND EXISTS (SELECT 1 FROM subscriber_lists l WHERE l.id = ? AND l.project_id = ?)
    `, listID, subscriberID, listID, projID)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// ListMembers pages the static membership with subscriber rows.
func (s *Store) ListMembers(ctx context.Context, projID, listID string, limit, offset int) ([]*slmodel.Member, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	rows, err := s.Query(ctx, memberSelect+`
        FROM subscriber_list_members m
        JOIN subscribers sub ON sub.id = m.subscriber_id
        JOIN subscriber_lists l ON l.id = m.list_id
        LEFT JOIN subscriber_list_unsubscribes u ON u.list_id = m.list_id AND u.subscriber_id = sub.id
        WHERE l.project_id = ? AND m.list_id = ?
        ORDER BY m.created_at ASC, m.subscriber_id ASC
        LIMIT ? OFFSET ?
    `, projID, listID, limit, max(offset, 0))
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	return collectMembers(rows)
}

// memberSelect is the subscriber's columns plus the per-list opt-out,
// which every member-shaped query reads through the same LEFT JOIN
// alias u. The FROM clause is the caller's.
const memberSelect = `
        SELECT sub.id, sub.project_id, sub.email, sub.name, sub.status, sub.custom_fields,
               sub.timezone, sub.language, sub.subscribed_at, sub.unsubscribed_at,
               sub.created_at, sub.updated_at, u.unsubscribed_at, u.reason`

// ListOptedOut returns everyone who opted out of the list, newest
// opt-out first. Member or not: a dynamic list has opt-outs and no
// member rows, and this is the only way to see them.
func (s *Store) ListOptedOut(ctx context.Context, projID, listID string, limit, offset int) ([]*slmodel.Member, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	rows, err := s.Query(ctx, memberSelect+`
        FROM subscriber_list_unsubscribes u
        JOIN subscribers sub ON sub.id = u.subscriber_id
        JOIN subscriber_lists l ON l.id = u.list_id
        WHERE l.project_id = ? AND u.list_id = ?
        ORDER BY u.unsubscribed_at DESC, sub.id DESC
        LIMIT ? OFFSET ?
    `, projID, listID, limit, max(offset, 0))
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	return collectMembers(rows)
}

// CountOptedOut returns how many subscribers opted out of the list.
func (s *Store) CountOptedOut(ctx context.Context, projID, listID string) (int, error) {
	var n int
	err := s.QueryRow(ctx, `
        SELECT COUNT(*) FROM subscriber_list_unsubscribes u
        JOIN subscriber_lists l ON l.id = u.list_id
        WHERE l.project_id = ? AND u.list_id = ?
    `, projID, listID).Scan(&n)

	return n, err
}

// CountMembers returns how many members there are.
func (s *Store) CountMembers(ctx context.Context, projID, listID string) (int, error) {
	var n int
	err := s.QueryRow(ctx, `
        SELECT COUNT(*) FROM subscriber_list_members m
        JOIN subscriber_lists l ON l.id = m.list_id
        WHERE l.project_id = ? AND m.list_id = ?
    `, projID, listID).Scan(&n)

	return n, err
}

// ListsOf returns every list within projID the subscriber is a member
// of or has opted out of, by name. The opt-out side is what makes a
// dynamic list appear: a segment has no member rows, so without it an
// opt-out from a segment campaign was recorded and reachable nowhere.
func (s *Store) ListsOf(ctx context.Context, projID, subscriberID string) ([]*slmodel.Membership, error) {
	rows, err := s.Query(ctx, `
        SELECT l.id, l.project_id, l.name, l.description, l.type, l.filter_rules, l.created_at, l.updated_at,
               m.subscriber_id IS NOT NULL, u.unsubscribed_at
        FROM subscriber_lists l
        LEFT JOIN subscriber_list_members m ON m.list_id = l.id AND m.subscriber_id = ?
        LEFT JOIN subscriber_list_unsubscribes u ON u.list_id = l.id AND u.subscriber_id = ?
        WHERE l.project_id = ? AND (m.subscriber_id IS NOT NULL OR u.subscriber_id IS NOT NULL)
        ORDER BY l.name ASC
    `, subscriberID, subscriberID, projID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*slmodel.Membership
	for rows.Next() {
		var l slmodel.List
		var rules string
		var updated, optedOut sql.NullTime
		var member bool
		if err := rows.Scan(&l.ID, &l.ProjectID, &l.Name, &l.Description, &l.Type,
			&rules, &l.CreatedAt, &updated, &member, &optedOut); err != nil {
			return nil, err
		}

		database.MustUnmarshalJSON(rules, &l.FilterRules)
		if l.FilterRules == nil {
			l.FilterRules = []slmodel.FilterRule{}
		}

		if updated.Valid {
			l.UpdatedAt = new(updated.Time)
		}

		ms := &slmodel.Membership{List: l, Member: member}
		if optedOut.Valid {
			ms.OptedOutAt = new(optedOut.Time)
		}

		out = append(out, ms)
	}

	return out, rows.Err()
}

// Unsubscribe records a per-list opt-out (the subscriber's global
// status is untouched). sql.ErrNoRows when the list or the subscriber
// is not in projID, a deleted subscriber included.
func (s *Store) Unsubscribe(ctx context.Context, projID, listID, subscriberID, reason string) error {
	res, err := s.Exec(ctx, `
        INSERT INTO subscriber_list_unsubscribes (id, list_id, subscriber_id, reason, unsubscribed_at)
        SELECT ?, l.id, sub.id, ?, ?
        FROM subscriber_lists l
        JOIN subscribers sub ON sub.project_id = l.project_id AND sub.id = ?
        WHERE l.project_id = ? AND l.id = ?
        ON CONFLICT(list_id, subscriber_id) DO UPDATE SET reason = excluded.reason
    `, ids.New(), reason, time.Now().UTC(), subscriberID, projID, listID)
	if err != nil {
		return err
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}

	return nil
}

// Resubscribe lifts a per-list opt-out.
func (s *Store) Resubscribe(ctx context.Context, projID, listID, subscriberID string) error {
	_, err := s.Exec(ctx, `
        DELETE FROM subscriber_list_unsubscribes
        WHERE list_id = ? AND subscriber_id = ?
          AND EXISTS (SELECT 1 FROM subscriber_lists l WHERE l.id = ? AND l.project_id = ?)
    `, listID, subscriberID, listID, projID)

	return err
}

// UnsubscribedIDs returns the set of subscriber ids opted out of this
// list - consulted by the campaign fan-out.
func (s *Store) UnsubscribedIDs(ctx context.Context, projID, listID string) (map[string]struct{}, error) {
	rows, err := s.Query(ctx, `
        SELECT u.subscriber_id FROM subscriber_list_unsubscribes u
        JOIN subscriber_lists l ON l.id = u.list_id
        WHERE l.project_id = ? AND u.list_id = ?
    `, projID, listID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	out := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}

		out[id] = struct{}{}
	}

	return out, rows.Err()
}

// IsOptedOut reports whether the subscriber opted out of the list.
func (s *Store) IsOptedOut(ctx context.Context, projID, listID, subscriberID string) (bool, error) {
	var found bool
	err := s.QueryRow(ctx, `
        SELECT EXISTS (
            SELECT 1 FROM subscriber_list_unsubscribes u
            JOIN subscriber_lists l ON l.id = u.list_id
            WHERE l.project_id = ? AND u.list_id = ? AND u.subscriber_id = ?
        )
    `, projID, listID, subscriberID).Scan(&found)

	return found, err
}

// ResolveAudience returns the list's current audience: static members,
// or every project subscriber matching the dynamic rules. Only
// subscribed members are in it. Those of them who opted out of this
// list come back apart, in optedOut.
func (s *Store) ResolveAudience(ctx context.Context, subs store.SubscriberStore, projID string, l *slmodel.List) (recipients, optedOut []*submodel.Subscriber, err error) {
	opted, err := s.UnsubscribedIDs(ctx, projID, l.ID)
	if err != nil {
		return nil, nil, err
	}

	keep := func(sub *submodel.Subscriber) {
		if sub.Status != submodel.StatusSubscribed {
			return
		}

		if _, ok := opted[sub.ID]; ok {
			optedOut = append(optedOut, sub)

			return
		}

		recipients = append(recipients, sub)
	}

	if l.Type == slmodel.TypeDynamic {
		err = subs.Each(ctx, projID, func(sub *submodel.Subscriber) {
			if slmodel.MatchRules(sub, l.FilterRules) {
				keep(sub)
			}
		})
	} else {
		err = s.eachMember(ctx, projID, l.ID, func(m *slmodel.Member) { keep(&m.Subscriber) })
	}

	if err != nil {
		return nil, nil, err
	}

	return recipients, optedOut, nil
}

// eachMember hands fn every member of the list, in one query and so
// from one snapshot. fn must not use the database.
func (s *Store) eachMember(ctx context.Context, projID, listID string, fn func(*slmodel.Member)) error {
	rows, err := s.Query(ctx, memberSelect+`
        FROM subscriber_list_members m
        JOIN subscribers sub ON sub.id = m.subscriber_id
        JOIN subscriber_lists l ON l.id = m.list_id
        LEFT JOIN subscriber_list_unsubscribes u ON u.list_id = m.list_id AND u.subscriber_id = sub.id
        WHERE l.project_id = ? AND m.list_id = ?
    `, projID, listID)
	if err != nil {
		return err
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return err
		}

		fn(m)
	}

	return rows.Err()
}

func scanList(r interface{ Scan(...any) error }) (*slmodel.List, error) {
	var l slmodel.List
	var rules string
	var updated sql.NullTime
	if err := r.Scan(&l.ID, &l.ProjectID, &l.Name, &l.Description, &l.Type,
		&rules, &l.CreatedAt, &updated); err != nil {
		return nil, err
	}

	database.MustUnmarshalJSON(rules, &l.FilterRules)
	if l.FilterRules == nil {
		l.FilterRules = []slmodel.FilterRule{}
	}

	if updated.Valid {
		l.UpdatedAt = new(updated.Time)
	}

	return &l, nil
}

func scanMember(r interface{ Scan(...any) error }) (*slmodel.Member, error) {
	var sub submodel.Subscriber
	var fields string
	var subscribedAt, unsubscribedAt, updatedAt, optedOutAt sql.NullTime
	var reason sql.NullString
	if err := r.Scan(&sub.ID, &sub.ProjectID, &sub.Email, &sub.Name, &sub.Status,
		&fields, &sub.Timezone, &sub.Language,
		&subscribedAt, &unsubscribedAt, &sub.CreatedAt, &updatedAt, &optedOutAt, &reason); err != nil {
		return nil, err
	}

	database.MustUnmarshalJSON(fields, &sub.CustomFields)
	if subscribedAt.Valid {
		sub.SubscribedAt = new(subscribedAt.Time)
	}

	if unsubscribedAt.Valid {
		sub.UnsubscribedAt = new(unsubscribedAt.Time)
	}

	if updatedAt.Valid {
		sub.UpdatedAt = new(updatedAt.Time)
	}

	m := &slmodel.Member{Subscriber: sub, OptOutReason: reason.String}
	if optedOutAt.Valid {
		m.OptedOutAt = new(optedOutAt.Time)
	}

	return m, nil
}

func collectMembers(rows *sql.Rows) ([]*slmodel.Member, error) {
	var out []*slmodel.Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, m)
	}

	return out, rows.Err()
}
