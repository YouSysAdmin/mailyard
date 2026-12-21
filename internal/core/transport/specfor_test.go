// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package transport

import (
	"testing"

	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
)

// The private-address guard is decided from tenancy, in SpecFor: every
// project row is guarded, relay node or not, because a project chose
// its host. Only the shared pool, which the operator owns, is exempt.
func TestOnlyASharedServerSkipsThePrivateAddressGuard(t *testing.T) {
	project := &ssmodel.Server{ProjectID: "p1", Host: "smtp.example.com", Port: 587}
	if !SpecFor(project, nil).GuardPrivate {
		t.Error("a project's server is not guarded, so its members can scan this network")
	}

	node := &ssmodel.Server{ProjectID: "p1", NodeID: "n1", Host: "127.0.0.1", Port: 2587}
	if !SpecFor(node, nil).GuardPrivate {
		t.Error("a project's relay node is not guarded, so a tenant enrolling one can scan this network")
	}

	shared := &ssmodel.Server{Host: "10.0.0.5", Port: 25}
	if SpecFor(shared, nil).GuardPrivate {
		t.Error("a shared server is guarded, so an operator's own relay is refused")
	}

	sharedNode := &ssmodel.Server{NodeID: "n2", Host: "127.0.0.1", Port: 2587}
	if SpecFor(sharedNode, nil).GuardPrivate {
		t.Error("a shared pool relay node is guarded, so an operator's own node is refused")
	}
}
