// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package email

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/queue"
	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
)

type fixedOutcome struct{ out queue.Outcome }

func (f fixedOutcome) Process(context.Context, *emailmodel.Email) queue.Outcome { return f.out }

// A server that words its reply in Latin-1, or puts a NUL in it, still
// gets its outcome recorded. Refused by the column, the row stayed in
// processing and the recovery sweep delivered the message again, every
// claim timeout.
func TestAnOutcomeWithAnyReplyIsRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		out  queue.Outcome
		want string
	}{
		"latin-1 refusal": {queue.Fail(errors.New("550 bo\xeete inconnue")), emailmodel.StatusFailed},
		"NUL in a retry":  {queue.Retry(errors.New("451 later\x00")), emailmodel.StatusQueued},
		"partly refused": {
			queue.DoneRefusing("", errors.New("550 bo\xeete inconnue"), []string{"x@y.test"}),
			emailmodel.StatusSent,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newClaimStore(t)
			id := ids.New()
			insertQueued(t, s, id, emailmodel.StatusQueued, time.Now().UTC().Add(-time.Minute))

			w := queue.NewWorker(s, fixedOutcome{tc.out}, queue.Config{
				Concurrency: 1, PollInterval: time.Hour, MaxAttempts: 5,
				RetryBaseDelay: time.Hour, RetryMaxDelay: time.Hour, ClaimTimeout: time.Minute,
			}, slog.New(slog.DiscardHandler))
			go w.Start(t.Context())

			status := ""
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				e, err := s.GetAny(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}

				status = e.Status
				if e.Attempts == 1 && status != emailmodel.StatusProcessing {
					break
				}
			}

			w.Stop(5 * time.Second)
			if status != tc.want {
				t.Errorf("status = %q, want %q", status, tc.want)
			}
		})
	}
}
