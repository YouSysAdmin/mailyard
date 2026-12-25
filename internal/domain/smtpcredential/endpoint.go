// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package smtpcredential

import (
	"errors"

	"github.com/gofiber/fiber/v3"
	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/domain"
	perm "github.com/yousysadmin/mailyard/internal/models/permission"
	scmodel "github.com/yousysadmin/mailyard/internal/models/smtpcredential"
)

// Handler owns the console /api/smtp-credentials surface. Mounted
// behind requireAuth + requireProject with per-route role gates.
type Handler struct {
	Runtime *env.Runtime
}

// List returns the project credentials plus the listener settings
// the client needs to actually connect. Bundling them means the
// console can render ready-to-paste connection details and warn when
// the listener is switched off, without a second round trip.
func (h *Handler) List(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	creds, err := h.Runtime.Store.SMTPCredential.List(c.Context(), rc.Project.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	if creds == nil {
		creds = []*scmodel.Credential{}
	}

	return response.Success(c, ListResponse{
		SMTPCredentials: creds,
		Submission:      h.listenerInfo(),
	})
}

// Create mints a credential and returns the plaintext password
// EXACTLY ONCE. A non-sandbox one needs emails:write on top of the
// route's own apikeys:write.
func (h *Handler) Create(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[createInput](c)
	if !ok {
		return resp
	}

	if resp, refused := refuseBeyond(c, rc.Permissions, in.Sandbox); refused {
		return resp
	}

	// GetByUsername returns a single row and the column is UNIQUE, so
	// a collision would be a hard insert failure rather than a silent
	// shadow. 64 bits makes it vanishingly unlikely either way, and a
	// retry at mint time removes the edge entirely.
	var username, password, hash string
	var err error
	for attempt := 0; ; attempt++ {
		username, password, hash, err = scmodel.Generate()
		if err != nil {
			return response.Internal(c, err)
		}

		existing, gerr := h.Runtime.Store.SMTPCredential.GetByUsername(c.Context(), username)
		if gerr != nil {
			return response.Internal(c, gerr)
		}

		if existing == nil {
			break
		}

		if attempt >= 4 {
			return response.Internal(c, errors.New("could not mint a unique username"))
		}
	}

	createdBy := ""
	if rc.User != nil {
		createdBy = rc.User.ID
	}

	groupID, groupSlug, groupName := "", "", ""
	if in.SMTPGroup != "" {
		g, err := h.Runtime.Store.SMTPGroup.GetBySlug(c.Context(), rc.Project.ID, in.SMTPGroup)
		if err != nil {
			return response.Internal(c, err)
		}

		if g == nil {
			return response.BadRequest(c, "smtp server group "+in.SMTPGroup+" does not exist")
		}

		groupID, groupSlug, groupName = g.ID, g.Slug, g.Name
	}

	cred := &scmodel.Credential{
		ID:            ids.New(),
		ProjectID:     rc.Project.ID,
		CreatedBy:     createdBy,
		Name:          in.Name,
		Username:      username,
		PasswordHash:  hash,
		AllowedIPs:    in.AllowedIPs,
		SMTPGroupID:   groupID,
		SMTPGroup:     groupSlug,
		SMTPGroupName: groupName,
		Sandbox:       in.Sandbox,
	}
	if cred.AllowedIPs == nil {
		cred.AllowedIPs = []string{}
	}

	if err := h.Runtime.Store.SMTPCredential.Put(c.Context(), cred); err != nil {
		return response.Internal(c, err)
	}

	return response.Created(c, CreatedResponse{
		SMTPCredential: cred,
		Password:       password,
		Submission:     h.listenerInfo(),
	})
}

// refuseBeyond turns down minting or changing a credential that does what
// the caller may not. The route is gated on apikeys:write and the
// credential SENDS, so sending needs its own permission, and a sandbox
// one writes into the sandbox. True means a response was written.
func refuseBeyond(c fiber.Ctx, held perm.Set, sandbox bool) (error, bool) {
	if !sandbox && !held.Has(perm.ResourceEmails, perm.ActionWrite) {
		return response.Forbidden(c,
			"a credential that sends real mail needs "+
				string(perm.Of(perm.ResourceEmails, perm.ActionWrite))+
				" - use a sandbox credential instead, or ask a project owner"), true
	}

	if sandbox && !held.Has(perm.ResourceSandbox, perm.ActionWrite) {
		return response.Forbidden(c,
			"a sandbox credential needs "+
				string(perm.Of(perm.ResourceSandbox, perm.ActionWrite))+
				" - ask a project owner"), true
	}

	return nil, false
}

// Get serves GET /api/v1/smtp-credentials/:id. The username and never
// the password, like the list.
func (h *Handler) Get(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	cred, err := h.Runtime.Store.SMTPCredential.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if cred == nil {
		return response.NotFound(c, "smtp credential not found")
	}

	return response.Success(c, CredentialResponse{SMTPCredential: cred})
}

// Update serves PATCH /api/v1/smtp-credentials/:id: the name, the
// address list or the group. The password and the sandbox flag stay:
// the first is minted once, the second is what the credential is.
func (h *Handler) Update(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[updateInput](c)
	if !ok {
		return resp
	}

	cred, err := h.Runtime.Store.SMTPCredential.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if cred == nil {
		return response.NotFound(c, "smtp credential not found")
	}

	if resp, refused := refuseBeyond(c, rc.Permissions, cred.Sandbox); refused {
		return resp
	}

	if in.Name != "" {
		cred.Name = in.Name
	}

	// nil is "not sent", an empty list lifts the restriction.
	if in.AllowedIPs != nil {
		cred.AllowedIPs = in.AllowedIPs
	}

	switch in.SMTPGroup {
	case "":
	case "none":
		cred.SMTPGroupID, cred.SMTPGroup, cred.SMTPGroupName = "", "", ""
	default:
		g, err := h.Runtime.Store.SMTPGroup.GetBySlug(c.Context(), rc.Project.ID, in.SMTPGroup)
		if err != nil {
			return response.Internal(c, err)
		}

		if g == nil {
			return response.BadRequest(c, "smtp server group "+in.SMTPGroup+" does not exist")
		}

		cred.SMTPGroupID, cred.SMTPGroup, cred.SMTPGroupName = g.ID, g.Slug, g.Name
	}

	if err := h.Runtime.Store.SMTPCredential.Put(c.Context(), cred); err != nil {
		return response.Internal(c, err)
	}

	// Read back, so a revoke that landed meanwhile is what the caller sees.
	cred, err = h.Runtime.Store.SMTPCredential.Get(c.Context(), rc.Project.ID, cred.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	if cred == nil {
		return response.NotFound(c, "smtp credential not found")
	}

	return response.Success(c, CredentialResponse{SMTPCredential: cred})
}

// Revoke serves POST /api/v1/smtp-credentials/:id/revoke.
func (h *Handler) Revoke(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	cred, err := h.Runtime.Store.SMTPCredential.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if cred == nil {
		return response.NotFound(c, "smtp credential not found")
	}

	if err := h.Runtime.Store.SMTPCredential.Revoke(c.Context(), rc.Project.ID, cred.ID); err != nil {
		return response.Internal(c, err)
	}

	cred.Revoked = true

	return response.Success(c, CredentialResponse{SMTPCredential: cred})
}

// Delete serves DELETE /api/v1/smtp-credentials/:id.
func (h *Handler) Delete(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	cred, err := h.Runtime.Store.SMTPCredential.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if cred == nil {
		return response.NotFound(c, "smtp credential not found")
	}

	if err := h.Runtime.Store.SMTPCredential.Delete(c.Context(), rc.Project.ID, cred.ID); err != nil {
		return response.Internal(c, err)
	}

	return response.NoContent(c)
}

// listenerInfo describes the listener a client would point at.
func (h *Handler) listenerInfo() ListenerInfo {
	cfg := h.Runtime.Config

	return ListenerInfo{
		Enabled:  cfg.Submission.Enabled,
		Host:     cfg.SubmissionHost(),
		Port:     cfg.SubmissionPort(),
		STARTTLS: cfg.Submission.TLS.Enabled,
	}
}
