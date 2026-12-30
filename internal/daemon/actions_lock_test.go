package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// A tick that outlasts the tick interval is followed at once by the next. An
// action must still get its turn between them.
func TestAwaitCycleLockIsNotStarvedByBackToBackTicks(t *testing.T) {
	t.Parallel()
	d := &Daemon{}
	stop, stopped := make(chan struct{}), make(chan struct{})
	d.cycleMu.Lock()
	go func() {
		defer close(stopped)
		for {
			time.Sleep(20 * time.Millisecond)
			d.cycleMu.Unlock()
			select {
			case <-stop:
				return
			default:
				d.cycleMu.Lock()
			}
		}
	}()
	defer func() { close(stop); <-stopped }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !d.awaitCycleLock(ctx) {
		t.Fatal("never got the lock")
	}
	d.cycleMu.Unlock()

	canceled, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if d.awaitCycleLock(canceled) {
		t.Fatal("took the lock for a caller that is gone")
	}
}

// Operator actions are a lambe extension, so the Symphony profile refuses each
// of them before reading or writing the tracker.
func TestActionsRefusedUnderSymphonyProfile(t *testing.T) {
	t.Parallel()
	d := &Daemon{opts: Options{SymphonyProfile: true}}
	for _, action := range []string{httpstate.ActionAdd, httpstate.ActionRetry, httpstate.ActionStop} {
		_, err := d.plan(t.Context(), httpstate.ActionRequest{Action: action, Issue: "a", Workflow: "w"})
		var refused *httpstate.ActionError
		if !errors.As(err, &refused) || refused.Code != httpstate.CodeUnsupported {
			t.Errorf("%s: %v, want unsupported", action, err)
		}
	}
}
