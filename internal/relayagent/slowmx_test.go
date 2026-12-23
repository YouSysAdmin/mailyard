// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/smtpclient"
)

// queueFor puts one message for one address into the spool.
func queueFor(t *testing.T, s *Spool, domain string) string {
	t.Helper()

	m := queued(ids.New())
	m.Domain = domain
	m.Recipients = []string{"user@" + domain}
	if err := s.Put(m, []byte(rawBody)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	return m.ID
}

// slowSend accepts everything, holding a conversation with slow.test
// until its context ends.
func slowSend(delivered chan<- string) func(context.Context, smtpclient.DirectConfig, []string, *smtpclient.Raw) (*smtpclient.DirectResult, error) {
	return func(ctx context.Context, _ smtpclient.DirectConfig, _ []string, msg *smtpclient.Raw) (*smtpclient.DirectResult, error) {
		if msg.To[0] == "user@slow.test" {
			<-ctx.Done()

			return nil, ctx.Err()
		}

		delivered <- msg.To[0]

		return &smtpclient.DirectResult{Host: "mx.example.org", Accepted: msg.To, Rejected: map[string]error{}}, nil
	}
}

func wantDelivered(t *testing.T, delivered <-chan string, want string) {
	t.Helper()

	select {
	case got := <-delivered:
		if got != want {
			t.Fatalf("delivered %s, want %s", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s waited behind a destination that does not answer", want)
	}
}

// A destination that holds its connection open costs the slot it is in
// and nothing else. Mail that arrives meanwhile goes out.
func TestASlowDestinationDoesNotHoldTheQueue(t *testing.T) {
	s := testSpool(t)
	d, _ := testDeliverer(t, s, &fakeSender{})
	delivered := make(chan string, 1)
	d.Send = slowSend(delivered)

	queueFor(t, s, "slow.test")
	go d.Start(t.Context())

	// Long enough for the slow conversation to have started.
	time.Sleep(100 * time.Millisecond)
	queueFor(t, s, "fast.test")
	d.Wake()

	wantDelivered(t, delivered, "user@fast.test")
}

// Nor may it take every slot by having more mail than there are slots.
func TestOneDomainLeavesRoomForTheOthers(t *testing.T) {
	s := testSpool(t)
	d, _ := testDeliverer(t, s, &fakeSender{})
	d.Concurrency = 4
	delivered := make(chan string, 1)
	d.Send = slowSend(delivered)

	for range 6 {
		queueFor(t, s, "slow.test")
	}

	go d.Start(t.Context())
	time.Sleep(100 * time.Millisecond)
	queueFor(t, s, "fast.test")
	d.Wake()

	wantDelivered(t, delivered, "user@fast.test")
}

// The queue is read while deliveries finish, so a message can be in the
// list read and gone from the queue by the time it is reached. It must
// not be sent again.
func TestAMessageIsSentOnceWhileTheQueueIsRead(t *testing.T) {
	const messages = 300

	s := testSpool(t)
	d, _ := testDeliverer(t, s, &fakeSender{})
	d.Concurrency = 8

	var mu sync.Mutex
	sent := map[string]int{}
	d.Send = func(_ context.Context, _ smtpclient.DirectConfig, _ []string, msg *smtpclient.Raw) (*smtpclient.DirectResult, error) {
		mu.Lock()
		sent[msg.To[0]]++
		mu.Unlock()

		return &smtpclient.DirectResult{Host: "mx.example.org", Accepted: msg.To, Rejected: map[string]error{}}, nil
	}

	for i := range messages {
		queueFor(t, s, fmt.Sprintf("d%d.test", i))
	}

	go d.Start(t.Context())

	deadline := time.Now().Add(30 * time.Second)
	for {
		left, err := s.All()
		if err != nil {
			t.Fatalf("All: %v", err)
		}

		if len(left) == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("%d messages left", len(left))
		}

		d.Wake()
		time.Sleep(time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != messages {
		t.Errorf("sent %d messages, want %d", len(sent), messages)
	}

	for rcpt, n := range sent {
		if n != 1 {
			t.Errorf("%s was sent %d times", rcpt, n)
		}
	}
}

// A node that cannot write its queue, on a full disk, cannot record that
// a message is done. It must not go on sending it.
func TestAMessageThatCannotBeRemovedIsNotSentInALoop(t *testing.T) {
	s := testSpool(t)
	d, _ := testDeliverer(t, s, &fakeSender{})
	id := queueFor(t, s, "x.test")

	var sent atomic.Int32
	d.Send = func(_ context.Context, _ smtpclient.DirectConfig, _ []string, msg *smtpclient.Raw) (*smtpclient.DirectResult, error) {
		sent.Add(1)

		return &smtpclient.DirectResult{Host: "mx.example.org", Accepted: msg.To, Rejected: map[string]error{}}, nil
	}

	// Put the entry back every time it is reported, which is the queue
	// as it stands when the removal did not land.
	d.Report = func(context.Context, Outcome) {
		go func() {
			time.Sleep(20 * time.Millisecond)
			m := queued(id)
			m.Domain = "x.test"
			_ = s.Put(m, []byte(rawBody))
			d.Wake()
		}()
	}

	go d.Start(t.Context())
	time.Sleep(500 * time.Millisecond)

	if n := sent.Load(); n != 1 {
		t.Errorf("sent %d times within half a second, want 1", n)
	}
}
