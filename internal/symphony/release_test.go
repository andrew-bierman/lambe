package symphony

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// remove deletes an issue from the tracker, like bd delete. Release then
// fails for it, as it does in bd.
func (f *fakeTracker) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.issues, id)
}

// TestDeletedIssueIsForgotten deletes an issue while its run is under way or
// waiting for its next turn.
func TestDeletedIssueIsForgotten(t *testing.T) {
	t.Parallel()
	for _, running := range []bool{true, false} {
		t.Run(map[bool]string{true: "running", false: "between turns"}[running], func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "work {{ issue }}")
			f.runner.script = []func(TurnRequest) TurnResult{func(req TurnRequest) TurnResult {
				if running {
					f.tr.remove(req.SessionID)
				}
				return continueTurn(req)
			}}
			f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.tr.remove("i-1")
			for range 2 {
				if err := f.loop.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if a := f.loop.Activity(); a.HoldsClaims || !a.NextAt.IsZero() {
				t.Fatalf("deleted issue is still supervised: %+v, retries %d", a, f.loop.retries.Len())
			}
			if left, _ := filepath.Glob(filepath.Join(f.loop.CheckpointDir, "*")); len(left) != 0 {
				t.Fatalf("checkpoints left: %v", left)
			}
		})
	}
}

// TestDeletedIssueDoesNotBlockDispatch deletes an issue that was claimed but
// has to be given back before it starts.
func TestDeletedIssueDoesNotBlockDispatch(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}", continueTurn)
	f.loop.WorkflowRoutes = map[string]*Loader{"route": f.loader}
	f.tr.issues["i-1"] = tracker.Issue{ID: "i-1", Status: tracker.StatusReady, Labels: []string{"route"}}
	f.tr.issues["i-2"] = tracker.Issue{ID: "i-2", Status: tracker.StatusReady, Labels: []string{"route"}}
	f.loop.Tracker = &claimHookTracker{fakeTracker: f.tr, claim: func(ctx context.Context, id string) (tracker.Issue, error) {
		issue, err := f.tr.Claim(ctx, id)
		issue.Labels = nil // the claim answer shows the route label gone
		f.tr.remove(id)
		return issue, err
	}}
	for range 2 {
		if err := f.loop.Tick(t.Context()); err != nil {
			t.Fatalf("dispatch is blocked by a deleted issue: %v", err)
		}
	}
	if calls := f.runner.recorded(); len(calls) == 0 || calls[0].SessionID != "i-2" {
		t.Fatalf("the other issue did not start: %d calls", len(calls))
	}
}
