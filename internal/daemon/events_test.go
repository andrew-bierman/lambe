package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// twoTurnRunner needs a second turn before it settles.
func twoTurnRunner(_ context.Context, req symphony.TurnRequest) (symphony.TurnResult, error) {
	return symphony.TurnResult{Exit: symphony.TurnSuccess, Settled: req.Turn > 1, Output: "done"}, nil
}

// slowTick leaves only events to move work along within a test.
func slowTick(cfg *config.Config) {
	cfg.Supervisor.TickSeconds = 600
	cfg.Multiplex.MaxWorkers = 1
}

func allClosed(store *muxTracker, ids ...string) bool {
	return !slices.ContainsFunc(ids, func(id string) bool { return store.issue(id).Status != tracker.StatusClosed })
}

// The second turn of each task would otherwise wait for the next tick.
func TestDaemonAdvancesWorkBetweenTicks(t *testing.T) {
	t.Parallel()
	rig := newMuxRig(t, 1, slowTick)
	one := rig.cfg.Stores(func() (string, error) { return "box", nil })[0]
	one.Multiplex.Enable = false
	store := rig.stores["s000"]
	for i := range 3 {
		store.add(fmt.Sprintf("t-%d", i))
	}
	opts := rig.opts.Options
	opts.Config, opts.Actor, opts.WorkflowPath, opts.Log = one, one.Actor, one.WorkflowPath, slogJSON(rig.logs)
	opts.Wire = func(asm *Assembly) error {
		store.actor = one.Actor
		asm.Trackers = []tracker.Tracker{store}
		asm.Runner, asm.Gates = daemonTurnFunc(twoTurnRunner), store
		return nil
	}
	d, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	eventually(t, 20*time.Second, func() bool { return allClosed(store, "t-0", "t-1", "t-2") })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func TestMuxAdvancesWorkBetweenTicks(t *testing.T) {
	t.Parallel()
	rig := newMuxRig(t, 2, slowTick)
	wire := rig.opts.WireStore
	rig.opts.WireStore = func(one *config.Config) func(*Assembly) error {
		return func(asm *Assembly) error {
			err := wire(one)(asm)
			asm.Runner = daemonTurnFunc(twoTurnRunner)
			return err
		}
	}
	for _, store := range rig.stores {
		store.add("t-0")
		store.add("t-1")
	}
	rig.start(t)
	eventually(t, 20*time.Second, func() bool {
		return allClosed(rig.stores["s000"], "t-0", "t-1") && allClosed(rig.stores["s001"], "t-0", "t-1")
	})
}

func TestEventTicksSchedule(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var got []string
		note := func(kind string) { got = append(got, fmt.Sprintf("%s@%s", kind, time.Since(start))) }
		wakeups := make(chan struct{}, 1)
		var retry time.Time
		done := make(chan struct{})
		go func() {
			defer close(done)
			runEventTicks(ctx, func() time.Duration { return 10 * time.Second }, func(context.Context) { note("tick") }, tickEvents{
				wakeups: wakeups,
				nextAt:  func() time.Time { return retry },
				cycle: func(context.Context) {
					note("event")
					retry = time.Time{}
					if len(got) == 2 {
						retry = start.Add(6 * time.Second)
					}
				},
			})
		}()
		time.Sleep(3 * time.Second)
		wakeups <- struct{}{} // handled at once
		time.Sleep(3*time.Second + 100*time.Millisecond)
		wakeups <- struct{}{} // right after the retry at 6s: waits for the gap
		time.Sleep(100 * time.Millisecond)
		wakeups <- struct{}{} // joins the same cycle
		time.Sleep(15 * time.Second)
		cancel()
		<-done
		want := []string{"tick@0s", "event@3s", "event@6s", "event@7s", "tick@10s", "tick@20s"}
		if !slices.Equal(got, want) {
			t.Errorf("cycles = %v, want %v", got, want)
		}
	})
}

func TestEventAt(t *testing.T) {
	t.Parallel()
	started := time.Now()
	later := started.Add(time.Minute)
	for name, tc := range map[string]struct {
		outcome tickOutcome
		want    time.Time
	}{
		"nothing scheduled": {},
		"scheduled retry":   {tickOutcome{Activity: symphony.Activity{AdvanceAt: later}}, later},
		"already overdue":   {tickOutcome{Activity: symphony.Activity{AdvanceAt: started}}, time.Time{}},
		"failed cycle":      {tickOutcome{Activity: symphony.Activity{AdvanceAt: later}, err: errors.New("down")}, time.Time{}},
		"no worker slot":    {tickOutcome{Activity: symphony.Activity{AdvanceAt: later, Starved: true}}, time.Time{}},
	} {
		tc.outcome.started = started
		if got := tc.outcome.eventAt(); !got.Equal(tc.want) {
			t.Errorf("%s: event at %s, want %s", name, got, tc.want)
		}
	}
}

func TestEventCycleLeavesTheReportToTicks(t *testing.T) {
	t.Parallel()
	tr := &countingDispatch{fakeTracker: newFakeTracker()}
	sync := &orderedSyncer{}
	d := newCycleDaemon(&flushCountingTracker{fakeTracker: tr.fakeTracker}, sync)
	d.primary = tr
	d.eventCycle(t.Context())
	if tr.calls.Load() != 0 || !slices.Equal(sync.ops, []string{"pull"}) {
		t.Errorf("report reads = %d, sync = %v; want only the pull that precedes claims", tr.calls.Load(), sync.ops)
	}
}
