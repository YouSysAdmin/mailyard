// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relaynode

import "github.com/yousysadmin/mailyard/internal/core/apidoc"

// ConsoleDocs describes this domain's slice of the console API.
//
// Generated, then kept honest by TestEveryConsoleRouteIsDocumented:
// the routes come from routes.go and the shapes from the response
// types each handler actually constructs, which is readable only
// because every handler returns a declared type rather than a map.
// Edit the summaries and descriptions freely - they are the half a
// generator cannot know.
//
// The first ten entries are the console-facing routes, the last six
// are what a NODE calls under /api/relay-nodes. The node-facing routes
// are mounted only when relay_nodes.enabled is set, so a document from
// an installation with it off describes six routes that answer 404 -
// which is what the description of that group says.
func ConsoleDocs() []apidoc.Route {
	return []apidoc.Route{
		{
			Method:      "GET",
			Path:        "/my/relay-nodes/",
			Summary:     "List mine",
			Description: "Needs the `smtp:read` permission.",
			Responses:   []apidoc.Response{apidoc.OK("The calling project's nodes.", listOutput{})},
		},
		{
			Method:      "DELETE",
			Path:        "/my/relay-nodes/:id",
			Summary:     "Delete mine",
			Description: "Needs the `smtp:delete` permission. Answers 403 while a platform administrator has the node suspended.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.NoContent},
		},
		{
			Method:      "POST",
			Path:        "/my/relay-nodes/:id/approve",
			Summary:     "Approve mine",
			Description: "Needs the `smtp:write` permission. Answers 403 while a platform administrator has the node suspended.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The result.", StatusResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/my/relay-nodes/:id/suspend",
			Summary:     "Suspend mine",
			Description: "Needs the `smtp:write` permission.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The result.", StatusResponse{})},
		},
		{
			Method:      "GET",
			Path:        "/relay-nodes/",
			Summary:     "List",
			Description: "Platform admin.",
			Responses:   []apidoc.Response{apidoc.OK("Every enrolled node.", listOutput{})},
		},
		{
			Method:  "DELETE",
			Path:    "/relay-nodes/authority",
			Summary: "Destroy the relay authority",
			Description: "Platform admin. The emergency lever: the private authority that " +
				"signs every node certificate is destroyed, and every node identity goes " +
				"with it.\n\n" +
				"The node identities are not an extra. Destroying the authority alone " +
				"leaves each node holding a certificate signed by a key that is gone - " +
				"still heartbeating, still listed as alive, and undeliverable-to.\n\n" +
				"A new authority is created the moment something enrols. Each node has to " +
				"enrol AGAIN, which means giving it its enrolment token: a node holding a " +
				"stored identity never re-enrols by itself. Other API nodes keep the old " +
				"authority cached until they restart.",
			Responses: []apidoc.Response{
				apidoc.OK("Destroyed.", ResetAuthorityResponse{}),
				apidoc.BadRequest,
			},
		},
		{
			Method:      "DELETE",
			Path:        "/relay-nodes/:id",
			Summary:     "Delete",
			Description: "Platform admin.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.NoContent},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/:id/approve",
			Summary:     "Approve",
			Description: "Platform admin.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The result.", StatusResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/:id/suspend",
			Summary:     "Suspend",
			Description: "Platform admin. A project's node is suspended apart from the project's own status, so the project cannot approve or remove it until the suspension is lifted.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The result.", StatusResponse{})},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/:id/lift-suspension",
			Summary:     "Lift a platform suspension",
			Description: "Platform admin. Takes back the platform's suspension of a project's node and nothing else: the node returns to the status its project left it in. A platform node is put back with approve instead, and answers 400 here.",
			PathParams:  []apidoc.Param{{Name: "id"}},
			Responses:   []apidoc.Response{apidoc.OK("The status the node returned to.", StatusResponse{}), apidoc.BadRequest},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/heartbeat",
			Summary:     "Heartbeat",
			Description: "Authenticated by the node id and control token from enrolment.",
			Request:     heartbeatInput{},
			Responses:   []apidoc.Response{apidoc.OK("The result.", heartbeatOutput{})},
		},
		{
			Method:  "POST",
			Path:    "/relay-nodes/inbound",
			Summary: "Forward a message a node's own MX received",
			Description: "Authenticated by the node id and control token from enrolment. " +
				"Platform nodes only. The status field says what happened to the mail " +
				"- accepted, duplicate or refused - and all three are final.",
			Request:   inboundInput{},
			Responses: []apidoc.Response{apidoc.OK("The result.", inboundOutput{})},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/register",
			Summary:     "Register",
			Description: "Public. Authenticated by the shared enrolment token or a project API key holding relay:write.",
			Request:     registerInput{},
			Responses:   []apidoc.Response{apidoc.Created("The result.", registerOutput{})},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/renew",
			Summary:     "Renew",
			Description: "Authenticated by the node id and control token from enrolment.",
			Request:     renewInput{},
			Responses:   []apidoc.Response{apidoc.OK("The result.", renewOutput{})},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/claim",
			Summary:     "Claim",
			Description: "Authenticated by the node id and control token from enrolment. A pull node fetching the messages assigned to it - parks until one is or the wait runs out.",
			Request:     claimInput{},
			Responses:   []apidoc.Response{apidoc.OK("The result.", claimOutput{})},
		},
		{
			Method:      "POST",
			Path:        "/relay-nodes/report",
			Summary:     "Report",
			Description: "Authenticated by the node id and control token from enrolment.",
			Request:     reportInput{},
			Responses:   []apidoc.Response{apidoc.OK("The result.", reportOutput{})},
		},
	}
}
