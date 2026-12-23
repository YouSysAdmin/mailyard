// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package queue

import (
	"log/slog"
	"testing"
	"time"

	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
)

// A finished delivery refills its slot. The ticker is an hour, so a
// backlog longer than the pool drains only if something else asks.
func TestABacklogDrainsWithoutTheTicker(t *testing.T) {
	var rows []*emailmodel.Email
	for i := range 40 {
		rows = append(rows, queuedEmail(string(rune('A'+i))))
	}

	src := newMemSource(rows...)
	cfg := testConfig()
	cfg.PollInterval = time.Hour
	w := NewWorker(src, funcProcessor(func(*emailmodel.Email) Outcome { return Done() }), cfg, slog.New(slog.DiscardHandler))
	go w.Start(t.Context())
	defer w.Stop(time.Second)

	settled := func() int {
		src.mu.Lock()
		defer src.mu.Unlock()

		return len(src.final)
	}
	for deadline := time.Now().Add(5 * time.Second); settled() < len(rows); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d delivered with the ticker still waiting", settled(), len(rows))
		}
	}
}

// The polls a freed slot asks for are spaced by what a poll costs, and
// never by more than the ticker.
func TestFreedSlotPollsArePaced(t *testing.T) {
	w := NewWorker(newMemSource(), nil, testConfig(), slog.New(slog.DiscardHandler))
	for _, tc := range []struct {
		name     string
		took     time.Duration
		interval time.Duration
		min, max time.Duration
	}{
		{"cheap poll", 0, time.Hour, 0, 20 * time.Millisecond},
		{"costly poll", 50 * time.Millisecond, time.Hour, 90 * time.Millisecond, time.Second},
		{"capped by the ticker", time.Hour, 30 * time.Millisecond, 20 * time.Millisecond, time.Second},
	} {
		w.cfg.PollInterval = tc.interval
		w.lastPollTook = tc.took
		w.lastPoll = time.Now()
		start := time.Now()
		w.pace(t.Context())
		if got := time.Since(start); got < tc.min || got > tc.max {
			t.Errorf("%s: waited %v, want %v to %v", tc.name, got, tc.min, tc.max)
		}
	}
}
