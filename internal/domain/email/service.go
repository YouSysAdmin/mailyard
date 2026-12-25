// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package email

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/mail"
	"strings"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"

	"github.com/yousysadmin/mailyard/internal/core/attachcache"
	"github.com/yousysadmin/mailyard/internal/core/blob"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/mailheader"
	"github.com/yousysadmin/mailyard/internal/core/metrics"
	"github.com/yousysadmin/mailyard/internal/core/notify"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/retention"
	"github.com/yousysadmin/mailyard/internal/core/settings"
	"github.com/yousysadmin/mailyard/internal/core/smtpclient"
	"github.com/yousysadmin/mailyard/internal/core/store"
	coretracking "github.com/yousysadmin/mailyard/internal/core/tracking"
	"github.com/yousysadmin/mailyard/internal/domain/subscriberlist"
	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
	smodel "github.com/yousysadmin/mailyard/internal/models/sender"
	whmodel "github.com/yousysadmin/mailyard/internal/models/webhook"
)

// RequestError marks a validation failure the endpoint maps to a 400
// (as opposed to an infrastructure error, which stays a 500).
type RequestError struct{ msg string }

// Error renders the failure for a log or a caller.
func (e *RequestError) Error() string { return e.msg }

// NewRequestError builds a RequestError for callers outside this
// package (the SMTP relay maps them to permanent 5xx replies).
func NewRequestError(msg string) *RequestError { return &RequestError{msg: msg} }

func reqErrf(format string, args ...any) error {
	return &RequestError{msg: fmt.Sprintf(format, args...)}
}

// ConflictError is a request that is well formed but refused by the
// state the message is in. The endpoint maps it to a 409.
type ConflictError struct{ msg string }

// Error renders the refusal for a log or a caller.
func (e *ConflictError) Error() string { return e.msg }

func conflictf(format string, args ...any) error {
	return &ConflictError{msg: fmt.Sprintf(format, args...)}
}

// HeaderDisplayTo, HeaderDisplayCc and HeaderReplyTo are the keys
// under which the client's own To and Cc headers and the reply address
// ride in Email.Headers from the request to the processor, which lifts
// them out before building. mailheader reserves all three, so a caller
// cannot smuggle any of them in through the header map.
const (
	HeaderDisplayTo = "To"
	HeaderDisplayCc = "Cc"
	HeaderReplyTo   = "Reply-To"
)

// withDisplayRecipients returns the custom headers with the client's
// To, Cc and Reply-To added under the reserved keys, or the headers
// unchanged when the request carries none. Copies rather than
// mutating the request's map.
func withDisplayRecipients(req *SendRequest) map[string]string {
	if req.HeaderTo == "" && req.Cc == "" && req.ReplyTo == "" {
		return req.Headers
	}

	out := make(map[string]string, len(req.Headers)+3)
	maps.Copy(out, req.Headers)
	if req.HeaderTo != "" {
		out[HeaderDisplayTo] = req.HeaderTo
	}

	if req.Cc != "" {
		out[HeaderDisplayCc] = req.Cc
	}

	if req.ReplyTo != "" {
		out[HeaderReplyTo] = req.ReplyTo
	}

	return out
}

// withProjectDefaults lays the project's default headers under the
// request's own, in place. Every path that builds a message crosses
// this - Send, and the API sandbox capture that runs before it - so a
// captured message shows the headers that would have gone out. The
// defaults were validated when the project saved them, so nothing is
// re-checked here.
func (s *Service) withProjectDefaults(ctx context.Context, projID string, req *SendRequest) error {
	proj, err := s.Store.Project.Get(ctx, projID)
	if err != nil {
		return err
	}

	if proj != nil {
		req.Headers = mailheader.Merge(proj.DefaultHeaders, req.Headers)
	}

	return nil
}

// Service is the send pipeline entry: validate, persist as queued or
// scheduled, wake the worker. Handlers construct it per request from
// the Runtime (cheap field copies).
type Service struct {
	Store       *store.Store
	Sending     env.SendingConfig
	MaxAttempts int
	Wake        func()
	Emit        func(ctx context.Context, event string, e *emailmodel.Email)
	Log         *slog.Logger

	// Blob offloads attachment bytes when set (nil keeps them
	// inline as base64 in the row).
	Blob blob.Store

	// PublicURL is server.public_url, the origin builder images are
	// served from, which is how an embedding template finds them.
	PublicURL string

	// Tracking signs the hosted unsubscribe link for sends scoped to
	// an opt-out list. Nil or disabled means no link is minted.
	Tracking *coretracking.Signer

	// Settings answers the retention windows a retry is judged
	// against. Nil skips that check.
	Settings *settings.Service

	// Quota is told what each volume check saw, so somebody hears about
	// a plan limit before and when it refuses a send. Nil means the
	// check just answers, which is how this worked while
	// notification.TypeQuota was declared and raised by nothing.
	Quota func(projID string) quota.Observer

	// Cancelled is told about every email Cancel withdrew, so a campaign
	// message waiting on it settles. Nil does nothing.
	Cancelled func(ctx context.Context, projID, emailID string)
}

// NewService builds the Service from the Runtime. Safe before the
// queue or dispatcher exist (Wake and Emit become no-ops).
func NewService(rt *env.Runtime) *Service {
	wake := func() {}
	if rt.Queue != nil {
		wake = rt.Queue.Wake
	}

	emit := func(context.Context, string, *emailmodel.Email) {}
	if rt.Dispatch != nil {
		d := rt.Dispatch
		emit = func(ctx context.Context, event string, e *emailmodel.Email) {
			d.Emit(ctx, e.ProjectID, event, e.Sender, EventPayload(e))
		}
	}

	return &Service{
		Store:       rt.Store,
		Sending:     rt.Config.Sending,
		MaxAttempts: rt.Config.Worker.MaxAttempts,
		Wake:        wake,
		Emit:        emit,
		Log:         rt.Log,
		Blob:        rt.Blob,
		PublicURL:   rt.Config.Server.PublicURL,
		Tracking:    rt.Tracking,
		Settings:    rt.Settings,

		// Read lazily, for the reason Quota below is.
		Cancelled: func(ctx context.Context, projID, emailID string) {
			if rt.CampaignEmailCancelled != nil {
				rt.CampaignEmailCancelled(ctx, projID, emailID)
			}
		},

		// Read from the runtime LAZILY: the campaign runner builds a
		// service before serve.go has a Raiser, and capturing the field
		// here would give that one a nil forever.
		//
		// Filed off the send path. It is one upsert, deduped, and only
		// while a project is at 80% of a window - but that is the busiest
		// moment a project has, and a courtesy must not be on the
		// critical path of the thing it is a courtesy about.
		Quota: func(projID string) quota.Observer {
			if rt.Notify == nil {
				return nil
			}

			return func(window string, used, limit int, plan string) {
				// Asked BEFORE the goroutine, not inside it. This runs
				// on every accepted message and answers no for almost
				// all of them - spawning first meant every send paid
				// for a goroutine to learn there was nothing to say.
				if !notify.QuotaWorthRaising(used, limit) {
					return
				}

				raiser, id, log := rt.Notify, projID, rt.Log
				rt.Background.Go(log, "quota notification", func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()

					raiser.QuotaObserver(ctx, id)(window, used, limit, plan)
				})
			}
		},
	}
}

// EventPayload is the webhook "data" shape for email events: the
// delivery state without the (potentially large) bodies and
// attachments.
func EventPayload(e *emailmodel.Email) map[string]any {
	return map[string]any{
		"id":            e.ID,
		"project_id":    e.ProjectID,
		"sender":        e.Sender,
		"recipients":    e.Recipients,
		"subject":       e.Subject,
		"template_name": e.TemplateName,
		"status":        e.Status,
		"error_message": e.ErrorMessage,
		"attempts":      e.Attempts,
		"created_at":    e.CreatedAt,
		"sent_at":       e.SentAt,
	}
}

// SendRequest is one send, already bound and field-validated by the
// endpoint. From and To entries may carry display names. ID lets the
// campaign runner pin the email id up front (tracking links embed
// it before the row exists). The ListUnsubscribe fields stamp
// RFC 2369 / 8058 headers.
type SendRequest struct {
	ID   string
	From string

	// CredentialID names the SMTP submission credential the message
	// authenticated with, and lands on the email row. Set by the
	// submission listener from the session it already authenticated -
	// the HTTP handlers build this struct field by field and no wire
	// type carries it, so a caller cannot claim to be a credential.
	CredentialID string

	// To is the envelope - who the message is delivered to.
	To []string

	// HeaderTo and Cc are the To and Cc headers as the CLIENT wrote
	// them, when they differ from the envelope. Empty means To is the
	// header. Submission sets them from the client's own headers, the
	// HTTP handlers through foldRecipients when a request carries cc
	// or bcc: a Bcc recipient is an RCPT TO with no header naming it,
	// and printing the envelope as To showed every Bcc address to
	// every other recipient. Stored under the reserved keys in
	// Email.Headers, which is why Validate refuses those keys from a
	// caller.
	HeaderTo string
	Cc       string

	// ReplyTo is the Reply-To header, where a human answer to this
	// message should go. Not gated on sender verification and not
	// given a registered sender's name: it is a destination the caller
	// names, not an identity the platform vouches for.
	ReplyTo string

	Subject               string
	HTML                  string
	Text                  string
	Headers               map[string]string
	Tags                  []string
	Metadata              map[string]string
	Attachments           []emailmodel.Attachment
	SendAt                *time.Time
	TemplateName          string
	ListUnsubscribeURL    string
	ListUnsubscribeMailto string
	ListUnsubscribePost   bool

	// UnsubscribeListID scopes to send to a transactional opt-out
	// list: recipients who opted out of it are dropped, and the
	// system variable renders a one-click link bound to it.
	UnsubscribeListID string

	// Track lets a caller turn tracking off for this one message,
	// whatever the project default says.
	Track TrackPref

	// DisableSigning leaves the sender's S/MIME or PGP signature off
	// this one message.
	DisableSigning bool

	// Tracked says the body ALREADY carries tracking, applied by the
	// campaign runner. It stops Send processing the same body twice,
	// which would wrap the click redirects in click redirects.
	Tracked bool

	// Route selects the SMTP server or group. Zero value means the
	// project's default group. Endpoints fill it through
	// Service.ResolveRoute, which turns a caller's group slug into an
	// id and rejects one that does not exist.
	Route Route

	// CampaignID names the campaign the message belongs to. Set only by
	// the campaign runner.
	CampaignID string

	// System marks the platform's own mail leaving through this
	// project: the project lends its servers, relay nodes and DKIM,
	// and nothing else. No quota, no suppressions, no tracking, no
	// default headers, no strict-senders check, no webhooks, and the
	// row answers to no project-scoped reader. Set only by SendSystem.
	System bool
}

// ResolveRoute turns the caller-facing selectors into a Route.
//
// The slug is translated here, once, and never stored: this is the
// only point where an unknown group can still be answered with a bad
// request rather than a message that sits in the queue and then fails
// delivery for a reason nobody can see from the outside.
func (s *Service) ResolveRoute(ctx context.Context, projID, serverID, groupSlug string) (Route, error) {
	route := Route{ServerID: serverID}
	if groupSlug == "" {
		return route, nil
	}

	if s.Store.SMTPGroup == nil {
		return route, reqErrf("smtp server groups are unavailable")
	}

	g, err := s.Store.SMTPGroup.GetBySlug(ctx, projID, groupSlug)
	if err != nil {
		return route, err
	}

	if g == nil {
		return route, reqErrf("smtp server group %q does not exist", groupSlug)
	}

	route.GroupID = g.ID

	return route, nil
}

// Validate runs every pre-flight check without touching the emails
// table. Returned errors are *RequestError (caller mistakes) or
// infrastructure errors.
//
// Two halves. ValidateShape asks whether the MESSAGE is well formed and
// needs no store, and runs on every path that builds one - the sandbox
// included, which skips the rest by design. The remainder asks whether
// this project may DELIVER it: ownership of the sender, a server to
// carry it, the list a one-click link binds to.
func (s *Service) Validate(ctx context.Context, projID string, req *SendRequest) error {
	if err := s.ValidateShape(req); err != nil {
		return err
	}

	// Ownership of the From domain, before anything about servers.
	// It is the more fundamental failure of the two: being told to
	// configure an SMTP server is unhelpful when the real answer is
	// that this project may not send as this address at all.
	sender := senderAddress(req.From)
	if err := RequireVerifiedSender(ctx, s.Store, projID, sender); err != nil {
		return err
	}

	// Same resolution the processor will run at delivery time, through
	// the same function, so an accepted send is one that something can
	// actually carry - including the platform pool, for a project that
	// has configured no server of its own.
	srv, err := ResolveServer(ctx, s.Store, projID, sender, req.Route)
	if err != nil {
		return err
	}

	if srv == nil {
		return reqErrf("no enabled smtp server accepts sender %q, configure one first", sender)
	}

	// A one-click link is bound to one address. With several
	// recipients on one message there is no correct link to embed, so
	// refuse rather than mint one that would unsubscribe the wrong
	// person.
	if req.UnsubscribeListID != "" {
		if len(req.To) > 1 {
			return reqErrf("a send scoped to an unsubscribe list must have exactly one recipient, got %d", len(req.To))
		}

		l, err := s.Store.UnsubscribeList.Get(ctx, projID, req.UnsubscribeListID)
		if err != nil {
			return err
		}

		// An inactive list still filters the send. It only stops new
		// links being minted, which Send decides.
		if l == nil {
			return reqErrf("unsubscribe list %q not found in this project", req.UnsubscribeListID)
		}
	}

	// Strict sender mode: the project requires every From address to
	// be registered under /api/senders. Platform mail is not one of
	// the project's callers, so the rule does not reach it.
	if req.System {
		return nil
	}

	w, err := s.Store.Project.Get(ctx, projID)
	if err != nil {
		return err
	}

	if w != nil && w.StrictSenders {
		reg, err := s.Store.Sender.GetByEmail(ctx, projID, sender)
		if err != nil {
			return err
		}

		if reg == nil {
			return reqErrf("sender %q is not a registered sender address (strict mode is on for this project)", sender)
		}
	}

	return nil
}

// maxScheduleAhead is the furthest send_at. A waiting message keeps the
// daily partition it was accepted into, whatever the retention window,
// and every queue claim locks every partition there is.
const maxScheduleAhead = 90 * 24 * time.Hour

// ValidateShape is the half of Validate that needs no store: is this a
// message the builder may be handed. Line breaks in anything that
// becomes a header, address syntax, the recipient ceiling, a subject
// and a body, header names against the reserved list, attachment
// sizes, and the List-Unsubscribe pair.
//
// Separate because the sandbox skips the delivery half by design and
// still hands a message to Build. Without this half a sandbox request
// with "\r\nBcc:" in list_unsubscribe_url writes a raw message carrying
// a forged header, and the ceilings an operator configured do not apply
// to a surface any key can reach.
func (s *Service) ValidateShape(req *SendRequest) error {
	// net/mail accepts a bare CR or LF inside a trailing comment -
	// `a@b.c (x\r\nBcc: ...)` parses, and Build writes the string
	// verbatim - so parsing is not the whole check, and the comment
	// would become a second header the platform then signs.
	if strings.ContainsAny(req.From, "\r\n") {
		return reqErrf("from address contains a line break")
	}

	// The address also has to be one SMTP path as it decodes, or a
	// quoted local part carries ESMTP parameters into MAIL FROM.
	if a, err := mail.ParseAddress(req.From); err != nil || !smtpclient.PathSafe(a.Address) {
		return reqErrf("from address %q is invalid", req.From)
	}

	if strings.ContainsAny(req.HeaderTo, "\r\n") || strings.ContainsAny(req.Cc, "\r\n") {
		return reqErrf("a recipient header contains a line break")
	}

	if req.ReplyTo != "" {
		if strings.ContainsAny(req.ReplyTo, "\r\n") {
			return reqErrf("reply_to address contains a line break")
		}

		if _, err := mail.ParseAddress(req.ReplyTo); err != nil {
			return reqErrf("reply_to address %q is invalid", req.ReplyTo)
		}
	}

	if len(req.To) == 0 {
		return reqErrf("at least one recipient is required")
	}

	if s.Sending.MaxRecipients > 0 && len(req.To) > s.Sending.MaxRecipients {
		return reqErrf("too many recipients: %d exceeds the limit of %d", len(req.To), s.Sending.MaxRecipients)
	}

	for _, rcpt := range req.To {
		if strings.ContainsAny(rcpt, "\r\n") {
			return reqErrf("recipient address contains a line break")
		}

		if a, err := mail.ParseAddress(rcpt); err != nil || !smtpclient.PathSafe(a.Address) {
			return reqErrf("recipient address %q is invalid", rcpt)
		}
	}

	if strings.TrimSpace(req.Subject) == "" {
		return reqErrf("subject is required")
	}

	if strings.TrimSpace(req.HTML) == "" && strings.TrimSpace(req.Text) == "" {
		return reqErrf("either html or text body is required")
	}

	// The caller's OWN headers only. The project's defaults were
	// checked when they were saved and are merged in after this.
	if herr := mailheader.Validate(req.Headers); herr != nil {
		if hint := reservedHeaderHint[strings.ToLower(herr.Name)]; herr.Kind == mailheader.KindReserved && hint != "" {
			return reqErrf("%s - %s", herr.Error(), hint)
		}

		return &RequestError{msg: herr.Error()}
	}

	if len(req.Attachments) > 0 {
		if err := s.validateAttachments(req.Attachments); err != nil {
			return &RequestError{msg: err.Error()}
		}
	}

	if req.SendAt != nil && req.SendAt.Before(time.Now().UTC().Add(-time.Minute)) {
		return reqErrf("send_at is in the past")
	}

	if req.SendAt != nil && req.SendAt.After(time.Now().UTC().Add(maxScheduleAhead)) {
		return reqErrf("send_at is too far ahead, a message can be scheduled at most %d days ahead",
			int(maxScheduleAhead/(24*time.Hour)))
	}

	return normalizeUnsubscribeLinks(req)
}

// registeredSender is the project's record for a From address, nil
// when there is none or when the address carries its own display name
// - the record's name is a default for a bare address, never an
// override of what the caller wrote, and the one read here serves both
// the name and the signing decision.
//
// A lookup failure is not fatal: a missing display name or signature
// must never be the reason mail does not go out, and a sender whose
// key cannot be read is logged and sent unsigned.
func (s *Service) registeredSender(ctx context.Context, projID, from string) *smodel.Sender {
	addr := smtpclient.EnvelopeAddress(from)
	if addr == "" {
		return nil
	}

	reg, err := s.Store.Sender.GetByEmail(ctx, projID, strings.ToLower(addr))
	if err != nil {
		slog.Warn("could not read the registered sender",
			"project_id", projID, "sender", addr, "err", err)

		return nil
	}

	return reg
}

// withRegisteredName returns the From to store: the caller's own if it
// already names somebody, otherwise the registered sender's name over
// the same address.
func withRegisteredName(reg *smodel.Sender, from string) string {
	if reg == nil || reg.Name == "" {
		return from
	}

	addr := smtpclient.EnvelopeAddress(from)
	if addr != strings.TrimSpace(from) {
		// The caller sent "Name <addr>" - theirs wins.
		return from
	}

	return smtpclient.FormatAddress(reg.Name, addr)
}

// resolveSystemLinks swaps the reserved {{ mailyard_* }} placeholders
// in the stored message for this message's real URLs.
//
// It runs after the id is minted, because that is what the placeholders
// were standing in for: a template is rendered before any particular
// message exists, so the render substitutes something stable and this
// pass finishes the job.
//
// An absent URL REMOVES its placeholder rather than leaving it. A send
// with no opt-out scope, or an install with no public URL, would
// otherwise ship `/__mailyard_unsubscribe__` as an href, which a mail
// client resolves against nothing and shows as a dead link.
//
// Campaign sends arrive already substituted by the runner, so the guard
// finds nothing and this returns without minting a token.
func (s *Service) resolveSystemLinks(e *emailmodel.Email, unsubURL string) {
	if !hasSystemLinks(e) {
		return
	}

	links := coretracking.Links{Unsubscribe: unsubURL}
	if s.Tracking != nil && s.Tracking.Enabled() {
		links.WebView = s.Tracking.WebViewURL(e.ID)
	}

	e.Subject = coretracking.SubstituteSystemLinks(e.Subject, links)
	e.HTMLBody = coretracking.SubstituteSystemLinks(e.HTMLBody, links)
	e.TextBody = coretracking.SubstituteSystemLinks(e.TextBody, links)
}

// hasSystemLinks reports whether any part of the message still carries
// a placeholder.
//
// Asked before the substitution because minting the web view URL is an
// HMAC, and most messages reference no system variable at all.
func hasSystemLinks(e *emailmodel.Email) bool {
	return coretracking.HasSystemSentinels(e.Subject) ||
		coretracking.HasSystemSentinels(e.HTMLBody) ||
		coretracking.HasSystemSentinels(e.TextBody)
}

// Send validates and persists the email as queued (or scheduled when
// SendAt is set), then wakes the worker. Suppressed recipients are
// filtered out and returned - when every recipient is suppressed the
// row is persisted with status suppressed for the audit trail and
// nothing is delivered. Delivery is asynchronous: poll
// GET /emails/:id/status for the outcome.
func (s *Service) Send(ctx context.Context, projID, createdBy, apiKeyID string, req *SendRequest) (*emailmodel.Email, []string, error) {
	if err := s.Validate(ctx, projID, req); err != nil {
		return nil, nil, err
	}

	// A system message is not the project's to budget or to block:
	// the quota is the plan's and the suppressions are the project's,
	// and a password reset is neither.
	allowed, blocked := req.To, []string(nil)
	var vol quota.Volume
	if !req.System {
		var observe quota.Observer
		if s.Quota != nil {
			observe = s.Quota(projID)
		}

		var err error
		if vol, err = quota.CheckSend(ctx, s.Store, projID, observe); err != nil {
			return nil, nil, err
		}

		allowed, blocked, err = s.Store.Suppression.FilterSuppressedForList(
			ctx, projID, req.UnsubscribeListID, req.To)
		if err != nil {
			return nil, nil, err
		}
	}

	// A scoped send gets its one-click link minted here, bound to the
	// single recipient. See Validate for why there can only be one.
	//
	// The link is only STAMPED here. Substituting it into the body
	// waits until the id exists, below, because the web view variable
	// shares that pass and cannot be built any earlier.
	unsubURL := ""
	mint, err := s.mintsLinks(ctx, projID, req.UnsubscribeListID)
	if err != nil {
		return nil, nil, err
	}

	if mint && len(allowed) == 1 && s.Tracking != nil && s.Tracking.Enabled() {
		addr := strings.ToLower(smtpclient.EnvelopeAddress(allowed[0]))
		unsubURL = s.Tracking.ListUnsubscribeURL(req.UnsubscribeListID, addr)
		// RFC 8058: mailbox providers surface their own unsubscribe
		// control from these headers.
		if req.ListUnsubscribeURL == "" {
			req.ListUnsubscribeURL = unsubURL
			req.ListUnsubscribePost = true
		}
	}

	// The FROM gets the display name the project registered for that
	// address, when the caller did not send one of their own.
	//
	// senders.name was WRITTEN and READ BACK and never put on a message.
	// The console's picker showed "Name <address>" in its list and sent
	// the bare address, so every send from a registered sender arrived as
	// `From: no-reply@faria.co` with no name - reported from a real
	// inbox. Applied here rather than in the console because the API and
	// the console both send one field, and the name belongs to the
	// ADDRESS, not to whoever is composing.
	reg := s.registeredSender(ctx, projID, req.From)
	from := withRegisteredName(reg, req.From)

	if !req.System {
		if err := s.withProjectDefaults(ctx, projID, req); err != nil {
			return nil, nil, err
		}
	}

	now := time.Now().UTC()
	e := &emailmodel.Email{
		ID:                    req.ID,
		ProjectID:             projID,
		CreatedBy:             createdBy,
		APIKeyID:              apiKeyID,
		CredentialID:          req.CredentialID,
		SMTPServerID:          req.Route.ServerID,
		SMTPGroupID:           req.Route.GroupID,
		Sender:                from,
		Recipients:            allowed,
		Subject:               req.Subject,
		TemplateName:          req.TemplateName,
		HTMLBody:              req.HTML,
		TextBody:              req.Text,
		Attachments:           req.Attachments,
		Headers:               withDisplayRecipients(req),
		Tags:                  req.Tags,
		Metadata:              req.Metadata,
		ListUnsubscribeURL:    req.ListUnsubscribeURL,
		ListUnsubscribeMailto: req.ListUnsubscribeMailto,
		UnsubscribeListID:     req.UnsubscribeListID,
		ListUnsubscribePost:   req.ListUnsubscribePost,
		Tracked:               req.Tracked,
		Signing:               signingFor(reg, req.DisableSigning),
		System:                req.System,
		CampaignID:            req.CampaignID,
		Status:                emailmodel.StatusQueued,
		MaxAttempts:           s.MaxAttempts,
		NextAttemptAt:         &now,
		CreatedAt:             now,
	}
	if e.ID == "" {
		e.ID = ids.New()
	}

	s.resolveSystemLinks(e, unsubURL)

	// After the id exists and before the row is written, so the stored
	// body is what actually went out - the email log then shows the
	// message the recipient got, tracking and all. Campaign sends
	// arrive here already processed by the runner and carry Tracked,
	// so this leaves them alone.
	if !e.Tracked && !e.System {
		s.applyTracking(ctx, projID, e, req.Track)
	}

	if len(allowed) == 0 {
		e.Recipients = req.To
		e.Status = emailmodel.StatusSuppressed
		e.ErrorMessage = "all recipients are suppressed"
		e.NextAttemptAt = nil
		if err := s.put(ctx, e, vol); err != nil {
			return nil, nil, err
		}

		s.Log.Info("email: suppressed", "email_id", e.ID, "project_id", projID)
		s.Emit(ctx, whmodel.EventEmailSuppressed, e)

		return e, blocked, nil
	}

	if req.SendAt != nil && req.SendAt.After(now) {
		e.Status = emailmodel.StatusScheduled
		e.ScheduledAt = req.SendAt
		e.NextAttemptAt = req.SendAt
	}

	// Offload attachment bytes to the blob store before persisting -
	// the row then carries metadata plus keys, and the processor
	// rehydrates at send time.
	if err := s.offloadAttachments(ctx, e); err != nil {
		return nil, nil, fmt.Errorf("offload attachments: %w", err)
	}

	if err := s.put(ctx, e, vol); err != nil {
		return nil, nil, err
	}

	if e.Status == emailmodel.StatusQueued {
		s.Wake()
	}

	metrics.EmailsAccepted.Inc()
	s.Log.Info("email: accepted", "email_id", e.ID, "project_id", projID,
		"status", e.Status, "recipients", len(e.Recipients), "suppressed", len(blocked), "system", e.System)
	if !e.System {
		s.Emit(ctx, whmodel.EventEmailQueued, e)
	}

	return e, blocked, nil
}

// mintsLinks reports whether a send scoped to listID gets a one-click
// link: the list exists in the project and is active. An inactive list
// keeps filtering its opt-outs and mints nothing new.
func (s *Service) mintsLinks(ctx context.Context, projID, listID string) (bool, error) {
	if listID == "" {
		return false, nil
	}

	l, err := s.Store.UnsubscribeList.Get(ctx, projID, listID)
	if err != nil {
		return false, err
	}

	return l != nil && l.Active, nil
}

// DryRun runs every check Send runs and writes nothing: the message,
// the sender, the route, the plan's volume and the suppression list.
// It answers the recipients a real send would drop. The volume check
// raises no quota notification, since nothing was sent.
func (s *Service) DryRun(ctx context.Context, projID string, req *SendRequest) ([]string, error) {
	if err := s.Validate(ctx, projID, req); err != nil {
		return nil, err
	}

	if req.System {
		return nil, nil
	}

	if _, err := quota.CheckSend(ctx, s.Store, projID, nil); err != nil {
		return nil, err
	}

	_, blocked, err := s.Store.Suppression.FilterSuppressedForList(ctx, projID, req.UnsubscribeListID, req.To)

	return blocked, err
}

// put writes the row, holding the plan's volume limits when it has
// any. The insert is what counts the send, so it is also the only
// place the limit can be held against concurrent sends.
func (s *Service) put(ctx context.Context, e *emailmodel.Email, vol quota.Volume) error {
	if !vol.Bounded() {
		return s.Store.Email.Put(ctx, e)
	}

	window, err := s.Store.Email.PutWithin(ctx, e, vol.Hourly, vol.Daily)
	if err != nil {
		return err
	}

	if window != "" {
		return vol.Refused(window)
	}

	return nil
}

// Retry re-queues a failed email with a fresh attempt budget.
//
// Three refusals besides the status. A message past a content retention
// window may have lost its body or attachments, and sending what is
// left would deliver an empty or incomplete message. Campaign mail asks
// for the recipient's consent again, see campaignRefusal. And recipients
// suppressed since the failure are dropped, the way a new send drops
// them, so a hard bounce is not sent the same message again.
func (s *Service) Retry(ctx context.Context, projID, id string) (*emailmodel.Email, error) {
	e, err := s.Store.Email.Get(ctx, projID, id)
	if err != nil {
		return nil, err
	}

	if e == nil {
		return nil, nil
	}

	if e.Status != emailmodel.StatusFailed {
		return nil, reqErrf("only failed emails can be retried (status is %q)", e.Status)
	}

	if s.contentRetired(e) {
		return nil, conflictf("the content of this email is past its retention window and may have been removed, " +
			"so it cannot be retried. Send it again as a new message")
	}

	campaign, refused, err := s.campaignRefusal(ctx, projID, e)
	if err != nil {
		return nil, err
	}

	if refused != "" {
		return nil, conflictf("%s", refused)
	}

	recipients := e.Recipients
	if !e.System {
		recipients, _, err = s.Store.Suppression.FilterSuppressedForList(ctx, projID, e.UnsubscribeListID, e.Recipients)
		if err != nil {
			return nil, err
		}

		if len(recipients) == 0 {
			return nil, conflictf("every recipient of this email is now suppressed")
		}
	}

	reset := s.Store.Email.Reset
	if campaign {
		reset = s.Store.Email.ResetCampaign
	}

	ok, err := reset(ctx, projID, id, recipients)
	if err != nil {
		return nil, err
	}

	if !ok {
		return nil, reqErrf("email is no longer in a retryable state")
	}

	s.Wake()

	return s.Store.Email.Get(ctx, projID, id)
}

// campaignRefusal reports whether the email is campaign mail, and why it
// may not be sent again when it may not. An opt-out from a campaign is
// not a suppression, so the runner's own rule is asked. The mark on the
// row is what is left once the campaign is deleted, and then nobody can
// say whether the recipient still agrees.
func (s *Service) campaignRefusal(ctx context.Context, projID string, e *emailmodel.Email) (campaign bool, refused string, err error) {
	if e.System {
		return false, "", nil
	}

	const gone = "the campaign this email belongs to was deleted, so it cannot be retried"

	m, err := s.Store.Campaign.GetMessageByEmail(ctx, e.ID)
	if err != nil {
		return false, "", err
	}

	if m == nil {
		if e.CampaignID != "" {
			return true, gone, nil
		}

		return false, "", nil
	}

	cam, err := s.Store.Campaign.Get(ctx, projID, m.CampaignID)
	if err != nil {
		return true, "", err
	}

	if cam == nil {
		return true, gone, nil
	}

	_, reason, err := subscriberlist.Consent(ctx, s.Store, projID, cam.ListID, m.SubscriberID)
	if err != nil || reason == "" {
		return true, "", err
	}

	return true, "the recipient of this campaign email may no longer be mailed: " + reason, nil
}

// contentRetired reports whether a retention sweep may have cleared the
// message's content: the body is already empty, or the row is older
// than the body or attachment window. The sweep empties the attachment
// list, so the row's age is the only evidence left of what it held.
func (s *Service) contentRetired(e *emailmodel.Email) bool {
	if strings.TrimSpace(e.HTMLBody) == "" && strings.TrimSpace(e.TextBody) == "" {
		return true
	}

	if s.Settings == nil {
		return false
	}

	bodyDays, attDays := retention.ContentWindows(s.Settings)
	now := time.Now().UTC()
	for _, days := range []int{bodyDays, attDays} {
		if days > 0 && e.CreatedAt.Before(now.AddDate(0, 0, -days)) {
			return true
		}
	}

	return false
}

// Cancel withdraws a message that has not been handed to a worker:
// scheduled, or queued and not yet claimed. Anything a worker holds or
// has finished is refused with the state it is in, the same way Retry
// refuses.
func (s *Service) Cancel(ctx context.Context, projID, id string) (*emailmodel.Email, error) {
	e, err := s.Store.Email.Get(ctx, projID, id)
	if err != nil {
		return nil, err
	}

	if e == nil {
		return nil, nil
	}

	switch e.Status {
	case emailmodel.StatusPending, emailmodel.StatusQueued, emailmodel.StatusScheduled:
	default:
		return nil, reqErrf("only a scheduled or queued email can be cancelled (status is %q)", e.Status)
	}

	ok, err := s.Store.Email.Cancel(ctx, projID, id, e.CreatedAt)
	if err != nil {
		return nil, err
	}

	if !ok {
		return nil, reqErrf("email was claimed for delivery before it could be cancelled")
	}

	e, err = s.Store.Email.Get(ctx, projID, id)
	if err != nil || e == nil {
		return e, err
	}

	s.Emit(ctx, whmodel.EventEmailCancelled, e)
	if s.Cancelled != nil {
		s.Cancelled(ctx, projID, id)
	}

	return e, nil
}

// offloadAttachments moves inline base64 content into the blob store,
// keyed under the email id. No-op without a store.
func (s *Service) offloadAttachments(ctx context.Context, e *emailmodel.Email) error {
	if s.Blob == nil {
		return nil
	}

	for i := range e.Attachments {
		a := &e.Attachments[i]
		if a.Content == "" || a.StorageKey != "" || a.TemplateAttachmentID != "" || a.TemplateAssetID != "" {
			continue
		}

		raw, err := base64.StdEncoding.DecodeString(a.Content)
		if err != nil {
			// Validation upstream already decoded this - treat a
			// mismatch here as a caller mistake.
			return reqErrf("attachment %q is not valid base64", a.Filename)
		}

		key := fmt.Sprintf("emails/%s/%d_%s", e.ID, i, blob.SanitizeFilename(a.Filename))
		if err := s.Blob.Put(ctx, key, bytes.NewReader(raw), a.ContentType); err != nil {
			return err
		}

		a.StorageKey = key
		a.Size = int64(len(raw))
		a.Content = ""
	}

	return nil
}

// validateAttachments checks the caller's own attachments, and counts
// the template's references and embedded images, which carry a size and
// no content, toward the total.
func (s *Service) validateAttachments(atts []emailmodel.Attachment) error {
	var own []emailmodel.Attachment
	var total int64
	for _, a := range atts {
		if a.TemplateAttachmentID == "" && a.TemplateAssetID == "" {
			own = append(own, a)
			total += decodedLen(a.Content)
			continue
		}

		total += a.Size
	}

	maxTotal := s.Sending.MaxTotalAttachmentSize
	if err := smtpclient.ValidateAttachments(toClientAttachments(own), s.Sending.MaxAttachmentSize, maxTotal); err != nil {
		return err
	}

	if total > maxTotal {
		return fmt.Errorf("total attachment size exceeds maximum of %d bytes", maxTotal)
	}

	return nil
}

// decodedLen is the decoded size of valid padded base64.
func decodedLen(b64 string) int64 {
	n := base64.StdEncoding.DecodedLen(len(b64))
	if strings.HasSuffix(b64, "==") {
		n -= 2
	} else if strings.HasSuffix(b64, "=") {
		n--
	}

	return int64(n)
}

// ErrAttachmentGone reports a message attachment whose referenced
// template attachment or builder image is no longer stored.
var ErrAttachmentGone = errors.New("attachment is no longer stored")

// LoadAttachment returns the decoded bytes of one attachment of a
// message in projID: its own inline content or blob object, the
// template attachment it references, deleted or not, or the builder
// image it embeds. Every reader of message attachment bytes goes
// through here or attachmentContent.
func LoadAttachment(ctx context.Context, ts store.TemplateStore, bs blob.Store, cache *attachcache.Cache, projID string, a *emailmodel.Attachment) ([]byte, error) {
	if !isTemplateReference(a) && !isAssetReference(a) {
		return blob.Load(ctx, bs, a.StorageKey, a.Content, a.Filename)
	}

	b64, err := attachmentContent(ctx, ts, bs, cache, projID, a)
	if err != nil {
		return nil, err
	}

	return base64.StdEncoding.DecodeString(b64)
}

// attachmentContent is LoadAttachment answering base64, which is what a
// message carries. A template reference or an embedded image comes
// from the cache.
func attachmentContent(ctx context.Context, ts store.TemplateStore, bs blob.Store, cache *attachcache.Cache, projID string, a *emailmodel.Attachment) (string, error) {
	if isTemplateReference(a) {
		return templateAttachmentContent(ctx, ts, bs, cache, projID, a)
	}

	if isAssetReference(a) {
		return assetContent(ctx, ts, bs, cache, projID, a)
	}

	raw, err := blob.Load(ctx, bs, a.StorageKey, a.Content, a.Filename)
	if err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(raw), nil
}

// isTemplateReference reports an attachment whose bytes are a template
// attachment's rather than its own.
func isTemplateReference(a *emailmodel.Attachment) bool {
	return a.TemplateAttachmentID != "" && a.Content == ""
}

// isAssetReference reports an attachment whose bytes are a builder
// image's.
func isAssetReference(a *emailmodel.Attachment) bool {
	return a.TemplateAssetID != "" && a.Content == ""
}

// assetContent returns an embedded builder image as base64, through the
// cache under a key of its own. The bytes of one image id never change.
func assetContent(ctx context.Context, ts store.TemplateStore, bs blob.Store, cache *attachcache.Cache, projID string, a *emailmodel.Attachment) (string, error) {
	return cache.Get(ctx, projID+"/asset/"+a.TemplateAssetID, func(ctx context.Context) (string, error) {
		ta, err := ts.GetAsset(ctx, projID, a.TemplateAssetID)
		if err != nil {
			return "", err
		}

		if ta == nil {
			return "", fmt.Errorf("image %q: %w", a.Filename, ErrAttachmentGone)
		}

		raw, err := blob.Load(ctx, bs, ta.StorageKey, ta.Content, a.Filename)
		if err != nil {
			return "", err
		}

		return base64.StdEncoding.EncodeToString(raw), nil
	})
}

// templateAttachmentContent returns a referenced template attachment as
// base64, through the cache. A missing row is an error and never kept.
func templateAttachmentContent(ctx context.Context, ts store.TemplateStore, bs blob.Store, cache *attachcache.Cache, projID string, a *emailmodel.Attachment) (string, error) {
	return cache.Get(ctx, projID+"/"+a.TemplateAttachmentID, func(ctx context.Context) (string, error) {
		ta, err := ts.GetAttachmentAny(ctx, projID, a.TemplateAttachmentID)
		if err != nil {
			return "", err
		}

		if ta == nil {
			return "", fmt.Errorf("attachment %q: %w", a.Filename, ErrAttachmentGone)
		}

		raw, err := blob.Load(ctx, bs, ta.StorageKey, ta.Content, a.Filename)
		if err != nil {
			return "", err
		}

		return base64.StdEncoding.EncodeToString(raw), nil
	})
}

// hasBytesElsewhere reports whether an attachment's bytes are not in
// its own Content and have to be loaded.
func hasBytesElsewhere(a *emailmodel.Attachment) bool {
	return a.Content == "" && (a.StorageKey != "" || a.TemplateAttachmentID != "" || a.TemplateAssetID != "")
}

// toClientAttachments converts the model attachments to the transport
// type (identical fields, distinct packages by design).
func toClientAttachments(in []emailmodel.Attachment) []smtpclient.Attachment {
	out := make([]smtpclient.Attachment, len(in))
	for i, a := range in {
		out[i] = smtpclient.Attachment{Filename: a.Filename, Content: a.Content, ContentType: a.ContentType, ContentID: a.ContentID}
	}

	return out
}
