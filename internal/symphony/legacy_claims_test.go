package symphony

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// oneRowTracker answers a list read with one row unless asked for all of them,
// like a backend with a default row cap.
type oneRowTracker struct{ *fakeTracker }

func (o oneRowTracker) Dispatchable(ctx context.Context, q tracker.DispatchQuery) ([]tracker.Issue, error) {
	issues, err := o.fakeTracker.Dispatchable(ctx, q)
	if !q.Unlimited && len(q.IDs) == 0 && len(issues) > 1 {
		issues = issues[:1]
	}
	return issues, err
}

// TestRestartFindsClaimsPastTheRowCap restarts with more claims that have no
// checkpoint than the tracker returns by default. Each must be reported.
func TestRestartFindsClaimsPastTheRowCap(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	l := f.loop.Loop
	l.CheckpointDir = filepath.Join(f.dir, "sessions")
	l.Tracker = oneRowTracker{f.tr}
	for _, id := range []string{"i-1", "i-2", "i-3"} {
		f.tr.issues[id] = tracker.Issue{ID: id, Status: tracker.StatusInProgress, Assignee: "lambe"}
	}
	if err := l.Restore(t.Context(), "lambe"); err != nil {
		t.Fatal(err)
	}
	if claims, err := ScanOrphanClaims(l.CheckpointDir); err != nil || len(claims) != 3 {
		t.Fatalf("orphaned claims = %+v, %v; want all 3", claims, err)
	}
}
