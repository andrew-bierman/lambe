package daemon

import (
	"context"
	"testing"
	"time"
)

type retryScheduleFixture struct {
	wakeups  chan struct{}
	deadline time.Time
}

func (f *retryScheduleFixture) Wakeups() <-chan struct{} { return f.wakeups }

func (f *retryScheduleFixture) NextRetryAt() (time.Time, bool) {
	return f.deadline, !f.deadline.IsZero()
}

func TestSymphonyRetryDoesNotWaitForPollInterval(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	schedule := &retryScheduleFixture{wakeups: make(chan struct{}, 1)}
	cycles := make(chan time.Time, 3)
	done := make(chan struct{})
	var count int
	go func() {
		defer close(done)
		runSymphonyTicks(ctx, func() time.Duration { return time.Hour }, schedule, func(context.Context) {
			count++
			switch count {
			case 2:
				schedule.deadline = time.Now().Add(50 * time.Millisecond)
			case 3:
				cycles <- schedule.deadline
				schedule.deadline = time.Time{}
			}
			cycles <- time.Now()
		})
	}()
	next := func() time.Time {
		t.Helper()
		select {
		case tick := <-cycles:
			return tick
		case <-time.After(2 * time.Second):
			t.Fatal("scheduler did not tick before the next poll")
			return time.Time{}
		}
	}
	_ = next() // initial poll
	schedule.wakeups <- struct{}{}
	_ = next() // worker collection
	deadline := next()
	if tick := next(); tick.Before(deadline) {
		t.Fatalf("retry tick %s preceded its deadline %s", tick, deadline)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retry scheduler did not stop on shutdown")
	}
}
