// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package auth

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/yousysadmin/mailyard/internal/core/clientip"
	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/iplimit"

	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/memo"
	coreoidc "github.com/yousysadmin/mailyard/internal/core/oidc"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/domain"
	amodel "github.com/yousysadmin/mailyard/internal/models/audit"
	sessmodel "github.com/yousysadmin/mailyard/internal/models/session"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// Handler owns the /app/api/auth surface: sign-in and sign-out,
// registration and its verification mail, password reset, passkeys,
// TOTP, OIDC start and callback, and the caller's own sessions.
//
// Session-only by construction - none of it is reachable with an API
// key, because none of it is an operation a machine performs.
type Handler struct {
	Runtime *env.Runtime

	// providers memoizes the login page's provider list - see Info.
	// Built once, through providersOnce, because Info is open and its
	// first requests arrive together.
	providers     *memo.Value[[]LoginProvider]
	providersOnce sync.Once

	// addressFailures remembers which addresses failed a password for
	// which account inside the lockout window - see chargeAddress.
	// lockedAdmissions counts the fresh addresses a locked account has
	// admitted - see admitWhileLocked.
	addressFailures  *iplimit.Limiter
	lockedAdmissions *iplimit.Limiter
	addressOnce      sync.Once
}

// infoMemo is how long the provider list stands. Five seconds keeps
// "an operator who just enabled a provider sees the button on the next
// refresh" true to within a breath, and makes a flood of this open
// endpoint cost the database one query per five seconds rather than
// one per request.
const infoMemo = 5 * time.Second

// Login validates email + password against the users table, sets the
// session cookie, and returns the public user record.
// Uniform error for missing user / wrong password / disabled account so the
// response never leaks which leg failed.
func (h *Handler) Login(c fiber.Ctx) error {
	if !h.Runtime.Config.Auth.Local.Enabled {
		return response.BadRequest(c, "local login is disabled")
	}

	in, resp, ok := validation.Bind[loginInput](c)
	if !ok {
		return resp
	}

	// Every refusal below answers no sooner than loginFailureFloor
	// after this, so the legs cannot be told apart by timing.
	start := time.Now()

	u, err := h.Runtime.Store.User.Get(c.Context(), in.Email)
	if err != nil {
		return response.Internal(c, err)
	}

	// Run the bcrypt verify on every leg (including unknown email or
	// disabled account) so response timing does not leak which leg failed.
	// The dummy verify is a real cost-12 bcrypt over an unguessable secret -
	// it consumes the same time as the real path and always returns false.
	if u == nil || u.Disabled {
		_ = authenticator.VerifyDummyPassword(in.Password)
		h.recordLoginFailure(c, u, in.Email, "unknown or disabled account")

		return refuseLogin(c, start)
	}

	// A locked account answers like a wrong password, and BEFORE the
	// password is looked at, so a right guess during the lockout learns
	// nothing. The dummy verify keeps the timing of the other legs.
	//
	// The lock is held against the addresses that earned it: one that
	// has not failed a password for this account is admitted to one
	// attempt, and a wrong one puts it under the lock too. Keyed on
	// the account alone it is a denial of service against any known
	// address. The fresh addresses a locked account admits are capped
	// in turn, or a guess spread over many addresses would never meet
	// a lock at all.
	//
	// The attempt is counted, against the account and the address, before
	// the password is evaluated and given back when it was right. Counted
	// afterwards, a burst is evaluated whole.
	ip := clientip.From(c)
	fresh := h.chargeAddress(u.ID, ip)
	reserved, last := h.reservePassword(c.Context(), u.ID)
	if !reserved && (!fresh || !h.admitWhileLocked(u.ID)) {
		if fresh {
			h.refundAddress(u.ID, ip)
		}

		_ = authenticator.VerifyDummyPassword(in.Password)
		h.recordLoginFailure(c, u, in.Email, "account locked")

		return refuseLogin(c, start)
	}

	if !authenticator.VerifyPassword(u.PasswordHash, in.Password) {
		h.recordLoginFailure(c, u, in.Email, "wrong password")
		if last {
			warnPasswordLocked(u.ID)
		}

		return refuseLogin(c, start)
	}

	if fresh {
		h.refundAddress(u.ID, ip)
	}

	h.clearPasswordFailures(c.Context(), u.ID)

	// Signup verification. Checked only after the password, so the
	// flag leaks nothing to someone guessing credentials. The refusal
	// stands even if system mail has since been switched off - the
	// resend endpoint explains, and an admin can mark the account
	// verified by hand - because letting a config toggle silently
	// admit every pending stranger would be worse.
	if !u.EmailVerified {
		return c.Status(fiber.StatusUnauthorized).JSON(LoginChallenge{
			Error:                "confirm your email address first - check your mailbox for the link",
			RequiresVerification: true,
		})
	}

	// Second factor. The password already checked out, so telling the
	// client 2FA is required leaks nothing an attacker with valid
	// credentials would not learn on the next step anyway.
	if u.TOTPEnabled {
		if in.TOTPCode == "" {
			return c.Status(fiber.StatusUnauthorized).JSON(LoginChallenge{
				Error:       "two-factor code required",
				Requires2FA: true,
			})
		}

		if !h.consumeSecondFactor(c, u, in.TOTPCode) {
			h.recordLoginFailure(c, u, in.Email, "wrong two-factor code")

			return response.Unauthorized(c, "invalid credentials")
		}
	}

	opened, err := h.startSession(c, u, "")
	if err != nil {
		return response.Internal(c, err)
	}

	if !opened {
		h.recordLoginFailure(c, u, in.Email, credentialsChanged)

		return refuseLogin(c, start)
	}

	if err := h.Runtime.Store.User.TouchLastLogin(c.Context(), u.Email); err != nil {
		slog.Warn("auth: touch last login failed", "user_id", u.ID, "err", err)
	}

	// No project is minted here, or anywhere else. Creating one per
	// sign-in leaves a shared deployment collecting an empty tenant per
	// account on top of the project its members were invited into.
	// Belonging to no project is an ordinary state, and the console
	// answers it with the projects page and a create button.
	slog.Info("auth: login", "user_id", u.ID)
	h.Runtime.Audit.Security(c, &amodel.Event{
		Type:       amodel.TypeLoginSucceeded,
		ActorID:    u.ID,
		ActorEmail: u.Email,
		Status:     fiber.StatusOK,
	})

	return response.Success(c, UserResponse{User: u})
}

// Register creates an account from the public signup form and signs
// it in. The route only exists when auth.registration_enabled is set
// (routes.go), so with the default config this surface is absent, not
// merely refused.
//
// The duplicate-email answer is a deliberate enumeration trade-off:
// unlike password reset, a signup form that silently succeeds against
// an existing address strands the person on a login they cannot pass.
// The login-tier rate limit on the route is what keeps the oracle slow.
func (h *Handler) Register(c fiber.Ctx) error {
	in, resp, ok := validation.Bind[registerInput](c)
	if !ok {
		return resp
	}

	existing, err := h.Runtime.Store.User.Get(c.Context(), in.Email)
	if err != nil {
		return response.Internal(c, err)
	}

	if existing != nil {
		return response.Conflict(c, "an account with this email already exists")
	}

	hash, err := authenticator.HashPassword(in.Password)
	if err != nil {
		return response.Internal(c, err)
	}

	// Verification is possible only when the install can send mail.
	// Without system mail the account is live immediately - the old
	// behavior - because a gate nobody can pass is a lockout, not a
	// check. Its address is unproven all the same, so no identity
	// provider sign-in is linked to it.
	needsVerify := h.Runtime.SystemMail.Enabled()
	u := &usermodel.User{
		ID:            ids.New(),
		Email:         in.Email,
		AccountType:   usermodel.AccountLocal,
		PasswordHash:  hash,
		EmailVerified: !needsVerify,
	}
	if err := h.Runtime.Store.User.Put(c.Context(), u); err != nil {
		return response.Internal(c, err)
	}

	// No project here either. A self-registered account belongs to
	// nothing until somebody invites it or it creates one, which is
	// what the projects page is for.
	slog.Info("auth: registered", "user_id", u.ID, "verification_required", needsVerify)
	h.Runtime.Audit.Security(c, &amodel.Event{
		Type:       amodel.TypeRegistered,
		ActorID:    u.ID,
		ActorEmail: u.Email,
		Status:     fiber.StatusCreated,
	})

	if needsVerify {
		if _, err := h.sendVerificationMail(c.Context(), u, clientip.From(c)); err != nil {
			return response.Internal(c, err)
		}

		// No session: the mailbox has to answer first, and confirming
		// it does not sign the account in either.
		return response.Created(c, RegisterPendingResponse{
			VerificationRequired: true,
			Message:              "Check your mailbox for a confirmation link to finish signing up.",
		})
	}

	// Sign the account in right away. The form collected the password
	// seconds ago - bouncing to the login page to retype it would be pure ceremony.
	opened, err := h.startSession(c, u, "")
	if err != nil {
		return response.Internal(c, err)
	}

	if !opened {
		return response.Unauthorized(c, "the account was changed while it was being created, sign in to continue")
	}

	if err := h.Runtime.Store.User.TouchLastLogin(c.Context(), u.Email); err != nil {
		slog.Warn("auth: touch last login failed", "user_id", u.ID, "err", err)
	}

	return response.Created(c, UserResponse{User: u})
}

// Logout revokes the session row and clears the cookie.
//
// Both halves matter. Clearing the cookie alone would leave the token
// usable by anyone who had already copied it, because the JWT itself
// stays signed and unexpired - revoking the row named by its jti is
// what actually ends the session, and rt.Sessions.Invalidate makes
// this node agree immediately instead of within the cache TTL.
func (h *Handler) Logout(c fiber.Ctx) error {
	// Deliberately not behind requireAuth: signing out must succeed
	// even when the session has already expired or been revoked
	// elsewhere, otherwise the console can get stuck holding a dead
	// cookie it cannot clear. So the handler resolves the session
	// itself instead of reading it from the request context.
	if sess, email := h.currentSession(c); sess != nil {
		if _, err := h.Runtime.Store.Session.Revoke(c.Context(), sess.UserID, sess.ID); err != nil {
			slog.Warn("auth: revoking session on logout failed", "session_id", sess.ID, "err", err)
		}

		h.Runtime.Sessions.Invalidate(sess.ID)
		h.Runtime.Audit.Security(c, &amodel.Event{
			Type:       amodel.TypeLogout,
			ActorID:    sess.UserID,
			ActorEmail: email,
			Status:     fiber.StatusNoContent,
		})
	}

	clearSessionCookies(c, h.Runtime)

	return response.NoContent(c)
}

// currentSession resolves the session behind the request's own
// bearer token or cookie, the bearer first: a request naming one is
// judged on it and never on the ambient cookie, the same order the
// gates use, since the cross-site check exempts a request on the
// strength of its bearer. Returns nil for anything unusable - a
// logout with no valid token still clears the cookie and succeeds.
func (h *Handler) currentSession(c fiber.Ctx) (*sessmodel.Session, string) {
	raw, ok := strings.CutPrefix(c.Get(fiber.HeaderAuthorization), "Bearer ")
	if !ok {
		raw = SessionCookieValue(c, h.Runtime)
	}

	if raw == "" {
		return nil, ""
	}

	claims, err := authenticator.ParseToken(
		crypto.DeriveKey(h.Runtime.Config.Auth.JWTSecret, crypto.KeySession), raw)
	if err != nil || claims.SessionID == "" {
		return nil, ""
	}

	sess, err := h.Runtime.Store.Session.Get(c.Context(), claims.SessionID)
	if err != nil || sess == nil {
		return nil, ""
	}

	return sess, claims.Email
}

// recordLoginFailure files a failed sign-in. This is the one place
// the trail records a rejected request: for authentication, the
// failure IS the event an operator needs to see. The address is
// recorded even when no account matches - a burst against unknown
// addresses is exactly the pattern worth spotting.
// loginMaxFailures wrong passwords in a row lock sign-in for
// loginLockout. Ten is more than a person mistypes and turns a
// dictionary into years. The per-IP limiter bounds one address, this
// bounds one account - a guess spread over many addresses walks past
// the first and meets the second.
const (
	loginMaxFailures = 10
	loginLockout     = 15 * time.Minute
)

// reservePassword counts one password attempt on the account before it
// is evaluated. reserved is false while the account is locked, last says
// a wrong password to this attempt leaves it locked. A store error
// counts as locked: failing open here is what the lockout exists to not
// do.
func (h *Handler) reservePassword(ctx context.Context, userID string) (reserved, last bool) {
	reserved, last, err := h.Runtime.Store.User.ReserveLoginAttempt(ctx, userID, loginMaxFailures, loginLockout)
	if err != nil {
		slog.Error("auth: login attempt count failed", "user_id", userID, "err", err)

		return false, false
	}

	if !reserved {
		slog.Warn("auth: account is locked for sign-in", "user_id", userID)
	}

	return reserved, last
}

// warnPasswordLocked logs the wrong password that locked the account.
func warnPasswordLocked(userID string) {
	slog.Warn("auth: account locked after repeated wrong passwords",
		"user_id", userID, "failures", loginMaxFailures, "for", loginLockout)
}

// chargeAddress records one password attempt from ip for the account
// and reports whether ip had none standing against it inside the lockout
// window. A right password gives the charge back through refundAddress,
// so what stays is the addresses that failed. Per process, like every
// limiter here.
func (h *Handler) chargeAddress(userID, ip string) bool {
	h.limiters()

	return h.addressFailures.Allow(userID + "|" + clientip.Subscriber(ip))
}

// refundAddress takes back a charge that chargeAddress reported true
// for.
func (h *Handler) refundAddress(userID, ip string) {
	h.limiters()
	h.addressFailures.Refund(userID + "|" + clientip.Subscriber(ip))
}

// admitWhileLocked spends one of the fresh-address attempts a locked
// account allows per lockout window, and reports whether one was left.
func (h *Handler) admitWhileLocked(userID string) bool {
	h.limiters()

	return h.lockedAdmissions.Allow(userID)
}

// limiters builds the address memory on first use, because the handler
// is a literal.
func (h *Handler) limiters() {
	h.addressOnce.Do(func() {
		h.addressFailures = iplimit.New(1, loginLockout)
		h.lockedAdmissions = iplimit.New(loginMaxFailures, loginLockout)
	})
}

// loginFailureFloor is the least time a refused sign-in takes. A known
// account does database work an unknown one does not, and the floor
// hides the difference.
const loginFailureFloor = 750 * time.Millisecond

// refuseLogin answers a refused sign-in once loginFailureFloor has
// passed since start.
func refuseLogin(c fiber.Ctx, start time.Time) error {
	if wait := loginFailureFloor - time.Since(start); wait > 0 {
		time.Sleep(wait)
	}

	return response.Unauthorized(c, "invalid credentials")
}

// checkReauth confirms the signed-in caller's password for a sensitive
// change. It spends the same lockout as sign-in, so a stolen session
// cannot guess the password faster than a stranger can, and a locked
// account is refused without the password being looked at. locked says
// the refusal came from the lock rather than the password.
func (h *Handler) checkReauth(ctx context.Context, u *usermodel.User, password string) (ok, locked bool) {
	reserved, last := h.reservePassword(ctx, u.ID)
	if !reserved {
		_ = authenticator.VerifyDummyPassword(password)

		return false, true
	}

	if !authenticator.VerifyPassword(u.PasswordHash, password) {
		if last {
			warnPasswordLocked(u.ID)
		}

		return false, false
	}

	h.clearPasswordFailures(ctx, u.ID)

	return true, false
}

// refuseReauth confirms the password for a sensitive change and, when
// it fails, records the failure and answers it. The answer is 403, not
// 401: the session is fine, and the console reads 401 as an expired
// one. A lock says it is a lock, since the right password would not
// have helped.
func (h *Handler) refuseReauth(c fiber.Ctx, u *usermodel.User, password, evType, action string) (error, bool) {
	ok, locked := h.checkReauth(c.Context(), u, password)
	if ok {
		return nil, false
	}

	detail, msg := "wrong password confirming "+action, "current password is incorrect"
	if locked {
		detail = "account locked confirming " + action
		msg = "this account is temporarily locked after failed sign-in attempts, " +
			"try again later or sign in again from a trusted address"
	}

	slog.Warn("auth: password confirmation refused", "user_id", u.ID, "action", action, "locked", locked,
		"client_ip", clientip.From(c))
	h.Runtime.Audit.Security(c, &amodel.Event{
		Type: evType, ActorID: u.ID, ActorEmail: u.Email, Status: fiber.StatusForbidden, Detail: detail,
	})

	return response.Forbidden(c, msg), true
}

// clearPasswordFailures forgets the count after a right password.
func (h *Handler) clearPasswordFailures(ctx context.Context, userID string) {
	if err := h.Runtime.Store.User.ClearLoginFailures(ctx, userID); err != nil {
		slog.Error("auth: login failure reset failed", "user_id", userID, "err", err)
	}
}

func (h *Handler) recordLoginFailure(c fiber.Ctx, u *usermodel.User, attempted, reason string) {
	ev := &amodel.Event{
		Type:       amodel.TypeLoginFailed,
		ActorEmail: attempted,
		Status:     fiber.StatusUnauthorized,
		Detail:     reason,
	}
	if u != nil {
		ev.ActorID = u.ID
	}

	h.Runtime.Audit.Security(c, ev)
}

// Me returns the user resolved from the session cookie, or a hint
// that auth is disabled entirely. Shapes:
//   - 200 {"user": {...}}          authenticated
//   - 200 {"auth_disabled": true}  auth.disabled=true - no user concept
//   - 401 {"error": "..."}         auth is on but caller has no session
func (h *Handler) Me(c fiber.Ctx) error {
	if h.Runtime.Config.Auth.Disabled {
		return response.Success(c, AuthDisabledResponse{AuthDisabled: true})
	}

	rc := domain.GetRequestContext(c)
	if rc == nil || rc.User == nil {
		return response.Unauthorized(c, "not authenticated")
	}

	return response.Success(c, UserResponse{User: rc.User})
}

// Info returns the auth posture for the unauthenticated login page so
// it can render the right control (local form vs OIDC button vs
// nothing when auth.disabled). Open endpoint - not gated.
func (h *Handler) Info(c fiber.Ctx) error {
	cfg := h.Runtime.Config.Auth
	if cfg.Disabled {
		return response.Success(c, AuthDisabledResponse{AuthDisabled: true})
	}

	// Identity providers are read from the database, memoized for
	// infoMemo: one small query, but on an OPEN endpoint, where a flood
	// of it is pool pressure the signed-in requests queue behind.
	//
	// Only name, slug, and type are exposed. The list is public by
	// necessity - the login page needs it before anyone has signed in -
	// so it must not carry client ids, issuers, or allowlists.
	h.providersOnce.Do(func() {
		h.providers = memo.New[[]LoginProvider](infoMemo)
	})

	list, err := h.providers.Get(func() ([]LoginProvider, error) {
		provs, err := h.Runtime.Store.OAuthProvider.ListLoginable(context.Background())
		if err != nil {
			return nil, err
		}

		list := make([]LoginProvider, 0, len(provs))
		for _, p := range provs {
			list = append(list, LoginProvider{
				Name:     p.Name,
				Slug:     p.Slug,
				Type:     p.Type,
				StartURL: coreoidc.StartPath(p.Slug),
			})
		}

		return list, nil
	})
	if err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, AuthInfoResponse{
		LocalEnabled: cfg.Local.Enabled,
		OIDCEnabled:  len(list) > 0,
		Providers:    list,

		// Forgot-password needs somewhere to send the link, so it is
		// only offered when system mail is configured. The login page
		// hides the link rather than showing one that always errors.
		PasswordResetEnabled: cfg.Local.Enabled && h.Runtime.SystemMail.Enabled(),
		RegistrationEnabled:  cfg.Local.Enabled && cfg.RegistrationEnabled,

		// Whether the sign-in page should offer the passkey button at
		// all. It says nothing about whether any account has one -
		// that would be an enumeration oracle on an open endpoint.
		PasskeysEnabled: h.passkeysAvailable(),
	})
}

func sessionTTL(rt *env.Runtime) time.Duration {
	if rt.Config.Auth.SessionTTL == "" {
		return 12 * time.Hour
	}

	d, err := time.ParseDuration(rt.Config.Auth.SessionTTL)
	if err != nil || d <= 0 {
		return 12 * time.Hour
	}

	return d
}

// buildSessionCookie centralizes the cookie shape so login + logout
// produce a matching pair.
// HttpOnly + SameSite=Strict + Secure when the operator advertises
// the tool over HTTPS. Path=/ so the SPA + every /api/* call shares it.
//
// Secure comes from server.public_url OR the connection - see
// cookieSecure for why it takes both.
func buildSessionCookie(c fiber.Ctx, rt *env.Runtime, value string, ttl time.Duration) *fiber.Cookie {
	secure := cookieSecure(c, rt)

	return &fiber.Cookie{
		Name:     sessionCookieName(secure),
		Value:    value,
		Path:     "/",
		HTTPOnly: true,
		SameSite: "Strict",
		Secure:   secure,
		Expires:  time.Now().Add(ttl),
	}
}

// clearSessionCookies expires the session cookie under both names.
func clearSessionCookies(c fiber.Ctx, rt *env.Runtime) {
	for _, name := range []string{SessionCookieHost, SessionCookie} {
		ck := buildSessionCookie(c, rt, "", -time.Hour)
		ck.Name = name
		c.Cookie(ck)
	}
}

// cookieSecure reports whether the cookie may only travel over TLS:
// the operator's advertised public URL is HTTPS, OR this request
// arrived over it. The first half is what keeps the flag on behind a
// TLS-terminating proxy that talks plain HTTP upstream. The second is
// what protects an HTTPS install whose public_url was left empty or on
// http - without it the session cookie went out without Secure and
// one plain-http fetch to the host leaked it. c.Secure() reads the
// forwarded scheme only from a trusted proxy, so it cannot be turned
// OFF by a header. False for plain-http local dev.
func cookieSecure(c fiber.Ctx, rt *env.Runtime) bool {
	return c.Secure() || strings.HasPrefix(strings.ToLower(rt.Config.Server.PublicURL), "https://")
}
