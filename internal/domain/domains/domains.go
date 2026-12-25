// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package domains is the persistence and handler surface for inbound
// routing domains: a project claims a recipient domain, proves
// ownership with a DNS TXT record, and the MX listener then accepts
// mail for it. Routes live behind requireAuth + requireProject in
// server/routes.go.
package domains

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/dkim"
	"github.com/yousysadmin/mailyard/internal/core/dnsname"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/database"
	"github.com/yousysadmin/mailyard/internal/domain"
	amodel "github.com/yousysadmin/mailyard/internal/models/audit"
	dmodel "github.com/yousysadmin/mailyard/internal/models/domain"
	nmodel "github.com/yousysadmin/mailyard/internal/models/notification"
)

// Store persists claimed recipient domains. Project scoped: a method
// taking projID answers nothing for a row another project owns.
type Store struct {
	database.Base
	crypto *crypto.Service
}

// NewStore binds the domain store to db. The crypto service seals the
// DKIM private key on write and unseals it on read, so callers always
// see PEM and the database never does - the same contract as the smtp
// server and oauth provider stores.
func NewStore(db *sql.DB, cr *crypto.Service) *Store {
	return &Store{Base: database.NewBase(db), crypto: cr}
}

const domainSelect = `
SELECT id, project_id, created_by, domain, verification_token, verified, verified_at, created_at,
       dkim_selector, dkim_private_key, dkim_public_key,
       dkim_next_selector, dkim_next_private_key, dkim_next_public_key,
       spf_verified, dkim_verified, dmarc_verified, checked_at
FROM domains`

// Get returns one domain within projID, or nil when there is no such
// row.
func (s *Store) Get(ctx context.Context, projID, id string) (*dmodel.Domain, error) {
	row := s.QueryRow(ctx, domainSelect+` WHERE project_id = ? AND id = ?`, projID, id)
	d, err := s.scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return d, err
}

// GetVerifiedByName is the MX listener's routing lookup. Not
// project scoped: the domain row decides the project.
func (s *Store) GetVerifiedByName(ctx context.Context, name string) (*dmodel.Domain, error) {
	row := s.QueryRow(ctx, domainSelect+` WHERE domain = ? AND verified = TRUE`, normalizeName(name))
	d, err := s.scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return d, err
}

// GetVerifiedCovering answers "which verified domain covers this
// name", which is the question every ownership check actually has:
// an exact match, or failing that the closest verified ancestor.
//
// A verified example.com covers mail.example.com, because controlling
// a zone controls every name under it, and every provider assumes the
// same. The usual bounce pattern depends on it: the envelope sender
// sits on a subdomain with its own MX so the apex keeps receiving real
// mail.
//
// Most specific wins. A verified domain holds its zone, so another
// project cannot verify a name inside it (ZoneHolders). Two projects
// nested in one zone exist where the rows predate that rule, or where
// the parent's ownership record is gone and somebody proved the child -
// there the child keeps its own subtree.
//
// Matching is by whole LABELS, never by string suffix - see
// dnsname.Covering, which a relay node uses for the same question.
func (s *Store) GetVerifiedCovering(ctx context.Context, name string) (*dmodel.Domain, error) {
	chain, err := s.verifiedChain(ctx, name)
	if err != nil || len(chain) == 0 {
		return nil, err
	}

	return chain[0], nil
}

// verifiedChain is every verified row covering name, most specific
// first, in one statement. A name is verified by at most one project,
// so there is a row per label at most.
func (s *Store) verifiedChain(ctx context.Context, name string) ([]*dmodel.Domain, error) {
	candidates := dnsname.Covering(name)
	if len(candidates) == 0 {
		return nil, nil
	}

	rows, err := s.Query(ctx, domainSelect+`
        WHERE domain = ANY(?::text[]) AND verified = TRUE
        ORDER BY length(domain) DESC`, candidates)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var chain []*dmodel.Domain
	for rows.Next() {
		d, err := s.scanDomain(rows)
		if err != nil {
			return nil, err
		}

		chain = append(chain, d)
	}

	return chain, rows.Err()
}

// GetVerifiedCoveringFor answers whether projID may SEND as name: the
// covering verified row exactly as GetVerifiedCovering finds it, when
// projID owns it or the owner shared it with projID, and nil otherwise.
//
// A grant covers the owner's whole zone. When the owner verified
// auth.example.com beside example.com, a project the apex was shared
// with may send from auth.example.com too: the grant is asked of every
// row on the way up that belongs to the same owner. The most specific
// row is what is returned, so its key signs.
func (s *Store) GetVerifiedCoveringFor(ctx context.Context, name, projID string) (*dmodel.Domain, error) {
	chain, err := s.verifiedChain(ctx, name)
	if err != nil || len(chain) == 0 {
		return nil, err
	}

	d := chain[0]
	if d.ProjectID == projID {
		return d, nil
	}

	owned := make([]string, 0, len(chain))
	for _, row := range chain {
		if row.ProjectID == d.ProjectID {
			owned = append(owned, row.ID)
		}
	}

	// A pending grant covers nothing: the other project has not said yes.
	var granted bool
	if err := s.QueryRow(ctx, `
        SELECT EXISTS (
            SELECT 1 FROM domain_grants
            WHERE project_id = ? AND domain_id = ANY(?::uuid[]) AND accepted_at IS NOT NULL
        )`, projID, owned).Scan(&granted); err != nil {
		return nil, err
	}

	if !granted {
		return nil, nil
	}

	return d, nil
}

// ErrZoneTaken is a verification refused because another project holds
// the name, a name above it or one below it.
var ErrZoneTaken = errors.New("another project holds a domain in this zone")

const zoneHolders = `
        SELECT id, project_id, domain, verification_token, checked_at FROM domains
        WHERE verified = TRUE AND project_id <> ?
          AND (domain = ANY(?::text[]) OR domain LIKE ?)`

// ZoneHolders lists the domains other projects verified at name, above
// it and below it. A verified domain holds its whole zone: whoever
// controls example.com controls every name under it, so nobody else may
// verify auth.example.com, and a project may not verify example.com
// while another holds a name inside it. A subdomain somebody else needs
// is verified by the owner and shared.
//
// The hold is as good as its ownership record: VerifyOwned takes the
// zone once DNS says that record is gone. Each row carries what that
// check needs and nothing of its keys.
func (s *Store) ZoneHolders(ctx context.Context, name, projID string) ([]*dmodel.Domain, error) {
	name = normalizeName(name)
	rows, err := s.Query(ctx, zoneHolders, projID, dnsname.Covering(name), "%."+database.EscapeLike(name))
	if err != nil {
		return nil, err
	}

	return scanHolders(rows)
}

func scanHolders(rows *sql.Rows) ([]*dmodel.Domain, error) {
	defer func() { _ = rows.Close() }()
	var out []*dmodel.Domain
	for rows.Next() {
		var d dmodel.Domain
		if err := rows.Scan(&d.ID, &d.ProjectID, &d.Domain, &d.VerificationToken, &d.CheckedAt); err != nil {
			return nil, err
		}

		out = append(out, &d)
	}

	return out, rows.Err()
}

// VerifyOwned stores d as verified, after its caller saw its ownership
// record in DNS, and settles the zone in the same transaction. It
// returns the domains taken from other projects.
//
// gone is the holders whose ownership record DNS says is not there any
// more. A holder that is not on it, or that was checked again since, is
// ErrZoneTaken and nothing changes. A row that is still verified is only
// refreshing its records and has no holder to pass.
//
// A holder at name or below it loses the verification, every grant on
// it and its signing keys: the row stays with its project as an
// unverified claim, and a later verification starts from a fresh key and
// no shares. A holder ABOVE name keeps its row, because a proof for
// mail.example.com says nothing about example.com. The most specific row
// wins, so the name itself is d's either way.
//
// The other projects' unverified claims of name and below are dropped:
// the zone is d's now. sql.ErrNoRows means d was deleted meanwhile.
func (s *Store) VerifyOwned(ctx context.Context, d *dmodel.Domain, gone []*dmodel.Domain) ([]*dmodel.Domain, error) {
	name := normalizeName(d.Domain)
	below := "%." + database.EscapeLike(name)
	sealed, err := s.seal(d.DKIMPrivateKey)
	if err != nil {
		return nil, err
	}

	sealedNext, err := s.seal(d.DKIMNextPrivateKey)
	if err != nil {
		return nil, err
	}

	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}

	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			slog.Warn("domains: rollback failed", "err", rerr)
		}
	}()

	// One verification at a time, or two projects taking a name and a
	// name inside it would each miss the other's row.
	if _, err := tx.ExecContext(ctx, s.Q(`SELECT pg_advisory_xact_lock(hashtext('domains.verify'))`)); err != nil {
		return nil, err
	}

	var held bool
	if err := tx.QueryRowContext(ctx, s.Q(`
        SELECT verified FROM domains WHERE project_id = ? AND id = ? FOR UPDATE`),
		d.ProjectID, d.ID).Scan(&held); err != nil {
		return nil, err
	}

	var taken []*dmodel.Domain
	if !held {
		if taken, err = s.takeZone(ctx, tx, name, d.ProjectID, gone); err != nil {
			return nil, err
		}

		takenIDs := make([]string, len(taken))
		for i, t := range taken {
			takenIDs[i] = t.ID
		}

		if _, err := tx.ExecContext(ctx, s.Q(`
            DELETE FROM domains
            WHERE verified = FALSE AND project_id <> ?
              AND (domain = ? OR domain LIKE ?) AND id <> ALL(?::uuid[])`),
			d.ProjectID, name, below, takenIDs); err != nil {
			return nil, err
		}
	}

	if _, err := tx.ExecContext(ctx, s.Q(`
        UPDATE domains SET
            verified = TRUE, verified_at = ?, checked_at = ?,
            dkim_selector = ?, dkim_private_key = ?, dkim_public_key = ?,
            dkim_next_selector = ?, dkim_next_private_key = ?, dkim_next_public_key = ?,
            spf_verified = ?, dkim_verified = ?, dmarc_verified = ?
        WHERE project_id = ? AND id = ?`),
		database.NullTime(d.VerifiedAt), database.NullTime(d.CheckedAt),
		d.DKIMSelector, sealed, d.DKIMPublicKey,
		d.DKIMNextSelector, sealedNext, d.DKIMNextPublicKey,
		d.SPFVerified, d.DKIMVerified, d.DMARCVerified,
		d.ProjectID, d.ID); err != nil {
		return nil, err
	}

	return taken, tx.Commit()
}

// takeZone un-verifies the holders at name and below it, once every
// holder in the zone is one the caller found gone.
func (s *Store) takeZone(ctx context.Context, tx *sql.Tx, name, projID string, gone []*dmodel.Domain) ([]*dmodel.Domain, error) {
	rows, err := tx.QueryContext(ctx, s.Q(zoneHolders+` FOR UPDATE`),
		projID, dnsname.Covering(name), "%."+database.EscapeLike(name))
	if err != nil {
		return nil, err
	}

	holders, err := scanHolders(rows)
	if err != nil {
		return nil, err
	}

	var taken []*dmodel.Domain
	takenIDs := []string{}
	for _, h := range holders {
		if !slices.ContainsFunc(gone, func(g *dmodel.Domain) bool { return g.ID == h.ID && sameTime(g.CheckedAt, h.CheckedAt) }) {
			return nil, ErrZoneTaken
		}

		if h.Domain == name || strings.HasSuffix(h.Domain, "."+name) {
			taken = append(taken, h)
			takenIDs = append(takenIDs, h.ID)
		}
	}

	if len(taken) == 0 {
		return nil, nil
	}

	if _, err := tx.ExecContext(ctx, s.Q(`
        DELETE FROM domain_grants g USING domains d
        WHERE d.id = g.domain_id AND d.project_id <> ? AND d.id = ANY(?::uuid[])`), projID, takenIDs); err != nil {
		return nil, err
	}

	_, err = tx.ExecContext(ctx, s.Q(`
        UPDATE domains SET
            verified = FALSE, checked_at = now(),
            dkim_selector = '', dkim_private_key = '', dkim_public_key = '',
            dkim_next_selector = '', dkim_next_private_key = '', dkim_next_public_key = '',
            spf_verified = FALSE, dkim_verified = FALSE, dmarc_verified = FALSE
        WHERE project_id <> ? AND id = ANY(?::uuid[])`), projID, takenIDs)

	return taken, err
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}

	return a.Equal(*b)
}

// zoneTaken is the refusal to verify a name inside, or above, a zone
// another project holds. One wording for both directions.
const zoneTaken = "another project verified a domain in this zone. To take it over, publish the ownership record of this domain and remove the one the other project published, then verify again. Otherwise ask its owner to share the domain with this project"

// Grant offers a domain to another project, pending until that
// project accepts. A repeat is a no-op, so the caller does not have to
// ask first, and it does not reset an acceptance.
func (s *Store) Grant(ctx context.Context, g *dmodel.Grant) error {
	if g.CreatedAt.IsZero() {
		g.CreatedAt = time.Now().UTC()
	}

	_, err := s.Exec(ctx, `
        INSERT INTO domain_grants (domain_id, project_id, granted_by, created_at)
        VALUES (?, ?, ?, ?)
        ON CONFLICT (domain_id, project_id) DO NOTHING`,
		g.DomainID, g.ProjectID, g.GrantedBy, g.CreatedAt)

	return err
}

// AcceptGrant marks the grant offered to projID as accepted and
// reports whether there was one. Accepting again changes nothing.
func (s *Store) AcceptGrant(ctx context.Context, domainID, projID string) (bool, error) {
	res, err := s.Exec(ctx, `
        UPDATE domain_grants SET accepted_at = COALESCE(accepted_at, now())
        WHERE domain_id = ? AND project_id = ?`, domainID, projID)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// Revoke takes a grant back and reports whether there was one. Either
// side calls it: the owner to stop sharing, the grantee to decline or
// leave, each naming its own project.
func (s *Store) Revoke(ctx context.Context, domainID, projID string) (bool, error) {
	res, err := s.Exec(ctx, `DELETE FROM domain_grants WHERE domain_id = ? AND project_id = ?`, domainID, projID)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// ListGrants lists who one domain is shared with, scoped to its OWNER:
// a domain id another project owns answers nothing.
//
// The name is withheld while the grant is pending: the owner typed a
// slug, and what a slug stands for is the other project's to tell.
func (s *Store) ListGrants(ctx context.Context, ownerProjID, domainID string) ([]*dmodel.Grant, error) {
	rows, err := s.Query(ctx, `
        SELECT g.domain_id, g.project_id,
               CASE WHEN g.accepted_at IS NULL THEN '' ELSE p.name END,
               p.slug, g.granted_by, g.accepted_at, g.created_at
        FROM domain_grants g
        JOIN domains d ON d.id = g.domain_id
        JOIN projects p ON p.id = g.project_id
        WHERE d.project_id = ? AND g.domain_id = ?
        ORDER BY g.created_at ASC`, ownerProjID, domainID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	out := []*dmodel.Grant{}
	for rows.Next() {
		var g dmodel.Grant
		var accepted sql.NullTime
		if err := rows.Scan(&g.DomainID, &g.ProjectID, &g.ProjectName, &g.ProjectSlug, &g.GrantedBy,
			&accepted, &g.CreatedAt); err != nil {
			return nil, err
		}

		g.AcceptedAt = timePtr(accepted)
		g.Status = dmodel.GrantStatus(g.AcceptedAt)
		out = append(out, &g)
	}

	return out, rows.Err()
}

// ListShared lists the verified domains other projects shared with
// projID, pending offers included, with the owner's name and nothing
// of the records.
func (s *Store) ListShared(ctx context.Context, projID string) ([]*dmodel.Shared, error) {
	rows, err := s.Query(ctx, sharedSelect+`
        WHERE g.project_id = ? AND d.verified = TRUE
        ORDER BY d.domain ASC`, projID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	out := []*dmodel.Shared{}
	for rows.Next() {
		sh, err := scanShared(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, sh)
	}

	return out, rows.Err()
}

// GetShared is one domain shared with projID, as ListShared lists it,
// or nil when there is no such grant.
func (s *Store) GetShared(ctx context.Context, projID, domainID string) (*dmodel.Shared, error) {
	sh, err := scanShared(s.QueryRow(ctx, sharedSelect+`
        WHERE g.project_id = ? AND g.domain_id = ? AND d.verified = TRUE`, projID, domainID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return sh, err
}

func timePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}

	return &t.Time
}

const sharedSelect = `
        SELECT d.id, d.domain, p.name, g.accepted_at, g.created_at
        FROM domain_grants g
        JOIN domains d ON d.id = g.domain_id
        JOIN projects p ON p.id = d.project_id`

func scanShared(r interface{ Scan(...any) error }) (*dmodel.Shared, error) {
	var sh dmodel.Shared
	var accepted sql.NullTime
	if err := r.Scan(&sh.ID, &sh.Domain, &sh.OwnerName, &accepted, &sh.CreatedAt); err != nil {
		return nil, err
	}

	sh.AcceptedAt = timePtr(accepted)
	sh.Status = dmodel.GrantStatus(sh.AcceptedAt)

	return &sh, nil
}

// VerifiedNames lists every verified domain in the installation.
//
// It answers one question, and only for a relay node running an MX of
// its own: which recipient domains may that node accept mail for. A
// node holds no database, so the alternative is a lookup per RCPT
// over the very link whose unreliability is why the MX sits out there.
//
// NAMES ONLY, deliberately. A node learns what it may accept and
// nothing about who owns it - the project is resolved here, when the
// message arrives, by the same GetVerifiedCovering every other
// ownership check goes through. So a node cannot be read as a
// directory of who this installation hosts.
//
// Sorted, because the caller fingerprints the list to decide whether
// it has to travel. An unstable order would resend it every time.
func (s *Store) VerifiedNames(ctx context.Context) ([]string, error) {
	rows, err := s.Query(ctx, `SELECT domain FROM domains WHERE verified = TRUE ORDER BY domain ASC`)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}

		out = append(out, name)
	}

	return out, rows.Err()
}

// VerifiedNamesIn is the same accept list for a project's own node.
//
// Separate from VerifiedNames rather than one method with an empty
// means-everything parameter, because the two answers are not on one
// scale: domains.project_id is NOT NULL, so an empty string is not a
// scope here the way it is for relay_nodes.List. One method would
// have "" meaning the whole installation on one table and the
// platform's own rows on another, which is exactly the kind of
// overload that ends in a tenant node being handed every name.
func (s *Store) VerifiedNamesIn(ctx context.Context, projID string) ([]string, error) {
	rows, err := s.Query(ctx,
		`SELECT domain FROM domains WHERE project_id = ? AND verified = TRUE ORDER BY domain ASC`, projID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}

		out = append(out, name)
	}

	return out, rows.Err()
}

// GetByNameIn finds projID's own claim of a name, verified or not.
// Another project's unverified claim of the same name is not an
// obstacle - see VerifyOwned.
func (s *Store) GetByNameIn(ctx context.Context, projID, name string) (*dmodel.Domain, error) {
	row := s.QueryRow(ctx, domainSelect+` WHERE project_id = ? AND domain = ?`, projID, normalizeName(name))
	d, err := s.scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return d, err
}

// normalizeName is the stored spelling of a domain: trimmed, lowercase,
// no trailing dot.
func normalizeName(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// List returns every domain in projID.
func (s *Store) List(ctx context.Context, projID string) ([]*dmodel.Domain, error) {
	rows, err := s.Query(ctx, domainSelect+` WHERE project_id = ? ORDER BY domain ASC`, projID)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*dmodel.Domain
	for rows.Next() {
		d, err := s.scanDomain(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, d)
	}

	return out, rows.Err()
}

// Put inserts the domain, or updates the row when its id already
// exists. An update can end a verification and never give one, that is
// VerifyOwned: a key rotation that read the row before another project
// took the zone would otherwise write the old state back.
func (s *Store) Put(ctx context.Context, d *dmodel.Domain) error {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now().UTC()
	}

	// Seal the signing key before it reaches the database. An empty
	// key stays empty rather than becoming the encryption of "" -
	// otherwise CanSign would see a non-empty column for a domain that
	// has no key at all.
	sealed, err := s.seal(d.DKIMPrivateKey)
	if err != nil {
		return err
	}

	sealedNext, err := s.seal(d.DKIMNextPrivateKey)
	if err != nil {
		return err
	}

	_, err = s.Exec(ctx, `
        INSERT INTO domains (id, project_id, created_by, domain, verification_token, verified, verified_at, created_at,
                             dkim_selector, dkim_private_key, dkim_public_key,
                             dkim_next_selector, dkim_next_private_key, dkim_next_public_key,
                             spf_verified, dkim_verified, dmarc_verified, checked_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET
            domain                = excluded.domain,
            verified              = domains.verified AND excluded.verified,
            verified_at           = excluded.verified_at,
            dkim_selector         = excluded.dkim_selector,
            dkim_private_key      = excluded.dkim_private_key,
            dkim_public_key       = excluded.dkim_public_key,
            dkim_next_selector    = excluded.dkim_next_selector,
            dkim_next_private_key = excluded.dkim_next_private_key,
            dkim_next_public_key  = excluded.dkim_next_public_key,
            spf_verified          = excluded.spf_verified,
            dkim_verified         = excluded.dkim_verified,
            dmarc_verified        = excluded.dmarc_verified,
            checked_at            = excluded.checked_at
    `, d.ID, d.ProjectID, d.CreatedBy, normalizeName(d.Domain),
		d.VerificationToken, d.Verified, database.NullTime(d.VerifiedAt), d.CreatedAt,
		d.DKIMSelector, sealed, d.DKIMPublicKey,
		d.DKIMNextSelector, sealedNext, d.DKIMNextPublicKey,
		d.SPFVerified, d.DKIMVerified, d.DMARCVerified, database.NullTime(d.CheckedAt))

	return err
}

// seal encrypts a private key for the row. An empty key stays empty
// rather than becoming the encryption of "", or CanSign would see a
// key where there is none.
func (s *Store) seal(pem string) (string, error) {
	if pem == "" {
		return "", nil
	}

	sealed, err := s.crypto.Encrypt(pem)
	if err != nil {
		return "", fmt.Errorf("domains: seal dkim key: %w", err)
	}

	return sealed, nil
}

// unseal is the reverse, loud on failure: a row read with an empty
// key would send mail unsigned, which is the failure hardest to notice.
func (s *Store) unseal(name, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}

	plain, err := s.crypto.Decrypt(sealed)
	if err != nil {
		return "", fmt.Errorf("domains: unseal dkim key for %q: %w", name, err)
	}

	return plain, nil
}

// Delete removes one domain from projID.
func (s *Store) Delete(ctx context.Context, projID, id string) error {
	_, err := s.Exec(ctx, `DELETE FROM domains WHERE project_id = ? AND id = ?`, projID, id)

	return err
}

// Count reports how many rows the project holds, for plan caps.
func (s *Store) Count(ctx context.Context, projID string) (int, error) {
	var n int
	err := s.QueryRow(ctx, `SELECT COUNT(*) FROM domains WHERE project_id = ?`, projID).Scan(&n)

	return n, err
}

// scanDomain is a method rather than a free function because it has
// to unseal the DKIM key, and the crypto service lives on the store.
// Callers therefore always receive PEM and never ciphertext.
func (s *Store) scanDomain(r interface{ Scan(...any) error }) (*dmodel.Domain, error) {
	var d dmodel.Domain
	var sealed, sealedNext string
	if err := r.Scan(&d.ID, &d.ProjectID, &d.CreatedBy, &d.Domain,
		&d.VerificationToken, &d.Verified, &d.VerifiedAt, &d.CreatedAt,
		&d.DKIMSelector, &sealed, &d.DKIMPublicKey,
		&d.DKIMNextSelector, &sealedNext, &d.DKIMNextPublicKey,
		&d.SPFVerified, &d.DKIMVerified, &d.DMARCVerified, &d.CheckedAt); err != nil {
		return nil, err
	}

	var err error
	if d.DKIMPrivateKey, err = s.unseal(d.Domain, sealed); err != nil {
		return nil, err
	}

	if d.DKIMNextPrivateKey, err = s.unseal(d.Domain, sealedNext); err != nil {
		return nil, err
	}

	return &d, nil
}

// LookupTXT is the DNS dependency of the verify endpoint, swappable
// in tests. The default uses the system resolver.
type LookupTXT func(ctx context.Context, name string) ([]string, error)

// DefaultLookupTXT resolves with the system resolver.
func DefaultLookupTXT(ctx context.Context, name string) ([]string, error) {
	return net.DefaultResolver.LookupTXT(ctx, name)
}

// CheckOwnership reports whether the domain's apex TXT records
// contain the expected mailyard-verification token. An error means DNS
// did not say.
func CheckOwnership(ctx context.Context, lookup LookupTXT, d *dmodel.Domain) (bool, error) {
	records, err := recordsAt(ctx, lookup, d.Domain)
	if err != nil {
		return false, err
	}

	want := d.TXTRecordValue()
	for _, txt := range records {
		if strings.TrimSpace(txt) == want {
			return true, nil
		}
	}

	return false, nil
}

// Handler owns the /api/domains surface.
type Handler struct {
	Runtime *env.Runtime
	Lookup  LookupTXT // defaults to DefaultLookupTXT when nil.
}

func (h *Handler) lookup() LookupTXT {
	if h.Lookup != nil {
		return h.Lookup
	}

	return DefaultLookupTXT
}

// List serves GET /api/v1/domains.
func (h *Handler) List(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	out, err := h.Runtime.Store.Domain.List(c.Context(), rc.Project.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	if out == nil {
		out = []*dmodel.Domain{}
	}

	shared, err := h.Runtime.Store.Domain.ListShared(c.Context(), rc.Project.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, ListResponse{Domains: out, Shared: shared})
}

// Get serves GET /api/v1/domains/:id.
func (h *Handler) Get(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	d, err := h.Runtime.Store.Domain.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if d == nil {
		return response.NotFound(c, "domain not found")
	}

	return response.Success(c, h.domainPayload(d))
}

// Create serves POST /api/v1/domains.
func (h *Handler) Create(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[createInput](c)
	if !ok {
		return resp
	}

	release, err := quota.HoldResource(c.Context(), h.Runtime.Store, rc.Project.ID, quota.ResDomains, 1)
	if err != nil {
		if qe, ok := errors.AsType[*quota.Error](err); ok {
			return response.TooManyRequests(c, qe.Error())
		}

		return response.Internal(c, err)
	}

	defer release()

	// A claim is per project until it verifies, so only this project's
	// own row is a duplicate. A name inside a zone another project holds
	// is claimed like any other: the token is what a new owner of the
	// domain needs to prove it, and verify decides about the zone.
	existing, err := h.Runtime.Store.Domain.GetByNameIn(c.Context(), rc.Project.ID, in.Domain)
	if err != nil {
		return response.Internal(c, err)
	}

	if existing != nil {
		return response.Conflict(c, "this project already claimed this domain")
	}

	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return response.Internal(c, err)
	}

	d := &dmodel.Domain{
		ID:                ids.New(),
		ProjectID:         rc.Project.ID,
		CreatedBy:         userID(rc),
		Domain:            normalizeName(in.Domain),
		VerificationToken: hex.EncodeToString(token),
	}
	if err := h.Runtime.Store.Domain.Put(c.Context(), d); err != nil {
		return response.Internal(c, err)
	}

	return response.Created(c, h.domainPayload(d))
}

// Verify runs the live DNS TXT check and stores the outcome. Safe to
// call repeatedly - a lost record un-verifies the domain again. It is
// also where a zone changes hands, see VerifyOwned.
func (h *Handler) Verify(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	d, err := h.Runtime.Store.Domain.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if d == nil {
		return response.NotFound(c, "domain not found")
	}

	// A domain that is already verified is only re-checking its records,
	// so nobody else's claim to the zone is asked about.
	var holders []*dmodel.Domain
	if !d.Verified {
		holders, err = h.Runtime.Store.Domain.ZoneHolders(c.Context(), d.Domain, rc.Project.ID)
		if err != nil {
			return response.Internal(c, err)
		}
	}

	// Several lookups, so a longer budget than a single-record check.
	// Still bounded: an unreachable resolver must fail the request,
	// not hold a console connection open.
	ctx, cancel := context.WithTimeout(c.Context(), 20*time.Second)
	defer cancel()

	// No answer is not a missing record. Read as one, a resolver that
	// was down for a minute took a working domain away from the project,
	// and its queued mail failed for good.
	res, err := CheckAll(ctx, h.lookup(), d)
	if err != nil {
		return noAnswer(c, d, err)
	}

	// The zone goes to a project that proves it, and only from holders
	// whose own proof is gone. A claim that proves nothing takes nothing,
	// or any project could stop the mail of an owner who took the record
	// down.
	if len(holders) > 0 && !res.Ownership {
		return response.Conflict(c, zoneTaken)
	}

	for _, holder := range holders {
		stands, err := CheckOwnership(ctx, h.lookup(), holder)
		if err != nil {
			return noAnswer(c, d, err)
		}

		if stands {
			return response.Conflict(c, zoneTaken)
		}
	}

	now := time.Now().UTC()

	// Mint the signing key the moment ownership is proven, not when
	// the operator asks for it. The public half is useless to anyone
	// else and the private half never leaves the database, so there is
	// nothing to weigh against having the record ready to publish on
	// the same screen that just went green.
	minted := false
	if res.Ownership && d.DKIMPrivateKey == "" {
		priv, pub, err := dkim.GenerateKey()
		if err != nil {
			return response.Internal(c, err)
		}

		d.DKIMSelector = dkim.DefaultSelector
		d.DKIMPrivateKey = priv
		d.DKIMPublicKey = pub
		minted = true
		// The record cannot possibly be published yet, so do not let
		// the check that just ran say otherwise.
		res.DKIM = false
	}

	d.Verified = res.Ownership
	if res.Ownership {
		d.VerifiedAt = &now
	}

	rotated := cutOver(d, res)
	d.SPFVerified = res.SPF
	d.DKIMVerified = res.DKIM || rotated
	d.DMARCVerified = res.DMARC
	d.CheckedAt = &now

	if !d.Verified {
		if err := h.Runtime.Store.Domain.Put(c.Context(), d); err != nil {
			return response.Internal(c, err)
		}

		return response.Success(c, h.domainPayload(d))
	}

	taken, err := h.Runtime.Store.Domain.VerifyOwned(c.Context(), d, holders)
	switch {
	case errors.Is(err, ErrZoneTaken):
		return response.Conflict(c, zoneTaken)
	case errors.Is(err, sql.ErrNoRows):
		return response.NotFound(c, "domain not found")
	case err != nil:
		return response.Internal(c, err)
	}

	for _, t := range taken {
		slog.Warn("domains: verification moved to the project that proved the zone",
			"domain", t.Domain, "from_project_id", t.ProjectID, "to_project_id", d.ProjectID, "proved", d.Domain)
		h.tellLoser(c.Context(), t)
	}

	if minted {
		slog.Info("domains: dkim key generated",
			"domain", d.Domain, "project_id", d.ProjectID, "selector", d.DKIMSelector)
	}

	if rotated {
		slog.Info("domains: dkim key rotated",
			"domain", d.Domain, "project_id", d.ProjectID, "selector", d.DKIMSelector)
	}

	return response.Success(c, h.domainPayload(d))
}

// tellLoser records in the losing project that a domain left it, which
// also mails its owners, and raises it in its console. Neither says who
// took the domain: that is another project's business.
func (h *Handler) tellLoser(ctx context.Context, lost *dmodel.Domain) {
	h.Runtime.Audit.Record(&amodel.Event{
		Category:  amodel.CategoryProject,
		Type:      amodel.TypeDomainLost,
		ProjectID: lost.ProjectID,
		Detail:    lost.Domain + " - its ownership record was gone and another project proved the zone",
	})

	// Console only, since the audit event is what mails. The name stays
	// out of it: reading a domain takes domains:read, and a notification
	// takes only notifications:read.
	h.Runtime.Notify.RaiseInConsole(ctx, &nmodel.Notification{
		ProjectID: lost.ProjectID,
		Type:      nmodel.TypeDomainLost,
		Severity:  nmodel.SeverityError,
		Title:     "Another project took over a sending domain",
		Body:      "Its ownership record was gone from DNS. Open Domains to see which one is no longer verified.",
		Link:      "/domains",
		DedupeKey: "domain_lost:" + lost.ID + ":" + strconv.FormatInt(time.Now().Unix(), 10),
	})
}

// noAnswer refuses a verification DNS did not answer for.
func noAnswer(c fiber.Ctx, d *dmodel.Domain, err error) error {
	slog.Warn("domains: verify got no answer from dns",
		"domain", d.Domain, "project_id", d.ProjectID, "err", err)

	return response.Unavailable(c, "DNS did not answer for this domain, so nothing was changed. Try again in a few minutes")
}

// cutOver makes the pending key the signing key once its record is
// published, and reports whether it did. The old record can come
// down once mail signed under it has been delivered.
func cutOver(d *dmodel.Domain, res CheckResult) bool {
	if !d.Rotating() || !res.DKIMNext {
		return false
	}

	d.DKIMSelector, d.DKIMPrivateKey, d.DKIMPublicKey = d.DKIMNextSelector, d.DKIMNextPrivateKey, d.DKIMNextPublicKey
	d.DKIMNextSelector, d.DKIMNextPrivateKey, d.DKIMNextPublicKey = "", "", ""

	return true
}

// RotateDKIM serves POST /api/v1/domains/:id/dkim/rotate: mints the
// next keypair under the other selector. Signing stays on the current
// key until verify sees the new record. Calling it again replaces a
// pending key that was never published.
func (h *Handler) RotateDKIM(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	d, err := h.Runtime.Store.Domain.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if d == nil {
		return response.NotFound(c, "domain not found")
	}

	if !d.CanSign() {
		return response.Conflict(c, "the domain has no signing key to rotate - verify ownership first")
	}

	priv, pub, err := dkim.GenerateKey()
	if err != nil {
		return response.Internal(c, err)
	}

	d.DKIMNextSelector = dkim.NextSelector(d.DKIMSelector)
	d.DKIMNextPrivateKey = priv
	d.DKIMNextPublicKey = pub
	if err := h.Runtime.Store.Domain.Put(c.Context(), d); err != nil {
		return response.Internal(c, err)
	}

	slog.Info("domains: dkim rotation started",
		"domain", d.Domain, "project_id", d.ProjectID, "selector", d.DKIMNextSelector)

	return response.Success(c, h.domainPayload(d))
}

// CancelDKIMRotation serves DELETE /api/v1/domains/:id/dkim/rotate:
// discards a pending key. The current key is untouched.
func (h *Handler) CancelDKIMRotation(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	d, err := h.Runtime.Store.Domain.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if d == nil {
		return response.NotFound(c, "domain not found")
	}

	if !d.Rotating() {
		return response.Conflict(c, "no rotation is pending")
	}

	d.DKIMNextSelector, d.DKIMNextPrivateKey, d.DKIMNextPublicKey = "", "", ""
	if err := h.Runtime.Store.Domain.Put(c.Context(), d); err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, h.domainPayload(d))
}

// Delete serves DELETE /api/v1/domains/:id.
func (h *Handler) Delete(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	d, err := h.Runtime.Store.Domain.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if d == nil {
		return response.NotFound(c, "domain not found")
	}

	if err := h.Runtime.Store.Domain.Delete(c.Context(), rc.Project.ID, d.ID); err != nil {
		return response.Internal(c, err)
	}

	return response.NoContent(c)
}

// domainPayload is the response shape for a single domain: the row plus
// every DNS record the operator needs, each with its current state.
func (h *Handler) domainPayload(d *dmodel.Domain) DetailResponse {
	return DetailResponse{
		Domain:     d,
		DNSRecords: Records(d, h.Runtime.Config.Sending.SPFInclude),
	}
}

func userID(rc *domain.RequestContext) string {
	if rc.User != nil {
		return rc.User.ID
	}

	return ""
}
