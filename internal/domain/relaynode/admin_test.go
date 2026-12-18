// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relaynode

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/domain/store"
	projmodel "github.com/yousysadmin/mailyard/internal/models/project"
	nodemodel "github.com/yousysadmin/mailyard/internal/models/relaynode"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
)

func TestSPFMechanismNamesTheAddressFamily(t *testing.T) {
	for ip, want := range map[string]string{
		"192.0.2.7":        "ip4:192.0.2.7",
		"2001:db8::7":      "ip6:2001:db8::7",
		"::ffff:192.0.2.7": "ip4:192.0.2.7",
	} {
		if got := spfMechanism(ip); got != want {
			t.Errorf("spfMechanism(%q) = %q, want %q", ip, got, want)
		}
	}
}

type listNodes struct {
	store.RelayNodeStore
	nodes []*nodemodel.Node
}

func (f *listNodes) ListAll(context.Context) ([]*nodemodel.Node, error) { return f.nodes, nil }

type enabledShared struct{ store.SharedSMTPStore }

func (enabledShared) Get(context.Context, string) (*ssmodel.Shared, error) {
	return &ssmodel.Shared{Server: ssmodel.Server{Host: "node.example.test", Status: ssmodel.StatusEnabled}}, nil
}

type enabledProjectServer struct{ store.SMTPServerStore }

func (enabledProjectServer) Get(context.Context, string, string) (*ssmodel.Server, error) {
	return &ssmodel.Server{Host: "tenant.example.test", Status: ssmodel.StatusEnabled}, nil
}

type noProject struct{ store.ProjectStore }

func (noProject) Get(context.Context, string) (*projmodel.Project, error) { return nil, nil }

// The address a tenant's node reports is the tenant's choice, so it is
// never offered for the platform's own SPF record.
func TestATenantNodeIsNotInThePlatformSPF(t *testing.T) {
	h := &Handler{Runtime: &env.Runtime{Config: &env.Config{}, Store: &store.Store{
		RelayNode: &listNodes{nodes: []*nodemodel.Node{
			{ID: "platform", ServerID: "s1", PublicIP: "192.0.2.1"},
			{ID: "tenant", ServerID: "s2", ProjectID: "p1", PublicIP: "198.51.100.66"},
		}},
		SharedSMTP: enabledShared{},
		SMTPServer: enabledProjectServer{},
		Project:    noProject{},
	}}}

	app := fiber.New()
	app.Get("/", h.List)
	res, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	raw, _ := io.ReadAll(res.Body)
	var out listOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%d %s: %v", res.StatusCode, raw, err)
	}

	if out.SPFInclude != "ip4:192.0.2.1" {
		t.Fatalf("spf_include = %q, want the platform node alone", out.SPFInclude)
	}
}
