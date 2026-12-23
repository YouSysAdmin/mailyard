// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relaynode

import (
	"context"
	"encoding/json/v2"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/store"
	nodemodel "github.com/yousysadmin/mailyard/internal/models/relaynode"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
)

// loadedNodes is an approved pull node with messages of the given sizes
// assigned to it.
type loadedNodes struct {
	pendingNodes
	sizes []int

	transferred []string
	window      time.Duration
	held        time.Time
}

func (l *loadedNodes) ListAssigned(context.Context, string, int, []string) ([]*nodemodel.Assignment, error) {
	out := make([]*nodemodel.Assignment, len(l.sizes))
	for i, size := range l.sizes {
		out[i] = &nodemodel.Assignment{EmailID: string(rune('a' + i)), Raw: make([]byte, size)}
	}

	return out, nil
}

func (l *loadedNodes) ExtendAssignments(_ context.Context, _ string, _ []string, expires time.Time) error {
	l.held = expires

	return nil
}

func (l *loadedNodes) ExtendTransfer(_ context.Context, _ string, emailIDs []string, window time.Duration) error {
	l.transferred, l.window = emailIDs, window

	return nil
}

type approvedShared struct{ store.SharedSMTPStore }

func (approvedShared) Get(context.Context, string) (*ssmodel.Shared, error) {
	return &ssmodel.Shared{Server: ssmodel.Server{ID: pendingServerID, Status: ssmodel.StatusEnabled}}, nil
}

// A batch that takes longer to arrive than an assignment stands would go
// to another server while this node is still receiving it, and so would
// everything the node holds, which it cannot name in the meantime. Only
// what is really in the batch is given the time.
func TestALargeClaimOutlivesTheAssignment(t *testing.T) {
	const ttl = 5 * time.Minute

	for _, tc := range []struct {
		name  string
		sizes []int
		sent  []string
	}{
		{"small", []int{1000, 2000}, nil},
		{"one message over the batch", []int{20 << 20, 1000}, []string{"a"}},
		{"cut at the batch", []int{3 << 20, 3 << 20, 3 << 20}, []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := &loadedNodes{sizes: tc.sizes}
			cfg := &env.Config{}
			cfg.RelayNodes.ClaimWaitMax = time.Second
			cfg.RelayNodes.ClaimMax = 10
			cfg.RelayNodes.AssignmentTTL = ttl

			h := &Handler{Runtime: &env.Runtime{
				Config: cfg,
				Store:  &store.Store{RelayNode: nodes, SharedSMTP: approvedShared{}},
			}}
			app := fiber.New()
			app.Post("/claim", h.Claim)

			req := httptest.NewRequest("POST", "/claim", strings.NewReader(
				`{"node_id": "`+pendingNodeID+`", "token": "tok", "holding": ["0195d1a2-7c3e-7f00-8000-0000000000ee"]}`))
			res, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = res.Body.Close() }()

			var out claimOutput
			if err := json.UnmarshalRead(res.Body, &out); err != nil {
				t.Fatal(err)
			}

			held := time.Until(nodes.held)
			if tc.sent == nil {
				if len(out.Messages) != len(tc.sizes) || nodes.transferred != nil || held > ttl {
					t.Errorf("%d messages, transferred %v, held for %s", len(out.Messages), nodes.transferred, held)
				}

				return
			}

			if len(out.Messages) != len(tc.sent) || !slices.Equal(nodes.transferred, tc.sent) {
				t.Errorf("%d messages, transferred %v, want %v", len(out.Messages), nodes.transferred, tc.sent)
			}

			if nodes.window <= ttl || held <= ttl {
				t.Errorf("the batch has %s and what is held has %s, want both past %s", nodes.window, held, ttl)
			}
		})
	}
}
