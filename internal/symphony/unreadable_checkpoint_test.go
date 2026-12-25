package symphony

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestUnreadableCheckpointIsKept restarts with a checkpoint this version
// cannot use, such as one written by a newer version before a downgrade.
func TestUnreadableCheckpointIsKept(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work {{ issue }}")
	l := f.loop.Loop
	l.CheckpointDir = filepath.Join(f.dir, "sessions")
	f.tr.issues["i-1"] = tracker.Issue{ID: "i-1", Status: tracker.StatusInProgress, Assignee: "lambe"}
	if err := os.MkdirAll(l.CheckpointDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const newer = `{"version":2,"thread":"the only copy"}`
	path := l.checkpointPath("i-1")
	if err := os.WriteFile(path, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Restore(t.Context(), "lambe"); err == nil {
		t.Fatal("the unusable checkpoint was not reported")
	}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path + unreadableSuffix); err != nil || string(data) != newer { //nolint:gosec // G304: test file
		now, _ := os.ReadFile(path) //nolint:gosec // G304: test file
		t.Fatalf("saved continuation was destroyed: kept %q, %v; %s is now %s", data, err, filepath.Base(path), now)
	}
	if claims, err := ScanOrphanClaims(l.CheckpointDir); err != nil || len(claims) != 1 {
		t.Fatalf("orphaned claims = %+v, %v; want the blocked claim listed", claims, err)
	}
}
