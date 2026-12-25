// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relaynode

import (
	"net/netip"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/response"
	nodemodel "github.com/yousysadmin/mailyard/internal/models/relaynode"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
)

// The Handler, its logger and serverFor live in handler.go, which both
// halves of this domain share. The wire types are in types.go.

// List returns every enrolled node. Platform admin.
func (h *Handler) List(c fiber.Ctx) error {
	nodes, err := h.Runtime.Store.RelayNode.ListAll(c.Context())
	if err != nil {
		return response.Internal(c, err)
	}

	now := time.Now()
	out := listOutput{
		Nodes:       []nodeView{},
		MXHosts:     []string{},
		AutoApprove: h.autoApprove(),
		Enabled:     h.Runtime.Config.RelayNodes.Enabled,
	}
	var ips []string

	for _, n := range nodes {
		v := nodeView{Node: n, Alive: n.Fresh(nodemodel.StaleAfter, now)}

		// serverFor, not the shared store directly. A project's node
		// lives in smtp_servers, and reading only the shared table
		// showed tenant nodes with no host and no status at all.
		srv, err := h.serverFor(c.Context(), n)
		if err != nil {
			return response.Internal(c, err)
		}

		if srv != nil {
			v.Host, v.Port, v.Status = srv.Host, srv.Port, srv.Status
			v.PlatformSuspendedAt = srv.PlatformSuspendedAt
		}

		if n.ProjectID != "" {
			p, err := h.Runtime.Store.Project.Get(c.Context(), n.ProjectID)
			if err != nil {
				return response.Internal(c, err)
			}

			if p != nil {
				v.ProjectName = p.Name
			}
		}

		// Only an approved node's address matters for SPF. Listing a
		// pending one would have the operator authorize a machine that
		// is not sending, and quietly leave it authorized if it never
		// gets approved. Platform nodes only: a tenant's node reports
		// its own address, and listing it would have the operator
		// authorize a machine the tenant chose for the platform's own
		// bounce domain.
		if n.Platform() && v.Status == ssmodel.StatusEnabled && n.PublicIP != "" {
			ips = append(ips, spfMechanism(n.PublicIP))
		}

		// Same rule for the MX list, and for the same reason: pointing
		// a domain's mail at a node nobody approved sends it to a
		// machine that answers every recipient with a refusal.
		//
		// Platform nodes only. A tenant's node accepts only its own
		// project's domains, so listing it here would have the
		// operator publish an MX on their own bounce domain pointing
		// at a machine that refuses every one of their recipients.
		// The project sees its own on its own page.
		if n.Platform() && v.Status == ssmodel.StatusEnabled && n.InboundEnabled && v.Host != "" {
			out.MXHosts = append(out.MXHosts, v.Host)
		}

		out.Nodes = append(out.Nodes, v)
	}

	if len(ips) > 0 {
		out.SPFInclude = strings.Join(ips, " ")
	}

	return response.Success(c, out)
}

// Approve lets a node start carrying mail.
//
// The decision an operator makes by hand unless
// relay_nodes_auto_approve says otherwise. It is a decision worth
// making: a node in the pool receives the content of real messages.
func (h *Handler) Approve(c fiber.Ctx) error {
	node, srv, resp, ok := h.adminNode(c)
	if !ok {
		return resp
	}

	if !node.Platform() {
		// A tenant's node is theirs to admit. Letting a platform
		// admin do it would put somebody else's machine into somebody
		// else's mail flow on our say-so - and to write would have
		// gone to the wrong table anyway, changing nothing while
		// looking like it worked.
		return response.Forbidden(c,
			"this node belongs to a project and is approved by an administrator of that project")
	}

	if err := h.Runtime.Store.SharedSMTP.SetStatus(c.Context(),
		srv.ID, ssmodel.StatusEnabled, "", nil); err != nil {
		return response.Internal(c, err)
	}

	h.log().Info("relay node approved", "node_id", node.ID, "host", srv.Host)

	return response.Success(c, StatusResponse{Status: ssmodel.StatusEnabled})
}

// Suspend takes a node out of the pool without forgetting it.
//
// Distinct from delete: the node keeps its certificate and keeps
// heartbeating, so putting it back is one click rather than a
// re-enrolment. Anything already spooled on it still delivers - we
// stop handing it new work, we do not reach into its queue.
func (h *Handler) Suspend(c fiber.Ctx) error {
	node, srv, resp, ok := h.adminNode(c)
	if !ok {
		return resp
	}

	// Suspending and removing do cross the tenancy line, on purpose:
	// an operator has to be able to stop a machine that is sending
	// badly from their installation, whoever enrolled it. A project's
	// node is suspended beside the project's own status, or the project
	// would undo it by approving the node again.
	if node.Platform() {
		if err := h.Runtime.Store.SharedSMTP.SetStatus(c.Context(), srv.ID,
			ssmodel.StatusDisabled, "suspended by an administrator", nil); err != nil {
			return response.Internal(c, err)
		}
	} else {
		found, err := h.Runtime.Store.SMTPServer.SuspendByPlatform(c.Context(), node.ProjectID, srv.ID)
		if err != nil {
			return response.Internal(c, err)
		}

		if !found {
			return response.NotFound(c, "relay node has no server row")
		}
	}

	h.log().Info("relay node suspended", "node_id", node.ID, "host", srv.Host)

	return response.Success(c, StatusResponse{Status: ssmodel.StatusDisabled})
}

// LiftSuspension takes back a platform suspension of a project's node,
// and only that. The node returns to the status its project left it in,
// so one the project never approved is still waiting for the project.
func (h *Handler) LiftSuspension(c fiber.Ctx) error {
	node, srv, resp, ok := h.adminNode(c)
	if !ok {
		return resp
	}

	if node.Platform() {
		return response.BadRequest(c, "this is a platform node, approve it to put it back into service")
	}

	if err := h.Runtime.Store.SMTPServer.LiftPlatformSuspension(c.Context(), node.ProjectID, srv.ID); err != nil {
		return response.Internal(c, err)
	}

	fresh, err := h.serverFor(c.Context(), node)
	if err != nil {
		return response.Internal(c, err)
	}

	if fresh == nil {
		return response.NotFound(c, "relay node has no server row")
	}

	h.log().Info("relay node suspension lifted",
		"node_id", node.ID, "project_id", node.ProjectID, "host", srv.Host, "status", fresh.Status)

	return response.Success(c, StatusResponse{Status: fresh.Status})
}

// Delete unrolls a node.
//
// Both rows go. Leaving the delivery row would put a server back in
// the pool that nothing is behind - the freshness rule only applies
// to rows a node still claims, so an orphan would look like an
// ordinary manually configured server and be handed mail.
func (h *Handler) Delete(c fiber.Ctx) error {
	node, err := h.Runtime.Store.RelayNode.Get(c.Context(), c.Params("id"))
	if err != nil {
		return response.Internal(c, err)
	}

	if node == nil {
		return response.NotFound(c, "relay node not found")
	}

	srv, err := h.serverFor(c.Context(), node)
	if err != nil {
		return response.Internal(c, err)
	}

	if err := h.Runtime.Store.RelayNode.Delete(c.Context(), node.ID); err != nil {
		return response.Internal(c, err)
	}

	h.forgetIssued(c, node.ID)
	if node.Platform() {
		if err := h.Runtime.Store.SharedSMTP.Delete(c.Context(), node.ServerID); err != nil {
			return response.Internal(c, err)
		}
	} else if err := h.Runtime.Store.SMTPServer.Delete(c.Context(),
		node.ProjectID, node.ServerID); err != nil {
		return response.Internal(c, err)
	}

	host := ""
	if srv != nil {
		host = srv.Host
	}

	h.log().Info("relay node removed", "node_id", node.ID, "host", host, "had_server_row", srv != nil)

	return response.NoContent(c)
}

// ResetAuthority destroys the relay authority and un-enrols the fleet.
//
// The emergency lever, so an operator who suspects the key can end it
// without a psql prompt.
//
// It un-enrols the nodes as well, which is not an extra. Destroying the
// authority on its own leaves every node holding a certificate signed by
// a key that no longer exists: still heartbeating, still listed as
// alive, and impossible to deliver through.
//
// A node does not come back on its own. It keeps the identity stored in
// its spool and never re-enrols while that identity is there, whatever
// token its config carries, so it has to start on an empty spool.
func (h *Handler) ResetAuthority(c fiber.Ctx) error {
	if h.CA == nil {
		return response.BadRequest(c, "relay nodes are not enabled on this installation")
	}

	nodes, err := h.Runtime.Store.RelayNode.ListAll(c.Context())
	if err != nil {
		return response.Internal(c, err)
	}

	for _, n := range nodes {
		// The delivery row first. Left behind it would look like an
		// ordinary server somebody typed in - the freshness rule only
		// covers rows a node still claims - and be handed mail forever.
		if n.Platform() {
			if derr := h.Runtime.Store.SharedSMTP.Delete(c.Context(), n.ServerID); derr != nil {
				return response.Internal(c, derr)
			}
		} else if derr := h.Runtime.Store.SMTPServer.Delete(c.Context(),
			n.ProjectID, n.ServerID); derr != nil {
			return response.Internal(c, derr)
		}

		if derr := h.Runtime.Store.RelayNode.Delete(c.Context(), n.ID); derr != nil {
			return response.Internal(c, derr)
		}
	}

	issued, err := h.CA.Reset(c.Context())
	if err != nil {
		return response.Internal(c, err)
	}

	h.log().Warn("relay authority destroyed",
		"nodes_unenrolled", len(nodes), "issued_certificates_removed", issued)

	return response.Success(c, ResetAuthorityResponse{
		NodesUnenrolled: len(nodes),
		Message: "The relay authority and every node identity are gone. A new authority is " +
			"created the moment something enrols. No node comes back by itself: one still " +
			"holding its stored identity is refused by the control plane and takes no new " +
			"mail, and setting an enrolment token does not change that. For each node, stop " +
			"it, point relay_node.spool_dir at an empty directory (or empty the one it uses), " +
			"set relay_node.enroll_token and start it. It enrols as a new node and goes " +
			"through approval. Other API nodes keep the old authority cached until they restart.",
	})
}

// forgetIssued drops the record of the certificate this node was
// given. Never fails to delete: the node is going either way, and a
// leftover bookkeeping row is not worth refusing that over.
func (h *Handler) forgetIssued(c fiber.Ctx, nodeID string) {
	if h.CA == nil {
		return
	}

	if err := h.CA.ForgetNode(c.Context(), nodeID); err != nil {
		h.log().Warn("relay node: could not forget the issued certificate",
			"node_id", nodeID, "err", err)
	}
}

// adminNode resolves :id into a node and its delivery row.
//
// OK is a BOOL beside the response: false means the refusal is
// already written and resp carries it, true means BOTH pointers are
// set. Not an error alone, because response.* writes the status and
// returns nil, so a caller testing only the error would fall through
// the refusal and dereference a nil node. verifySession and
// projectNode carry the same contract.
func (h *Handler) adminNode(c fiber.Ctx) (*nodemodel.Node, *ssmodel.Shared, error, bool) {
	node, err := h.Runtime.Store.RelayNode.Get(c.Context(), c.Params("id"))
	if err != nil {
		return nil, nil, response.Internal(c, err), false
	}

	if node == nil {
		return nil, nil, response.NotFound(c, "relay node not found"), false
	}

	srv, err := h.serverFor(c.Context(), node)
	if err != nil {
		return nil, nil, response.Internal(c, err), false
	}

	if srv == nil {
		return nil, nil, response.NotFound(c, "relay node has no server row"), false
	}

	return node, srv, nil, true
}

// spfMechanism is the SPF term authorizing one address, ip6 for an IPv6
// one, which an ip4 term does not match.
func spfMechanism(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "ip4:" + ip
	}

	if addr = addr.Unmap(); addr.Is6() {
		return "ip6:" + addr.String()
	}

	return "ip4:" + addr.String()
}
