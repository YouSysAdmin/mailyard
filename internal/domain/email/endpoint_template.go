// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package email

import (
	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/domain"
	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
)

// SendTemplate renders a stored template and queues the result.
func (h *Handler) SendTemplate(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[templateSendInput](c)
	if !ok {
		return resp
	}

	base := &sendInput{From: in.From, ReplyTo: in.ReplyTo, To: in.To, Cc: in.Cc, Bcc: in.Bcc, Headers: in.Headers,
		Attachments: in.Attachments, SendAt: in.SendAt,
		UnsubscribeListID:     in.UnsubscribeListID,
		ListUnsubscribeURL:    in.ListUnsubscribeURL,
		ListUnsubscribeMailto: in.ListUnsubscribeMailto,
		ListUnsubscribePost:   in.ListUnsubscribePost,
		Sandbox:               in.Sandbox,
		SandboxRetentionDays:  in.SandboxRetentionDays,
		DisableSigning:        in.DisableSigning,
		Tags:                  in.Tags,
		Metadata:              in.Metadata}
	req, err := base.toRequest()
	if err != nil {
		return response.BadRequest(c, err.Error())
	}

	ref := &TemplateRef{ID: in.TemplateID, Name: in.TemplateName, Language: in.Language, Data: in.Data}

	svc := NewService(h.Runtime)

	// The template is RENDERED and only then captured. Capturing the
	// unrendered source would hand a developer a message full of
	// placeholders and tell them nothing about the thing they are
	// testing, which is what the template produces for this data.
	if want, refusal := sandboxIntent(rc, base); refusal != "" {
		return response.BadRequest(c, refusal)
	} else if want {
		if denied := optInRefusal(rc); denied != "" {
			return response.Forbidden(c, denied)
		}

		out, t, rerr := svc.RenderTemplate(c.Context(), rc.Project.ID, ref)
		if rerr != nil {
			return sendFailure(c, rerr)
		}

		// A capture is not a delivery, so the per-message links the
		// reserved variables stand for do not exist. Stripped rather
		// than left, or the raw view - whose whole promise is "exactly
		// what would have been sent" - shows an internal path.
		StripSystemLinks(out)

		req.Subject, req.HTML, req.Text, req.TemplateName = out.Subject, out.HTML, out.Text, t.Name
		// The message half of Validate, on the rendered result: a
		// capture is a message the builder is handed, and the sandbox
		// is not a way around a line break in a header.
		if verr := svc.ValidateShape(req); verr != nil {
			return sendFailure(c, verr)
		}

		// dry_run persists nothing, and a capture is persistence - it
		// consumed a sandbox slot and evicted a real capture. The
		// render and the check above are what a sandbox send exercises.
		if in.DryRun {
			return response.Success(c, TemplateDryRunResponse{
				DryRun: true, Valid: true, Template: t.Name, Preview: out,
			})
		}

		if aerr := svc.AttachTemplateFiles(c.Context(), rc.Project.ID, t, req); aerr != nil {
			return response.Internal(c, aerr)
		}

		return h.captureOnce(c, rc, req, in.SandboxRetentionDays)
	}

	if req.Route, err = svc.ResolveRoute(c.Context(), rc.Project.ID, in.SMTPServerID, in.SMTPGroup); err != nil {
		return sendFailure(c, err)
	}

	if in.DisableTracking {
		req.Track = TrackOff
	}

	if in.DryRun {
		out, t, err := svc.RenderTemplate(c.Context(), rc.Project.ID, ref)
		if err != nil {
			return sendFailure(c, err)
		}

		// Nothing is persisted, so no id is minted and the reserved
		// variables have nothing to resolve to.
		StripSystemLinks(out)

		req.Subject = out.Subject
		req.HTML = out.HTML
		req.Text = out.Text
		if _, err := svc.DryRun(c.Context(), rc.Project.ID, req); err != nil {
			return sendFailure(c, err)
		}

		return response.Success(c, TemplateDryRunResponse{
			DryRun: true, Valid: true, Template: t.Name, Preview: out,
		})
	}

	return h.sendOnce(c, rc, func() (*emailmodel.Email, []string, error) {
		return svc.SendWithTemplate(c.Context(), rc.Project.ID, callerID(rc), apiKeyID(rc), ref, req)
	})
}

// Batch queues up to 100 sends in one call and reports per-item
// outcomes (207-style in a 200 body).
func (h *Handler) Batch(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[batchInput](c)
	if !ok {
		return resp
	}

	// Batch does not capture, and it must therefore REFUSE rather than
	// fall through. Falling through would deliver, for real, on the
	// one credential an operator handed out specifically so it could
	// not - and would look like success while doing it. A per-item
	// sandbox result shape is the missing piece, not the intent.
	if rc != nil && rc.APIKey != nil && rc.APIKey.Sandbox {
		return response.BadRequest(c,
			"batch sends are not available on a sandbox api key - "+
				"send the items individually, or use a key without the sandbox flag")
	}

	var ref *TemplateRef
	if in.TemplateID != "" || in.TemplateName != "" {
		ref = &TemplateRef{ID: in.TemplateID, Name: in.TemplateName, Language: in.Language}
	}

	// A conversion, not a field-by-field literal. The two types are
	// structurally identical by design (DTO with tags, domain type
	// without), and the conversion is what keeps them that way: add a
	// field to one and this stops compiling, where a literal would
	// silently drop the new field.
	items := make([]BatchItem, len(in.Items))
	for i, it := range in.Items {
		items[i] = BatchItem(it)
	}

	svc := NewService(h.Runtime)
	results := svc.SendBatch(c.Context(), rc.Project.ID, callerID(rc), apiKeyID(rc), in.From, in.ReplyTo, ref, items)
	accepted := 0
	for _, r := range results {
		if r.Error == "" {
			accepted++
		}
	}

	return response.Success(c, BatchResponse{
		Total: len(results), Accepted: accepted, Results: results,
	})
}

// RenderPreview renders a template send without queueing anything.
func (h *Handler) RenderPreview(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[renderPreviewInput](c)
	if !ok {
		return resp
	}

	svc := NewService(h.Runtime)
	out, t, err := svc.RenderTemplate(c.Context(), rc.Project.ID,
		&TemplateRef{ID: in.TemplateID, Name: in.TemplateName, Language: in.Language, Data: in.Data})
	if err != nil {
		return sendFailure(c, err)
	}

	StripSystemLinks(out)

	return response.Success(c, PreviewResponse{Template: t.Name, Preview: out})
}

// SendTest sends a template to a handful of addresses for a live
// check from the editor. Registered on the templates route group
// (POST /api/templates/:id/send-test), which asks for emails:write too.
func (h *Handler) SendTest(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[testSendInput](c)
	if !ok {
		return resp
	}

	// The template is the path, so a missing one is a missing resource
	// rather than a bad body.
	t, err := h.Runtime.Store.Template.Get(c.Context(), rc.Project.ID, c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if t == nil {
		return response.NotFound(c, "template not found")
	}

	svc := NewService(h.Runtime)
	ref := &TemplateRef{ID: t.ID, Language: in.Language, Data: in.Data}
	e, blocked, err := svc.SendWithTemplate(c.Context(), rc.Project.ID, callerID(rc), apiKeyID(rc),
		ref, &SendRequest{From: in.From, To: in.To})
	if err != nil {
		return sendFailure(c, err)
	}

	return response.Created(c, SendResponse{Email: e, Suppressed: emptyIfNil(blocked)})
}
