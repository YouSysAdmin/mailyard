// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/yousysadmin/mailyard/internal/core/ids"
)

// A message being stored is not an orphan. The sweep listed the queue,
// then the directory, and removed a file whose entry was written in
// between, after the sender had its 250.
func TestTheSweepLeavesAMessageBeingStored(t *testing.T) {
	s, err := OpenSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.Close() })

	stop := make(chan struct{})
	var sweeps, puts sync.WaitGroup
	sweeps.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}

			if n, err := s.SweepOrphans(); err != nil || n != 0 {
				t.Errorf("swept %d files: %v", n, err)

				return
			}
		}
	})

	const writers, each = 8, 25
	stored := make(chan string, 2*writers*each)
	for range writers {
		puts.Go(func() {
			for range each {
				out, in := ids.New(), ids.New()
				if err := s.Put(&Message{ID: out}, []byte("out")); err != nil {
					t.Error(err)
				}

				if err := s.PutReceived(&Received{ID: in}, []byte("in")); err != nil {
					t.Error(err)
				}

				stored <- s.bodyPath(out)
				stored <- s.receivedPath(in)
			}
		})
	}

	puts.Wait()
	close(stop)
	sweeps.Wait()
	close(stored)
	for path := range stored {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("a stored message lost its bytes: %v", err)
		}
	}
}

// A body that could not be written leaves neither a file nor an entry.
func TestAFailedWriteLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSpool(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.Close() })

	if err := os.RemoveAll(filepath.Join(dir, "received")); err != nil {
		t.Fatal(err)
	}

	if err := s.PutReceived(&Received{ID: ids.New()}, []byte("in")); err == nil {
		t.Error("stored a message with nowhere to put it")
	}

	if n, err := s.ReceivedCount(); err != nil || n != 0 {
		t.Errorf("%d entries (%v), want none", n, err)
	}
}
