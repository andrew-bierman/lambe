// SPDX-License-Identifier: GPL-3.0-or-later

package appserver

import (
	"io"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/harness"
)

// TestQuietToolCallIsNotAStall pins the documented silence rule: a running tool
// call does not count as silence, a finished one does, and only MaxRun bounds a
// running tool. Symphony's stall timeout, which comes with TurnSilenceAfter,
// has no such exemption.
func TestQuietToolCallIsNotAStall(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, scenario string
		set            func(*Options)
		want           harness.OutcomeKind
	}{
		{"running", "quiet-tool", func(*Options) {}, harness.OutcomeSettled},
		{"finished", "stall-after-tool", func(*Options) {}, harness.OutcomeWatchdogKilled},
		{"past MaxRun", "quiet-tool", func(o *Options) { o.MaxRun = 700 * time.Millisecond }, harness.OutcomeWatchdogKilled},
		{"Symphony", "quiet-tool", func(o *Options) { o.TurnSilenceAfter = time.Minute }, harness.OutcomeWatchdogKilled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := scenarioOptions(t, tt.scenario)
			opts.SilenceAfter = 300 * time.Millisecond
			tt.set(&opts)
			if out, err := fakeDriver(t, opts).Run(t.Context(), "build"); out.Kind != tt.want {
				t.Fatalf("outcome = %+v, %v, want %s", out, err, tt.want)
			}
		})
	}
}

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
