// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package user

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/paging"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/domain"
	amodel "github.com/yousysadmin/mailyard/internal/models/audit"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// Handler owns the /api/users CRUD surface. All routes are mounted
// behind requireAuth + requireAdmin (see server/routes.go), so by the
// time a handler runs the caller is an authenticated admin - the
// only per-handler checks left are the self-lockout guards.
type Handler struct {
	Runtime *env.Runtime
}

// flag reads a three-state filter: absent leaves the column alone.
func flag(raw, name string) (*bool, error) {
	switch raw {
	case "":
		return nil, nil
	case "true":
		return new(true), nil
	case "false":
		return new(false), nil
	}

	return nil, errors.New(name + " must be true or false")
}

// List returns every user, oldest first. Always an array ("users": []),
// never null, so the SPA can .map() without a guard.
func (h *Handler) List(c fiber.Ctx) error {
	// One whole address is a lookup through the login key, answered in
	// the list's shape so a client keeps one code path.
	if email := paging.Search(c, "email"); email != "" {
		u, err := h.Runtime.Store.User.Get(c.Context(), strings.ToLower(email))
		if err != nil {
			return response.Internal(c, err)
		}

		out := ListResponse{Users: []*usermodel.User{}}
		if u != nil {
			out.Users, out.Total = append(out.Users, u), 1
		}

		return response.Success(c, out)
	}

	pg := paging.Optional(c)
	f := store.UserFilter{Query: paging.Search(c, "q"), Limit: pg.Limit, Offset: pg.Offset}

	var err error
	if f.Admin, err = flag(c.Query("admin"), "admin"); err != nil {
		return response.BadRequest(c, err.Error())
	}

	if f.Disabled, err = flag(c.Query("disabled"), "disabled"); err != nil {
		return response.BadRequest(c, err.Error())
	}

	users, total, err := h.Runtime.Store.User.Find(c.Context(), f)
	if err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, ListResponse{Users: users, Total: total})
}

// Get returns a single user by id.
func (h *Handler) Get(c fiber.Ctx) error {
	u, err := h.Runtime.Store.User.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	return response.Success(c, UserResponse{User: u})
}

// Create adds a user. Duplicate emails are rejected with 409 so the
// SPA can point at the field instead of showing a generic failure.
func (h *Handler) Create(c fiber.Ctx) error {
	in, resp, ok := validation.Bind[createInput](c)
	if !ok {
		return resp
	}

	existing, err := h.Runtime.Store.User.Get(c.Context(), in.Email)
	if err != nil {
		return response.Internal(c, err)
	}

	if existing != nil {
		return response.Conflict(c, "a user with this email already exists")
	}

	// Admin-created accounts are verified by fiat - the admin typed
	// the address on purpose, there is no stranger to gate.
	//
	// AccountLocal even when no password is supplied: an admin adding
	// somebody here is creating an ordinary account on this install,
	// and it is the identity provider that mints AccountOIDC, on its
	// own path. Reading this as "managed elsewhere" would leave the
	// person unable to change their own password afterwards.
	u := &usermodel.User{
		ID:            ids.New(),
		Email:         in.Email,
		AccountType:   usermodel.AccountLocal,
		Admin:         in.Admin,
		EmailVerified: true,
		EmailProven:   true,
	}
	if in.Password != "" {
		hash, err := authenticator.HashPassword(in.Password)
		if err != nil {
			return response.Internal(c, err)
		}

		u.PasswordHash = hash
	}

	if err := h.Runtime.Store.User.Put(c.Context(), u); err != nil {
		return response.Internal(c, err)
	}

	return response.Created(c, UserResponse{User: u})
}

// Update patches a user. Self-edits are limited to email + password:
// changing your own admin / disabled flags is refused so
// an admin can't demote or lock out the account they're driving with.
func (h *Handler) Update(c fiber.Ctx) error {
	in, resp, ok := validation.Bind[updateInput](c)
	if !ok {
		return resp
	}

	u, err := h.Runtime.Store.User.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	if isSelf(c, u.ID) && (in.Admin != nil || in.Disabled != nil) {
		return response.Forbidden(c, "cannot change your own admin or disabled flags")
	}

	// Reclaiming removes the second factor without a code, so it is
	// refused on yourself for the reason ResetTOTP is.
	if isSelf(c, u.ID) && in.EmailProven != nil {
		return response.Forbidden(c, "cannot change whether your own address is proven")
	}

	emailChanged := in.Email != "" && in.Email != u.Email
	if emailChanged {
		other, err := h.Runtime.Store.User.Get(c.Context(), in.Email)
		if err != nil {
			return response.Internal(c, err)
		}

		if other != nil {
			return response.Conflict(c, "a user with this email already exists")
		}

		u.Email = in.Email
	}

	if in.Password != "" {
		hash, err := authenticator.HashPassword(in.Password)
		if err != nil {
			return response.Internal(c, err)
		}

		u.PasswordHash = hash
	}

	// Read before the flags move: this is the fact the guarded write
	// below is chosen on.
	wasAdmin := u.Admin && !u.Disabled
	wasDisabled := u.Disabled
	if in.Admin != nil {
		u.Admin = *in.Admin
	}

	if in.Disabled != nil {
		u.Disabled = *in.Disabled
	}

	if in.EmailVerified != nil {
		u.EmailVerified = *in.EmailVerified
	}

	// TRUE is not written with the row. It hands the account over, which
	// is Reclaim's to do in one step below.
	reclaim := in.EmailProven != nil && *in.EmailProven && !u.EmailProven
	if in.EmailProven != nil && !*in.EmailProven {
		u.EmailProven = false
	}

	// Put, deliberately: this is the administrator's editor for the whole
	// row, every column it writes is a field on that form, and
	// last-writer-wins between two administrators editing one account is
	// what an editor means. The targeted UPDATEs are for the paths that
	// touch one fact as a side effect of doing something else - a
	// password reset, a second-factor enrolment - where rewriting
	// `disabled` is nobody's intention. The remaining exposure here is
	// narrow and known: an admin saving this form at the instant the
	// account owner enrols a second factor writes the pre-enrolment totp
	// columns back.
	//
	// A change that demotes or disables an administrator goes through
	// the guarded write, which locks the administrators and refuses to
	// leave none.
	if wasAdmin && (!u.Admin || u.Disabled) {
		if err := h.Runtime.Store.User.PutKeepingAnAdmin(c.Context(), u); errors.Is(err, ErrLastAdmin) {
			return response.Conflict(c, "this is the last enabled administrator - promote somebody else first")
		} else if err != nil {
			return response.Internal(c, err)
		}
	} else if err := h.Runtime.Store.User.Put(c.Context(), u); err != nil {
		return response.Internal(c, err)
	}

	if reclaim {
		// The password in this request, or none: the stored one was
		// chosen by whoever registered the address.
		hash := ""
		if in.Password != "" {
			hash = u.PasswordHash
		}

		if reclaim, err = h.Runtime.Store.User.Reclaim(c.Context(), u.ID, hash); err != nil {
			return response.Internal(c, err)
		}
	}

	if reclaim {
		slog.Info("users: account reclaimed", "user_id", u.ID)
		h.auditAdminAct(c, amodel.TypeAccountReclaimed, "address of "+u.Email+
			" marked as proven by admin, earlier password, passkeys and second factor removed")

		if u, err = h.Runtime.Store.User.GetByID(c.Context(), u.ID); err != nil {
			return response.Internal(c, err)
		}

		if u == nil {
			return response.NotFound(c, "user not found")
		}
	}

	// An administrator setting a password evicts whoever was using the
	// old one, exactly as the two self-service paths do. This is the
	// path an admin reaches for when an account is compromised, and
	// disabling the account is immediate (stampSession re-reads the row
	// per request), so the two controls used together must both take
	// effect at once: the intruder's cookie and any reset link already
	// mailed go with the old password.
	//
	// Disabling ends the sessions too, so enabling the account again does
	// not bring back whoever was signed in.
	if in.Password != "" || reclaim || (u.Disabled && !wasDisabled) {
		if _, err := h.Runtime.Store.Session.RevokeAllForUser(c.Context(), u.ID); err != nil {
			slog.Warn("users: revoking sessions after an admin update failed",
				"user_id", u.ID, "err", err)
		}

		h.Runtime.Sessions.InvalidateAll()
	}

	// A mailed link names the account, not the address it went to. Left
	// alive across an address change, a link in the OLD mailbox still
	// sets the password.
	if in.Password != "" || reclaim || emailChanged {
		if err := h.Runtime.Store.PasswordReset.InvalidateForUser(c.Context(), u.ID, time.Now().UTC()); err != nil {
			slog.Warn("users: invalidating reset tokens after an admin update failed",
				"user_id", u.ID, "err", err)
		}
	}

	if emailChanged {
		if err := h.Runtime.Store.SignupVerify.InvalidateForUser(c.Context(), u.ID, time.Now().UTC()); err != nil {
			slog.Warn("users: invalidating confirmation links after an address change failed",
				"user_id", u.ID, "err", err)
		}
	}

	return response.Success(c, UserResponse{User: u})
}

// Delete removes a user by id. Deleting yourself is refused (lockout
// guard) - deleting a missing id is a 404 so a double-click in the UI
// surfaces as "already gone" rather than silent success. Deleting the
// last enabled administrator is refused the way demoting one is: the
// outcome is the same installation nobody can administer.
func (h *Handler) Delete(c fiber.Ctx) error {
	id := c.Params("id")
	if isSelf(c, id) {
		return response.Forbidden(c, "cannot delete your own account")
	}

	u, err := h.Runtime.Store.User.GetByID(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	// A project whose only owner is gone can never be given away or shut
	// down, the same reason the last owner cannot leave it.
	sole, err := h.soleOwnerOf(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if len(sole) > 0 {
		return response.Conflict(c, "this account is the only owner of "+strings.Join(sole, ", ")+
			" - make somebody else an owner there, or delete the project, first")
	}

	if err := h.Runtime.Store.User.DeleteKeepingAnAdmin(c.Context(), id); errors.Is(err, ErrLastAdmin) {
		return response.Conflict(c, "this is the last enabled administrator - promote somebody else first")
	} else if err != nil {
		return response.Internal(c, err)
	}

	return response.NoContent(c)
}

// soleOwnerOf names the projects the account owns alone.
func (h *Handler) soleOwnerOf(ctx context.Context, userID string) ([]string, error) {
	mine, err := h.Runtime.Store.Project.MembershipsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}

	var out []string
	for _, m := range mine {
		if !m.Owner {
			continue
		}

		members, err := h.Runtime.Store.Project.ListMembers(ctx, m.ProjectID)
		if err != nil {
			return nil, err
		}

		others := slices.ContainsFunc(members, func(o *projmodel.Member) bool {
			return o.Owner && o.UserID != userID
		})
		if others {
			continue
		}

		name := m.ProjectID
		if p, err := h.Runtime.Store.Project.Get(ctx, m.ProjectID); err == nil && p != nil {
			name = p.Name
		}

		out = append(out, name)
	}

	return out, nil
}

// endSessions revokes every session of the account: a reset of a
// second factor must not leave a hijacker signed in.
func (h *Handler) endSessions(ctx context.Context, userID, why string) {
	if _, err := h.Runtime.Store.Session.RevokeAllForUser(ctx, userID); err != nil {
		slog.Warn("users: revoking sessions failed", "user_id", userID, "after", why, "err", err)
	}

	h.Runtime.Sessions.InvalidateAll()
}

// ResetTOTP removes a user's second factor, for the operator whose
// user lost their phone. Refused on your own account: the self-service
// path (profile, 2FA disable) proves possession with a code, and this
// endpoint deliberately does not - allowing it on yourself would turn
// any hijacked admin session into a 2FA bypass for that admin.
func (h *Handler) ResetTOTP(c fiber.Ctx) error {
	id := c.Params("id")
	if isSelf(c, id) {
		return response.Forbidden(c, "disable your own 2FA from your profile, with a code")
	}

	u, err := h.Runtime.Store.User.GetByID(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	if !u.TOTPEnabled && u.TOTPSecret == "" {
		return response.BadRequest(c, "two-factor auth is not enabled for this user")
	}

	u.TOTPSecret = ""
	u.TOTPEnabled = false

	// SetTOTP, not Put. Clearing somebody's second factor is not a
	// statement about the rest of their account, and Put would have
	// written every other column from a read taken moments earlier -
	// including `disabled`, which is exactly what an administrator may be
	// setting at the same time on a compromised account.
	if err := h.Runtime.Store.User.SetTOTP(c.Context(), u.ID, "", false); err != nil {
		return response.Internal(c, err)
	}

	h.endSessions(c.Context(), u.ID, "second factor reset")

	if err := h.Runtime.Store.User.DeleteRecoveryCodes(c.Context(), u.ID); err != nil {
		return response.Internal(c, err)
	}

	rc := domain.GetRequestContext(c)
	ev := &amodel.Event{
		Type:   amodel.TypeTOTPReset,
		Status: fiber.StatusOK,
		Detail: "2FA reset by admin for " + u.Email,
	}
	ev.ActorID, ev.ActorEmail = rc.Actor()

	h.Runtime.Audit.Security(c, ev)

	return response.Success(c, UserResponse{User: u})
}

// ResetPasskeys clears every passkey on an account, for the operator
// whose user lost the device that held the only one.
//
// Refused on your own account, exactly as ResetTOTP is: removing a
// passkey from the profile asks for the account password, and this
// endpoint deliberately does not, so allowing it on yourself would let
// a hijacked admin session strip the phishing-resistant factor off the
// admin it hijacked.
func (h *Handler) ResetPasskeys(c fiber.Ctx) error {
	id := c.Params("id")
	if isSelf(c, id) {
		return response.Forbidden(c, "remove your own passkeys from your profile, with your password")
	}

	u, err := h.Runtime.Store.User.GetByID(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	n, err := h.Runtime.Store.Passkey.DeleteAllForUser(c.Context(), u.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	if n == 0 {
		return response.BadRequest(c, "this user has no passkeys")
	}

	h.endSessions(c.Context(), u.ID, "passkeys reset")

	rc := domain.GetRequestContext(c)
	ev := &amodel.Event{
		Type:   amodel.TypePasskeyReset,
		Status: fiber.StatusOK,
		Detail: "passkeys reset by admin for " + u.Email,
	}
	ev.ActorID, ev.ActorEmail = rc.Actor()

	h.Runtime.Audit.Security(c, ev)

	return response.Success(c, PasskeyResetResponse{Removed: n})
}

// Identities lists the identity provider accounts bound to a user, so an
// administrator can see who a provider sign-in opens this account for.
func (h *Handler) Identities(c fiber.Ctx) error {
	u, err := h.Runtime.Store.User.GetByID(c.Context(), c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	bound, err := h.Runtime.Store.OAuthIdentity.ListForUser(c.Context(), u.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	providers, err := h.Runtime.Store.OAuthProvider.List(c.Context())
	if err != nil {
		return response.Internal(c, err)
	}

	names := make(map[string]string, len(providers))
	for _, p := range providers {
		names[p.ID] = p.Name
	}

	out := make([]LinkedIdentity, 0, len(bound))
	for _, id := range bound {
		out = append(out, LinkedIdentity{
			ProviderID:   id.ProviderID,
			ProviderName: names[id.ProviderID],
			Subject:      id.Subject,
			Email:        id.Email,
			CreatedAt:    id.CreatedAt,
			LastLoginAt:  id.LastLoginAt,
		})
	}

	return response.Success(c, IdentitiesResponse{Identities: out})
}

// UnlinkIdentity removes an account's connection to one identity
// provider, for a person the provider has given a new subject. The next
// sign-in there with the account's address links again, so its sessions
// end here and it is refused on yourself, as the other resets are.
func (h *Handler) UnlinkIdentity(c fiber.Ctx) error {
	id := c.Params("id")
	if isSelf(c, id) {
		return response.Forbidden(c, "cannot unlink your own identity, ask another administrator")
	}

	u, err := h.Runtime.Store.User.GetByID(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	providerID := c.Params("providerId")
	removed, err := h.Runtime.Store.OAuthIdentity.Unlink(c.Context(), u.ID, providerID)
	if err != nil {
		return response.Internal(c, err)
	}

	if !removed {
		return response.NotFound(c, "this user has no identity at that provider")
	}

	h.endSessions(c.Context(), u.ID, "identity unlinked")
	h.auditAdminAct(c, amodel.TypeIdentityUnlinked, "identity at provider "+providerID+" unlinked by admin for "+u.Email)

	return response.NoContent(c)
}

// auditAdminAct records what an administrator did to another account.
func (h *Handler) auditAdminAct(c fiber.Ctx, evType, detail string) {
	ev := &amodel.Event{Type: evType, Status: fiber.StatusOK, Detail: detail}
	ev.ActorID, ev.ActorEmail = domain.GetRequestContext(c).Actor()

	h.Runtime.Audit.Security(c, ev)
}

// RevokeSessions kills every session the user holds. Allowed on
// yourself - it is explicit, and signing yourself out everywhere is a
// legitimate thing to want.
func (h *Handler) RevokeSessions(c fiber.Ctx) error {
	id := c.Params("id")
	u, err := h.Runtime.Store.User.GetByID(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	n, err := h.Runtime.Store.Session.RevokeAllForUser(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	// The blanket invalidation makes this node consistent immediately.
	// Other nodes converge within the cache TTL.
	h.Runtime.Sessions.InvalidateAll()

	rc := domain.GetRequestContext(c)
	ev := &amodel.Event{
		Type:   amodel.TypeSessionRevoked,
		Status: fiber.StatusOK,
		Detail: "all sessions revoked by admin for " + u.Email,
	}
	ev.ActorID, ev.ActorEmail = rc.Actor()

	h.Runtime.Audit.Security(c, ev)

	return response.Success(c, RevokedResponse{Revoked: n})
}

// Projects lists every project the user is a member of, so an
// admin can see what an account touches before disabling or deleting it.
func (h *Handler) Projects(c fiber.Ctx) error {
	id := c.Params("id")
	u, err := h.Runtime.Store.User.GetByID(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if u == nil {
		return response.NotFound(c, "user not found")
	}

	proj, err := h.Runtime.Store.Project.ListForUser(c.Context(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if proj == nil {
		proj = []*projmodel.Project{}
	}

	return response.Success(c, ProjectsResponse{Projects: proj})
}

// isSelf reports whether id is the authenticated caller. False when
// there's no resolved user (auth disabled) - with no session there's
// no account to lock out.
func isSelf(c fiber.Ctx, id string) bool {
	rc := domain.GetRequestContext(c)

	return rc != nil && rc.User != nil && rc.User.ID == id
}
