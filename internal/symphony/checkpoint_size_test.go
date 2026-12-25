package symphony

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestRestoreReadsEveryCheckpointItWrote saves a run whose gate printed a lot
// of colored output, which JSON escaping makes several times larger.
func TestRestoreReadsEveryCheckpointItWrote(t *testing.T) {
	f := newFixture(t, "work {{ issue }}")
	l := f.loop.Loop
	l.CheckpointDir = filepath.Join(f.dir, "sessions")
	issue := tracker.Issue{ID: "i-1", Status: tracker.StatusInProgress, Assignee: "lambe"}
	f.tr.issues[issue.ID] = issue
	output := strings.Repeat("\x1b[31mFAIL\x1b[0m some/test\n", 400_000)
	s := &session{issue: issue, wf: f.loader.Current(), key: issue.ID, attempt: 2, turn: 1, lastGate: output}
	if err := l.saveCheckpoint(s, checkpointRetry, &Retry{IssueID: issue.ID, Kind: RetryFailure, At: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := l.Restore(t.Context(), "lambe"); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := l.sessions[issue.ID]; got == nil || got.attempt != 2 || got.lastGate != output {
		t.Fatal("saved run was not recovered")
	}
}
