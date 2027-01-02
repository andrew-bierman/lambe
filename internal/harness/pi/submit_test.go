package pi_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/pi"
)

// TestExitBeforePromptAnswerIsReported pins that an agent that dies on the
// prompt itself is reported like one that dies later, with its exit status.
func TestExitBeforePromptAnswerIsReported(t *testing.T) {
	t.Parallel()
	d, _ := startedDriver(t, scriptPromptExit, nil)
	out, err := d.Run(t.Context(), "go")
	if out.Kind != harness.OutcomeProcessExited || out.ExitClean || !out.Retryable || !out.PromptNotTaken {
		t.Errorf("outcome = %+v, want a retryable, unclean process_exited", out)
	}
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("err = %v, want the exit status", err)
	}
}

// TestRunOutwaitsASlowPromptAnswer pins that a run waits for its prompt's
// answer as long as the watchdog allows: Pi compacts a large conversation first.
func TestRunOutwaitsASlowPromptAnswer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		maxRun time.Duration
		want   harness.OutcomeKind
	}{
		"watchdog":    {time.Minute, harness.OutcomeSettled},
		"no watchdog": {0, harness.OutcomeFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, _ := startedDriver(t, scriptSlowAck, func(o *pi.Options) { o.MaxRun = tc.maxRun })
			d.SetCallTimeout(50 * time.Millisecond)
			out, err := d.Run(t.Context(), "go")
			if out.Kind != tc.want || out.PromptNotTaken != (tc.want == harness.OutcomeFailed) {
				t.Errorf("outcome = %+v, %v, want %v", out, err, tc.want)
			}
		})
	}
}

// TestRefusedPromptIsNotTaken pins that a run tells a refused prompt from a
// turn that failed at work.
func TestRefusedPromptIsNotTaken(t *testing.T) {
	t.Parallel()
	d, _ := startedDriver(t, scriptRefuse, nil)
	out, err := d.Run(t.Context(), "go")
	var refused *pi.CommandError
	if out.Kind != harness.OutcomeFailed || !out.PromptNotTaken || !errors.As(err, &refused) {
		t.Errorf("outcome = %+v, %v, want a failure before the prompt was taken", out, err)
	}
}

// TestCancelBeforePromptAnswerStopsTheAgent pins that a run cancelled while its
// prompt is unanswered stops the agent, which would otherwise work on it alone.
func TestCancelBeforePromptAnswerStopsTheAgent(t *testing.T) {
	t.Parallel()
	persist := &persistCapture{}
	d, _ := startedDriver(t, scriptDeaf, func(o *pi.Options) {
		o.CallTimeout = time.Minute
		o.TerminateGrace = 200 * time.Millisecond
		o.Persist = persist.capture
	})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	out, err := d.Run(ctx, "go")
	if out.Kind != harness.OutcomeFailed || !out.Retryable || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("outcome = %+v, %v, want a retryable failure from the context", out, err)
	}
	_, pgid, _ := persist.snapshot()
	waitGroupGone(t, pgid, 10*time.Second)
}
