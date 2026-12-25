// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package stylesheet is the persistence and handler surface for
// reusable CSS blocks referenced by template versions. Routes live
// behind requireAuth + requireProject in server/routes.go.
package stylesheet

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/paging"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/database"
	"github.com/yousysadmin/mailyard/internal/domain"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/stylesheet"
)

// Store persists reusable CSS blocks. Project scoped: a method taking
// projID answers nothing for a row another project owns.
type Store struct {
	database.Base
}

// NewStore builds the store on db, wiring the shared query helpers
// through database.Base.
func NewStore(db *sql.DB) *Store {
	return &Store{Base: database.NewBase(db)}
}

const sheetSelect = `
SELECT id, project_id, name, css, created_at, updated_at
FROM stylesheets`

// Get returns one stylesheet within projID, or nil when there is no
// such row.
func (s *Store) Get(ctx context.Context, projID, id string) (*ssmodel.Stylesheet, error) {
	row := s.QueryRow(ctx, sheetSelect+` WHERE project_id = ? AND id = ?`, projID, id)
	sh, err := scanSheet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return sh, err
}

// ListIDs returns the ids of projID's stylesheets by name, at most limit
// of them.
func (s *Store) ListIDs(ctx context.Context, projID string, limit int) ([]string, error) {
	return s.QueryIDs(ctx, `SELECT id FROM stylesheets WHERE project_id = ? ORDER BY name ASC, id ASC LIMIT ?`, projID, limit)
}

// Count returns how many stylesheets projID holds.
func (s *Store) Count(ctx context.Context, projID string) (int, error) {
	var n int
	err := s.QueryRow(ctx, `SELECT COUNT(*) FROM stylesheets WHERE project_id = ?`, projID).Scan(&n)

	return n, err
}

// Find returns a window of projID's stylesheets by name, everything
// past offset when limit is zero, with the count of all of them.
//
// The window ends early once the CSS before a row reaches maxBytes. The
// sizes are summed by Postgres, which knows them without reading the
// text, so a row past the bound is never sent.
func (s *Store) Find(ctx context.Context, projID string, limit, offset, maxBytes int) ([]*ssmodel.Stylesheet, int, error) {
	total, err := s.Count(ctx, projID)
	if err != nil {
		return nil, 0, err
	}

	rows, err := s.Query(ctx, `
        SELECT id, project_id, name, css, created_at, updated_at
        FROM (
            SELECT page.*,
                   SUM(octet_length(css)) OVER (ORDER BY name ASC, id ASC) - octet_length(css) AS before
            FROM (
                SELECT id, project_id, name, css, created_at, updated_at
                FROM stylesheets
                WHERE project_id = ?
                ORDER BY name ASC, id ASC
                LIMIT NULLIF(?::bigint, 0) OFFSET ?
            ) page
        ) sized
        WHERE before < ?
        ORDER BY name ASC, id ASC`, projID, limit, offset, maxBytes)
	if err != nil {
		return nil, 0, err
	}

	defer func() { _ = rows.Close() }()
	out := []*ssmodel.Stylesheet{}
	for rows.Next() {
		sh, err := scanSheet(rows)
		if err != nil {
			return nil, 0, err
		}

		out = append(out, sh)
	}

	return out, total, rows.Err()
}

// Put inserts the stylesheet, or updates the row when its id already
// exists.
func (s *Store) Put(ctx context.Context, sh *ssmodel.Stylesheet) error {
	if sh.CreatedAt.IsZero() {
		sh.CreatedAt = time.Now().UTC()
	}

	_, err := s.Exec(ctx, `
        INSERT INTO stylesheets (id, project_id, name, css, created_at, updated_at)
        VALUES (?, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET
            name       = excluded.name,
            css        = excluded.css,
            updated_at = excluded.updated_at
    `, sh.ID, sh.ProjectID, sh.Name, sh.CSS, sh.CreatedAt, database.NullTime(sh.UpdatedAt))

	return err
}

// Delete removes one stylesheet from projID.
func (s *Store) Delete(ctx context.Context, projID, id string) error {
	_, err := s.Exec(ctx, `DELETE FROM stylesheets WHERE project_id = ? AND id = ?`, projID, id)

	return err
}

func scanSheet(r interface{ Scan(...any) error }) (*ssmodel.Stylesheet, error) {
	var sh ssmodel.Stylesheet
	var updated sql.NullTime
	if err := r.Scan(&sh.ID, &sh.ProjectID, &sh.Name, &sh.CSS, &sh.CreatedAt, &updated); err != nil {
		return nil, err
	}

	if updated.Valid {
		sh.UpdatedAt = new(updated.Time)
	}

	return &sh, nil
}

// Handler owns the /api/stylesheets surface.
type Handler struct {
	Runtime *env.Runtime
}

// maxListBytes is how much CSS one answer of the list carries before it
// ends early. More than one stylesheet can be, and far more than a
// project's stylesheets usually come to together.
const maxListBytes = 2 << 20

// List serves GET /api/v1/stylesheets.
func (h *Handler) List(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	pg := paging.Optional(c)
	sheets, total, err := h.Runtime.Store.Stylesheet.Find(c.Context(), rc.Project.ID, pg.Limit, pg.Offset, maxListBytes)
	if err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, ListResponse{Stylesheets: sheets, Total: total})
}

// Get serves GET /api/v1/stylesheets/:id.
func (h *Handler) Get(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	sh, err := h.Runtime.Store.Stylesheet.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if sh == nil {
		return response.NotFound(c, "stylesheet not found")
	}

	return response.Success(c, StylesheetResponse{Stylesheet: sh})
}

// Create serves POST /api/v1/stylesheets.
func (h *Handler) Create(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[upsertInput](c)
	if !ok {
		return resp
	}

	release, err := quota.HoldStylesheets(c.Context(), h.Runtime.Store, rc.Project.ID, 1)
	if err != nil {
		if qe, ok := errors.AsType[*quota.Error](err); ok {
			return response.TooManyRequests(c, qe.Error())
		}

		return response.Internal(c, err)
	}

	defer release()

	sh := &ssmodel.Stylesheet{
		ID:        ids.New(),
		ProjectID: rc.Project.ID,
		Name:      in.Name,
		CSS:       in.CSS,
	}
	if err := h.Runtime.Store.Stylesheet.Put(c.Context(), sh); err != nil {
		return response.Internal(c, err)
	}

	return response.Created(c, StylesheetResponse{Stylesheet: sh})
}

// Update serves PUT /api/v1/stylesheets/:id.
func (h *Handler) Update(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	sh, err := h.Runtime.Store.Stylesheet.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if sh == nil {
		return response.NotFound(c, "stylesheet not found")
	}

	in, resp, ok := validation.Bind[upsertInput](c)
	if !ok {
		return resp
	}

	sh.Name = in.Name
	sh.CSS = in.CSS
	sh.UpdatedAt = new(time.Now().UTC())
	if err := h.Runtime.Store.Stylesheet.Put(c.Context(), sh); err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, StylesheetResponse{Stylesheet: sh})
}

// Delete serves DELETE /api/v1/stylesheets/:id.
func (h *Handler) Delete(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	sh, err := h.Runtime.Store.Stylesheet.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if sh == nil {
		return response.NotFound(c, "stylesheet not found")
	}

	if err := h.Runtime.Store.Stylesheet.Delete(c.Context(), rc.Project.ID, sh.ID); err != nil {
		return response.Internal(c, err)
	}

	return response.NoContent(c)
}
