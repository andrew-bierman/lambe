package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// tickFunc adapts a function to Ticker.
type tickFunc func(context.Context) error

func (f tickFunc) Tick(ctx context.Context) error { return f(ctx) }

// Regular and event cycles share one slow GitHub Project read; a requested
// cycle reads the board again.
func TestCyclesShareSlowGitHubBoardRead(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo read >> '` + calls + `'
sleep 2.1
echo '{"data":{"repositoryOwner":{"projectV2":{"id":"PVT_fake","items":{"nodes":[]}}}}}'
`
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil { // #nosec G306 -- private test fixture executable
		t.Fatal(err)
	}
	board, err := tracker.NewGitHubProject(tracker.GitHubProjectConfig{
		Binary: gh, Owner: "andrew-bierman", ProjectNumber: 5, Repo: "andrew-bierman/lambe", Actor: "lambe@host",
	})
	if err != nil {
		t.Fatal(err)
	}
	d := newCycleDaemon(&flushCountingTracker{fakeTracker: newFakeTracker()}, &orderedSyncer{})
	d.loop = tickFunc(func(ctx context.Context) error {
		_, err := board.Dispatchable(ctx, tracker.DispatchQuery{Statuses: []tracker.Status{tracker.StatusReady}})
		if err != nil {
			t.Errorf("dispatch read: %v", err)
		}
		return err
	})

	for _, step := range []struct {
		kind  cycleKind
		reads int
	}{{cycleRegular, 1}, {cycleRegular, 1}, {cycleEvent, 1}, {cycleImmediate, 2}} {
		d.runCycle(t.Context(), "test", step.kind)
		b, err := os.ReadFile(calls) // #nosec G304 -- temp test log file
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(b), "read"); got != step.reads {
			t.Fatalf("board reads after cycle kind %d = %d, want %d", step.kind, got, step.reads)
		}
	}
}
