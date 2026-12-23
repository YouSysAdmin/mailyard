// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package queue

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
)

// flakySource refuses outcome writes until the database is back.
type flakySource struct {
	*memSource
	err    error
	until  time.Time
	writes int
}

func (s *flakySource) Finalize(ctx context.Context, id string, createdAt time.Time, claimedAt *time.Time,
	status, errMsg, deliveredVia string, sentAt *time.Time) (bool, error) {
	s.writes++
	if time.Now().Before(s.until) {
		return false, s.err
	}

	return s.memSource.Finalize(ctx, id, createdAt, claimedAt, status, errMsg, deliveredVia, sentAt)
}

// sqlError is a database refusal carrying its SQLSTATE.
type sqlError string

func (e sqlError) Error() string    { return "sqlstate " + string(e) }
func (e sqlError) SQLState() string { return string(e) }

// settleOne finishes one delivered message against src and reports the
// hook calls and how long it took.
func settleOne(src Source) (hooks int, took time.Duration) {
	w := NewWorker(src, nil, testConfig(), slog.New(slog.DiscardHandler))
	w.OnFinal = func(*emailmodel.Email, string, string, []string) { hooks++ }
	w.proc = funcProcessor(func(*emailmodel.Email) Outcome { return DoneVia("s1") })

	started := time.Now()
	w.deliverOne(context.Background(), &emailmodel.Email{ID: "m1", ClaimedAt: &started})

	return hooks, time.Since(started)
}

// The message is with the recipient already. An outcome lost to a
// database that blinked leaves the row to the recovery sweep, which
// sends it again.
func TestADeliveredMessageIsRecordedOnceTheDatabaseIsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &flakySource{
			memSource: newMemSource(queuedEmail("m1")),
			err:       errors.New("connection refused"),
			until:     time.Now().Add(20 * time.Second),
		}

		hooks, _ := settleOne(src)
		if got := src.statusOf("m1"); got != emailmodel.StatusSent {
			t.Errorf("status = %q, want sent", got)
		}

		if hooks != 1 {
			t.Errorf("OnFinal ran %d times, want 1", hooks)
		}
	})
}

// Past the claim timeout the row is the sweep's, so the slot is freed.
func TestAnOutcomeIsNotRetriedPastTheClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &flakySource{
			memSource: newMemSource(queuedEmail("m1")),
			err:       errors.New("connection refused"),
			until:     time.Now().Add(time.Hour),
		}

		if hooks, took := settleOne(src); hooks != 0 || took > testConfig().ClaimTimeout {
			t.Errorf("held the slot for %s with %d hooks", took, hooks)
		}
	})
}

// A statement the database refuses for what it says is refused the same
// way next time.
func TestARefusedStatementIsNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &flakySource{
			memSource: newMemSource(queuedEmail("m1")),
			err:       sqlError("22021"),
			until:     time.Now().Add(time.Hour),
		}

		settleOne(src)
		if src.writes != 1 {
			t.Errorf("written %d times, want 1", src.writes)
		}
	})
}

// A shutdown must not wait out the retries.
func TestAnAbortEndsTheRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &flakySource{
			memSource: newMemSource(queuedEmail("m1")),
			err:       errors.New("connection refused"),
			until:     time.Now().Add(time.Hour),
		}

		w := NewWorker(src, funcProcessor(func(*emailmodel.Email) Outcome { return Done() }),
			testConfig(), slog.New(slog.DiscardHandler))
		w.abort()

		started := time.Now()
		w.deliverOne(t.Context(), &emailmodel.Email{ID: "m1", ClaimedAt: &started})
		if took := time.Since(started); took > time.Second {
			t.Errorf("an aborted worker went on for %s", took)
		}
	})
}

// A remote server words its reply in whatever encoding it likes, and a
// TEXT column takes neither a stray byte nor a NUL.
func TestARemoteReplyIsStorable(t *testing.T) {
	src := newMemSource(queuedEmail("m1"))
	w := NewWorker(src, funcProcessor(func(*emailmodel.Email) Outcome {
		return Fail(errors.New("550 bo\xeete inconnue\x00 " + strings.Repeat("x", 4096)))
	}), testConfig(), slog.New(slog.DiscardHandler))

	w.deliverOne(t.Context(), &emailmodel.Email{ID: "m1", ClaimedAt: new(time.Now())})

	got := src.rows["m1"].ErrorMessage
	if !utf8.ValidString(got) || strings.Contains(got, "\x00") || len(got) > 512 {
		t.Errorf("stored %d bytes: %.40q", len(got), got)
	}

	if !strings.HasPrefix(got, "550 bo") {
		t.Errorf("stored %.40q", got)
	}
}
