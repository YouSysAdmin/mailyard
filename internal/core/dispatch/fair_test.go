// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package dispatch

import (
	"fmt"
	"testing"
	"time"
)

// Every slot is held by projects that each already hold one, and all
// but the first queued for another. A project holding none that queues
// LAST is still the one the slot the first frees goes to.
func TestAFreedSlotGoesToTheProjectHoldingFewest(t *testing.T) {
	f := newFairSlots(maxConcurrent)
	quit := make(chan struct{})
	defer close(quit)

	for i := range maxConcurrent {
		if !f.acquire(fmt.Sprintf("busy-%d", i), quit) {
			t.Fatal("a free slot was refused")
		}
	}

	granted := make(chan string, maxConcurrent+1)
	wait := func(project string) {
		go func() {
			if f.acquire(project, quit) {
				granted <- project
			}
		}()

		waitQueued(t, f, project)
	}

	for i := 1; i < maxConcurrent; i++ {
		wait(fmt.Sprintf("busy-%d", i))
	}

	wait("victim")

	f.release("busy-0")

	select {
	case got := <-granted:
		if got != "victim" {
			t.Fatalf("the freed slot went to %s, want the project holding none", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nobody was handed the freed slot")
	}
}

// A waiter that gives up leaves the queue, and the slot it was about to
// be handed is not lost.
func TestAWaiterThatQuitsLosesNoSlot(t *testing.T) {
	f := newFairSlots(1)
	quit := make(chan struct{})

	if !f.acquire("a", quit) {
		t.Fatal("a free slot was refused")
	}

	done := make(chan bool)
	go func() { done <- f.acquire("b", quit) }()
	waitQueued(t, f, "b")
	close(quit)

	if <-done {
		t.Fatal("a waiter was granted after quit")
	}

	f.release("a")

	if f.free != 1 || len(f.waiting) != 0 || len(f.held) != 0 {
		t.Fatalf("free=%d waiting=%d held=%v, want the one slot back", f.free, len(f.waiting), f.held)
	}
}

func waitQueued(t *testing.T, f *fairSlots, project string) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		for _, w := range f.waiting {
			if w.project == project {
				f.mu.Unlock()

				return
			}
		}

		f.mu.Unlock()
		time.Sleep(time.Millisecond)
	}

	t.Fatalf("%s never queued", project)
}
