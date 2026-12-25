// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package stylesheet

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
			Method:  "GET",
			Path:    "/stylesheets/",
			Summary: "List",
			Description: "Needs the `templates:read` permission. By name, with the CSS. An answer ends " +
				"early once it carries 2 MiB of CSS: while `offset` plus the rows received is " +
				"less than `total`, ask again from there.",
			Query: []apidoc.Param{
				{Name: "limit", Type: "integer", Description: "Page size, at most 200. Without it only the size of the CSS ends an answer."},
				{Name: "offset", Type: "integer", Description: "Rows to skip."},
			},
			Responses: []apidoc.Response{apidoc.OK("The result.", ListResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/stylesheets/",
			Summary:     "Create",
			Description: "Needs the `templates:write` permission. A project may hold 500, and one more is refused with 429.",
			Request:     upsertInput{},
			Responses:   []apidoc.Response{apidoc.Created("The result.", StylesheetResponse{})},
		},
		{
			Method:      "DELETE",
			Path:        "/stylesheets/:id",
			Summary:     "Delete",
			Description: "Needs the `templates:delete` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.NoContent},
		},
		{
			Method:      "GET",
			Path:        "/stylesheets/:id",
			Summary:     "Get",
			Description: "Needs the `templates:read` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The result.", StylesheetResponse{})},
		},
		{
			Method:      "PUT",
			Path:        "/stylesheets/:id",
			Summary:     "Update",
			Description: "Needs the `templates:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Request:     upsertInput{},
			Responses:   []apidoc.Response{apidoc.OK("The result.", StylesheetResponse{})},
		},
	}
}
