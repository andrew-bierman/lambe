// SPDX-License-Identifier: GPL-3.0-or-later

package clistream_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/clistream"
)

// TestCancelledRunLetsTheAgentSave pins that cancelling a turn still gives the
// agent its exit grace: a bare SIGKILL loses the conversation it is saving and
// orphans tools that run in their own process groups.
func TestCancelledRunLetsTheAgentSave(t *testing.T) {
	eachProtocol(t, func(t *testing.T, opts clistream.Options) {
		t.Helper()
		dir := t.TempDir()
		opts.Env = append(opts.Env, "LAMBE_FAKE_DIR="+dir, "LAMBE_FAKE_SAVE=200ms")
		d := open(t, opts)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := d.Run(ctx, "sleep")
			done <- err
		}()
		waitEvent[harness.ToolExecutionStartedEvent](t, d)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("run: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "saved")); err != nil {
			t.Fatalf("agent was killed before it could save: %v", err)
		}
	})
}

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
