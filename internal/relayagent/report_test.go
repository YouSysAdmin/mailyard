// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yousysadmin/mailyard/internal/core/ids"
)

// reportPlane is a control plane that takes reports of at most limit
// bytes and refuses one naming badRecipient, the way the platform
// refuses a body it cannot validate.
func reportPlane(t *testing.T, limit int, badRecipient string) (*Control, map[string]string) {
	t.Helper()

	taken := map[string]string{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) > limit {
			w.WriteHeader(http.StatusRequestEntityTooLarge)

			return
		}

		var in reportReq
		if err := json.Unmarshal(body, &in); err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		for _, o := range in.Outcomes {
			if o.Recipient == badRecipient {
				w.WriteHeader(http.StatusBadRequest)

				return
			}
		}

		for _, o := range in.Outcomes {
			taken[o.Recipient] = o.Reason
		}

		_, _ = w.Write([]byte(`{"recorded":0}`))
	}))
	t.Cleanup(ts.Close)

	return &Control{BaseURL: ts.URL}, taken
}

func pendingOutcomes(t *testing.T, a *Agent) int {
	t.Helper()

	keys, _, err := a.spool.Outcomes(0)
	if err != nil {
		t.Fatalf("Outcomes: %v", err)
	}

	return len(keys)
}

// A destination may answer with a page of text for every recipient, and
// the platform holds a report to a megabyte. A batch it will not take
// for its size still has to arrive.
func TestLongRepliesDoNotLoseTheReport(t *testing.T) {
	const outcomes = 40

	ctrl, taken := reportPlane(t, 1<<20, "")
	a := testAgent(t, ctrl)
	for i := range outcomes {
		a.recordOutcome(t.Context(), Outcome{
			EmailID: ids.New(), Recipient: fmt.Sprintf("u%d@x.test", i),
			Permanent: true, Reason: "550 " + strings.Repeat("no ", 20_000),
		})
	}

	a.flushOutcomes(t.Context())

	if len(taken) != outcomes {
		t.Errorf("the platform heard of %d outcomes, want %d", len(taken), outcomes)
	}

	if n := pendingOutcomes(t, a); n != 0 {
		t.Errorf("%d outcomes still pending", n)
	}
}

// One outcome the platform will not take is dropped alone.
func TestOneRefusedOutcomeDoesNotTakeTheRest(t *testing.T) {
	const outcomes = 21

	ctrl, taken := reportPlane(t, 1<<20, "u7@x.test")
	a := testAgent(t, ctrl)
	for i := range outcomes {
		a.recordOutcome(t.Context(), Outcome{
			EmailID: ids.New(), Recipient: fmt.Sprintf("u%d@x.test", i), Permanent: true, Reason: "550 no such user",
		})
	}

	a.flushOutcomes(t.Context())

	if len(taken) != outcomes-1 {
		t.Errorf("the platform heard of %d outcomes, want %d", len(taken), outcomes-1)
	}

	if n := pendingOutcomes(t, a); n != 0 {
		t.Errorf("%d outcomes still pending", n)
	}
}

// A platform that is down has decided nothing, so nothing is dropped.
func TestAnUnreachablePlatformKeepsTheOutcomes(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(ts.Close)

	a := testAgent(t, &Control{BaseURL: ts.URL})
	a.recordOutcome(t.Context(), Outcome{EmailID: ids.New(), Recipient: "u@x.test", Permanent: true})
	a.flushOutcomes(t.Context())

	if n := pendingOutcomes(t, a); n != 1 {
		t.Errorf("%d outcomes pending, want 1", n)
	}
}

// A node that delivers faster than one batch per tick has to clear the
// rest in the same pass, or the reports fall behind for good.
func TestABacklogOfOutcomesIsReportedInOnePass(t *testing.T) {
	const outcomes = 2*outcomeBatch + 7

	ctrl, taken := reportPlane(t, 1<<20, "")
	a := testAgent(t, ctrl)
	for i := range outcomes {
		a.recordOutcome(t.Context(), Outcome{EmailID: ids.New(), Recipient: fmt.Sprintf("u%d@x.test", i), Delivered: true})
	}

	a.flushOutcomes(t.Context())

	if n := pendingOutcomes(t, a); n != 0 || len(taken) != outcomes {
		t.Errorf("the platform heard of %d of %d outcomes, %d still pending", len(taken), outcomes, n)
	}
}
