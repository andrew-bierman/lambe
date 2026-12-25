package daemon

import (
	"slices"
	"sync"
)

// workerBudget is the one worker cap shared by every store of a Mux. Stores
// that find it full wait in line, and a freed slot is kept for the first in
// line, so a store with a long queue cannot starve the others.
type workerBudget struct {
	mu      sync.Mutex
	max     int
	used    int
	waiting []*muxStore
	// wake asks for a scan of a store whose turn has come. It is called
	// without mu held.
	wake func(*muxStore)
}

// storeBudget is one store's symphony.WorkerBudget handle.
type storeBudget struct {
	*workerBudget
	store *muxStore
}

// TryAcquire takes a slot unless the free ones belong to stores ahead in line.
func (b storeBudget) TryAcquire() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	ahead := slices.Index(b.waiting, b.store)
	queued := ahead >= 0
	if !queued {
		ahead = len(b.waiting)
	}
	if b.used+ahead < b.max {
		b.used++
		if queued {
			b.waiting = slices.Delete(b.waiting, ahead, ahead+1)
		}
		return true
	}
	if !queued {
		b.waiting = append(b.waiting, b.store)
	}
	return false
}

// Release returns a slot and wakes the stores it can now serve.
func (b storeBudget) Release() {
	b.mu.Lock()
	b.used--
	b.mu.Unlock()
	b.wakeNext()
}

// leave gives up the store's place in line: its last scan found nothing that
// needs a slot, or the store closed.
func (b storeBudget) leave() {
	b.mu.Lock()
	i := slices.Index(b.waiting, b.store)
	if i >= 0 {
		b.waiting = slices.Delete(b.waiting, i, i+1)
	}
	b.mu.Unlock()
	if i >= 0 {
		b.wakeNext()
	}
}

func (b *workerBudget) setMax(n int) {
	b.mu.Lock()
	b.max = n
	b.mu.Unlock()
	b.wakeNext()
}

func (b *workerBudget) wakeNext() {
	b.mu.Lock()
	next := slices.Clone(b.waiting[:max(0, min(b.max-b.used, len(b.waiting)))])
	b.mu.Unlock()
	for _, s := range next {
		b.wake(s)
	}
}
