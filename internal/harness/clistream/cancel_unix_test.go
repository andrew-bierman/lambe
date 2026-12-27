// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package clistream_test

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/clistream"
)

// TestFailedAbortDoesNotHideACrash pins that an interrupt the agent never got
// is not credited with ending the turn: the crash that did is still reported.
// Only Claude Code is interrupted by message; agy gets a signal.
func TestFailedAbortDoesNotHideACrash(t *testing.T) {
	opts := options(t, clistream.ProtocolClaude)
	group := 0
	opts.Persist = func(pgid int, _ string) error { group = pgid; return nil }
	d := open(t, opts)
	done := make(chan harness.Outcome, 1)
	go func() {
		out, _ := d.Run(t.Context(), "sleep")
		done <- out
	}()
	waitEvent[harness.ToolExecutionStartedEvent](t, d)
	if err := syscall.Kill(-group, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// More than a pipe holds, so it fills up and the interrupt cannot be sent.
	steer := func(ctx context.Context) error { return d.Steer(ctx, strings.Repeat("x", 1<<20)) }
	for _, send := range []func(context.Context) error{steer, d.Abort} {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		err := send(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("message to an agent that reads nothing: %v", err)
		}
	}
	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if out := <-done; out.Kind != harness.OutcomeProcessExited {
		t.Fatalf("outcome = %+v, want process_exited", out)
	}
}
