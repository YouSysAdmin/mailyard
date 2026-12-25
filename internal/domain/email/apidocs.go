// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package email

import "github.com/yousysadmin/mailyard/internal/core/apidoc"

// APIDocs describes this domain's slice of the machine API.
//
// It lives here rather than beside the route registrations because the
// request types are unexported: sendInput and its siblings are this
// package's business, and exporting them just so a central table could
// name them would widen an API to serve documentation.
//
// Shapes are reflected from those types. What is written by hand is
// only what reflection cannot know - what an endpoint is for and which
// refusals it can produce.
func APIDocs() []apidoc.Route {
	return []apidoc.Route{
		{
			Method:     "POST",
			Path:       "/emails/send",
			Permission: "emails:write",
			Summary:    "Queue one email",
			Description: "Delivery is asynchronous: the call returns as soon as the " +
				"message is stored, and the returned id is what you poll. " +
				"Set `dry_run` to validate and render without storing or sending, " +
				"which answers 200 instead of 201. " +
				"`headers` carries up to 20 custom headers, written over the " +
				"project's default headers - one named here wins, case-insensitively. " +
				"A header the builder owns (From, To, Subject, Date, Message-ID, " +
				"the X-Mailyard- namespace and the rest) is refused with a 400 " +
				"naming it and, where there is one, the field to use instead. " +
				"A SANDBOX credential answers 201 with a different body - " +
				"`{\"sandbox_email\": {...}, \"sandboxed\": true}` - because the " +
				"message was captured rather than queued. OpenAPI carries one " +
				"schema per status, so that shape is named here rather than " +
				"listed above. An ordinary credential may set `sandbox: true` to capture one " +
				"message, which needs the `sandbox:write` permission and answers 403 without it. " +
				"An `Idempotency-Key` header, up to 255 characters and scoped to the project, " +
				"makes a retry safe: a second request carrying the same key answers 200 with " +
				"what the first one produced - the message it queued, or the capture it stored - " +
				"and `replayed: true`, to a caller allowed to read it (`emails:read`, " +
				"`sandbox:read` for a capture) and 409 to anyone else, a duplicate arriving " +
				"while the first is still running answers 409, and the key is forgotten after " +
				"a day. Captures and real sends keep their keys apart. " +
				"A request that fails releases its key. " +
				"`send_at` may be at most 90 days ahead.",
			Request: sendInput{},
			Responses: []apidoc.Response{
				apidoc.Created("Queued.", SendResponse{}),
				apidoc.OK("A dry run: validated and rendered, nothing stored or sent.", DryRunResponse{}),
				apidoc.BadRequest,
				apidoc.OverQuota,
			},
		},
		{
			Method:     "POST",
			Path:       "/emails/send-template",
			Permission: "emails:write",
			Summary:    "Render a stored template and queue the result",
			Description: "Name the template by `template_id` or `template_name`. " +
				"Attachments registered on the template are appended automatically. " +
				"`headers` behaves as on /emails/send. " +
				"A SANDBOX credential answers 201 with " +
				"`{\"sandbox_email\": {...}, \"sandboxed\": true}` instead, for the " +
				"reason given on /emails/send. `sandbox: true`, `Idempotency-Key` and " +
				"`send_at` behave as on /emails/send.",
			Request: templateSendInput{},
			Responses: []apidoc.Response{
				apidoc.Created("Queued.", SendResponse{}),
				apidoc.OK("A dry run, carrying what the template rendered to.", TemplateDryRunResponse{}),
				apidoc.BadRequest,
				apidoc.OverQuota,
			},
		},
		{
			Method:     "POST",
			Path:       "/emails/batch",
			Permission: "emails:write",
			Summary:    "Queue up to 100 emails in one call",
			Description: "With a template reference every item renders it against its own " +
				"`data`. Without one each item carries its own subject and body. " +
				"One bad item does not sink the rest, which is why this answers 200 " +
				"and reports per-item outcomes.\n\n" +
				"A sandbox-flagged key is REFUSED here rather than falling through: " +
				"falling through would deliver for real on the one credential handed " +
				"out so that it could not.",
			Request: batchInput{},
			Responses: []apidoc.Response{
				apidoc.OK("Per-item outcomes.", BatchResponse{}),
				apidoc.BadRequest,
				apidoc.OverQuota,
			},
		},
		{
			Method:      "POST",
			Path:        "/emails/preview",
			Permission:  "emails:read",
			Summary:     "Render a template without sending",
			Description: "Read-only despite being a POST: the body carries the data to render against.",
			Request:     renderPreviewInput{},
			Responses: []apidoc.Response{
				apidoc.OK("The rendered subject and bodies.", PreviewResponse{}),
				apidoc.BadRequest,
			},
		},
		{
			Method:     "POST",
			Path:       "/emails/verify",
			Permission: "emails:read",
			Summary:    "Judge whether an address is worth sending to",
			Description: "Syntax, disposable-domain, role-account and MX checks, with this " +
				"project's own suppression and bounce history layered on top - those two " +
				"are re-read every call, so a cached verdict cannot claim an address is " +
				"fine seconds after you blocked it.\n\n" +
				"There is deliberately no SMTP mailbox probe: probing gets the sending IP " +
				"blocklisted and providers accept-then-bounce anyway, so " +
				"`mailbox_verified` is permanently false. Requires `email_verify.enabled`.",
			Request: verifyInput{},
			Query: []apidoc.Param{
				{Name: "fresh", Type: "boolean", Description: "Skip the cache and re-run the DNS checks."},
			},
			Responses: []apidoc.Response{
				apidoc.OK("The verdict.", VerifyResponse{}),
				apidoc.BadRequest,
			},
		},
		{
			Method:     "GET",
			Path:       "/emails",
			Permission: "emails:read",
			Summary:    "List sent and queued emails",
			Description: "Cursor paged, newest first: follow `next_cursor` until it comes back empty. " +
				"Every filter is ANDed with the others.",
			Query: []apidoc.Param{
				{Name: "status", Description: "One status, or several separated by commas. " +
					"Values: pending, queued, scheduled, processing, sent, failed, suppressed, cancelled."},
				{Name: "sender", Description: "The From mailbox, or part of it - see match."},
				{Name: "recipient", Description: "Any recipient, Cc and Bcc included, or part of one - see match."},
				{Name: "match", Enum: []string{"contains", "exact"}, Description: "How sender and recipient are matched: contains, the default, is part of the stored value, exact is one whole address, found bare or inside a mailbox with a display name. Both without regard to case."},
				{Name: "template", Description: "The name of the template the message was rendered from."},
				{Name: "tag", Description: "Only messages carrying this tag."},
				{Name: "api_key_id", Format: "uuid", Description: "Only mail accepted through this API key."},
				{Name: "smtp_server_id", Format: "uuid", Description: "Only mail delivered through this server."},
				{Name: "from", Description: "Created at or after this date (2026-08-01) or RFC 3339 instant."},
				{Name: "to", Description: "Created before this instant. A bare date includes that whole day."},
				{Name: "after", Description: "Created strictly after this instant, which is how a poller asks for what is new since the last row it saw."},
				{Name: "search", Description: "Match a recipient address exactly, or a substring of the subject, without regard to case. The body is not searched."},
				{Name: "limit", Type: "integer", Description: "Page size. Over-asking is clamped, never refused."},
				{Name: "cursor", Description: "The next_cursor of the previous page."},
			},
			Responses: []apidoc.Response{
				apidoc.OK("Newest first.", ListResponse{}),
				apidoc.BadRequest,
			},
		},
		{
			Method:     "GET",
			Path:       "/emails/stats",
			Permission: "emails:read",
			Summary:    "Count emails by delivery status",
			Query:      []apidoc.Param{{Name: "from", Description: "A date (2026-08-01) or an RFC 3339 timestamp, inclusive."}, {Name: "to", Description: "A date, which includes that whole day, or an RFC 3339 timestamp, exclusive."}},
			Responses:  []apidoc.Response{apidoc.OK("Counts keyed by status.", StatsResponse{})},
		},
		{
			Method:      "GET",
			Path:        "/emails/limits",
			Permission:  "emails:read",
			Summary:     "What a send may carry on this installation",
			Description: "For validating client-side before paying for a round trip.",
			Responses:   []apidoc.Response{apidoc.OK("The limits.", LimitsResponse{})},
		},
		{
			Method:     "GET",
			Path:       "/emails/:id",
			Permission: "emails:read",
			Summary:    "One email with its full delivery record",
			PathParams: []apidoc.Param{{Name: "id", Format: "uuid"}},
			Responses: []apidoc.Response{
				apidoc.OK("The email.", EmailResponse{}),
				apidoc.NotFound,
			},
		},
		{
			Method:      "GET",
			Path:        "/emails/:id/tracked-links",
			Permission:  "emails:read",
			Summary:     "Original destinations behind the click redirects",
			Description: "Keyed by link hash. Empty when the message was not tracked.",
			PathParams:  []apidoc.Param{{Name: "id", Format: "uuid"}},
			Responses: []apidoc.Response{
				apidoc.OK("The links.", TrackedLinksResponse{}),
				apidoc.NotFound,
			},
		},
		{
			Method:      "GET",
			Path:        "/emails/:id/status",
			Permission:  "emails:read",
			Summary:     "Delivery status only",
			Description: "The polling endpoint: cheaper than the full record, which carries the bodies.",
			PathParams:  []apidoc.Param{{Name: "id", Format: "uuid"}},
			Responses: []apidoc.Response{
				apidoc.OK("The status.", StatusResponse{}),
				apidoc.NotFound,
			},
		},
		{
			Method:     "POST",
			Path:       "/emails/:id/retry",
			Permission: "emails:write",
			Summary:    "Requeue a failed email",
			Description: "Only a message in a terminal failed state can be retried. A message older than the " +
				"body or attachment retention window answers 409, since its content may be gone, and so " +
				"does one whose every recipient is now suppressed. Recipients suppressed since the failure " +
				"are dropped from the retry. Campaign mail also answers 409 when the subscriber is gone, " +
				"is no longer subscribed or has opted out of the campaign's list, and when the campaign " +
				"was deleted.",
			PathParams: []apidoc.Param{{Name: "id", Format: "uuid"}},
			Responses: []apidoc.Response{
				apidoc.OK("The requeued email.", EmailResponse{}),
				apidoc.BadRequest,
				apidoc.NotFound,
				apidoc.Conflict,
			},
		},
		{
			Method:      "POST",
			Path:        "/emails/:id/cancel",
			Permission:  "emails:write",
			Summary:     "Cancel a message that has not gone out",
			Description: "A scheduled message, or a queued one no worker has claimed yet, becomes `cancelled` and is never sent. Anything a worker holds or has finished is refused, naming its state.",
			PathParams:  []apidoc.Param{{Name: "id", Format: "uuid"}},
			Responses: []apidoc.Response{
				apidoc.OK("The cancelled email.", EmailResponse{}),
				apidoc.BadRequest,
				apidoc.NotFound,
			},
		},
	}
}
