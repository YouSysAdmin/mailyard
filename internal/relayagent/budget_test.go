// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"errors"
	"net/smtp"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
)

func acceptingAll(names ...string) *acceptList {
	a := &acceptList{}
	a.replace(names, "etag-1")

	return a
}

// The spool is one disk for both directions. Strangers filling their
// share are told to come back later, before they transmit, and a worker
// handing over outbound mail does not notice.
func TestReceivedMailCannotTakeTheOutboundQueuesRoom(t *testing.T) {
	addr, spool := testReceiveListener(t, acceptingAll("in.example.com"))
	spool.LimitReceived(ReceivedLimits{Messages: 3})

	send := func() error {
		return deliverTo(addr, "a@far.test", []string{"bounces@in.example.com"}, inboundFixture)
	}

	for i := range 3 {
		if err := send(); err != nil {
			t.Fatalf("message %d inside the budget: %v", i, err)
		}
	}

	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = c.Close() }()

	// At MAIL, so the body is never sent.
	if err := c.Mail("a@far.test"); err == nil || !strings.HasPrefix(err.Error(), "452") || !strings.Contains(err.Error(), "4.3.1") {
		t.Fatalf("past the budget MAIL answered %v, want 452 4.3.1", err)
	}

	worker := &session{backend: &Backend{Spool: spool, Log: quietLog(), MaxMessageSize: 1 << 20},
		from: "b@out.test", to: []string{"x@dest.test"}}
	if err := worker.Data(strings.NewReader(rawBody)); err != nil {
		t.Fatalf("a worker hand-over was refused: %v", err)
	}

	due, err := spool.ReceivedDue(time.Now().UTC(), 1)
	if err != nil || len(due) != 1 {
		t.Fatalf("ReceivedDue: %d %v", len(due), err)
	}

	if err := spool.RemoveReceived(due[0].ID); err != nil {
		t.Fatal(err)
	}

	if err := send(); err != nil {
		t.Errorf("a forwarded message gave no room back: %v", err)
	}
}

// The running total is the queue's, after any mix of messages in and out
// and after a restart.
func TestTheReceivedTotalSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSpool(dir)
	if err != nil {
		t.Fatal(err)
	}

	var kept int64
	for i := range 6 {
		m := receivedFixture(ids.New())
		if err := s.PutReceived(m, make([]byte, 100*(i+1))); err != nil {
			t.Fatal(err)
		}

		// A failed forward rewrites the entry and changes no total.
		m.LastError = strings.Repeat("x", 500)
		if err := s.UpdateReceived(m); err != nil {
			t.Fatal(err)
		}

		if i%2 == 1 {
			kept += m.cost()
			continue
		}

		// Twice, since a second removal must not count twice.
		for range 2 {
			if err := s.RemoveReceived(m.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	check := func(when string, s *Spool) {
		t.Helper()

		if s.received.messages != 3 || s.received.bytes != kept || s.received.writing != 0 {
			t.Errorf("%s: %d messages, %d bytes, %d writing, want 3, %d and 0",
				when, s.received.messages, s.received.bytes, s.received.writing, kept)
		}
	}

	check("running", s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := OpenSpool(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = again.Close() }()

	check("reopened", again)

	again.LimitReceived(ReceivedLimits{Bytes: kept})
	if err := again.PutReceived(receivedFixture(ids.New()), []byte("x")); !errors.Is(err, ErrReceivedFull) {
		t.Errorf("a full queue took a message after a restart: %v", err)
	}
}

// Sessions finishing together are counted one after another, so the
// budget is never passed.
func TestConcurrentSessionsStayInsideTheBudget(t *testing.T) {
	s := testSpool(t)

	const room = 10
	one := receivedFixture(ids.New())
	one.Size = 1000
	s.LimitReceived(ReceivedLimits{Bytes: room * one.cost()})

	var stored, refused atomic.Int64
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			switch err := s.PutReceived(receivedFixture(ids.New()), make([]byte, 1000)); {
			case err == nil:
				stored.Add(1)
			case errors.Is(err, ErrReceivedFull):
				refused.Add(1)
			default:
				t.Error(err)
			}
		})
	}

	wg.Wait()

	if stored.Load() != room || refused.Load() != 40-room {
		t.Errorf("stored %d and refused %d, want %d and %d", stored.Load(), refused.Load(), room, 40-room)
	}

	files, err := filepath.Glob(filepath.Join(s.dir, "received", "*.eml"))
	if err != nil || len(files) != room {
		t.Errorf("%d bodies on disk (%v), want %d", len(files), err, room)
	}
}

// The reserve counts what is still being written, which the filesystem
// does not show yet.
func TestTheFreeSpaceReserveIsKept(t *testing.T) {
	b := &receivedBudget{free: func() (int64, error) { return 1000, nil }}
	b.setLimits(ReceivedLimits{FreeBytes: 500})

	if err := b.take(400); err != nil {
		t.Fatalf("400 of the 500 spare bytes: %v", err)
	}

	if err := b.take(200); !errors.Is(err, ErrReceivedFull) {
		t.Errorf("the reserve was handed out: %v", err)
	}

	b.settle(400, false)
	if err := b.take(200); err != nil {
		t.Errorf("a failed write kept its room: %v", err)
	}

	if free, err := freeSpace(t.TempDir()); err != nil || free <= 0 {
		t.Errorf("freeSpace = %d, %v", free, err)
	}
}
