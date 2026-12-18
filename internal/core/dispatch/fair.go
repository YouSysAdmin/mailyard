// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package dispatch

import "sync"

// fairSlots hands out the dispatcher's shared delivery slots. A freed
// slot goes to the waiting project holding the FEWEST, the longest
// waiting among equals, never simply to whoever queued first: projects
// whose endpoints answer slowly would otherwise keep every slot cycling
// among themselves while another project's deliveries wait behind them.
type fairSlots struct {
	mu      sync.Mutex
	free    int
	held    map[string]int
	waiting []*slotWaiter
}

type slotWaiter struct {
	project string
	ready   chan struct{}
}

func newFairSlots(n int) *fairSlots {
	return &fairSlots{free: n, held: map[string]int{}}
}

// acquire takes a slot for project, or reports false when quit closes
// first.
func (f *fairSlots) acquire(project string, quit <-chan struct{}) bool {
	f.mu.Lock()
	if f.free > 0 {
		f.free--
		f.held[project]++
		f.mu.Unlock()

		return true
	}

	w := &slotWaiter{project: project, ready: make(chan struct{})}
	f.waiting = append(f.waiting, w)
	f.mu.Unlock()

	select {
	case <-w.ready:
		return true
	case <-quit:
	}

	f.mu.Lock()
	for i, o := range f.waiting {
		if o == w {
			f.waiting = append(f.waiting[:i], f.waiting[i+1:]...)
			f.mu.Unlock()

			return false
		}
	}

	f.mu.Unlock()

	// Granted while quitting: the slot is ours, so give it back.
	f.release(project)

	return false
}

// release returns project's slot, handing it straight to the waiter
// that should have it next.
func (f *fairSlots) release(project string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.held[project]--; f.held[project] <= 0 {
		delete(f.held, project)
	}

	next := -1
	for i, w := range f.waiting {
		if next < 0 || f.held[w.project] < f.held[f.waiting[next].project] {
			next = i
		}
	}

	if next < 0 {
		f.free++

		return
	}

	w := f.waiting[next]
	f.waiting = append(f.waiting[:next], f.waiting[next+1:]...)
	f.held[w.project]++
	close(w.ready)
}
