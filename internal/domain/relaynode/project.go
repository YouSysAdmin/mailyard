// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relaynode

import (
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/domain"
	nodemodel "github.com/yousysadmin/mailyard/internal/models/relaynode"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
)

// A project's own relay nodes.
//
// The same machine and the same binary as a platform node - only two
// things differ. It enrols with an API key carrying relay:enroll
// rather than the operator's shared token, and it is approved by an
// admin of the project rather than a platform admin. Approving
// somebody else's egress machine is not a decision a platform admin
// should be making on their behalf, and it is not one a tenant should
// have to file a ticket for.
//
// Everything downstream is unchanged. A project node is an
// smtp_servers row, so owning one is already the act of taking
// delivery over - the shared pool stops applying, exactly as it does
// for a server typed into the console. And returnPathFor already
// resolves a non-empty ProjectID to the project's own bounce address,
// so a tenant running a node gets their own IP, their own SPF and
// their own return path with no new code at all.

// ListMine returns the calling project's nodes.
func (h *Handler) ListMine(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)

	nodes, err := h.Runtime.Store.RelayNode.List(c.Context(), rc.Project.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	now := time.Now()
	out := listOutput{
		Nodes:   []nodeView{},
		MXHosts: []string{},
		Enabled: h.Runtime.Config.RelayNodes.Enabled,
	}
	for _, n := range nodes {
		v := nodeView{Node: n, Alive: n.Fresh(nodemodel.StaleAfter, now)}
		srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), rc.Project.ID, n.ServerID)
		if err != nil {
			return response.Internal(c, err)
		}

		if srv != nil {
			v.Host, v.Port, v.Status = srv.Host, srv.Port, srv.Status
			v.PlatformSuspendedAt = srv.PlatformSuspendedAt
		}

		// The project's own MX guidance, on the same rule the platform
		// page uses: approved and actually running a mail exchanger. A
		// node that receives is inert until DNS points at it, and the
		// symptom of forgetting - bounces that stop appearing - reads
		// as nothing bouncing.
		if v.Status == ssmodel.StatusEnabled && n.InboundEnabled && v.Host != "" {
			out.MXHosts = append(out.MXHosts, v.Host)
		}

		out.Nodes = append(out.Nodes, v)
	}

	return response.Success(c, out)
}

// platformSuspended is what a project is told about a node the platform
// took out of service.
const platformSuspended = "a platform administrator suspended this relay node, " +
	"and only a platform administrator can lift that"

// ApproveMine lets one of the project's nodes start carrying its mail.
// It does not lift the platform's suspension, which the store checks in
// the same statement that approves.
func (h *Handler) ApproveMine(c fiber.Ctx) error {
	node, srv, resp, ok := h.projectNode(c)
	if !ok {
		return resp
	}

	approved, err := h.Runtime.Store.SMTPServer.ApproveNode(c.Context(), node.ProjectID, srv.ID)
	if err != nil {
		return response.Internal(c, err)
	}

	if !approved {
		return response.Forbidden(c, platformSuspended)
	}

	h.log().Info("relay node approved by its project",
		"node_id", node.ID, "project_id", node.ProjectID, "host", srv.Host)

	return response.Success(c, StatusResponse{Status: ssmodel.StatusEnabled})
}

// SuspendMine takes a node out of rotation without forgetting it. The
// node keeps its certificate and keeps reporting, so putting it back
// is one click rather than a re-enrolment.
func (h *Handler) SuspendMine(c fiber.Ctx) error {
	node, srv, resp, ok := h.projectNode(c)
	if !ok {
		return resp
	}

	if err := h.Runtime.Store.SMTPServer.SetStatus(c.Context(),
		node.ProjectID, srv.ID, ssmodel.StatusDisabled,
		"suspended by a project administrator", nil); err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, StatusResponse{Status: ssmodel.StatusDisabled})
}

// DeleteMine unenrols a node.
//
// Both rows go. Leaving the server row behind would put a row in the
// project's group with nothing behind it - and since the freshness
// rule only applies to rows a node still claims, that orphan would
// look like an ordinary server and be handed mail forever.
//
// Refused while the platform has the node suspended. The suspension is
// on the server row, so removing the node and enrolling the same host
// again would otherwise be a way around it.
func (h *Handler) DeleteMine(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)

	node, err := h.Runtime.Store.RelayNode.Get(c.Context(), c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if node == nil || node.ProjectID != rc.Project.ID {
		return response.NotFound(c, "relay node not found")
	}

	// The server row first, since it is the one that can refuse. A
	// failure after it leaves a node with no server, which carries
	// nothing and can be removed again.
	gone, err := h.Runtime.Store.SMTPServer.DeleteUnlessSuspended(c.Context(), node.ProjectID, node.ServerID)
	if err != nil {
		return response.Internal(c, err)
	}

	if !gone {
		srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), node.ProjectID, node.ServerID)
		if err != nil {
			return response.Internal(c, err)
		}

		if srv != nil {
			return response.Forbidden(c, platformSuspended)
		}
	}

	if err := h.Runtime.Store.RelayNode.Delete(c.Context(), node.ID); err != nil {
		return response.Internal(c, err)
	}

	h.forgetIssued(c, node.ID)

	h.log().Info("relay node removed by its project",
		"node_id", node.ID, "project_id", node.ProjectID)

	return response.NoContent(c)
}

// projectNode resolves :id within the calling project.
//
// The scope check is the tenancy guarantee: a node id from another
// project answers exactly like one that does not exist, so this
// cannot be used to discover that somebody else's node is there.
//
// OK is a BOOL beside the response, not an error alone: response.*
// writes the status and returns nil, so a caller testing only the
// error would fall through the refusal and dereference a nil node.
// adminNode carries the same contract for the platform-admin side.
func (h *Handler) projectNode(c fiber.Ctx) (*nodemodel.Node, *ssmodel.Server, error, bool) {
	rc := domain.GetRequestContext(c)

	node, err := h.Runtime.Store.RelayNode.Get(c.Context(), c.Params("id"))
	if err != nil {
		return nil, nil, response.Internal(c, err), false
	}

	if node == nil || node.ProjectID != rc.Project.ID {
		return nil, nil, response.NotFound(c, "relay node not found"), false
	}

	srv, err := h.Runtime.Store.SMTPServer.Get(c.Context(), node.ProjectID, node.ServerID)
	if err != nil {
		return nil, nil, response.Internal(c, err), false
	}

	if srv == nil {
		return nil, nil, response.NotFound(c, "relay node has no server row"), false
	}

	return node, srv, nil, true
}
