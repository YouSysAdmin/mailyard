// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package auth

import (
	pkmodel "github.com/yousysadmin/mailyard/internal/models/passkey"
	sessmodel "github.com/yousysadmin/mailyard/internal/models/session"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// The wire types of this domain: what requests carry in and what
// responses carry out, in one file.
//
// They live here rather than beside the handlers that use them so a
// reader answering "what does this endpoint accept and return" has one
// place to look. The types in internal/models are the stored shapes -
// these are what crosses the wire, and the two are allowed to differ.

// ----------------------------------------------------------------------------
// Requests
// ----------------------------------------------------------------------------

// loginInput carries credentials for /api/auth/login. The
// normalize:"normalize" tag (trim+lower) on Email runs before
// validation so a "  Foo@Example.com " becomes "foo@example.com"
// and matches the lower-cased rows in the users table. Password is
// trimmed only - never lower-cased - and kept short of an
// unreasonable upper bound so a runaway POST can't waste bcrypt's
// CPU budget on a 1 MB attempt.
type loginInput struct {
	Email    string `json:"email"    validate:"required,email,max=254" normalize:"normalize"`
	Password string `json:"password" validate:"required,min=1,max=256" normalize:"trim"`

	// TOTPCode is required only for accounts with 2FA enabled: six
	// digits from the authenticator, or a recovery code (xxxxx-xxxxx).
	TOTPCode string `json:"totp_code" validate:"omitempty,min=6,max=19" normalize:"trim"`
}

// registerInput is the public signup form. Same normalization rules
// as login, but the password minimum is the real account policy rather
// than login's min=1, which only exists to reject empty input without
// leaking policy.
type registerInput struct {
	Email string `json:"email"    validate:"required,email,max=254" normalize:"normalize"`

	// Twelve, the same floor reset and change carry: the one route that
	// needs no credential to reach must not have the weakest one. The
	// number is repeated in each tag because a struct tag cannot name a
	// constant, and tests/passwordpolicy_test.go keeps the copies equal.
	Password string `json:"password" validate:"required,min=12,max=256" normalize:"trim"`
}

// passkeyReauthInput is the password confirmation guarding the
// credential list. Enrolling and removing are both changes to how the
// account can be entered, so a hijacked session must not be enough.
type passkeyReauthInput struct {
	Password string `json:"password" validate:"required,min=1,max=256" normalize:"trim"`
	Name     string `json:"name"     validate:"omitempty,max=60"        normalize:"trim"`
}

type passkeyRenameInput struct {
	Name string `json:"name" validate:"required,max=60" normalize:"trim"`
}

type resetRequestInput struct {
	Email string `json:"email" validate:"required,email,max=254" normalize:"normalize"`
}

type resetConfirmInput struct {
	Token    string `json:"token"    validate:"required,min=32,max=128" normalize:"trim"`
	Password string `json:"password" validate:"required,min=12,max=256" normalize:"trim"`
}

// changePasswordInput is the signed-in change, so it proves the
// current password rather than a mailed token.
type changePasswordInput struct {
	CurrentPassword string `json:"current_password" validate:"required,min=1,max=256" normalize:"trim"`
	Password        string `json:"password"         validate:"required,min=12,max=256" normalize:"trim"`
}

type verifyConfirmInput struct {
	Token string `json:"token" validate:"required,min=32,max=128" normalize:"trim"`

	// Password is the account's own. The row's password was typed by
	// whoever registered the address, so only somebody holding it may
	// turn it into a live credential.
	Password string `json:"password" validate:"required,min=1,max=256" normalize:"trim"`
}

type verifyResendInput struct {
	Email string `json:"email" validate:"required,email,max=254" normalize:"normalize"`
}

// systemMailTestInput optionally names an address to deliver a real
// test message to. Without it the check stops at the connection.
type systemMailTestInput struct {
	To string `json:"to" validate:"omitempty,email,max=254" normalize:"normalize"`
}

type totpCodeInput struct {
	Code string `json:"code" validate:"required,len=6,numeric"`
}

// oidcSecondFactorInput is the code an identity provider sign-in still
// owes: six digits from the authenticator, or a recovery code.
type oidcSecondFactorInput struct {
	TOTPCode string `json:"totp_code" validate:"required,min=6,max=19" normalize:"trim"`
}

// totpSetupInput proves the password before a second factor is
// enrolled, the way passkey enrolment does.
type totpSetupInput struct {
	Password string `json:"password" validate:"required,min=1,max=256" normalize:"trim"`
}

// ----------------------------------------------------------------------------
// Responses
// ----------------------------------------------------------------------------

// The response types of the auth surface.
//
// Declared rather than built as maps for the same reason the machine
// API are: a body with no type is a body nothing can check. These
// are the most security-adjacent responses in the tree, and the one
// property that matters - that no secret rides along - is easier to
// hold when the shape is written down in one place.

// UserResponse carries the signed-in account. The model omits the
// password hash and TOTP secret through json:"-", which is what keeps
// them out of here.
type UserResponse struct {
	User *usermodel.User `json:"user"`
}

// OIDCSecondFactorResponse is the signed-in account, and the
// invitation the sign-in started from when there was one.
type OIDCSecondFactorResponse struct {
	User   *usermodel.User `json:"user"`
	Invite string          `json:"invite,omitempty"`
}

// AuthDisabledResponse is the answer on an install running with
// authentication switched off entirely.
type AuthDisabledResponse struct {
	AuthDisabled bool `json:"auth_disabled"`
}

// RegisterPendingResponse is returned when self-registration created
// the account but a confirmation link has to be redeemed before it can
// sign in. Deliberately carries no user: there is no session yet.
type RegisterPendingResponse struct {
	VerificationRequired bool   `json:"verification_required"`
	Message              string `json:"message"`
}

// MessageResponse is a bare human-readable outcome, used where the
// answer has to be identical whatever happened - password reset and
// verification resend both answer the same way for a known address, an
// unknown one and a throttled one, so that neither becomes an
// enumeration oracle.
type MessageResponse struct {
	Message string `json:"message"`
}

// AuthInfoResponse tells the unauthenticated sign-in page which
// controls to render.
//
// Public by necessity, so it carries only what a login form needs. The
// provider entries name no client ids, issuers or allowlists, and the
// passkey flag says whether the install offers passkeys at all - never
// whether a particular account has one, which would be an oracle.
type AuthInfoResponse struct {
	LocalEnabled bool `json:"local_enabled"`

	// OIDCEnabled is a convenience: true when Providers is non-empty,
	// so a template does not have to reason about an empty array.
	OIDCEnabled bool            `json:"oidc_enabled"`
	Providers   []LoginProvider `json:"providers"`

	// PasswordResetEnabled is false without system mail: a reset link
	// needs somewhere to be sent, and offering one that always fails is
	// worse than hiding it.
	PasswordResetEnabled bool `json:"password_reset_enabled"`
	RegistrationEnabled  bool `json:"registration_enabled"`
	PasskeysEnabled      bool `json:"passkeys_enabled"`
}

// LoginProvider is one identity provider as the sign-in page sees it.
type LoginProvider struct {
	Name     string `json:"name"`
	Slug     string `json:"slug"`
	Type     string `json:"type"`
	StartURL string `json:"start_url"`
}

// PasskeyListResponse is the caller's enrolled passkeys. No credential
// ids and no key material: neither is any use to a browser here, and a
// credential id is a correlatable identifier.
type PasskeyListResponse struct {
	Passkeys []*pkmodel.Passkey `json:"passkeys"`
}

// PasskeyResponse is one newly enrolled passkey.
type PasskeyResponse struct {
	Passkey *pkmodel.Passkey `json:"passkey"`
}

// RenamedResponse confirms a rename.
type RenamedResponse struct {
	Renamed bool `json:"renamed"`
}

// RemovedResponse confirms a removal.
type RemovedResponse struct {
	Removed bool `json:"removed"`
}

// SessionListResponse is the caller's own sign-ins.
type SessionListResponse struct {
	Sessions []*sessmodel.Session `json:"sessions"`
}

// RevokedResponse reports how many sessions were ended.
type RevokedResponse struct {
	Revoked int64 `json:"revoked"`
}

// TOTPSetupResponse carries the enrolment secret.
//
// This is the one response in the tree that hands out a secret on
// purpose: the authenticator has to be given it, and it is useless
// until a valid code proves the user stored it. It is returned only to
// the account enrolling, behind a live session.
type TOTPSetupResponse struct {
	Secret     string `json:"secret"`
	OTPAuthURL string `json:"otpauth_url"`
}

// TOTPStateResponse reports whether the second factor is now on.
// RecoveryCodes is set ONLY by enable, and this is the one time they
// are readable - the store keeps hashes.
type TOTPStateResponse struct {
	TOTPEnabled   bool     `json:"totp_enabled"`
	RecoveryCodes []string `json:"recovery_codes,omitempty"`
}

// RecoveryCodesResponse is a fresh set, shown once.
type RecoveryCodesResponse struct {
	Codes []string `json:"codes"`
}

// RecoveryCodesStatusResponse counts the unspent codes.
type RecoveryCodesStatusResponse struct {
	Remaining int `json:"remaining"`
}

// PasskeyChallengeResponse is what the two WebAuthn *begin* legs answer:
// the ceremony options, to be handed to navigator.credentials unchanged.
//
// A declared shape for something deliberately opaque. The handler returns
// go-webauthn's own CredentialCreation / CredentialAssertion, which
// marshal to `{"publicKey": {...}}`, and the document has to say that a
// body comes back and that it goes straight to a browser API.
//
// publicKey is a free-form object on purpose. Its contents are the
// WebAuthn spec's, not ours: reflecting the library's struct would paste
// a hundred lines of someone else's schema into our document and pin us
// to their field names. The console types it the same way -
// Record<string, unknown> - because neither side inspects it.
type PasskeyChallengeResponse struct {
	PublicKey map[string]any `json:"publicKey"`
}

// SystemMailStatusResponse describes the platform's own outbound mail.
// Platform admin only. It names a project and never a credential.
type SystemMailStatusResponse struct {
	SystemMail SystemMailStatus `json:"system_mail"`
}

// SystemMailStatus is the configuration as an admin may see it.
type SystemMailStatus struct {
	// Enabled is whether platform mail is configured: an address and a
	// project are both set. Whether that project can deliver right now
	// is Problem below.
	Enabled  bool   `json:"enabled"`
	From     string `json:"from"`
	FromName string `json:"from_name"`

	// Project is the name of the project platform mail is sent as,
	// ProjectID its id. Both empty until platform_mail_project is set.
	Project   string `json:"project,omitempty"`
	ProjectID string `json:"project_id,omitempty"`

	// Problem says in words what stops platform mail: a setting not
	// set, a project that is gone, a domain the project has not
	// verified, no server to carry the address.
	Problem string `json:"problem,omitempty"`
}

// LoginChallenge is a 401 that is not a refusal but a request for one
// more thing.
//
// It carries the error alongside a flag rather than a bare message
// because the console has to tell "wrong password" from "now show the
// code field" and from "go confirm your address", and parsing English
// to decide would break the day the wording changes. Exactly one flag
// is ever set.
type LoginChallenge struct {
	Error string `json:"error"`

	// Requires2FA asks for the authenticator code. Reached only after
	// the password checked out, so it reveals nothing to a guesser.
	Requires2FA bool `json:"requires_2fa,omitzero"`

	// RequiresVerification means the signup link has not been redeemed.
	// Also checked after the password, for the same reason.
	RequiresVerification bool `json:"requires_verification,omitzero"`
}
