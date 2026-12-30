package symphony

import "time"

// WorkerBudget is a cap on workers shared by several loops in one process.
// The loop takes a slot before it claims or restarts work, so a claim is
// never held only to wait for capacity, and returns the slot when the worker
// exits. Implementations must be safe for concurrent use and must not block.
type WorkerBudget interface {
	// TryAcquire takes one slot, reporting false when none is free.
	TryAcquire() bool
	// Release returns one slot taken by TryAcquire.
	Release()
}

// slotLease holds at most one budget slot while the coordinator looks for
// work to put in it. A slot that finds no worker goes back when the pass ends.
type slotLease struct {
	budget WorkerBudget
	held   bool
}

// take makes sure the lease holds a slot. Without a budget it always does.
func (s *slotLease) take() bool {
	if s.budget != nil && !s.held {
		s.held = s.budget.TryAcquire()
		return s.held
	}
	return true
}

// handOff transfers the slot to a started worker, which releases it on exit.
func (s *slotLease) handOff() { s.held = false }

// close returns an unused slot.
func (s *slotLease) close() {
	if s.held {
		s.held = false
		s.budget.Release()
	}
}

// Activity says what the loop is waiting for between ticks, so a scheduler
// that drives many loops can leave a quiet one alone.
type Activity struct {
	// Busy means the next regular tick has something to do: workers are
	// running, or recovery or a claim release is unfinished.
	Busy bool
	// Starved means eligible work was left because the shared WorkerBudget
	// had no free slot.
	Starved bool
	// HoldsClaims means this loop owns, or may own, tracker claims that need
	// heartbeats.
	HoldsClaims bool
	// NextAt is when the earliest scheduled retry or recovery check is due, when
	// a limited harness can be tried for waiting work, or a time already past
	// when work waits for a host, which nothing announces.
	// It is zero when nothing is scheduled.
	NextAt time.Time
	// AdvanceAt is when Advance next has something to do: a retry is due or a
	// limited harness can be tried. It is zero when nothing is scheduled.
	AdvanceAt time.Time
}

// Activity reports the loop's state after a tick. Like Tick, it must not run
// concurrently with another coordinator operation.
func (l *Loop) Activity() Activity {
	a := Activity{
		Busy:        len(l.active) > 0 || l.recoveryScan || l.pendingClaimRelease != nil,
		Starved:     l.starved,
		HoldsClaims: len(l.sessions) > 0 || len(l.active) > 0 || len(l.recovery) > 0 || l.recoveryScan || l.pendingClaimRelease != nil,
	}
	earliest := func(at time.Time) {
		if a.NextAt.IsZero() || at.Before(a.NextAt) {
			a.NextAt = at
		}
	}
	if at, ok := l.retries.nextAt(); ok {
		earliest(at)
	}
	if l.awaitingHost {
		earliest(time.Now())
	}
	if at, ok := l.retries.next(false); ok {
		a.AdvanceAt = at
	}
	if !l.limitedUntil.IsZero() {
		earliest(l.limitedUntil)
		if a.AdvanceAt.IsZero() || l.limitedUntil.Before(a.AdvanceAt) {
			a.AdvanceAt = l.limitedUntil
		}
	}
	for id, saved := range l.recovery {
		switch check, parked := l.nextCheck[id]; {
		case saved.Phase == checkpointDeferred && saved.Retry != nil:
			earliest(saved.Retry.At)
		case parked:
			earliest(check)
		default:
			// Unresolved recovery is retried on every tick.
			a.Busy = true
		}
	}
	return a
}
