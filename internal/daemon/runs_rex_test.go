package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/surface/rex"
)

func TestRexEventForPhase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		phase     string
		wantOK    bool
		wantState rex.RunState
		wantBlock rex.Block
	}{
		{"", false, 0, ""},
		{"running", true, rex.RunStateRunning, ""},
		{"gating", true, rex.RunStateRunning, ""},
		{"retry", true, rex.RunStateDeferred, ""},
		{"deferred", true, rex.RunStateDeferred, ""},
		{"interrupted", true, rex.RunStateBlocked, rex.BlockNeedsHuman},
		{"stopped: gate escalation", true, rex.RunStateBlocked, rex.BlockGateEscalated},
		{"stopped: gate red", true, rex.RunStateFailed, ""},
		{"stopped: gate green", true, rex.RunStateSettled, ""},
		{"stopped: done", true, rex.RunStateSettled, ""},
	}
	for _, tt := range tests {
		ev, ok := rexEventForPhase("ac-1", tt.phase)
		if ok != tt.wantOK {
			t.Errorf("%q: ok = %v, want %v", tt.phase, ok, tt.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if ev.State != tt.wantState || ev.Block != tt.wantBlock || ev.RunID != "ac-1" || !strings.HasPrefix(ev.Msg, "ac-1: ") {
			t.Errorf("%q: event = %+v", tt.phase, ev)
		}
	}
}

func TestObservePhaseBadgesPerRunOnceAndClears(t *testing.T) {
	t.Parallel()
	var out syncBuffer
	adapter := rex.NewAdapter(rex.Availability{Available: true}, &fakeRexClient{}, &out)
	reg := NewRunRegistry(adapter, nil)

	reg.ObservePhase("ac-1", "running")
	reg.ObservePhase("ac-1", "running") // repeated phase: no second badge
	reg.ObservePhase("ac-2", "stopped: gate escalation")
	reg.ClearSurface()

	got := out.String()
	if n := strings.Count(got, "state=working:id=lambe/ac-1:"); n != 1 {
		t.Errorf("ac-1 working badges = %d, want 1; output %q", n, got)
	}
	if !strings.Contains(got, "state=blocked:kind=permission:id=lambe/ac-2:") {
		t.Errorf("no blocked badge for ac-2; output %q", got)
	}
	if !strings.HasSuffix(got, "state=clear:id=lambe\x1b\\") {
		t.Errorf("clear is not the last sequence; output %q", got)
	}
}

// gatedWriter blocks every write until its gate closes, standing in for a
// hung terminal so the Rex effect queue backs up.
type gatedWriter struct {
	gate chan struct{}
	out  syncBuffer
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	<-g.gate
	return g.out.Write(p)
}

// TestClearSurfaceSurvivesFullEffectQueue pins that the shutdown clear is
// queued even when badge effects have filled the queue: dropping it would
// leave every badge on the terminal and stall shutdown for the full wait.
func TestClearSurfaceSurvivesFullEffectQueue(t *testing.T) {
	t.Parallel()
	w := &gatedWriter{gate: make(chan struct{})}
	adapter := rex.NewAdapter(rex.Availability{Available: true}, &fakeRexClient{}, w)
	reg := NewRunRegistry(adapter, nil)
	for i := range maxEffects + 20 {
		reg.ObservePhase(fmt.Sprintf("ac-%d", i), "running")
	}

	done := make(chan struct{})
	go func() {
		reg.ClearSurface()
		close(done)
	}()
	time.Sleep(200 * time.Millisecond) // let the clear reach the queue
	close(w.gate)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ClearSurface did not return once the queue drained: the clear was dropped")
	}
	if got := w.out.String(); !strings.HasSuffix(got, "state=clear:id=lambe\x1b\\") {
		t.Fatalf("clear is not the last sequence written; tail %q", got[max(0, len(got)-80):])
	}
}
