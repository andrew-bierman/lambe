package daemon

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// recoveryHangTracker blocks the startup orphan scan until its context ends,
// standing in for an unreachable task store.
type recoveryHangTracker struct {
	*fakeTracker
	entered chan struct{}
}

func (r *recoveryHangTracker) Dispatchable(ctx context.Context, _ tracker.DispatchQuery) ([]tracker.Issue, error) {
	select {
	case r.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// A SIGTERM that arrives while startup recovery is still in flight must stop
// the daemon; it used to wait in the signal buffer until startup finished,
// which a hung tracker never allowed.
func TestRunStopSignalDuringStartupRecovery(t *testing.T) {
	requirePOSIXSignals(t)
	stateDir := t.TempDir()
	cfg := stateAPIConfig(t.TempDir(), false)
	logs := &syncBuffer{}
	hang := &recoveryHangTracker{fakeTracker: newFakeTracker(), entered: make(chan struct{}, 1)}
	opts := testDaemonOptions(stateDir, cfg, logs)
	opts.Wire = func(a *Assembly) error {
		a.Trackers = []tracker.Tracker{hang}
		return nil
	}
	_, runDone := startTestDaemon(t, opts)
	select {
	case <-hang.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("startup recovery never began")
	}

	sendSelfSignal(t, syscall.SIGTERM)

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("SIGTERM during startup was not acted on; logs:\n%s", logs.String())
	}
	requireLogOrder(t, logs, "stop signal during startup, cancelling", "lambe daemon stopped")
	requireLockFree(t, stateDir, cfg)
}
