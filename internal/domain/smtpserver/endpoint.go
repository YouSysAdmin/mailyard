// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package smtpserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/safedial"
	"github.com/yousysadmin/mailyard/internal/core/smtpclient"
	"github.com/yousysadmin/mailyard/internal/core/transport"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/domain"
	setmodel "github.com/yousysadmin/mailyard/internal/models/setting"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
)

// Handler owns the /api/smtp-servers surface. Mounted behind
// requireAuth + requireProject, with editor / admin tiers applied
// per route in server/routes.go. rc.Project is always set here.
type Handler struct {
	Runtime *env.Runtime
}

// List returns the project's servers. Passwords never serialize.
func (h *Handler) List(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	servers, err := h.Runtime.Store.SMTPServer.List(c.Context(), rc.Project.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	if servers == nil {
		servers = []*ssmodel.Server{}
	}

	return response.Success(c, ListResponse{SMTPServers: servers, Providers: transport.Providers()})
}

// Get serves GET /api/v1/smtp-servers/:id.
func (h *Handler) Get(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if srv == nil {
		return response.NotFound(c, "smtp server not found")
	}

	return response.Success(c, ServerResponse{SMTPServer: srv})
}

// Create serves POST /api/v1/smtp-servers.
func (h *Handler) Create(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[createInput](c)
	if !ok {
		return resp
	}

	release, err := quota.HoldResource(c.Context(), h.Runtime.Store, rc.Project.ID, quota.ResSMTPServers, 1)
	if err != nil {
		if qe, ok := errors.AsType[*quota.Error](err); ok {
			return response.TooManyRequests(c, qe.Error())
		}

		return response.Internal(c, err)
	}

	defer release()

	srv := &ssmodel.Server{
		ID:             ids.New(),
		ProjectID:      rc.Project.ID,
		CreatedBy:      callerID(rc),
		Name:           in.Name,
		Host:           in.Host,
		Port:           in.Port,
		Username:       in.Username,
		Password:       in.Password,
		Encryption:     in.Encryption,
		SkipDKIM:       in.SkipDKIM,
		SESTopicARN:    in.SESTopicARN,
		Provider:       in.Provider,
		ProviderConfig: in.ProviderConfig,
		AllowedEmails:  in.AllowedEmails,
		AllowedDomains: in.AllowedDomains,
		Priority:       in.Priority,
		Status:         ssmodel.StatusEnabled,
	}
	// Refused here, not at the first send. A row missing an option its
	// provider requires would be stored as enabled and fail every
	// message, with the reason only in the delivery log.
	if err := transport.ValidateOptions(in.Provider, in.ProviderConfig); err != nil {
		return response.BadRequest(c, err.Error())
	}

	if ok, resp := h.refusePrivateTarget(c, srv); !ok {
		return resp
	}

	if ok, resp := refuseKeylessSES(c, h.Runtime, srv); !ok {
		return resp
	}

	groupID, resp, ok := h.resolveGroup(c, rc.Project.ID, in.GroupID)
	if !ok {
		return resp
	}

	srv.GroupID = groupID
	if srv.Encryption == "" {
		srv.Encryption = smtpclient.EncryptionNone
	}

	if srv.AllowedEmails == nil {
		srv.AllowedEmails = []string{}
	}

	if srv.AllowedDomains == nil {
		srv.AllowedDomains = []string{}
	}

	if err := h.Runtime.Store.SMTPServer.Put(c.Context(), srv); err != nil {
		return response.Internal(c, err)
	}

	h.invalidateSESTopics()

	return response.Created(c, ServerResponse{SMTPServer: srv})
}

// Update serves PATCH /api/v1/smtp-servers/:id.
func (h *Handler) Update(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if srv == nil {
		return response.NotFound(c, "smtp server not found")
	}

	in, resp, ok := validation.Bind[updateInput](c)
	if !ok {
		return resp
	}

	if srv.IsNode() && touchesDial(in.Host, in.Port, in.Username, in.Password, in.Encryption, in.ProviderConfig) {
		return response.BadRequest(c, errNodeDial)
	}

	before := *srv
	if in.Name != "" {
		srv.Name = in.Name
	}

	if in.Host != "" {
		srv.Host = in.Host
	}

	if in.Port != 0 {
		srv.Port = in.Port
	}

	if in.Username != nil {
		srv.Username = *in.Username
	}

	if in.Password != nil && *in.Password != "" {
		srv.Password = *in.Password
	}

	if in.Encryption != "" {
		srv.Encryption = in.Encryption
	}

	if in.SkipDKIM != nil {
		srv.SkipDKIM = *in.SkipDKIM
	}

	if in.ProviderConfig != nil {
		srv.ProviderConfig = *in.ProviderConfig
		// Validated against the row's own provider, which a PATCH cannot
		// change - so clearing a required option is refused rather than
		// leaving a row that looks fine and fails every message.
		if err := transport.ValidateOptions(srv.Provider, srv.ProviderConfig); err != nil {
			return response.BadRequest(c, err.Error())
		}
	}

	if movesStoredPassword(&before, srv, in.Password) {
		return response.BadRequestFields(c, errPasswordForNewHost, []validation.FieldError{
			{Field: "password", Rule: "required", Message: errPasswordForNewHost},
		})
	}

	if ok, resp := h.refusePrivateTarget(c, srv); !ok {
		return resp
	}

	if in.SESTopicARN != nil {
		srv.SESTopicARN = *in.SESTopicARN
	}

	if in.AllowedEmails != nil {
		srv.AllowedEmails = *in.AllowedEmails
	}

	if in.AllowedDomains != nil {
		srv.AllowedDomains = *in.AllowedDomains
	}

	if in.Priority != nil {
		srv.Priority = *in.Priority
	}

	if ok, resp := refuseKeylessSES(c, h.Runtime, srv); !ok {
		return resp
	}

	if in.GroupID != "" {
		groupID, resp, ok := h.resolveGroup(c, rc.Project.ID, in.GroupID)
		if !ok {
			return resp
		}

		srv.GroupID = groupID
	}

	if err := h.Runtime.Store.SMTPServer.Put(c.Context(), srv); err != nil {
		return response.Internal(c, err)
	}

	// An edit never changes the status. A dial change under an invalid
	// verdict only replaces the stale reason, and a test decides.
	if ssmodel.DialChanged(&before, srv) {
		if err := h.Runtime.Store.SMTPServer.NoteSettingsChanged(c.Context(), rc.Project.ID, srv.ID); err != nil {
			return response.Internal(c, err)
		}
	}

	h.invalidateSESTopics()

	return h.answerServer(c, rc.Project.ID, srv.ID)
}

// answerServer reads the row back, so the status in the answer is the
// stored one and not the copy the handler started from.
func (h *Handler) answerServer(c fiber.Ctx, projID, id string) error {
	srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), projID, id)
	if err != nil {
		return response.Internal(c, err)
	}

	if srv == nil {
		return response.NotFound(c, "smtp server not found")
	}

	return response.Success(c, ServerResponse{SMTPServer: srv})
}

// errPasswordForNewHost refuses a PATCH that would send the stored
// password to an address it was not entered for.
const errPasswordForNewHost = "password is required when the host or port changes"

// movesStoredPassword reports whether a PATCH carries no password and
// points a row that has one at another host or port. The next test or
// delivery would hand the stored password to whoever runs that host,
// and no read ever returns it. Values are compared, not the presence of
// the fields, because the console sends the whole form.
func movesStoredPassword(before, after *ssmodel.Server, password *string) bool {
	if before.Password == "" || (password != nil && *password != "") {
		return false
	}

	return !strings.EqualFold(before.Host, after.Host) || before.Port != after.Port
}

// errNodeDial refuses a PATCH that would rewrite how a relay node's row
// is reached, or whether it carries mail. The node reports its own
// address, and approval and suspension are decided on the relay nodes
// page - a server PATCH setting either would step around both.
const errNodeDial = "this server is a relay node - its address, credentials and status are managed " +
	"by the node and the relay nodes page. Name, priority and the allow lists may be changed here"

// touchesDial reports whether a PATCH names any field that decides how
// a server is dialled.
func touchesDial(host string, port int, username, password *string, encryption string,
	providerConfig *map[string]string,
) bool {
	return host != "" || port != 0 || username != nil || password != nil || encryption != "" || providerConfig != nil
}

// errServerIsANode is the refusal both server Delete routes give a row
// that a relay node enrolled. relay_nodes.server_id carries no foreign
// key - it may point into either server table - so nothing in the
// schema stops the row going alone, and a node left behind is listed,
// cannot be approved or suspended, and is refused on every heartbeat.
const errServerIsANode = "this server is a relay node - remove it from the relay nodes page, " +
	"which unenrols the node with it"

// Delete serves DELETE /api/v1/smtp-servers/:id. A relay node's row is
// refused: the node is removed from its own page, and its row with it.
func (h *Handler) Delete(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if srv == nil {
		return response.NotFound(c, "smtp server not found")
	}

	// A relay node's row is removed with the node, or the node is left
	// enrolled and listed with nothing behind it.
	if srv.IsNode() {
		return response.BadRequest(c, errServerIsANode)
	}

	if err := h.Runtime.Store.SMTPServer.Delete(c.Context(), rc.Project.ID, srv.ID); err != nil {
		return response.Internal(c, err)
	}

	h.invalidateSESTopics()

	return response.NoContent(c)
}

// Test dials the server (auth included when credentials are set) and
// records the verdict on the row: success re-enables an invalid
// server, failure marks an enabled one invalid so the delivery worker
// skips it. A disabled server stays disabled. A relay node's row is
// the exception - see testNode.
func (h *Handler) Test(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if srv == nil {
		return response.NotFound(c, "smtp server not found")
	}

	if srv.IsNode() {
		return testNode(c, h.Runtime, srv)
	}

	// Through the provider, so "test" means whatever proving reachability
	// means for it: a dial and an AUTH for SMTP, an account read for an
	// API. Neither sends anything.
	testErr := testTransport(c.Context(), srv, h.Runtime.RelayNodeTLS,
		h.Runtime.Config.Sending.AllowPrivateSMTPTargets, platformProject(h.Runtime),
		h.Runtime.Config.Sending.SMTPConversationTimeout)
	reason := ""
	if testErr != nil {
		reason = testErr.Error()
	}

	// Fenced in the store: a disabled server keeps its status whatever
	// the outcome.
	if _, err := h.Runtime.Store.SMTPServer.RecordTest(c.Context(), rc.Project.ID, srv.ID, reason); err != nil {
		return response.Internal(c, err)
	}

	if testErr != nil {
		return response.Success(c, TestResponse{Ok: false, Error: reason})
	}

	return response.Success(c, TestResponse{Ok: true})
}

// Enable flips the server to enabled (also clearing an invalid
// verdict - the operator overrides the last test).
func (h *Handler) Enable(c fiber.Ctx) error {
	return h.setStatus(c, ssmodel.StatusEnabled)
}

// Disable takes the server out of the delivery rotation.
func (h *Handler) Disable(c fiber.Ctx) error {
	return h.setStatus(c, ssmodel.StatusDisabled)
}

func (h *Handler) setStatus(c fiber.Ctx, status string) error {
	rc := domain.GetRequestContext(c)
	srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if srv == nil {
		return response.NotFound(c, "smtp server not found")
	}

	// A node is approved and suspended on the relay nodes page, which
	// asks for relay:write. Flipping its row here would take a pending
	// or suspended node into rotation on smtp:write alone.
	if srv.IsNode() {
		return response.BadRequest(c, errNodeDial)
	}

	if err := h.Runtime.Store.SMTPServer.SetStatus(c.Context(),
		rc.Project.ID, srv.ID, status, "", srv.ValidatedAt); err != nil {
		return response.Internal(c, err)
	}

	srv.Status = status
	srv.ValidationError = ""

	return response.Success(c, ServerResponse{SMTPServer: srv})
}

// callerID returns the authenticated user's id, or "" when auth is
// disabled.
// resolveGroup validates a requested group id and falls back to the
// project's default. A server must always land in exactly one group -
// one that belongs to no group is invisible to every resolution path,
// so it would silently stop being used with nothing to show why.
func (h *Handler) resolveGroup(c fiber.Ctx, projID, groupID string) (string, error, bool) {
	if groupID != "" {
		g, err := h.Runtime.Store.SMTPGroup.Get(c.Context(), projID, groupID)
		if err != nil {
			return "", response.Internal(c, err), false
		}

		if g == nil {
			return "", response.BadRequest(c, "smtp server group not found"), false
		}

		return g.ID, nil, true
	}

	def, err := h.Runtime.Store.SMTPGroup.EnsureDefault(c.Context(), projID)
	if err != nil {
		return "", response.Internal(c, err), false
	}

	return def.ID, nil, true
}

func callerID(rc *domain.RequestContext) string {
	if rc == nil || rc.User == nil {
		return ""
	}

	return rc.User.ID
}

// invalidateSESTopics drops the cached topic allowlist.
//
// A server write is the only thing that can change which SNS topics
// are ours, and the SES receiver answers from a cache to keep a public
// endpoint off the database. Without this an operator pasting an ARN
// would watch notifications be refused for up to a minute with no
// explanation.
func (h *Handler) invalidateSESTopics() {
	if h.Runtime.SESTopics != nil {
		h.Runtime.SESTopics.Invalidate()
	}
}

// testTransport proves a row is usable without sending anything.
//
// One helper for both surfaces - a project's own servers and the shared
// pool - because "is this row reachable" is one question and the two
// handlers answering it differently is how one of them ends up still
// dialling a provider that has no host.
//
// A RELAY NODE is dialled the way the delivery worker dials it, which
// is the whole point of nodeTLS: mutual TLS against our own authority,
// no AUTH. Passing nil instead asks the SYSTEM roots about a
// certificate our own CA signed, which cannot pass - so the button
// answered "certificate signed by unknown authority" for a node that
// delivers perfectly well, and then WROTE that verdict onto the row,
// which is what takes a node out of the rotation. The delivery path
// resolves the same thing in email.Processor.nodeTLS.
//
// allowPrivate is the operator's sending.allow_private_smtp_targets,
// applied the way the delivery worker applies it, and platformProject
// the platform_mail_project setting, whose rows may use the machine's
// own credentials as the delivery worker lets them. conversation is
// sending.smtp_conversation_timeout, held to a row a project owns as
// the delivery worker holds it.
func testTransport(ctx context.Context, srv *ssmodel.Server,
	nodeTLS func(context.Context, string, string) (*tls.Config, error), allowPrivate bool, platformProject string,
	conversation time.Duration) error {
	spec, err := testSpec(ctx, srv, nodeTLS, allowPrivate, platformProject, conversation)
	if err != nil {
		return err
	}

	t, err := transport.Open(spec)
	if err != nil {
		// A row naming a provider that will not open is a configuration
		// error, and reporting it as the test result is exactly right:
		// the console shows the reason on the row.
		return err
	}

	return t.Test(ctx)
}

// testSpec decides the transport a connection test dials, the way
// email.Processor decides it for a delivery.
func testSpec(ctx context.Context, srv *ssmodel.Server,
	nodeTLS func(context.Context, string, string) (*tls.Config, error), allowPrivate bool, platformProject string,
	conversation time.Duration) (transport.Spec, error) {
	var dialTLS *tls.Config
	if srv.IsNode() {
		if nodeTLS == nil {
			// Same answer as the delivery path: dialling without the
			// certificate would fail at the handshake anyway, and much
			// less clearly.
			return transport.Spec{}, fmt.Errorf("server %s is a relay node but no client identity is configured", srv.Name)
		}

		built, err := nodeTLS(ctx, srv.NodeID, srv.Host)
		if err != nil {
			return transport.Spec{}, err
		}

		dialTLS = built
	}

	spec := transport.SpecFor(srv, dialTLS)
	if allowPrivate {
		spec.GuardPrivate = false
	}

	if srv.ProjectID != "" {
		spec.ConversationTimeout = conversation
	}

	if srv.ProjectID != "" && srv.ProjectID == platformProject {
		spec.AmbientCredentials = true
	}

	return spec, nil
}

// platformProject is the platform_mail_project setting, "" when unset.
func platformProject(rt *env.Runtime) string {
	return rt.Settings.String(setmodel.KeyPlatformMailProject)
}

// refuseKeylessSES refuses a project's SES row with no key pair, unless
// the project is the one platform mail is sent through. The machine's
// own AWS credentials are the operator's, and a tenant row without a
// key would otherwise send on them.
func refuseKeylessSES(c fiber.Ctx, rt *env.Runtime, srv *ssmodel.Server) (bool, error) {
	if srv.Provider != transport.ProviderSES || srv.ProjectID == platformProject(rt) {
		return true, nil
	}

	if transport.UsesAmbientCredentials(srv.Provider, srv.Username) || srv.Password == "" {
		return false, response.BadRequest(c, transport.ErrSESNeedsKey)
	}

	return true, nil
}

// errNodePulls is the refusal a connection test gives a relay node in
// pull mode: nothing dials a pull node, so there is no connection to
// test from here.
const errNodePulls = "this server is a relay node in pull mode - nothing dials it, it claims " +
	"its mail over the control channel, so there is no connection to test from here. " +
	"Its last heartbeat is on the relay nodes page"

// testNode is the connection test for a relay node's row, and it writes
// nothing back to that row.
func testNode(c fiber.Ctx, rt *env.Runtime, srv *ssmodel.Server) error {
	node, err := rt.Store.RelayNode.Get(c.Context(), srv.NodeID)
	if err != nil {
		return response.Internal(c, err)
	}

	if node != nil && node.Pulls() {
		return response.BadRequest(c, errNodePulls)
	}

	if testErr := testTransport(c.Context(), srv, rt.RelayNodeTLS,
		rt.Config.Sending.AllowPrivateSMTPTargets, platformProject(rt),
		rt.Config.Sending.SMTPConversationTimeout); testErr != nil {
		return response.Success(c, TestResponse{Ok: false, Error: testErr.Error()})
	}

	return response.Success(c, TestResponse{Ok: true})
}

// refusePrivateTarget is the courtesy half of the guard the dialer
// enforces: a project server whose host, or whose provider endpoint
// override, resolves to a private address is refused at the write so
// the member finds out now rather than from a failed test. A courtesy
// and not the control, because a name can resolve differently between
// this moment and the dial - safedial in the transport is what holds.
// Off with sending.allow_private_smtp_targets, like the dialer.
func (h *Handler) refusePrivateTarget(c fiber.Ctx, srv *ssmodel.Server) (bool, error) {
	if h.Runtime.Config.Sending.AllowPrivateSMTPTargets || !transport.SpecFor(srv, nil).GuardPrivate {
		return true, nil
	}

	const msg = "the server targets a private or reserved address, which is refused " +
		"(the operator can set sending.allow_private_smtp_targets to permit it)"
	if srv.Host != "" && !safedial.HostAllowed(c.Context(), srv.Host) {
		return false, response.BadRequest(c, msg)
	}

	if ep := srv.ProviderConfig[transport.OptSESEndpoint]; ep != "" {
		u, err := url.Parse(ep)
		if err != nil || u.Hostname() == "" {
			return false, response.BadRequest(c, transport.OptSESEndpoint+" is not a valid absolute url")
		}

		if !safedial.HostAllowed(c.Context(), u.Hostname()) {
			return false, response.BadRequest(c, msg)
		}
	}

	return true, nil
}
