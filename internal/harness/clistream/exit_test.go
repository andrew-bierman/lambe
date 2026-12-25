// SPDX-License-Identifier: GPL-3.0-or-later

package clistream_test

import (
	"testing"

	"github.com/andrew-bierman/lambe/internal/harness"
	"github.com/andrew-bierman/lambe/internal/harness/clistream"
	"github.com/andrew-bierman/lambe/internal/proc"
)

// TestBackgroundProcessDoesNotSpoilACleanExit pins that an agent that exits
// with status 0 is reported as such although a process it left behind still
// holds its stderr, and that the leftover is stopped.
func TestBackgroundProcessDoesNotSpoilACleanExit(t *testing.T) {
	t.Parallel()
	group := 0
	opts := options(t, clistream.ProtocolAgy)
	opts.Argv = []string{"/bin/sh", "-c", `echo '{"event":"init","conversation_id":"c"}'; read -r prompt; sleep 60 >/dev/null & exit 0`}
	opts.Persist = func(pgid int, _ string) error { group = pgid; return nil }
	d := open(t, opts)
	out, err := d.Run(t.Context(), "go")
	if err != nil || out.Kind != harness.OutcomeProcessExited || !out.ExitClean {
		t.Fatalf("outcome = %+v, %v; want a clean process exit", out, err)
	}
	if proc.GroupAlive(group) {
		t.Error("the background process is still running")
	}
}
