package acp_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/acp"
)

// TestUpdateBurstKeepsTheConnection pins that an agent may send updates faster
// than they are handled, in a turn or while replaying a long history on
// session/load. The SDK drops the connection when 1024 of them are waiting.
func TestUpdateBurstKeepsTheConnection(t *testing.T) {
	for _, tt := range []struct {
		behavior, session, want string
	}{
		{"burst", "", strings.Repeat("x", 20000)},
		{"resume-burst", "saved", "work finished"},
	} {
		t.Run(tt.behavior, func(t *testing.T) {
			drv, events := newDriver(t, tt.behavior, func(o *acp.Options) {
				o.SessionID, o.CallTimeout, o.SilenceAfter = tt.session, 60*time.Second, 60*time.Second
			})
			out, err := drv.Run(t.Context(), "go")
			if err != nil || out.Kind != harness.OutcomeSettled {
				t.Fatalf("outcome = %+v, %v, want settled", out, err)
			}
			got := waitEvent(t, events, 30*time.Second, func(e harness.Event) bool {
				_, ok := e.(harness.MessageCompletedEvent)
				return ok
			}).(harness.MessageCompletedEvent).Text
			if got != tt.want {
				t.Fatalf("message has %d bytes, want %d", len(got), len(tt.want))
			}
		})
	}
}

// TestSteerDoesNotWaitForTheTurn pins that steering a turn that outlasts
// CallTimeout neither fails nor cancels that turn.
func TestSteerDoesNotWaitForTheTurn(t *testing.T) {
	t.Setenv("LAMBE_FAKE_QUIET", "2s")
	drv, events := newDriver(t, "queue", func(o *acp.Options) {
		o.CallTimeout = 500 * time.Millisecond
		o.SilenceAfter = 30 * time.Second
	})
	// The handshake shares CallTimeout; a loaded machine may need a retry.
	pollUntil(t, "agent to start", func() bool { return drv.Start(t.Context()) == nil })
	done := make(chan harness.Outcome, 1)
	go func() {
		out, _ := drv.Run(t.Context(), "build")
		done <- out
	}()
	waitEvent(t, events, 30*time.Second, func(e harness.Event) bool {
		_, ok := e.(harness.ToolExecutionStartedEvent)
		return ok
	})
	if err := drv.Steer(t.Context(), "also do x"); err != nil {
		t.Errorf("Steer: %v", err)
	}
	if out := <-done; out.Kind != harness.OutcomeSettled || out.Aborted {
		t.Fatalf("steered turn = %+v, want settled and not aborted", out)
	}
}

// TestAbortReturnsWhenTheAgentStopsReading pins that Abort honors its context
// while an earlier message is stuck in the agent's full stdin pipe.
func TestAbortReturnsWhenTheAgentStopsReading(t *testing.T) {
	drv, events := newDriver(t, "deaf", func(o *acp.Options) {
		o.SilenceAfter = time.Minute
		o.TerminateGrace = 200 * time.Millisecond
	})
	if err := drv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		_, _ = drv.Run(t.Context(), strings.Repeat("x", 1<<20)) // more than a pipe holds
	}()
	waitEvent(t, events, 30*time.Second, func(e harness.Event) bool {
		_, ok := e.(harness.ToolExecutionStartedEvent)
		return ok
	})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	aborted := make(chan error, 1)
	go func() { aborted <- drv.Abort(ctx) }()
	select {
	case err := <-aborted:
		if err == nil {
			t.Error("Abort reported success for a message the agent never read")
		}
	case <-time.After(10 * time.Second):
		t.Error("Abort still blocked 10s after its context ended")
	}
	if err := drv.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-ran
}
