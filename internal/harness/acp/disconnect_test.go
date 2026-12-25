package acp_test

import (
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/acp"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// TestLongTurnWithoutMaxRunSettles pins that MaxRun zero means no deadline: a
// turn that keeps talking may outlast any multiple of SilenceAfter.
func TestLongTurnWithoutMaxRunSettles(t *testing.T) {
	drv, _ := newDriver(t, "chatty", func(o *acp.Options) { o.SilenceAfter = 200 * time.Millisecond })
	out, err := drv.Run(t.Context(), "talk for 3 seconds")
	if err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %+v, %v; want settled", out, err)
	}
}

// TestLostAgentReportsItsExit pins what a turn reports when the connection ends
// under it, and that no agent is left running unsupervised afterwards.
func TestLostAgentReportsItsExit(t *testing.T) {
	for _, tt := range []struct{ behavior, reason string }{
		{"crash", "exit status 3"},
		{"close-stdout", ""}, // lives on; the driver has to stop it
	} {
		t.Run(tt.behavior, func(t *testing.T) {
			group := 0
			drv, _ := newDriver(t, tt.behavior, func(o *acp.Options) {
				o.SilenceAfter = 30 * time.Second
				o.WaitDelay = 300 * time.Millisecond
				o.TerminateGrace = 300 * time.Millisecond
				o.Persist = func(pgid int, _ string) error { group = pgid; return nil }
			})
			out, _ := drv.Run(t.Context(), "go")
			if out.Kind != harness.OutcomeProcessExited || !out.Retryable || !out.AttemptConsumed {
				t.Fatalf("outcome = %+v, want a retryable process exit", out)
			}
			if tt.reason != "" && (out.Err == nil || !strings.Contains(out.Err.Error(), tt.reason)) {
				t.Errorf("error = %v, want %q", out.Err, tt.reason)
			}
			if proc.GroupAlive(group) {
				t.Error("the agent is still running after its turn ended")
			}
		})
	}
}
