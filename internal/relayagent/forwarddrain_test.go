// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
)

// forwardingAgent holds queued received messages and a platform that
// answers every forward with reply.
func forwardingAgent(t *testing.T, queued int, reply http.HandlerFunc) *Agent {
	t.Helper()

	srv := httptest.NewServer(reply)
	t.Cleanup(srv.Close)

	a := testAgent(t, &Control{BaseURL: srv.URL, HTTP: srv.Client()})
	a.cfg.MaxLifetime = time.Hour
	a.forwardWake = make(chan struct{}, 1)
	for range queued {
		if err := a.spool.PutReceived(receivedFixture(ids.New()), []byte("Subject: x\r\n\r\nx\r\n")); err != nil {
			t.Fatal(err)
		}
	}

	return a
}

// A backlog drains as fast as the platform takes it. One batch per tick
// kept a burst, and everything behind it, waiting for hours.
func TestAForwardBacklogDrainsWithoutWaitingForTheTick(t *testing.T) {
	a := forwardingAgent(t, 3*forwardBatch+5, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.forwardLoop(ctx)
	}()

	defer func() {
		cancel()
		<-done
	}()

	// Well inside the 30 second tick.
	left := 0
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if left, err = a.spool.ReceivedCount(); err != nil {
			t.Fatal(err)
		}

		if left == 0 {
			return
		}
	}

	t.Fatalf("%d messages still queued behind a healthy platform", left)
}

// A platform that does not take mail is asked for one batch and then
// left alone until the tick.
func TestAFailingPlatformGetsOneBatchATick(t *testing.T) {
	var asked atomic.Int64
	a := forwardingAgent(t, 3*forwardBatch, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	a.forwardLoop(ctx)

	if got := asked.Load(); got != forwardBatch {
		t.Errorf("a failing platform was asked %d times, want %d", got, forwardBatch)
	}
}

// Addresses take turns, so one message is not behind the whole burst
// that arrived before it.
func TestABurstFromOneAddressDoesNotHoldBackTheOthers(t *testing.T) {
	s := testSpool(t)
	start := time.Now().UTC().Add(-time.Hour)

	put := func(ip string, at time.Time) string {
		m := receivedFixture(ids.New())
		m.ClientIP, m.ReceivedAt, m.NextAttempt = ip, at, at
		if err := s.PutReceived(m, []byte("x")); err != nil {
			t.Fatal(err)
		}

		return m.ID
	}

	var burst []string
	for i := range 50 {
		burst = append(burst, put("198.51.100.7", start.Add(time.Duration(i)*time.Second)))
	}

	other := put("203.0.113.9", start.Add(time.Minute))

	due, err := s.ReceivedDue(time.Now().UTC(), 3)
	if err != nil || len(due) != 3 {
		t.Fatalf("ReceivedDue: %d %v", len(due), err)
	}

	if due[0].ID != burst[0] || due[1].ID != other || due[2].ID != burst[1] {
		t.Errorf("order %s, %s, %s, want the burst's first, the other sender, the burst's second",
			due[0].ID, due[1].ID, due[2].ID)
	}
}

// One connection hands over a bounded number of messages, whatever it
// resets in between.
func TestOneSessionHandsOverABoundedNumberOfMessages(t *testing.T) {
	addr, spool := testReceiveListener(t, acceptingAll("in.example.com"))

	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = c.Close() }()

	for i := range maxSessionMessages {
		if err := c.Mail("a@far.test"); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}

		if err := c.Rcpt("b@in.example.com"); err != nil {
			t.Fatal(err)
		}

		w, err := c.Data()
		if err != nil {
			t.Fatal(err)
		}

		if _, err := w.Write([]byte("Subject: x\r\n\r\nx\r\n")); err != nil {
			t.Fatal(err)
		}

		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if err := c.Reset(); err != nil {
		t.Fatal(err)
	}

	if err := c.Mail("a@far.test"); err == nil || !strings.Contains(err.Error(), "421") {
		t.Errorf("one more message answered %v, want 421", err)
	}

	if n, err := spool.ReceivedCount(); err != nil || n != maxSessionMessages {
		t.Errorf("%d messages stored (%v)", n, err)
	}
}
