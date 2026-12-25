package symphony

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// countingBudget is a plain cap that records its high-water mark.
type countingBudget struct {
	mu              sync.Mutex
	max, used, peak int
}

func (b *countingBudget) TryAcquire() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.max {
		return false
	}
	b.used++
	b.peak = max(b.peak, b.used)
	return true
}

func (b *countingBudget) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used--
}

func (b *countingBudget) inUse() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

func TestSharedBudgetCapsLoopsBeforeClaiming(t *testing.T) {
	t.Parallel()
	budget := &countingBudget{max: 1}
	release := make(chan struct{})
	runner := turnFunc(func(ctx context.Context, req TurnRequest) (TurnResult, error) {
		select {
		case <-release:
			return settle(req), nil
		case <-ctx.Done():
			return TurnResult{Exit: TurnCanceled}, ctx.Err()
		}
	})
	first, second := newFixture(t, "work"), newFixture(t, "work")
	for _, f := range []*fixture{first, second} {
		f.loop.Budget, f.loop.Runner = budget, runner
		if err := f.loop.Loop.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if a := first.loop.Activity(); !a.Busy || !a.HoldsClaims || a.Starved {
		t.Errorf("running loop activity = %+v", a)
	}
	if a := second.loop.Activity(); a.Busy || a.HoldsClaims || !a.Starved {
		t.Errorf("starved loop activity = %+v", a)
	}
	if issue, _ := second.tr.get("i-1"); issue.Assignee != "" {
		t.Fatal("work was claimed without a worker slot")
	}

	close(release)
	if err := first.loop.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return budget.inUse() == 0 })
	if err := second.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return budget.inUse() == 0 })
	if a := second.loop.Activity(); a != (Activity{}) {
		t.Errorf("finished loop activity = %+v, want idle", a)
	}
	if budget.peak != 1 {
		t.Errorf("peak workers = %d, want 1", budget.peak)
	}
}

func TestBudgetSlotReturnsWhenNothingStarts(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work")
	budget := &countingBudget{max: 1}
	f.loop.Budget = budget
	f.loop.PrepareWorkflow = func(string, Workflow) (Workflow, error) { return Workflow{}, context.Canceled }
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if budget.inUse() != 0 {
		t.Fatal("an unused slot leaked")
	}
}

func TestActivityReportsScheduledRetry(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work", func(TurnRequest) TurnResult { return TurnResult{Exit: TurnFailure} })
	budget := &countingBudget{max: 1}
	f.loop.Budget = budget
	f.loop.FailureDelay = func(int) time.Duration { return time.Hour }
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return budget.inUse() == 0 })
	a := f.loop.Activity()
	if a.Busy || !a.HoldsClaims || time.Until(a.NextAt) < 50*time.Minute {
		t.Errorf("activity during backoff = %+v", a)
	}
	if issue, _ := f.tr.get("i-1"); issue.Status != tracker.StatusInProgress {
		t.Errorf("status during backoff = %s", issue.Status)
	}
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}
