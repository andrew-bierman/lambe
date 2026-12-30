package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// limitedRunner is a harness whose provider limit lasts an hour.
type limitedRunner struct{ starts atomic.Int32 }

func (r *limitedRunner) DefaultHarness(tracker.Issue) symphony.HarnessChoice {
	return symphony.HarnessChoice{Name: "claude"}
}

func (r *limitedRunner) RunTurn(context.Context, symphony.TurnRequest) (symphony.TurnResult, error) {
	r.starts.Add(1)
	return symphony.TurnResult{Exit: symphony.TurnDeferred, WakeAt: time.Now().Add(time.Hour), Output: "quota"}, nil
}

// checkLimitsSurvive runs a daemon until it has saved the limit it hit, and
// then a second one, which must start one agent rather than one per task.
func checkLimitsSurvive(t *testing.T, path string, run func(context.Context, *limitedRunner) error) {
	t.Helper()
	life := func(until func(*limitedRunner) bool) int32 {
		runner := &limitedRunner{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- run(ctx, runner) }()
		eventually(t, 30*time.Second, func() bool { return until(runner) })
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		return runner.starts.Load()
	}
	life(func(*limitedRunner) bool {
		_, err := os.Stat(path)
		return err == nil
	})
	var probed time.Time
	starts := life(func(r *limitedRunner) bool {
		if probed.IsZero() && r.starts.Load() > 0 {
			probed = time.Now()
		}
		return !probed.IsZero() && time.Since(probed) > 2500*time.Millisecond // two more ticks
	})
	if starts != 1 {
		t.Errorf("the restarted daemon started %d agents on a limited harness, want 1", starts)
	}
}

func TestDaemonRestartKeepsProviderLimits(t *testing.T) {
	root := t.TempDir()
	state, workflow := filepath.Join(root, "state"), filepath.Join(root, "WORKFLOW.md")
	if err := os.WriteFile(workflow, []byte("---\nagent:\n  max_concurrent_agents: 4\n---\nWork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr := newFakeTracker()
	for i := range 12 {
		id := fmt.Sprintf("t-%d", i)
		tr.issues[id] = tracker.Issue{ID: id, Title: id, Status: tracker.StatusReady}
	}
	cfg := &config.Config{Supervisor: config.Supervisor{TickSeconds: 1, HeartbeatInterval: time.Hour}}
	checkLimitsSurvive(t, limitsPath(state, InstanceLockName(cfg)), func(ctx context.Context, runner *limitedRunner) error {
		d, err := New(Options{
			Config: cfg, StateDir: state, Machine: "test", WorkflowPath: workflow,
			Wire: func(a *Assembly) error { a.Trackers = []tracker.Tracker{tr}; a.Runner = runner; return nil },
		})
		if err != nil {
			return err
		}
		return d.Run(ctx)
	})
}

func TestMuxRestartKeepsProviderLimits(t *testing.T) {
	rig := newMuxRig(t, 3, nil)
	for _, s := range rig.stores {
		for i := range 6 {
			s.add(fmt.Sprintf("a-%d", i))
		}
	}
	checkLimitsSurvive(t, limitsPath(rig.stateDir, InstanceLockName(rig.cfg)), func(ctx context.Context, runner *limitedRunner) error {
		opts := rig.opts
		opts.WireStore = func(one *config.Config) func(*Assembly) error {
			wire := rig.opts.WireStore(one)
			return func(a *Assembly) error {
				err := wire(a)
				a.Runner = runner
				return err
			}
		}
		m, err := NewMux(opts)
		if err != nil {
			return err
		}
		return m.Run(ctx)
	})
}
