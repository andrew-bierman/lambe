// SPDX-License-Identifier: GPL-3.0-or-later

package clistream_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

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
