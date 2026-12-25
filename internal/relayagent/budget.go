// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"errors"
	"sync"
	"syscall"
)

// ErrReceivedFull reports that received mail has used up its share of
// the spool. Temporary: forwarding makes room again.
var ErrReceivedFull = errors.New("the received mail queue is full")

// ReceivedLimits bounds what strangers may leave in the spool. It is one
// directory with the outbound queue and the outcomes, so without a bound
// they can take the disk both of those need. Zero turns a limit off.
type ReceivedLimits struct {
	// Bytes and Messages cap the mail waiting to be forwarded.
	Bytes    int64
	Messages int

	// FreeBytes is the space on the spool's filesystem that received
	// mail must leave free.
	FreeBytes int64
}

// receivedBudget keeps the running total of received mail. Counted from
// the queue when the spool opens and moved with it from then on, so
// asking costs neither a walk of the queue nor of the directory.
type receivedBudget struct {
	// free answers the space left on the spool's filesystem.
	free func() (int64, error)

	mu       sync.Mutex
	limits   ReceivedLimits
	messages int
	bytes    int64

	// writing is what was let in and is not on the disk yet, so two
	// messages arriving together do not count the same free space.
	writing int64
}

func (b *receivedBudget) setLimits(l ReceivedLimits) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.limits = l
}

// fitsLocked answers ErrReceivedFull when size more bytes do not fit.
func (b *receivedBudget) fitsLocked(size int64) error {
	if b.limits.Messages > 0 && b.messages >= b.limits.Messages {
		return ErrReceivedFull
	}

	if b.limits.Bytes > 0 && b.bytes+size > b.limits.Bytes {
		return ErrReceivedFull
	}

	if b.limits.FreeBytes > 0 {
		// A filesystem that does not answer is left to the write, which
		// reports what is wrong with it.
		if free, err := b.free(); err == nil && free-b.writing-size < b.limits.FreeBytes {
			return ErrReceivedFull
		}
	}

	return nil
}

// room asks whether a message of size bytes would fit now, and reserves
// nothing.
func (b *receivedBudget) room(size int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.fitsLocked(max(size, 1))
}

// take counts one message in, or refuses it. Every take is followed by
// settle.
func (b *receivedBudget) take(size int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.fitsLocked(size); err != nil {
		return err
	}

	b.messages++
	b.bytes += size
	b.writing += size

	return nil
}

// settle ends a take, giving the room back when nothing was stored.
func (b *receivedBudget) settle(size int64, stored bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.writing -= size
	if !stored {
		b.messages--
		b.bytes -= size
	}
}

// removed counts out one message that left the queue.
func (b *receivedBudget) removed(size int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.messages--
	b.bytes -= size
}

// cost is what a message is charged: its bytes and the envelope kept
// beside them, since a hundred long recipients outweigh a short body.
// Only fields fixed when it was accepted, so it is counted out, and
// counted again after a restart, at what it was counted in.
func (m *Received) cost() int64 {
	n := m.Size + int64(len(m.EnvelopeFrom)+len(m.HELO))
	for _, rcpt := range m.Recipients {
		n += int64(len(rcpt))
	}

	return n
}

// freeSpace is what an unprivileged process may still write under dir.
func freeSpace(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}

	return int64(st.Bavail) * int64(st.Bsize), nil //nolint:unconvert // Bsize is not an int64 on every platform
}
