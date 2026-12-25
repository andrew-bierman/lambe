package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/placement"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestSymphonyQueueUsesDispatchLabelsAndProviderEligibility(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	const workflow = "---\ntracker:\n  active_states: [Todo]\n  required_labels: [assigned]\n---\nWork.\n"
	if err := os.WriteFile(path, []byte(workflow), 0o600); err != nil {
		t.Fatal(err)
	}
	loader, err := symphony.NewLoader(path, symphony.OSEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	blocker := "OTHER-7"
	claimed := tracker.SymphonyIssue{ID: "claimed", State: "Todo", Dispatchable: true, Labels: []string{"assigned"}}
	reader := testSymphonyReader{
		byState: func(_ context.Context, states []string) ([]tracker.SymphonyIssue, error) {
			if len(states) != 1 || states[0] != "Todo" {
				t.Fatalf("queue read states = %v, want only active states", states)
			}
			return []tracker.SymphonyIssue{
				{ID: "ready", State: "Todo", Dispatchable: true, Labels: []string{" Assigned "}, BlockedBy: []tracker.SymphonyBlocker{{Identifier: &blocker}}},
				{ID: "blocked", State: "Todo", Dispatchable: false, Labels: []string{"assigned"}},
				{ID: "unlabeled", State: "Todo", Dispatchable: true},
				{ID: "other-host", State: "Todo", Dispatchable: true, Labels: []string{"assigned", "lambe/machine:other"}},
				{ID: "needs-gpu", State: "Todo", Dispatchable: true, Labels: []string{"assigned", "lambe/requires:gpu"}},
				claimed,
			}, nil
		},
		byID: func(context.Context, []string) ([]tracker.SymphonyIssue, error) {
			return []tracker.SymphonyIssue{claimed}, nil
		},
	}
	primary := NewSymphonyTracker(reader, "lambe@test")
	if _, err := primary.Claim(t.Context(), claimed.ID); err != nil {
		t.Fatal(err)
	}
	pool := placement.NewPool(placement.Options{Machine: "test", Worker: config.Worker{Local: true}})
	d := &Daemon{opts: Options{Machine: "test"}, eligible: pool.Eligible, workflow: loader, primary: primary, asm: Assembly{Reports: &ReportCache{}}}
	d.refreshSymphonyQueue(t.Context())
	report, _ := d.asm.Reports.Load()
	if rows := report.Queue; len(rows) != 2 || rows[0].ID != "ready" || rows[0].Blocked ||
		rows[1].ID != "blocked" || !rows[1].Blocked {
		t.Fatalf("unexpected Symphony queue = %+v", rows)
	}
}
