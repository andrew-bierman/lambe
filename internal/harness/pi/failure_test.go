package pi_test

import (
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/pi"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// failedMessage is the message_end Pi 1.11 writes when the provider refuses a
// request: the content is empty and the reason is in errorMessage. Pi does not
// retry quota errors or invalid requests, so agent_settled follows directly.
func failedMessage(reason string) string {
	return `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"` + reason + `"}}`
}

// TestProviderErrorIsNotASettledTurn pins that a run whose last model request
// failed is not reported as finished work, although Pi settles after it.
func TestProviderErrorIsNotASettledTurn(t *testing.T) {
	t.Parallel()
	const (
		start   = `{"type":"agent_start"}`
		settled = `{"type":"agent_settled","aborted":false}`
		answer  = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"stopReason":"stop"}}`
	)
	quota := failedMessage("429: You exceeded your current quota, please check your plan and billing details.")
	invalid := failedMessage("400: bad tool schema")
	for _, tt := range []struct {
		name     string
		steps    []string
		want     harness.OutcomeKind
		consumed bool
		reason   string
	}{
		{"exhausted quota", []string{start, quota, settled}, harness.OutcomeLimitSuspected, false, "exceeded your current quota"},
		{"invalid request", []string{start, invalid, settled}, harness.OutcomeFailed, true, "bad tool schema"},
		{"recovered", []string{start, invalid, start, answer, settled}, harness.OutcomeSettled, true, ""},
		{"aborted", []string{start, invalid, `{"type":"agent_settled","aborted":true}`}, harness.OutcomeSettled, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts, _ := testEnv(t, steps(tt.steps), nil)
			d := pi.New(opts)
			collect := drainEvents(d)
			out, _ := d.Run(t.Context(), "go")
			events := closeThenCollect(t, d, collect)
			if out.Kind != tt.want || out.AttemptConsumed != tt.consumed {
				t.Fatalf("outcome = %+v, want %v with AttemptConsumed=%t", out, tt.want, tt.consumed)
			}
			if tt.want == harness.OutcomeLimitSuspected && !out.WakeAt.After(time.Now()) {
				t.Errorf("wake at %v is not in the future", out.WakeAt)
			}
			if tt.reason == "" {
				return
			}
			if !out.Retryable || out.Err == nil || !strings.Contains(out.Err.Error(), tt.reason) {
				t.Errorf("outcome = %+v, want a retryable failure naming %q", out, tt.reason)
			}
			var shown bool
			for _, ev := range events {
				if m, ok := ev.(harness.MessageCompletedEvent); ok && strings.Contains(m.Text, tt.reason) {
					shown = true
				}
			}
			if !shown {
				t.Errorf("no event carries the provider's reason: %+v", events)
			}
		})
	}
}

// TestCutOffReplyIsNotASettledTurn pins that a run whose last reply stopped at
// the output token limit fails, unless the agent went on after it.
func TestCutOffReplyIsNotASettledTurn(t *testing.T) {
	t.Parallel()
	const (
		start   = `{"type":"agent_start"}`
		settled = `{"type":"agent_settled","aborted":false}`
		cutOff  = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"}],"stopReason":"length"}}`
		answer  = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"stopReason":"stop"}}`
	)
	for _, tt := range []struct {
		name  string
		steps []string
		want  harness.OutcomeKind
	}{
		{"last reply", []string{start, cutOff, settled}, harness.OutcomeFailed},
		{"continued", []string{start, cutOff, answer, settled}, harness.OutcomeSettled},
		{"aborted", []string{start, cutOff, `{"type":"agent_settled","aborted":true}`}, harness.OutcomeSettled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts, _ := testEnv(t, steps(tt.steps), nil)
			d := pi.New(opts)
			drainEvents(d)
			defer func() { _ = d.Close(t.Context()) }()
			out, err := d.Run(t.Context(), "go")
			if out.Kind != tt.want || !out.AttemptConsumed {
				t.Fatalf("outcome = %+v, want %v with the attempt consumed", out, tt.want)
			}
			if tt.want == harness.OutcomeFailed && (!out.Retryable || err == nil || !strings.Contains(err.Error(), harness.ReasonOutputLimit)) {
				t.Errorf("outcome = %+v (err %v), want a retryable failure naming the output limit", out, err)
			}
		})
	}
}

// TestAgentThatExitedBetweenTurnsIsReplaced pins that a Pi process that ended
// after a settled turn does not fail the next one: the conversation continues
// in a new process.
func TestAgentThatExitedBetweenTurnsIsReplaced(t *testing.T) {
	t.Parallel()
	var groups []int
	var sessions []string
	opts, _ := testEnv(t, steps([]string{`{"type":"agent_settled","aborted":false}`}), func(o *pi.Options) {
		o.CallTimeout = 20 * time.Second
		o.Persist = func(pgid int, session string) error {
			groups, sessions = append(groups, pgid), append(sessions, session)
			return nil
		}
	})
	d := pi.New(opts)
	drainEvents(d)
	defer func() { _ = d.Close(t.Context()) }()
	if out, err := d.Run(t.Context(), "one"); err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("first turn = %+v, %v", out, err)
	}
	if err := proc.TerminateGroup(t.Context(), groups[0], time.Second); err != nil {
		t.Fatal(err)
	}
	// The driver learns of the exit when stdout closes; a prompt sent before
	// that may still fail on the dead process.
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, err := d.Run(t.Context(), "two")
		if out.Kind == harness.OutcomeSettled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent never came back: %+v, %v", out, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(groups) != 2 || sessions[1] != "fake-session" {
		t.Fatalf("spawned groups %v for sessions %q, want one replacement on fake-session", groups, sessions)
	}
}

// TestGarbageOutputIsNotLiveness pins that only protocol records reset the
// silence timer: an agent stuck printing something else is still stalled.
func TestGarbageOutputIsNotLiveness(t *testing.T) {
	t.Parallel()
	opts, _ := testEnv(t, scriptGarbage, func(o *pi.Options) {
		o.SilenceAfter = 500 * time.Millisecond
		o.ProbeWindow = 500 * time.Millisecond
		o.MaxRun = 15 * time.Second
		o.TerminateGrace = 300 * time.Millisecond
	})
	d := pi.New(opts)
	drainEvents(d)
	defer func() { _ = d.Close(t.Context()) }()
	out, _ := d.Run(t.Context(), "go")
	if out.Kind != harness.OutcomeWatchdogKilled || out.Err == nil || !strings.Contains(out.Err.Error(), "silence") {
		t.Fatalf("outcome = %+v, want a silence kill", out)
	}
}

// TestSettleBeforeExitSurvivesSlowEvents pins that a settle queued behind a
// backlog of events is still the outcome when the process has already exited.
func TestSettleBeforeExitSurvivesSlowEvents(t *testing.T) {
	t.Parallel()
	group := 0
	opts, _ := testEnv(t, scriptBacklogExit, func(o *pi.Options) {
		o.CallTimeout = 20 * time.Second
		o.Persist = func(pgid int, _ string) error { group = pgid; return nil }
	})
	d := pi.New(opts)
	defer func() { _ = d.Close(t.Context()) }()
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	go func() {
		for proc.GroupAlive(group) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(time.Second) // a consumer that is late, not gone
		for range d.Events() {
		}
	}()
	out, err := d.Run(t.Context(), "go")
	if out.Kind != harness.OutcomeSettled {
		t.Fatalf("outcome = %+v, %v; want settled", out, err)
	}
}
