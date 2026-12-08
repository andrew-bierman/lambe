package symphony

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

type movingTracker struct {
	*fakeTracker
	moveTo string
}

func (tr *movingTracker) Claim(ctx context.Context, id string) (tracker.Issue, error) {
	if tr.moveTo != "" {
		tr.mu.Lock()
		issue := tr.issues[id]
		issue.Labels = []string{tr.moveTo}
		tr.issues[id] = issue
		tr.moveTo = ""
		tr.mu.Unlock()
	}
	return tr.fakeTracker.Claim(ctx, id)
}

func routeFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "old route", settle)
	target := filepath.Join(f.dir, "DESTINATION.md")
	if err := os.WriteFile(target, []byte("new route"), 0o600); err != nil {
		t.Fatal(err)
	}
	destination, err := NewLoader(target, fixedEnv(nil), f.loop.Log)
	if err != nil {
		t.Fatal(err)
	}
	f.loop.WorkflowRoutes = map[string]*Loader{"route:old": f.loader, "route:new": destination}
	f.loop.CheckpointDir = filepath.Join(f.dir, "sessions")
	f.loop.DispatchStatuses = []tracker.Status{tracker.StatusOpen}
	f.tr.issues["i-1"] = tracker.Issue{ID: "i-1", Title: "task", Status: tracker.StatusOpen, Labels: []string{"route:old"}}
	return f
}

func TestDispatchReturnsClaimWhenMoveWins(t *testing.T) {
	t.Parallel()
	f := routeFixture(t)
	f.loop.Tracker = &movingTracker{fakeTracker: f.tr, moveTo: "route:new"}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	issue, _ := f.tr.get("i-1")
	if issue.Assignee != "" || len(f.runner.recorded()) != 0 || len(issue.Labels) != 1 || issue.Labels[0] != "route:new" {
		t.Fatalf("stale route started a run or retained claim: %+v", issue)
	}
	if _, err := f.loop.readCheckpoint(f.loop.checkpointPath(issue.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prospective claim checkpoint was not removed: %v", err)
	}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := f.runner.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].Prompt, "new route") {
		t.Fatalf("fresh dispatch did not follow the move: %+v", calls)
	}
}

func TestDispatchPreservesAttemptPinnedToOtherRoute(t *testing.T) {
	t.Parallel()
	f := routeFixture(t)
	issue, _ := f.tr.get("i-1")
	if err := f.loop.saveCheckpoint(&session{
		issue: issue, wf: f.loader.Current(), key: issue.ID, attempt: 1, thread: "saved-thread",
	}, checkpointRetry, nil); err != nil {
		t.Fatal(err)
	}
	issue.Labels = []string{"route:new"}
	f.tr.issues[issue.ID] = issue
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath(issue.ID))
	issue, _ = f.tr.get(issue.ID)
	if err != nil || saved.Thread != "saved-thread" || issue.Assignee != "" || len(f.runner.recorded()) != 0 {
		t.Fatalf("pinned task was changed or launched: saved=%+v issue=%+v err=%v", saved, issue, err)
	}
}

func TestRestoreRefusesRelabeledClaimWithPinnedAttempt(t *testing.T) {
	t.Parallel()
	f := routeFixture(t)
	issue, _ := f.tr.get("i-1")
	issue.Assignee, issue.Status = "lambe", tracker.StatusInProgress
	if err := f.loop.saveCheckpoint(&session{
		issue: issue, wf: f.loader.Current(), key: issue.ID, attempt: 1, thread: "saved-thread",
	}, checkpointRetry, nil); err != nil {
		t.Fatal(err)
	}
	issue.Labels = []string{"route:new"}
	f.tr.issues[issue.ID] = issue
	if err := f.loop.Restore(t.Context(), "lambe"); err != nil {
		t.Fatal(err)
	}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	saved, err := f.loop.readCheckpoint(f.loop.checkpointPath(issue.ID))
	if err != nil || saved.Thread != "saved-thread" || !strings.Contains(saved.Error, "differs from pinned attempt") || len(f.runner.recorded()) != 0 {
		t.Fatalf("relabeled claim was resumed or not reported: saved=%+v err=%v", saved, err)
	}
}
