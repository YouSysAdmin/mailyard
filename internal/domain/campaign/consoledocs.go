// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package campaign

import "github.com/yousysadmin/mailyard/internal/core/apidoc"

// ConsoleDocs describes this domain's slice of the console API.
//
// Generated, then kept honest by TestEveryConsoleRouteIsDocumented:
// the routes come from routes.go and the shapes from the response
// types each handler actually constructs, which is readable only
// because every handler returns a declared type rather than a map.
// Edit the summaries and descriptions freely - they are the half a
// generator cannot know.
func ConsoleDocs() []apidoc.Route {
	return []apidoc.Route{
		{
			Method:      "GET",
			Path:        "/campaigns/",
			Summary:     "List",
			Description: "Needs the `campaigns:read` permission. Newest first, the whole list unless `limit` asks for a page.",
			Query: []apidoc.Param{
				{Name: "status", Description: "One status, or several separated by commas: draft, scheduled, sending, paused, sent, cancelled."},
				{Name: "q", Description: "Part of the name, case-insensitive."},
				{Name: "limit", Type: "integer", Description: "Page size, at most 200. Without it the whole list is answered."},
				{Name: "offset", Type: "integer", Description: "Rows to skip."},
			},
			Responses: []apidoc.Response{apidoc.OK("The result.", ListResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/campaigns/",
			Summary:     "Create",
			Description: "Needs the `campaigns:write` permission.",
			Request:     upsertInput{},
			Responses:   []apidoc.Response{apidoc.Created("The result.", CampaignResponse{})},
		},
		{
			Method:  "DELETE",
			Path:    "/campaigns/:id",
			Summary: "Delete",
			Description: "Only a draft, or a cancelled campaign none of whose messages was sent or is " +
				"still waiting. Anything else answers 409, because the unsubscribe links in " +
				"delivered mail need the campaign. Needs the `campaigns:delete` permission.",
			PathParams: []apidoc.Param{{Name: "id"}},
			Responses:  []apidoc.Response{apidoc.NoContent, apidoc.Conflict},
		},
		{
			Method:      "GET",
			Path:        "/campaigns/:id",
			Summary:     "Get",
			Description: "Needs the `campaigns:read` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The result.", CampaignDetailResponse{})},
		},
		{
			Method:      "PATCH",
			Path:        "/campaigns/:id",
			Summary:     "Update",
			Description: "Needs the `campaigns:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Request:     upsertInput{},
			Responses:   []apidoc.Response{apidoc.OK("The result.", CampaignResponse{})},
		},
		{
			Method:      "GET",
			Path:        "/campaigns/:id/analytics",
			Summary:     "Analytics",
			Description: "Needs the `campaigns:read` permission. `from` and `to` bound the daily series, the link tallies are over the campaign's life.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Query:       []apidoc.Param{{Name: "from", Description: "A date (2026-08-01) or an RFC 3339 timestamp, inclusive."}, {Name: "to", Description: "A date, which includes that whole day, or an RFC 3339 timestamp, exclusive."}},
			Responses:   []apidoc.Response{apidoc.OK("The result.", AnalyticsResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/campaigns/:id/cancel",
			Summary:     "Cancel",
			Description: "Needs the `campaigns:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The campaign, in its new state.", CampaignResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/campaigns/:id/duplicate",
			Summary:     "Duplicate",
			Description: "Needs the `campaigns:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.Created("The result.", CampaignResponse{})},
		},
		{
			Method:      "GET",
			Path:        "/campaigns/:id/messages",
			Summary:     "Messages",
			Description: "Needs the `campaigns:read` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Query: []apidoc.Param{
				{Name: "status", Enum: []string{"pending", "queued", "sent", "failed", "skipped"}},
				{Name: "email", Description: "One whole subscriber address, without regard to case: that subscriber's row in this campaign."},
				{Name: "limit", Type: "integer"},
				{Name: "cursor", Description: "The next_cursor of the previous page."},
			},
			Responses: []apidoc.Response{apidoc.OK("The result.", MessageListResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/campaigns/:id/pause",
			Summary:     "Pause",
			Description: "Needs the `campaigns:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The campaign, in its new state.", CampaignResponse{})},
		},
		{
			Method:  "POST",
			Path:    "/campaigns/:id/preview",
			Summary: "Preview",
			Description: "Renders the campaign for one subscriber, exactly as a send would - " +
				"variant overrides, the subscriber's language and custom fields included - " +
				"and stores nothing. Without `subscriber_id` the campaign's own template_data " +
				"renders alone - the template's sample data is never used, since a send never " +
				"reads it. System links are left out, since no message exists for them to " +
				"point at. Needs the `campaigns:read` permission.",
			PathParams: []apidoc.Param{{Name: "id"}},
			Request:    previewInput{},
			Responses:  []apidoc.Response{apidoc.OK("The rendered message.", PreviewResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/campaigns/:id/resume",
			Summary:     "Resume",
			Description: "Needs the `campaigns:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The campaign, in its new state.", CampaignResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/campaigns/:id/send",
			Summary:     "Send",
			Description: "Needs the `campaigns:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Request:     sendInput{},
			Responses:   []apidoc.Response{apidoc.OK("The result.", CampaignResponse{})},
		},
	}
}
