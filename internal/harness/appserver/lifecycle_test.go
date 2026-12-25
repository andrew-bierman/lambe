// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"io"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// TestServerExitBetweenTurnsWithStderrHeldOpen pins that a server that ended is
// replaced even if something it started still holds its stderr.
func TestServerExitBetweenTurnsWithStderrHeldOpen(t *testing.T) {
	t.Parallel()
	opts := scenarioOptions(t, "exit-leaving-child")
	opts.Stderr = struct{ io.Writer }{io.Discard} // not a file, so exec copies it
	d := fakeDriver(t, opts)
	if out, err := d.Run(t.Context(), "one"); err != nil || out.Kind != harness.OutcomeSettled {
		t.Fatalf("first turn = %+v, %v", out, err)
	}
	d.mu.Lock()
	c := d.client
	d.mu.Unlock()
	select {
	case <-c.readEnd:
	case <-time.After(15 * time.Second):
		t.Fatal("server did not exit")
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatalf("replace the server: %v", err)
	}
}
